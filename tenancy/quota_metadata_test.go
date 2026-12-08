package tenancy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/security"
)

func TestTenantManager_FullQuotasSuspensionAndAdmission(t *testing.T) {
	ctx := context.Background()
	manager := createTestTenantManager(t)
	defer manager.Stop()

	t.Run("suspended and non-active tenants are rejected immediately", func(t *testing.T) {
		suspended := &Tenant{
			ID:     "t-suspended",
			Name:   "Suspended Corp",
			Type:   TenantTypeEnterprise,
			Status: TenantStatusSuspended,
		}
		require.NoError(t, manager.CreateTenant(ctx, suspended))

		err := manager.AdmitRequest(ctx, "t-suspended", "gpt-6.2-sol", 10, 0.001)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not active")

		limitRes, err := manager.checkUsageLimits(suspended, "chat")
		require.NoError(t, err)
		require.NotNil(t, limitRes)
		assert.False(t, limitRes.Allowed)
		assert.Equal(t, "tenant_status", limitRes.LimitType)
	})

	t.Run("allowed models and model limits enforced on AdmitRequest", func(t *testing.T) {
		tenant := &Tenant{
			ID:     "t-models",
			Name:   "Model Restricted",
			Type:   TenantTypeTeam,
			Status: TenantStatusActive,
			Settings: &TenantSettings{
				AllowedModels: []string{"gpt-6.2-sol", "claude-sonnet-5-5"},
			},
			Limits: &TenantLimits{
				RequestsPerHour: 100,
				ModelLimits: map[string]*ModelLimits{
					"gpt-6.2-sol":       {Enabled: true, MaxTokensPerRequest: 500},
					"claude-sonnet-5-5": {Enabled: false},
				},
			},
		}
		require.NoError(t, manager.CreateTenant(ctx, tenant))

		assert.NoError(t, manager.AdmitRequest(ctx, "t-models", "gpt-6.2-sol", 200, 0.01))
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-models", "gemini-4-carbon", 10, 0.01), "not allowed")
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-models", "claude-sonnet-5-5", 10, 0.01), "disabled")
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-models", "gpt-6.2-sol", 600, 0.01), "max_tokens_per_request")
	})

	t.Run("enforces hourly, daily, and monthly request, token, and cost quotas", func(t *testing.T) {
		cases := []struct {
			name        string
			limits      *TenantLimits
			usage       UsageMetrics
			admitTokens int64
			admitCost   float64
			wantType    string
			wantErrSub  string
		}{
			{
				name:       "hourly request limit",
				limits:     &TenantLimits{RequestsPerHour: 2, RequestsPerDay: 100, RequestsPerMonth: 1000},
				usage:      UsageMetrics{RequestsThisHour: 2, RequestsThisDay: 2, RequestsThisMonth: 2},
				wantType:   "requests_per_hour",
				wantErrSub: "hourly request limit exceeded",
			},
			{
				name:       "daily request limit",
				limits:     &TenantLimits{RequestsPerHour: 100, RequestsPerDay: 5, RequestsPerMonth: 1000},
				usage:      UsageMetrics{RequestsThisHour: 1, RequestsThisDay: 5, RequestsThisMonth: 5},
				wantType:   "requests_per_day",
				wantErrSub: "daily request limit exceeded",
			},
			{
				name:       "monthly request limit",
				limits:     &TenantLimits{RequestsPerHour: 100, RequestsPerDay: 100, RequestsPerMonth: 10},
				usage:      UsageMetrics{RequestsThisHour: 1, RequestsThisDay: 1, RequestsThisMonth: 10},
				wantType:   "requests_per_month",
				wantErrSub: "monthly request limit exceeded",
			},
			{
				name:        "hourly token limit",
				limits:      &TenantLimits{TokensPerHour: 1000, TokensPerDay: 10000, TokensPerMonth: 100000},
				usage:       UsageMetrics{TokensThisHour: 1000, TokensThisDay: 1000, TokensThisMonth: 1000},
				admitTokens: 10,
				wantType:    "tokens_per_hour",
				wantErrSub:  "hourly token limit exceeded",
			},
			{
				name:        "daily token limit",
				limits:      &TenantLimits{TokensPerHour: 10000, TokensPerDay: 5000, TokensPerMonth: 100000},
				usage:       UsageMetrics{TokensThisHour: 100, TokensThisDay: 5000, TokensThisMonth: 5000},
				admitTokens: 10,
				wantType:    "tokens_per_day",
				wantErrSub:  "daily token limit exceeded",
			},
			{
				name:        "monthly token limit",
				limits:      &TenantLimits{TokensPerHour: 10000, TokensPerDay: 10000, TokensPerMonth: 8000},
				usage:       UsageMetrics{TokensThisHour: 100, TokensThisDay: 100, TokensThisMonth: 8000},
				admitTokens: 10,
				wantType:    "tokens_per_month",
				wantErrSub:  "monthly token limit exceeded",
			},
			{
				name:       "hourly cost limit",
				limits:     &TenantLimits{CostPerHour: 1.0, CostPerDay: 10.0, CostPerMonth: 100.0},
				usage:      UsageMetrics{CostThisHour: 1.0, CostThisDay: 1.0, CostThisMonth: 1.0},
				admitCost:  0.10,
				wantType:   "cost_per_hour",
				wantErrSub: "hourly cost limit exceeded",
			},
			{
				name:       "daily cost limit",
				limits:     &TenantLimits{CostPerHour: 10.0, CostPerDay: 2.5, CostPerMonth: 100.0},
				usage:      UsageMetrics{CostThisHour: 0.5, CostThisDay: 2.5, CostThisMonth: 2.5},
				admitCost:  0.10,
				wantType:   "cost_per_day",
				wantErrSub: "daily cost limit exceeded",
			},
			{
				name:       "monthly cost limit",
				limits:     &TenantLimits{CostPerHour: 10.0, CostPerDay: 10.0, CostPerMonth: 5.0},
				usage:      UsageMetrics{CostThisHour: 0.5, CostThisDay: 0.5, CostThisMonth: 5.0},
				admitCost:  0.10,
				wantType:   "cost_per_month",
				wantErrSub: "monthly cost limit exceeded",
			},
		}

		for i, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tid := fmt.Sprintf("t-quota-%d", i)
				require.NoError(t, manager.CreateTenant(ctx, &Tenant{
					ID:     tid,
					Name:   tc.name,
					Type:   TenantTypePersonal,
					Status: TenantStatusActive,
					Limits: tc.limits,
				}))

				manager.mutex.Lock()
				u := tc.usage
				u.LastUpdated = time.Now()
				manager.usageTracking[tid] = &u
				manager.mutex.Unlock()

				// CheckAccess must reject with the exact limit type.
				access, err := manager.CheckAccess(ctx, tid, "u1", "chat", "POST")
				require.NoError(t, err)
				assert.False(t, access.Allowed)
				require.NotNil(t, access.LimitResult)
				assert.Equal(t, tc.wantType, access.LimitResult.LimitType)

				// AdmitRequest must reject with the exact quota reason.
				err = manager.AdmitRequest(ctx, tid, "gpt-6.2-sol", tc.admitTokens, tc.admitCost)
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErrSub)
			})
		}
	})

	t.Run("AdmitRequest projects estTokens/estCost and RecordInferenceUsage commits atomically", func(t *testing.T) {
		require.NoError(t, manager.CreateTenant(ctx, &Tenant{
			ID:     "t-projected",
			Name:   "Projected Quota",
			Type:   TenantTypePersonal,
			Status: TenantStatusActive,
			Limits: &TenantLimits{
				RequestsPerDay: 2,
				TokensPerDay:   1000,
				CostPerDay:     1.00,
			},
		}))

		// Single call estimating 1500 tokens exceeds daily 1000 limit before any prior usage.
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 1500, 0.10), "daily token limit exceeded")
		// Single call estimating $1.50 exceeds daily $1.00 limit.
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 100, 1.50), "daily cost limit exceeded")

		// Admit + record first call (600 tokens, $0.60).
		require.NoError(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 600, 0.60))
		require.NoError(t, manager.RecordInferenceUsage(ctx, "t-projected", "gpt-6.2-sol", 600, 0.60))

		// Second call estimating 500 tokens exceeds remaining 400 tokens.
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 500, 0.10), "daily token limit exceeded")
		// Second call estimating $0.50 exceeds remaining $0.40.
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 100, 0.50), "daily cost limit exceeded")

		// Second call fitting within both limits succeeds.
		require.NoError(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 300, 0.30))
		require.NoError(t, manager.RecordInferenceUsage(ctx, "t-projected", "gpt-6.2-sol", 300, 0.30))

		// Third call hits daily request limit (2/2).
		assert.ErrorContains(t, manager.AdmitRequest(ctx, "t-projected", "gpt-6.2-sol", 1, 0.001), "daily request limit exceeded")

		metrics, err := manager.GetUsageMetrics(ctx, "t-projected")
		require.NoError(t, err)
		assert.Equal(t, int64(2), metrics.RequestsThisDay)
		assert.Equal(t, int64(900), metrics.TokensThisDay)
		assert.InDelta(t, 0.90, metrics.CostThisDay, 1e-9)
	})
}

func TestTenantManager_DeepCopyAndConcurrentMetadataPatchRaceFree(t *testing.T) {
	ctx := context.Background()
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestTenantManager(t)
	defer manager.Stop()

	inputMeta := map[string]string{"owner": "initial"}
	inputModels := []string{"gpt-6.2-sol"}
	inputFeatures := map[string]bool{"sso": true}
	inputCustom := map[string]interface{}{"nested": map[string]interface{}{"tier": "gold"}}

	tenant := &Tenant{
		ID:       "t-deepcopy",
		Name:     "DeepCopy Corp",
		Type:     TenantTypeEnterprise,
		Status:   TenantStatusActive,
		Metadata: inputMeta,
		Settings: &TenantSettings{
			AllowedModels: inputModels,
			Features:      inputFeatures,
			CustomConfig:  inputCustom,
		},
		Limits: &TenantLimits{
			RequestsPerHour: 100,
			ModelLimits: map[string]*ModelLimits{
				"gpt-6.2-sol": {Enabled: true, MaxTokensPerRequest: 4096},
			},
		},
		Security: &TenantSecurity{
			AllowedIPs: []string{"10.0.0.1"},
			ContentFiltering: &security.ContentFilteringConfig{
				Enabled: true,
				CustomRules: []security.ContentFilterRule{
					{Name: "r1", Pattern: "secret", Action: "block"},
				},
			},
		},
		Organization: &Organization{
			LegalName:      "DeepCopy Inc",
			PrimaryContact: &Contact{Name: "Alice", Email: "alice@example.com"},
		},
		Subscription: &Subscription{
			PlanID:       "ent-1",
			CurrentUsage: &UsageMetrics{RequestsThisDay: 5},
		},
	}
	require.NoError(t, manager.CreateTenant(ctx, tenant))

	// Mutating original caller maps/slices/structs MUST NOT mutate stored state.
	inputMeta["owner"] = "mutated-input"
	inputModels[0] = "mutated-model"
	inputFeatures["sso"] = false
	inputCustom["nested"].(map[string]interface{})["tier"] = "mutated"
	tenant.Limits.ModelLimits["gpt-6.2-sol"].MaxTokensPerRequest = 1
	tenant.Security.AllowedIPs[0] = "192.0.2.99"
	tenant.Organization.PrimaryContact.Name = "Mallory"
	tenant.Subscription.CurrentUsage.RequestsThisDay = 999

	got, err := manager.GetTenant(ctx, "t-deepcopy")
	require.NoError(t, err)
	assert.Equal(t, "initial", got.Metadata["owner"])
	assert.Equal(t, []string{"gpt-6.2-sol"}, got.Settings.AllowedModels)
	assert.True(t, got.Settings.Features["sso"])
	assert.Equal(t, "gold", got.Settings.CustomConfig["nested"].(map[string]interface{})["tier"])
	assert.Equal(t, 4096, got.Limits.ModelLimits["gpt-6.2-sol"].MaxTokensPerRequest)
	assert.Equal(t, []string{"10.0.0.1"}, got.Security.AllowedIPs)
	assert.Equal(t, "Alice", got.Organization.PrimaryContact.Name)
	assert.Equal(t, int64(5), got.Subscription.CurrentUsage.RequestsThisDay)

	// Mutating returned GetTenant & ListTenants structs MUST NOT affect manager state.
	got.Metadata["owner"] = "mutated-returned"
	got.Settings.AllowedModels[0] = "mutated-returned"
	listed, err := manager.ListTenants(ctx, nil)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	listed[0].Metadata["owner"] = "mutated-listed"

	gotAgain, err := manager.GetTenant(ctx, "t-deepcopy")
	require.NoError(t, err)
	assert.Equal(t, "initial", gotAgain.Metadata["owner"])
	assert.Equal(t, []string{"gpt-6.2-sol"}, gotAgain.Settings.AllowedModels)

	// Concurrent atomic metadata patches, deletes, and HTTP reads under -race.
	api := NewTenantAPI(manager, allowTenantGuard(), logger)
	router := mux.NewRouter()
	api.RegisterRoutes(router)

	const workers = 12
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := fmt.Sprintf("worker_%d", id)
			val := fmt.Sprintf("val_%d", id)

			// Exercise PUT /tenants/{id} metadata-only atomic patch path.
			putBody, _ := json.Marshal(UpdateTenantRequest{Metadata: map[string]string{key: val}})
			putReq := httptest.NewRequest(http.MethodPut, "/tenants/t-deepcopy", bytes.NewReader(putBody))
			putRec := httptest.NewRecorder()
			router.ServeHTTP(putRec, putReq)
			assert.Equal(t, http.StatusOK, putRec.Code)

			// Exercise PATCH /tenants/{id}/metadata and DELETE /tenants/{id}/metadata/{key}.
			tempKey := fmt.Sprintf("temp_%d", id)
			patchBody, _ := json.Marshal(map[string]string{tempKey: "ephemeral"})
			patchReq := httptest.NewRequest(http.MethodPatch, "/tenants/t-deepcopy/metadata", bytes.NewReader(patchBody))
			patchRec := httptest.NewRecorder()
			router.ServeHTTP(patchRec, patchReq)
			assert.Equal(t, http.StatusOK, patchRec.Code)

			delReq := httptest.NewRequest(http.MethodDelete, "/tenants/t-deepcopy/metadata/"+tempKey, nil)
			delRec := httptest.NewRecorder()
			router.ServeHTTP(delRec, delReq)
			assert.Equal(t, http.StatusOK, delRec.Code)

			// Concurrent GetTenant + local mutation while other goroutines patch.
			for j := 0; j < 10; j++ {
				snap, err := manager.GetTenant(ctx, "t-deepcopy")
				if err == nil && snap.Metadata != nil {
					snap.Metadata["local_scratch"] = "safe"
				}
				getRec := httptest.NewRecorder()
				router.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/tenants/t-deepcopy", nil))
				assert.Equal(t, http.StatusOK, getRec.Code)
			}
		}(i)
	}
	wg.Wait()

	finalTenant, err := manager.GetTenant(ctx, "t-deepcopy")
	require.NoError(t, err)
	assert.Equal(t, "initial", finalTenant.Metadata["owner"])
	assert.NotContains(t, finalTenant.Metadata, "local_scratch")
	for i := 0; i < workers; i++ {
		assert.Equal(t, fmt.Sprintf("val_%d", i), finalTenant.Metadata[fmt.Sprintf("worker_%d", i)])
		assert.NotContains(t, finalTenant.Metadata, fmt.Sprintf("temp_%d", i))
	}
}
