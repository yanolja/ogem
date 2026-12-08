package studio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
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
	"github.com/yanolja/ogem/utils"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestToGeminiSchema(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectedSchema *genai.Schema
		expectedError  bool
	}{
		{
			name: "Simple object schema",
			input: `{
				"type": "object",
				"properties": {
					"name": {"type": "string"},
					"age": {"type": "integer"}
				},
				"required": ["name"]
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"name": {Type: genai.TypeString},
					"age":  {Type: genai.TypeInteger},
				},
				Required: []string{"name"},
			},
			expectedError: false,
		},
		{
			name: "Nested object schema",
			input: `{
				"type": "object",
				"properties": {
					"user": {
						"type": "object",
						"properties": {
							"name": {"type": "string"},
							"email": {"type": "string", "format": "email"}
						}
					},
					"items": {
						"type": "array",
						"items": {"type": "string"}
					}
				}
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"user": {
						Type: genai.TypeObject,
						Properties: map[string]*genai.Schema{
							"name":  {Type: genai.TypeString},
							"email": {Type: genai.TypeString, Format: "email"},
						},
					},
					"items": {
						Type:  genai.TypeArray,
						Items: &genai.Schema{Type: genai.TypeString},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "Schema with enum",
			input: `{
				"type": "object",
				"properties": {
					"color": {
						"type": "string",
						"enum": ["red", "green", "blue"]
					}
				}
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"color": {
						Type: genai.TypeString,
						Enum: []string{"red", "green", "blue"},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "Schema with description and nullable",
			input: `{
				"type": "object",
				"properties": {
					"description": {
						"type": "string",
						"description": "A brief description",
						"nullable": true
					}
				}
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"description": {
						Type:        genai.TypeString,
						Description: "A brief description",
						Nullable:    utils.ToPtr(true),
					},
				},
			},
			expectedError: false,
		},
		{
			name:          "Invalid schema",
			input:         `{"type": "invalid"}`,
			expectedError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var schema orderedmap.Map
			err := json.Unmarshal([]byte(tt.input), &schema)
			assert.NoError(t, err, "Failed to unmarshal input JSON")

			result, err := toGeminiSchema(&schema)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedSchema, result)
			}
		})
	}
}

func TestToGeminiSchema_NilInput(t *testing.T) {
	result, err := toGeminiSchema(nil)
	assert.NoError(t, err)
	assert.Nil(t, result)
}

func TestToGeminiSchema_WithRef(t *testing.T) {
	tests := []struct {
		name           string
		input          string
		expectedSchema *genai.Schema
		expectedError  bool
	}{
		{
			name: "Simple $ref",
			input: `{
				"type": "object",
				"properties": {
					"user": {"$ref": "#/$defs/User"}
				},
				"$defs": {
					"User": {
						"type": "object",
						"properties": {
							"name": {"type": "string"},
							"age": {"type": "integer"}
						}
					}
				}
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"user": {
						Type: genai.TypeObject,
						Properties: map[string]*genai.Schema{
							"name": {Type: genai.TypeString},
							"age":  {Type: genai.TypeInteger},
						},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "Nested $ref",
			input: `{
				"type": "object",
				"properties": {
					"user": {"$ref": "#/$defs/User"}
				},
				"$defs": {
					"User": {
						"type": "object",
						"properties": {
							"name": {"type": "string"},
							"address": {"$ref": "#/$defs/Address"}
						}
					},
					"Address": {
						"type": "object",
						"properties": {
							"street": {"type": "string"},
							"city": {"type": "string"}
						}
					}
				}
			}`,
			expectedSchema: &genai.Schema{
				Type: genai.TypeObject,
				Properties: map[string]*genai.Schema{
					"user": {
						Type: genai.TypeObject,
						Properties: map[string]*genai.Schema{
							"name": {Type: genai.TypeString},
							"address": {
								Type: genai.TypeObject,
								Properties: map[string]*genai.Schema{
									"street": {Type: genai.TypeString},
									"city":   {Type: genai.TypeString},
								},
							},
						},
					},
				},
			},
			expectedError: false,
		},
		{
			name: "Invalid $ref",
			input: `{
				"type": "object",
				"properties": {
					"user": {"$ref": "#/$defs/NonExistentUser"}
				},
				"$defs": {
					"User": {
						"type": "object",
						"properties": {
							"name": {"type": "string"}
						}
					}
				}
			}`,
			expectedError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var schema orderedmap.Map
			err := json.Unmarshal([]byte(tt.input), &schema)
			assert.NoError(t, err, "Failed to unmarshal input JSON")

			result, err := toGeminiSchema(&schema)

			if tt.expectedError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedSchema, result)
			}
		})
	}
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
		models: &mockStudioModels{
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
		},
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
			models: &mockStudioModels{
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
			},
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
			models: &mockStudioModels{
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
			},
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
			models: &mockStudioModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return nil, errors.New("upstream embed error")
				},
			},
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

		ep := &Endpoint{client: client, models: client.Models}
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
			models: &mockStudioModels{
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
			},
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
			models: &mockStudioModels{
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
			},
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
		ep := &Endpoint{models: &mockStudioModels{}}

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
		{"1536x1024", "4:3"},
		{"1024x1536", "3:4"},
		{"4:3", "4:3"},
		{"16:9", "16:9"},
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
	epClientOnly := &Endpoint{client: ep.client}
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
		models: &mockStudioModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("ping timeout")
			},
		},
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
			models: &mockStudioModels{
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
			},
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
			models: &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, errors.New("studio upstream error")
				},
			},
		}

		_, err := ep.GenerateChatCompletion(ctx, nil)
		require.ErrorContains(t, err, "request is required")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:          "gemini-3.8-flash",
			CandidateCount: utils.ToPtr(int32(3)),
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
			models: &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, nil
				},
			},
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
		epWire := &Endpoint{client: client, models: client.Models}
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
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:text/plain;base64,aGk="})
	require.ErrorContains(t, err, "failed to process image")

	// toGeminiParts error branches
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: utils.ToPtr("t1"), Content: &openai.MessageContent{String: utils.ToPtr("not-json")}}, map[string]string{"t1": "fn"})
	require.ErrorContains(t, err, "valid JSON object")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: utils.ToPtr("missing"), Content: &openai.MessageContent{String: utils.ToPtr(`{"a":1}`)}}, map[string]string{})
	require.ErrorContains(t, err, "not found")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function"}, nil)
	require.ErrorContains(t, err, "string content")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function", Name: utils.ToPtr("fn"), Content: &openai.MessageContent{String: utils.ToPtr("not-json")}}, nil)
	require.ErrorContains(t, err, "valid JSON object")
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

	for eff, want := range map[string]int32{"low": 1024, "medium": 8192, "high": 24576} {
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

	badSchema := orderedmap.New()
	badSchema.Set("type", "bogus")
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Functions: []openai.LegacyFunction{{Name: "f", Parameters: badSchema}},
	})
	require.Error(t, err)

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Tools: []openai.Tool{{Type: "retrieval"}},
	})
	require.ErrorContains(t, err, "unsupported tool type")

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		Tools: []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "t", Parameters: badSchema}}},
	})
	require.Error(t, err)

	// Legacy functions + all function_call modes
	for _, mode := range []string{"auto", "any", "none"} {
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
	for _, val := range []openai.ToolChoiceValue{openai.ToolChoiceAuto, openai.ToolChoiceRequired, openai.ToolChoiceNone} {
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

	// Schema edge cases (types, errors, nil, refs)
	nilObj, err := toGeminiSchemaObject(nil, nil)
	require.NoError(t, err)
	assert.Nil(t, nilObj)

	for name, raw := range map[string]string{
		"number and boolean": `{"type":"object","extra":"ignored","properties":{"n":{"type":"number"},"b":{"type":"boolean"}}}`,
	} {
		var m orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(raw), &m), name)
		s, err := toGeminiSchema(&m)
		require.NoError(t, err, name)
		assert.Equal(t, genai.TypeNumber, s.Properties["n"].Type)
		assert.Equal(t, genai.TypeBoolean, s.Properties["b"].Type)
	}

	for name, raw := range map[string]string{
		"bad $ref type":         `{"$ref":123}`,
		"bad $ref nested slash": `{"$ref":"#/$defs/a/b"}`,
		"bad type value":        `{"type":123}`,
		"bad enum value":        `{"type":"string","enum":"not-array"}`,
		"bad enum element":      `{"type":"string","enum":[123]}`,
		"bad items value":       `{"type":"array","items":"not-obj"}`,
		"bad items nested":      `{"type":"array","items":{"type":"unknown"}}`,
		"bad properties value":  `{"type":"object","properties":"not-obj"}`,
		"bad property entry":    `{"type":"object","properties":{"a":"not-obj"}}`,
		"bad property nested":   `{"type":"object","properties":{"a":{"type":"unknown"}}}`,
		"bad required value":    `{"type":"object","required":"not-array"}`,
		"bad required element":  `{"type":"object","required":[42]}`,
	} {
		var m orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(raw), &m), name)
		_, err := toGeminiSchema(&m)
		require.Error(t, err, name)
	}

	// Non-map $defs ignored cleanly
	var badDefs orderedmap.Map
	require.NoError(t, json.Unmarshal([]byte(`{"type":"string","$defs":"oops"}`), &badDefs))
	defs := extractDefinitions(&badDefs)
	assert.Empty(t, defs)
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

	// Unsupported part and empty parts error
	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{InlineData: &genai.Blob{Data: []byte("x")}}}}, 0)
	require.ErrorContains(t, err, "unsupported part type")
	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{nil}}, 0)
	require.ErrorContains(t, err, "must have content or tool calls")
	assert.Equal(t, "content_filter", toOpenAiFinishReason(genai.FinishReasonSafety))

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
		models: &mockStudioModels{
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
		},
	}

	// Config error in stream
	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:          "gemini-3.8-flash",
		CandidateCount: utils.ToPtr(int32(2)),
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
		models: &mockStudioModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{}, nil
			},
		},
	}
	_, err = epEmptyEmb.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "empty embedding response")

	epNilElem := &Endpoint{
		models: &mockStudioModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{nil}}, nil
			},
		},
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
		models: &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{
					GeneratedImages: []*genai.GeneratedImage{
						nil,
						{Image: &genai.Image{}},
						{Image: &genai.Image{GCSURI: "gs://bucket/a.png"}},
					},
				}, nil
			},
		},
	}
	imgResp, err := epImgGCS.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "gcs"})
	require.NoError(t, err)
	require.Len(t, imgResp.Data, 1)
	assert.Equal(t, "gs://bucket/a.png", *imgResp.Data[0].URL)

	epImgErr := &Endpoint{
		models: &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return nil, errors.New("imagen error")
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("multimodal error")
			},
		},
	}
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "fail"})
	require.ErrorContains(t, err, "imagen error")

	mmModel := "gemini-nano-banana-2.1"
	n2 := int32(2)
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "fail", N: &n2})
	require.ErrorContains(t, err, "multimodal error")

	epImgEmpty := &Endpoint{
		models: &mockStudioModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{GeneratedImages: []*genai.GeneratedImage{{Image: &genai.Image{}}}}, nil
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{nil, {Content: &genai.Content{Parts: []*genai.Part{nil}}}}}, nil
			},
		},
	}
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")

	epMMNil := &Endpoint{
		models: &mockStudioModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, nil
			},
		},
	}
	_, err = epMMNil.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "nil"})
	require.ErrorContains(t, err, "empty image generation response")
}

func TestStudioSchemaCycleDepthAndNodeBounds(t *testing.T) {
	t.Run("self-referential cyclic $defs returns clean validation error", func(t *testing.T) {
		var m orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"properties": {
				"root": {"$ref": "#/$defs/Node"}
			},
			"$defs": {
				"Node": {
					"type": "object",
					"properties": {
						"value": {"type": "string"},
						"children": {
							"type": "array",
							"items": {"$ref": "#/$defs/Node"}
						}
					}
				}
			}
		}`), &m))

		_, err := toGeminiSchema(&m)
		require.ErrorContains(t, err, "cyclic $ref")
	})

	t.Run("mutually recursive $defs returns clean validation error", func(t *testing.T) {
		var m orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"properties": {"a": {"$ref": "#/$defs/A"}},
			"$defs": {
				"A": {"type": "object", "properties": {"b": {"$ref": "#/$defs/B"}}},
				"B": {"type": "object", "properties": {"a": {"$ref": "#/$defs/A"}}}
			}
		}`), &m))

		_, err := toGeminiSchema(&m)
		require.ErrorContains(t, err, "cyclic $ref")
	})

	t.Run("valid shared DAG $defs succeeds", func(t *testing.T) {
		var m orderedmap.Map
		require.NoError(t, json.Unmarshal([]byte(`{
			"type": "object",
			"properties": {
				"billing": {"$ref": "#/$defs/Address"},
				"shipping": {"$ref": "#/$defs/Address"}
			},
			"$defs": {
				"Address": {
					"type": "object",
					"properties": {
						"street": {"type": "string"},
						"country": {"$ref": "#/$defs/Country"}
					}
				},
				"Country": {"type": "string"}
			}
		}`), &m))

		got, err := toGeminiSchema(&m)
		require.NoError(t, err)
		require.NotNil(t, got.Properties["billing"])
		require.NotNil(t, got.Properties["shipping"])
		assert.Equal(t, genai.TypeString, got.Properties["billing"].Properties["country"].Type)
		assert.Equal(t, genai.TypeString, got.Properties["shipping"].Properties["country"].Type)
	})

	t.Run("exponential non-cyclic DAG triggers max node cap", func(t *testing.T) {
		// 12 levels of binary fan-out expands to > 4095 nodes without cycles.
		defs := orderedmap.New()
		for i := 0; i < 12; i++ {
			node := orderedmap.New()
			node.Set("type", "object")
			props := orderedmap.New()
			nextRef := orderedmap.New()
			nextRef.Set("$ref", "#/$defs/L"+string(rune('a'+i+1)))
			nextRef2 := orderedmap.New()
			nextRef2.Set("$ref", "#/$defs/L"+string(rune('a'+i+1)))
			props.Set("left", nextRef)
			props.Set("right", nextRef2)
			node.Set("properties", props)
			defs.Set("L"+string(rune('a'+i)), node)
		}
		leaf := orderedmap.New()
		leaf.Set("type", "string")
		defs.Set("L"+string(rune('a'+12)), leaf)

		root := orderedmap.New()
		root.Set("type", "object")
		rootProps := orderedmap.New()
		ref0 := orderedmap.New()
		ref0.Set("$ref", "#/$defs/La")
		rootProps.Set("root", ref0)
		root.Set("properties", rootProps)
		root.Set("$defs", defs)

		_, err := toGeminiSchema(root)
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
		_, err := toGeminiSchema(cur)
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
			models: &mockStudioModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					captured = contents
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Index: 0, FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}},
						},
					}, nil
				},
			},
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
			models: &mockStudioModels{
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
			},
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
