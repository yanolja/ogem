package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/auth"
)

// KeyInfo matches the structure returned by handleAPIKeys.
type KeyInfo struct {
	ID          string     `json:"id"`
	VirtualKey  string     `json:"virtual_key"`
	Budget      *float64   `json:"budget"`
	Used        float64    `json:"used"`
	Permissions []string   `json:"permissions"`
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
			Models: []string{"gpt-4"},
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
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("creates key and returns plaintext once", func(t *testing.T) {
		budget := 50.0
		requestBody := map[string]interface{}{
			"budget":      budget,
			"permissions": []string{"chat", "embeddings"},
		}
		body, _ := json.Marshal(requestBody)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var response map[string]interface{}
		err := json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)
		assert.NotEmpty(t, response["id"])
		assert.Contains(t, response["virtual_key"].(string), "ogem-secret-value-")
		assert.Equal(t, budget, response["budget"])
	})

	t.Run("uses default permissions", func(t *testing.T) {
		requestBody := map[string]interface{}{}
		body, _ := json.Marshal(requestBody)

		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusOK, w.Code)

		var response map[string]interface{}
		err := json.NewDecoder(w.Body).Decode(&response)
		require.NoError(t, err)

		permissions := response["permissions"].([]interface{})
		assert.Contains(t, permissions, "chat")
		assert.Contains(t, permissions, "embeddings")
	})

	t.Run("rejects negative budget", func(t *testing.T) {
		neg := -5.0
		body, _ := json.Marshal(map[string]interface{}{"budget": neg})
		req := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", bytes.NewReader(body))
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusBadRequest, w.Code)
	})

	t.Run("rejects non-POST requests", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/keys/create", nil)
		w := httptest.NewRecorder()

		server.handleCreateKey(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})

	t.Run("handles invalid JSON", func(t *testing.T) {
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

func TestAdminServer_getDashboardData(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("returns dashboard data", func(t *testing.T) {
		budget := 100.0
		for i := 0; i < 3; i++ {
			_, err := manager.CreateKey(context.Background(), &auth.KeyRequest{
				Name:   "Test Key",
				Budget: &budget,
			})
			require.NoError(t, err)
		}

		data, err := server.getDashboardData()
		require.NoError(t, err)
		assert.NotNil(t, data)
		assert.Equal(t, 3, data.ActiveKeys)
		assert.NotZero(t, data.TotalRequests)
	})

	t.Run("handles empty key list", func(t *testing.T) {
		emptyManager := newMockManager()
		emptyServer := NewAdminServer(emptyManager, allowGuard())

		data, err := emptyServer.getDashboardData()
		require.NoError(t, err)
		assert.NotNil(t, data)
		assert.Equal(t, 0, data.ActiveKeys)
	})
}

func TestAdminServer_handleAPIStats(t *testing.T) {
	manager := newMockManager()
	server := NewAdminServer(manager, allowGuard())

	t.Run("returns stats JSON", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil)
		w := httptest.NewRecorder()

		server.handleAPIStats(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "application/json", w.Header().Get("Content-Type"))

		var data DashboardData
		err := json.NewDecoder(w.Body).Decode(&data)
		require.NoError(t, err)
		assert.NotNil(t, data.SystemStatus)
	})
}
