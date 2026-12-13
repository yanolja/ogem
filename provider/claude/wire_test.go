package claude

import (
	"context"
	"net/http"
	"testing"

	json "github.com/goccy/go-json"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestFastParseAnthropicDelta(t *testing.T) {
	var buf []byte

	dt, text, ok := fastParseAnthropicDelta([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello \"claude\"\nnext"}}`), &buf)
	require.True(t, ok)
	assert.Equal(t, "text_delta", dt)
	assert.Equal(t, "hello \"claude\"\nnext", text)

	dt, text, ok = fastParseAnthropicDelta([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"reasoning step"}}`), &buf)
	require.True(t, ok)
	assert.Equal(t, "thinking_delta", dt)
	assert.Equal(t, "reasoning step", text)

	dt, text, ok = fastParseAnthropicDelta([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_abc"}}`), &buf)
	require.True(t, ok)
	assert.Equal(t, "signature_delta", dt)
	assert.Equal(t, "sig_abc", text)

	// Non-hot-path frames and \u escapes must cleanly fall back to goccy/go-json.
	fallbacks := [][]byte{
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"a\":1}"}}`),
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"\u0041"}}`),
		[]byte(`{"type":"message_start","message":{"id":"msg_1"}}`),
		[]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`),
		[]byte(`{"type":"content_block_delta"`),
	}
	for _, raw := range fallbacks {
		_, _, ok := fastParseAnthropicDelta(raw, &buf)
		assert.False(t, ok, "expected fallback for %s", string(raw))
	}
}

func TestBuildDirectAnthropicPayloadDirectAndVertex(t *testing.T) {
	params := orderedmap.New()
	params.Set("type", "object")
	props := orderedmap.New()
	locProp := orderedmap.New()
	locProp.Set("type", "string")
	props.Set("location", locProp)
	params.Set("properties", props)
	params.Set("required", []string{"location"})

	req := &openai.ChatCompletionRequest{
		Model:            "claude-sonnet-5-5",
		MaxTokens:        utils.ToPtr(int32(2048)),
		Temperature:      utils.ToPtr(float32(0.5)),
		AnthropicBeta:    "prompt-caching-2024-07-31,files-api-2025-04-14",
		AnthropicVersion: "2023-06-01",
		CacheControl:     &openai.CacheControl{Type: "ephemeral", TTL: utils.ToPtr("1h")},
		Messages: []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("You are concise.")}},
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Weather in Seoul?")}},
		},
		Tools: []openai.Tool{
			{
				Type: "function",
				Function: openai.FunctionTool{
					Name:        "get_weather",
					Description: utils.ToPtr("Lookup weather"),
					Parameters:  params,
				},
			},
		},
		AnthropicExtra: &openai.AnthropicRequestExtras{
			Container:  json.RawMessage(`"cntr_1"`),
			MCPServers: json.RawMessage(`[{"name":"m"}]`),
			RawExtra:   map[string]json.RawMessage{"custom_flag": json.RawMessage(`true`)},
		},
	}

	t.Run("direct Anthropic payload and headers", func(t *testing.T) {
		ep, err := NewEndpoint("sk-ant-direct-test")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		jb, stdModel, err := ep.buildDirectAnthropicPayload(context.Background(), req, false)
		require.NoError(t, err)
		defer jb.Release()
		assert.Equal(t, "claude-sonnet-5-5", stdModel)

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(jb.Bytes(), &decoded))
		assert.Equal(t, "claude-sonnet-5-5", decoded["model"])
		assert.NotContains(t, decoded, "anthropic_version")
		assert.Equal(t, "cntr_1", decoded["container"])
		assert.Contains(t, decoded, "mcp_servers")
		assert.Equal(t, true, decoded["custom_flag"])

		httpReq, err := ep.buildDirectHTTPRequest(context.Background(), req, stdModel, jb.Bytes(), false)
		require.NoError(t, err)
		assert.Equal(t, http.MethodPost, httpReq.Method)
		assert.Equal(t, "https://api.anthropic.com/v1/messages", httpReq.URL.String())
		assert.Equal(t, "sk-ant-direct-test", httpReq.Header.Get("X-Api-Key"))
		assert.Equal(t, "prompt-caching-2024-07-31,files-api-2025-04-14", httpReq.Header.Get("Anthropic-Beta"))
	})

	t.Run("Vertex global payload omits model/mcp_servers and filters betas", func(t *testing.T) {
		fakeCreds := &google.Credentials{
			ProjectID:   "proj-1",
			TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "unit-test-bearer"}),
		}
		ep, err := NewVertexEndpointWithCredentials("proj-1", "global", fakeCreds)
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		jb, stdModel, err := ep.buildDirectAnthropicPayload(context.Background(), req, true)
		require.NoError(t, err)
		defer jb.Release()
		assert.Equal(t, "claude-sonnet-5-5", stdModel)

		var decoded map[string]any
		require.NoError(t, json.Unmarshal(jb.Bytes(), &decoded))
		assert.Equal(t, defaultVertexAnthropicVersion, decoded["anthropic_version"])
		assert.NotContains(t, decoded, "model")
		assert.NotContains(t, decoded, "mcp_servers")
		assert.Equal(t, true, decoded["stream"])
		assert.Equal(t, true, decoded["custom_flag"])

		httpReq, err := ep.buildDirectHTTPRequest(context.Background(), req, stdModel, jb.Bytes(), true)
		require.NoError(t, err)
		assert.Equal(t, "https://aiplatform.googleapis.com/v1/projects/proj-1/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict", httpReq.URL.String())
		assert.Equal(t, "prompt-caching-2024-07-31", httpReq.Header.Get("Anthropic-Beta"))
		assert.Equal(t, "text/event-stream", httpReq.Header.Get("Accept"))
	})
}
