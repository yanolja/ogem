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
	ID         string     `json:"id"`
	VirtualKey string     `json:"virtual_key"`
	Budget     *float64   `json:"budget"`
	Used       float64    `json:"used"`
	Models     []string   `json:"models,omitempty"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsed   *time.Time `json:"last_used"`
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
		ID:        id,
		Key:       keyValue,
		Name:      req.Name,
		Models:    req.Models,
		Budget:    req.Budget,
		CreatedAt: time.Now(),
		IsActive:  true,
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
