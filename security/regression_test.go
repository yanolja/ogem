package security

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
)

func TestAdvancedRateLimiter_ScopePreservationPreventsBypass(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("ScopeUser shares one bucket across varying endpoints and models", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			UserLimits: []RateLimit{
				{
					Type:   RateLimitTypeRequests,
					Limit:  2,
					Window: time.Minute,
					Action: RateLimitActionBlock,
				},
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		// Same user hitting /v1/files/a with model-a -> request 1/2 allowed.
		res, err := lim.CheckRateLimit(context.Background(), "alice", "/v1/files/a", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		// Same user hitting /v1/files/b with model-b -> request 2/2 allowed.
		res, err = lim.CheckRateLimit(context.Background(), "alice", "/v1/files/b", "claude-sonnet-5-5", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		// Third request by same user to yet another endpoint & model MUST be blocked (2/2 exhausted).
		res, err = lim.CheckRateLimit(context.Background(), "alice", "/v1/chat/completions", "gemini-4-carbon", 0, 0)
		require.NoError(t, err)
		assert.False(t, res.Allowed)

		// Different user has an independent user bucket and is allowed.
		res, err = lim.CheckRateLimit(context.Background(), "bob", "/v1/files/a", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		// Anonymous caller falls back to ClientIP for ScopeUser.
		ctxIP := context.WithValue(context.Background(), contextKeyClientIP, "198.51.100.42")
		res, err = lim.CheckRateLimit(ctxIP, "", "/v1/files/a", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)
		res, err = lim.CheckRateLimit(ctxIP, "", "/v1/files/b", "claude-sonnet-5-5", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)
		res, err = lim.CheckRateLimit(ctxIP, "", "/v1/chat/completions", "gemini-4-carbon", 0, 0)
		require.NoError(t, err)
		assert.False(t, res.Allowed)
	})

	t.Run("ScopeGlobal shares one global bucket across all users, endpoints, and models", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			GlobalLimits: []RateLimit{
				{
					Type:   RateLimitTypeRequests,
					Limit:  2,
					Window: time.Minute,
					Action: RateLimitActionBlock,
				},
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		res, err := lim.CheckRateLimit(context.Background(), "user-1", "/v1/files/a", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		res, err = lim.CheckRateLimit(context.Background(), "user-2", "/v1/chat/completions", "claude-sonnet-5-5", 0, 0)
		require.NoError(t, err)
		assert.True(t, res.Allowed)

		res, err = lim.CheckRateLimit(context.Background(), "user-3", "/v1/embeddings", "gemini-4-carbon", 0, 0)
		require.NoError(t, err)
		assert.False(t, res.Allowed)
	})

	t.Run("ScopeIP, ScopeTenant, ScopeEndpoint (normalized), and ScopeModel preserve exact dimensions", func(t *testing.T) {
		lim := NewAdvancedRateLimiter(&RateLimitConfig{
			Enabled: true,
			IPLimits: []RateLimit{
				{Type: RateLimitTypeRequests, Limit: 2, Window: time.Minute, Action: RateLimitActionBlock},
			},
			TenantLimits: []RateLimit{
				{Type: RateLimitTypeRequests, Limit: 2, Window: time.Minute, Action: RateLimitActionBlock},
			},
			EndpointLimits: map[string][]RateLimit{
				"/v1/files/:id": {
					{Type: RateLimitTypeRequests, Limit: 2, Window: time.Minute, Action: RateLimitActionBlock},
				},
			},
			ModelLimits: map[string][]RateLimit{
				"gpt-6.2-sol": {
					{Type: RateLimitTypeRequests, Limit: 2, Window: time.Minute, Action: RateLimitActionBlock},
				},
			},
		}, logger)
		defer func() { _ = lim.Close() }()

		// Endpoint normalization: /v1/files/a and /v1/files/b share /v1/files/:id bucket for caller.
		r, err := lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ep",
			Endpoint: "/v1/files/file-a?download=1",
			Model:    "other-1",
		})
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		r, err = lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ep",
			Endpoint: "/v1/files/file-b",
			Model:    "other-2",
		})
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		r, err = lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ep",
			Endpoint: "/v1/files/file-c",
			Model:    "other-3",
		})
		require.NoError(t, err)
		assert.False(t, r.Allowed)

		// ScopeIP keys strictly on ClientIP regardless of UserID/Endpoint/Model.
		r, err = lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ip-1",
			ClientIP: "203.0.113.5",
			Endpoint: "/v1/chat/completions",
			Model:    "m1",
		})
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		r, err = lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ip-2",
			ClientIP: "203.0.113.5",
			Endpoint: "/v1/embeddings",
			Model:    "m2",
		})
		require.NoError(t, err)
		assert.True(t, r.Allowed)

		r, err = lim.CheckRateLimitRequest(context.Background(), RateLimitRequest{
			UserID:   "u-ip-3",
			ClientIP: "203.0.113.5",
			Endpoint: "/v1/responses",
			Model:    "m3",
		})
		require.NoError(t, err)
		assert.False(t, r.Allowed)

		// ScopeTenant keys strictly on TenantID across distinct users & endpoints.
		ctxT := context.WithValue(context.Background(), contextKeyTenantID, "tenant-acme")
		r, err = lim.CheckRateLimit(ctxT, "member-1", "/v1/chat/completions", "m1", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
		r, err = lim.CheckRateLimit(ctxT, "member-2", "/v1/embeddings", "m2", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
		r, err = lim.CheckRateLimit(ctxT, "member-3", "/v1/responses", "m3", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)

		// ScopeModel shares bucket across different endpoints for the same model+user.
		r, err = lim.CheckRateLimit(context.Background(), "u-mod", "/v1/chat/completions", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
		r, err = lim.CheckRateLimit(context.Background(), "u-mod", "/v1/responses", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.True(t, r.Allowed)
		r, err = lim.CheckRateLimit(context.Background(), "u-mod", "/v1/messages", "gpt-6.2-sol", 0, 0)
		require.NoError(t, err)
		assert.False(t, r.Allowed)
	})
}

func TestPIIMasker_MultipartWireJSONContainsZeroCleartextPII(t *testing.T) {
	masker, err := NewPIIMasker(&PIIMaskingConfig{
		Enabled:               true,
		MaskingStrategy:       MaskingStrategyReplace,
		EnableBuiltinPatterns: true,
		AuditPIIDetection:     true,
	}, zap.NewNop().Sugar())
	require.NoError(t, err)

	// 1. Unmarshal an actual OpenAI multipart JSON request (populates part.Text and/or Content.TextContent).
	rawJSON := `{
		"model": "gpt-6.2-sol",
		"messages": [
			{
				"role": "user",
				"content": [
					{"type": "text", "text": "Reach Alice at alice.secret@corp.example and SSN 123-45-6789"},
					{"type": "image_url", "image_url": {"url": "https://example.com/photo.png"}}
				]
			}
		]
	}`

	var wireReq openai.ChatCompletionRequest
	require.NoError(t, json.Unmarshal([]byte(rawJSON), &wireReq))

	maskedWireReq, detections, err := masker.MaskChatRequest(&wireReq)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(detections), 2)

	// Marshal masked request back to JSON and assert ZERO cleartext PII remains on the wire.
	outBytes, err := json.Marshal(maskedWireReq)
	require.NoError(t, err)
	outJSON := string(outBytes)
	assert.NotContains(t, outJSON, "alice.secret@corp.example")
	assert.NotContains(t, outJSON, "123-45-6789")
	assert.Contains(t, outJSON, "[EMAIL]")
	assert.Contains(t, outJSON, "[SSN]")

	// Verify original request was NOT mutated in place.
	origBytes, err := json.Marshal(&wireReq)
	require.NoError(t, err)
	assert.Contains(t, string(origBytes), "alice.secret@corp.example")
	assert.Contains(t, string(origBytes), "123-45-6789")

	// 2. Also verify struct with BOTH part.Text AND part.Content.TextContent populated updates both fields.
	piiText := "Email bob.private@corp.example SSN 987-65-4321"
	dualReq := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{
							Type: "text",
							Text: &piiText,
							Content: openai.Content{
								TextContent: &openai.TextContent{Text: piiText},
							},
						},
					},
				},
			},
		},
	}

	maskedDual, dualDets, err := masker.MaskChatRequest(dualReq)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, len(dualDets), 2)

	part := maskedDual.Messages[0].Content.Parts[0]
	require.NotNil(t, part.Text)
	require.NotNil(t, part.Content.TextContent)
	assert.NotContains(t, *part.Text, "bob.private@corp.example")
	assert.NotContains(t, *part.Text, "987-65-4321")
	assert.NotContains(t, part.Content.TextContent.Text, "bob.private@corp.example")
	assert.NotContains(t, part.Content.TextContent.Text, "987-65-4321")
	assert.Equal(t, *part.Text, part.Content.TextContent.Text)

	dualWire, err := json.Marshal(maskedDual)
	require.NoError(t, err)
	assert.NotContains(t, string(dualWire), "bob.private@corp.example")
	assert.NotContains(t, string(dualWire), "987-65-4321")
}
