package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/alerting"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/state"
)

func TestAlertsRoutes_MasterGuardedAndStatusSnapshot(t *testing.T) {
	t.Run("disabled alerting returns enabled=false with empty slices and requires master key", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{ //nolint:gosec // synthetic test fixture keys
			OgemApiKey:     "data-plane-key",
			MasterApiKey:   "master-secret",
			FileStorageDir: t.TempDir(),
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		mux := http.NewServeMux()
		proxy.RegisterAlertsRoutes(mux)

		// Unauthenticated -> 401
		reqUnauth := httptest.NewRequest(http.MethodGet, "/v1/alerts/status", nil)
		recUnauth := httptest.NewRecorder()
		mux.ServeHTTP(recUnauth, reqUnauth)
		assert.Equal(t, http.StatusUnauthorized, recUnauth.Code)

		// Wrong key -> 403
		reqWrong := httptest.NewRequest(http.MethodGet, "/v1/alerts/status", nil)
		reqWrong.Header.Set("Authorization", "Bearer data-plane-key")
		recWrong := httptest.NewRecorder()
		mux.ServeHTTP(recWrong, reqWrong)
		assert.Equal(t, http.StatusForbidden, recWrong.Code)

		// Non-GET with master key -> 405
		reqPost := httptest.NewRequest(http.MethodPost, "/v1/alerts/status", nil)
		reqPost.Header.Set("Authorization", "Bearer master-secret")
		recPost := httptest.NewRecorder()
		mux.ServeHTTP(recPost, reqPost)
		assert.Equal(t, http.StatusMethodNotAllowed, recPost.Code)

		// Valid GET with master key -> 200 disabled payload
		reqOK := httptest.NewRequest(http.MethodGet, "/v1/alerts/status", nil)
		reqOK.Header.Set("Authorization", "Bearer master-secret")
		recOK := httptest.NewRecorder()
		mux.ServeHTTP(recOK, reqOK)
		require.Equal(t, http.StatusOK, recOK.Code)

		var snap alerting.StatusSnapshot
		require.NoError(t, json.Unmarshal(recOK.Body.Bytes(), &snap))
		assert.False(t, snap.Enabled)
		assert.NotNil(t, snap.RecentAlerts)
		assert.Empty(t, snap.RecentAlerts)
		assert.NotNil(t, snap.ActiveEpisodes)
		assert.Empty(t, snap.ActiveEpisodes)
	})

	t.Run("enabled alerting reports recent alerts and counters", func(t *testing.T) {
		sm, cleanup := state.NewMemoryManager(16 << 20)
		cfg := &config.Config{
			MasterApiKey:   "master-secret",
			FileStorageDir: t.TempDir(),
			Alerting: &alerting.Config{
				Enabled:          true,
				CreditExhaustion: true,
				QuietPeriod:      time.Minute,
			},
		}
		proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer proxy.Shutdown()

		proxy.AlertMonitor().ObserveUpstreamFailure(
			context.Background(),
			"openai",
			"gpt-6.2-sol",
			"/v1/chat/completions",
			http.StatusPaymentRequired,
			"insufficient_quota: billing hard limit reached",
			"caller-1",
		)

		mux := http.NewServeMux()
		proxy.RegisterAlertsRoutes(mux)

		req := httptest.NewRequest(http.MethodGet, "/v1/alerts/status", nil)
		req.Header.Set("Authorization", "Bearer master-secret")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code)

		var snap alerting.StatusSnapshot
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &snap))
		assert.True(t, snap.Enabled)
		require.Len(t, snap.RecentAlerts, 1)
		assert.Equal(t, alerting.AlertKindCreditExhaustion, snap.RecentAlerts[0].Kind)
		assert.Equal(t, int64(1), snap.Counters.Fired)
	})
}
