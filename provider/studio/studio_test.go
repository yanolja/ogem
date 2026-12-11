package studio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/internal/gemini"
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const (
	defaultEmbeddingModel = gemini.DefaultEmbeddingModel
	maxSchemaDepth        = gemini.MaxSchemaDepth
	maxSchemaNodes        = gemini.MaxSchemaNodes
)

var (
	toGeminiJSONSchema         = gemini.ToGeminiJSONSchema
	toGeminiConfig             = gemini.ToGeminiConfig
	toGeminiSystemInstruction  = gemini.ToGeminiSystemInstruction
	toGeminiToolConfig         = gemini.ToGeminiToolConfig
	toGeminiAllowedToolsConfig = gemini.ToGeminiAllowedToolsConfig
	toOpenAiResponse           = gemini.ToOpenAIResponse
	toOpenAiMessage            = gemini.ToOpenAIMessage
	toOpenAiFinishReason       = gemini.ToOpenAIFinishReason
	toOpenAIEmbeddingUsage     = gemini.ToOpenAIEmbeddingUsage
	mapSizeToAspectRatio       = gemini.MapSizeToAspectRatio
	mapImageSizeHint           = gemini.MapImageSizeHint
	isGeminiFileURI            = gemini.IsGeminiFileURI
	wrapGenAIError             = gemini.WrapGenAIError
	applyGeminiThinkingConfig  = gemini.ApplyGeminiThinkingConfig
	usesGeminiThinkingLevel    = gemini.UsesGeminiThinkingLevel
	clampIntToInt32            = gemini.ClampIntToInt32
	clampInt64ToInt32          = gemini.ClampInt64ToInt32
	decodeBoundedBase64        = gemini.DecodeBoundedBase64
	parseInlineDataURI         = gemini.ParseInlineDataURI
	parseToolResponsePayload   = gemini.ParseToolResponsePayload
	processDocumentPart        = gemini.ProcessDocumentPart
	processFilePart            = gemini.ProcessFilePart
	processInputAudioPart      = gemini.ProcessInputAudioPart
	formatCodeExecutionResult  = gemini.FormatCodeExecutionResult
	formatExecutableCode       = gemini.FormatExecutableCode
	inlineDataToDataURI        = gemini.InlineDataToDataURI
)

func (ep *Endpoint) toGeminiMessages(ctx context.Context, msgs []openai.Message) ([]*genai.Content, *genai.Content, error) {
	return ep.geminiCore().ToGeminiMessages(ctx, msgs)
}

func (ep *Endpoint) toGeminiParts(ctx context.Context, msg openai.Message, toolMap map[string]string) ([]*genai.Part, error) {
	return ep.geminiCore().ToGeminiParts(ctx, msg, toolMap)
}

func (ep *Endpoint) buildContents(ctx context.Context, msgs []openai.Message) ([]*genai.Content, error) {
	return ep.geminiCore().BuildContents(ctx, msgs)
}

func (ep *Endpoint) processImageURL(ctx context.Context, imageURL *openai.ImageURL) (*genai.Part, error) {
	return ep.geminiCore().ProcessImageURL(ctx, imageURL)
}

func (ep *Endpoint) getModels() (gemini.Models, error) {
	return ep.geminiCore().GetModels()
}

func TestToGeminiJSONSchema(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		validate func(*testing.T, map[string]any)
	}{
		{
			name: "Simple object schema",
			input: `{
				"type": "object",
				"properties": {
					"name": {"type": "string"},
					"age": {"type": "integer", "minimum": 0}
				},
				"required": ["name"],
				"additionalProperties": false
			}`,
			validate: func(t *testing.T, got map[string]any) {
				assert.Equal(t, "object", got["type"])
				assert.Equal(t, false, got["additionalProperties"])
				props := got["properties"].(map[string]any)
				age := props["age"].(map[string]any)
				assert.Equal(t, float64(0), age["minimum"])
			},
		},
		{
			name: "Complex JSON Schema preserves anyOf, oneOf, nullable union types, and $defs/$ref",
			input: `{
				"type": "object",
				"properties": {
					"value": {
						"anyOf": [
							{"type": "string"},
							{"type": "integer", "minimum": 1, "maximum": 100}
						]
					},
					"nullableField": {"type": ["string", "null"]},
					"choice": {
						"oneOf": [
							{"$ref": "#/$defs/A"},
							{"$ref": "#/$defs/B"}
						]
					}
				},
				"$defs": {
					"A": {"type": "object", "properties": {"a": {"type": "string"}}},
					"B": {"type": "object", "properties": {"b": {"type": "boolean"}}}
				}
			}`,
			validate: func(t *testing.T, got map[string]any) {
				props := got["properties"].(map[string]any)
				val := props["value"].(map[string]any)
				assert.Len(t, val["anyOf"], 2)
				nf := props["nullableField"].(map[string]any)
				assert.Equal(t, []any{"string", "null"}, nf["type"])
				choice := props["choice"].(map[string]any)
				assert.Len(t, choice["oneOf"], 2)
				assert.NotNil(t, got["$defs"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var schema orderedmap.Map
			require.NoError(t, json.Unmarshal([]byte(tt.input), &schema))
			got, err := toGeminiJSONSchema(&schema)
			require.NoError(t, err)
			tt.validate(t, got)
		})
	}
}

func TestToGeminiJSONSchema_NilInput(t *testing.T) {
	result, err := toGeminiJSONSchema(nil)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

type mockStudioModels struct {
	genFunc    func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	streamFunc func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	embedFunc  func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	imageFunc  func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error)
}

func (m *mockStudioModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.genFunc(ctx, model, contents, config)
}

func (m *mockStudioModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return m.streamFunc(ctx, model, contents, config)
}

func (m *mockStudioModels) EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	return m.embedFunc(ctx, model, contents, config)
}

func (m *mockStudioModels) GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
	return m.imageFunc(ctx, model, prompt, config)
}

func TestStudioPanicGuardsAndNilSafety(t *testing.T) {
	ep := &Endpoint{}

	t.Run("system-only messages do not panic with lastIndex -1", func(t *testing.T) {
		_, _, err := ep.toGeminiMessages(context.Background(), []openai.Message{
			{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("Be concise")}},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-system")
	})

	t.Run("nil fields in tool and function messages fail cleanly", func(t *testing.T) {
		_, _, err := ep.toGeminiMessages(context.Background(), []openai.Message{
			{Role: "tool", Content: nil, ToolCallId: nil},
		})
		require.Error(t, err)

		_, _, err = ep.toGeminiMessages(context.Background(), []openai.Message{
			{Role: "tool", Content: &openai.MessageContent{String: utils.ToPtr(`{"ok":true}`)}, ToolCallId: nil},
		})
		require.Error(t, err)

		_, _, err = ep.toGeminiMessages(context.Background(), []openai.Message{
			{Role: "function", Content: &openai.MessageContent{String: utils.ToPtr(`{"ok":true}`)}, Name: nil},
		})
		require.Error(t, err)
	})

	t.Run("system instruction with nil content or multipart does not panic", func(t *testing.T) {
		sys := toGeminiSystemInstruction(&openai.ChatCompletionRequest{
			Messages: []openai.Message{
				{Role: "system", Content: nil},
				{Role: "system", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: utils.ToPtr("Part sys")}}}},
			},
		})
		require.NotNil(t, sys)
		require.Len(t, sys.Parts, 1)
		assert.Equal(t, "Part sys", sys.Parts[0].Text)
	})

	t.Run("nil UsageMetadata in response does not panic", func(t *testing.T) {
		resp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content:      &genai.Content{Parts: []*genai.Part{{Text: "ok"}}},
				},
			},
			UsageMetadata: nil,
		})
		require.NoError(t, err)
		assert.Equal(t, "ok", *resp.Choices[0].Message.Content.String)
	})

	t.Run("image_url without imageDownloader returns clear error", func(t *testing.T) {
		_, _, err := ep.toGeminiMessages(context.Background(), []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/x.png"}},
					},
				},
			},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "image downloader is not configured")
	})
}

func TestStudioStreamThinkingUsageAndPing(t *testing.T) {
	var pingedModel string
	ep := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				pingedModel = model
				return &genai.GenerateContentResponse{
					Candidates: []*genai.Candidate{
						{
							Index:        0,
							FinishReason: genai.FinishReasonStop,
							Content:      &genai.Content{Parts: []*genai.Part{{Text: "Pong"}}},
						},
					},
					UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
						PromptTokenCount:        20,
						CachedContentTokenCount: 12,
						CandidatesTokenCount:    5,
						ThoughtsTokenCount:      3,
						TotalTokenCount:         25,
					},
				}, nil
			},
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:   0,
								Content: &genai.Content{Parts: []*genai.Part{{Text: "reasoning step", Thought: true}}},
							},
						},
					}, nil) {
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:        0,
								FinishReason: genai.FinishReasonStop,
								Content:      &genai.Content{Parts: []*genai.Part{{Text: "final answer"}}},
							},
						},
						UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
							PromptTokenCount:        40,
							CachedContentTokenCount: 25,
							CandidatesTokenCount:    10,
							ThoughtsTokenCount:      6,
							TotalTokenCount:         50,
						},
					}, nil)
				}
			},
		}),
	}

	// Real iterator streaming
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model: "gemini-4-carbon",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}},
		},
	})

	var text, thinking strings.Builder
	var finalUsage *openai.Usage
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				text.WriteString(*ch.Delta.Content)
			}
			if ch.Delta.ReasoningContent != nil {
				thinking.WriteString(*ch.Delta.ReasoningContent)
			}
		}
		if chunk.Usage != nil {
			finalUsage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "reasoning step", thinking.String())
	assert.Equal(t, "final answer", text.String())
	require.NotNil(t, finalUsage)
	require.NotNil(t, finalUsage.PromptTokensDetails)
	assert.Equal(t, int32(25), finalUsage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, finalUsage.CompletionTokensDetails)
	assert.Equal(t, int32(6), finalUsage.CompletionTokensDetails.ReasoningTokens)

	// Ping uses gemini-3.8-flash
	_, err := ep.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "gemini-3.8-flash", pingedModel)
}

func TestStudioGenerateEmbedding(t *testing.T) {
	t.Run("single input with default model and dimensions", func(t *testing.T) {
		var gotModel string
		var gotContents []*genai.Content
		var gotConfig *genai.EmbedContentConfig
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					gotModel = model
					gotContents = contents
					gotConfig = config
					return &genai.EmbedContentResponse{
						Embeddings: []*genai.ContentEmbedding{
							{Values: []float32{0.1, 0.2, 0.3}},
						},
						UsageMetadata: &genai.UsageMetadata{
							PromptTokenCount: 7,
							TotalTokenCount:  7,
						},
					}, nil
				},
			}),
		}

		dims := int32(256)
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Input:      []string{"hello world"},
			Dimensions: &dims,
		})
		require.NoError(t, err)
		assert.Equal(t, defaultEmbeddingModel, gotModel)
		require.Len(t, gotContents, 1)
		assert.Equal(t, "hello world", gotContents[0].Parts[0].Text)
		require.NotNil(t, gotConfig)
		require.NotNil(t, gotConfig.OutputDimensionality)
		assert.Equal(t, int32(256), *gotConfig.OutputDimensionality)

		assert.Equal(t, "list", resp.Object)
		assert.Equal(t, defaultEmbeddingModel, resp.Model)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, "embedding", resp.Data[0].Object)
		assert.Equal(t, int32(0), resp.Data[0].Index)
		assert.Equal(t, []float32{0.1, 0.2, 0.3}, resp.Data[0].Embedding)
		assert.Equal(t, int32(7), resp.Usage.PromptTokens)
		assert.Equal(t, int32(7), resp.Usage.TotalTokens)
	})

	t.Run("batch input with statistics usage", func(t *testing.T) {
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					require.Equal(t, "gemini-embedding-001", model)
					require.Len(t, contents, 2)
					assert.Nil(t, config)
					return &genai.EmbedContentResponse{
						Embeddings: []*genai.ContentEmbedding{
							{Values: []float32{1.0, 0.0}, Statistics: &genai.ContentEmbeddingStatistics{TokenCount: 4}},
							{Values: []float32{0.0, 1.0}, Statistics: &genai.ContentEmbeddingStatistics{TokenCount: 6}},
						},
					}, nil
				},
			}),
		}

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "gemini-embedding-001",
			Input: []string{"first sentence", "second sentence"},
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, int32(0), resp.Data[0].Index)
		assert.Equal(t, int32(1), resp.Data[1].Index)
		assert.Equal(t, []float32{0.0, 1.0}, resp.Data[1].Embedding)
		assert.Equal(t, int32(10), resp.Usage.PromptTokens)
		assert.Equal(t, int32(10), resp.Usage.TotalTokens)
	})

	t.Run("validation and error handling", func(t *testing.T) {
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return nil, errors.New("upstream embed error")
				},
			}),
		}

		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2"})
		require.ErrorContains(t, err, "embedding input is required")

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{"   "}})
		require.ErrorContains(t, err, "empty")

		badDims := int32(0)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{"ok"}, Dimensions: &badDims})
		require.ErrorContains(t, err, "dimensions must be positive")

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{"ok"}})
		require.ErrorContains(t, err, "upstream embed error")
	})

	t.Run("httptest round-trip via genai SDK", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Contains(t, r.URL.Path, "gemini-embedding-2")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"embeddings":[{"values":[0.25,0.75]}]}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)

		ep := &Endpoint{core: newCore(client, client.Models)}
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "gemini-embedding-2",
			Input: []string{"embed over http"},
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []float32{0.25, 0.75}, resp.Data[0].Embedding)
		assert.Greater(t, resp.Usage.PromptTokens, int32(0))
	})
}

func TestStudioGenerateImage(t *testing.T) {
	t.Run("imagen model maps count, aspect ratio, base64 and revised prompt", func(t *testing.T) {
		rawPNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a}
		var gotModel, gotPrompt string
		var gotConfig *genai.GenerateImagesConfig

		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
					gotModel = model
					gotPrompt = prompt
					gotConfig = config
					return &genai.GenerateImagesResponse{
						GeneratedImages: []*genai.GeneratedImage{
							{
								Image:          &genai.Image{ImageBytes: rawPNG},
								EnhancedPrompt: "A photorealistic sunset over mountains",
							},
						},
					}, nil
				},
			}),
		}

		model := "imagen-4.0-generate-001"
		n := int32(2)
		size := "1792x1024"
		respFmt := "b64_json"
		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:          &model,
			Prompt:         "sunset over mountains",
			N:              &n,
			Size:           &size,
			ResponseFormat: &respFmt,
		})
		require.NoError(t, err)
		assert.Equal(t, "imagen-4.0-generate-001", gotModel)
		assert.Equal(t, "sunset over mountains", gotPrompt)
		require.NotNil(t, gotConfig)
		assert.Equal(t, int32(2), gotConfig.NumberOfImages)
		assert.Equal(t, "16:9", gotConfig.AspectRatio)

		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].B64JSON)
		assert.Equal(t, base64.StdEncoding.EncodeToString(rawPNG), *resp.Data[0].B64JSON)
		require.NotNil(t, resp.Data[0].RevisedPrompt)
		assert.Equal(t, "A photorealistic sunset over mountains", *resp.Data[0].RevisedPrompt)
		assert.Greater(t, resp.Created, int64(0))
	})

	t.Run("gemini multimodal image model routes to GenerateContent with IMAGE modality", func(t *testing.T) {
		rawImg := []byte{0x89, 0x50, 0x4e, 0x47}
		var gotModel string
		var gotConfig *genai.GenerateContentConfig
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					gotModel = model
					gotConfig = config
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Content: &genai.Content{
									Parts: []*genai.Part{
										{InlineData: &genai.Blob{MIMEType: "image/png", Data: rawImg}},
									},
								},
							},
						},
					}, nil
				},
			}),
		}

		model := "gemini-nano-banana-2.1"
		size := "1024x1792"
		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  &model,
			Prompt: "a friendly robot",
			Size:   &size,
		})
		require.NoError(t, err)
		assert.Equal(t, "gemini-nano-banana-2.1", gotModel)
		require.NotNil(t, gotConfig)
		assert.Equal(t, []string{string(genai.ModalityImage)}, gotConfig.ResponseModalities)
		require.NotNil(t, gotConfig.ImageConfig)
		assert.Equal(t, "9:16", gotConfig.ImageConfig.AspectRatio)
		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].B64JSON)
		assert.Equal(t, base64.StdEncoding.EncodeToString(rawImg), *resp.Data[0].B64JSON)
	})

	t.Run("validation errors", func(t *testing.T) {
		ep := &Endpoint{core: newCore(nil, &mockStudioModels{})}

		_, err := ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "   "})
		require.ErrorContains(t, err, "prompt is required")

		badN := int32(0)
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "cat", N: &badN})
		require.ErrorContains(t, err, "n must be positive")

		badSize := "not-a-size"
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "cat", Size: &badSize})
		require.ErrorContains(t, err, "unsupported image size")

		badFmt := "svg"
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "cat", ResponseFormat: &badFmt})
		require.ErrorContains(t, err, "unsupported response_format")
	})
}

func TestStudioMapSizeToAspectRatio(t *testing.T) {
	cases := []struct {
		size string
		want string
	}{
		{"1024x1024", "1:1"},
		{"1792x1024", "16:9"},
		{"1024x1792", "9:16"},
		{"1536x1024", "3:2"},
		{"1024x1536", "2:3"},
		{"1024x768", "4:3"},
		{"768x1024", "3:4"},
		{"1024x1280", "4:5"},
		{"1280x1024", "5:4"},
		{"2560x1080", "21:9"},
		{"4:3", "4:3"},
		{"16:9", "16:9"},
		{"2:3", "2:3"},
		{"3:2", "3:2"},
		{"4:5", "4:5"},
		{"5:4", "5:4"},
		{"21:9", "21:9"},
		{"2K", ""},
	}
	for _, tc := range cases {
		s := tc.size
		got, err := mapSizeToAspectRatio(&s)
		require.NoError(t, err, tc.size)
		assert.Equal(t, tc.want, got, tc.size)
	}
	got, err := mapSizeToAspectRatio(nil)
	require.NoError(t, err)
	assert.Empty(t, got)
	empty := "   "
	got, err = mapSizeToAspectRatio(&empty)
	require.NoError(t, err)
	assert.Empty(t, got)
	bad := "abcx100"
	_, err = mapSizeToAspectRatio(&bad)
	require.ErrorContains(t, err, "unsupported image size")
}

var sampleStudioPNG = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

func TestStudioNewEndpointLifecycleAndUnsupportedMethods(t *testing.T) {
	ep, err := NewEndpoint("test-studio-api-key")
	require.NoError(t, err)
	require.NotNil(t, ep)
	assert.Equal(t, "studio", ep.Provider())
	assert.Equal(t, REGION, ep.Region())
	assert.NoError(t, ep.Shutdown())

	// getModels falls back to client.Models when ep.models is nil
	epClientOnly := &Endpoint{core: newCore(ep.core.Client(), nil)}
	m, err := epClientOnly.getModels()
	require.NoError(t, err)
	assert.NotNil(t, m)

	// Uninitialized endpoint fails cleanly across methods
	uninit := &Endpoint{}
	ctx := context.Background()
	_, err = uninit.Ping(ctx)
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"hi"}})
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat"})
	require.ErrorContains(t, err, "not initialized")

	// Ping error path
	epPingErr := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("ping timeout")
			},
		}),
	}
	_, err = epPingErr.Ping(ctx)
	require.ErrorContains(t, err, "ping timeout")

	// Unsupported methods
	_, err = ep.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ModerateContent(ctx, &openai.ModerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.GetFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.ListFineTuningJobs(ctx, nil, nil)
	assert.ErrorContains(t, err, "not supported")
	_, err = ep.CancelFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
}

func TestStudioChatCompletionMultimodalToolsAndHTTPTest(t *testing.T) {
	ctx := context.Background()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/img.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(sampleStudioPNG)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer imgSrv.Close()

	t.Run("full chat completion with multimodal image, tool calls, tool/function responses, refusal, thinking", func(t *testing.T) {
		var gotContents []*genai.Content
		var gotConfig *genai.GenerateContentConfig
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					gotContents = contents
					gotConfig = config
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:        0,
								FinishReason: genai.FinishReasonStop,
								Content: &genai.Content{
									Parts: []*genai.Part{
										nil,
										{Text: "pondering", Thought: true},
										{Text: "calling tool"},
										{FunctionCall: &genai.FunctionCall{Name: "get_weather", Args: map[string]any{"city": "Seoul"}}},
									},
								},
							},
						},
						UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
							PromptTokenCount:        18,
							CachedContentTokenCount: 6,
							CandidatesTokenCount:    9,
							ThoughtsTokenCount:      4,
							TotalTokenCount:         27,
						},
					}, nil
				},
			}),
		}
		ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
			Scheme:  image.SchemeHTTPAndHTTPS,
			Network: image.NetworkAllowPrivate,
		}))

		budget := int32(2048)
		paramsSchema := orderedmap.New()
		paramsSchema.Set("type", "object")
		resp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:               "gemini-4-carbon",
			MaxCompletionTokens: utils.ToPtr(int32(512)),
			CandidateCount:      utils.ToPtr(int32(1)),
			Temperature:         utils.ToPtr(float32(0.3)),
			TopP:                utils.ToPtr(float32(0.9)),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			ResponseFormat:      &openai.ResponseFormat{Type: "json_object"},
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "get_weather", Description: utils.ToPtr("Weather"), Parameters: paramsSchema}},
				{Type: "function", Function: openai.FunctionTool{Name: "no_desc"}},
			},
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "get_weather"}}},
			Messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: utils.ToPtr("sys instruction")}},
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "text", Text: utils.ToPtr("check image")},
							{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/img.png"}},
						},
					},
				},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: "tc-1", Type: "function", Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`}},
					},
				},
				{Role: "tool", ToolCallId: utils.ToPtr("tc-1"), Content: &openai.MessageContent{String: utils.ToPtr(`{"temp":21}`)}},
				{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "legacy_fn", Arguments: `{"a":1}`}},
				{Role: "function", Name: utils.ToPtr("legacy_fn"), Content: &openai.MessageContent{String: utils.ToPtr(`{"b":2}`)}},
				{Role: "assistant", Refusal: utils.ToPtr("sorry")},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, gotConfig)
		require.NotNil(t, gotConfig.SystemInstruction)
		assert.Equal(t, int32(512), gotConfig.MaxOutputTokens)
		assert.Equal(t, int32(1), gotConfig.CandidateCount)
		assert.Equal(t, "application/json", gotConfig.ResponseMIMEType)
		require.NotNil(t, gotConfig.ThinkingConfig)
		assert.True(t, gotConfig.ThinkingConfig.IncludeThoughts)
		assert.Equal(t, int32(2048), *gotConfig.ThinkingConfig.ThinkingBudget)
		require.NotNil(t, gotConfig.ToolConfig)
		assert.Equal(t, []string{"get_weather"}, gotConfig.ToolConfig.FunctionCallingConfig.AllowedFunctionNames)
		assert.Len(t, gotContents, 6)

		assert.Equal(t, "tool_calls", resp.Choices[0].FinishReason)
		assert.Equal(t, "calling tool", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "pondering", *resp.Choices[0].Message.ReasoningContent)
		require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
		assert.Equal(t, "get_weather", resp.Choices[0].Message.ToolCalls[0].Function.Name)
	})

	t.Run("GenerateChatCompletion errors and httptest round-trip", func(t *testing.T) {
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, errors.New("studio upstream error")
				},
			}),
		}

		_, err := ep.GenerateChatCompletion(ctx, nil)
		require.ErrorContains(t, err, "request is required")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:          "gemini-3.8-flash",
			CandidateCount: utils.ToPtr(int32(9)),
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "unsupported candidate count")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{},
		})
		require.ErrorContains(t, err, "non-system")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "studio upstream error")

		// Nil response conversion error
		epNilResp := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, nil
				},
			}),
		}
		_, err = epNilResp.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.ErrorContains(t, err, "nil Gemini response")

		// Real genai SDK HTTP wire round-trip
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"studio wire ok"}]}}],
				"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}
			}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)
		epWire := &Endpoint{core: newCore(client, client.Models)}
		wireResp, err := epWire.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "studio wire ok", *wireResp.Choices[0].Message.Content.String)
	})
}

func TestStudioConfigToolsFunctionsSchemaAndPartsErrors(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{}
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:  image.SchemeHTTPAndHTTPS,
		Network: image.NetworkAllowPrivate,
	}))

	// processImageURL edge cases
	_, err := ep.processImageURL(ctx, nil)
	require.ErrorContains(t, err, "image url is required")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "   "})
	require.ErrorContains(t, err, "image url is required")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:application/x-executable;base64,aGk="})
	require.ErrorContains(t, err, "failed to process image")

	// toGeminiParts: non-object tool/function outputs wrap as {"output": ...}, error branches remain fail-closed
	plainToolParts, err := ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: utils.ToPtr("t1"), Content: &openai.MessageContent{String: utils.ToPtr("not-json")}}, map[string]string{"t1": "fn"})
	require.NoError(t, err)
	require.Len(t, plainToolParts, 1)
	assert.Equal(t, map[string]any{"output": "not-json"}, plainToolParts[0].FunctionResponse.Response)
	assert.Equal(t, "t1", plainToolParts[0].FunctionResponse.ID)

	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: utils.ToPtr("missing"), Content: &openai.MessageContent{String: utils.ToPtr(`{"a":1}`)}}, map[string]string{})
	require.ErrorContains(t, err, "not found")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function"}, nil)
	require.ErrorContains(t, err, "string content")
	plainFnParts, err := ep.toGeminiParts(ctx, openai.Message{Role: "function", Name: utils.ToPtr("fn"), Content: &openai.MessageContent{String: utils.ToPtr("not-json")}}, nil)
	require.NoError(t, err)
	require.Len(t, plainFnParts, 1)
	assert.Equal(t, map[string]any{"output": "not-json"}, plainFnParts[0].FunctionResponse.Response)
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "audio"}}}}, nil)
	require.ErrorContains(t, err, "unsupported content part type")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "f", Arguments: "{bad"}}, nil)
	require.Error(t, err)
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "bad"}}}, nil)
	require.ErrorContains(t, err, "unsupported tool call type")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: nil}}}, nil)
	require.ErrorContains(t, err, "missing function definition")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "assistant", ToolCalls: []openai.ToolCall{{Id: "1", Type: "function", Function: &openai.FunctionCall{Name: "f", Arguments: "{bad"}}}}, nil)
	require.Error(t, err)
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user"}, nil)
	require.ErrorContains(t, err, "message must have content")

	// applyGeminiThinkingConfig: disabled + low/medium/high/unknown
	cfgDis := &genai.GenerateContentConfig{}
	applyGeminiThinkingConfig(cfgDis, &openai.ChatCompletionRequest{Thinking: &openai.ThinkingConfig{Type: "disabled"}})
	require.NotNil(t, cfgDis.ThinkingConfig)
	assert.False(t, cfgDis.ThinkingConfig.IncludeThoughts)
	assert.Equal(t, int32(0), *cfgDis.ThinkingConfig.ThinkingBudget)

	for eff, want := range map[string]int32{"minimal": 512, "low": 1024, "medium": 8192, "high": 24576, "xhigh": 32768} {
		e := eff
		c := &genai.GenerateContentConfig{}
		applyGeminiThinkingConfig(c, &openai.ChatCompletionRequest{ReasoningEffort: &e})
		require.NotNil(t, c.ThinkingConfig)
		assert.Equal(t, want, *c.ThinkingConfig.ThinkingBudget)
	}
	unknown := "turbo"
	cUnk := &genai.GenerateContentConfig{}
	applyGeminiThinkingConfig(cUnk, &openai.ChatCompletionRequest{ReasoningEffort: &unknown})
	assert.Nil(t, cUnk.ThinkingConfig)

	// setToolsAndFunctions: mutual exclusion, legacy functions + function_call variants, tools + tool_choice variants
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Functions: []openai.LegacyFunction{{Name: "f"}},
		Tools:     []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "t"}}},
	})
	require.ErrorContains(t, err, "mutually exclusive")

	deepSchema := orderedmap.New()
	deepSchema.Set("type", "string")
	curDeep := deepSchema
	for i := 0; i <= maxSchemaDepth; i++ {
		wrap := orderedmap.New()
		wrap.Set("type", "array")
		wrap.Set("items", curDeep)
		curDeep = wrap
	}
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Functions: []openai.LegacyFunction{{Name: "f", Parameters: curDeep}},
	})
	require.ErrorContains(t, err, "nesting depth")

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Tools: []openai.Tool{{Type: "retrieval"}},
	})
	require.ErrorContains(t, err, "unsupported tool type")

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Tools: []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "t", Parameters: curDeep}}},
	})
	require.ErrorContains(t, err, "nesting depth")

	// Legacy functions + all function_call modes
	for _, mode := range []string{"auto", "any", "none", "validated"} {
		m := mode
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Functions: []openai.LegacyFunction{
				{Name: "f1", Description: utils.ToPtr("desc")},
				{Name: "f2"},
			},
			FunctionCall: &openai.LegacyFunctionChoice{Value: &m},
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.ToolConfig)
	}
	cfgFnObj, err := toGeminiConfig(&openai.ChatCompletionRequest{
		Functions:    []openai.LegacyFunction{{Name: "f1"}},
		FunctionCall: &openai.LegacyFunctionChoice{Function: &openai.Function{Name: "f1"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"f1"}, cfgFnObj.ToolConfig.FunctionCallingConfig.AllowedFunctionNames)

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Functions:    []openai.LegacyFunction{{Name: "f1"}},
		FunctionCall: &openai.LegacyFunctionChoice{},
	})
	require.ErrorContains(t, err, "function_call field")

	// Tools + all tool_choice modes
	for _, val := range []openai.ToolChoiceValue{openai.ToolChoiceAuto, openai.ToolChoiceRequired, openai.ToolChoiceNone, openai.ToolChoiceValue("validated")} {
		v := val
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Tools:      []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "t1"}}},
			ToolChoice: &openai.ToolChoice{Value: &v},
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.ToolConfig)
	}
	_, err = toGeminiToolConfig(&openai.ToolChoice{})
	require.ErrorContains(t, err, "tool field")
	_, err = toGeminiToolConfig(&openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "bad", Function: &openai.Function{Name: "t"}}})
	require.ErrorContains(t, err, "unsupported tool type")
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Tools:      []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "t1"}}},
		ToolChoice: &openai.ToolChoice{},
	})
	require.Error(t, err)

	// Invalid response_format
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		ResponseFormat: &openai.ResponseFormat{Type: "xml"},
	})
	require.Error(t, err)
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		ResponseFormat: &openai.ResponseFormat{Type: "json_schema"},
	})
	require.ErrorContains(t, err, "missing json_schema")
}

func TestStudioResponseStreamingEmbeddingImageEdgeCases(t *testing.T) {
	ctx := context.Background()

	// toOpenAiResponse & toOpenAiMessage edge cases
	_, err := toOpenAiResponse(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{nil}})
	require.ErrorContains(t, err, "does not have content")

	// Multi-part text response (Parts slice instead of String) + FinishReasonMaxTokens
	respMulti, err := toOpenAiResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Index:        0,
				FinishReason: genai.FinishReasonMaxTokens,
				Content:      &genai.Content{Parts: []*genai.Part{{Text: "part1"}, {Text: "part2"}}},
			},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "length", respMulti.Choices[0].FinishReason)
	assert.Len(t, respMulti.Choices[0].Message.Content.Parts, 2)

	// Model InlineData emits data-URI image_url part; unsupported part and empty parts error
	inlineMsg, err := toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte("x")}}}}, 0)
	require.NoError(t, err)
	require.NotNil(t, inlineMsg.Content)
	require.Len(t, inlineMsg.Content.Parts, 1)
	assert.Equal(t, "image_url", inlineMsg.Content.Parts[0].Type)
	assert.Equal(t, "data:image/png;base64,eA==", inlineMsg.Content.Parts[0].ImageURL.URL)

	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "x"}}}}, 0)
	require.ErrorContains(t, err, "unsupported part type")
	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{nil}}, 0)
	require.ErrorContains(t, err, "must have content or tool calls")
	assert.Equal(t, "content_filter", toOpenAiFinishReason(genai.FinishReasonSafety))
	assert.Equal(t, "recitation", toOpenAiFinishReason(genai.FinishReasonRecitation))

	// Streaming edge cases: nil request, uninit client, config error, buildContents error, tool call chunk, usage-only chunk, stream error
	uninit := &Endpoint{}
	respCh, errCh := uninit.GenerateChatCompletionStream(ctx, nil)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "request is required")

	respCh, errCh = uninit.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "not initialized")

	epStream := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if !yield(nil, nil) {
						return
					}
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							nil,
							{
								Index: 0,
								Content: &genai.Content{
									Parts: []*genai.Part{
										nil,
										{InlineData: &genai.Blob{Data: []byte("ignored")}},
										{FunctionCall: &genai.FunctionCall{Name: "lookup", Args: map[string]any{"id": 1}}},
									},
								},
							},
						},
					}, nil) {
						return
					}
					if !yield(&genai.GenerateContentResponse{
						UsageMetadata: &genai.GenerateContentResponseUsageMetadata{PromptTokenCount: 5, CandidatesTokenCount: 2, TotalTokenCount: 7},
					}, nil) {
						return
					}
					yield(nil, errors.New("mid-stream error"))
				}
			},
		}),
	}

	// Config error in stream
	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:          "gemini-3.8-flash",
		CandidateCount: utils.ToPtr(int32(0)),
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "unsupported candidate count")

	// Empty messages error in stream
	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "non-system")

	// Full stream with tool call, usage-only chunk, and trailing error
	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("go")}}},
	})
	var sawTool, sawUsage bool
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if len(ch.Delta.ToolCalls) > 0 {
				sawTool = true
			}
		}
		if chunk.Usage != nil {
			sawUsage = true
		}
	}
	require.ErrorContains(t, <-errCh, "mid-stream error")
	assert.True(t, sawTool)
	assert.True(t, sawUsage)

	// Embedding edge cases: empty response, nil element, usage fallbacks, clamps
	epEmptyEmb := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{}, nil
			},
		}),
	}
	_, err = epEmptyEmb.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "empty embedding response")

	epNilElem := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{nil}}, nil
			},
		}),
	}
	_, err = epNilElem.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "embedding at index 0 is empty")

	// toOpenAIEmbeddingUsage fallback branches
	u1 := toOpenAIEmbeddingUsage(&genai.EmbedContentResponse{UsageMetadata: &genai.UsageMetadata{PromptTokenCount: 9}}, nil)
	assert.Equal(t, int32(9), u1.TotalTokens)
	u2 := toOpenAIEmbeddingUsage(&genai.EmbedContentResponse{UsageMetadata: &genai.UsageMetadata{TotalTokenCount: 11}}, nil)
	assert.Equal(t, int32(11), u2.PromptTokens)
	u3 := toOpenAIEmbeddingUsage(&genai.EmbedContentResponse{Metadata: &genai.EmbedContentMetadata{BillableCharacterCount: 16}}, nil)
	assert.Equal(t, int32(4), u3.TotalTokens)

	// Clamps
	assert.Equal(t, int32(math.MaxInt32), clampInt64ToInt32(int64(math.MaxInt32)+5))
	assert.Equal(t, int32(math.MinInt32), clampInt64ToInt32(int64(math.MinInt32)-5))
	assert.Equal(t, int32(math.MaxInt32), clampIntToInt32(math.MaxInt32+1))
	assert.Equal(t, int32(math.MinInt32), clampIntToInt32(math.MinInt32-1))

	// GenerateImage edge cases: GCSURI, upstream error, empty generated images, multimodal errors + n > 1
	epImgGCS := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{
					GeneratedImages: []*genai.GeneratedImage{
						nil,
						{Image: &genai.Image{}},
						{Image: &genai.Image{GCSURI: "gs://bucket/a.png"}},
					},
				}, nil
			},
		}),
	}
	imgResp, err := epImgGCS.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "gcs"})
	require.NoError(t, err)
	require.Len(t, imgResp.Data, 1)
	assert.Equal(t, "gs://bucket/a.png", *imgResp.Data[0].URL)

	epImgErr := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return nil, errors.New("imagen error")
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("multimodal error")
			},
		}),
	}
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "fail"})
	require.ErrorContains(t, err, "imagen error")

	mmModel := "gemini-nano-banana-2.1"
	n2 := int32(2)
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "fail", N: &n2})
	require.ErrorContains(t, err, "multimodal error")

	epImgEmpty := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{GeneratedImages: []*genai.GeneratedImage{{Image: &genai.Image{}}}}, nil
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{nil, {Content: &genai.Content{Parts: []*genai.Part{nil}}}}}, nil
			},
		}),
	}
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")

	epMMNil := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, nil
			},
		}),
	}
	_, err = epMMNil.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "nil"})
	require.ErrorContains(t, err, "empty image generation response")
}

func TestStudioSchemaDepthAndNodeBounds(t *testing.T) {
	t.Run("excessive node count triggers max node cap", func(t *testing.T) {
		root := orderedmap.New()
		root.Set("type", "object")
		props := orderedmap.New()
		for i := 0; i <= maxSchemaNodes; i++ {
			leaf := orderedmap.New()
			leaf.Set("type", "string")
			props.Set("p"+strings.Repeat("x", 0)+string(rune('a'+(i%26)))+json.Number(string(rune('0'+(i%10)))).String()+fmt.Sprintf("_%d", i), leaf)
		}
		root.Set("properties", props)

		_, err := toGeminiJSONSchema(root)
		require.ErrorContains(t, err, "node count exceeds maximum")
	})

	t.Run("excessive inline nesting depth triggers max depth cap", func(t *testing.T) {
		leaf := orderedmap.New()
		leaf.Set("type", "string")
		cur := leaf
		for i := 0; i <= maxSchemaDepth; i++ {
			arr := orderedmap.New()
			arr.Set("type", "array")
			arr.Set("items", cur)
			cur = arr
		}
		_, err := toGeminiJSONSchema(cur)
		require.ErrorContains(t, err, "nesting depth exceeds maximum")
	})
}

func TestStudioSafetySettingsForwarding(t *testing.T) {
	t.Run("defaults applied only when caller omits safety_settings", func(t *testing.T) {
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{Model: "gemini-4-carbon"})
		require.NoError(t, err)
		require.Len(t, cfg.SafetySettings, 4)
		for _, s := range cfg.SafetySettings {
			assert.Equal(t, genai.HarmBlockThresholdBlockNone, s.Threshold)
		}
	})

	t.Run("custom safety_settings forwarded verbatim without BLOCK_NONE override", func(t *testing.T) {
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model: "gemini-4-carbon",
			SafetySettings: []openai.SafetySetting{
				{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_LOW_AND_ABOVE"},
				{Category: "HARM_CATEGORY_DANGEROUS_CONTENT", Threshold: "BLOCK_MEDIUM_AND_ABOVE"},
			},
		})
		require.NoError(t, err)
		require.Len(t, cfg.SafetySettings, 2)
		assert.Equal(t, genai.HarmCategoryHateSpeech, cfg.SafetySettings[0].Category)
		assert.Equal(t, genai.HarmBlockThresholdBlockLowAndAbove, cfg.SafetySettings[0].Threshold)
		assert.Equal(t, genai.HarmCategoryDangerousContent, cfg.SafetySettings[1].Category)
		assert.Equal(t, genai.HarmBlockThresholdBlockMediumAndAbove, cfg.SafetySettings[1].Threshold)
	})

	t.Run("blank category or threshold rejected cleanly", func(t *testing.T) {
		_, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model:          "gemini-4-carbon",
			SafetySettings: []openai.SafetySetting{{Category: "  ", Threshold: "BLOCK_ONLY_HIGH"}},
		})
		require.ErrorContains(t, err, "category is required")

		_, err = toGeminiConfig(&openai.ChatCompletionRequest{
			Model:          "gemini-4-carbon",
			SafetySettings: []openai.SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: ""}},
		})
		require.ErrorContains(t, err, "threshold is required")
	})
}

func TestStudioThoughtSignatureRoundTrip(t *testing.T) {
	ctx := context.Background()
	toolSigRaw := []byte("tool-thought-sig-bytes")
	toolSigB64 := base64.StdEncoding.EncodeToString(toolSigRaw)
	textSigRaw := []byte("text-thought-sig-bytes")
	textSigB64 := base64.StdEncoding.EncodeToString(textSigRaw)
	thoughtSigRaw := []byte("thought-part-sig-bytes")
	thoughtSigB64 := base64.StdEncoding.EncodeToString(thoughtSigRaw)

	t.Run("sync inbound and outbound round-trip preserves thought signatures", func(t *testing.T) {
		// Inbound: Gemini response with signed FunctionCall + signed Text part
		resp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Role: "model",
						Parts: []*genai.Part{
							{Text: "internal reasoning", Thought: true},
							{Text: "final answer", ThoughtSignature: textSigRaw},
							{
								FunctionCall:     &genai.FunctionCall{Name: "get_weather", Args: map[string]any{"city": "Seoul"}},
								ThoughtSignature: toolSigRaw,
							},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		msg := resp.Choices[0].Message
		require.NotNil(t, msg.Content)
		require.Len(t, msg.Content.Parts, 1, "single text part with ThoughtSignature must stay in Parts")
		assert.Equal(t, textSigB64, msg.Content.Parts[0].ThoughtSignature)
		require.Len(t, msg.ToolCalls, 1)
		assert.Equal(t, toolSigB64, msg.ToolCalls[0].ThoughtSignature)

		// Outbound: echo assistant turn back to Gemini -> signatures decoded onto exact originating parts
		var captured []*genai.Content
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					captured = contents
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Index: 0, FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}},
						},
					}, nil
				},
			}),
		}
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model: "gemini-4-carbon",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("weather?")}},
				{
					Role: "assistant",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "thought", Text: utils.ToPtr("internal"), ThoughtSignature: thoughtSigB64},
							{Type: "text", Text: utils.ToPtr("final answer"), ThoughtSignature: textSigB64},
						},
					},
					ToolCalls: []openai.ToolCall{
						{
							Id:               "tc-1",
							Type:             "function",
							Function:         &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`},
							ThoughtSignature: toolSigB64,
						},
					},
				},
				{Role: "tool", ToolCallId: utils.ToPtr("tc-1"), Content: &openai.MessageContent{String: utils.ToPtr(`{"temp":20}`)}},
			},
		})
		require.NoError(t, err)
		require.Len(t, captured, 3)
		assistantParts := captured[1].Parts
		require.Len(t, assistantParts, 3)
		assert.True(t, assistantParts[0].Thought)
		assert.Equal(t, thoughtSigRaw, assistantParts[0].ThoughtSignature)
		assert.Equal(t, "final answer", assistantParts[1].Text)
		assert.Equal(t, textSigRaw, assistantParts[1].ThoughtSignature)
		require.NotNil(t, assistantParts[2].FunctionCall)
		assert.Equal(t, toolSigRaw, assistantParts[2].ThoughtSignature)

		// Signature-only part in sync response round-trips without error
		sigOnlyResp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Role: "model",
						Parts: []*genai.Part{
							{Text: "deep thought", Thought: true, ThoughtSignature: thoughtSigRaw},
							{ThoughtSignature: textSigRaw},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, sigOnlyResp.Choices[0].Message.Content)
		require.Len(t, sigOnlyResp.Choices[0].Message.Content.Parts, 2)
		assert.Equal(t, thoughtSigB64, sigOnlyResp.Choices[0].Message.Content.Parts[0].ThoughtSignature)
		assert.Equal(t, textSigB64, sigOnlyResp.Choices[0].Message.Content.Parts[1].ThoughtSignature)
		roundTripped, err := ep.toGeminiParts(ctx, sigOnlyResp.Choices[0].Message, nil)
		require.NoError(t, err)
		require.Len(t, roundTripped, 2)
		assert.True(t, roundTripped[0].Thought)
		assert.Equal(t, thoughtSigRaw, roundTripped[0].ThoughtSignature)
		assert.False(t, roundTripped[1].Thought)
		assert.Equal(t, textSigRaw, roundTripped[1].ThoughtSignature)

		// Invalid base64 thought_signature fails closed
		_, err = ep.toGeminiParts(ctx, openai.Message{
			Role: "assistant",
			ToolCalls: []openai.ToolCall{
				{Id: "tc-bad", Type: "function", Function: &openai.FunctionCall{Name: "f", Arguments: `{}`}, ThoughtSignature: "!!!not-base64!!!"},
			},
		}, nil)
		require.ErrorContains(t, err, "invalid base64 thought_signature")
	})

	t.Run("streaming inbound preserves thought signatures on thought, text, and tool call deltas", func(t *testing.T) {
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						if !yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{
								{
									Index: 0,
									Content: &genai.Content{
										Parts: []*genai.Part{
											{Text: "plan", Thought: true, ThoughtSignature: thoughtSigRaw},
											{Text: "hello", ThoughtSignature: textSigRaw},
											{FunctionCall: &genai.FunctionCall{Name: "lookup", Args: map[string]any{"q": "x"}}, ThoughtSignature: toolSigRaw},
										},
									},
									FinishReason: genai.FinishReasonStop,
								},
							},
						}, nil) {
							return
						}
					}
				},
			}),
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-4-carbon",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("go")}}},
		})
		var gotDeltaSigs []string
		var gotToolSig string
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.Delta.ThoughtSignature != nil {
					gotDeltaSigs = append(gotDeltaSigs, *ch.Delta.ThoughtSignature)
				}
				for _, tc := range ch.Delta.ToolCalls {
					if tc.ThoughtSignature != "" {
						gotToolSig = tc.ThoughtSignature
					}
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, []string{thoughtSigB64, textSigB64}, gotDeltaSigs)
		assert.Equal(t, toolSigB64, gotToolSig)
	})
}

func TestStudioSharedImageRequestBudgetFailsClosed(t *testing.T) {
	ctx := context.Background()
	var fetches int
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(sampleStudioPNG)
	}))
	defer imgSrv.Close()

	ep := &Endpoint{}
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 2,
		MaxTotalBytes:       int64(len(sampleStudioPNG) * 2),
	}))

	_, err := ep.buildContents(ctx, []openai.Message{
		{
			Role: "user",
			Content: &openai.MessageContent{
				Parts: []openai.Part{
					{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/1.png"}},
					{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/2.png"}},
					{Type: "image_url", ImageURL: &openai.ImageURL{URL: imgSrv.URL + "/3.png"}},
				},
			},
		},
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, image.ErrImageBudgetExceeded)
	assert.LessOrEqual(t, fetches, 2, "must stop fetching before accumulating over-budget copies")
}

func TestStudioWrapGenAIError(t *testing.T) {
	ctx := context.Background()

	t.Run("value and pointer genai.APIError wrap as HTTPStatusError preserving unwrap", func(t *testing.T) {
		assert.Nil(t, wrapGenAIError(nil))
		plainErr := errors.New("network timeout")
		assert.Equal(t, plainErr, wrapGenAIError(plainErr))

		valErr := genai.APIError{Code: 400, Status: "INVALID_ARGUMENT", Message: "invalid schema"}
		wrapped := wrapGenAIError(valErr)
		var httpErr *provider.HTTPStatusError
		require.ErrorAs(t, wrapped, &httpErr)
		assert.Equal(t, 400, httpErr.StatusCode)
		assert.Equal(t, "INVALID_ARGUMENT", httpErr.Code)
		assert.Equal(t, "invalid schema", httpErr.Message)
		assert.True(t, httpErr.IsClientError())
		assert.False(t, httpErr.IsRetryable())
		var origErr genai.APIError
		require.ErrorAs(t, wrapped, &origErr)
		assert.Equal(t, 400, origErr.Code)

		ptrErr := &genai.APIError{Code: 429, Status: "RESOURCE_EXHAUSTED", Message: "rate limited"}
		wrappedPtr := wrapGenAIError(ptrErr)
		var httpErr2 *provider.HTTPStatusError
		require.ErrorAs(t, wrappedPtr, &httpErr2)
		assert.Equal(t, 429, httpErr2.StatusCode)
		assert.True(t, httpErr2.IsRateLimit())
		_, isRL := provider.IsRateLimitError(wrappedPtr)
		assert.True(t, isRL)
	})

	t.Run("all endpoint operations wrap genai.APIError as HTTPStatusError", func(t *testing.T) {
		api400 := genai.APIError{Code: 400, Status: "INVALID_ARGUMENT", Message: "bad input"}
		api429 := &genai.APIError{Code: 429, Status: "RESOURCE_EXHAUSTED", Message: "quota hit"}
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, api400
				},
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(nil, api429)
					}
				},
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return nil, api400
				},
				imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
					return nil, api429
				},
			}),
		}

		req := &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		}
		_, err := ep.GenerateChatCompletion(ctx, req)
		var he *provider.HTTPStatusError
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 400, he.StatusCode)

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
		for range respCh {
		}
		streamErr := <-errCh
		require.ErrorAs(t, streamErr, &he)
		assert.Equal(t, 429, he.StatusCode)
		assert.True(t, he.IsRateLimit())

		_, err = ep.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"hi"}})
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 400, he.StatusCode)

		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat"})
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 429, he.StatusCode)

		mmModel := "gemini-2.5-flash-image"
		_, err = ep.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "cat"})
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 400, he.StatusCode)

		_, err = ep.Ping(ctx)
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 400, he.StatusCode)
	})

	t.Run("real genai HTTP 400 error maps to HTTPStatusError on wire", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Invalid argument","status":"INVALID_ARGUMENT"}}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)
		ep := &Endpoint{core: newCore(client, client.Models)}
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		var he *provider.HTTPStatusError
		require.ErrorAs(t, err, &he)
		assert.Equal(t, 400, he.StatusCode)
		assert.Equal(t, "INVALID_ARGUMENT", he.Code)
		assert.True(t, he.IsClientError())
	})
}

func TestStudioParallelToolResponsesNonObjectAndIDs(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{}

	messages := []openai.Message{
		{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("check both")}},
		{
			Role: "assistant",
			ToolCalls: []openai.ToolCall{
				{Id: "call_1", Type: "function", Function: &openai.FunctionCall{Name: "get_weather", Arguments: `{"city":"Seoul"}`}},
				{Id: "call_2", Type: "function", Function: &openai.FunctionCall{Name: "get_nums", Arguments: ""}},
				{Id: "call_3", Type: "function", Function: &openai.FunctionCall{Name: "get_flag", Arguments: `{}`}},
			},
		},
		{Role: "tool", ToolCallId: utils.ToPtr("call_1"), Content: &openai.MessageContent{String: utils.ToPtr("21C sunny")}},
		{Role: "tool", ToolCallId: utils.ToPtr("call_2"), Content: &openai.MessageContent{String: utils.ToPtr("[1,2,3]")}},
		{Role: "tool", ToolCallId: utils.ToPtr("call_3"), Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: utils.ToPtr("true")}}}},
	}

	contents, err := ep.buildContents(ctx, messages)
	require.NoError(t, err)
	require.Len(t, contents, 3, "consecutive tool responses must coalesce into a single user turn")
	assert.Equal(t, "model", contents[1].Role)
	require.Len(t, contents[1].Parts, 3)
	assert.Equal(t, "call_1", contents[1].Parts[0].FunctionCall.ID)
	assert.Equal(t, "call_2", contents[1].Parts[1].FunctionCall.ID)
	assert.Equal(t, map[string]any{}, contents[1].Parts[1].FunctionCall.Args)

	assert.Equal(t, genai.RoleUser, contents[2].Role)
	require.Len(t, contents[2].Parts, 3)
	assert.Equal(t, "call_1", contents[2].Parts[0].FunctionResponse.ID)
	assert.Equal(t, "get_weather", contents[2].Parts[0].FunctionResponse.Name)
	assert.Equal(t, map[string]any{"output": "21C sunny"}, contents[2].Parts[0].FunctionResponse.Response)
	assert.Equal(t, "call_2", contents[2].Parts[1].FunctionResponse.ID)
	assert.Equal(t, map[string]any{"output": []any{float64(1), float64(2), float64(3)}}, contents[2].Parts[1].FunctionResponse.Response)
	assert.Equal(t, "call_3", contents[2].Parts[2].FunctionResponse.ID)
	assert.Equal(t, map[string]any{"output": true}, contents[2].Parts[2].FunctionResponse.Response)

	// Null tool payload wraps safely instead of returning nil map
	assert.Equal(t, map[string]any{"output": nil}, parseToolResponsePayload("null"))
	assert.Equal(t, map[string]any{"output": float64(42)}, parseToolResponsePayload("42"))
	assert.Equal(t, map[string]any{"k": "v"}, parseToolResponsePayload(`{"k":"v"}`))

	// Tool message with Name fallback when not in toolMap
	namedToolParts, err := ep.toGeminiParts(ctx, openai.Message{
		Role:       "tool",
		ToolCallId: utils.ToPtr("call_ext"),
		Name:       utils.ToPtr("external_fn"),
		Content:    &openai.MessageContent{String: utils.ToPtr("ok")},
	}, map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, "external_fn", namedToolParts[0].FunctionResponse.Name)
	assert.Equal(t, "call_ext", namedToolParts[0].FunctionResponse.ID)

	// Inbound FunctionCall.ID preserved in sync
	syncResp, err := toOpenAiResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{
				Index:        0,
				FinishReason: genai.FinishReasonStop,
				Content: &genai.Content{
					Parts: []*genai.Part{
						{FunctionCall: &genai.FunctionCall{ID: "fc_native_1", Name: "search", Args: map[string]any{"q": "go"}}},
					},
				},
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, syncResp.Choices[0].Message.ToolCalls, 1)
	assert.Equal(t, "fc_native_1", syncResp.Choices[0].Message.ToolCalls[0].Id)

	// Streaming: multiple tool calls across separate chunks get unique monotonic IDs + finish_reason "tool_calls"
	epStream := &Endpoint{
		core: newCore(nil, &mockStudioModels{
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:   0,
								Content: &genai.Content{Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "search", Args: map[string]any{"q": "a"}}}}},
							},
						},
					}, nil) {
						return
					}
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:   0,
								Content: &genai.Content{Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "search", Args: map[string]any{"q": "b"}}}}},
							},
						},
					}, nil) {
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{
								Index:        0,
								Content:      &genai.Content{Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{ID: "native_id_9", Name: "search", Args: map[string]any{"q": "c"}}}}},
								FinishReason: genai.FinishReasonStop,
							},
						},
					}, nil)
				}
			},
		}),
	}

	respCh, errCh := epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("search")}}},
	})
	var gotIDs []string
	var gotFinish string
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Id != nil {
					gotIDs = append(gotIDs, *tc.Id)
				}
			}
			if ch.FinishReason != nil {
				gotFinish = *ch.FinishReason
			}
		}
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, []string{"call_search_0", "call_search_1", "native_id_9"}, gotIDs)
	assert.Equal(t, "tool_calls", gotFinish)
}

func TestStudioThinkingConfigLevelsAndIncludeThoughts(t *testing.T) {
	t.Run("ThinkingLevel sets level only and respects IncludeThoughts *bool", func(t *testing.T) {
		incFalse := false
		budget := int32(4096)
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model: "gemini-4-carbon",
			Thinking: &openai.ThinkingConfig{
				Type:            "enabled",
				ThinkingLevel:   "high",
				BudgetTokens:    &budget, // must NOT be set alongside ThinkingLevel
				IncludeThoughts: &incFalse,
			},
		})
		require.NoError(t, err)
		require.NotNil(t, cfg.ThinkingConfig)
		assert.Equal(t, genai.ThinkingLevelHigh, cfg.ThinkingConfig.ThinkingLevel)
		assert.Nil(t, cfg.ThinkingConfig.ThinkingBudget)
		assert.False(t, cfg.ThinkingConfig.IncludeThoughts)

		for raw, want := range map[string]genai.ThinkingLevel{
			"minimal": genai.ThinkingLevelMinimal,
			"low":     genai.ThinkingLevelLow,
			"medium":  genai.ThinkingLevelMedium,
			"high":    genai.ThinkingLevelHigh,
			"xhigh":   genai.ThinkingLevelXhigh,
		} {
			c := &genai.GenerateContentConfig{}
			applyGeminiThinkingConfig(c, &openai.ChatCompletionRequest{
				Model:    "gemini-4-carbon",
				Thinking: &openai.ThinkingConfig{ThinkingLevel: raw},
			})
			require.NotNil(t, c.ThinkingConfig)
			assert.Equal(t, want, c.ThinkingConfig.ThinkingLevel)
			assert.Nil(t, c.ThinkingConfig.ThinkingBudget)
			assert.True(t, c.ThinkingConfig.IncludeThoughts)
		}
	})

	t.Run("never sends ThinkingBudget 0 unless Type is disabled", func(t *testing.T) {
		zero := int32(0)
		cfg := &genai.GenerateContentConfig{}
		applyGeminiThinkingConfig(cfg, &openai.ChatCompletionRequest{
			Model: "gemini-2.5-pro",
			Thinking: &openai.ThinkingConfig{
				Type:         "enabled",
				BudgetTokens: &zero,
			},
		})
		require.NotNil(t, cfg.ThinkingConfig)
		assert.Nil(t, cfg.ThinkingConfig.ThinkingBudget)
		assert.True(t, cfg.ThinkingConfig.IncludeThoughts)

		noneEffort := "none"
		cfgNone := &genai.GenerateContentConfig{}
		applyGeminiThinkingConfig(cfgNone, &openai.ChatCompletionRequest{
			Model:           "gemini-2.5-pro",
			ReasoningEffort: &noneEffort,
		})
		require.NotNil(t, cfgNone.ThinkingConfig)
		assert.Nil(t, cfgNone.ThinkingConfig.ThinkingBudget)
		assert.False(t, cfgNone.ThinkingConfig.IncludeThoughts)
	})

	t.Run("ReasoningEffort on Gemini 3+/4+ maps to ThinkingLevel", func(t *testing.T) {
		assert.True(t, usesGeminiThinkingLevel("gemini-3.8-flash"))
		assert.True(t, usesGeminiThinkingLevel("models/gemini-4-carbon"))
		assert.True(t, usesGeminiThinkingLevel("google/gemini-3-pro"))
		assert.False(t, usesGeminiThinkingLevel("gemini-2.5-pro"))
		assert.False(t, usesGeminiThinkingLevel("gpt-5"))

		cases := map[string]struct {
			level   genai.ThinkingLevel
			include bool
		}{
			"none":    {genai.ThinkingLevelMinimal, false},
			"minimal": {genai.ThinkingLevelMinimal, true},
			"low":     {genai.ThinkingLevelLow, true},
			"medium":  {genai.ThinkingLevelMedium, true},
			"high":    {genai.ThinkingLevelHigh, true},
			"xhigh":   {genai.ThinkingLevelXhigh, true},
		}
		for effort, want := range cases {
			e := effort
			c := &genai.GenerateContentConfig{}
			applyGeminiThinkingConfig(c, &openai.ChatCompletionRequest{
				Model:           "gemini-4-carbon",
				ReasoningEffort: &e,
			})
			require.NotNil(t, c.ThinkingConfig, effort)
			assert.Equal(t, want.level, c.ThinkingConfig.ThinkingLevel, effort)
			assert.Equal(t, want.include, c.ThinkingConfig.IncludeThoughts, effort)
			assert.Nil(t, c.ThinkingConfig.ThinkingBudget, effort)
		}
	})
}

func TestStudioStructuredOutputsBuiltInToolsAndCodeExecution(t *testing.T) {
	ctx := context.Background()

	t.Run("ResponseFormat omitted when nil, ResponseJsonSchema + ParametersJsonSchema + WebSearchOptions + VALIDATED", func(t *testing.T) {
		cfgNilFmt, err := toGeminiConfig(&openai.ChatCompletionRequest{Model: "gemini-3.8-flash"})
		require.NoError(t, err)
		assert.Empty(t, cfgNilFmt.ResponseMIMEType)
		assert.Nil(t, cfgNilFmt.ResponseSchema)
		assert.Nil(t, cfgNilFmt.ResponseJsonSchema)

		cfgTextFmt, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model:          "gemini-3.8-flash",
			ResponseFormat: &openai.ResponseFormat{Type: "text"},
		})
		require.NoError(t, err)
		assert.Equal(t, "text/plain", cfgTextFmt.ResponseMIMEType)

		var respSchema orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"additionalProperties": false,
			"properties": {
				"score": {"type": "number", "minimum": 0, "maximum": 1},
				"label": {"anyOf": [{"type": "string"}, {"type": "null"}]}
			}
		}`), &respSchema))

		var toolSchema orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"properties": {"query": {"type": "string", "minLength": 1}},
			"additionalProperties": false
		}`), &toolSchema))

		strict := true
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model: "gemini-4-carbon",
			ResponseFormat: &openai.ResponseFormat{
				Type:       "json_schema",
				JsonSchema: &openai.JsonSchema{Name: "scored", Schema: &respSchema},
			},
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "lookup", Parameters: &toolSchema, Strict: &strict}},
				{Type: "code_execution"},
			},
			WebSearchOptions: &openai.WebSearchOptions{},
		})
		require.NoError(t, err)
		assert.Equal(t, "application/json", cfg.ResponseMIMEType)
		assert.Nil(t, cfg.ResponseSchema)
		rawResp, ok := cfg.ResponseJsonSchema.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, false, rawResp["additionalProperties"])

		require.Len(t, cfg.Tools, 3)
		require.Len(t, cfg.Tools[0].FunctionDeclarations, 1)
		assert.Nil(t, cfg.Tools[0].FunctionDeclarations[0].Parameters)
		rawParam, ok := cfg.Tools[0].FunctionDeclarations[0].ParametersJsonSchema.(map[string]any)
		require.True(t, ok)
		assert.Equal(t, false, rawParam["additionalProperties"])
		assert.NotNil(t, cfg.Tools[1].CodeExecution)
		assert.NotNil(t, cfg.Tools[2].GoogleSearch)

		require.NotNil(t, cfg.ToolConfig)
		assert.Equal(t, genai.FunctionCallingConfigModeValidated, cfg.ToolConfig.FunctionCallingConfig.Mode)

		// allowed_tools with auto -> VALIDATED, required -> ANY
		tcAuto, err := toGeminiToolConfig(&openai.ToolChoice{
			Struct: &openai.ToolChoiceStruct{
				Type:         "allowed_tools",
				AllowedTools: json.RawMessage(`{"mode":"auto","tools":[{"type":"function","function":{"name":"lookup"}}]}`),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, genai.FunctionCallingConfigModeValidated, tcAuto.FunctionCallingConfig.Mode)
		assert.Equal(t, []string{"lookup"}, tcAuto.FunctionCallingConfig.AllowedFunctionNames)

		tcReq, err := toGeminiToolConfig(&openai.ToolChoice{
			Struct: &openai.ToolChoiceStruct{
				Type:         "allowed_tools",
				AllowedTools: json.RawMessage(`{"mode":"required","tools":[{"name":"lookup"}]}`),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, genai.FunctionCallingConfigModeAny, tcReq.FunctionCallingConfig.Mode)
	})

	t.Run("ExecutableCode and CodeExecutionResult parts handled in sync and stream", func(t *testing.T) {
		syncResp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{
							{ExecutableCode: &genai.ExecutableCode{Language: genai.LanguagePython, Code: "print(2+2)"}},
							{CodeExecutionResult: &genai.CodeExecutionResult{Outcome: genai.OutcomeOK, Output: "4"}},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, syncResp.Choices[0].Message.Content.Parts, 2)
		assert.Contains(t, syncResp.Choices[0].Message.Content.Parts[0].GetText(), "```python\nprint(2+2)\n```")
		assert.Contains(t, syncResp.Choices[0].Message.Content.Parts[1].GetText(), "```output\n4\n```")

		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{
								{
									Index:        0,
									FinishReason: genai.FinishReasonStop,
									Content: &genai.Content{
										Parts: []*genai.Part{
											{ExecutableCode: &genai.ExecutableCode{Language: genai.LanguagePython, Code: "x = 1"}},
											{CodeExecutionResult: &genai.CodeExecutionResult{Outcome: genai.OutcomeFailed, Output: "err"}},
										},
									},
								},
							},
						}, nil)
					}
				},
			}),
		}
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("run")}}},
		})
		var out strings.Builder
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.Delta.Content != nil {
					out.WriteString(*ch.Delta.Content)
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Contains(t, out.String(), "```python\nx = 1\n```")
		assert.Contains(t, out.String(), "OUTCOME_FAILED")
	})

	t.Run("wire HTTP round-trip sends responseJsonSchema and parametersJsonSchema", func(t *testing.T) {
		var wireBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.NoError(t, json.NewDecoder(r.Body).Decode(&wireBody))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"score\":0.9}"}]}}]}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(ctx, &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)
		ep := &Endpoint{core: newCore(client, client.Models)}

		var respSchema orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"score":{"type":"number","minimum":0}},"additionalProperties":false}`), &respSchema))
		var toolSchema orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"q":{"type":["string","null"]}}}`), &toolSchema))

		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model: "gemini-3.8-flash",
			ResponseFormat: &openai.ResponseFormat{
				Type:       "json_schema",
				JsonSchema: &openai.JsonSchema{Name: "out", Schema: &respSchema},
			},
			Tools:    []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "find", Parameters: &toolSchema}}},
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("hi")}}},
		})
		require.NoError(t, err)
		genCfg := wireBody["generationConfig"].(map[string]any)
		assert.Equal(t, "application/json", genCfg["responseMimeType"])
		assert.NotNil(t, genCfg["responseJsonSchema"])
		assert.Nil(t, genCfg["responseSchema"])
		toolsWire := wireBody["tools"].([]any)
		fnDecls := toolsWire[0].(map[string]any)["functionDeclarations"].([]any)
		assert.NotNil(t, fnDecls[0].(map[string]any)["parametersJsonSchema"])
	})
}

func TestStudioMultimodalNonImageAndFileData(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{}

	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 sample"))
	mp3B64 := base64.StdEncoding.EncodeToString([]byte("ID3audio"))
	mp4B64 := base64.StdEncoding.EncodeToString([]byte("mp4bytes"))

	parts, err := ep.toGeminiParts(ctx, openai.Message{
		Role: "user",
		Content: &openai.MessageContent{
			Parts: []openai.Part{
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:application/pdf;base64," + pdfB64}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:audio/mpeg;base64," + mp3B64}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:video/mp4;base64," + mp4B64}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:text/plain;base64," + base64.StdEncoding.EncodeToString([]byte("hello"))}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "gs://my-bucket/report.pdf"}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://generativelanguage.googleapis.com/v1beta/files/abc123"}},
				{Type: "input_audio", InputAudio: &openai.InputAudio{Data: mp3B64, Format: "mp3"}},
				{Type: "file", File: &openai.FilePart{FileData: pdfB64, Filename: "doc.pdf"}},
				{Type: "file", File: &openai.FilePart{FileID: "gs://my-bucket/clip.mp4"}},
				{Type: "document", Document: &openai.DocumentPart{MediaType: "application/pdf", Data: pdfB64}},
				{Type: "document", Document: &openai.DocumentPart{Text: "plain doc text"}},
				{Type: "document", Document: &openai.DocumentPart{URL: "gs://my-bucket/notes.txt"}},
				{Type: "document", Document: &openai.DocumentPart{FileID: "https://generativelanguage.googleapis.com/v1beta/files/xyz789", MediaType: "application/pdf"}},
			},
		},
	}, nil)
	require.NoError(t, err)
	require.Len(t, parts, 13)
	assert.Equal(t, "application/pdf", parts[0].InlineData.MIMEType)
	assert.Equal(t, "audio/mpeg", parts[1].InlineData.MIMEType)
	assert.Equal(t, "video/mp4", parts[2].InlineData.MIMEType)
	assert.Equal(t, "text/plain", parts[3].InlineData.MIMEType)
	assert.Equal(t, "gs://my-bucket/report.pdf", parts[4].FileData.FileURI)
	assert.Equal(t, "application/pdf", parts[4].FileData.MIMEType)
	assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/files/abc123", parts[5].FileData.FileURI)
	assert.Equal(t, "audio/mpeg", parts[6].InlineData.MIMEType)
	assert.Equal(t, "application/pdf", parts[7].InlineData.MIMEType)
	assert.Equal(t, "gs://my-bucket/clip.mp4", parts[8].FileData.FileURI)
	assert.Equal(t, "video/mp4", parts[8].FileData.MIMEType)
	assert.Equal(t, "application/pdf", parts[9].InlineData.MIMEType)
	assert.Equal(t, "plain doc text", parts[10].Text)
	assert.Equal(t, "gs://my-bucket/notes.txt", parts[11].FileData.FileURI)
	assert.Equal(t, "text/plain", parts[11].FileData.MIMEType)
	assert.Equal(t, "https://generativelanguage.googleapis.com/v1beta/files/xyz789", parts[12].FileData.FileURI)
	assert.Equal(t, "application/pdf", parts[12].FileData.MIMEType)

	// Spoofed host for Files API is rejected (falls through to image downloader)
	assert.False(t, isGeminiFileURI("https://generativelanguage.googleapis.com.evil.com/v1beta/files/abc"))
	assert.False(t, isGeminiFileURI("gs://"))
}

func TestStudioSafetyBlockedWhitespaceDeveloperAndExtraParams(t *testing.T) {
	ctx := context.Background()

	t.Run("empty/safety-blocked candidates and PromptFeedback return mapped finish_reason", func(t *testing.T) {
		respSafety, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{Index: 0, Content: nil, FinishReason: genai.FinishReasonSafety},
				{Index: 1, Content: &genai.Content{Parts: []*genai.Part{}}, FinishReason: genai.FinishReasonRecitation},
			},
		})
		require.NoError(t, err)
		require.Len(t, respSafety.Choices, 2)
		assert.Equal(t, "content_filter", respSafety.Choices[0].FinishReason)
		assert.Equal(t, "", *respSafety.Choices[0].Message.Content.String)
		assert.Equal(t, "recitation", respSafety.Choices[1].FinishReason)

		respBlocked, err := toOpenAiResponse(&genai.GenerateContentResponse{
			PromptFeedback: &genai.GenerateContentResponsePromptFeedback{
				BlockReason: genai.BlockedReasonSafety,
			},
		})
		require.NoError(t, err)
		require.Len(t, respBlocked.Choices, 1)
		assert.Equal(t, "content_filter", respBlocked.Choices[0].FinishReason)

		// Streaming PromptFeedback block reason
		ep := &Endpoint{
			core: newCore(nil, &mockStudioModels{
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							PromptFeedback: &genai.GenerateContentResponsePromptFeedback{
								BlockReason: genai.BlockedReasonSafety,
							},
						}, nil)
					}
				},
			}),
		}
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("blocked")}}},
		})
		var finish string
		for chunk := range respCh {
			for _, ch := range chunk.Choices {
				if ch.FinishReason != nil {
					finish = *ch.FinishReason
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "content_filter", finish)
	})

	t.Run("preserves leading whitespace in model text and does not duplicate signed thought in ReasoningContent", func(t *testing.T) {
		indented := "  key:\n    nested: value\n"
		resp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{{Text: indented}},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, indented, *resp.Choices[0].Message.Content.String)

		// Signed thought part stays in Content.Parts as type "thought" without duplicating into ReasoningContent
		sig := []byte("signed-thought")
		respSigned, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Parts: []*genai.Part{
							{Text: "secret reasoning", Thought: true, ThoughtSignature: sig},
							{Text: "visible answer"},
						},
					},
				},
			},
		})
		require.NoError(t, err)
		assert.Nil(t, respSigned.Choices[0].Message.ReasoningContent)
		require.Len(t, respSigned.Choices[0].Message.Content.Parts, 2)
		assert.Equal(t, "thought", respSigned.Choices[0].Message.Content.Parts[0].Type)
		assert.Equal(t, "secret reasoning", respSigned.Choices[0].Message.Content.Parts[0].GetText())
		assert.Equal(t, "text", respSigned.Choices[0].Message.Content.Parts[1].Type)
		assert.Equal(t, "visible answer", respSigned.Choices[0].Message.Content.Parts[1].GetText())
	})

	t.Run("developer role, CandidateCount 1..8, TopK/Seed/Penalties/ResponseModalities/SafetySetting.Method", func(t *testing.T) {
		topK := float32(40)
		seed := int32(12345)
		pres := float32(0.5)
		freq := float32(0.25)
		candCount := int32(4)

		req := &openai.ChatCompletionRequest{
			Model:              "gemini-4-carbon",
			CandidateCount:     &candCount,
			TopK:               &topK,
			Seed:               &seed,
			PresencePenalty:    &pres,
			FrequencyPenalty:   &freq,
			ResponseModalities: []string{"text", "image"},
			SafetySettings: []openai.SafetySetting{
				{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_ONLY_HIGH", Method: "SEVERITY"},
			},
			Messages: []openai.Message{
				{Role: "developer", Content: &openai.MessageContent{String: utils.ToPtr("Follow dev rules")}},
				{Role: "user", Content: &openai.MessageContent{String: utils.ToPtr("Hello")}},
			},
		}

		cfg, err := toGeminiConfig(req)
		require.NoError(t, err)
		require.NotNil(t, cfg.SystemInstruction)
		require.Len(t, cfg.SystemInstruction.Parts, 1)
		assert.Equal(t, "Follow dev rules", cfg.SystemInstruction.Parts[0].Text)
		assert.Equal(t, int32(4), cfg.CandidateCount)
		assert.Equal(t, float32(40), *cfg.TopK)
		assert.Equal(t, int32(12345), *cfg.Seed)
		assert.Equal(t, float32(0.5), *cfg.PresencePenalty)
		assert.Equal(t, float32(0.25), *cfg.FrequencyPenalty)
		assert.Equal(t, []string{"TEXT", "IMAGE"}, cfg.ResponseModalities)
		require.Len(t, cfg.SafetySettings, 1)
		assert.Equal(t, genai.HarmBlockMethodSeverity, cfg.SafetySettings[0].Method)

		ep := &Endpoint{}
		contents, err := ep.buildContents(ctx, req.Messages)
		require.NoError(t, err)
		require.Len(t, contents, 1)
		assert.Equal(t, "user", contents[0].Role)

		// ImageSize hints
		size2K := "2K"
		qualHD := "hd"
		assert.Equal(t, "2K", mapImageSizeHint(&size2K, nil, true))
		assert.Equal(t, "2K", mapImageSizeHint(nil, &qualHD, false))
		size4K := "4096x4096"
		assert.Equal(t, "4K", mapImageSizeHint(&size4K, nil, true))
		assert.Equal(t, "2K", mapImageSizeHint(&size4K, nil, false))
		size512 := "512x512"
		assert.Equal(t, "512", mapImageSizeHint(&size512, nil, true))
		size512Label := "512"
		assert.Equal(t, "512", mapImageSizeHint(&size512Label, nil, true))
		assert.Equal(t, "1K", mapImageSizeHint(&size512Label, nil, false))
		size4KLabel := "4K"
		assert.Equal(t, "4K", mapImageSizeHint(&size4KLabel, nil, true))
		assert.Equal(t, "2K", mapImageSizeHint(&size4KLabel, nil, false))
		qual4K := "4k"
		qual1K := "1k"
		qual512 := "512"
		assert.Equal(t, "4K", mapImageSizeHint(nil, &qual4K, true))
		assert.Equal(t, "2K", mapImageSizeHint(nil, &qual4K, false))
		assert.Equal(t, "1K", mapImageSizeHint(nil, &qual1K, false))
		assert.Equal(t, "512", mapImageSizeHint(nil, &qual512, true))
		assert.Equal(t, "1K", mapImageSizeHint(nil, &qual512, false))
	})

	t.Run("multimodal, tool config, and formatting error branches", func(t *testing.T) {
		ep := &Endpoint{}
		// wrappedGenAIError.Error()
		assert.Contains(t, wrapGenAIError(genai.APIError{Code: 400, Message: "bad"}).Error(), "400")

		// parseInlineDataURI + decodeBoundedBase64 edge cases
		_, _, err := parseInlineDataURI(ctx, "data:no-comma")
		require.ErrorContains(t, err, "invalid data URI")
		_, _, err = parseInlineDataURI(ctx, "data:text/plain;base64,!!!bad!!!")
		require.Error(t, err)
		mimeT, rawBytes, err := parseInlineDataURI(ctx, "data:text/plain,hello%20world")
		require.NoError(t, err)
		assert.Equal(t, "text/plain", mimeT)
		assert.Equal(t, "hello world", string(rawBytes))

		_, err = decodeBoundedBase64("", 10)
		require.ErrorContains(t, err, "empty base64")
		_, err = decodeBoundedBase64(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")), 4)
		require.ErrorContains(t, err, "exceeds maximum size")

		// Budget enforcement on inline data URIs
		budgetCtx := image.WithBudget(ctx, image.NewBudget(1, 1024))
		_, _, err = parseInlineDataURI(budgetCtx, "data:text/plain;base64,"+base64.StdEncoding.EncodeToString([]byte("ok")))
		require.NoError(t, err)
		_, _, err = parseInlineDataURI(budgetCtx, "data:text/plain;base64,"+base64.StdEncoding.EncodeToString([]byte("second")))
		require.ErrorIs(t, err, image.ErrImageBudgetExceeded)

		// input_audio edge cases
		_, err = processInputAudioPart(ctx, nil, nil)
		require.Error(t, err)
		_, err = processInputAudioPart(ctx, &openai.InputAudio{Data: "", Format: "mp3"}, nil)
		require.Error(t, err)
		_, err = processInputAudioPart(ctx, &openai.InputAudio{Data: "aGk=", Format: "unknown"}, nil)
		require.ErrorContains(t, err, "unsupported input_audio format")
		pAudMime, err := processInputAudioPart(ctx, &openai.InputAudio{Data: "aGk=", Format: "audio/wav"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "audio/wav", pAudMime.InlineData.MIMEType)
		pAudURI, err := processInputAudioPart(ctx, &openai.InputAudio{Data: "data:audio/ogg;base64,aGk=", Format: "ogg"}, nil)
		require.NoError(t, err)
		assert.Equal(t, "audio/ogg", pAudURI.InlineData.MIMEType)
		_, err = processInputAudioPart(ctx, &openai.InputAudio{Data: "data:application/x-bad;base64,aGk=", Format: "mp3"}, nil)
		require.Error(t, err)

		// file part edge cases
		_, err = processFilePart(ctx, nil, nil)
		require.Error(t, err)
		_, err = processFilePart(ctx, &openai.FilePart{}, nil)
		require.Error(t, err)
		_, err = processFilePart(ctx, &openai.FilePart{FileID: "file-openai-opaque"}, nil)
		require.ErrorContains(t, err, "unsupported file_id")
		_, err = processFilePart(ctx, &openai.FilePart{FileData: "data:application/x-bad;base64,aGk="}, nil)
		require.Error(t, err)
		_, err = processFilePart(ctx, &openai.FilePart{FileData: "!!!bad!!!"}, nil)
		require.Error(t, err)
		pFileURI, err := processFilePart(ctx, &openai.FilePart{FileData: "data:application/pdf;base64," + base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}, nil)
		require.NoError(t, err)
		assert.Equal(t, "application/pdf", pFileURI.InlineData.MIMEType)
		pFileSniff, err := processFilePart(ctx, &openai.FilePart{FileData: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}, nil)
		require.NoError(t, err)
		assert.Equal(t, "application/pdf", pFileSniff.InlineData.MIMEType)

		// document part edge cases
		_, err = processDocumentPart(ctx, nil, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{Data: "aGk=", MediaType: "application/x-bad"}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{Data: "!!!bad!!!"}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{Data: "data:application/x-bad;base64,aGk="}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{URL: "https://example.com/doc.pdf"}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{URL: "data:application/x-bad;base64,aGk="}, nil)
		require.Error(t, err)
		_, err = processDocumentPart(ctx, &openai.DocumentPart{FileID: "file-bad"}, nil)
		require.Error(t, err)
		pDocDataURI, err := processDocumentPart(ctx, &openai.DocumentPart{Data: "data:text/plain;base64,aGk="}, nil)
		require.NoError(t, err)
		assert.Equal(t, "text/plain", pDocDataURI.InlineData.MIMEType)
		pDocURLURI, err := processDocumentPart(ctx, &openai.DocumentPart{URL: "data:application/pdf;base64," + base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}, nil)
		require.NoError(t, err)
		assert.Equal(t, "application/pdf", pDocURLURI.InlineData.MIMEType)
		pDocSniff, err := processDocumentPart(ctx, &openai.DocumentPart{Data: base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}, nil)
		require.NoError(t, err)
		assert.Equal(t, "application/pdf", pDocSniff.InlineData.MIMEType)

		// Refusal part & google_search tool & Modalities fallback & strict+auto upgrade
		refusalText := "cannot comply"
		refParts, err := ep.toGeminiParts(ctx, openai.Message{
			Role:    "assistant",
			Content: &openai.MessageContent{Parts: []openai.Part{{Type: "refusal", Refusal: &refusalText}}},
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, "cannot comply", refParts[0].Text)

		strict := true
		autoVal := openai.ToolChoiceAuto
		mods := []string{"text", "audio"}
		cfgMod, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model:      "gemini-3.8-flash",
			Modalities: &mods,
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "f", Strict: &strict}},
				{Type: "google_search"},
			},
			ToolChoice: &openai.ToolChoice{Value: &autoVal},
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"TEXT", "AUDIO"}, cfgMod.ResponseModalities)
		assert.Equal(t, genai.FunctionCallingConfigModeValidated, cfgMod.ToolConfig.FunctionCallingConfig.Mode)
		require.Len(t, cfgMod.Tools, 2)
		assert.NotNil(t, cfgMod.Tools[1].GoogleSearch)

		// allowed_tools error branches
		_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{bad`))
		require.Error(t, err)
		_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{"mode":"auto","tools":[{}]}`))
		require.ErrorContains(t, err, "missing function name")
		_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{"mode":"bogus","tools":[{"name":"a"}]}`))
		require.ErrorContains(t, err, "unsupported allowed_tools mode")
		tcNone, err := toGeminiAllowedToolsConfig(json.RawMessage(`{"mode":"none","tools":[{"name":"a"}]}`))
		require.NoError(t, err)
		assert.Equal(t, genai.FunctionCallingConfigModeNone, tcNone.FunctionCallingConfig.Mode)

		// format helpers & inlineDataToDataURI edge cases
		assert.Equal(t, "", formatExecutableCode(nil))
		assert.Equal(t, "```\nx\n```", formatExecutableCode(&genai.ExecutableCode{Language: genai.LanguageUnspecified, Code: "x"}))
		assert.Equal(t, "", formatCodeExecutionResult(nil))
		assert.Equal(t, "[Code execution: OUTCOME_OK]", formatCodeExecutionResult(&genai.CodeExecutionResult{Outcome: genai.OutcomeOK}))
		assert.Equal(t, "", formatCodeExecutionResult(&genai.CodeExecutionResult{}))
		assert.Equal(t, "", inlineDataToDataURI(nil))
		assert.Equal(t, "data:application/octet-stream;base64,YQ==", inlineDataToDataURI(&genai.Blob{Data: []byte("a")}))

		// convertValue with nested map[string]any
		m := orderedmap.New()
		m.Set("nested", map[string]any{"k": "v"})
		gotSchema, err := toGeminiJSONSchema(m)
		require.NoError(t, err)
		assert.Equal(t, map[string]any{"k": "v"}, gotSchema["nested"])
	})
}
