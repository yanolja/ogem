package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
)

// KeyInfo matches the structure returned by handleAPIKeys.
type KeyInfo struct {
	ID          string     `json:"id"`
	Name        string     `json:"name,omitempty"`
	VirtualKey  string     `json:"virtual_key"`
	Budget      *float64   `json:"budget"`
	MaxRequests *int64     `json:"max_requests,omitempty"`
	Used        float64    `json:"used"`
	Requests    int64      `json:"requests,omitempty"`
	Models      []string   `json:"models,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsed    *time.Time `json:"last_used"`
}

func allowGuard() auth.Guard {
	return auth.GuardFunc(func(*http.Request) auth.Decision {
		return auth.DecisionAllow
	})
}

func masterGateGuard(secret string) auth.Guard {
	return auth.NewGate(auth.GateConfig{MasterKey: auth.NewSecret(secret)}).MasterGuard()
}

type stubStatsProvider struct {
	snap StatsSnapshot
}

func (s *stubStatsProvider) Stats() StatsSnapshot {
	return s.snap
}

type stubReloader struct {
	called bool
	ctx    context.Context
	err    error
}

func (r *stubReloader) Reload(ctx context.Context) error {
	r.called = true
	r.ctx = ctx
	return r.err
}

type stubProviderCatalog struct {
	providers []ProviderSummary
}

func (s *stubProviderCatalog) ProviderSummaries() []ProviderSummary {
	return s.providers
}

type stubAccountStatusProvider struct {
	accounts []AccountPoolStatus
}

func (s *stubAccountStatusProvider) AccountStatuses() []AccountPoolStatus {
	return s.accounts
}

// Mock Manager implementation
type mockManager struct {
	keys    map[string]*auth.VirtualKey
	counter int
}

func newMockManager() *mockManager {
	return &mockManager{
		keys:    make(map[string]*auth.VirtualKey),
		counter: 0,
	}
}

func (m *mockManager) CreateKey(ctx context.Context, req *auth.KeyRequest) (*auth.VirtualKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.counter++
	id := fmt.Sprintf("test-id-%d", m.counter)
	keyValue := fmt.Sprintf("ogem-secret-value-%04d", m.counter)

	key := &auth.VirtualKey{
		ID:          id,
		Key:         keyValue,
		Name:        req.Name,
		Models:      req.Models,
		MaxRequests: req.MaxRequests,
		Budget:      req.Budget,
		CreatedAt:   time.Now(),
		IsActive:    true,
	}
	m.keys[key.ID] = key
	return key, nil
}

func (m *mockManager) GetKey(ctx context.Context, keyID string) (*auth.VirtualKey, error) {
	if key, ok := m.keys[keyID]; ok {
		return key, nil
	}
	return nil, assert.AnError
}

func (m *mockManager) GetKeyByValue(ctx context.Context, keyValue string) (*auth.VirtualKey, error) {
	for _, key := range m.keys {
		if key.Key == keyValue {
			return key, nil
		}
	}
	return nil, assert.AnError
}

func (m *mockManager) ListKeys(ctx context.Context) ([]*auth.VirtualKey, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keys := make([]*auth.VirtualKey, 0, len(m.keys))
	for _, key := range m.keys {
		keys = append(keys, key)
	}
	return keys, nil
}

func (m *mockManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*auth.VirtualKey, error) {
	if key, ok := m.keys[keyID]; ok {
		return key, nil
	}
	return nil, assert.AnError
}

func (m *mockManager) DeleteKey(ctx context.Context, keyID string) error {
	if _, ok := m.keys[keyID]; ok {
		delete(m.keys, keyID)
		return nil
	}
	return assert.AnError
}

func (m *mockManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*auth.VirtualKey, error) {
	return m.GetKeyByValue(ctx, keyValue)
}

func (m *mockManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	return nil
}

func TestNewAdminServer(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	assert.NotNil(t, server)
	assert.Equal(t, manager, server.virtualKeyManager)
	assert.False(t, server.startTime.IsZero())
}

func TestAdminServer_FailClosedAuthorization(t *testing.T) {
	t.Run("nil guard denies all admin routes", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, nil)
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		endpoints := []struct {
			method string
			path   string
		}{
			{http.MethodGet, "/admin"},
			{http.MethodGet, "/admin/"},
			{http.MethodGet, "/admin/api/stats"},
			{http.MethodGet, "/admin/api/keys"},
			{http.MethodPost, "/admin/api/keys/create"},
			{http.MethodDelete, "/admin/api/keys/delete?key=test-id-1"},
			{http.MethodPost, "/admin/api/reload"},
			{http.MethodGet, "/admin/api/providers"},
			{http.MethodGet, "/admin/api/accounts"},
		}
		for _, ep := range endpoints {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			assert.Equal(t, http.StatusForbidden, w.Code, "endpoint %s %s must fail closed", ep.method, ep.path)
		}
	})

	t.Run("enforces master key across all admin routes", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, masterGateGuard("top-secret-master"))
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		// Missing Authorization -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		wNoAuth := httptest.NewRecorder()
		mux.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Wrong Authorization -> 403
		reqWrong := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-key")
		wWrong := httptest.NewRecorder()
		mux.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code)

		// Valid master key -> 200
		reqOK := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		reqOK.Header.Set("Authorization", "Bearer top-secret-master")
		wOK := httptest.NewRecorder()
		mux.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
	})
}

func TestAdminServer_handleDashboard(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("serves dashboard HTML", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		w := httptest.NewRecorder()

		server.handleDashboard(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
		assert.Contains(t, w.Body.String(), "Ogem Admin Dashboard")
	})

	t.Run("rejects non-GET requests", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/admin", nil)
		w := httptest.NewRecorder()

		server.handleDashboard(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})
}

func TestAdminServer_handleAPIKeys(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("lists masked API keys with key IDs", func(t *testing.T) {
		budget := 100.0
		created, err := manager.CreateKey(context.Background(), &auth.KeyRequest{
			Name:   "Test Key",
			Models: []string{"gpt-6.2-sol"},
			Budget: &budget,
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		w := httptest.NewRecorder()

		server.handleAPIKeys(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var keys []KeyInfo
		err = json.NewDecoder(w.Body).Decode(&keys)
		require.NoError(t, err)
		require.Len(t, keys, 1)
		assert.Equal(t, created.ID, keys[0].ID)
		assert.NotEqual(t, created.Key, keys[0].VirtualKey, "plaintext secret must not be exposed on list")
		assert.Equal(t, "ogem-****0001", keys[0].VirtualKey)
		assert.Equal(t, []string{"gpt-6.2-sol"}, keys[0].Models)
	})

	t.Run("handles empty key list", func(t *testing.T) {
		emptyManager := newMockManager()
		emptyServer := NewAdminServer(emptyManager, allowGuard())

		req := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		w := httptest.NewRecorder()

		emptyServer.handleAPIKeys(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var keys []KeyInfo
		err := json.NewDecoder(w.Body).Decode(&keys)
		require.NoError(t, err)
		assert.Empty(t, keys)
	})

	t.Run("rejects non-GET requests", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys", nil)
		w := httptest.NewRecorder()

		server.handleAPIKeys(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})
}

func TestAdminServer_handleCreateKey(t *testing.T) {
	t.Run("default created key leaves Models empty and validates against frontier models", func(t *testing.T) {
		realManager := auth.NewMemoryManager()
		server := NewAdminServer(realManager, allowGuard())

		body, err := json.Marshal(map[string]interface{}{})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response map[string]interface{}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&response))

		keyID := response["id"].(string)
		keySecret := response["virtual_key"].(string)
		assert.NotEmpty(t, keyID)
		assert.NotEmpty(t, keySecret)
		assert.Nil(t, response["models"])

		stored, err := realManager.GetKey(context.Background(), keyID)
		require.NoError(t, err)
		assert.Empty(t, stored.Models, "default key must not store permission names in Models")

		validated, err := realManager.ValidateKey(context.Background(), keySecret, "gpt-6.2-sol")
		require.NoError(t, err)
		assert.Equal(t, keyID, validated.ID)

		validated, err = realManager.ValidateKey(context.Background(), keySecret, "claude-sonnet-5-5")
		require.NoError(t, err)
		assert.Equal(t, keyID, validated.ID)
	})

	t.Run("legacy permissions field never pollutes key Models", func(t *testing.T) {
		realManager := auth.NewMemoryManager()
		server := NewAdminServer(realManager, allowGuard())

		budget := 50.0
		body, err := json.Marshal(map[string]interface{}{
			"budget":      budget,
			"permissions": []string{"chat", "embeddings"},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response map[string]interface{}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
		assert.Equal(t, budget, response["budget"])
		assert.Nil(t, response["models"])

		keySecret := response["virtual_key"].(string)
		_, err = realManager.ValidateKey(context.Background(), keySecret, "gpt-6.2-sol")
		require.NoError(t, err)
	})

	t.Run("explicit models restriction is stored and enforced", func(t *testing.T) {
		realManager := auth.NewMemoryManager()
		server := NewAdminServer(realManager, allowGuard())

		body, err := json.Marshal(map[string]interface{}{
			"models": []string{"gpt-6.2-sol", "gemini-4-carbon"},
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response map[string]interface{}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&response))

		keySecret := response["virtual_key"].(string)
		_, err = realManager.ValidateKey(context.Background(), keySecret, "gpt-6.2-sol")
		require.NoError(t, err)

		_, err = realManager.ValidateKey(context.Background(), keySecret, "claude-haiku-5-5")
		require.Error(t, err)
	})

	t.Run("rejects negative budget", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())

		neg := -5.0
		body, _ := json.Marshal(map[string]interface{}{"budget": neg})
		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("rejects non-POST requests", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())

		req := httptest.NewRequest(http.MethodGet, "/admin/api/keys/create", nil)
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})

	t.Run("handles invalid JSON", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader([]byte("invalid json")))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})
}

func TestAdminServer_handleDeleteKey(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("deletes key successfully", func(t *testing.T) {
		key, err := manager.CreateKey(context.Background(), &auth.KeyRequest{
			Name: "Test Key",
		})
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key="+key.ID, nil)
		w := httptest.NewRecorder()

		server.handleDeleteKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response map[string]string
		err = json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.Equal(t, "deleted", response["status"])
	})

	t.Run("rejects non-DELETE requests", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/keys/delete?key=test", nil)
		w := httptest.NewRecorder()

		server.handleDeleteKey(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})

	t.Run("requires key parameter", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete", nil)
		w := httptest.NewRecorder()

		server.handleDeleteKey(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("handles non-existent key", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key=nonexistent", nil)
		w := httptest.NewRecorder()

		server.handleDeleteKey(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
	})
}

func TestAdminServer_getDashboardData_RealRuntimeStats(t *testing.T) {
	t.Run("sums real virtual key usage when StatsProvider is nil", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())

		k1, err := manager.CreateKey(context.Background(), &auth.KeyRequest{Name: "Key 1"})
		require.NoError(t, err)
		k1.UsageStats = &auth.UsageStats{TotalRequests: 17, TotalTokens: 4200, TotalCost: 0.42}

		k2, err := manager.CreateKey(context.Background(), &auth.KeyRequest{Name: "Key 2"})
		require.NoError(t, err)
		k2.UsageStats = &auth.UsageStats{TotalRequests: 25, TotalTokens: 8800, TotalCost: 1.08}

		data, err := server.getDashboardData(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 2, data.ActiveKeys)
		assert.Equal(t, int64(42), data.TotalRequests, "must sum real key requests instead of len(keys)*100")
		assert.Equal(t, int64(13000), data.TotalTokens)
		assert.InDelta(t, 1.50, data.TotalCost, 1e-9)

		// Real runtime values (never hardcoded 245 MB / 23 / 4h)
		assert.True(t, strings.HasSuffix(data.SystemStatus.Memory, " MB"))
		assert.NotEqual(t, "245 MB", data.SystemStatus.Memory)
		assert.Greater(t, data.SystemStatus.Goroutines, 0)
		assert.NotEmpty(t, data.SystemStatus.Uptime)
		assert.NotContains(t, data.SystemStatus.Uptime, "4h")
	})

	t.Run("uses live StatsProvider snapshot when configured", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())
		server.SetStatsProvider(&stubStatsProvider{
			snap: StatsSnapshot{
				TotalRequests:  9876,
				ActiveRequests: 12,
				TotalTokens:    1234567,
				TotalCostUSD:   45.67,
				EndpointCount:  6,
			},
		})

		req := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil)
		w := httptest.NewRecorder()
		server.handleAPIStats(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var data DashboardData
		require.NoError(t, json.NewDecoder(w.Body).Decode(&data))
		assert.Equal(t, int64(9876), data.TotalRequests)
		assert.Equal(t, int64(12), data.ActiveRequests)
		assert.Equal(t, int64(1234567), data.TotalTokens)
		assert.InDelta(t, 45.67, data.TotalCost, 1e-9)
		assert.Equal(t, 6, data.EndpointCount)
		assert.Greater(t, data.SystemStatus.Goroutines, 0)
	})

	t.Run("propagates request context cancellation", func(t *testing.T) {
		manager := newMockManager()
		server := NewAdminServer(manager, allowGuard())

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := server.getDashboardData(ctx)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("handles empty key list cleanly", func(t *testing.T) {
		emptyManager := newMockManager()
		emptyServer := NewAdminServer(emptyManager, allowGuard())

		data, err := emptyServer.getDashboardData(context.Background())
		require.NoError(t, err)
		assert.Equal(t, 0, data.ActiveKeys)
		assert.Equal(t, int64(0), data.TotalRequests)
	})
}

func TestAdminServer_handleReload(t *testing.T) {
	t.Run("enforces master auth guard", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), masterGateGuard("reload-secret"))
		reloader := &stubReloader{}
		server.SetReloader(reloader)
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		// Missing Authorization -> 401
		reqNoAuth := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		wNoAuth := httptest.NewRecorder()
		mux.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)
		assert.False(t, reloader.called)

		// Wrong Authorization -> 403
		reqWrong := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong")
		wWrong := httptest.NewRecorder()
		mux.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code)
		assert.False(t, reloader.called)

		// Valid master key -> 200
		reqOK := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		reqOK.Header.Set("Authorization", "Bearer reload-secret")
		wOK := httptest.NewRecorder()
		mux.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
		assert.True(t, reloader.called)
		assert.NotNil(t, reloader.ctx)

		var resp map[string]interface{}
		require.NoError(t, json.NewDecoder(wOK.Body).Decode(&resp))
		assert.Equal(t, "reloaded", resp["status"])
		assert.NotEmpty(t, resp["timestamp"])
	})

	t.Run("returns 501 JSON error when reloader is unconfigured", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusNotImplemented, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var resp struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, "config reload not configured", resp.Error.Message)
		assert.Equal(t, "server_error", resp.Error.Type)
	})

	t.Run("returns 500 JSON error when reloader fails", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		server.SetReloader(&stubReloader{err: errors.New("invalid yaml")})
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var resp struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.NotEmpty(t, resp.Error.Message)
		assert.Equal(t, "server_error", resp.Error.Type)
	})

	t.Run("rejects non-POST requests", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		server.SetReloader(&stubReloader{})

		req := httptest.NewRequest(http.MethodGet, "/admin/api/reload", nil)
		w := httptest.NewRecorder()
		server.handleReload(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})
}

type failingResponseWriter struct {
	header http.Header
	status int
}

func (f *failingResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingResponseWriter) WriteHeader(statusCode int) {
	f.status = statusCode
}

func (f *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestAdminServer_NilReceiverAndNilManagerAndErrorPaths(t *testing.T) {
	t.Run("nil receiver guards on setters", func(t *testing.T) {
		var nilServer *AdminServer
		assert.NotPanics(t, func() {
			nilServer.SetStatsProvider(&stubStatsProvider{})
			nilServer.SetReloader(&stubReloader{})
			nilServer.SetProviderCatalog(&stubProviderCatalog{})
			nilServer.SetAccountStatusProvider(&stubAccountStatusProvider{})
		})
	})

	t.Run("direct handler calls enforce guard", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), nil) // DenyAllGuard

		tests := []struct {
			name    string
			method  string
			path    string
			handler func(http.ResponseWriter, *http.Request)
		}{
			{"dashboard", http.MethodGet, "/admin", server.handleDashboard},
			{"stats", http.MethodGet, "/admin/api/stats", server.handleAPIStats},
			{"keys", http.MethodGet, "/admin/api/keys", server.handleAPIKeys},
			{"create", http.MethodPost, "/admin/api/keys/create", server.handleCreateKey},
			{"delete", http.MethodDelete, "/admin/api/keys/delete?key=k1", server.handleDeleteKey},
			{"reload", http.MethodPost, "/admin/api/reload", server.handleReload},
			{"providers", http.MethodGet, "/admin/api/providers", server.handleAPIProviders},
			{"accounts", http.MethodGet, "/admin/api/accounts", server.handleAPIAccounts},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, tc.path, nil)
				w := httptest.NewRecorder()
				tc.handler(w, req)
				assert.Equal(t, http.StatusForbidden, w.Code)
			})
		}
	})

	t.Run("nil virtualKeyManager returns 503 on key endpoints", func(t *testing.T) {
		server := NewAdminServer(nil, allowGuard())

		t.Run("list keys", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
			w := httptest.NewRecorder()
			server.handleAPIKeys(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})

		t.Run("create key", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{}`))
			w := httptest.NewRecorder()
			server.handleCreateKey(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})

		t.Run("delete key", func(t *testing.T) {
			req := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key=id1", nil)
			w := httptest.NewRecorder()
			server.handleDeleteKey(w, req)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		})
	})

	t.Run("handleDashboard 404, data error, and template write error", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())

		// Unknown subpath -> 404
		req404 := httptest.NewRequest(http.MethodGet, "/admin/unknown", nil)
		w404 := httptest.NewRecorder()
		server.handleDashboard(w404, req404)
		assert.Equal(t, http.StatusNotFound, w404.Code)

		// Canceled context -> ListKeys fails -> 500
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reqErr := httptest.NewRequest(http.MethodGet, "/admin/", nil).WithContext(ctx)
		wErr := httptest.NewRecorder()
		server.handleDashboard(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		// Failing writer during template execution
		reqWrite := httptest.NewRequest(http.MethodGet, "/admin", nil)
		fw := &failingResponseWriter{}
		server.handleDashboard(fw, reqWrite)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})

	t.Run("handleAPIStats method not allowed, data error, and encode error", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())

		reqPost := httptest.NewRequest(http.MethodPost, "/admin/api/stats", nil)
		wPost := httptest.NewRecorder()
		server.handleAPIStats(wPost, reqPost)
		assert.Equal(t, http.StatusMethodNotAllowed, wPost.Code)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reqErr := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil).WithContext(ctx)
		wErr := httptest.NewRecorder()
		server.handleAPIStats(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		reqWrite := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil)
		fw := &failingResponseWriter{}
		server.handleAPIStats(fw, reqWrite)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})

	t.Run("handleAPIKeys usage stats, list error, and encode error", func(t *testing.T) {
		manager := newMockManager()
		lastUsed := time.Now().UTC().Truncate(time.Second)
		k, err := manager.CreateKey(context.Background(), &auth.KeyRequest{Name: "Used Key"})
		require.NoError(t, err)
		k.UsageStats = &auth.UsageStats{
			TotalCost: 12.34,
			LastUsed:  &lastUsed,
		}
		server := NewAdminServer(manager, allowGuard())

		reqOK := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		wOK := httptest.NewRecorder()
		server.handleAPIKeys(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
		var keys []KeyInfo
		require.NoError(t, json.NewDecoder(wOK.Body).Decode(&keys))
		require.Len(t, keys, 1)
		assert.InDelta(t, 12.34, keys[0].Used, 1e-9)
		require.NotNil(t, keys[0].LastUsed)
		assert.True(t, lastUsed.Equal(*keys[0].LastUsed))

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reqErr := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil).WithContext(ctx)
		wErr := httptest.NewRecorder()
		server.handleAPIKeys(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		reqWrite := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		fw := &failingResponseWriter{}
		server.handleAPIKeys(fw, reqWrite)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})

	t.Run("handleCreateKey manager error and encode error", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		reqErr := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"k"}`)).WithContext(ctx)
		wErr := httptest.NewRecorder()
		server.handleCreateKey(wErr, reqErr)
		assert.Equal(t, http.StatusInternalServerError, wErr.Code)

		reqWrite := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"k","description":"desc"}`))
		fw := &failingResponseWriter{}
		server.handleCreateKey(fw, reqWrite)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})

	t.Run("handleDeleteKey and handleReload encode error", func(t *testing.T) {
		manager := newMockManager()
		k, err := manager.CreateKey(context.Background(), &auth.KeyRequest{Name: "Del"})
		require.NoError(t, err)
		server := NewAdminServer(manager, allowGuard())
		server.SetReloader(&stubReloader{})

		reqDel := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key="+k.ID, nil)
		fwDel := &failingResponseWriter{}
		server.handleDeleteKey(fwDel, reqDel)
		assert.Equal(t, http.StatusInternalServerError, fwDel.status)

		reqReload := httptest.NewRequest(http.MethodPost, "/admin/api/reload", nil)
		fwReload := &failingResponseWriter{}
		server.handleReload(fwReload, reqReload)
		assert.Equal(t, http.StatusInternalServerError, fwReload.status)
	})

	t.Run("getDashboardData clamps negative uptime to zero", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		server.startTime = time.Now().Add(time.Hour)
		data, err := server.getDashboardData(context.Background())
		require.NoError(t, err)
		assert.Equal(t, "0s", data.SystemStatus.Uptime)
	})
}

func TestAdminServer_handleCreateKey_MaxRequestsAndListSort(t *testing.T) {
	t.Run("stores max_requests and rejects negative max_requests", func(t *testing.T) {
		realManager := auth.NewMemoryManager()
		server := NewAdminServer(realManager, allowGuard())

		negReq := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"bad","max_requests":-1}`))
		wNeg := httptest.NewRecorder()
		server.handleCreateKey(wNeg, negReq)
		assert.Equal(t, http.StatusBadRequest, wNeg.Code)

		okReq := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"scoped","max_requests":500}`))
		wOK := httptest.NewRecorder()
		server.handleCreateKey(wOK, okReq)
		assert.Equal(t, http.StatusOK, wOK.Code)

		var resp map[string]interface{}
		require.NoError(t, json.NewDecoder(wOK.Body).Decode(&resp))
		assert.Equal(t, "scoped", resp["name"])
		assert.InDelta(t, 500, resp["max_requests"], 1e-9)

		// Also create a second key and verify deterministic listing with usage & max_requests
		okReq2 := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"second"}`))
		wOK2 := httptest.NewRecorder()
		server.handleCreateKey(wOK2, okReq2)
		assert.Equal(t, http.StatusOK, wOK2.Code)

		listReq := httptest.NewRequest(http.MethodGet, "/admin/api/keys", nil)
		wList := httptest.NewRecorder()
		server.handleAPIKeys(wList, listReq)
		assert.Equal(t, http.StatusOK, wList.Code)

		var keys []KeyInfo
		require.NoError(t, json.NewDecoder(wList.Body).Decode(&keys))
		require.Len(t, keys, 2)
		var foundScoped bool
		for _, k := range keys {
			if k.Name == "scoped" {
				foundScoped = true
				require.NotNil(t, k.MaxRequests)
				assert.Equal(t, int64(500), *k.MaxRequests)
			}
		}
		assert.True(t, foundScoped)
	})
}

func TestAdminServer_handleAPIProviders(t *testing.T) {
	t.Run("enforces master auth guard", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), masterGateGuard("providers-secret"))
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		// Missing Authorization -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		wNoAuth := httptest.NewRecorder()
		mux.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Wrong Authorization -> 403
		reqWrong := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong")
		wWrong := httptest.NewRecorder()
		mux.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code)

		// Valid master key -> 200
		reqOK := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		reqOK.Header.Set("Authorization", "Bearer providers-secret")
		wOK := httptest.NewRecorder()
		mux.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
	})

	t.Run("rejects POST with 405", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/providers", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	})

	t.Run("nil provider catalog returns empty JSON slice", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.Contains(t, w.Body.String(), `"providers":[]`)

		var resp struct {
			Total      int               `json:"total"`
			Configured int               `json:"configured"`
			Providers  []ProviderSummary `json:"providers"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, 0, resp.Total)
		assert.Equal(t, 0, resp.Configured)
		assert.NotNil(t, resp.Providers)
		assert.Empty(t, resp.Providers)
	})

	t.Run("returns sorted populated provider catalog without mutating input", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		raw := []ProviderSummary{
			{Name: "openai", Type: "openai", Category: "frontier", Configured: true, ZDR: true, Accounts: 3},
			{Name: "anthropic", Type: "claude", Category: "frontier", Configured: true, ZDR: true, Accounts: 2},
			{Name: "groq", Type: "openai-compatible", Category: "inference", Configured: false, ZDR: false},
			{Name: "anthropic", Type: "bedrock", Category: "cloud", Configured: false, ZDR: true},
		}
		server.SetProviderCatalog(&stubProviderCatalog{providers: raw})

		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp struct {
			Total      int               `json:"total"`
			Configured int               `json:"configured"`
			Providers  []ProviderSummary `json:"providers"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.Equal(t, 4, resp.Total)
		assert.Equal(t, 2, resp.Configured)
		require.Len(t, resp.Providers, 4)

		// Sorted by Name, then Type
		assert.Equal(t, "anthropic", resp.Providers[0].Name)
		assert.Equal(t, "bedrock", resp.Providers[0].Type)
		assert.Equal(t, "anthropic", resp.Providers[1].Name)
		assert.Equal(t, "claude", resp.Providers[1].Type)
		assert.Equal(t, 2, resp.Providers[1].Accounts)
		assert.Equal(t, "groq", resp.Providers[2].Name)
		assert.Equal(t, "openai", resp.Providers[3].Name)
		assert.True(t, resp.Providers[3].Configured)
		assert.True(t, resp.Providers[3].ZDR)
		assert.Equal(t, 3, resp.Providers[3].Accounts)

		// Caller slice must not be mutated
		assert.Equal(t, "openai", raw[0].Name)
	})

	t.Run("handles encode write error", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		req := httptest.NewRequest(http.MethodGet, "/admin/api/providers", nil)
		fw := &failingResponseWriter{}
		server.handleAPIProviders(fw, req)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})
}

func TestAdminServer_handleAPIAccounts(t *testing.T) {
	t.Run("enforces master auth guard", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), masterGateGuard("accounts-secret"))
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		// Missing Authorization -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		wNoAuth := httptest.NewRecorder()
		mux.ServeHTTP(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Wrong Authorization -> 403
		reqWrong := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong")
		wWrong := httptest.NewRecorder()
		mux.ServeHTTP(wWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, wWrong.Code)

		// Valid master key -> 200
		reqOK := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		reqOK.Header.Set("Authorization", "Bearer accounts-secret")
		wOK := httptest.NewRecorder()
		mux.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)
	})

	t.Run("rejects POST with 405", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/accounts", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
	})

	t.Run("nil account status provider returns empty JSON slice", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		assert.Contains(t, w.Body.String(), `"accounts":[]`)

		var resp struct {
			Accounts []AccountPoolStatus `json:"accounts"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		assert.NotNil(t, resp.Accounts)
		assert.Empty(t, resp.Accounts)
	})

	t.Run("returns sorted account pool statuses without mutating input", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		raw := []AccountPoolStatus{
			{Provider: "openai", Region: "us-east", TotalKeys: 4, HealthyKeys: 3},
			{Provider: "anthropic", Region: "us-west", TotalKeys: 2, HealthyKeys: 2},
			{Provider: "openai", Region: "eu-west", TotalKeys: 3, HealthyKeys: 1},
		}
		server.SetAccountStatusProvider(&stubAccountStatusProvider{accounts: raw})

		mux := http.NewServeMux()
		server.RegisterRoutes(mux)

		req := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var resp struct {
			Accounts []AccountPoolStatus `json:"accounts"`
		}
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		require.Len(t, resp.Accounts, 3)

		// Sorted by Provider, then Region
		assert.Equal(t, AccountPoolStatus{Provider: "anthropic", Region: "us-west", TotalKeys: 2, HealthyKeys: 2}, resp.Accounts[0])
		assert.Equal(t, AccountPoolStatus{Provider: "openai", Region: "eu-west", TotalKeys: 3, HealthyKeys: 1}, resp.Accounts[1])
		assert.Equal(t, AccountPoolStatus{Provider: "openai", Region: "us-east", TotalKeys: 4, HealthyKeys: 3}, resp.Accounts[2])

		// Caller slice must not be mutated
		assert.Equal(t, "openai", raw[0].Provider)
	})

	t.Run("handles encode write error", func(t *testing.T) {
		server := NewAdminServer(newMockManager(), allowGuard())
		req := httptest.NewRequest(http.MethodGet, "/admin/api/accounts", nil)
		fw := &failingResponseWriter{}
		server.handleAPIAccounts(fw, req)
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})
}

func TestAdminServer_DashboardConsole(t *testing.T) {
	masterSecret := "super-secret-master-never-in-html"
	manager := newMockManager()
	server := NewAdminServer(manager, masterGateGuard(masterSecret))
	server.SetStatsProvider(&stubStatsProvider{
		snap: StatsSnapshot{
			TotalRequests:  4242,
			ActiveRequests: 7,
			TotalTokens:    987654,
			TotalCostUSD:   12.3456,
			EndpointCount:  9,
		},
	})

	mux := http.NewServeMux()
	server.RegisterRoutes(mux)

	req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.Header.Set("Authorization", "Bearer "+masterSecret)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "text/html")
	assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	assert.Equal(t, "nosniff", w.Header().Get("X-Content-Type-Options"))
	assert.Contains(t, w.Header().Get("Content-Security-Policy"), "default-src 'self'")

	html := w.Body.String()

	// Security invariants: no raw secrets, no CDN dependencies, no localStorage/cookie usage, no innerHTML
	assert.NotContains(t, html, masterSecret)
	assert.NotContains(t, html, "<script src=")
	assert.NotContains(t, html, "<link rel=\"stylesheet\"")
	assert.NotContains(t, html, "localStorage.")
	assert.NotContains(t, html, "document.cookie")
	assert.NotContains(t, html, "innerHTML")

	// Brand & SSR KPI values
	assert.Contains(t, html, "Ogem Admin Dashboard")
	assert.Contains(t, html, "4242")
	assert.Contains(t, html, "987654")
	assert.Contains(t, html, "$12.3456")
	assert.Contains(t, html, "master-key-input")

	// Tab 1: Overview
	assert.Contains(t, html, `id="panel-overview"`)
	assert.Contains(t, html, "Reload Config")
	assert.Contains(t, html, "/admin/api/reload")
	assert.Contains(t, html, "/admin/api/accounts")

	// Tab 2: Virtual Keys & Quick Connect (all 5 client snippets)
	assert.Contains(t, html, `id="panel-keys"`)
	assert.Contains(t, html, "window.location.origin")
	assert.Contains(t, html, "ANTHROPIC_BASE_URL")
	assert.Contains(t, html, "ANTHROPIC_API_KEY")
	assert.Contains(t, html, "OPENAI_BASE_URL")
	assert.Contains(t, html, "OPENAI_API_KEY")
	assert.Contains(t, html, "GOOGLE_GEMINI_BASE_URL")
	assert.Contains(t, html, "GEMINI_API_KEY")
	assert.Contains(t, html, "OPENROUTER_BASE_URL")
	assert.Contains(t, html, "/api/v1")
	assert.Contains(t, html, "/v1/mcp")

	// Tab 3: 137 Providers Explorer
	assert.Contains(t, html, `id="panel-providers"`)
	assert.Contains(t, html, "137 Providers Explorer")
	assert.Contains(t, html, "/admin/api/providers")

	// Tab 4: API Playground & all 6 attribution headers
	assert.Contains(t, html, `id="panel-playground"`)
	assert.Contains(t, html, "/v1/chat/completions")
	assert.Contains(t, html, "/v1/messages")
	assert.Contains(t, html, "/v1beta/models/")
	assert.Contains(t, html, ":generateContent")
	assert.Contains(t, html, "sessionStorage")
	assert.Contains(t, html, "X-Ogem-Provider")
	assert.Contains(t, html, "X-Ogem-Model")
	assert.Contains(t, html, "X-Ogem-Latency-Ms")
	assert.Contains(t, html, "X-Ogem-Cost-USD")
	assert.Contains(t, html, "X-Ogem-Cache")
	assert.Contains(t, html, "X-Ogem-Hedged")
}
