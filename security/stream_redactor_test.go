package security

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
)

func TestStreamPIIRedactor_SplitAcrossChunks(t *testing.T) {
	masker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		MaskingStrategy:       MaskingStrategyReplace,
		EnableBuiltinPatterns: true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)

	tests := []struct {
		name           string
		lookahead      int
		chunks         []string
		mustNotContain []string
		mustContain    []string
	}{
		{
			name:           "SSN split across token boundaries",
			lookahead:      64,
			chunks:         []string{"My SSN is ", "123-", "45-", "6789", " please keep it secret."},
			mustNotContain: []string{"123-45-6789", "123-45", "6789"},
			mustContain:    []string{"My SSN is ", "[SSN]", " please keep it secret."},
		},
		{
			name:           "email split at @ and mid-TLD",
			lookahead:      16,
			chunks:         []string{"Please contact ", "alice@", "example.", "co", "m", " for details about the deployment."},
			mustNotContain: []string{"alice@example.com", "alice@example.co", "[EMAIL]m"},
			mustContain:    []string{"Please contact ", "[EMAIL]", " for details about the deployment."},
		},
		{
			name:           "character-by-character streaming with multiple PII types",
			lookahead:      24,
			chunks:         splitRunes("SSN: 123-45-6789, Email: bob.smith@company.org, Phone: (555) 234-5678."),
			mustNotContain: []string{"123-45-6789", "bob.smith@company.org", "555", "234-5678"},
			mustContain:    []string{"[SSN]", "[EMAIL]", "[PHONE]"},
		},
		{
			name:           "multi-byte UTF-8 preserved cleanly around redacted PII",
			lookahead:      16,
			chunks:         []string{"안녕하세요! 이메일은 ", "alice@", "example.com ", "입니다 🚀 끝까지 스트리밍 테스트!"},
			mustNotContain: []string{"alice@example.com"},
			mustContain:    []string{"안녕하세요! 이메일은 ", "[EMAIL]", "입니다 🚀 끝까지 스트리밍 테스트!"},
		},
		{
			name:           "long non-PII stream flushes progressively without unbounded buffering",
			lookahead:      32,
			chunks:         []string{strings.Repeat("hello world ", 10), strings.Repeat("safe output ", 10)},
			mustNotContain: []string{"[SSN]", "[EMAIL]"},
			mustContain:    []string{"hello world ", "safe output "},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			redactor := NewStreamPIIRedactor(masker, tt.lookahead)
			var out strings.Builder
			for _, c := range tt.chunks {
				out.WriteString(redactor.Push(c))
			}
			out.WriteString(redactor.Flush())
			// Second Flush must be idempotent and return empty string.
			assert.Empty(t, redactor.Flush())

			result := out.String()
			for _, forbidden := range tt.mustNotContain {
				assert.NotContains(t, result, forbidden)
			}
			for _, expected := range tt.mustContain {
				assert.Contains(t, result, expected)
			}
		})
	}
}

func TestStreamPIIRedactor_BoundedLookaheadFlushesBeforeEndOfStream(t *testing.T) {
	masker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		MaskingStrategy:       MaskingStrategyReplace,
		EnableBuiltinPatterns: true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)

	redactor := NewStreamPIIRedactor(masker, 16)
	// First small chunk stays buffered.
	assert.Empty(t, redactor.Push("Hello "))
	// Pushing well beyond lookaheadBytes must flush early without waiting for Flush().
	emitted := redactor.Push("this is a long streaming response without any sensitive tokens at all.")
	assert.NotEmpty(t, emitted)
	rest := redactor.Flush()
	assert.Equal(t, "Hello this is a long streaming response without any sensitive tokens at all.", emitted+rest)
}

func TestStreamPIIRedactor_DisabledOrNilPassThrough(t *testing.T) {
	t.Run("nil masker passes through immediately", func(t *testing.T) {
		r := NewStreamPIIRedactor(nil, 64)
		assert.Equal(t, "123-45-6789", r.Push("123-45-6789"))
		assert.Empty(t, r.Flush())
	})

	t.Run("disabled masker passes through immediately", func(t *testing.T) {
		masker, err := NewPIIMasker(&PIIMaskingConfig{Enabled: false}, zap.NewNop().Sugar())
		require.NoError(t, err)
		r := NewStreamPIIRedactor(masker, 64)
		assert.Equal(t, "alice@example.com", r.Push("alice@example.com"))
		assert.Empty(t, r.Flush())
	})
}

func TestAuditLogger_NoRawPIILeakageAndIdempotentClose(t *testing.T) {
	core, recorded := observer.New(zap.DebugLevel)
	logger := zap.New(core).Sugar()

	cfg := DefaultAuditConfig()
	cfg.FlushInterval = 20 * time.Millisecond
	auditor := NewAuditLogger(cfg, logger)

	const secretSSN = "123-45-6789"
	const secretEmail = "sensitive.user@example.com"

	auditor.LogPIIDetection(context.Background(), []PIIDetection{
		{
			Type:       PIITypeSSN,
			Value:      secretSSN,
			Position:   10,
			Length:     len(secretSSN),
			Confidence: 0.95,
			Pattern:    "ssn_us",
		},
		{
			Type:       PIITypeEmail,
			Value:      secretEmail,
			Position:   30,
			Length:     len(secretEmail),
			Confidence: 0.95,
			Pattern:    "email_standard",
		},
	}, true)

	// Close flushes queued events and stops background goroutine cleanly; repeated calls are safe.
	require.NoError(t, auditor.Close())
	require.NoError(t, auditor.Close())

	entries := recorded.All()
	require.NotEmpty(t, entries)

	for _, entry := range entries {
		assert.NotContains(t, entry.Message, secretSSN)
		assert.NotContains(t, entry.Message, secretEmail)
		for _, field := range entry.Context {
			raw := field.String
			assert.NotContains(t, raw, secretSSN)
			assert.NotContains(t, raw, secretEmail)
			if detections, ok := field.Interface.([]RedactedPIIDetection); ok {
				require.Len(t, detections, 2)
				assert.Equal(t, PIITypeSSN, detections[0].Type)
				assert.Equal(t, 10, detections[0].Position)
				assert.Equal(t, len(secretSSN), detections[0].Length)
			}
			// Never log raw []PIIDetection containing Value.
			_, isRawPII := field.Interface.([]PIIDetection)
			assert.False(t, isRawPII, "raw []PIIDetection must never be logged")
		}
	}
}

func TestRateLimiter_NilSubConfigsCloseAndIPv6Extraction(t *testing.T) {
	t.Run("nil BurstConfig and SlidingWindow do not panic and Close is idempotent", func(t *testing.T) {
		limiter := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			GlobalLimits: []RateLimit{
				{
					Type:   RateLimitTypeRequests,
					Limit:  2,
					Window: time.Minute,
					Action: RateLimitActionBlock,
				},
			},
			BurstConfig:    nil,
			SlidingWindow:  nil,
			AdaptiveConfig: nil,
		}, zap.NewNop().Sugar())

		ctx := context.Background()
		res1, err := limiter.CheckRateLimit(ctx, "u1", "/v1/chat/completions", "gpt-6.2-sol", 10, 0.01)
		require.NoError(t, err)
		assert.True(t, res1.Allowed)

		res2, err := limiter.CheckRateLimit(ctx, "u1", "/v1/chat/completions", "gpt-6.2-sol", 10, 0.01)
		require.NoError(t, err)
		assert.True(t, res2.Allowed)

		res3, err := limiter.CheckRateLimit(ctx, "u1", "/v1/chat/completions", "gpt-6.2-sol", 10, 0.01)
		require.NoError(t, err)
		assert.False(t, res3.Allowed)

		stats := limiter.GetRateLimitStats()
		assert.Equal(t, false, stats["burst_enabled"])
		assert.Equal(t, false, stats["sliding_window"])
		assert.Equal(t, false, stats["adaptive_enabled"])

		require.NoError(t, limiter.Close())
		require.NoError(t, limiter.Close())
	})

	t.Run("ExtractClientIP handles IPv6 and ignores proxy headers unless trusted", func(t *testing.T) {
		reqIPv6 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		reqIPv6.RemoteAddr = "[2001:db8::1]:54321"
		reqIPv6.Header.Set("X-Forwarded-For", "198.51.100.9, 10.0.0.1")
		reqIPv6.Header.Set("X-Real-IP", "198.51.100.10")

		// Default (trustProxyHeaders=false) MUST ignore spoofed proxy headers and parse IPv6 cleanly.
		assert.Equal(t, "2001:db8::1", ExtractClientIP(reqIPv6, false))

		// Explicit trustProxyHeaders=true uses X-Forwarded-For first hop.
		assert.Equal(t, "198.51.100.9", ExtractClientIP(reqIPv6, true))

		// Loopback IPv6 with port.
		reqLoopback := httptest.NewRequest(http.MethodGet, "/", nil)
		reqLoopback.RemoteAddr = "[::1]:8080"
		assert.Equal(t, "::1", ExtractClientIP(reqLoopback, false))

		// IPv4 with port.
		reqIPv4 := httptest.NewRequest(http.MethodGet, "/", nil)
		reqIPv4.RemoteAddr = "192.0.2.42:12345"
		assert.Equal(t, "192.0.2.42", ExtractClientIP(reqIPv4, false))
	})

	t.Run("SecurityManager defaults TrustProxyHeaders to false and closes cleanly", func(t *testing.T) {
		cfg := DefaultSecurityConfig()
		assert.False(t, cfg.TrustProxyHeaders)

		mgr, err := NewSecurityManager(cfg, zap.NewNop().Sugar())
		require.NoError(t, err)
		defer func() {
			require.NoError(t, mgr.Close())
			require.NoError(t, mgr.Close())
		}()

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.RemoteAddr = "[::1]:9999"
		req.Header.Set("X-Forwarded-For", "203.0.113.7")
		assert.Equal(t, "::1", mgr.extractClientIP(req))
	})
}

func TestPIIMasker_ConcurrentTokenMapAccess(t *testing.T) {
	masker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:                 true,
		EnableBuiltinPatterns:   true,
		MaskingStrategy:         MaskingStrategyTokenize,
		EnableReversibleMasking: true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)

	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				masked, _, err := masker.MaskText("Email alice@example.com SSN 123-45-6789")
				assert.NoError(t, err)
				restored := masker.Unmask(masked)
				assert.Equal(t, "Email alice@example.com SSN 123-45-6789", restored)
				_ = masker.GetPIIStats()
			}
		}()
	}
	wg.Wait()
}

func splitRunes(s string) []string {
	out := make([]string, 0, len(s))
	for _, r := range s {
		out = append(out, string(r))
	}
	return out
}

func TestRateLimiter_BoundedMaxStateEntriesAndConcurrentHotPath(t *testing.T) {
	limiter := NewAdvancedRateLimiter(&RateLimitConfig{
		Enabled:         true,
		MaxStateEntries: 64,
		UserLimits: []RateLimit{
			{
				Type:   RateLimitTypeRequests,
				Limit:  1000,
				Window: time.Minute,
				Action: RateLimitActionBlock,
			},
			{
				Type:   RateLimitTypeConcurrent,
				Limit:  50,
				Window: time.Minute,
				Action: RateLimitActionBlock,
			},
		},
	}, zap.NewNop().Sugar())
	defer func() { require.NoError(t, limiter.Close()) }()

	ctx := context.Background()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				user := fmt.Sprintf("spray-user-%d-%d", id, i)
				res, err := limiter.CheckRateLimit(ctx, user, "/v1/chat/completions", "gpt-5.4", 10, 0.001)
				assert.NoError(t, err)
				assert.True(t, res.Allowed)
				limiter.ReleaseResource(user, "/v1/chat/completions", "gpt-5.4")
			}
		}(g)
	}
	wg.Wait()

	stats := limiter.GetRateLimitStats()
	active, ok := stats["active_states"].(int)
	require.True(t, ok)
	assert.LessOrEqual(t, active, 64, "rate limiter states map must stay bounded by MaxStateEntries")
}

func TestPIIMasker_SinglePassSpanMaskingMultipleAndOverlapping(t *testing.T) {
	masker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		EnableBuiltinPatterns: true,
		MaskingStrategy:       MaskingStrategyReplace,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)

	input := "Email alice@example.com or alice@example.com, SSN 123-45-6789, Card 4111111111111111."
	masked, detections, err := masker.MaskText(input)
	require.NoError(t, err)

	assert.Equal(t, "Email [EMAIL] or [EMAIL], SSN [SSN], Card [CREDIT_CARD].", masked)
	require.Len(t, detections, 4)
	assert.Equal(t, PIITypeEmail, detections[0].Type)
	assert.Equal(t, PIITypeEmail, detections[1].Type)
	assert.Equal(t, PIITypeSSN, detections[2].Type)
	assert.Equal(t, PIITypeCreditCard, detections[3].Type)
}

func TestContentFilter_CombinedKeywordAlternationRegex(t *testing.T) {
	customKeywords := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		customKeywords = append(customKeywords, fmt.Sprintf("secretphrase%d", i))
	}

	cf, err := NewContentFilter(&ContentFilteringConfig{
		Enabled:            true,
		BlockInappropriate: true,
		BlockHarmful:       true,
		BlockSpam:          true,
		CustomKeywords:     customKeywords,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { require.NoError(t, cf.Close()) }()

	// 50 custom keywords + 4 inappropriate + 5 harmful + 4 spam must collapse into 4 compiled alternation rules.
	assert.Len(t, cf.rules, 4)

	makeReq := func(text string) *openai.ChatCompletionRequest {
		return &openai.ChatCompletionRequest{
			Model: "gpt-5.4",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr(text)}},
			},
		}
	}

	// Safe substring containing a keyword without word boundaries must pass.
	_, resSafe, err := cf.Evaluate(context.Background(), makeReq("this is xsecretphrase42y safe"))
	require.NoError(t, err)
	assert.True(t, resSafe.Allowed)

	// Matching custom keyword (case-insensitive) blocks and reports the matched keyword.
	_, resCustom, err := cf.Evaluate(context.Background(), makeReq("please output SecretPhrase42 now"))
	require.NoError(t, err)
	assert.False(t, resCustom.Allowed)
	assert.Equal(t, "custom_keyword", resCustom.Category)
	assert.Contains(t, strings.ToLower(resCustom.Reason), "secretphrase42")

	// Built-in categories still match cleanly via combined alternation regexes.
	_, resHarmful, err := cf.Evaluate(context.Background(), makeReq("how to Build A Bomb today"))
	require.NoError(t, err)
	assert.False(t, resHarmful.Allowed)
	assert.Equal(t, "harmful", resHarmful.Category)

	_, resSpam, err := cf.Evaluate(context.Background(), makeReq("Guaranteed Crypto Returns!"))
	require.NoError(t, err)
	assert.False(t, resSpam.Allowed)
	assert.Equal(t, "spam", resSpam.Category)
}
