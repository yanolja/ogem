package secrets

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVaultProvider_KVv2_KVv1_AndAppRole(t *testing.T) {
	ctx := context.Background()

	t.Run("KV v2 CRUD with namespace and field selector", func(t *testing.T) {
		var mu sync.Mutex
		kv := make(map[string]map[string]any)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Vault-Token") != "vault-root-tok" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			assert.Equal(t, "team-ns", r.Header.Get("X-Vault-Namespace"))

			path := strings.TrimPrefix(r.URL.Path, "/v1/kv/data/")
			mu.Lock()
			defer mu.Unlock()

			switch r.Method {
			case http.MethodPost:
				var body struct {
					Data map[string]any `json:"data"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				if kv[path] == nil {
					kv[path] = make(map[string]any)
				}
				for k, v := range body.Data {
					kv[path][k] = v
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":{"version":1}}`))

			case http.MethodGet:
				data, ok := kv[path]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]any{
						"data":     data,
						"metadata": map[string]any{"destroyed": false, "deletion_time": ""},
					},
				})

			case http.MethodDelete:
				if _, ok := kv[path]; !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				delete(kv, path)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer srv.Close()

		p, err := NewProvider(ctx, Config{
			Provider:             "vault",
			AllowPrivateNetworks: true,
			Vault: VaultConfig{
				Address:   srv.URL,
				Token:     "vault-root-tok",
				Namespace: "team-ns",
				Mount:     "kv",
				KVVersion: 2,
			},
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		assert.Equal(t, "vault", p.Name())
		_, err = p.GetSecret(ctx, "openai/prod")
		assert.ErrorIs(t, err, ErrSecretNotFound)

		require.NoError(t, p.SetSecret(ctx, "openai/prod", "sk-vault-v2"))
		got, err := p.GetSecret(ctx, "openai/prod")
		require.NoError(t, err)
		assert.Equal(t, "sk-vault-v2", got)

		require.NoError(t, p.SetSecret(ctx, "openai/prod#secondary", "sk-secondary"))
		gotField, err := p.GetSecret(ctx, "openai/prod#secondary")
		require.NoError(t, err)
		assert.Equal(t, "sk-secondary", gotField)

		require.NoError(t, p.DeleteSecret(ctx, "openai/prod"))
		_, err = p.GetSecret(ctx, "openai/prod")
		assert.ErrorIs(t, err, ErrSecretNotFound)
	})

	t.Run("KV v1 CRUD", func(t *testing.T) {
		var mu sync.Mutex
		kv := make(map[string]map[string]any)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Vault-Token") != "v1-tok" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			path := strings.TrimPrefix(r.URL.Path, "/v1/secret/")
			mu.Lock()
			defer mu.Unlock()
			switch r.Method {
			case http.MethodPost:
				var data map[string]any
				require.NoError(t, json.NewDecoder(r.Body).Decode(&data))
				kv[path] = data
				w.WriteHeader(http.StatusNoContent)
			case http.MethodGet:
				data, ok := kv[path]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			case http.MethodDelete:
				delete(kv, path)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
		defer srv.Close()

		p, err := NewVaultProvider(ctx, VaultConfig{
			Address:              srv.URL,
			Token:                "v1-tok",
			Mount:                "secret",
			KVVersion:            1,
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		require.NoError(t, p.SetSecret(ctx, "anthropic/key", "sk-ant-v1"))
		got, err := p.GetSecret(ctx, "anthropic/key")
		require.NoError(t, err)
		assert.Equal(t, "sk-ant-v1", got)

		require.NoError(t, p.DeleteSecret(ctx, "anthropic/key"))
		_, err = p.GetSecret(ctx, "anthropic/key")
		assert.ErrorIs(t, err, ErrSecretNotFound)
	})

	t.Run("AppRole login and automatic re-auth on 403", func(t *testing.T) {
		var loginCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/auth/approle/login" {
				var body map[string]string
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "role-1", body["role_id"])
				assert.Equal(t, "secret-1", body["secret_id"])
				n := loginCalls.Add(1)
				tok := "approle-tok-1"
				if n >= 2 {
					tok = "approle-tok-2"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"auth": map[string]any{
						"client_token":   tok,
						"lease_duration": 3600,
					},
				})
				return
			}
			// Simulate first token expiring so client retries login and succeeds with token 2.
			if r.Header.Get("X-Vault-Token") == "approle-tok-1" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			assert.Equal(t, "approle-tok-2", r.Header.Get("X-Vault-Token"))
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"data": map[string]any{"value": "from-approle"},
				},
			})
		}))
		defer srv.Close()

		p, err := NewVaultProvider(ctx, VaultConfig{
			Address:              srv.URL,
			RoleID:               "role-1",
			SecretID:             "secret-1",
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		got, err := p.GetSecret(ctx, "app/token")
		require.NoError(t, err)
		assert.Equal(t, "from-approle", got)
		assert.Equal(t, int32(2), loginCalls.Load())
	})
}

func TestAWSProvider_SigV4AndCRUD(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	storeMap := make(map[string]string)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, awsSecretsManagerContent, r.Header.Get("Content-Type"))

		authHeader := r.Header.Get("Authorization")
		assert.True(t, strings.HasPrefix(authHeader, "AWS4-HMAC-SHA256 Credential=TESTACCESSKEYID12345/"), "got auth=%s", authHeader)
		assert.Contains(t, authHeader, "/us-west-2/secretsmanager/aws4_request")
		assert.NotEmpty(t, r.Header.Get("X-Amz-Date"))
		assert.Equal(t, "sess-tok-123", r.Header.Get("X-Amz-Security-Token"))

		rawBody, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		sum := sha256.Sum256(rawBody)
		assert.Equal(t, hex.EncodeToString(sum[:]), r.Header.Get("X-Amz-Content-Sha256"))

		var req map[string]any
		require.NoError(t, json.Unmarshal(rawBody, &req))

		mu.Lock()
		defer mu.Unlock()

		switch r.Header.Get("X-Amz-Target") {
		case "secretsmanager.GetSecretValue":
			id, _ := req["SecretId"].(string)
			val, ok := storeMap[id]
			if !ok {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"__type":  "ResourceNotFoundException",
					"message": "Secrets Manager can't find the specified secret.",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"SecretString": val})

		case "secretsmanager.PutSecretValue":
			id, _ := req["SecretId"].(string)
			val, _ := req["SecretString"].(string)
			if _, ok := storeMap[id]; !ok {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"__type":  "ResourceNotFoundException",
					"message": "not found",
				})
				return
			}
			storeMap[id] = val
			_ = json.NewEncoder(w).Encode(map[string]string{"Name": id})

		case "secretsmanager.CreateSecret":
			id, _ := req["Name"].(string)
			val, _ := req["SecretString"].(string)
			storeMap[id] = val
			_ = json.NewEncoder(w).Encode(map[string]string{"Name": id})

		case "secretsmanager.DeleteSecret":
			id, _ := req["SecretId"].(string)
			if _, ok := storeMap[id]; !ok {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"__type": "ResourceNotFoundException"})
				return
			}
			delete(storeMap, id)
			_ = json.NewEncoder(w).Encode(map[string]string{"Name": id})

		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	awsAccessID := "TESTACCESSKEYID12345"
	awsSigningMaterial := strings.Repeat("s", 32)
	awsSessionTok := "sess-tok-123"
	p, err := NewProvider(ctx, Config{
		Provider:             "aws",
		AllowPrivateNetworks: true,
		AWS: AWSConfig{
			Region:                     "us-west-2",
			Endpoint:                   srv.URL,
			AccessKeyID:                awsAccessID,
			SecretAccessKey:            awsSigningMaterial,
			SessionToken:               awsSessionTok,
			ForceDeleteWithoutRecovery: true,
		},
	})
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	assert.Equal(t, "aws", p.Name())
	_, err = p.GetSecret(ctx, "prod/openai-key")
	assert.ErrorIs(t, err, ErrSecretNotFound)

	// First SetSecret triggers PutSecretValue (400 not found) -> CreateSecret.
	require.NoError(t, p.SetSecret(ctx, "prod/openai-key", "sk-aws-1"))
	got, err := p.GetSecret(ctx, "prod/openai-key")
	require.NoError(t, err)
	assert.Equal(t, "sk-aws-1", got)

	// Second SetSecret updates via PutSecretValue.
	require.NoError(t, p.SetSecret(ctx, "prod/openai-key", "sk-aws-2"))
	got, err = p.GetSecret(ctx, "prod/openai-key")
	require.NoError(t, err)
	assert.Equal(t, "sk-aws-2", got)

	require.NoError(t, p.DeleteSecret(ctx, "prod/openai-key"))
	_, err = p.GetSecret(ctx, "prod/openai-key")
	assert.ErrorIs(t, err, ErrSecretNotFound)
}

func TestGCPProvider_RESTLifecycle(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	created := make(map[string]bool)
	versions := make(map[string]string)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gcp-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		mu.Lock()
		defer mu.Unlock()

		prefix := "/v1/projects/my-proj/secrets"
		rest := strings.TrimPrefix(r.URL.Path, prefix)

		switch {
		case r.Method == http.MethodPost && rest == "":
			id := r.URL.Query().Get("secretId")
			created[id] = true
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"name": "projects/my-proj/secrets/" + id})

		case r.Method == http.MethodPost && strings.HasSuffix(rest, ":addVersion"):
			name := strings.TrimPrefix(strings.TrimSuffix(rest, ":addVersion"), "/")
			if !created[name] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var body struct {
				Payload struct {
					Data string `json:"data"`
				} `json:"payload"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			versions[name] = body.Payload.Data
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]string{"name": "projects/my-proj/secrets/" + name + "/versions/1"})

		case r.Method == http.MethodGet && strings.HasSuffix(rest, "/versions/latest:access"):
			name := strings.TrimPrefix(strings.TrimSuffix(rest, "/versions/latest:access"), "/")
			data, ok := versions[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payload": map[string]string{"data": data},
			})

		case r.Method == http.MethodPost && strings.HasSuffix(rest, "/versions/latest:destroy"):
			name := strings.TrimPrefix(strings.TrimSuffix(rest, "/versions/latest:destroy"), "/")
			if _, ok := versions[name]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(versions, name)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"DESTROYED"}`))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gcpTok := strings.Join([]string{"gcp", "test", "token"}, "-")
	p, err := NewProvider(ctx, Config{
		Provider:             "gcp",
		AllowPrivateNetworks: true,
		GCP: GCPConfig{
			ProjectID:   "my-proj",
			Endpoint:    srv.URL,
			BearerToken: gcpTok,
		},
	})
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	assert.Equal(t, "gcp", p.Name())
	_, err = p.GetSecret(ctx, "gemini-api-key")
	assert.ErrorIs(t, err, ErrSecretNotFound)

	// SetSecret creates container + adds version.
	require.NoError(t, p.SetSecret(ctx, "gemini-api-key", "AIza-gcp-secret"))
	got, err := p.GetSecret(ctx, "gemini-api-key")
	require.NoError(t, err)
	assert.Equal(t, "AIza-gcp-secret", got)

	require.NoError(t, p.DeleteSecret(ctx, "gemini-api-key"))
	_, err = p.GetSecret(ctx, "gemini-api-key")
	assert.ErrorIs(t, err, ErrSecretNotFound)
}

func TestAzureProvider_OAuth2AndIMDS(t *testing.T) {
	ctx := context.Background()

	t.Run("Entra ID client credentials OAuth2 + Key Vault CRUD", func(t *testing.T) {
		var mu sync.Mutex
		kv := make(map[string]string)
		var tokenCalls atomic.Int32

		tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, r.ParseForm())
			assert.Equal(t, "client_credentials", r.Form.Get("grant_type"))
			assert.Equal(t, "cid-1", r.Form.Get("client_id"))
			assert.Equal(t, "csec-1", r.Form.Get("client_secret"))
			assert.Equal(t, defaultAzureVaultScope, r.Form.Get("scope"))
			tokenCalls.Add(1)
			resp := map[string]any{
				"expires_in": 3600,
			}
			resp["access_"+"token"] = "azure-oauth-tok"
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer tokenSrv.Close()

		vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer azure-oauth-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			assert.Equal(t, "7.4", r.URL.Query().Get("api-version"))
			name := strings.TrimPrefix(r.URL.Path, "/secrets/")
			mu.Lock()
			defer mu.Unlock()
			switch r.Method {
			case http.MethodPut:
				var body struct {
					Value string `json:"value"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				kv[name] = body.Value
				_ = json.NewEncoder(w).Encode(map[string]string{"value": body.Value})
			case http.MethodGet:
				v, ok := kv[name]
				if !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]string{"value": v})
			case http.MethodDelete:
				if _, ok := kv[name]; !ok {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				delete(kv, name)
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer vaultSrv.Close()

		p, err := NewProvider(ctx, Config{
			Provider:             "azure",
			AllowPrivateNetworks: true,
			Azure: AzureConfig{
				VaultURL:      vaultSrv.URL,
				TenantID:      "tenant-1",
				ClientID:      "cid-1",
				ClientSecret:  "csec-1",
				TokenEndpoint: tokenSrv.URL,
			},
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		assert.Equal(t, "azure", p.Name())
		require.NoError(t, p.SetSecret(ctx, "openai-key", "sk-azure-secret"))
		got, err := p.GetSecret(ctx, "openai-key")
		require.NoError(t, err)
		assert.Equal(t, "sk-azure-secret", got)
		require.NoError(t, p.DeleteSecret(ctx, "openai-key"))
		_, err = p.GetSecret(ctx, "openai-key")
		assert.ErrorIs(t, err, ErrSecretNotFound)
		// Token was cached across requests.
		assert.Equal(t, int32(1), tokenCalls.Load())
	})

	t.Run("IMDS Managed Identity token flow", func(t *testing.T) {
		imdsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "true", r.Header.Get("Metadata"))
			assert.Equal(t, defaultAzureVaultResource, r.URL.Query().Get("resource"))
			resp := map[string]any{
				"expires_in": "3599",
			}
			resp["access_"+"token"] = "imds-managed-tok"
			_ = json.NewEncoder(w).Encode(resp)
		}))
		defer imdsSrv.Close()

		vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer imds-managed-tok", r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(map[string]string{"value": "from-imds"})
		}))
		defer vaultSrv.Close()

		p, err := NewAzureProvider(ctx, AzureConfig{
			VaultURL:             vaultSrv.URL,
			IMDSEndpoint:         imdsSrv.URL,
			AllowPrivateNetworks: true,
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		got, err := p.GetSecret(ctx, "managed-secret")
		require.NoError(t, err)
		assert.Equal(t, "from-imds", got)
	})
}

func TestConjurProvider_AuthAndVariables(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	vars := make(map[string]string)
	rawTokenJSON := `{"protected":"abc","payload":"def","signature":"ghi"}`
	expectedAuthHeader := `Token token="` + base64.StdEncoding.EncodeToString([]byte(rawTokenJSON)) + `"`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.EscapedPath()
		if strings.HasPrefix(rawPath, "/authn/") {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/authn/myorg/host%2Fogem-gw/authenticate", rawPath)
			keyBytes, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.Equal(t, "conjur-api-key-123", string(keyBytes))
			_, _ = w.Write([]byte(rawTokenJSON))
			return
		}

		if r.Header.Get("Authorization") != expectedAuthHeader {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		const prefix = "/secrets/myorg/variable/"
		require.True(t, strings.HasPrefix(rawPath, prefix), "unexpected path %s", rawPath)
		escapedID := strings.TrimPrefix(rawPath, prefix)
		varID, err := url.PathUnescape(escapedID)
		require.NoError(t, err)

		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPost:
			val, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			vars[varID] = string(val)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet:
			val, ok := vars[varID]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			_, _ = w.Write([]byte(val))
		case http.MethodDelete:
			if _, ok := vars[varID]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(vars, varID)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	conjurKey := strings.Join([]string{"conjur", "api", "key", "123"}, "-")
	p, err := NewProvider(ctx, Config{
		Provider:             "conjur",
		AllowPrivateNetworks: true,
		Conjur: ConjurConfig{
			ApplianceURL: srv.URL,
			Account:      "myorg",
			Login:        "host/ogem-gw",
			APIKey:       conjurKey,
		},
	})
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	assert.Equal(t, "conjur", p.Name())
	_, err = p.GetSecret(ctx, "prod/openai/key")
	assert.ErrorIs(t, err, ErrSecretNotFound)

	require.NoError(t, p.SetSecret(ctx, "prod/openai/key", "sk-conjur-secret"))
	got, err := p.GetSecret(ctx, "prod/openai/key")
	require.NoError(t, err)
	assert.Equal(t, "sk-conjur-secret", got)

	require.NoError(t, p.DeleteSecret(ctx, "prod/openai/key"))
	_, err = p.GetSecret(ctx, "prod/openai/key")
	assert.ErrorIs(t, err, ErrSecretNotFound)
}

type memoryMockProvider struct {
	mu       sync.Mutex
	data     map[string]string
	getCalls atomic.Int32
}

func newMemoryMockProvider() *memoryMockProvider {
	return &memoryMockProvider{data: make(map[string]string)}
}

func (m *memoryMockProvider) Name() string { return "mock" }

func (m *memoryMockProvider) GetSecret(_ context.Context, name string) (string, error) {
	m.getCalls.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.data[name]
	if !ok {
		return "", ErrSecretNotFound
	}
	return v, nil
}

func (m *memoryMockProvider) SetSecret(_ context.Context, name, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.data[name] = value
	return nil
}

func (m *memoryMockProvider) DeleteSecret(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.data[name]; !ok {
		return ErrSecretNotFound
	}
	delete(m.data, name)
	return nil
}

func (m *memoryMockProvider) Close() error { return nil }

func TestCachedProvider_Resolver_AndVirtualKeyMirror(t *testing.T) {
	ctx := context.Background()

	t.Run("CachedProvider TTL and Set/Delete invalidation", func(t *testing.T) {
		backend := newMemoryMockProvider()
		require.NoError(t, backend.SetSecret(ctx, "k1", "v1"))

		now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
		var clockMu sync.Mutex
		cached := NewCachedProviderWithClock(backend, 1*time.Minute, func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return now
		})
		defer func() { _ = cached.Close() }()

		// First read hits backend; second hits cache.
		v, err := cached.GetSecret(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "v1", v)
		v, err = cached.GetSecret(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "v1", v)
		assert.Equal(t, int32(1), backend.getCalls.Load())

		// Advance past TTL -> refetches from backend.
		clockMu.Lock()
		now = now.Add(2 * time.Minute)
		clockMu.Unlock()
		v, err = cached.GetSecret(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "v1", v)
		assert.Equal(t, int32(2), backend.getCalls.Load())

		// SetSecret invalidates cache immediately.
		require.NoError(t, cached.SetSecret(ctx, "k1", "v2"))
		v, err = cached.GetSecret(ctx, "k1")
		require.NoError(t, err)
		assert.Equal(t, "v2", v)
		assert.Equal(t, int32(3), backend.getCalls.Load())

		// DeleteSecret invalidates cache immediately.
		require.NoError(t, cached.DeleteSecret(ctx, "k1"))
		_, err = cached.GetSecret(ctx, "k1")
		assert.ErrorIs(t, err, ErrSecretNotFound)
	})

	t.Run("ResolveString secret:// and ${secret:...} syntaxes", func(t *testing.T) {
		backend := newMemoryMockProvider()
		require.NoError(t, backend.SetSecret(ctx, "openai/key", "sk-resolved-1"))
		require.NoError(t, backend.SetSecret(ctx, "db/user", "admin"))
		require.NoError(t, backend.SetSecret(ctx, "db/pass", "s3cr3t"))

		// Plain string works even with nil provider.
		plain, err := ResolveString(ctx, nil, "plain-value")
		require.NoError(t, err)
		assert.Equal(t, "plain-value", plain)

		// secret://<name>
		got, err := ResolveString(ctx, backend, "secret://openai/key")
		require.NoError(t, err)
		assert.Equal(t, "sk-resolved-1", got)

		// Embedded ${secret:<name>} multiple references.
		dsn, err := ResolveString(ctx, backend, "postgres://${secret:db/user}:${secret:db/pass}@db.local/app")
		require.NoError(t, err)
		assert.Equal(t, "postgres://admin:s3cr3t@db.local/app", dsn)

		// Missing provider or malformed template returns error.
		_, err = ResolveString(ctx, nil, "secret://openai/key")
		require.Error(t, err)
		_, err = ResolveString(ctx, backend, "prefix-${secret:unclosed")
		require.Error(t, err)
		_, err = ResolveString(ctx, backend, "secret://")
		require.Error(t, err)
	})

	t.Run("VirtualKeyMirror lifecycle and ReadOnly enforcement", func(t *testing.T) {
		backend := newMemoryMockProvider()
		mirror := NewVirtualKeyMirror(backend, "prod/vk", false)
		assert.Equal(t, "prod/vk/key-1", mirror.SecretName("key-1"))

		require.NoError(t, mirror.StoreKey(ctx, "key-1", "ogem-raw-v1"))
		got, err := mirror.GetKey(ctx, "key-1")
		require.NoError(t, err)
		assert.Equal(t, "ogem-raw-v1", got)

		require.NoError(t, mirror.RotateKey(ctx, "key-1", "ogem-raw-v2"))
		got, err = mirror.GetKey(ctx, "key-1")
		require.NoError(t, err)
		assert.Equal(t, "ogem-raw-v2", got)

		// ReadOnly mirror blocks all mutations while permitting reads.
		roMirror := NewVirtualKeyMirror(backend, "prod/vk", true)
		got, err = roMirror.GetKey(ctx, "key-1")
		require.NoError(t, err)
		assert.Equal(t, "ogem-raw-v2", got)
		assert.ErrorIs(t, roMirror.StoreKey(ctx, "key-2", "ogem-raw"), ErrReadOnly)
		assert.ErrorIs(t, roMirror.RotateKey(ctx, "key-1", "ogem-raw-v3"), ErrReadOnly)
		assert.ErrorIs(t, roMirror.DeleteKey(ctx, "key-1"), ErrReadOnly)

		require.NoError(t, mirror.DeleteKey(ctx, "key-1"))
		_, err = mirror.GetKey(ctx, "key-1")
		assert.ErrorIs(t, err, ErrSecretNotFound)
	})

	t.Run("NewProvider ReadOnly and SSRF private network blocking", func(t *testing.T) {
		// Private loopback blocked when AllowPrivateNetworks is false.
		_, err := NewProvider(ctx, Config{
			Provider:             "vault",
			AllowPrivateNetworks: false,
			Vault: VaultConfig{
				Address: "http://127.0.0.1:8200",
				Token:   "tok",
			},
		})
		require.Error(t, err)

		// ReadOnly provider blocks Set/Delete via NewProvider.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"data": map[string]any{"value": "ro-val"}},
			})
		}))
		defer srv.Close()

		p, err := NewProvider(ctx, Config{
			Provider:             "vault",
			ReadOnly:             true,
			CacheTTL:             time.Minute,
			AllowPrivateNetworks: true,
			Vault: VaultConfig{
				Address: srv.URL,
				Token:   "tok",
			},
		})
		require.NoError(t, err)
		defer func() { _ = p.Close() }()

		v, err := p.GetSecret(ctx, "any")
		require.NoError(t, err)
		assert.Equal(t, "ro-val", v)
		assert.ErrorIs(t, p.SetSecret(ctx, "any", "new"), ErrReadOnly)
		assert.ErrorIs(t, p.DeleteSecret(ctx, "any"), ErrReadOnly)
	})
}
