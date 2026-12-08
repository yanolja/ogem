package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/state"
)

// repeatByteReader streams remaining copies of b without allocating a full backing slice.
type repeatByteReader struct {
	b         byte
	remaining int64
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = r.b
	}
	r.remaining -= n
	return int(n), nil
}

func oversizedJSONReader(limit int64) io.Reader {
	return io.MultiReader(
		strings.NewReader(`{"payload":"`),
		&repeatByteReader{b: 'a', remaining: limit + 1},
		strings.NewReader(`"}`),
	)
}

func oversizedMultipartRequest(method, target string, payloadBytes int64) *http.Request {
	const boundary = "ogem-test-boundary"
	header := "--" + boundary + "\r\n" +
		`Content-Disposition: form-data; name="file"; filename="oversized.jsonl"` + "\r\n" +
		"Content-Type: application/octet-stream\r\n\r\n"
	footer := "\r\n--" + boundary + "--\r\n"
	body := io.MultiReader(
		strings.NewReader(header),
		&repeatByteReader{b: 'x', remaining: payloadBytes},
		strings.NewReader(footer),
	)
	req := httptest.NewRequest(method, target, body)
	req.Header.Set("Content-Type", "multipart/form-data; boundary="+boundary)
	return req
}

func setupAuthTestServer(t *testing.T) (*ModelProxy, auth.Manager) {
	t.Helper()
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()

	cfg := &config.Config{
		FileStorageDir:    tmpDir,
		RetryInterval:     "1m",
		PingInterval:      "1h",
		OgemApiKey:        "api-secret",
		MasterApiKey:      "master-secret",
		EnableVirtualKeys: true,
	}

	stateManager, cleanup := state.NewMemoryManager(1024 * 1024)
	t.Cleanup(cleanup)

	fileManager, err := files.NewManager(tmpDir, logger)
	require.NoError(t, err)

	authManager := auth.NewMemoryManager()
	authGate := auth.NewGate(auth.GateConfig{
		APIKey:            auth.NewSecret(cfg.OgemApiKey),
		MasterKey:         auth.NewSecret(cfg.MasterApiKey),
		VirtualKeys:       authManager,
		EnableVirtualKeys: true,
	})

	proxy := &ModelProxy{
		config:       cfg,
		logger:       logger,
		stateManager: stateManager,
		cleanup:      cleanup,
		fileManager:  fileManager,
		authManager:  authManager,
		authGate:     authGate,
	}
	return proxy, authManager
}

func TestRequestBodyLimits_OversizedJSONReturns413(t *testing.T) {
	proxy, _ := setupAuthTestServer(t)

	tests := []struct {
		name    string
		path    string
		limit   int64
		authHdr string
		handler http.HandlerFunc
	}{
		{
			name:    "HandleCostEstimate exceeds 1 MiB limit",
			path:    "/v1/cost/estimate",
			limit:   maxEstimateBodyBytes,
			handler: proxy.HandleCostEstimate,
		},
		{
			name:    "HandleFineTuningJobCreate exceeds 1 MiB limit",
			path:    "/v1/fine_tuning/jobs",
			limit:   maxEstimateBodyBytes,
			handler: proxy.HandleFineTuningJobCreate,
		},
		{
			name:    "HandleCreateKey exceeds 64 KiB limit",
			path:    "/v1/keys",
			limit:   maxControlBodyBytes,
			authHdr: "Bearer master-secret",
			handler: proxy.HandleCreateKey,
		},
		{
			name:    "HandleChatCompletions exceeds 32 MiB limit",
			path:    "/v1/chat/completions",
			limit:   maxInferenceBodyBytes,
			handler: proxy.HandleChatCompletions,
		},
		{
			name:    "HandleEmbeddings exceeds 32 MiB limit",
			path:    "/v1/embeddings",
			limit:   maxInferenceBodyBytes,
			handler: proxy.HandleEmbeddings,
		},
		{
			name:    "HandleImages exceeds 32 MiB limit",
			path:    "/v1/images/generations",
			limit:   maxInferenceBodyBytes,
			handler: proxy.HandleImages,
		},
		{
			name:    "HandleAudioSpeech exceeds 32 MiB limit",
			path:    "/v1/audio/speech",
			limit:   maxInferenceBodyBytes,
			handler: proxy.HandleAudioSpeech,
		},
		{
			name:    "HandleModerations exceeds 32 MiB limit",
			path:    "/v1/moderations",
			limit:   maxInferenceBodyBytes,
			handler: proxy.HandleModerations,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tc.path, oversizedJSONReader(tc.limit))
			req.Header.Set("Content-Type", "application/json")
			if tc.authHdr != "" {
				req.Header.Set("Authorization", tc.authHdr)
			}
			w := httptest.NewRecorder()

			tc.handler(w, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		})
	}
}

func TestRequestBodyLimits_OversizedMultipartReturns413(t *testing.T) {
	proxy, _ := setupAuthTestServer(t)

	tests := []struct {
		name    string
		path    string
		handler http.HandlerFunc
	}{
		{
			name:    "HandleFilesUpload exceeds 32 MiB limit",
			path:    "/v1/files",
			handler: proxy.HandleFilesUpload,
		},
		{
			name:    "HandleAudioTranscriptions exceeds 32 MiB limit",
			path:    "/v1/audio/transcriptions",
			handler: proxy.HandleAudioTranscriptions,
		},
		{
			name:    "HandleAudioTranslations exceeds 32 MiB limit",
			path:    "/v1/audio/translations",
			handler: proxy.HandleAudioTranslations,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := oversizedMultipartRequest(http.MethodPost, tc.path, maxInferenceBodyBytes+1024)
			w := httptest.NewRecorder()

			tc.handler(w, req)

			assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code)
		})
	}
}

func TestVirtualKeyHandlers_AuthAndMasking(t *testing.T) {
	proxy, authManager := setupAuthTestServer(t)

	// Pre-create a second tenant key for cross-tenant authorization checks.
	keyB, err := authManager.CreateKey(context.Background(), &auth.KeyRequest{Name: "tenant-b"})
	require.NoError(t, err)

	var createdKey auth.KeyResponse

	t.Run("HandleCreateKey enforces master key and returns raw key once", func(t *testing.T) {
		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"tenant-a"}`))
		wNoAuth := httptest.NewRecorder()
		proxy.HandleCreateKey(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Data-plane API key (not master) -> 403
		reqAPI := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"tenant-a"}`))
		reqAPI.Header.Set("Authorization", "Bearer api-secret")
		wAPI := httptest.NewRecorder()
		proxy.HandleCreateKey(wAPI, reqAPI)
		assert.Equal(t, http.StatusForbidden, wAPI.Code)

		// Virtual key -> 403
		reqVK := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"tenant-a"}`))
		reqVK.Header.Set("Authorization", "Bearer "+keyB.Key)
		wVK := httptest.NewRecorder()
		proxy.HandleCreateKey(wVK, reqVK)
		assert.Equal(t, http.StatusForbidden, wVK.Code)

		// Master key -> 200 with full newly generated key
		reqMaster := httptest.NewRequest(http.MethodPost, "/v1/keys", strings.NewReader(`{"name":"tenant-a"}`))
		reqMaster.Header.Set("Authorization", "Bearer master-secret")
		wMaster := httptest.NewRecorder()
		proxy.HandleCreateKey(wMaster, reqMaster)
		require.Equal(t, http.StatusOK, wMaster.Code)

		require.NoError(t, json.NewDecoder(wMaster.Body).Decode(&createdKey))
		assert.NotEmpty(t, createdKey.ID)
		assert.Equal(t, "tenant-a", createdKey.Name)
		assert.True(t, strings.HasPrefix(createdKey.Key, "ogem-"))
		assert.NotContains(t, createdKey.Key, "****")
	})

	t.Run("HandleListKeys enforces master key and masks all keys", func(t *testing.T) {
		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
		wNoAuth := httptest.NewRecorder()
		proxy.HandleListKeys(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Virtual key -> 403
		reqVK := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
		reqVK.Header.Set("Authorization", "Bearer "+createdKey.Key)
		wVK := httptest.NewRecorder()
		proxy.HandleListKeys(wVK, reqVK)
		assert.Equal(t, http.StatusForbidden, wVK.Code)

		// Master key -> 200 with masked keys
		reqMaster := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
		reqMaster.Header.Set("Authorization", "Bearer master-secret")
		wMaster := httptest.NewRecorder()
		proxy.HandleListKeys(wMaster, reqMaster)
		require.Equal(t, http.StatusOK, wMaster.Code)

		var listed []auth.KeyResponse
		require.NoError(t, json.NewDecoder(wMaster.Body).Decode(&listed))
		require.Len(t, listed, 2)

		rawByID := map[string]string{
			createdKey.ID: createdKey.Key,
			keyB.ID:       keyB.Key,
		}
		for _, item := range listed {
			raw, ok := rawByID[item.ID]
			require.True(t, ok, "unexpected key id %s", item.ID)
			assert.NotEqual(t, raw, item.Key, "listed key must not expose raw secret")
			assert.Equal(t, auth.MaskKey(raw), item.Key)
		}
	})

	t.Run("HandleGetKey enforces master or owner auth and masks key", func(t *testing.T) {
		path := "/v1/keys/" + createdKey.ID

		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(http.MethodGet, path, nil)
		wNoAuth := httptest.NewRecorder()
		proxy.HandleGetKey(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Data-plane API key (not master, not key owner) -> 403
		reqAPI := httptest.NewRequest(http.MethodGet, path, nil)
		reqAPI.Header.Set("Authorization", "Bearer api-secret")
		wAPI := httptest.NewRecorder()
		proxy.HandleGetKey(wAPI, reqAPI)
		assert.Equal(t, http.StatusForbidden, wAPI.Code)

		// Another tenant's virtual key -> 403
		reqOther := httptest.NewRequest(http.MethodGet, path, nil)
		reqOther.Header.Set("Authorization", "Bearer "+keyB.Key)
		wOther := httptest.NewRecorder()
		proxy.HandleGetKey(wOther, reqOther)
		assert.Equal(t, http.StatusForbidden, wOther.Code)

		// Key owner -> 200 with masked key
		reqOwner := httptest.NewRequest(http.MethodGet, path, nil)
		reqOwner.Header.Set("Authorization", "Bearer "+createdKey.Key)
		wOwner := httptest.NewRecorder()
		proxy.HandleGetKey(wOwner, reqOwner)
		require.Equal(t, http.StatusOK, wOwner.Code)

		var ownerResp auth.KeyResponse
		require.NoError(t, json.NewDecoder(wOwner.Body).Decode(&ownerResp))
		assert.Equal(t, createdKey.ID, ownerResp.ID)
		assert.NotEqual(t, createdKey.Key, ownerResp.Key)
		assert.Equal(t, auth.MaskKey(createdKey.Key), ownerResp.Key)

		// Master key -> 200 with masked key
		reqMaster := httptest.NewRequest(http.MethodGet, path, nil)
		reqMaster.Header.Set("Authorization", "Bearer master-secret")
		wMaster := httptest.NewRecorder()
		proxy.HandleGetKey(wMaster, reqMaster)
		require.Equal(t, http.StatusOK, wMaster.Code)

		var masterResp auth.KeyResponse
		require.NoError(t, json.NewDecoder(wMaster.Body).Decode(&masterResp))
		assert.Equal(t, createdKey.ID, masterResp.ID)
		assert.NotEqual(t, createdKey.Key, masterResp.Key)
		assert.Equal(t, auth.MaskKey(createdKey.Key), masterResp.Key)
	})

	t.Run("HandleDeleteKey enforces master key only", func(t *testing.T) {
		path := "/v1/keys/" + createdKey.ID

		// Unauthenticated -> 401
		reqNoAuth := httptest.NewRequest(http.MethodDelete, path, nil)
		wNoAuth := httptest.NewRecorder()
		proxy.HandleDeleteKey(wNoAuth, reqNoAuth)
		assert.Equal(t, http.StatusUnauthorized, wNoAuth.Code)

		// Key owner cannot delete their own key -> 403
		reqOwner := httptest.NewRequest(http.MethodDelete, path, nil)
		reqOwner.Header.Set("Authorization", "Bearer "+createdKey.Key)
		wOwner := httptest.NewRecorder()
		proxy.HandleDeleteKey(wOwner, reqOwner)
		assert.Equal(t, http.StatusForbidden, wOwner.Code)

		// Master key -> 204 No Content
		reqMaster := httptest.NewRequest(http.MethodDelete, path, nil)
		reqMaster.Header.Set("Authorization", "Bearer master-secret")
		wMaster := httptest.NewRecorder()
		proxy.HandleDeleteKey(wMaster, reqMaster)
		assert.Equal(t, http.StatusNoContent, wMaster.Code)

		// Deleted key is no longer retrievable -> 404
		reqAfter := httptest.NewRequest(http.MethodGet, path, nil)
		reqAfter.Header.Set("Authorization", "Bearer master-secret")
		wAfter := httptest.NewRecorder()
		proxy.HandleGetKey(wAfter, reqAfter)
		assert.Equal(t, http.StatusNotFound, wAfter.Code)
	})
}
