package mistral

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestMistralEndpointValidation(t *testing.T) {
	t.Run("default base URL and metadata", func(t *testing.T) {
		ep, err := NewEndpoint("eu-west", "", "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		assert.Equal(t, defaultBaseURL, ep.baseUrl.String())
		assert.Equal(t, "mistral", ep.Provider())
		assert.Equal(t, "eu-west", ep.Region())
	})

	t.Run("invalid URL and non-http scheme rejected", func(t *testing.T) {
		_, err := NewEndpoint("mistral", "://bad", "mistral-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid endpoint")

		_, err = NewEndpoint("mistral", "ftp://api.mistral.ai/v1", "mistral-key")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "must use http or https scheme")
	})
}

func TestMistralChatStreamEmbedPingAndErrors(t *testing.T) {
	statusCode := http.StatusOK
	bodyOverride := ""
	var lastEmbedReq mistralEmbeddingRequest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer mistral-key", r.Header.Get("Authorization"))

		if statusCode != http.StatusOK {
			w.WriteHeader(statusCode)
			_, _ = w.Write([]byte(bodyOverride))
			return
		}
		if bodyOverride != "" {
			_, _ = w.Write([]byte(bodyOverride))
			return
		}

		switch r.URL.Path {
		case "/chat/completions":
			var req openai.ChatCompletionRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			if req.Stream != nil && *req.Stream {
				assert.Equal(t, "text/event-stream", r.Header.Get("Accept"))
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"bonjour\"}}]}\n\n" +
						"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call_mis\",\"type\":\"function\",\"function\":{\"name\":\"calc\",\"arguments\":\"{\\\"x\\\":1}\"}}]}}]}\n\n" +
						"data: {\"id\":\"mis-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"mistral-large-4-0\",\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":4,\"total_tokens\":9}}\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			reply := "pong"
			if req.Model == "mistral-large-4-0" {
				assert.NotNil(t, req.Stream)
				assert.False(t, *req.Stream)
				reply = "salut mistral"
			} else {
				assert.Equal(t, "mistral-small-2603", req.Model)
			}
			_ = json.NewEncoder(w).Encode(openai.ChatCompletionResponse{
				Id:     "mis-chat-1",
				Object: "chat.completion",
				Model:  req.Model,
				Choices: []openai.Choice{
					{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &reply}}, FinishReason: "stop"},
				},
			})
		case "/embeddings":
			lastEmbedReq = mistralEmbeddingRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&lastEmbedReq))
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  lastEmbedReq.Model,
				Data:   []openai.EmbeddingObject{{Object: "embedding", Embedding: []float32{0.5, 0.6}, Index: 0}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	ep, err := NewEndpoint("mistral", server.URL, "mistral-key")
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	hi := "salut"
	chatReq := &openai.ChatCompletionRequest{
		Model:    "mistral-large-4-0",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: &hi}}},
	}

	t.Run("chat completion happy path and errors", func(t *testing.T) {
		_, err := ep.GenerateChatCompletion(context.Background(), nil)
		require.Error(t, err)

		resp, err := ep.GenerateChatCompletion(context.Background(), chatReq)
		require.NoError(t, err)
		assert.Equal(t, "salut mistral", *resp.Choices[0].Message.Content.String)

		statusCode = http.StatusTooManyRequests
		bodyOverride = `{"message":"rate limited"}`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "quota")

		statusCode = http.StatusOK
		bodyOverride = `{invalid-json`
		_, err = ep.GenerateChatCompletion(context.Background(), chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateChatCompletion(ctx, chatReq)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("chat stream happy path and errors", func(t *testing.T) {
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), nil)
		for range respCh {
		}
		require.Error(t, <-errCh)

		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		var sb strings.Builder
		var sawToolCall bool
		var totalTokens int32
		for c := range respCh {
			if len(c.Choices) > 0 {
				if c.Choices[0].Delta.Content != nil {
					sb.WriteString(*c.Choices[0].Delta.Content)
				}
				if len(c.Choices[0].Delta.ToolCalls) > 0 {
					sawToolCall = true
				}
			}
			if c.Usage != nil {
				totalTokens = c.Usage.TotalTokens
			}
		}
		assert.NoError(t, <-errCh)
		assert.Equal(t, "bonjour", sb.String())
		assert.True(t, sawToolCall)
		assert.Equal(t, int32(9), totalTokens)

		statusCode = http.StatusInternalServerError
		bodyOverride = `{"message":"internal error"}`
		respCh, errCh = ep.GenerateChatCompletionStream(context.Background(), chatReq)
		for range respCh {
		}
		err := <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		statusCode = http.StatusOK
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		respCh, errCh = ep.GenerateChatCompletionStream(ctx, chatReq)
		for range respCh {
		}
		err = <-errCh
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("embeddings happy path, encoding format, and errors", func(t *testing.T) {
		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		enc := "float"
		emb, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "mistral-embed",
			Input:          []string{"test"},
			EncodingFormat: &enc,
		})
		require.NoError(t, err)
		require.Len(t, emb.Data, 1)
		assert.Equal(t, "float", lastEmbedReq.Encoding)

		statusCode = http.StatusBadRequest
		bodyOverride = `{"message":"invalid input"}`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "400")

		statusCode = http.StatusOK
		bodyOverride = `{bad-json`
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode response")
		bodyOverride = ""

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Model: "mistral-embed", Input: []string{"test"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to send request")
	})

	t.Run("ping success, failure, and cancelled context", func(t *testing.T) {
		lat, err := ep.Ping(context.Background())
		require.NoError(t, err)
		assert.GreaterOrEqual(t, lat, int64(0))

		statusCode = http.StatusUnauthorized
		bodyOverride = `{"message":"unauthorized"}`
		_, err = ep.Ping(context.Background())
		statusCode = http.StatusOK
		bodyOverride = ""
		require.Error(t, err)
		assert.Contains(t, err.Error(), "401")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.Ping(ctx)
		require.Error(t, err)
	})

	t.Run("unsupported capabilities return explicit errors", func(t *testing.T) {
		_, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not supported")

		_, err = ep.TranslateAudio(context.Background(), &openai.AudioTranslationRequest{})
		require.Error(t, err)

		_, err = ep.GenerateSpeech(context.Background(), &openai.TextToSpeechRequest{})
		require.Error(t, err)

		_, err = ep.CreateFineTuningJob(context.Background(), &openai.FineTuningJobRequest{})
		require.Error(t, err)

		_, err = ep.GetFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)

		_, err = ep.ListFineTuningJobs(context.Background(), nil, nil)
		require.Error(t, err)

		_, err = ep.CancelFineTuningJob(context.Background(), "job-1")
		require.Error(t, err)
	})
}

func TestMistralSanitizationToolIDsMagistralModerationAudioAndEmbeddings(t *testing.T) {
	validMistralID := regexp.MustCompile(`^[a-zA-Z0-9]{9}$`)

	t.Run("wire sanitization strips extra_forbidden fields and remaps tool_call_ids deterministically", func(t *testing.T) {
		var seenWire map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seenWire = nil
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenWire))
			msgs := seenWire["messages"].([]any)
			assistantTC := msgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
			mappedID := assistantTC["id"].(string)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"mis-mag-1",
				"object":"chat.completion",
				"model":"magistral-medium-2506",
				"choices":[{
					"index":0,
					"message":{
						"role":"assistant",
						"content":[
							{"type":"thinking","thinking":[{"type":"text","text":"step A"},{"type":"text","text":" + step B"}]},
							{"type":"text","text":"final answer"}
						],
						"tool_calls":[{"id":"` + mappedID + `","type":"function","function":{"name":"echo","arguments":"{}"}}]
					},
					"finish_reason":"tool_calls"
				}]
			}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		hi := "hi"
		maxComp := int32(512)
		incUsage := true
		tier := "default"
		store := true
		user := "u1"
		cacheKey := "ck1"
		cacheRet := "24h"
		safetyID := "sid1"
		verb := "low"
		topK := float32(40)
		ctxSize := "high"
		origCallID := "call_openai_long_id_12345"
		validID := "Ab12Cd34E"
		toolRes := `{"ok":true}`

		req := &openai.ChatCompletionRequest{
			Model:                "magistral-medium-2506",
			MaxCompletionTokens:  &maxComp,
			StreamOptions:        &openai.StreamOptions{IncludeUsage: &incUsage},
			Thinking:             &openai.ThinkingConfig{Type: "enabled"},
			CacheControl:         &openai.CacheControl{Type: "ephemeral"},
			WebSearchOptions:     &openai.WebSearchOptions{SearchContextSize: &ctxSize},
			ServiceTier:          &tier,
			Store:                &store,
			LogitBias:            map[string]float32{"1": 1.0},
			User:                 &user,
			PromptCacheKey:       &cacheKey,
			PromptCacheRetention: &cacheRet,
			SafetyIdentifier:     &safetyID,
			Verbosity:            &verb,
			TopK:                 &topK,
			ResponseModalities:   []string{"TEXT"},
			SafetySettings:       []openai.SafetySetting{{Category: "HARM", Threshold: "BLOCK_NONE"}},
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: &hi}},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: origCallID, Type: "function", Function: &openai.FunctionCall{Name: "search", Arguments: `{}`}},
						{Id: validID, Type: "function", Function: &openai.FunctionCall{Name: "keep", Arguments: `{}`}},
					},
				},
				{Role: "tool", ToolCallId: &origCallID, Content: &openai.MessageContent{String: &toolRes}},
				{Role: "tool", ToolCallId: &validID, Content: &openai.MessageContent{String: &toolRes}},
			},
		}

		resp, err := ep.GenerateChatCompletion(context.Background(), req)
		require.NoError(t, err)

		// Verify wire translation & stripping.
		assert.Equal(t, float64(512), seenWire["max_tokens"])
		for _, forbidden := range []string{
			"max_completion_tokens", "stream_options", "thinking", "cache_control",
			"web_search_options", "service_tier", "store", "logit_bias", "user",
			"prompt_cache_key", "prompt_cache_retention", "safety_identifier",
			"verbosity", "top_k", "response_modalities", "safety_settings",
		} {
			assert.NotContains(t, seenWire, forbidden, "must strip %s", forbidden)
		}

		// Verify deterministic 9-alphanumeric tool_call_id remapping across assistant & tool messages.
		msgs := seenWire["messages"].([]any)
		tcs := msgs[1].(map[string]any)["tool_calls"].([]any)
		mapped1 := tcs[0].(map[string]any)["id"].(string)
		kept2 := tcs[1].(map[string]any)["id"].(string)
		tool1ID := msgs[2].(map[string]any)["tool_call_id"].(string)
		tool2ID := msgs[3].(map[string]any)["tool_call_id"].(string)

		assert.True(t, validMistralID.MatchString(mapped1), "remapped ID %q must match ^[a-zA-Z0-9]{9}$", mapped1)
		assert.Equal(t, mapped1, tool1ID, "assistant tool_call.id and tool.tool_call_id must remap identically")
		assert.Equal(t, validID, kept2, "already valid 9-alnum ID must be preserved")
		assert.Equal(t, validID, tool2ID)
		assert.Equal(t, mapped1, remapMistralToolCallID(origCallID), "remapping must be deterministic")

		// Original request must not be mutated.
		assert.Equal(t, origCallID, req.Messages[1].ToolCalls[0].Id)
		assert.NotNil(t, req.MaxCompletionTokens)

		// Verify Magistral array content decode + reverse tool_call_id mapping.
		require.NotNil(t, resp.Choices[0].Message.ReasoningContent)
		assert.Equal(t, "step A + step B", *resp.Choices[0].Message.ReasoningContent)
		require.NotNil(t, resp.Choices[0].Message.Content)
		assert.Equal(t, "final answer", *resp.Choices[0].Message.Content.String)
		require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
		assert.Equal(t, origCallID, resp.Choices[0].Message.ToolCalls[0].Id)
	})

	t.Run("Magistral streaming decodes array delta.content into ReasoningContent and Content", func(t *testing.T) {
		origCallID := "toolu_anthropic_xyz"
		mappedID := remapMistralToolCallID(origCallID)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(
				"data: {\"id\":\"mag-s1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"magistral-small-2506\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":[{\"type\":\"thinking\",\"thinking\":[{\"type\":\"text\",\"text\":\"deep \"}]}]}}]}\n\n" +
					"data: {\"id\":\"mag-s1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"magistral-small-2506\",\"choices\":[{\"index\":0,\"delta\":{\"content\":[{\"type\":\"thinking\",\"thinking\":\"thought\"},{\"type\":\"text\",\"text\":\"answer\"}]}}]}\n\n" +
					"data: {\"id\":\"mag-s1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"magistral-small-2506\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"" + mappedID + "\",\"type\":\"function\",\"function\":{\"name\":\"f\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\n" +
					"data: [DONE]\n\n",
			))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		hi := "solve"
		respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
			Model: "magistral-small-2506",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: &hi}},
				{Role: "tool", ToolCallId: &origCallID, Content: &openai.MessageContent{String: &hi}},
			},
		})
		var reasoning, content strings.Builder
		var gotToolID string
		for ch := range respCh {
			if len(ch.Choices) > 0 {
				d := ch.Choices[0].Delta
				if d.ReasoningContent != nil {
					reasoning.WriteString(*d.ReasoningContent)
				}
				if d.Content != nil {
					content.WriteString(*d.Content)
				}
				for _, tc := range d.ToolCalls {
					if tc.Id != nil {
						gotToolID = *tc.Id
					}
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "deep thought", reasoning.String())
		assert.Equal(t, "answer", content.String())
		assert.Equal(t, origCallID, gotToolID)
	})

	t.Run("embeddings output_dimension and base64 encoding format", func(t *testing.T) {
		var seenReq mistralEmbeddingRequest
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/embeddings", r.URL.Path)
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenReq))
			_ = json.NewEncoder(w).Encode(openai.EmbeddingResponse{
				Object: "list",
				Model:  seenReq.Model,
				Data:   []openai.EmbeddingObject{{Object: "embedding", Embedding: []float32{0.25, 0.75}, Index: 0}},
			})
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		dim := int32(256)
		enc := "base64"
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model:          "codestral-embed",
			Input:          []string{"func main() {}"},
			Dimensions:     &dim,
			EncodingFormat: &enc,
		})
		require.NoError(t, err)
		require.NotNil(t, seenReq.OutputDimension)
		assert.Equal(t, int32(256), *seenReq.OutputDimension)
		assert.Equal(t, "base64", resp.Data[0].EncodingFormat)
		assert.NotEmpty(t, resp.Data[0].RawBase64)
	})

	t.Run("ModerateContent maps Mistral safety categories and errors", func(t *testing.T) {
		var seenReq mistralModerationRequest
		status := http.StatusOK
		bodyOverride := ""
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/moderations", r.URL.Path)
			assert.Equal(t, "Bearer mistral-key", r.Header.Get("Authorization"))
			seenReq = mistralModerationRequest{}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&seenReq))
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"mod error"}`))
				return
			}
			if bodyOverride != "" {
				_, _ = w.Write([]byte(bodyOverride))
				return
			}
			_, _ = w.Write([]byte(`{
				"id":"mod-1",
				"model":"mistral-moderation-2603",
				"results":[{
					"categories":{
						"sexual":false,
						"hate_and_discrimination":true,
						"violence_and_threats":true,
						"dangerous_and_criminal_content":true,
						"selfharm":false
					},
					"category_scores":{
						"sexual":0.01,
						"hate_and_discrimination":0.92,
						"violence_and_threats":0.88,
						"dangerous_and_criminal_content":0.75,
						"selfharm":0.02
					}
				}]
			}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		_, err = ep.ModerateContent(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{})
		require.Error(t, err)

		resp, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{
			Input: []string{"bad text"},
		})
		require.NoError(t, err)
		assert.Equal(t, defaultModerationModel, seenReq.Model)
		assert.Equal(t, "mod-1", resp.ID)
		assert.Equal(t, "mistral-moderation-2603", resp.Model)
		require.Len(t, resp.Results, 1)
		assert.True(t, resp.Results[0].Flagged)
		assert.True(t, resp.Results[0].Categories.Hate)
		assert.True(t, resp.Results[0].Categories.Violence)
		assert.True(t, resp.Results[0].Categories.Illicit)
		assert.False(t, resp.Results[0].Categories.Sexual)
		assert.InDelta(t, 0.92, resp.Results[0].CategoryScores.Hate, 1e-4)
		assert.InDelta(t, 0.88, resp.Results[0].CategoryScores.Violence, 1e-4)
		assert.InDelta(t, 0.75, resp.Results[0].CategoryScores.Illicit, 1e-4)

		// Multimodal text extraction fallback + explicit model.
		txt := "check me"
		modModel := "mistral-moderation-2603"
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{
			Model:           &modModel,
			MultiModalInput: []openai.ModerationInputPart{{Type: "text", Text: &txt}},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"check me"}, seenReq.Input)

		// Image-only multimodal input rejected cleanly.
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{
			MultiModalInput: []openai.ModerationInputPart{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png"}}},
		})
		require.Error(t, err)

		status = http.StatusBadRequest
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"x"}})
		require.Error(t, err)
		status = http.StatusOK

		bodyOverride = `{bad-json`
		_, err = ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"x"}})
		require.Error(t, err)
		bodyOverride = ""
	})

	t.Run("TranscribeAudio posts multipart to /audio/transcriptions with JSON and plain text", func(t *testing.T) {
		audioBytes := []byte("RIFF\x00\x00\x00\x00WAVE")
		var seenFields map[string]string
		var seenGran string
		status := http.StatusOK
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/audio/transcriptions", r.URL.Path)
			assert.Equal(t, "Bearer mistral-key", r.Header.Get("Authorization"))
			mr, err := r.MultipartReader()
			require.NoError(t, err)
			seenFields = map[string]string{}
			var gotAudio []byte
			for {
				p, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				d, err := io.ReadAll(p)
				require.NoError(t, err)
				switch p.FormName() {
				case "file":
					gotAudio = d
				case "timestamp_granularities[]":
					seenGran = string(d)
				default:
					seenFields[p.FormName()] = string(d)
				}
			}
			assert.True(t, bytes.Equal(audioBytes, gotAudio))
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"message":"audio fail"}`))
				return
			}
			if seenFields["response_format"] == "text" {
				w.Header().Set("Content-Type", "text/plain")
				_, _ = w.Write([]byte("bonjour voxtral"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"text":"voxtral json ok","language":"fr"}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		_, err = ep.TranscribeAudio(context.Background(), nil)
		require.Error(t, err)
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{Model: "voxtral-mini-latest"})
		require.Error(t, err)

		lang := "fr"
		prompt := "french"
		temp := float32(0.1)
		tr, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			AudioData:              audioBytes,
			Filename:               "clip.wav",
			Language:               &lang,
			Prompt:                 &prompt,
			Temperature:            &temp,
			TimestampGranularities: []string{"segment"},
		})
		require.NoError(t, err)
		assert.Equal(t, defaultAudioModel, seenFields["model"])
		assert.Equal(t, "fr", seenFields["language"])
		assert.Equal(t, "0.1", seenFields["temperature"])
		assert.Equal(t, "segment", seenGran)
		assert.Equal(t, "voxtral json ok", tr.Text)

		txtFmt := "text"
		trTxt, err := ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{
			Model:          "voxtral-mini-transcribe-2507",
			AudioData:      audioBytes,
			ResponseFormat: &txtFmt,
		})
		require.NoError(t, err)
		assert.Equal(t, "bonjour voxtral", trTxt.Text)
		assert.Equal(t, []byte("bonjour voxtral"), trTxt.RawBody)
		assert.Equal(t, "text/plain", trTxt.ContentType)

		status = http.StatusBadRequest
		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: audioBytes})
		require.Error(t, err)
	})

	t.Run("moderation all OpenAI categories, edge helpers, and reader error handling", func(t *testing.T) {
		assert.False(t, isValidMistralToolCallID("abc_def12"))
		assert.True(t, isValidMistralToolCallID("abcDEF123"))

		// extractMistralContent edge cases
		_, _, _, _, _, err := extractMistralContent(json.RawMessage(`123`))
		require.Error(t, err)
		_, _, _, _, _, err = extractMistralContent(json.RawMessage(`[{"type":"thinking","thinking":null},{"type":"text","text":"ok"}]`))
		require.NoError(t, err)

		// sseTransformReader handles no-trailing-newline EOF and underlying error
		rNoNL := newSSETransformReader(io.NopCloser(strings.NewReader("data: [DONE]")), func(line []byte) []byte { return line })
		all, err := io.ReadAll(rNoNL)
		require.NoError(t, err)
		assert.Equal(t, "data: [DONE]", string(all))
		assert.NoError(t, rNoNL.Close())

		rErr := newSSETransformReader(io.NopCloser(errReader{err: errors.New("boom")}), func(line []byte) []byte { return line })
		_, err = io.ReadAll(rErr)
		require.ErrorContains(t, err, "boom")

		// Full moderation categories + explicit flagged=false + fallback model when response omits model.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/audio/transcriptions" {
				_, _ = w.Write([]byte(`{bad-json`))
				return
			}
			_, _ = w.Write([]byte(`{
				"id":"mod-all",
				"results":[{
					"flagged":false,
					"categories":{
						"sexual":true,
						"hate":true,
						"harassment":true,
						"self-harm":true,
						"sexual/minors":true,
						"hate/threatening":true,
						"violence/graphic":true,
						"self-harm/intent":true,
						"self-harm/instructions":true,
						"harassment/threatening":true,
						"violence":true,
						"illicit":true,
						"illicit/violent":true
					},
					"category_scores":{
						"sexual":0.1,
						"hate":0.2,
						"harassment":0.3,
						"self-harm":0.4,
						"sexual/minors":0.5,
						"hate/threatening":0.6,
						"violence/graphic":0.7,
						"self-harm/intent":0.8,
						"self-harm/instructions":0.9,
						"harassment/threatening":0.11,
						"violence":0.22,
						"illicit":0.33,
						"illicit/violent":0.44
					}
				}]
			}`))
		}))
		defer srv.Close()

		ep, err := NewEndpoint("mistral", srv.URL, "mistral-key")
		require.NoError(t, err)
		defer func() { _ = ep.Shutdown() }()

		modResp, err := ep.ModerateContent(context.Background(), &openai.ModerationRequest{Input: []string{"test"}})
		require.NoError(t, err)
		assert.Equal(t, defaultModerationModel, modResp.Model)
		require.Len(t, modResp.Results, 1)
		res := modResp.Results[0]
		assert.False(t, res.Flagged)
		assert.True(t, res.Categories.Sexual)
		assert.True(t, res.Categories.Hate)
		assert.True(t, res.Categories.Harassment)
		assert.True(t, res.Categories.SelfHarm)
		assert.True(t, res.Categories.SexualMinors)
		assert.True(t, res.Categories.HateThreatening)
		assert.True(t, res.Categories.ViolenceGraphic)
		assert.True(t, res.Categories.SelfHarmIntent)
		assert.True(t, res.Categories.SelfHarmInstructions)
		assert.True(t, res.Categories.HarassmentThreatening)
		assert.True(t, res.Categories.Violence)
		assert.True(t, res.Categories.Illicit)
		assert.True(t, res.Categories.IllicitViolent)
		assert.InDelta(t, 0.44, res.CategoryScores.IllicitViolent, 1e-4)

		_, err = ep.TranscribeAudio(context.Background(), &openai.AudioTranscriptionRequest{AudioData: []byte("wav")})
		require.ErrorContains(t, err, "failed to decode response")

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{Input: []string{"x"}})
		require.Error(t, err)
		_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{AudioData: []byte("wav")})
		require.Error(t, err)
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
