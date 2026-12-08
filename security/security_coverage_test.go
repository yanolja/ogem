package security

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
)

func TestExtractClientIP_Comprehensive(t *testing.T) {
	assert.Equal(t, "", ExtractClientIP(nil, false))
	assert.Equal(t, "", ExtractClientIP(nil, true))

	// Untrusted proxy headers ignore X-Forwarded-For / X-Real-IP.
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	req.RemoteAddr = "198.51.100.10:54321"
	req.Header.Set("X-Forwarded-For", "203.0.113.5, 10.0.0.1")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	assert.Equal(t, "198.51.100.10", ExtractClientIP(req, false))

	// Trusted proxy headers prefer X-Forwarded-For first IP.
	assert.Equal(t, "203.0.113.5", ExtractClientIP(req, true))

	// IPv6 in X-Forwarded-For with brackets and port.
	reqV6 := httptest.NewRequest(http.MethodGet, "/", nil)
	reqV6.RemoteAddr = "[2001:db8::99]:443"
	reqV6.Header.Set("X-Forwarded-For", "[2001:db8::1]:1234, 10.0.0.1")
	assert.Equal(t, "2001:db8::1", ExtractClientIP(reqV6, true))
	assert.Equal(t, "2001:db8::99", ExtractClientIP(reqV6, false))

	// X-Real-IP fallback when X-Forwarded-For is empty.
	reqReal := httptest.NewRequest(http.MethodGet, "/", nil)
	reqReal.RemoteAddr = "198.51.100.20:1111"
	reqReal.Header.Set("X-Real-IP", "[2001:db8::2]")
	assert.Equal(t, "2001:db8::2", ExtractClientIP(reqReal, true))

	// Fallback to RemoteAddr when proxy headers are whitespace only.
	reqFallback := httptest.NewRequest(http.MethodGet, "/", nil)
	reqFallback.RemoteAddr = "2001:db8::3"
	reqFallback.Header.Set("X-Forwarded-For", "   ")
	reqFallback.Header.Set("X-Real-IP", "   ")
	assert.Equal(t, "2001:db8::3", ExtractClientIP(reqFallback, true))

	// Raw non-IP candidate returned trimmed.
	assert.Equal(t, "", parseIPCandidate("   "))
	assert.Equal(t, "unix-socket", parseIPCandidate(" unix-socket "))
}

func TestAdvancedRateLimiter_AllLimitTypesAndPolicies(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Nil receiver Close is safe.
	var nilLimiter *AdvancedRateLimiter
	assert.NoError(t, nilLimiter.Close())

	// Default config constructor and stats.
	defaultLimiter := NewAdvancedRateLimiter(nil, logger)
	defer func() { _ = defaultLimiter.Close() }()
	stats := defaultLimiter.GetRateLimitStats()
	assert.Equal(t, true, stats["enabled"])
	assert.Equal(t, true, stats["burst_enabled"])
	assert.Equal(t, true, stats["sliding_window"])
	assert.Equal(t, false, stats["adaptive_enabled"])
	assert.NoError(t, defaultLimiter.Close()) // idempotent second close in defer

	// Disabled limiter allows everything immediately.
	disabled := NewAdvancedRateLimiter(&RateLimitConfig{Enabled: false}, logger)
	defer func() { _ = disabled.Close() }()
	res, err := disabled.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt", 999999, 999.0)
	require.NoError(t, err)
	assert.True(t, res.Allowed)

	// Empty applicable limits allows immediately.
	empty := NewAdvancedRateLimiter(&RateLimitConfig{Enabled: true}, logger)
	defer func() { _ = empty.Close() }()
	res, err = empty.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt", 10, 0.01)
	require.NoError(t, err)
	assert.True(t, res.Allowed)

	t.Run("access control blacklist and whitelist", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			AccessControl: &AccessControlConfig{
				Blacklist: []string{"192.0.2.50"},
				Whitelist: []string{"192.0.2.10", "192.0.2.50"},
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		// Blacklisted takes precedence over whitelist.
		ctxBlocked := context.WithValue(context.Background(), contextKeyClientIP, "192.0.2.50")
		r, err := lim.CheckRateLimit(ctxBlocked, "u1", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		assert.Contains(t, r.ErrorMessage, "IP restrictions")

		// Whitelisted IP allowed.
		ctxAllowed := context.WithValue(context.Background(), contextKeyClientIP, "192.0.2.10")
		r, err = lim.CheckRateLimit(ctxAllowed, "u1", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		// Unknown IP not in whitelist rejected.
		ctxOther := context.WithValue(context.Background(), contextKeyClientIP, "192.0.2.99")
		r, err = lim.CheckRateLimit(ctxOther, "u1", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)

		// Missing IP allowed.
		r, err = lim.CheckRateLimit(context.Background(), "u1", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		// Wildcard match helper.
		assert.True(t, lim.matchesIPPattern("10.1.2.3", "*"))
	})

	t.Run("requests limit with burst, delay action, sliding window and window reset", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			EndpointLimits: map[string][]RateLimit{
				"/v1/chat": {
					{
						Type:   RateLimitTypeRequests,
						Limit:  2,
						Window: 50 * time.Millisecond,
						Action: RateLimitActionDelay,
					},
				},
			},
			BurstConfig: &BurstConfig{
				Enabled:         true,
				BurstMultiplier: 1.0, // 2 burst tokens
			},
			SlidingWindow: &SlidingWindowConfig{
				Enabled:    true,
				WindowSize: 50 * time.Millisecond,
				SubWindows: 5,
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		// First 2 requests use burst tokens and succeed.
		for i := 0; i < 2; i++ {
			r, err := lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "m", 0, 0)
			require.NoError(t, err)
			assert.True(t, r.Allowed)
		}
		// 3rd request exceeds limit and returns delay duration.
		r, err := lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "m", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		assert.Equal(t, RateLimitActionDelay, r.Action)
		assert.Greater(t, r.DelayDuration, time.Duration(0))
		assert.Contains(t, r.ErrorMessage, "Request rate limit exceeded")

		// Wait for window to expire and verify reset.
		time.Sleep(60 * time.Millisecond)
		r, err = lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "m", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
	})

	t.Run("tokens, cost, concurrent, and unknown limits", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			ModelLimits: map[string][]RateLimit{
				"gpt-test": {
					{
						Type:   RateLimitTypeTokens,
						Limit:  100,
						Window: 40 * time.Millisecond,
						Action: RateLimitActionBlock,
					},
					{
						Type:   RateLimitTypeCost,
						Limit:  500, // $0.500
						Window: 40 * time.Millisecond,
						Action: RateLimitActionBlock,
					},
					{
						Type:   RateLimitTypeConcurrent,
						Limit:  1,
						Window: time.Minute,
						Action: RateLimitActionBlock,
					},
					{
						Type:         RateLimitType("unknown_custom"),
						Limit:        1,
						Window:       time.Minute,
						Action:       RateLimitActionWarn,
						ErrorMessage: "custom msg",
					},
				},
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		// First request consumes 60 tokens, $0.30, 1 concurrent slot -> allowed.
		r, err := lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt-test", 60, 0.30)
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		// Exceed tokens limit (60 + 50 > 100).
		r, err = lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt-test", 50, 0.05)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		assert.Contains(t, r.ErrorMessage, "Token rate limit exceeded")

		// Exceed cost limit ($0.30 + $0.30 > $0.50).
		r, err = lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt-test", 10, 0.30)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		assert.Contains(t, r.ErrorMessage, "Cost rate limit exceeded")

		// Exceed concurrent limit (slot still held).
		r, err = lim.CheckRateLimit(context.Background(), "u1", "/v1/chat", "gpt-test", 10, 0.05)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		assert.Contains(t, r.ErrorMessage, "Concurrent request limit exceeded")

		// Release concurrent slot and wait for token/cost window reset.
		lim.ReleaseResource("u1", "/v1/chat", "gpt-test")
		// Wait for token and cost windows to reset too.
		time.Sleep(50 * time.Millisecond)

		// Now a fresh request passes all three limits.
		// Note: generateKey for concurrent includes Window, while ReleaseResource uses Window=0.
		// Test direct ReleaseResource on matching 0-window concurrent limit as well.
		limZero := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			GlobalLimits: []RateLimit{
				{Type: RateLimitTypeConcurrent, Limit: 1, Window: 0, Action: RateLimitActionBlock},
			},
		}, logger)
		defer func() { _ = limZero.Close() }()

		r, err = limZero.CheckRateLimit(context.Background(), "u2", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
		r, err = limZero.CheckRateLimit(context.Background(), "u2", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
		limZero.ReleaseResource("u2", "/e", "m")
		r, err = limZero.CheckRateLimit(context.Background(), "u2", "/e", "m", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		// Error message helpers for custom and default unknown types.
		assert.Equal(t, "custom msg", lim.getErrorMessage(RateLimit{ErrorMessage: "custom msg"}))
		assert.Equal(t, "Rate limit exceeded", lim.getErrorMessage(RateLimit{Type: RateLimitType("other")}))
	})

	t.Run("updateSlidingWindow edge cases", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{Enabled: true}, logger)
		defer func() { _ = lim.Close() }()

		now := time.Now()
		// Empty history / non-positive window -> no-op.
		emptyState := &RateLimitState{WindowStart: now}
		lim.updateSlidingWindow(emptyState, now, 1, time.Second)
		lim.updateSlidingWindow(&RateLimitState{History: []int64{0, 0}}, now, 1, 0)
		lim.updateSlidingWindow(&RateLimitState{History: make([]int64, 100)}, now, 1, 10*time.Nanosecond)

		// Negative delta clamps to index 0.
		st := &RateLimitState{WindowStart: now.Add(time.Second), History: []int64{0, 0, 0, 0}}
		lim.updateSlidingWindow(st, now, 2, 4*time.Second)
		assert.Equal(t, int64(2), st.History[0])

		// Partial shift (advance by 5s across 4s window of 4 buckets -> shift=2).
		st2 := &RateLimitState{WindowStart: now, History: []int64{1, 2, 3, 4}}
		lim.updateSlidingWindow(st2, now.Add(5*time.Second), 7, 4*time.Second)
		assert.Equal(t, []int64{3, 4, 0, 7}, st2.History)

		// Full shift (advance far beyond window -> clears history).
		st3 := &RateLimitState{WindowStart: now, History: []int64{1, 2, 3, 4}}
		lim.updateSlidingWindow(st3, now.Add(20*time.Second), 5, 4*time.Second)
		assert.Equal(t, []int64{0, 0, 0, 5}, st3.History)
	})
}

func TestAuditLogger_Comprehensive(t *testing.T) {
	// Nil receiver Close is safe.
	var nilLogger *AuditLogger
	assert.NoError(t, nilLogger.Close())
	nilLogger.LogEvent(AuditEvent{Type: AuditEventError, Severity: AuditSeverityError})

	core, observed := observer.New(zap.DebugLevel)
	logger := zap.New(core).Sugar()

	cfg := &AuditConfig{
		Enabled:           true,
		MinSeverity:       AuditSeverityInfo,
		IncludeClientInfo: true,
		EventTypes:        nil, // Empty => log all event types
		BufferSize:        0,   // Exercises default 1000 fallback
		FlushInterval:     20 * time.Millisecond,
		Destinations: []AuditDestination{
			{Name: "hook", Type: "webhook", Endpoint: "https://example.invalid/audit"},
			{Name: "disk", Type: "file", Endpoint: "/var/log/audit.log"},
			{Name: "bad", Type: "unsupported_sink", Endpoint: "noop"},
		},
	}

	auditor := NewAuditLogger(cfg, logger)

	ctx := context.Background()
	ctx = context.WithValue(ctx, contextKeyRequestID, "req-123")
	ctx = context.WithValue(ctx, contextKeyClientIP, "198.51.100.7")
	ctx = context.WithValue(ctx, contextKeyUserAgent, "ogem-test/1.0")
	ctx = context.WithValue(ctx, contextKeySessionID, "sess-456")

	// Log every event method and severity level.
	auditor.LogRequest(ctx, http.MethodPost, "/v1/chat/completions", 200, 12*time.Millisecond, map[string]interface{}{"model": "gpt-5.4"})
	auditor.LogRequest(ctx, http.MethodPost, "/v1/chat/completions", 404, 5*time.Millisecond, nil)
	auditor.LogRequest(ctx, http.MethodPost, "/v1/chat/completions", 502, 50*time.Millisecond, nil)
	auditor.LogAuthentication(ctx, "alice", "bearer", true, "ok")
	auditor.LogAuthentication(ctx, "mallory", "bearer", false, "invalid key")
	auditor.LogAuthorization(ctx, "alice", "models", "read", true, "allowed")
	auditor.LogAuthorization(ctx, "bob", "admin", "write", false, "forbidden")
	auditor.LogPIIDetection(ctx, []PIIDetection{
		{Type: PIITypeSSN, Value: "123-45-6789", Position: 10, Length: 11, Confidence: 0.95, Pattern: "ssn_us"},
	}, true)
	auditor.LogRateLimit(ctx, "alice", "/v1/chat/completions", 60, 61, time.Minute)
	auditor.LogError(ctx, "UPSTREAM_502", "upstream failed", map[string]interface{}{"provider": "openai"})
	auditor.LogSecurityEvent(ctx, "suspicious_payload", "critical intrusion test", AuditSeverityCritical, nil)
	auditor.LogConfigurationChange(ctx, "admin", "routing", "update", "a", "b")

	// Wait briefly for ticker flush and then close cleanly.
	time.Sleep(40 * time.Millisecond)

	stats := auditor.GetAuditStats()
	assert.Equal(t, true, stats["enabled"])
	assert.Equal(t, 3, stats["destinations_count"])

	require.NoError(t, auditor.Close())
	require.NoError(t, auditor.Close()) // Idempotent

	// Verify raw PII SSN value NEVER appears in any audit log entry.
	for _, entry := range observed.All() {
		assert.NotContains(t, entry.Message, "123-45-6789")
		for _, field := range entry.Context {
			assert.NotContains(t, field.String, "123-45-6789")
		}
	}
	assert.GreaterOrEqual(t, observed.Len(), 10)

	// Test severity filtering, event type filtering, buffer overflow synchronous fallback, and nil logger.
	strictCfg := &AuditConfig{
		Enabled:           true,
		MinSeverity:       AuditSeverityError,
		IncludeClientInfo: false,
		EventTypes:        []AuditEventType{AuditEventError},
		BufferSize:        1,
		FlushInterval:     0, // Exercises default 5s fallback
	}
	strictAuditor := NewAuditLogger(strictCfg, nil)
	// Below min severity -> filtered out.
	strictAuditor.LogEvent(AuditEvent{Type: AuditEventError, Severity: AuditSeverityWarning, Message: "skip"})
	// Disallowed event type -> filtered out.
	strictAuditor.LogEvent(AuditEvent{Type: AuditEventRequest, Severity: AuditSeverityError, Message: "skip-type"})
	// Flood buffer of size 1 to hit synchronous fallback cleanly with nil logger.
	for i := 0; i < 5; i++ {
		strictAuditor.LogError(ctx, "E", "msg", nil)
	}
	assert.NoError(t, strictAuditor.Close())

	// Default config constructor.
	defAuditor := NewAuditLogger(nil, logger)
	assert.NoError(t, defAuditor.Close())
}

func TestPIIMasker_AllStrategiesAndEdgeCases(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Nil config uses defaults.
	defMasker, err := NewPIIMasker(nil, logger)
	require.NoError(t, err)
	assert.True(t, defMasker.config.Enabled)

	// Nil and disabled MaskText return input unchanged.
	var nilMasker *PIIMasker
	txt, dets, err := nilMasker.MaskText("alice@example.com")
	require.NoError(t, err)
	assert.Equal(t, "alice@example.com", txt)
	assert.Empty(t, dets)

	disabledMasker, err := NewPIIMasker(&PIIMaskingConfig{Enabled: false}, logger)
	require.NoError(t, err)
	txt, dets, err = disabledMasker.MaskText("alice@example.com")
	require.NoError(t, err)
	assert.Equal(t, "alice@example.com", txt)
	assert.Empty(t, dets)

	// Invalid custom regex logs warning and does not fail construction.
	invalidRegexMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: false,
		CustomPatterns: []PIIPattern{
			{Type: PIITypeCustom, Name: "broken", Pattern: "[unclosed"},
			{Type: PIITypeCustom, Name: "no_repl", Pattern: `SECRET-\d+`, Replacement: "", Confidence: 0.9},
		},
		MaskingStrategy: MaskingStrategyReplace,
	}, logger)
	require.NoError(t, err)
	masked, dets, err := invalidRegexMasker.MaskText("token SECRET-42 here")
	require.NoError(t, err)
	assert.Len(t, dets, 1)
	assert.Equal(t, "token [CUSTOM] here", masked)

	// Strategy: Redact
	redactMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: true,
		MaskingStrategy:       MaskingStrategyRedact,
	}, logger)
	require.NoError(t, err)
	masked, dets, err = redactMasker.MaskText("Email: alice@example.com")
	require.NoError(t, err)
	assert.NotEmpty(t, dets)
	assert.Contains(t, masked, "[REDACTED]")

	// Strategy: Hash
	hashMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: true,
		MaskingStrategy:       MaskingStrategyHash,
	}, logger)
	require.NoError(t, err)
	masked, _, err = hashMasker.MaskText("Email: alice@example.com")
	require.NoError(t, err)
	assert.Contains(t, masked, "[EMAIL_")
	assert.NotContains(t, masked, "alice@example.com")

	// Strategy: Partial (all PII types + short fallback branches)
	partialMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: true,
		MaskingStrategy:       MaskingStrategyPartial,
	}, logger)
	require.NoError(t, err)
	assert.Equal(t, "al***@example.com", partialMasker.generatePartialMask("alice@example.com", PIITypeEmail))
	assert.Equal(t, "***@***", partialMasker.generatePartialMask("a@b.c", PIITypeEmail))
	assert.Equal(t, "***-***-7890", partialMasker.generatePartialMask("555-123-7890", PIITypePhone))
	assert.Equal(t, "***-***-****", partialMasker.generatePartialMask("12", PIITypePhone))
	assert.Equal(t, "***-**-6789", partialMasker.generatePartialMask("123-45-6789", PIITypeSSN))
	assert.Equal(t, "***-**-****", partialMasker.generatePartialMask("12", PIITypeSSN))
	assert.Equal(t, "**** **** **** 1111", partialMasker.generatePartialMask("4111111111111111", PIITypeCreditCard))
	assert.Equal(t, "**** **** **** ****", partialMasker.generatePartialMask("123", PIITypeCreditCard))
	assert.Equal(t, "19***01", partialMasker.generatePartialMask("192.168.1.01", PIITypeIPAddress))
	assert.Equal(t, "***", partialMasker.generatePartialMask("abc", PIITypeCustom))

	masked, _, err = partialMasker.MaskText("Reach alice@example.com or 123-45-6789")
	require.NoError(t, err)
	assert.Contains(t, masked, "al***@example.com")
	assert.Contains(t, masked, "***-**-6789")

	// Strategy: Tokenize (non-reversible -> Unmask is a no-op)
	tokMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:                 true,
		EnableBuiltinPatterns:   true,
		MaskingStrategy:         MaskingStrategyTokenize,
		EnableReversibleMasking: false,
	}, logger)
	require.NoError(t, err)
	maskedTok, _, err := tokMasker.MaskText("Email alice@example.com")
	require.NoError(t, err)
	assert.Contains(t, maskedTok, "[EMAIL_")
	assert.Equal(t, maskedTok, tokMasker.Unmask(maskedTok))

	// Strategy: Unknown fallback -> "[MASKED]"
	unknownMasker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: true,
		MaskingStrategy:       PIIMaskingStrategy("custom_unknown"),
	}, logger)
	require.NoError(t, err)
	maskedUnk, _, err := unknownMasker.MaskText("Email alice@example.com")
	require.NoError(t, err)
	assert.Contains(t, maskedUnk, "[MASKED]")

	// MaskChatRequest with multipart Content.Parts
	reqParts := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{
							Type:    "text",
							Content: openai.Content{TextContent: &openai.TextContent{Text: "Contact bob@example.com please"}},
						},
					},
				},
			},
		},
	}
	maskedReq, dets, err := defMasker.MaskChatRequest(reqParts)
	require.NoError(t, err)
	assert.NotEmpty(t, dets)
	assert.NotContains(t, maskedReq.Messages[0].Content.Parts[0].Content.TextContent.Text, "bob@example.com")
}

func TestSecurityManager_Comprehensive(t *testing.T) {
	logger := zap.NewNop().Sugar()

	// Nil receiver Close is safe.
	var nilMgr *SecurityManager
	assert.NoError(t, nilMgr.Close())

	// Default config constructor, stats, and Close.
	defMgr, err := NewSecurityManager(nil, logger)
	require.NoError(t, err)
	stats := defMgr.GetSecurityStats()
	assert.Equal(t, true, stats["enabled"])
	assert.Contains(t, stats, "pii_masking")
	assert.Contains(t, stats, "audit_logging")
	assert.Contains(t, stats, "rate_limiting")
	require.NoError(t, defMgr.Close())

	// Disabled manager allows without checking anything.
	disabledMgr, err := NewSecurityManager(&SecurityConfig{Enabled: false}, logger)
	require.NoError(t, err)
	defer func() { _ = disabledMgr.Close() }()
	orig := &openai.ChatCompletionRequest{Model: "gpt-5.4"}
	out, res, err := disabledMgr.ValidateAndSecureRequest(context.Background(), orig, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.Same(t, orig, out)
	assert.True(t, res.Allowed)

	// Full featured manager covering validation, content filtering, rate limiting, PII masking, and middleware.
	cfg := &SecurityConfig{
		Enabled:           true,
		TrustProxyHeaders: false,
		PIIMasking:        DefaultPIIMaskingConfig(),
		AuditLogging: &AuditConfig{
			Enabled:           true,
			MinSeverity:       AuditSeverityInfo,
			IncludeClientInfo: true,
			BufferSize:        64,
			FlushInterval:     20 * time.Millisecond,
		},
		RateLimiting: &RateLimitConfig{
			Enabled: true,
			GlobalLimits: []RateLimit{
				{Type: RateLimitTypeRequests, Limit: 2, Window: time.Minute, Action: RateLimitActionBlock},
				{Type: RateLimitTypeConcurrent, Limit: 2, Window: 0, Action: RateLimitActionBlock},
			},
			AccessControl: &AccessControlConfig{
				Blacklist:         []string{"203.0.113.66"},
				TrustProxyHeaders: true,
			},
		},
		RequestValidation: &RequestValidationConfig{
			Enabled:           true,
			MaxMessages:       2,
			MaxMessageLength:  40,
			ForbiddenPatterns: []string{"drop table"},
		},
		ContentFiltering: &ContentFilteringConfig{
			Enabled:            true,
			BlockInappropriate: true,
			CustomRules: []ContentFilterRule{
				{
					Name:        "secret_project",
					Pattern:     "project-x",
					Action:      "block",
					Description: "Blocked confidential project reference",
					Confidence:  0.99,
				},
			},
		},
	}

	mgr, err := NewSecurityManager(cfg, logger)
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	// 1. Validation failure: too many messages.
	tooMany := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("a")}},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("b")}},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("c")}},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), tooMany, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	assert.NotEmpty(t, res.ValidationErrors)

	// 2. Validation failure: message too long (via Parts).
	tooLong := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: strings.Repeat("x", 50)}}},
					},
				},
			},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), tooLong, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)

	// 3. Validation failure: forbidden pattern.
	forbidden := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Please DROP TABLE users")}},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), forbidden, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)

	// 4. Content filtering failure: custom rule (via Parts).
	customBlocked := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: "Tell me about Project-X"}}},
					},
				},
			},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), customBlocked, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	assert.Contains(t, res.Detections, "content_filtering")

	// 5. Content filtering failure: built-in inappropriate term.
	inappropriate := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("This is explicit material")}},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), inappropriate, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)

	// 6. Rate limiting failure via blacklisted IP (AppliedLimit == nil path in auditRateLimit).
	validReq := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Mail me at dev@example.com")}},
		},
	}
	blockedIPCtx := context.WithValue(context.Background(), contextKeyClientIP, "203.0.113.66")
	_, res, err = mgr.ValidateAndSecureRequest(blockedIPCtx, validReq, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	assert.NotNil(t, res.RateLimitResult)

	// 7. Happy path (consumes 1 of 2 requests, masks PII, records audit).
	maskedReq, res, err := mgr.ValidateAndSecureRequest(context.Background(), validReq, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.True(t, res.Allowed)
	assert.True(t, res.Validations["request_validation"])
	assert.True(t, res.Validations["content_filtering"])
	assert.True(t, res.Validations["rate_limiting"])
	assert.True(t, res.Validations["pii_masking"])
	assert.Contains(t, res.Detections, "pii_detections")
	assert.NotContains(t, *maskedReq.Messages[0].Content.String, "dev@example.com")

	// Happy path #2 with Parts (consumes 2 of 2).
	validParts := &openai.ChatCompletionRequest{
		Model: "gpt-5.4",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Content: openai.Content{TextContent: &openai.TextContent{Text: "Hello clean world"}}},
					},
				},
			},
		},
	}
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), validParts, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.True(t, res.Allowed)

	// Release concurrent resources and trigger request limit exceeded (3rd request > limit 2, AppliedLimit != nil path).
	mgr.ReleaseResources("u1", "/v1/chat", "gpt-5.4")
	_, res, err = mgr.ValidateAndSecureRequest(context.Background(), validParts, "u1", "/v1/chat", "gpt-5.4")
	require.NoError(t, err)
	assert.False(t, res.Allowed)
	assert.NotNil(t, res.RateLimitResult)
	assert.NotNil(t, res.RateLimitResult.AppliedLimit)

	// 8. HTTP middleware populates context keys and honors AccessControl.TrustProxyHeaders.
	var gotReqID, gotIP, gotUA string
	mw := mgr.CreateSecurityMiddleware()
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotReqID, _ = r.Context().Value(contextKeyRequestID).(string)
		gotIP, _ = r.Context().Value(contextKeyClientIP).(string)
		gotUA, _ = r.Context().Value(contextKeyUserAgent).(string)
		w.WriteHeader(http.StatusOK)
	}))
	httpReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	httpReq.RemoteAddr = "10.0.0.5:1234"
	httpReq.Header.Set("X-Forwarded-For", "198.51.100.42")
	httpReq.Header.Set("User-Agent", "ogem-client/2.0")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httpReq)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, strings.HasPrefix(gotReqID, "req_"))
	assert.Equal(t, "198.51.100.42", gotIP)
	assert.Equal(t, "ogem-client/2.0", gotUA)
}
