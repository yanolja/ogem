package studio

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genai"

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
}
