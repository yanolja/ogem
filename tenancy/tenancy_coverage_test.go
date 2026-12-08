package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/monitoring"
)

type failingTenancyResponseWriter struct {
	header http.Header
	status int
}

func (f *failingTenancyResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingTenancyResponseWriter) WriteHeader(code int) {
	f.status = code
}

func (f *failingTenancyResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

type stubAuthManager struct{}

func (stubAuthManager) ValidateKey(ctx context.Context, key string) (*auth.VirtualKey, error) {
	return nil, nil
}
func (stubAuthManager) CreateKey(ctx context.Context, req *auth.KeyRequest) (*auth.KeyResponse, error) {
	return nil, nil
}
func (stubAuthManager) ListKeys(ctx context.Context) ([]*auth.VirtualKey, error) { return nil, nil }
func (stubAuthManager) DeleteKey(ctx context.Context, keyID string) error        { return nil }

func TestTenantAPI_DirectGuardEnforcementAndErrorPaths(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tm, err := NewTenantManager(DefaultTenantConfig(), nil, nil, logger)
	require.NoError(t, err)
	defer tm.Stop()

	t.Run("direct calls to every handler enforce nil/deny guard", func(t *testing.T) {
		api := NewTenantAPI(tm, nil, logger) // DenyAllGuard

		handlers := []struct {
			name    string
			method  string
			path    string
			handler http.HandlerFunc
		}{
			{"CreateTenant", http.MethodPost, "/tenants", api.CreateTenant},
			{"GetTenant", http.MethodGet, "/tenants/t1", api.GetTenant},
			{"UpdateTenant", http.MethodPut, "/tenants/t1", api.UpdateTenant},
			{"DeleteTenant", http.MethodDelete, "/tenants/t1", api.DeleteTenant},
			{"ListTenants", http.MethodGet, "/tenants", api.ListTenants},
			{"ActivateTenant", http.MethodPost, "/tenants/t1/activate", api.ActivateTenant},
			{"SuspendTenant", http.MethodPost, "/tenants/t1/suspend", api.SuspendTenant},
			{"GetTenantUsage", http.MethodGet, "/tenants/t1/usage", api.GetTenantUsage},
			{"GetTenantLimits", http.MethodGet, "/tenants/t1/limits", api.GetTenantLimits},
			{"UpdateTenantLimits", http.MethodPut, "/tenants/t1/limits", api.UpdateTenantLimits},
			{"GetTenantSettings", http.MethodGet, "/tenants/t1/settings", api.GetTenantSettings},
			{"UpdateTenantSettings", http.MethodPut, "/tenants/t1/settings", api.UpdateTenantSettings},
			{"GetTenantSecurity", http.MethodGet, "/tenants/t1/security", api.GetTenantSecurity},
			{"UpdateTenantSecurity", http.MethodPut, "/tenants/t1/security", api.UpdateTenantSecurity},
			{"GetTenantSubscription", http.MethodGet, "/tenants/t1/subscription", api.GetTenantSubscription},
			{"UpdateTenantSubscription", http.MethodPut, "/tenants/t1/subscription", api.UpdateTenantSubscription},
			{"CheckTenantAccess", http.MethodPost, "/tenants/t1/access-check", api.CheckTenantAccess},
			{"GetTenantStats", http.MethodGet, "/tenants/stats", api.GetTenantStats},
			{"GetTenantAnalytics", http.MethodGet, "/tenants/t1/analytics", api.GetTenantAnalytics},
		}

		for _, tc := range handlers {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(tc.method, tc.path, nil)
				w := httptest.NewRecorder()
				tc.handler(w, req)
				assert.Equal(t, http.StatusForbidden, w.Code)
			})
		}
	})

	t.Run("API validation, missing tenants, invalid JSON, disabled manager errors, and writer errors", func(t *testing.T) {
		allow := auth.GuardFunc(func(*http.Request) auth.Decision { return auth.DecisionAllow })
		api := NewTenantAPI(tm, allow, logger)
		router := mux.NewRouter()
		api.RegisterRoutes(router)

		// CreateTenant with empty Type defaults to TenantTypePersonal
		reqCreate := httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(`{"id":"t-def","name":"Default Type"}`))
		wCreate := httptest.NewRecorder()
		router.ServeHTTP(wCreate, reqCreate)
		require.Equal(t, http.StatusCreated, wCreate.Code)
		var created Tenant
		require.NoError(t, json.NewDecoder(wCreate.Body).Decode(&created))
		assert.Equal(t, TenantTypePersonal, created.Type)

		// Duplicate CreateTenant -> 500
		reqDup := httptest.NewRequest(http.MethodPost, "/tenants", strings.NewReader(`{"id":"t-def","name":"Dup"}`))
		wDup := httptest.NewRecorder()
		router.ServeHTTP(wDup, reqDup)
		assert.Equal(t, http.StatusInternalServerError, wDup.Code)

		// UpdateTenant with all fields including metadata on nil Metadata map
		fullUpdate := `{
			"name":"New Name",
			"display_name":"New Display",
			"description":"New Desc",
			"type":"enterprise",
			"status":"active",
			"settings":{"log_level":"debug"},
			"limits":{"requests_per_hour":100},
			"security":{"require_sso":true},
			"organization":{"name":"Acme"},
			"subscription":{"plan":"pro"},
			"metadata":{"k":"v"}
		}`
		reqUpd := httptest.NewRequest(http.MethodPut, "/tenants/t-def", strings.NewReader(fullUpdate))
		wUpd := httptest.NewRecorder()
		router.ServeHTTP(wUpd, reqUpd)
		require.Equal(t, http.StatusOK, wUpd.Code)

		// ListTenants with offset exceeding total
		reqList := httptest.NewRequest(http.MethodGet, "/tenants?offset=999&limit=10", nil)
		wList := httptest.NewRecorder()
		router.ServeHTTP(wList, reqList)
		require.Equal(t, http.StatusOK, wList.Code)
		var listResp ListTenantsResponse
		require.NoError(t, json.NewDecoder(wList.Body).Decode(&listResp))
		assert.Empty(t, listResp.Tenants)

		// 404 checks on nonexistent tenant across endpoints
		notFoundCases := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPost, "/tenants/missing/activate", ""},
			{http.MethodPost, "/tenants/missing/suspend", ""},
			{http.MethodGet, "/tenants/missing/limits", ""},
			{http.MethodPut, "/tenants/missing/limits", `{}`},
			{http.MethodGet, "/tenants/missing/settings", ""},
			{http.MethodPut, "/tenants/missing/settings", `{}`},
			{http.MethodGet, "/tenants/missing/security", ""},
			{http.MethodPut, "/tenants/missing/security", `{}`},
			{http.MethodGet, "/tenants/missing/subscription", ""},
			{http.MethodPut, "/tenants/missing/subscription", `{}`},
			{http.MethodGet, "/tenants/missing/analytics", ""},
		}
		for _, tc := range notFoundCases {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code, "%s %s", tc.method, tc.path)
		}

		// Invalid JSON checks on PUT/POST endpoints
		badJSONCases := []struct {
			method string
			path   string
		}{
			{http.MethodPut, "/tenants/t-def"},
			{http.MethodPut, "/tenants/t-def/limits"},
			{http.MethodPut, "/tenants/t-def/settings"},
			{http.MethodPut, "/tenants/t-def/security"},
			{http.MethodPut, "/tenants/t-def/subscription"},
			{http.MethodPost, "/tenants/t-def/access-check"},
		}
		for _, tc := range badJSONCases {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{invalid`))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assert.Equal(t, http.StatusBadRequest, w.Code, "%s %s", tc.method, tc.path)
		}

		// CheckTenantAccess on missing tenant -> 500
		reqAccess := httptest.NewRequest(http.MethodPost, "/tenants/missing/access-check", strings.NewReader(`{"user_id":"u1","resource":"chat","action":"create"}`))
		wAccess := httptest.NewRecorder()
		router.ServeHTTP(wAccess, reqAccess)
		assert.Equal(t, http.StatusInternalServerError, wAccess.Code)

		// Nil request body hits r.Body == nil in decodeJSONBody
		reqNilBody := httptest.NewRequest(http.MethodPost, "/tenants", nil)
		reqNilBody.Body = nil
		wNilBody := httptest.NewRecorder()
		api.CreateTenant(wNilBody, reqNilBody)
		assert.Equal(t, http.StatusBadRequest, wNilBody.Code)

		// writeJSON encode failure logs cleanly
		fw := &failingTenancyResponseWriter{}
		api.writeJSON(fw, http.StatusOK, map[string]string{"ok": "yes"})
		assert.Equal(t, http.StatusOK, fw.status)

		// Disable multi-tenancy on manager so UpdateTenant fails with 500 on every mutating endpoint
		tm.mutex.Lock()
		tm.config.Enabled = false
		tm.mutex.Unlock()

		disabledCases := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodPut, "/tenants/t-def", `{"name":"x"}`},
			{http.MethodPost, "/tenants/t-def/activate", ""},
			{http.MethodPost, "/tenants/t-def/suspend", ""},
			{http.MethodPut, "/tenants/t-def/limits", `{}`},
			{http.MethodPut, "/tenants/t-def/settings", `{}`},
			{http.MethodPut, "/tenants/t-def/security", `{}`},
			{http.MethodPut, "/tenants/t-def/subscription", `{}`},
		}
		for _, tc := range disabledCases {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assert.Equal(t, http.StatusInternalServerError, w.Code, "%s %s", tc.method, tc.path)
		}
	})
}

func TestTenantManager_LifecycleMetricsLimitsAndBackgroundServices(t *testing.T) {
	logger := zap.NewNop().Sugar()
	ctx := context.Background()

	t.Run("nil Stop safe and zero intervals get defaults", func(t *testing.T) {
		var nilTM *TenantManager
		assert.NotPanics(t, func() { nilTM.Stop() })

		cfg := &TenantConfig{
			Enabled:            false,
			UsageResetInterval: 0,
			CleanupInterval:    0,
			StorageType:        "memory",
		}
		tm, err := NewTenantManager(cfg, nil, nil, logger)
		require.NoError(t, err)
		defer tm.Stop()
		assert.Equal(t, time.Hour, tm.config.UsageResetInterval)
		assert.Equal(t, 24*time.Hour, tm.config.CleanupInterval)

		// Disabled manager rejects UpdateTenant and DeleteTenant
		err = tm.UpdateTenant(ctx, &Tenant{ID: "t1", Name: "T1"})
		require.Error(t, err)
		err = tm.DeleteTenant(ctx, "t1")
		require.Error(t, err)
	})

	t.Run("monitoring metrics, soft/hard limits, expired subscription, validation defaults, and usage reset/cleanup", func(t *testing.T) {
		mon, err := monitoring.NewMonitoringManager(&monitoring.MonitoringConfig{Enabled: false}, logger)
		require.NoError(t, err)

		cfg := DefaultTenantConfig()
		cfg.UsageResetInterval = 5 * time.Millisecond
		cfg.CleanupInterval = time.Hour
		cfg.UsageRetentionDays = 1
		cfg.SoftLimitThreshold = 0.8

		tm, err := NewTenantManager(cfg, nil, mon, logger)
		require.NoError(t, err)
		defer tm.Stop()

		// Create tenant with empty Type and Status -> defaults populated, monitor metric recorded
		tenant := &Tenant{
			ID:   "t-mon",
			Name: "Monitored Tenant",
			Limits: &TenantLimits{
				RequestsPerHour: 10,
			},
		}
		require.NoError(t, tm.CreateTenant(ctx, tenant))
		assert.Equal(t, TenantTypePersonal, tenant.Type)
		assert.Equal(t, TenantStatusActive, tenant.Status)

		// UpdateTenant validation failure (empty name)
		err = tm.UpdateTenant(ctx, &Tenant{ID: "t-mon", Name: ""})
		require.Error(t, err)

		// UpdateTenant success records metric
		tenant.Name = "Monitored Tenant v2"
		require.NoError(t, tm.UpdateTenant(ctx, tenant))

		// Record usage up to soft threshold (8/10 = 80%) -> allowed with warning log
		require.NoError(t, tm.RecordUsage(ctx, "t-mon", &UsageRecord{
			Type:      "request",
			Count:     8,
			Model:     "gpt-6.2-sol",
			Provider:  "openai",
			Timestamp: time.Now(),
		}))
		res, err := tm.CheckAccess(ctx, "t-mon", "u1", "chat", "create")
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		// Record usage to hit hard limit (10/10 = 100%) -> denied
		require.NoError(t, tm.RecordUsage(ctx, "t-mon", &UsageRecord{Type: "request", Count: 2}))
		res, err = tm.CheckAccess(ctx, "t-mon", "u1", "chat", "create")
		require.NoError(t, err)
		assert.False(t, res.Allowed)
		assert.Equal(t, "hourly request limit exceeded", res.Reason)
		require.NotNil(t, res.LimitResult)

		// Tenant without usageTracking entry allows CheckAccess
		tm.mutex.Lock()
		delete(tm.usageTracking, "t-mon")
		tm.mutex.Unlock()
		res, err = tm.CheckAccess(ctx, "t-mon", "u1", "chat", "create")
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		// Expired subscription fails CheckAccess
		past := time.Now().Add(-time.Hour)
		tenant.Subscription = &Subscription{Status: "active", EndDate: &past}
		require.NoError(t, tm.UpdateTenant(ctx, tenant))
		res, err = tm.CheckAccess(ctx, "t-mon", "u1", "chat", "create")
		require.NoError(t, err)
		assert.False(t, res.Allowed)
		assert.Contains(t, res.Reason, "expired")

		// RecordUsage for untracked tenant creates metrics entry & verify background usage reset ticker runs
		require.NoError(t, tm.RecordUsage(ctx, "t-reset", &UsageRecord{Type: "request", Count: 5}))
		require.NoError(t, tm.RecordUsage(ctx, "t-reset", &UsageRecord{Type: "token", Count: 100}))
		require.NoError(t, tm.RecordUsage(ctx, "t-reset", &UsageRecord{Type: "cost", Amount: 1.5}))
		tm.mutex.Lock()
		tm.usageTracking["t-reset"].LastUpdated = time.Now().Add(-2 * time.Hour)
		tm.mutex.Unlock()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			mCur, gErr := tm.GetUsageMetrics(ctx, "t-reset")
			require.NoError(t, gErr)
			if mCur.RequestsThisHour == 0 {
				break
			}
			runtime.Gosched()
		}
		mAfterReset, err := tm.GetUsageMetrics(ctx, "t-reset")
		require.NoError(t, err)
		assert.Equal(t, int64(0), mAfterReset.RequestsThisHour)
		assert.Equal(t, int64(0), mAfterReset.TokensThisHour)
		assert.InDelta(t, 0.0, mAfterReset.CostThisHour, 1e-9)

		// DeleteTenant records metric
		require.NoError(t, tm.DeleteTenant(ctx, "t-mon"))
	})

	t.Run("background cleanup ticker purges expired deleted tenants and stale usage", func(t *testing.T) {
		cfg := DefaultTenantConfig()
		cfg.TrackUsage = false // isolate cleanup ticker from usage reset ticker
		cfg.CleanupInterval = 5 * time.Millisecond
		cfg.UsageRetentionDays = 1

		tm, err := NewTenantManager(cfg, nil, nil, logger)
		require.NoError(t, err)
		defer tm.Stop()

		require.NoError(t, tm.CreateTenant(ctx, &Tenant{ID: "t-old", Name: "Old Tenant"}))
		require.NoError(t, tm.DeleteTenant(ctx, "t-old"))

		oldTime := time.Now().Add(-48 * time.Hour)
		tm.mutex.Lock()
		tm.tenants["t-old"].DeletedAt = &oldTime
		tm.usageTracking["stale-usage"] = &UsageMetrics{LastUpdated: oldTime}
		tm.mutex.Unlock()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tm.mutex.RLock()
			_, tenantStillThere := tm.tenants["t-old"]
			_, usageStillThere := tm.usageTracking["stale-usage"]
			tm.mutex.RUnlock()
			if !tenantStillThere && !usageStillThere {
				break
			}
			runtime.Gosched()
		}

		tm.mutex.RLock()
		_, tenantStillThere := tm.tenants["t-old"]
		_, usageStillThere := tm.usageTracking["stale-usage"]
		tm.mutex.RUnlock()
		assert.False(t, tenantStillThere, "expired deleted tenant should be purged")
		assert.False(t, usageStillThere, "expired usage metrics should be purged")
	})
}

func TestTenantMiddleware_AndEnforcement_UncoveredBranches(t *testing.T) {
	logger := zap.NewNop().Sugar()
	ctx := context.Background()

	tm, err := NewTenantManager(DefaultTenantConfig(), nil, nil, logger)
	require.NoError(t, err)
	defer tm.Stop()

	require.NoError(t, tm.CreateTenant(ctx, &Tenant{
		ID:     "acme-example-com",
		Name:   "Acme Domain",
		Status: TenantStatusActive,
	}))
	require.NoError(t, tm.CreateTenant(ctx, &Tenant{
		ID:     "jwt-tenant",
		Name:   "JWT Tenant",
		Status: TenantStatusActive,
		Limits: &TenantLimits{RequestsPerHour: 1},
		Security: &TenantSecurity{
			SessionTimeout: time.Hour,
		},
	}))

	t.Run("JWT claims extraction with authManager and domain header extraction", func(t *testing.T) {
		var am auth.AuthManager = stubAuthManager{}
		mw := NewTenantMiddleware(tm, &am, &MiddlewareConfig{
			IdentificationMethod: IdentificationMethodJWT,
			RequireTenant:        true,
		}, logger)

		var gotTenantCtx *TenantContext
		handler := mw.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tc, ok := GetTenantFromContext(r.Context())
			require.True(t, ok)
			gotTenantCtx = tc
			w.WriteHeader(http.StatusOK)
		}))

		authCtx := &auth.AuthContext{
			UserID: "user-1",
			Claims: map[string]interface{}{
				"team_id":    "team-7",
				"project_id": "proj-9",
				"tenant_id":  "jwt-tenant",
			},
		}
		req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
		req = req.WithContext(auth.WithAuthContext(req.Context(), authCtx))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		require.Equal(t, http.StatusOK, w.Code)
		require.NotNil(t, gotTenantCtx)
		assert.Equal(t, "jwt-tenant", gotTenantCtx.Tenant.ID)
		assert.Equal(t, "user-1", gotTenantCtx.UserID)
		assert.Equal(t, "team-7", gotTenantCtx.TeamID)
		assert.Equal(t, "proj-9", gotTenantCtx.ProjectID)

		// Domain header identification exercises tenantIDFromDomain
		mwHeader := NewTenantMiddleware(tm, nil, DefaultMiddlewareConfig(), logger)
		reqDom := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		reqDom.Header.Set("X-Tenant-Domain", "acme.example.com")
		wDom := httptest.NewRecorder()
		mwHeader.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(wDom, reqDom)
		assert.Equal(t, http.StatusOK, wDom.Code)
		assert.Equal(t, "acme-example-com", wDom.Header().Get("X-Tenant-ID"))
	})

	t.Run("autoProvisionTenant error path and handleTenantError default + encode error", func(t *testing.T) {
		disabledTM, err := NewTenantManager(&TenantConfig{Enabled: false, StorageType: "memory"}, nil, nil, logger)
		require.NoError(t, err)
		defer disabledTM.Stop()

		mw := NewTenantMiddleware(disabledTM, nil, &MiddlewareConfig{
			IdentificationMethod: IdentificationMethodHeader,
			TenantHeaderName:     "X-Tenant-ID",
			AutoProvisionTenants: true,
			RequireTenant:        true,
		}, logger)

		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("X-Tenant-ID", "new-tenant")
		w := httptest.NewRecorder()
		mw.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})).ServeHTTP(w, req)
		assert.Equal(t, http.StatusInternalServerError, w.Code)

		// Encode error logged cleanly
		fw := &failingTenancyResponseWriter{}
		mw.handleTenantError(fw, req, errors.New("unexpected failure"))
		assert.Equal(t, http.StatusInternalServerError, fw.status)
	})

	t.Run("TenantEnforcementMiddleware session timeout, usage limit 429, missing tenant error, and handleEnforcementError branches", func(t *testing.T) {
		tem := NewTenantEnforcementMiddleware(tm, logger)
		okHandler := tem.Middleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))

		jwtTenant, err := tm.GetTenant(ctx, "jwt-tenant")
		require.NoError(t, err)

		// Under limit with SessionTimeout > 0 -> passes checkSessionTimeout and succeeds
		reqOK := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqOK = reqOK.WithContext(WithTenantContext(reqOK.Context(), &TenantContext{Tenant: jwtTenant}))
		wOK := httptest.NewRecorder()
		okHandler.ServeHTTP(wOK, reqOK)
		assert.Equal(t, http.StatusOK, wOK.Code)

		// Exceed hourly request limit -> 429 Too Many Requests
		require.NoError(t, tm.RecordUsage(ctx, "jwt-tenant", &UsageRecord{Type: "request", Count: 5}))
		reqLimit := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqLimit = reqLimit.WithContext(WithTenantContext(reqLimit.Context(), &TenantContext{Tenant: jwtTenant}))
		wLimit := httptest.NewRecorder()
		okHandler.ServeHTTP(wLimit, reqLimit)
		assert.Equal(t, http.StatusTooManyRequests, wLimit.Code)

		// Unknown tenant ID in context -> CheckAccess returns error -> 403 default
		reqGhost := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqGhost = reqGhost.WithContext(WithTenantContext(reqGhost.Context(), &TenantContext{
			Tenant: &Tenant{ID: "ghost-tenant"},
		}))
		wGhost := httptest.NewRecorder()
		okHandler.ServeHTTP(wGhost, reqGhost)
		assert.Equal(t, http.StatusForbidden, wGhost.Code)

		// handleEnforcementError session -> 401 and failing writer
		wSess := httptest.NewRecorder()
		tem.handleEnforcementError(wSess, reqOK, errors.New("session expired"))
		assert.Equal(t, http.StatusUnauthorized, wSess.Code)

		fw := &failingTenancyResponseWriter{}
		tem.handleEnforcementError(fw, reqOK, errors.New("other restriction"))
		assert.Equal(t, http.StatusForbidden, fw.status)
	})
}
