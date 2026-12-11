package routing

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/provider"
)

func TestErrorClassifier_AllClassesAndRequestScopedRegex(t *testing.T) {
	classifier, err := NewErrorClassifier([]string{
		`(?i)custom_tool_schema_rejected`,
		`(?i)unsupported_image_format`,
	})
	require.NoError(t, err)

	tests := []struct {
		name           string
		err            error
		wantClass      ErrorClass
		wantTripHealth bool
	}{
		{
			name:           "context length exceeded HTTP 400",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusBadRequest, Code: "context_length_exceeded", Message: "maximum context length is 128000 tokens"},
			wantClass:      ErrorClassContextWindow,
			wantTripHealth: false,
		},
		{
			name:           "payload too large HTTP 413",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusRequestEntityTooLarge, Message: "request too large"},
			wantClass:      ErrorClassContextWindow,
			wantTripHealth: false,
		},
		{
			name:           "content policy violation",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusBadRequest, Code: "content_policy_violation", Message: "blocked by safety filters"},
			wantClass:      ErrorClassContentPolicy,
			wantTripHealth: false,
		},
		{
			name:           "rate limit HTTP 429",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusTooManyRequests, Code: "rate_limit_exceeded", Message: "RPM limit reached"},
			wantClass:      ErrorClassRateLimit,
			wantTripHealth: true,
		},
		{
			name:           "quota exhaustion HTTP 402",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusPaymentRequired, Code: "insufficient_quota", Message: "You exceeded your current quota"},
			wantClass:      ErrorClassQuota,
			wantTripHealth: true,
		},
		{
			name:           "billing quota exhaustion on 429",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusTooManyRequests, Code: "insufficient_quota", Message: "credit balance is too low"},
			wantClass:      ErrorClassQuota,
			wantTripHealth: true,
		},
		{
			name:           "overload HTTP 529",
			err:            &provider.HTTPStatusError{StatusCode: 529, Type: "overloaded_error", Message: "Overloaded"},
			wantClass:      ErrorClassOverload,
			wantTripHealth: true,
		},
		{
			name:           "auth HTTP 401",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusUnauthorized, Code: "invalid_api_key", Message: "Incorrect API key"},
			wantClass:      ErrorClassAuth,
			wantTripHealth: true,
		},
		{
			name:           "request-scoped custom regex overrides 500",
			err:            fmt.Errorf("wrapped: %w", &provider.HTTPStatusError{StatusCode: http.StatusInternalServerError, Message: "upstream error: CUSTOM_TOOL_SCHEMA_REJECTED"}),
			wantClass:      ErrorClassRequestScoped,
			wantTripHealth: false,
		},
		{
			name:           "request-scoped custom regex on plain error",
			err:            errors.New("unsupported_image_format: webp not allowed"),
			wantClass:      ErrorClassRequestScoped,
			wantTripHealth: false,
		},
		{
			name:           "generic 400 invalid parameter",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusBadRequest, Type: "invalid_request_error", Message: "temperature must be <= 2"},
			wantClass:      ErrorClassRequestScoped,
			wantTripHealth: false,
		},
		{
			name:           "unknown 500 server error",
			err:            &provider.HTTPStatusError{StatusCode: http.StatusInternalServerError, Message: "internal error"},
			wantClass:      ErrorClassUnknown,
			wantTripHealth: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifier.Classify(tt.err)
			assert.Equal(t, tt.wantClass, got)
			assert.Equal(t, tt.wantTripHealth, ShouldTripHealth(got))
		})
	}

	// Invalid regex fails explicitly on construction.
	_, badErr := NewErrorClassifier([]string{"[unclosed"})
	assert.Error(t, badErr)

	// One-shot ClassifyError matches custom regex too.
	assert.Equal(t, ErrorClassRequestScoped, ClassifyError(errors.New("weird_client_bug"), []string{"weird_client_bug"}))
}

func TestFallbackPolicy_ResolveFallbacks(t *testing.T) {
	policy := &FallbackPolicy{
		ContextWindowFallbacks: map[string][]string{
			"gpt-4o": {"gemini-2.5-pro", "claude-sonnet-4-6"},
		},
		ContentPolicyFallbacks: map[string][]string{
			"gpt-4o": {"claude-sonnet-4-6", "mistral-large-latest"},
		},
		DefaultFallbacks: map[string][]string{
			"gpt-4o":   {"claude-sonnet-4-6", "gpt-4o-mini"},
			"claude-*": {"gemini-2.5-pro"},
		},
		EnablePreCallChecks: true,
	}

	// Context window prioritizes ContextWindowFallbacks then deduplicated DefaultFallbacks.
	assert.Equal(t,
		[]string{"gemini-2.5-pro", "claude-sonnet-4-6", "gpt-4o-mini"},
		policy.ResolveFallbacks("gpt-4o", ErrorClassContextWindow),
	)

	// Content policy prioritizes ContentPolicyFallbacks then deduplicated DefaultFallbacks.
	assert.Equal(t,
		[]string{"claude-sonnet-4-6", "mistral-large-latest", "gpt-4o-mini"},
		policy.ResolveFallbacks("gpt-4o", ErrorClassContentPolicy),
	)

	// Rate limit uses DefaultFallbacks.
	assert.Equal(t,
		[]string{"claude-sonnet-4-6", "gpt-4o-mini"},
		policy.ResolveFallbacks("gpt-4o", ErrorClassRateLimit),
	)

	// Wildcard match excludes the source model itself.
	assert.Equal(t,
		[]string{"gemini-2.5-pro"},
		policy.ResolveFallbacks("claude-opus-4-6", ErrorClassOverload),
	)
}

func TestPreCallContextCheck_SkipsInsufficientContextModels(t *testing.T) {
	// gpt-4 (8k), gpt-4o (128k), claude-sonnet-4-5 (200k from cost catalog), gemini-2.5-pro (1M)
	candidates := []string{"gpt-4", "gpt-4o", "claude-sonnet-4-5", "gemini-2.5-pro"}

	// Small prompt (4k): all models fit.
	assert.Equal(t, candidates, PreCallContextCheck("gpt-4", 4000, candidates))

	// 150k prompt: skips gpt-4 (8k) and gpt-4o (128k), keeps claude-sonnet-4-5 (200k) and gemini-2.5-pro (1M).
	assert.Equal(t,
		[]string{"claude-sonnet-4-5", "gemini-2.5-pro"},
		PreCallContextCheck("gpt-4", 150000, candidates),
	)

	// 500k prompt: skips 8k, 128k, and 200k models, routes directly to 1M gemini-2.5-pro!
	assert.Equal(t,
		[]string{"gemini-2.5-pro"},
		PreCallContextCheck("gpt-4o", 500000, candidates),
	)

	// Unknown custom local model is preserved (fail-open).
	assert.Equal(t,
		[]string{"gemini-2.5-pro", "my-custom-local-llm"},
		PreCallContextCheck("gpt-4o", 500000, []string{"gpt-4o", "gemini-2.5-pro", "my-custom-local-llm"}),
	)

	// Policy.SelectPreCallCandidates combines model + fallbacks and filters oversized prompts.
	policy := &FallbackPolicy{
		ContextWindowFallbacks: map[string][]string{
			"gpt-4o": {"claude-sonnet-4-5", "gemini-2.5-pro"},
		},
		EnablePreCallChecks: true,
	}
	assert.Equal(t,
		[]string{"gemini-2.5-pro"},
		policy.SelectPreCallCandidates("gpt-4o", 400000),
	)
}
