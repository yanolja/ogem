package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/extension"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/tenancy"
)

func TestProviderCredentials_ProxyHeadersPrefixExcludedModelsAndFailover(t *testing.T) {
	// Upstream #1 (primary credential): verifies stripped model, custom header, API key; supports toggling 429.
	var (
		primaryCalls     atomic.Int32
		primaryReturn429 atomic.Bool
		primaryMu        sync.Mutex
		primaryModels    []string
		primaryHeaders   []string
		primaryAuths     []string
	)
	upstreamPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(rawBody, &payload)

		primaryMu.Lock()
		primaryModels = append(primaryModels, payload.Model)
		primaryHeaders = append(primaryHeaders, r.Header.Get("X-Account-Tag"))
		primaryAuths = append(primaryAuths, r.Header.Get("Authorization"))
		primaryMu.Unlock()

		if primaryReturn429.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"rate limited primary","type":"rate_limit_error","code":"rate_limit_exceeded"}}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-primary",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   payload.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok-from-primary:" + payload.Model},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 4, "total_tokens": 9},
		})
	}))
	defer upstreamPrimary.Close()

	// Upstream #2 (backup credential): receives excluded_models traffic and 429 failover traffic.
	var (
		backupCalls   atomic.Int32
		backupMu      sync.Mutex
		backupModels  []string
		backupHeaders []string
		backupAuths   []string
	)
	upstreamBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupCalls.Add(1)
		rawBody, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(rawBody, &payload)

		backupMu.Lock()
		backupModels = append(backupModels, payload.Model)
		backupHeaders = append(backupHeaders, r.Header.Get("X-Account-Tag"))
		backupAuths = append(backupAuths, r.Header.Get("Authorization"))
		backupMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-backup",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   payload.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok-from-backup:" + payload.Model},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 4, "total_tokens": 9},
		})
	}))
	defer upstreamBackup.Close()

	// Real HTTP forward proxy server for primary credential's proxy_url isolation.
	var (
		proxyHits     atomic.Int32
		proxyAuthSeen atomic.Value
	)
	forwardProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		proxyAuthSeen.Store(r.Header.Get("Proxy-Authorization"))

		targetURL := r.URL.String()
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "http://" + r.Host + r.URL.RequestURI()
		}
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "proxy read error", http.StatusBadGateway)
			return
		}
		// #nosec G704 -- local httptest forward proxy forwarding only to local httptest upstream
		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			http.Error(w, "proxy request error", http.StatusBadGateway)
			return
		}
		for k, vals := range r.Header {
			if strings.EqualFold(k, "Proxy-Authorization") || strings.EqualFold(k, "Proxy-Connection") {
				continue
			}
			for _, v := range vals {
				outReq.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultTransport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, "proxy upstream error", http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()

		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer forwardProxy.Close()

	parsedProxyURL, err := url.Parse(forwardProxy.URL)
	require.NoError(t, err)
	proxyWithAuth := fmt.Sprintf("http://proxyuser:supersecretpass@%s", parsedProxyURL.Host)

	// Compat preset upstream (deepseek) to verify compat.NewEndpointWithCredentials wiring alongside native openai.
	compatUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		var payload struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(rawBody, &payload)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-deepseek",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   payload.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok-from-compat:" + r.Header.Get("X-Compat-Cred")},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
		})
	}))
	defer compatUpstream.Close()

	// #nosec G101 -- synthetic test-only credentials
	const (
		masterKey     = "sk-ogem-master-credpool-test"
		primaryAPIKey = "sk-primary-secret-key-1111"
		backupAPIKey  = "sk-backup-secret-key-2222"
		compatAPIKey  = "sk-deepseek-secret-key-3333"
	)

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		MasterApiKey:         masterKey,
		FileStorageDir:       t.TempDir(),
		CredentialStrategy:   "fill_first",
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "vip/gpt-4o", MaxRequestsPerMinute: 600000},
							{Name: "vip/excluded-model", MaxRequestsPerMinute: 600000},
						},
					},
				},
			},
			"deepseek": {
				Regions: map[string]*ogem.RegionStatus{
					"deepseek": {
						Models: []*ogem.SupportedModel{
							{Name: "deepseek-chat", MaxRequestsPerMinute: 600000},
						},
					},
				},
			},
		},
		ProviderCredentials: map[string][]provider.CredentialConfig{
			"openai": {
				{
					ID:             "cred-primary",
					APIKey:         primaryAPIKey,
					BaseURL:        upstreamPrimary.URL + "/v1",
					ProxyURL:       proxyWithAuth,
					Priority:       1,
					Prefix:         "vip/",
					ExcludedModels: []string{"excluded-*"},
					Headers: map[string]string{
						"X-Account-Tag": "primary-account",
					},
				},
				{
					ID:       "cred-backup",
					APIKey:   backupAPIKey,
					BaseURL:  upstreamBackup.URL + "/v1",
					Priority: 2,
					Prefix:   "vip/",
					Headers: map[string]string{
						"X-Account-Tag": "backup-account",
					},
				},
			},
			"deepseek": {
				{
					ID:       "ds-primary",
					APIKey:   compatAPIKey,
					BaseURL:  compatUpstream.URL + "/v1",
					Priority: 1,
					// #nosec G101 -- synthetic test header value
					Headers: map[string]string{
						"X-Compat-Cred": "ds-hdr-ok",
					},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	m := http.NewServeMux()
	proxy.RegisterControlPlaneRoutes(m)
	m.HandleFunc("/v1/chat/completions", proxy.HandleChatCompletions)

	// 1. Primary credential handles "vip/gpt-4o" via HTTP forward proxy with prefix stripped & custom header.
	rec1 := doJSONRequest(t, m, http.MethodPost, "/v1/chat/completions", "", map[string]any{
		"model":    "vip/gpt-4o",
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
	}, nil)
	require.Equal(t, http.StatusOK, rec1.Code, rec1.Body.String())
	assert.Contains(t, rec1.Body.String(), "ok-from-primary:gpt-4o")
	assert.GreaterOrEqual(t, proxyHits.Load(), int32(1), "primary credential must route through configured proxy_url")
	expectedProxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("proxyuser:supersecretpass"))
	assert.Equal(t, expectedProxyAuth, proxyAuthSeen.Load())

	primaryMu.Lock()
	require.Len(t, primaryModels, 1)
	assert.Equal(t, "gpt-4o", primaryModels[0], "credential prefix must be stripped before reaching upstream")
	assert.Equal(t, "primary-account", primaryHeaders[0])
	assert.Equal(t, "Bearer "+primaryAPIKey, primaryAuths[0])
	primaryMu.Unlock()

	// 2. excluded_models on primary forces routing directly to backup credential without touching primary.
	rec2 := doJSONRequest(t, m, http.MethodPost, "/v1/chat/completions", "", map[string]any{
		"model":    "vip/excluded-model",
		"messages": []map[string]any{{"role": "user", "content": "excluded test"}},
	}, nil)
	require.Equal(t, http.StatusOK, rec2.Code, rec2.Body.String())
	assert.Contains(t, rec2.Body.String(), "ok-from-backup:excluded-model")
	assert.Equal(t, int32(1), primaryCalls.Load(), "excluded model must bypass primary credential")
	assert.Equal(t, int32(1), backupCalls.Load())

	backupMu.Lock()
	require.Len(t, backupModels, 1)
	assert.Equal(t, "excluded-model", backupModels[0])
	assert.Equal(t, "backup-account", backupHeaders[0])
	assert.Equal(t, "Bearer "+backupAPIKey, backupAuths[0])
	backupMu.Unlock()

	// 3. HTTP 429 on primary triggers model-scoped cooldown + automatic in-pool failover to backup credential.
	primaryReturn429.Store(true)
	rec3 := doJSONRequest(t, m, http.MethodPost, "/v1/chat/completions", "", map[string]any{
		"model":    "vip/gpt-4o",
		"messages": []map[string]any{{"role": "user", "content": "failover test"}},
	}, nil)
	require.Equal(t, http.StatusOK, rec3.Code, rec3.Body.String())
	assert.Contains(t, rec3.Body.String(), "ok-from-backup:gpt-4o")
	assert.Equal(t, int32(2), primaryCalls.Load())
	assert.Equal(t, int32(2), backupCalls.Load())

	// Subsequent request for "vip/gpt-4o" skips cooled-down primary directly to backup.
	rec4 := doJSONRequest(t, m, http.MethodPost, "/v1/chat/completions", "", map[string]any{
		"model":    "vip/gpt-4o",
		"messages": []map[string]any{{"role": "user", "content": "cooldown verify"}},
	}, nil)
	require.Equal(t, http.StatusOK, rec4.Code, rec4.Body.String())
	assert.Contains(t, rec4.Body.String(), "ok-from-backup:gpt-4o")
	assert.Equal(t, int32(2), primaryCalls.Load(), "cooled-down primary must not be called again during cooldown")
	assert.Equal(t, int32(3), backupCalls.Load())

	// 4. Compat preset ("deepseek") wired via compat.NewEndpointWithCredentials sends custom header.
	recCompat := doJSONRequest(t, m, http.MethodPost, "/v1/chat/completions", "", map[string]any{
		"model":    "deepseek-chat",
		"messages": []map[string]any{{"role": "user", "content": "compat test"}},
	}, nil)
	require.Equal(t, http.StatusOK, recCompat.Code, recCompat.Body.String())
	assert.Contains(t, recCompat.Body.String(), "ok-from-compat:ds-hdr-ok")

	// 5. GET /admin/api/routing/credentials enforces RBAC and returns masked snapshots without raw secrets.
	recUnauth := doJSONRequest(t, m, http.MethodGet, "/admin/api/routing/credentials", "", nil, nil)
	assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)

	recCreds := doJSONRequest(t, m, http.MethodGet, "/admin/api/routing/credentials", masterKey, nil, nil)
	require.Equal(t, http.StatusOK, recCreds.Code, recCreds.Body.String())

	rawCredsJSON := recCreds.Body.String()
	assert.NotContains(t, rawCredsJSON, primaryAPIKey, "raw primary API key must never be exposed")
	assert.NotContains(t, rawCredsJSON, backupAPIKey, "raw backup API key must never be exposed")
	assert.NotContains(t, rawCredsJSON, compatAPIKey, "raw compat API key must never be exposed")
	assert.NotContains(t, rawCredsJSON, "supersecretpass", "proxy password must never be exposed")

	var credsResp struct {
		Pools map[string][]provider.CredentialSnapshot `json:"pools"`
		Count int                                      `json:"count"`
	}
	require.NoError(t, json.Unmarshal(recCreds.Body.Bytes(), &credsResp))
	assert.Equal(t, 3, credsResp.Count)
	require.Len(t, credsResp.Pools["openai"], 2)
	require.Len(t, credsResp.Pools["deepseek"], 1)

	byID := make(map[string]provider.CredentialSnapshot, 2)
	for _, snap := range credsResp.Pools["openai"] {
		byID[snap.ID] = snap
	}
	primarySnap := byID["cred-primary"]
	assert.Equal(t, provider.MaskCredentialKey(primaryAPIKey), primarySnap.MaskedAPIKey)
	assert.Equal(t, provider.RedactProxyURL(proxyWithAuth), primarySnap.ProxyURL)
	assert.NotContains(t, primarySnap.ProxyURL, "supersecretpass")
	assert.Equal(t, "vip/", primarySnap.Prefix)
	assert.Equal(t, []string{"excluded-*"}, primarySnap.ExcludedModels)
	assert.GreaterOrEqual(t, primarySnap.FailureCount, int64(1))
	assert.NotEmpty(t, primarySnap.ModelCooldowns, "primary credential must record model-scoped cooldown after 429")

	backupSnap := byID["cred-backup"]
	assert.Equal(t, provider.MaskCredentialKey(backupAPIKey), backupSnap.MaskedAPIKey)
	assert.GreaterOrEqual(t, backupSnap.SuccessCount, int64(3))
}

func TestSQLStoreAtRestEncryption_EndToEndAndReload(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "encrypted.db")
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	keyRaw := make([]byte, 32)
	_, err := rand.Read(keyRaw)
	require.NoError(t, err)
	encKeyB64 := base64.StdEncoding.EncodeToString(keyRaw)

	// #nosec G101 -- synthetic test-only keys
	const (
		masterKey = "sk-ogem-master-enc-test"
		apiKey    = "sk-ogem-api-enc-test"
	)

	writeConfig := func(retryInterval string, useSecurityFallback bool) {
		var yamlBody string
		if useSecurityFallback {
			yamlBody = fmt.Sprintf(`
port: 8080
retry_interval: %q
enable_virtual_keys: true
file_storage_dir: %q
database:
  driver: sqlite
  dsn: %q
security:
  enabled: true
  encryption:
    enabled: true
    algorithm: AES-256-GCM
    key: %q
`, retryInterval, filepath.Join(tmpDir, "files"), dbPath, encKeyB64)
		} else {
			yamlBody = fmt.Sprintf(`
port: 8080
retry_interval: %q
enable_virtual_keys: true
file_storage_dir: %q
database:
  driver: sqlite
  dsn: %q
encryption:
  enabled: true
  algorithm: AES-256-GCM
  key: %q
`, retryInterval, filepath.Join(tmpDir, "files"), dbPath, encKeyB64)
		}
		require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))
	}

	t.Setenv("MASTER_API_KEY", masterKey)
	t.Setenv("OPEN_GEMINI_API_KEY", apiKey)
	writeConfig("1m", false)

	cfg, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
	require.NoError(t, err)

	sm, cleanup := state.NewMemoryManager(16 << 20)
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()
	proxy.SetConfigPath(cfgPath)

	require.NotNil(t, proxy.SQLStore())
	require.NotNil(t, proxy.FieldEncryptor())

	m := http.NewServeMux()
	proxy.RegisterControlPlaneRoutes(m)
	m.HandleFunc("/auth/me", proxy.HandleAuthMe)

	// 1. Create Org via HTTP API with sensitive metadata.
	recOrg := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", masterKey, map[string]any{
		"name": "Encrypted Org",
		// #nosec G101 -- synthetic test metadata value
		"metadata": map[string]string{"billing_secret": "acct-secret-998877"},
	}, nil)
	require.Equal(t, http.StatusCreated, recOrg.Code, recOrg.Body.String())
	var orgResp store.Organization
	require.NoError(t, json.Unmarshal(recOrg.Body.Bytes(), &orgResp))
	require.NotEmpty(t, orgResp.ID)

	// 2. Create Virtual Key via HTTP API with sensitive metadata.
	recKey := doJSONRequest(t, m, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{
		"name":     "encrypted-prod-key",
		"org_id":   orgResp.ID,
		"metadata": map[string]string{"owner_token": "sensitive-owner-445566"},
	}, nil)
	require.Equal(t, http.StatusOK, recKey.Code, recKey.Body.String())
	var keyResp auth.KeyResponse
	require.NoError(t, json.Unmarshal(recKey.Body.Bytes(), &keyResp))
	require.NotEmpty(t, keyResp.ID)
	require.NotEmpty(t, keyResp.Key)

	// 3. Read raw SQLite rows directly via database/sql asserting AES-256-GCM "enc:v1:" ciphertext and zero plaintext.
	rawDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	defer func() { _ = rawDB.Close() }()

	var rawKeyEnc, rawKeyMeta string
	require.NoError(t, rawDB.QueryRow(`SELECT key_enc_or_raw, metadata FROM virtual_keys WHERE id = ?`, keyResp.ID).Scan(&rawKeyEnc, &rawKeyMeta))
	assert.True(t, strings.HasPrefix(rawKeyEnc, "enc:v1:"), "virtual key secret must be encrypted at rest, got %q", rawKeyEnc)
	assert.NotContains(t, rawKeyEnc, keyResp.Key, "raw virtual key plaintext must not appear in SQLite")
	assert.True(t, strings.HasPrefix(rawKeyMeta, "enc:v1:"), "virtual key metadata must be encrypted at rest, got %q", rawKeyMeta)
	assert.NotContains(t, rawKeyMeta, "sensitive-owner-445566")

	var rawOrgMeta string
	require.NoError(t, rawDB.QueryRow(`SELECT metadata FROM organizations WHERE id = ?`, orgResp.ID).Scan(&rawOrgMeta))
	assert.True(t, strings.HasPrefix(rawOrgMeta, "enc:v1:"), "org metadata must be encrypted at rest, got %q", rawOrgMeta)
	assert.NotContains(t, rawOrgMeta, "acct-secret-998877")

	// 4. Validate virtual key & fetch Org transparently through HTTP API.
	validatedVK, err := proxy.AuthManager().GetKeyByValue(context.Background(), keyResp.Key)
	require.NoError(t, err)
	require.NotNil(t, validatedVK)
	assert.Equal(t, keyResp.ID, validatedVK.ID)
	assert.Equal(t, "sensitive-owner-445566", validatedVK.Metadata["owner_token"])

	recMe := doJSONRequest(t, m, http.MethodGet, "/auth/me", keyResp.Key, nil, nil)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
	assert.Contains(t, recMe.Body.String(), `"authenticated":true`)

	recGetOrg := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+orgResp.ID, masterKey, nil, nil)
	require.Equal(t, http.StatusOK, recGetOrg.Code, recGetOrg.Body.String())
	var fetchedOrg store.Organization
	require.NoError(t, json.Unmarshal(recGetOrg.Body.Bytes(), &fetchedOrg))
	assert.Equal(t, "acct-secret-998877", fetchedOrg.Metadata["billing_secret"])

	// 5. Hot-reload via security.encryption fallback (top-level encryption omitted) and verify encryption stays live.
	writeConfig("2m", true)
	require.NoError(t, proxy.Reload(context.Background()))
	require.NotNil(t, proxy.FieldEncryptor())

	recOrg2 := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", masterKey, map[string]any{
		"name": "Post-Reload Org",
		// #nosec G101 -- synthetic test metadata value
		"metadata": map[string]string{"billing_secret": "post-reload-secret-777"},
	}, nil)
	require.Equal(t, http.StatusCreated, recOrg2.Code, recOrg2.Body.String())
	var org2 store.Organization
	require.NoError(t, json.Unmarshal(recOrg2.Body.Bytes(), &org2))

	var rawOrg2Meta string
	require.NoError(t, rawDB.QueryRow(`SELECT metadata FROM organizations WHERE id = ?`, org2.ID).Scan(&rawOrg2Meta))
	assert.True(t, strings.HasPrefix(rawOrg2Meta, "enc:v1:"), "post-reload org metadata must remain encrypted at rest")
	assert.NotContains(t, rawOrg2Meta, "post-reload-secret-777")

	recGetOrg2 := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+org2.ID, masterKey, nil, nil)
	require.Equal(t, http.StatusOK, recGetOrg2.Code, recGetOrg2.Body.String())
	var fetchedOrg2 store.Organization
	require.NoError(t, json.Unmarshal(recGetOrg2.Body.Bytes(), &fetchedOrg2))
	assert.Equal(t, "post-reload-secret-777", fetchedOrg2.Metadata["billing_secret"])

	// Existing virtual key written before reload still validates cleanly after reload.
	recMeAfter := doJSONRequest(t, m, http.MethodGet, "/auth/me", keyResp.Key, nil, nil)
	require.Equal(t, http.StatusOK, recMeAfter.Code, recMeAfter.Body.String())
}

func TestJWTExternalAuth_RBACAndTenancySessionTimeout(t *testing.T) {
	// #nosec G101 -- synthetic test-only HMAC signing secret
	const (
		jwtSecret   = "jwt-integration-hmac-secret-32-bytes!"
		jwtIssuer   = "ogem-jwt-e2e"
		jwtAudience = "ogem-api"
	)

	// Register an extension.Current().Authenticate hook alongside cfg.JWT to verify composition never clobbers it.
	// #nosec G101 -- synthetic test bearer token
	const extHostToken = "ext-host-console-token"
	extension.Register(extension.Hooks{
		Authenticate: func(_ *http.Request, token string) (*auth.VirtualKey, bool) {
			if token == extHostToken {
				return &auth.VirtualKey{
					ID:       "ext:host-user",
					Name:     "Host Console User",
					OrgID:    "org-ext",
					IsActive: true,
					Metadata: map[string]string{
						auth.MetaAuthMethod:   auth.ExternalAuthMethod,
						auth.MetaExternalUser: "host-user",
						auth.MetaExternalOrg:  "org-ext",
						"rbac_role":           string(auth.RBACViewer),
					},
				}, true
			}
			return nil, false
		},
	})
	t.Cleanup(func() { extension.Register(extension.Hooks{}) })

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		FileStorageDir: t.TempDir(),
		JWT: &auth.JWTConfig{
			Algorithm:       "HS256",
			SecretKey:       jwtSecret,
			Issuer:          jwtIssuer,
			Audience:        jwtAudience,
			TokenExpiration: 2 * time.Hour,
		},
	}
	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	require.NotNil(t, proxy.JWTManager())

	now := time.Now().UTC()
	signHS256 := func(iat time.Time, roles []string) string {
		claims := &auth.JWTClaims{
			UserID:       "user-jwt-42",
			Email:        "alice@acme.test",
			Username:     "alice",
			Roles:        roles,
			TeamID:       "team-eng",
			Organization: "org-acme",
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    jwtIssuer,
				Subject:   "user-jwt-42",
				Audience:  []string{jwtAudience},
				IssuedAt:  jwt.NewNumericDate(iat),
				NotBefore: jwt.NewNumericDate(iat),
				ExpiresAt: jwt.NewNumericDate(now.Add(1 * time.Hour)),
			},
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
		signed, signErr := tok.SignedString([]byte(jwtSecret))
		require.NoError(t, signErr)
		return signed
	}

	freshJWT := signHS256(now.Add(-2*time.Minute), []string{"org_admin"})
	staleSessionJWT := signHS256(now.Add(-30*time.Minute), []string{"org_admin"})

	// 1. Extension hook is tried first and NEVER clobbered when cfg.JWT is configured.
	extReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	extReq.Header.Set("Authorization", "Bearer ext-host-console-token")
	extID, extDec := proxy.getAuthGate().Authenticate(extReq)
	require.Equal(t, auth.DecisionAllow, extDec)
	assert.Equal(t, "ext:host-user", extID.KeyID())

	// 2. Fresh HS256 JWT falls through extension hook to JWTManager.ExternalAuthenticator() -> RBAC principal.
	jwtReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	jwtReq.Header.Set("Authorization", "Bearer "+freshJWT)
	jwtID, jwtDec := proxy.getAuthGate().Authenticate(jwtReq)
	require.Equal(t, auth.DecisionAllow, jwtDec)

	principal := auth.PrincipalFromIdentity(jwtID)
	require.NotNil(t, principal)
	assert.Equal(t, auth.RBACOrgAdmin, principal.Role)
	assert.Equal(t, "org-acme", principal.OrgID)
	assert.Equal(t, "team-eng", principal.TeamID)

	policy := auth.NewDefaultRBACPolicy()
	assert.True(t, policy.HasPermission(principal.Role, auth.PermKeysWrite))
	assert.False(t, policy.HasPermission(principal.Role, auth.PermConfigReload))

	// /auth/me surfaces JWT principal role & auth_method.
	recMe := httptest.NewRecorder()
	proxy.HandleAuthMe(recMe, jwtReq)
	require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
	assert.Contains(t, recMe.Body.String(), `"authenticated":true`)
	assert.Contains(t, recMe.Body.String(), `"role":"org_admin"`)
	assert.Contains(t, recMe.Body.String(), `"auth_method":"jwt"`)

	// 3. TenantEnforcementMiddleware allows fresh JWT session_iat and rejects stale JWT session age with 401.
	logger := zap.NewNop().Sugar()
	tenantMgr, err := tenancy.NewTenantManager(tenancy.DefaultTenantConfig(), nil, nil, logger)
	require.NoError(t, err)
	defer tenantMgr.Stop()

	tenant := &tenancy.Tenant{
		ID:     "org-acme",
		Name:   "Acme Corp",
		Type:   tenancy.TenantTypeEnterprise,
		Status: tenancy.TenantStatusActive,
		Security: &tenancy.TenantSecurity{
			SessionTimeout: 10 * time.Minute,
		},
	}
	require.NoError(t, tenantMgr.CreateTenant(context.Background(), tenant))

	enforcement := tenancy.NewTenantEnforcementMiddleware(tenantMgr, logger)
	protected := proxy.getAuthGate().Middleware(func(w http.ResponseWriter, r *http.Request) {
		ctx := tenancy.WithTenantContext(r.Context(), &tenancy.TenantContext{
			Tenant: tenant,
			UserID: auth.IdentityFromContext(r.Context()).KeyID(),
		})
		enforcement.Middleware()(http.HandlerFunc(func(w2 http.ResponseWriter, _ *http.Request) {
			w2.WriteHeader(http.StatusOK)
		})).ServeHTTP(w, r.WithContext(ctx))
	})

	reqFresh := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqFresh.Header.Set("Authorization", "Bearer "+freshJWT)
	recFresh := httptest.NewRecorder()
	protected(recFresh, reqFresh)
	assert.Equal(t, http.StatusOK, recFresh.Code, recFresh.Body.String())

	reqStale := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqStale.Header.Set("Authorization", "Bearer "+staleSessionJWT)
	recStale := httptest.NewRecorder()
	protected(recStale, reqStale)
	assert.Equal(t, http.StatusUnauthorized, recStale.Code, recStale.Body.String())
	assert.Contains(t, recStale.Body.String(), "session expired")

	// 4. Verify OIDC AuthenticateCookieRequest session_iat also integrates seamlessly with TenantEnforcementMiddleware.
	oidcNow := now
	// #nosec G101 -- synthetic test OIDC session secret
	oidcAuth, err := auth.NewOIDCAuthenticator(auth.OIDCConfig{
		Issuer:        "https://idp.acme.test",
		ClientID:      "ogem-oidc-e2e",
		RedirectURL:   "https://gw.acme.test/auth/callback",
		SessionSecret: "oidc-e2e-session-secret-32-bytes!",
		SessionTTL:    2 * time.Hour,
		Now:           func() time.Time { return oidcNow },
	})
	require.NoError(t, err)

	oidcNow = now.Add(-2 * time.Minute)
	freshOIDCCookie, err := oidcAuth.MintSessionCookie(&auth.OIDCUser{Subject: "oidc-u1", OrgID: "org-acme", Role: string(auth.RBACOrgAdmin)})
	require.NoError(t, err)

	oidcNow = now.Add(-30 * time.Minute)
	staleOIDCCookie, err := oidcAuth.MintSessionCookie(&auth.OIDCUser{Subject: "oidc-u2", OrgID: "org-acme", Role: string(auth.RBACOrgAdmin)})
	require.NoError(t, err)

	oidcNow = now
	oidcGate := auth.NewGate(auth.GateConfig{OIDCAuthenticator: oidcAuth})
	oidcProtected := oidcGate.Middleware(func(w http.ResponseWriter, r *http.Request) {
		ctx := tenancy.WithTenantContext(r.Context(), &tenancy.TenantContext{
			Tenant: tenant,
			UserID: auth.IdentityFromContext(r.Context()).KeyID(),
		})
		enforcement.Middleware()(http.HandlerFunc(func(w2 http.ResponseWriter, _ *http.Request) {
			w2.WriteHeader(http.StatusOK)
		})).ServeHTTP(w, r.WithContext(ctx))
	})

	reqOIDCFresh := httptest.NewRequest(http.MethodGet, "https://gw.acme.test/v1/models", nil)
	reqOIDCFresh.AddCookie(freshOIDCCookie)
	recOIDCFresh := httptest.NewRecorder()
	oidcProtected(recOIDCFresh, reqOIDCFresh)
	assert.Equal(t, http.StatusOK, recOIDCFresh.Code, recOIDCFresh.Body.String())

	reqOIDCStale := httptest.NewRequest(http.MethodGet, "https://gw.acme.test/v1/models", nil)
	reqOIDCStale.AddCookie(staleOIDCCookie)
	recOIDCStale := httptest.NewRecorder()
	oidcProtected(recOIDCStale, reqOIDCStale)
	assert.Equal(t, http.StatusUnauthorized, recOIDCStale.Code, recOIDCStale.Body.String())
	assert.Contains(t, recOIDCStale.Body.String(), "session expired")
}

func TestAuditLogger_ElasticsearchDestinationOnControlPlaneMutation(t *testing.T) {
	type esRecord struct {
		Method string
		Path   string
		Auth   string
		Doc    map[string]any
	}

	var (
		esMu      sync.Mutex
		esRecords []esRecord
	)
	esSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		var doc map[string]any
		_ = json.Unmarshal(raw, &doc)
		esMu.Lock()
		esRecords = append(esRecords, esRecord{
			Method: r.Method,
			Path:   r.URL.Path,
			Auth:   r.Header.Get("Authorization"),
			Doc:    doc,
		})
		esMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"result":"created"}`))
	}))
	defer esSrv.Close()

	// #nosec G101 -- synthetic test-only keys
	const (
		masterKey = "sk-ogem-master-es-audit"
		esAPIKey  = "es-audit-secret-key"
	)

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		MasterApiKey:      masterKey,
		EnableVirtualKeys: true,
		FileStorageDir:    t.TempDir(),
		AuditLog: &security.AuditConfig{
			Enabled:           true,
			MinSeverity:       security.AuditSeverityInfo,
			IncludeClientInfo: true,
			Destinations: []security.AuditDestination{
				{
					Name:                 "es-siem",
					Type:                 "elasticsearch",
					Endpoint:             esSrv.URL,
					Format:               "json",
					AllowPrivateNetworks: true,
					Options: map[string]string{
						"index":   "ogem-cp-audit",
						"api_key": esAPIKey,
					},
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	m := http.NewServeMux()
	proxy.RegisterControlPlaneRoutes(m)

	rec := doJSONRequest(t, m, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{
		"name": "es-audited-key",
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	esMu.Lock()
	defer esMu.Unlock()
	require.NotEmpty(t, esRecords, "Elasticsearch destination must receive structured audit event on POST /admin/api/keys")
	got := esRecords[0]
	assert.Equal(t, http.MethodPost, got.Method)
	assert.Equal(t, "/ogem-cp-audit/_doc", got.Path)
	assert.Equal(t, "ApiKey "+esAPIKey, got.Auth)
	assert.Equal(t, "create", got.Doc["action"])
	assert.Equal(t, "virtual_key", got.Doc["resource"])
	assert.Equal(t, "success", got.Doc["result"])
	assert.NotEmpty(t, got.Doc["@timestamp"])
	details, ok := got.Doc["details"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "es-audited-key", details["name"])
}

func TestSecurityManager_KMSAndSessionManagerWired(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "sec.yaml")

	kek1Bytes := make([]byte, 32)
	_, err := rand.Read(kek1Bytes)
	require.NoError(t, err)
	kek1Hex := hex.EncodeToString(kek1Bytes)

	kek2Bytes := make([]byte, 32)
	_, err = rand.Read(kek2Bytes)
	require.NoError(t, err)
	kek2Hex := hex.EncodeToString(kek2Bytes)

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       filepath.Join(tmpDir, "files"),
		Security: &security.SecurityConfig{
			Enabled: true,
			Encryption: &security.EncryptionConfig{
				Enabled:   true,
				Algorithm: "AES-256-GCM",
				KMS: &security.KMSConfig{
					Provider: "local",
					KeyID:    "kek-primary-v1",
					Credentials: map[string]string{
						"key": kek1Hex,
					},
				},
			},
			SessionManagement: &security.SessionConfig{
				Enabled:               true,
				Timeout:               time.Hour,
				InactivityTimeout:     15 * time.Minute,
				MaxConcurrentSessions: 2,
				StorageType:           "memory",
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	proxy.SetConfigPath(cfgPath)

	require.NotNil(t, proxy.SecurityManager())
	kms := proxy.KMSProvider()
	require.NotNil(t, kms)
	assert.Equal(t, "kek-primary-v1", kms.KeyID())

	// 1. KMSProvider envelope encrypt/decrypt DEK round-trip.
	dek := make([]byte, 32)
	_, err = rand.Read(dek)
	require.NoError(t, err)
	wrapped, err := kms.EncryptDEK(context.Background(), dek)
	require.NoError(t, err)
	assert.NotEqual(t, dek, wrapped)

	unwrapped, err := kms.DecryptDEK(context.Background(), wrapped)
	require.NoError(t, err)
	assert.Equal(t, dek, unwrapped)

	// 2. SessionManager lifecycle: create, validate, concurrent eviction, revoke.
	sessMgr := proxy.SessionManager()
	require.NotNil(t, sessMgr)

	s1, err := sessMgr.CreateSession("user-1", "tenant-1", "org_admin", "10.0.0.1", "ogem-test", map[string]string{"src": "web"})
	require.NoError(t, err)
	s2, err := sessMgr.CreateSession("user-1", "tenant-1", "org_admin", "10.0.0.1", "ogem-test", nil)
	require.NoError(t, err)

	v1, err := sessMgr.ValidateSession(s1.ID)
	require.NoError(t, err)
	assert.Equal(t, "user-1", v1.UserID)

	// Creating a 3rd session evicts oldest (s1) due to MaxConcurrentSessions: 2.
	s3, err := sessMgr.CreateSession("user-1", "tenant-1", "org_admin", "10.0.0.1", "ogem-test", nil)
	require.NoError(t, err)

	_, err = sessMgr.ValidateSession(s1.ID)
	assert.ErrorIs(t, err, security.ErrSessionNotFound)

	_, err = sessMgr.ValidateSession(s2.ID)
	require.NoError(t, err)
	_, err = sessMgr.ValidateSession(s3.ID)
	require.NoError(t, err)

	assert.True(t, sessMgr.RevokeSession(s2.ID))
	_, err = sessMgr.ValidateSession(s2.ID)
	assert.ErrorIs(t, err, security.ErrSessionNotFound)

	// 3. Hot-reload swaps SecurityManager cleanly (new KMS key_id).
	yamlBody := fmt.Sprintf(`
allow_unauthenticated: true
file_storage_dir: %q
security:
  enabled: true
  encryption:
    enabled: true
    algorithm: AES-256-GCM
    kms:
      provider: local
      key_id: "kek-rotated-v2"
      credentials:
        key: %q
  session_management:
    enabled: true
    timeout: 30m
    max_concurrent_sessions: 4
    storage_type: memory
`, filepath.Join(tmpDir, "files"), kek2Hex)
	require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))

	require.NoError(t, proxy.Reload(context.Background()))
	require.NotNil(t, proxy.KMSProvider())
	assert.Equal(t, "kek-rotated-v2", proxy.KMSProvider().KeyID())
	require.NotNil(t, proxy.SessionManager())

	// 4. Shutdown closes SecurityManager cleanly and idempotently.
	proxy.Shutdown()
	proxy.Shutdown()
}

func TestProviderCredentials_AllNativeProvidersAndValidation(t *testing.T) {
	// Verify all 10 native providers build *provider.CredentialPoolEndpoint when ProviderCredentials is configured.
	nativeCases := []struct {
		provider string
		region   string
		baseURL  string
	}{
		{"openai", "openai", "https://api.openai.com/v1"},
		{"claude", "claude", ""},
		{"openrouter", "openrouter", "https://openrouter.ai/api/v1"},
		{"groq", "groq", "https://api.groq.com/openai/v1"},
		{"mistral", "mistral", "https://api.mistral.ai/v1"},
		{"xai", "xai", "https://api.x.ai/v1"},
		{"cohere", "cohere", "https://api.cohere.com/v2"},
		{"studio", "studio", ""},
		{"azure", "eastus", "https://my-resource.openai.azure.com"},
		{"huggingface", "huggingface", "https://router.huggingface.co/v1"},
	}

	for _, tc := range nativeCases {
		t.Run(tc.provider, func(t *testing.T) {
			cfg := &config.Config{
				CredentialStrategy: "round_robin",
				AzureApiVersion:    "2024-10-21",
				AzureDeployments:   map[string]string{"gpt-4o": "dep-gpt4o"},
				OpenAiOrganization: "org-test",
				OpenAiProject:      "proj-test",
				ProviderCredentials: map[string][]provider.CredentialConfig{
					tc.provider: {
						{
							ID:      tc.provider + "-1",
							APIKey:  "sk-" + tc.provider + "-key-1111",
							BaseURL: tc.baseURL,
							Weight:  2,
						},
						{
							ID:      tc.provider + "-2",
							APIKey:  "sk-" + tc.provider + "-key-2222",
							BaseURL: tc.baseURL,
							Weight:  1,
						},
					},
				},
			}
			ep, err := newEndpoint(tc.provider, tc.region, cfg)
			require.NoError(t, err)
			defer func() { _ = ep.Shutdown() }()

			poolEP, ok := ep.(*provider.CredentialPoolEndpoint)
			require.True(t, ok, "expected *provider.CredentialPoolEndpoint for %s, got %T", tc.provider, ep)
			assert.Equal(t, tc.provider, poolEP.Provider())
			assert.Equal(t, tc.region, poolEP.Region())
			assert.Len(t, poolEP.Snapshot(), 2)
		})
	}

	// Invalid credential_strategy fails closed in NewProxyServer.
	sm, cleanup := state.NewMemoryManager(4 << 20)
	defer cleanup()
	_, err := NewProxyServer(sm, nil, &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       t.TempDir(),
		CredentialStrategy:   "unknown_strategy",
	}, nil, zap.NewNop().Sugar())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "credential_strategy")
}

func TestKMSEnvelopeCipher_SQLStoreAtRestEndToEnd(t *testing.T) {
	t.Run("local envelope KMS SQLite round-trip and Reload", func(t *testing.T) {
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "kms_local.db")
		cfgPath := filepath.Join(tmpDir, "kms_local.yaml")

		kekRaw := make([]byte, 32)
		_, err := rand.Read(kekRaw)
		require.NoError(t, err)
		kekHex := hex.EncodeToString(kekRaw)

		// Ensure no static local encryption key is inherited from env (pure KMS-only mode).
		t.Setenv(security.DefaultEncryptionKeyEnvVar, "")

		// #nosec G101 -- synthetic test-only keys
		const (
			masterKey = "sk-ogem-master-kms-local"
			apiKey    = "sk-ogem-api-kms-local"
		)
		t.Setenv("MASTER_API_KEY", masterKey)
		t.Setenv("OPEN_GEMINI_API_KEY", apiKey)

		writeLocalKMSConfig := func(retryInterval string) {
			yamlBody := fmt.Sprintf(`
port: 8080
retry_interval: %q
enable_virtual_keys: true
enable_tenancy_api: true
file_storage_dir: %q
database:
  driver: sqlite
  dsn: %q
security:
  enabled: true
  encryption:
    enabled: true
    algorithm: AES-256-GCM
    kms:
      provider: local
      key_id: "kek-sql-local-v1"
      credentials:
        key: %q
`, retryInterval, filepath.Join(tmpDir, "files"), dbPath, kekHex)
			require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))
		}
		writeLocalKMSConfig("1m")

		cfg, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
		require.NoError(t, err)

		sm, cleanup := state.NewMemoryManager(16 << 20)
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()
		proxy.SetConfigPath(cfgPath)

		require.NotNil(t, proxy.SQLStore())
		require.NotNil(t, proxy.KMSProvider())
		assert.Nil(t, proxy.FieldEncryptor(), "KMS-only mode must not require a static FieldEncryptor")

		m := http.NewServeMux()
		proxy.RegisterControlPlaneRoutes(m)
		m.HandleFunc("/auth/me", proxy.HandleAuthMe)

		// Create org & virtual key via HTTP API.
		recOrg := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", masterKey, map[string]any{
			"name": "KMS Local Org",
			// #nosec G101 -- synthetic test metadata value
			"metadata": map[string]string{"billing_secret": "kms-local-org-secret"},
		}, nil)
		require.Equal(t, http.StatusCreated, recOrg.Code, recOrg.Body.String())
		var orgResp store.Organization
		require.NoError(t, json.Unmarshal(recOrg.Body.Bytes(), &orgResp))

		recKey := doJSONRequest(t, m, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{
			"name":   "kms-local-key",
			"org_id": orgResp.ID,
			// #nosec G101 -- synthetic test metadata value
			"metadata": map[string]string{"owner_token": "kms-local-key-secret"},
		}, nil)
		require.Equal(t, http.StatusOK, recKey.Code, recKey.Body.String())
		var keyResp auth.KeyResponse
		require.NoError(t, json.Unmarshal(recKey.Body.Bytes(), &keyResp))

		// Inspect raw SQLite rows: must start with "kms:v1:" and contain zero plaintext.
		rawDB, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		defer func() { _ = rawDB.Close() }()

		var rawOrgMeta, rawKeyEnc, rawKeyMeta string
		require.NoError(t, rawDB.QueryRow(`SELECT metadata FROM organizations WHERE id = ?`, orgResp.ID).Scan(&rawOrgMeta))
		assert.True(t, strings.HasPrefix(rawOrgMeta, "kms:v1:"), "org metadata must start with kms:v1:, got %q", rawOrgMeta)
		assert.NotContains(t, rawOrgMeta, "kms-local-org-secret")

		require.NoError(t, rawDB.QueryRow(`SELECT key_enc_or_raw, metadata FROM virtual_keys WHERE id = ?`, keyResp.ID).Scan(&rawKeyEnc, &rawKeyMeta))
		assert.True(t, strings.HasPrefix(rawKeyEnc, "kms:v1:"), "virtual key secret must start with kms:v1:, got %q", rawKeyEnc)
		assert.NotContains(t, rawKeyEnc, keyResp.Key)
		assert.True(t, strings.HasPrefix(rawKeyMeta, "kms:v1:"), "virtual key metadata must start with kms:v1:, got %q", rawKeyMeta)
		assert.NotContains(t, rawKeyMeta, "kms-local-key-secret")

		// API reads & virtual key authentication decrypt transparently.
		recGetOrg := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+orgResp.ID, masterKey, nil, nil)
		require.Equal(t, http.StatusOK, recGetOrg.Code, recGetOrg.Body.String())
		var fetchedOrg store.Organization
		require.NoError(t, json.Unmarshal(recGetOrg.Body.Bytes(), &fetchedOrg))
		assert.Equal(t, "kms-local-org-secret", fetchedOrg.Metadata["billing_secret"])

		recMe := doJSONRequest(t, m, http.MethodGet, "/auth/me", keyResp.Key, nil, nil)
		require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
		assert.Contains(t, recMe.Body.String(), `"authenticated":true`)

		// Hot-reload preserves KMS envelope encryption for both reads and new writes.
		writeLocalKMSConfig("2m")
		require.NoError(t, proxy.Reload(context.Background()))
		require.NotNil(t, proxy.KMSProvider())

		recGetOrgAfter := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+orgResp.ID, masterKey, nil, nil)
		require.Equal(t, http.StatusOK, recGetOrgAfter.Code, recGetOrgAfter.Body.String())
		var fetchedOrgAfter store.Organization
		require.NoError(t, json.Unmarshal(recGetOrgAfter.Body.Bytes(), &fetchedOrgAfter))
		assert.Equal(t, "kms-local-org-secret", fetchedOrgAfter.Metadata["billing_secret"])

		recMeAfter := doJSONRequest(t, m, http.MethodGet, "/auth/me", keyResp.Key, nil, nil)
		require.Equal(t, http.StatusOK, recMeAfter.Code, recMeAfter.Body.String())

		recOrg2 := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", masterKey, map[string]any{
			"name": "KMS Post-Reload Org",
			// #nosec G101 -- synthetic test metadata value
			"metadata": map[string]string{"billing_secret": "kms-post-reload-secret"},
		}, nil)
		require.Equal(t, http.StatusCreated, recOrg2.Code, recOrg2.Body.String())
		var org2 store.Organization
		require.NoError(t, json.Unmarshal(recOrg2.Body.Bytes(), &org2))

		var rawOrg2Meta string
		require.NoError(t, rawDB.QueryRow(`SELECT metadata FROM organizations WHERE id = ?`, org2.ID).Scan(&rawOrg2Meta))
		assert.True(t, strings.HasPrefix(rawOrg2Meta, "kms:v1:"))
		assert.NotContains(t, rawOrg2Meta, "kms-post-reload-secret")
	})

	t.Run("mock Vault Transit KMS SQLite round-trip and Reload", func(t *testing.T) {
		tmpDir := t.TempDir()
		dbPath := filepath.Join(tmpDir, "kms_vault.db")
		cfgPath := filepath.Join(tmpDir, "kms_vault.yaml")

		vaultKEKRaw := make([]byte, 32)
		_, err := rand.Read(vaultKEKRaw)
		require.NoError(t, err)
		localSimKEK, err := security.NewLocalEnvelopeKMS(&security.KMSConfig{
			Provider:    "local",
			KeyID:       "vault-transit-sim",
			Credentials: map[string]string{"key": base64.StdEncoding.EncodeToString(vaultKEKRaw)},
		})
		require.NoError(t, err)
		defer func() { _ = localSimKEK.Close() }()

		// #nosec G101 -- synthetic test Vault token
		const vaultToken = "hvs.ogem-sql-e2e-token"
		var (
			vaultEncryptHits atomic.Int32
			vaultDecryptHits atomic.Int32
		)
		vaultSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Vault-Token") != vaultToken {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			switch r.URL.Path {
			case "/v1/custom-transit/encrypt/ogem-sql-kek":
				vaultEncryptHits.Add(1)
				var req struct {
					Plaintext string `json:"plaintext"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				pt, decErr := base64.StdEncoding.DecodeString(req.Plaintext)
				require.NoError(t, decErr)
				wrapped, encErr := localSimKEK.EncryptDEK(r.Context(), pt)
				require.NoError(t, encErr)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]string{
						"ciphertext": "vault:v1:" + base64.StdEncoding.EncodeToString(wrapped),
					},
				})
			case "/v1/custom-transit/decrypt/ogem-sql-kek":
				vaultDecryptHits.Add(1)
				var req struct {
					Ciphertext string `json:"ciphertext"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				require.True(t, strings.HasPrefix(req.Ciphertext, "vault:v1:"))
				wrapped, decErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(req.Ciphertext, "vault:v1:"))
				require.NoError(t, decErr)
				pt, decErr := localSimKEK.DecryptDEK(r.Context(), wrapped)
				require.NoError(t, decErr)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": map[string]string{
						"plaintext": base64.StdEncoding.EncodeToString(pt),
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer vaultSrv.Close()

		t.Setenv(security.DefaultEncryptionKeyEnvVar, "")
		// #nosec G101 -- synthetic test-only keys
		const (
			masterKey = "sk-ogem-master-kms-vault"
			apiKey    = "sk-ogem-api-kms-vault"
		)
		t.Setenv("MASTER_API_KEY", masterKey)
		t.Setenv("OPEN_GEMINI_API_KEY", apiKey)

		writeVaultConfig := func(retryInterval string) {
			yamlBody := fmt.Sprintf(`
port: 8080
retry_interval: %q
enable_virtual_keys: true
file_storage_dir: %q
database:
  driver: sqlite
  dsn: %q
security:
  enabled: true
  encryption:
    enabled: true
    algorithm: AES-256-GCM
    kms:
      provider: vault
      endpoint: %q
      mount: "custom-transit"
      key_id: "ogem-sql-kek"
      allow_private_networks: true
      credentials:
        token: %q
`, retryInterval, filepath.Join(tmpDir, "files"), dbPath, vaultSrv.URL, vaultToken)
			require.NoError(t, os.WriteFile(cfgPath, []byte(yamlBody), 0o600))
		}
		writeVaultConfig("1m")

		cfg, err := config.LoadConfig(cfgPath, zap.NewNop().Sugar())
		require.NoError(t, err)

		sm, cleanup := state.NewMemoryManager(16 << 20)
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()
		proxy.SetConfigPath(cfgPath)

		m := http.NewServeMux()
		proxy.RegisterControlPlaneRoutes(m)
		m.HandleFunc("/auth/me", proxy.HandleAuthMe)

		recOrg := doJSONRequest(t, m, http.MethodPost, "/admin/api/orgs", masterKey, map[string]any{
			"name": "Vault KMS Org",
			// #nosec G101 -- synthetic test metadata value
			"metadata": map[string]string{"vault_secret": "vault-transit-org-secret"},
		}, nil)
		require.Equal(t, http.StatusCreated, recOrg.Code, recOrg.Body.String())
		var orgResp store.Organization
		require.NoError(t, json.Unmarshal(recOrg.Body.Bytes(), &orgResp))
		assert.GreaterOrEqual(t, vaultEncryptHits.Load(), int32(1))

		rawDB, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		defer func() { _ = rawDB.Close() }()

		var rawOrgMeta string
		require.NoError(t, rawDB.QueryRow(`SELECT metadata FROM organizations WHERE id = ?`, orgResp.ID).Scan(&rawOrgMeta))
		assert.True(t, strings.HasPrefix(rawOrgMeta, "kms:v1:"), "Vault KMS org metadata must start with kms:v1:, got %q", rawOrgMeta)
		assert.NotContains(t, rawOrgMeta, "vault-transit-org-secret")

		recGet := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+orgResp.ID, masterKey, nil, nil)
		require.Equal(t, http.StatusOK, recGet.Code, recGet.Body.String())
		var fetched store.Organization
		require.NoError(t, json.Unmarshal(recGet.Body.Bytes(), &fetched))
		assert.Equal(t, "vault-transit-org-secret", fetched.Metadata["vault_secret"])
		assert.GreaterOrEqual(t, vaultDecryptHits.Load(), int32(1))

		// Reload with Vault Transit KMS and confirm existing & new encrypted rows decrypt cleanly.
		writeVaultConfig("2m")
		require.NoError(t, proxy.Reload(context.Background()))

		recGetAfter := doJSONRequest(t, m, http.MethodGet, "/admin/api/orgs/"+orgResp.ID, masterKey, nil, nil)
		require.Equal(t, http.StatusOK, recGetAfter.Code, recGetAfter.Body.String())
		var fetchedAfter store.Organization
		require.NoError(t, json.Unmarshal(recGetAfter.Body.Bytes(), &fetchedAfter))
		assert.Equal(t, "vault-transit-org-secret", fetchedAfter.Metadata["vault_secret"])

		recKey := doJSONRequest(t, m, http.MethodPost, "/admin/api/keys", masterKey, map[string]any{
			"name":     "vault-post-reload-key",
			"org_id":   orgResp.ID,
			"metadata": map[string]string{"tag": "post-reload-vault"},
		}, nil)
		require.Equal(t, http.StatusOK, recKey.Code, recKey.Body.String())
		var keyResp auth.KeyResponse
		require.NoError(t, json.Unmarshal(recKey.Body.Bytes(), &keyResp))

		var rawKeyEnc string
		require.NoError(t, rawDB.QueryRow(`SELECT key_enc_or_raw FROM virtual_keys WHERE id = ?`, keyResp.ID).Scan(&rawKeyEnc))
		assert.True(t, strings.HasPrefix(rawKeyEnc, "kms:v1:"))
		assert.NotContains(t, rawKeyEnc, keyResp.Key)

		recMe := doJSONRequest(t, m, http.MethodGet, "/auth/me", keyResp.Key, nil, nil)
		require.Equal(t, http.StatusOK, recMe.Code, recMe.Body.String())
		assert.Contains(t, recMe.Body.String(), `"authenticated":true`)
	})
}

func TestOIDCServerSideSessionManager_LoginLogoutAndAdminRevoke(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	var (
		mu        sync.Mutex
		nextNonce string
	)
	const targetSub = "sub-oidc-session-42"

	var idpSrv *httptest.Server
	idpMux := http.NewServeMux()
	idpMux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 idpSrv.URL,
			"authorization_endpoint": idpSrv.URL + "/authorize",
			"token_endpoint":         idpSrv.URL + "/token",
			"jwks_uri":               idpSrv.URL + "/jwks.json",
		})
	})
	idpMux.HandleFunc("/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{publicKeyToJWK("kid-session-e2e", &priv.PublicKey)},
		})
	})
	idpMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		mu.Lock()
		nonce := nextNonce
		mu.Unlock()

		now := time.Now().UTC()
		idTok := signOIDCTestJWT(t, priv, "kid-session-e2e", map[string]any{
			"iss":            idpSrv.URL,
			"sub":            targetSub,
			"aud":            "ogem-session-client",
			"nonce":          nonce,
			"exp":            now.Add(15 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"email":          "alice@acme.test",
			"email_verified": true,
			"name":           "Alice Session",
			"org_roles":      []map[string]any{{"id": "org-acme", "role": "viewer"}},
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok",
			"token_type":   "Bearer",
			"id_token":     idTok,
		})
	})
	idpSrv = httptest.NewServer(idpMux)
	defer idpSrv.Close()

	// #nosec G101 -- synthetic test-only keys
	const masterKey = "sk-ogem-master-session-e2e"
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		MasterApiKey:   masterKey,
		FileStorageDir: t.TempDir(),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    ":memory:",
		},
		// #nosec G101 -- synthetic test OIDC config
		OIDC: &config.OIDCConfig{
			Enabled:       true,
			Issuer:        idpSrv.URL,
			ClientID:      "ogem-session-client",
			ClientSecret:  "oidc-client-secret-test",
			RedirectURL:   "https://gw.acme.test/auth/callback",
			AllowedOrgs:   []string{"org-acme"},
			SessionSecret: "oidc-server-side-session-secret-32b!",
			SessionTTL:    "2h",
			ProviderName:  "Acme SSO",
		},
		Security: &security.SecurityConfig{
			Enabled: true,
			SessionManagement: &security.SessionConfig{
				Enabled:               true,
				Timeout:               time.Hour,
				InactivityTimeout:     15 * time.Minute,
				MaxConcurrentSessions: 5,
				StorageType:           "memory",
				TokenConfig: &security.SessionTokenConfig{
					Length:            32,
					ValidateIP:        true,
					ValidateUserAgent: true,
				},
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	require.NotNil(t, proxy.SessionManager())

	m := http.NewServeMux()
	m.HandleFunc("/auth/login", proxy.HandleAuthLogin)
	m.HandleFunc("/auth/callback", proxy.HandleAuthCallback)
	m.HandleFunc("/auth/me", proxy.HandleAuthMe)
	m.HandleFunc("/auth/logout", proxy.HandleAuthLogout)
	proxy.RegisterControlPlaneRoutes(m)

	const (
		clientAddr = "198.51.100.42:51234"
		clientUA   = "OgemSessionTest/1.0"
	)

	performOIDCLogin := func(code string) *http.Cookie {
		t.Helper()
		recLogin := httptest.NewRecorder()
		reqLogin := httptest.NewRequest(http.MethodGet, "https://gw.acme.test/auth/login", nil)
		reqLogin.RemoteAddr = clientAddr
		reqLogin.Header.Set("User-Agent", clientUA)
		m.ServeHTTP(recLogin, reqLogin)
		require.Equal(t, http.StatusFound, recLogin.Code)

		loc, parseErr := url.Parse(recLogin.Header().Get("Location"))
		require.NoError(t, parseErr)
		stateParam := loc.Query().Get("state")
		nonceParam := loc.Query().Get("nonce")
		require.NotEmpty(t, stateParam)
		require.NotEmpty(t, nonceParam)

		var stateCookie *http.Cookie
		for _, c := range recLogin.Result().Cookies() {
			if c.Name == auth.OIDCStateCookieName {
				stateCookie = c
			}
		}
		require.NotNil(t, stateCookie)

		mu.Lock()
		nextNonce = nonceParam
		mu.Unlock()

		recCB := httptest.NewRecorder()
		reqCB := httptest.NewRequest(http.MethodGet, "https://gw.acme.test/auth/callback?code="+code+"&state="+url.QueryEscape(stateParam), nil)
		reqCB.RemoteAddr = clientAddr
		reqCB.Header.Set("User-Agent", clientUA)
		reqCB.AddCookie(stateCookie)
		m.ServeHTTP(recCB, reqCB)
		require.Equal(t, http.StatusFound, recCB.Code)
		assert.Equal(t, "/", recCB.Header().Get("Location"))

		var sessCookie *http.Cookie
		for _, c := range recCB.Result().Cookies() {
			if c.Name == auth.OIDCSessionCookieName {
				sessCookie = c
			}
		}
		require.NotNil(t, sessCookie)
		return sessCookie
	}

	callAuthMe := func(c *http.Cookie, remoteAddr, ua string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "https://gw.acme.test/auth/me", nil)
		req.RemoteAddr = remoteAddr
		req.Header.Set("User-Agent", ua)
		req.AddCookie(c)
		m.ServeHTTP(rec, req)
		return rec
	}

	// 1. Login #1 -> cookie accesses /auth/me -> copy cookie -> logout -> replaying copied cookie returns 401!
	cookie1 := performOIDCLogin("auth-code-1")
	copiedCookie := *cookie1
	assert.Equal(t, 1, proxy.SessionManager().ActiveSessionCount(targetSub))

	recMe1 := callAuthMe(&copiedCookie, clientAddr, clientUA)
	require.Equal(t, http.StatusOK, recMe1.Code, recMe1.Body.String())
	assert.Contains(t, recMe1.Body.String(), `"authenticated":true`)
	assert.Contains(t, recMe1.Body.String(), `"auth_method":"oidc"`)

	// Client binding mismatch (different IP or User-Agent) fails closed with 401.
	assert.Equal(t, http.StatusUnauthorized, callAuthMe(&copiedCookie, "203.0.113.99:40000", clientUA).Code)
	assert.Equal(t, http.StatusUnauthorized, callAuthMe(&copiedCookie, clientAddr, "EvilBrowser/9.9").Code)

	// Logout revokes the server-side session immediately.
	recLogout := httptest.NewRecorder()
	reqLogout := httptest.NewRequest(http.MethodPost, "https://gw.acme.test/auth/logout", nil)
	reqLogout.RemoteAddr = clientAddr
	reqLogout.Header.Set("User-Agent", clientUA)
	reqLogout.Header.Set("Origin", "https://gw.acme.test")
	reqLogout.AddCookie(cookie1)
	m.ServeHTTP(recLogout, reqLogout)
	require.Equal(t, http.StatusOK, recLogout.Code, recLogout.Body.String())
	assert.Equal(t, 0, proxy.SessionManager().ActiveSessionCount(targetSub))

	// Replaying the copied valid-HMAC cookie MUST fail with 401 Unauthorized after logout.
	recReplayAfterLogout := callAuthMe(&copiedCookie, clientAddr, clientUA)
	assert.Equal(t, http.StatusUnauthorized, recReplayAfterLogout.Code, recReplayAfterLogout.Body.String())
	assert.Contains(t, recReplayAfterLogout.Body.String(), `"authenticated":false`)

	// 2. Login #2 -> revoked via DELETE /admin/api/users/{sub}/sessions -> active cookie immediately returns 401!
	cookie2 := performOIDCLogin("auth-code-2")
	assert.Equal(t, 1, proxy.SessionManager().ActiveSessionCount(targetSub))
	require.Equal(t, http.StatusOK, callAuthMe(cookie2, clientAddr, clientUA).Code)

	// RBAC check: viewer OIDC cookie cannot force-logout users (403); wrong method returns 405.
	recViewerDeny := httptest.NewRecorder()
	reqViewerDeny := httptest.NewRequest(http.MethodDelete, "https://gw.acme.test/admin/api/users/"+targetSub+"/sessions", nil)
	reqViewerDeny.RemoteAddr = clientAddr
	reqViewerDeny.Header.Set("User-Agent", clientUA)
	reqViewerDeny.Header.Set("Origin", "https://gw.acme.test")
	reqViewerDeny.AddCookie(cookie2)
	m.ServeHTTP(recViewerDeny, reqViewerDeny)
	assert.Equal(t, http.StatusForbidden, recViewerDeny.Code)

	recBadMethod := doJSONRequest(t, m, http.MethodGet, "/admin/api/users/"+targetSub+"/sessions", masterKey, nil, nil)
	assert.Equal(t, http.StatusMethodNotAllowed, recBadMethod.Code)

	// Master admin force-revokes all sessions for targetSub.
	recForceRevoke := doJSONRequest(t, m, http.MethodDelete, "/admin/api/users/"+targetSub+"/sessions", masterKey, nil, nil)
	require.Equal(t, http.StatusOK, recForceRevoke.Code, recForceRevoke.Body.String())
	var revokeResp map[string]any
	require.NoError(t, json.Unmarshal(recForceRevoke.Body.Bytes(), &revokeResp))
	assert.Equal(t, true, revokeResp["revoked"])
	assert.Equal(t, targetSub, revokeResp["user_id"])
	assert.Equal(t, true, revokeResp["session_manager_enabled"])
	assert.Equal(t, float64(1), revokeResp["revoked_count"])
	assert.Equal(t, 0, proxy.SessionManager().ActiveSessionCount(targetSub))

	// Active cookie2 is immediately rejected with 401 Unauthorized.
	recAfterAdminRevoke := callAuthMe(cookie2, clientAddr, clientUA)
	assert.Equal(t, http.StatusUnauthorized, recAfterAdminRevoke.Code, recAfterAdminRevoke.Body.String())

	// Sync audit event "revoke_sessions" is persisted immediately in SQL audit_logs.
	auditLogs, total, err := proxy.SQLStore().QueryAuditLogs(context.Background(), store.AuditFilter{
		Action: "revoke_sessions",
		Limit:  10,
	})
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Len(t, auditLogs, 1)
	assert.Equal(t, "user", auditLogs[0].ResourceType)
	assert.Equal(t, targetSub, auditLogs[0].ResourceID)
	assert.Equal(t, "success", auditLogs[0].Result)

	// 3. When SessionManager is disabled, DELETE /admin/api/users/{id}/sessions returns 503 session_manager_disabled.
	sm2, cleanup2 := state.NewMemoryManager(4 << 20)
	proxyNoSM, err := NewProxyServer(sm2, cleanup2, &config.Config{
		MasterApiKey:   masterKey,
		FileStorageDir: t.TempDir(),
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxyNoSM.Shutdown()

	mNoSM := http.NewServeMux()
	proxyNoSM.RegisterControlPlaneRoutes(mNoSM)
	recDisabled := doJSONRequest(t, mNoSM, http.MethodDelete, "/admin/api/users/"+targetSub+"/sessions", masterKey, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, recDisabled.Code, recDisabled.Body.String())
	assert.Contains(t, recDisabled.Body.String(), "session_manager_disabled")
}
