package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/state"
	"github.com/yanolja/ogem/store"
)

func TestSecurityManager_AvoidsDuplicateSubsystemsWhenTopLevelActive(t *testing.T) {
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       filepath.Join(t.TempDir(), "files"),
		EnablePIIMasking:     true,
		EnableRateLimiting:   true,
		RateLimitRPM:         100,
		AuditLog: &security.AuditConfig{
			Enabled:       true,
			MinSeverity:   security.AuditSeverityInfo,
			BufferSize:    64,
			FlushInterval: time.Second,
		},
		ContentFilter: &security.ContentFilteringConfig{
			Enabled:        true,
			CustomKeywords: []string{"forbidden_word"},
		},
		Security: &security.SecurityConfig{
			Enabled: true,
			PIIMasking: &security.PIIMaskingConfig{
				Enabled: true,
			},
			AuditLogging: &security.AuditConfig{
				Enabled:       true,
				MinSeverity:   security.AuditSeverityInfo,
				BufferSize:    64,
				FlushInterval: time.Second,
			},
			RateLimiting: &security.RateLimitConfig{
				Enabled: true,
			},
			ContentFiltering: &security.ContentFilteringConfig{
				Enabled:        true,
				CustomKeywords: []string{"forbidden_word"},
			},
			SessionManagement: &security.SessionConfig{
				Enabled:               true,
				Timeout:               time.Hour,
				MaxConcurrentSessions: 2,
				StorageType:           "memory",
			},
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	secMgr := proxy.SecurityManager()
	require.NotNil(t, secMgr)
	// SessionManager remains active inside SecurityManager.
	assert.NotNil(t, secMgr.SessionManager())
	// Duplicate AuditLogger, PIIMasker, and RateLimiter must NOT be constructed inside SecurityManager.
	assert.Nil(t, secMgr.AuditLogger())
	stats := secMgr.GetSecurityStats()
	assert.NotContains(t, stats, "pii_masking")
	assert.NotContains(t, stats, "audit_logging")
	assert.NotContains(t, stats, "rate_limiting")
	// Top-level AuditLogger and Guardrails pipeline (with adapted ContentFilter) remain active.
	assert.NotNil(t, proxy.AuditLogger())
	assert.NotNil(t, proxy.getGuardrails())
}

func TestContentFilterUnifiedAcrossEndpointsAndPostCall(t *testing.T) {
	var seenPrompt string
	var replyText string
	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{
			providerName: "openai",
			regionName:   "openai",
			chatFn: func(_ context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
				if len(req.Messages) > 0 && req.Messages[0].Content != nil && req.Messages[0].Content.String != nil {
					seenPrompt = *req.Messages[0].Content.String
				}
				out := replyText
				return &openai.ChatCompletionResponse{
					Id:      "chatcmpl-cf",
					Object:  "chat.completion",
					Created: time.Now().Unix(),
					Model:   req.Model,
					Choices: []openai.Choice{{
						Index:        0,
						FinishReason: "stop",
						Message: openai.Message{
							Role:    "assistant",
							Content: &openai.MessageContent{String: &out},
						},
					}},
				}, nil
			},
		},
	}

	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       filepath.Join(t.TempDir(), "files"),
		ContentFilter: &security.ContentFilteringConfig{
			Enabled:        true,
			CustomKeywords: []string{"BANNED_PHRASE"},
			CustomRules: []security.ContentFilterRule{
				{
					Name:        "redact_internal_code",
					Pattern:     `INTERNAL-\d{4}`,
					IsRegex:     true,
					Action:      "redact",
					Replacement: "[CODE_REDACTED]",
				},
			},
		},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 1000},
						},
					},
				},
			},
		},
	}

	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

	// 1. /v1/chat/completions pre-call redaction + post-call redaction.
	replyText = "Result references INTERNAL-9999 safely"
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"messages":[{"role":"user","content":"Check ticket INTERNAL-1234"}]
	}`))
	proxy.HandleChatCompletions(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "Check ticket [CODE_REDACTED]", seenPrompt)
	assert.Contains(t, w.Body.String(), "[CODE_REDACTED]")
	assert.NotContains(t, w.Body.String(), "INTERNAL-9999")

	// 2. /v1/chat/completions post-call block when model emits banned keyword.
	replyText = "Here is BANNED_PHRASE output"
	wPostBlock := httptest.NewRecorder()
	reqPostBlock := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"messages":[{"role":"user","content":"clean prompt"}]
	}`))
	proxy.HandleChatCompletions(wPostBlock, reqPostBlock)
	assert.Equal(t, http.StatusUnprocessableEntity, wPostBlock.Code)

	// 3. /v1/messages pre-call block.
	replyText = "ok"
	wAnth := httptest.NewRecorder()
	reqAnth := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"max_tokens":64,
		"messages":[{"role":"user","content":"contains BANNED_PHRASE here"}]
	}`))
	proxy.HandleMessages(wAnth, reqAnth)
	assert.Equal(t, http.StatusBadRequest, wAnth.Code)

	// 4. /v1/responses pre-call block.
	wResp := httptest.NewRecorder()
	reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"gpt-6.2-sol",
		"input":"contains BANNED_PHRASE here"
	}`))
	proxy.HandleResponses(wResp, reqResp)
	assert.Equal(t, http.StatusBadRequest, wResp.Code)
}

func TestCooldownClearReenablesStateManagerAndRouterWired(t *testing.T) {
	ep := &gatewayTestEndpoint{
		flexMockEndpoint: flexMockEndpoint{
			providerName: "openai",
			regionName:   "us-east",
		},
	}
	cfg := &config.Config{
		MasterApiKey:   "master-cd",
		FileStorageDir: filepath.Join(t.TempDir(), "files"),
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"us-east": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", RateKey: "gpt-6.2-sol-rk", MaxRequestsPerMinute: 1000},
						},
					},
				},
			},
		},
	}

	proxy, _ := newGatewayTestProxy(t, cfg, []provider.AiEndpoint{ep})

	// Put endpoint into both cooldownTracker and stateManager.Disable (with rate_key).
	proxy.CooldownTracker().RecordModelFailure(context.Background(), "openai", "us-east", "gpt-6.2-sol", time.Minute, "rate_limit")
	require.NoError(t, proxy.stateManager.Disable(context.Background(), "openai", "us-east", "gpt-6.2-sol-rk", time.Minute))

	avail, _, err := proxy.stateManager.Allow(context.Background(), "openai", "us-east", "gpt-6.2-sol-rk", time.Millisecond)
	require.NoError(t, err)
	assert.False(t, avail, "endpoint must be disabled in stateManager prior to clear")

	// Clear cooldown via admin control-plane endpoint.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/routing/cooldowns/clear", strings.NewReader(`{"provider":"openai","region":"us-east"}`))
	req.Header.Set("Authorization", "Bearer master-cd")
	proxy.HandleAdminRoutingCooldownsClear(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	assert.Empty(t, proxy.CooldownTracker().Snapshot())
	availAfter, _, err := proxy.stateManager.Allow(context.Background(), "openai", "us-east", "gpt-6.2-sol-rk", time.Millisecond)
	require.NoError(t, err)
	assert.True(t, availAfter, "HandleAdminRoutingCooldownsClear must re-enable stateManager via state.EndpointEnabler")
}

func TestBatchedSpendLogWriter_FlushesAndAggregatesDeltas(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "spend_batch.db")
	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       filepath.Join(tmpDir, "files"),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    dbPath,
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)

	st := proxy.SQLStore()
	require.NotNil(t, st)
	ctx := context.Background()

	require.NoError(t, st.CreateOrganization(ctx, &store.Organization{ID: "org-1", Name: "Org 1", Slug: "org-1"}))
	require.NoError(t, st.CreateTeam(ctx, &store.Team{ID: "team-1", OrgID: "org-1", Name: "Team 1"}))
	require.NoError(t, st.CreateUser(ctx, &store.User{ID: "user-1", Email: "u1@example.com", Role: "member"}))

	now := time.Now().UTC()
	for i := 0; i < 5; i++ {
		proxy.enqueueSpendLog(&store.SpendLog{
			RequestID: "req-batch-" + string(rune('a'+i)),
			OrgID:     "org-1",
			TeamID:    "team-1",
			UserID:    "user-1",
			Provider:  "openai",
			Model:     "gpt-6.2-sol",
			CostUSD:   0.25,
			Timestamp: now,
		})
	}

	// Wait for the 75ms periodic batch flush.
	require.Eventually(t, func() bool {
		logs, _, qErr := st.QuerySpendLogs(ctx, store.SpendFilter{OrgID: "org-1", Limit: 20})
		return qErr == nil && len(logs) == 5
	}, 2*time.Second, 20*time.Millisecond)

	org, err := st.GetOrganization(ctx, "org-1")
	require.NoError(t, err)
	assert.InDelta(t, 1.25, org.SpentUSD, 1e-6)

	team, err := st.GetTeam(ctx, "team-1")
	require.NoError(t, err)
	assert.InDelta(t, 1.25, team.SpentUSD, 1e-6)

	user, err := st.GetUser(ctx, "user-1")
	require.NoError(t, err)
	assert.InDelta(t, 1.25, user.SpentUSD, 1e-6)

	// Enqueue one more record right before Shutdown and verify Shutdown drains it cleanly.
	proxy.enqueueSpendLog(&store.SpendLog{
		RequestID: "req-batch-shutdown",
		OrgID:     "org-1",
		TeamID:    "team-1",
		UserID:    "user-1",
		Provider:  "openai",
		Model:     "gpt-6.2-sol",
		CostUSD:   0.50,
		Timestamp: now,
	})
	proxy.Shutdown()

	// Re-open DB to verify the final shutdown-drained record was persisted.
	verifyStore, err := store.Open(store.Config{Driver: "sqlite", DSN: dbPath})
	require.NoError(t, err)
	defer func() { _ = verifyStore.Close() }()

	logs, _, err := verifyStore.QuerySpendLogs(ctx, store.SpendFilter{OrgID: "org-1", Limit: 20})
	require.NoError(t, err)
	assert.Len(t, logs, 6)
	orgAfter, err := verifyStore.GetOrganization(ctx, "org-1")
	require.NoError(t, err)
	assert.InDelta(t, 1.75, orgAfter.SpentUSD, 1e-6)
}

func TestKeyLifecycleManager_WorksWithMemoryManager(t *testing.T) {
	cfg := &config.Config{
		MasterApiKey:      "master-klm",
		EnableVirtualKeys: true,
		FileStorageDir:    filepath.Join(t.TempDir(), "files"),
	}
	proxy, vkm := newGatewayTestProxy(t, cfg, nil)
	require.NotNil(t, vkm)

	budget := 10.0
	vk, err := vkm.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "mem-lifecycle-key",
		Budget: &budget,
	})
	require.NoError(t, err)
	require.NoError(t, vkm.UpdateUsage(context.Background(), vk.Key, 100, 4.5))

	// Rotate key on MemoryManager (previously returned 501 without SQL store).
	wRot := httptest.NewRecorder()
	reqRot := httptest.NewRequest(http.MethodPost, "/admin/api/keys/"+vk.ID+"/rotate", strings.NewReader(`{"grace_period":"1m"}`))
	reqRot.Header.Set("Authorization", "Bearer master-klm")
	proxy.HandleRotateKey(wRot, reqRot)
	require.Equal(t, http.StatusOK, wRot.Code, wRot.Body.String())

	// Block & Unblock key.
	wBlk := httptest.NewRecorder()
	reqBlk := httptest.NewRequest(http.MethodPost, "/admin/api/keys/"+vk.ID+"/block", strings.NewReader(`{"reason":"audit"}`))
	reqBlk.Header.Set("Authorization", "Bearer master-klm")
	proxy.HandleBlockKey(wBlk, reqBlk)
	require.Equal(t, http.StatusOK, wBlk.Code, wBlk.Body.String())

	wUnblk := httptest.NewRecorder()
	reqUnblk := httptest.NewRequest(http.MethodPost, "/admin/api/keys/"+vk.ID+"/unblock", nil)
	reqUnblk.Header.Set("Authorization", "Bearer master-klm")
	proxy.HandleUnblockKey(wUnblk, reqUnblk)
	require.Equal(t, http.StatusOK, wUnblk.Code, wUnblk.Body.String())

	// Reset budget on MemoryManager.
	wReset := httptest.NewRecorder()
	reqReset := httptest.NewRequest(http.MethodPost, "/admin/api/keys/"+vk.ID+"/reset-budget", nil)
	reqReset.Header.Set("Authorization", "Bearer master-klm")
	proxy.HandleResetKeyBudget(wReset, reqReset)
	require.Equal(t, http.StatusOK, wReset.Code, wReset.Body.String())

	updated, err := vkm.GetKey(context.Background(), vk.ID)
	require.NoError(t, err)
	require.NotNil(t, updated.UsageStats)
	assert.InDelta(t, 0.0, updated.UsageStats.TotalCost, 1e-9)
}

func TestLegacyAdminRoutes_RBACAuditAndBackofficeRedirect(t *testing.T) {
	tmpDir := t.TempDir()
	uiDir := filepath.Join(tmpDir, "ui")
	require.NoError(t, os.MkdirAll(uiDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(uiDir, "index.html"), []byte("<html>backoffice</html>"), 0o600))
	dbPath := filepath.Join(tmpDir, "admin_audit.db")

	sm, cleanup := state.NewMemoryManager(16 << 20)
	cfg := &config.Config{
		MasterApiKey:      "master-admin-sec",
		EnableVirtualKeys: true,
		UIDir:             uiDir,
		FileStorageDir:    filepath.Join(tmpDir, "files"),
		Database: &store.Config{
			Driver: "sqlite",
			DSN:    dbPath,
		},
	}

	proxy, err := NewProxyServer(sm, cleanup, cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()

	mux := http.NewServeMux()
	proxy.RegisterAdminRoutes(mux)

	// 1. When UIDir != "", GET /admin and GET /admin/ redirect 302 -> /#/admin instead of serving legacy HTML.
	for _, p := range []string{"/admin", "/admin/"} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		assert.Equal(t, http.StatusFound, w.Code, "path=%s", p)
		assert.Equal(t, "/#/admin", w.Header().Get("Location"), "path=%s", p)
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	}

	// Unknown /admin subpath does NOT redirect.
	wUnknown := httptest.NewRecorder()
	mux.ServeHTTP(wUnknown, httptest.NewRequest(http.MethodGet, "/admin/unknown", nil))
	assert.NotEqual(t, http.StatusFound, wUnknown.Code)
	assert.NotEqual(t, http.StatusOK, wUnknown.Code)

	// 2. Legacy /admin/api/keys/create & /admin/api/keys/delete enforce PermKeysWrite RBAC and emit audit logs.
	wUnauth := httptest.NewRecorder()
	mux.ServeHTTP(wUnauth, httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"denied"}`)))
	assert.Equal(t, http.StatusUnauthorized, wUnauth.Code)

	wCreate := httptest.NewRecorder()
	reqCreate := httptest.NewRequest(http.MethodPost, "/admin/api/keys/create", strings.NewReader(`{"name":"legacy-audited"}`))
	reqCreate.Header.Set("Authorization", "Bearer master-admin-sec")
	mux.ServeHTTP(wCreate, reqCreate)
	require.Equal(t, http.StatusOK, wCreate.Code, wCreate.Body.String())

	var created map[string]any
	require.NoError(t, json.Unmarshal(wCreate.Body.Bytes(), &created))
	keyID, _ := created["id"].(string)
	keySecret, _ := created["virtual_key"].(string)
	require.NotEmpty(t, keyID)
	require.NotEmpty(t, keySecret)

	// Virtual key without PermKeysWrite is rejected with 403 Forbidden.
	wVKForbidden := httptest.NewRecorder()
	reqVKForbidden := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key="+keyID, nil)
	reqVKForbidden.Header.Set("Authorization", "Bearer "+keySecret)
	mux.ServeHTTP(wVKForbidden, reqVKForbidden)
	assert.Equal(t, http.StatusForbidden, wVKForbidden.Code)

	// Master deletes key -> 200 + audit record written.
	wDel := httptest.NewRecorder()
	reqDel := httptest.NewRequest(http.MethodDelete, "/admin/api/keys/delete?key="+keyID, nil)
	reqDel.Header.Set("Authorization", "Bearer master-admin-sec")
	mux.ServeHTTP(wDel, reqDel)
	require.Equal(t, http.StatusOK, wDel.Code, wDel.Body.String())

	// Confirm both create and delete were audited to SQLStore.
	require.Eventually(t, func() bool {
		events, _, qErr := proxy.SQLStore().QueryAuditLogs(context.Background(), store.AuditFilter{ResourceType: "virtual_key", Limit: 20})
		if qErr != nil {
			return false
		}
		var sawCreate, sawDelete bool
		for _, ev := range events {
			if ev.ResourceID == keyID && ev.Action == "create" {
				sawCreate = true
			}
			if ev.ResourceID == keyID && ev.Action == "delete" {
				sawDelete = true
			}
		}
		return sawCreate && sawDelete
	}, 2*time.Second, 25*time.Millisecond)
}

func TestExactModelsIndexAndDeterministicCacheKey(t *testing.T) {
	status := ogem.ProvidersStatus{
		"openai": {
			Regions: map[string]*ogem.RegionStatus{
				"us-east": {
					Models: []*ogem.SupportedModel{
						{Name: "gpt-6.2-sol", OtherNames: []string{"gpt-6.2-alias"}},
					},
				},
			},
		},
	}
	idx := buildExactModelsIndex(status)
	p := &ModelProxy{endpointStatus: status, exactModels: idx}

	assert.True(t, p.hasExactConfiguredModel("", "", "gpt-6.2-sol"))
	assert.True(t, p.hasExactConfiguredModel("openai", "", "gpt-6.2-sol"))
	assert.True(t, p.hasExactConfiguredModel("openai", "us-east", "gpt-6.2-alias"))
	assert.False(t, p.hasExactConfiguredModel("anthropic", "", "gpt-6.2-sol"))
	assert.False(t, p.hasExactConfiguredModel("openai", "eu-west", "gpt-6.2-sol"))

	temp0 := float32(0)
	max1 := int32(100)
	max2 := int32(200)
	msg := "hello"
	req1 := &openai.ChatCompletionRequest{
		Model:       "gpt-6.2-sol",
		Temperature: &temp0,
		MaxTokens:   &max1,
		Messages:    []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	}
	req2 := &openai.ChatCompletionRequest{
		Model:       "gpt-6.2-sol",
		Temperature: &temp0,
		MaxTokens:   &max2,
		Messages:    []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &msg}}},
	}
	k1, err := generateCacheKeyWithPolicy(context.Background(), req1, "v1")
	require.NoError(t, err)
	k2, err := generateCacheKeyWithPolicy(context.Background(), req2, "v1")
	require.NoError(t, err)
	assert.NotEqual(t, k1, k2, "cache key must distinguish MaxTokens without duplicating Request")

	// Also verify router received cooldownTracker and circuitBreakers on startup.
	sm, cleanup := state.NewMemoryManager(16 << 20)
	proxy, err := NewProxyServer(sm, cleanup, &config.Config{
		AllowUnauthenticated: true,
		FileStorageDir:       filepath.Join(t.TempDir(), "files"),
		Routing:              routing.DefaultRoutingConfig(),
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer proxy.Shutdown()
	assert.NotNil(t, proxy.CooldownTracker())
	assert.NotNil(t, proxy.CircuitBreakers())
}
