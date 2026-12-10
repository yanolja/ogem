package server

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/state"
)

func TestHandleNextHubServiceDefinition_DynamicAndBaseURL(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       t.TempDir(),
		NextHub: &config.NextHubConfig{
			Enabled:       true,
			DisplayName:   "Ogem Gateway",
			Description:   "Unified LLM gateway",
			Documentation: "https://docs.example.com/ogem",
		},
		PassthroughRoutes: []config.PassthroughRouteConfig{
			{
				Name:            "systemone",
				Description:     "SystemOne public pass-through",
				PathPrefix:      "/typesafe/v1/systemone",
				TargetURL:       "https://api.example.com/systemone",
				AllowedMethods:  []string{"POST"},
				PublicInNextHub: true,
			},
			{
				Name:            "internal-hidden",
				PathPrefix:      "/internal/secret",
				TargetURL:       "https://api.example.com/secret",
				PublicInNextHub: false,
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	t.Run("rejects non-GET with 405", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/nexthub/service.json", nil)
		rec := httptest.NewRecorder()
		proxy.HandleNextHubServiceDefinition(rec, req)
		assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	})

	t.Run("generates canonical routes plus public passthrough routes and computes baseUrl from X-Forwarded-Proto", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "http://gw.example.com/nexthub/service.json", nil)
		req.Host = "gw.example.com"
		req.Header.Set("X-Forwarded-Proto", "https")

		rec := httptest.NewRecorder()
		proxy.HandleNextHubServiceDefinition(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var def nextHubServiceDefinition
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &def))

		assert.Equal(t, "Ogem Gateway", def.DisplayName)
		assert.Equal(t, "Unified LLM gateway", def.Description)
		assert.Equal(t, "https://docs.example.com/ogem", def.Documentation)
		assert.Equal(t, "https://gw.example.com", def.BaseURL)

		paths := make(map[string]bool, len(def.Operations))
		for _, op := range def.Operations {
			paths[op.Path] = true
		}

		expectedCanonical := []string{
			"/v1/models",
			"/v1/chat/completions",
			"/v1/responses",
			"/v1/messages",
			"/v1/messages/count_tokens",
			"/v1/messages/batches",
			"/v1/messages/batches/:batch_id",
			"/v1/messages/batches/:batch_id/results",
			"/v1/messages/batches/:batch_id/cancel",
			"/v1/embeddings",
			"/v1/images/generations",
			"/v1/images/edits",
			"/v1/audio/speech",
			"/v1/audio/transcriptions",
			"/v1/rerank",
			"/v1/moderations",
		}
		for _, p := range expectedCanonical {
			assert.True(t, paths[p], "expected canonical operation path %s", p)
		}
		assert.True(t, paths["/typesafe/v1/systemone"], "expected public passthrough route")
		assert.False(t, paths["/internal/secret"], "private passthrough route must not be exported")
	})

	t.Run("sanitizes untrusted X-Forwarded-Proto and Host headers and uses TLS fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "https://example.com/nexthub/service.json", nil)
		req.TLS = &tls.ConnectionState{}
		req.Host = "evil.com/path?x=1"
		req.Header.Set("X-Forwarded-Proto", "javascript")

		rec := httptest.NewRecorder()
		proxy.HandleNextHubServiceDefinition(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var def nextHubServiceDefinition
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &def))
		assert.Equal(t, "https://localhost", def.BaseURL)
	})
}

func TestHandleNextHubServiceDefinition_FromFile(t *testing.T) {
	tmpDir := t.TempDir()
	defFile := filepath.Join(tmpDir, "service.json")
	require.NoError(t, os.WriteFile(defFile, []byte(`{
		"displayName": "Custom File Service",
		"description": "Loaded from disk",
		"documentation": "https://docs.local",
		"baseUrl": "http://placeholder.invalid",
		"operations": [{"name": "custom_op", "method": "POST", "path": "/v1/custom"}]
	}`), 0o600))

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       tmpDir,
		NextHub: &config.NextHubConfig{
			Enabled:               true,
			BaseURL:               "https://prod.gateway.example.com/",
			ServiceDefinitionFile: defFile,
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	req := httptest.NewRequest(http.MethodGet, "/nexthub/service.json", nil)
	rec := httptest.NewRecorder()
	proxy.HandleNextHubServiceDefinition(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)

	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	assert.Equal(t, "Custom File Service", out["displayName"])
	assert.Equal(t, "https://prod.gateway.example.com", out["baseUrl"])
}
