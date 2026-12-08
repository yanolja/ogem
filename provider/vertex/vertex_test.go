package vertex

import (
	"context"
	"encoding/base64"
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
	"github.com/yanolja/ogem/utils/orderedmap"
)

func TestNewEndpoint(t *testing.T) {
	tests := []struct {
		name        string
		projectID   string
		region      string
		wantErr     bool
		errContains string
	}{
		{
			name:      "valid configuration",
			projectID: "test-project",
			region:    "us-central1",
			wantErr:   false,
		},
		{
			name:        "empty project ID",
			projectID:   "",
			region:      "us-central1",
			wantErr:     true,
			errContains: "project ID",
		},
		{
			name:        "whitespace project ID",
			projectID:   "   ",
			region:      "us-central1",
			wantErr:     true,
			errContains: "project ID",
		},
		{
			name:        "empty region",
			projectID:   "test-project",
			region:      "",
			wantErr:     true,
			errContains: "region",
		},
		{
			name:        "whitespace region",
			projectID:   "test-project",
			region:      "   ",
			wantErr:     true,
			errContains: "region",
		},
		{
			name:        "empty project ID and region",
			projectID:   "",
			region:      "",
			wantErr:     true,
			errContains: "project ID",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint, err := NewEndpoint(tt.projectID, tt.region)
			if tt.wantErr {
				if tt.errContains != "" {
					require.ErrorContains(t, err, tt.errContains)
				} else {
					require.Error(t, err)
				}
				assert.Nil(t, endpoint)
				return
			}
			if err != nil && strings.Contains(err.Error(), "failed to find default credentials") {
				t.Skipf("skipping test without GCP application default credentials: %v", err)
			}
			require.NoError(t, err)
			require.NotNil(t, endpoint)
			assert.Equal(t, tt.region, endpoint.Region())
			assert.Equal(t, "vertex", endpoint.Provider())
		})
	}
}

func TestToGeminiConfig(t *testing.T) {
	tests := []struct {
		name          string
		openaiRequest *openai.ChatCompletionRequest
		wantErr       bool
		validate      func(*testing.T, *genai.GenerateContentConfig)
	}{
		{
			name: "basic configuration",
			openaiRequest: &openai.ChatCompletionRequest{
				Model:       "gemini-4-carbon",
				Temperature: float32Ptr(0.7),
				TopP:        float32Ptr(0.9),
				MaxTokens:   int32Ptr(100),
			},
			wantErr: false,
			validate: func(t *testing.T, config *genai.GenerateContentConfig) {
				assert.Equal(t, float32(0.7), *config.Temperature)
				assert.Equal(t, float32(0.9), *config.TopP)
				assert.Equal(t, int32(100), config.MaxOutputTokens)
			},
		},
		{
			name: "with stop sequences",
			openaiRequest: &openai.ChatCompletionRequest{
				Model: "gemini-4-carbon",
				StopSequences: &openai.StopSequences{
					Sequences: []string{"stop1", "stop2"},
				},
			},
			wantErr: false,
			validate: func(t *testing.T, config *genai.GenerateContentConfig) {
				assert.Equal(t, []string{"stop1", "stop2"}, config.StopSequences)
			},
		},
		{
			name: "invalid candidate count",
			openaiRequest: &openai.ChatCompletionRequest{
				Model:          "gemini-4-carbon",
				CandidateCount: int32Ptr(2),
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := toGeminiConfig(tt.openaiRequest)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, config)
			if tt.validate != nil {
				tt.validate(t, config)
			}
		})
	}
}

func TestToGeminiMessages(t *testing.T) {
	tests := []struct {
		name     string
		messages []openai.Message
		wantErr  bool
		validate func(*testing.T, []*genai.Content, *genai.Content)
	}{
		{
			name: "simple conversation",
			messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: stringPtr("Hello")}},
				{Role: "assistant", Content: &openai.MessageContent{String: stringPtr("Hi there")}},
				{Role: "user", Content: &openai.MessageContent{String: stringPtr("How are you?")}},
			},
			wantErr: false,
			validate: func(t *testing.T, history []*genai.Content, last *genai.Content) {
				assert.Len(t, history, 2)
				assert.Equal(t, "user", history[0].Role)
				assert.Equal(t, "Hello", history[0].Parts[0].Text)
				assert.Equal(t, "How are you?", last.Parts[0].Text)
			},
		},
		{
			name:     "empty messages",
			messages: []openai.Message{},
			wantErr:  false,
			validate: func(t *testing.T, history []*genai.Content, last *genai.Content) {
				assert.Nil(t, history)
				assert.Nil(t, last)
			},
		},
		{
			name: "system only returns error instead of panicking",
			messages: []openai.Message{
				{Role: "system", Content: &openai.MessageContent{String: stringPtr("System only")}},
			},
			wantErr: true,
		},
		{
			name: "tool message with nil ToolCallId returns error",
			messages: []openai.Message{
				{Role: "tool", Content: &openai.MessageContent{String: stringPtr(`{"ok":true}`)}, ToolCallId: nil},
			},
			wantErr: true,
		},
		{
			name: "function message with nil Name returns error",
			messages: []openai.Message{
				{Role: "function", Content: &openai.MessageContent{String: stringPtr(`{"ok":true}`)}, Name: nil},
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			endpoint := &Endpoint{}
			history, last, err := endpoint.toGeminiMessages(context.Background(), tt.messages)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.validate != nil {
				tt.validate(t, history, last)
			}
		})
	}
}

func TestToOpenAiResponse(t *testing.T) {
	tests := []struct {
		name           string
		geminiResponse *genai.GenerateContentResponse
		wantErr        bool
		validate       func(*testing.T, *openai.ChatCompletionResponse)
	}{
		{
			name: "successful response",
			geminiResponse: &genai.GenerateContentResponse{
				Candidates: []*genai.Candidate{{
					Content: &genai.Content{
						Role:  "model",
						Parts: []*genai.Part{{Text: "Hello, how can I help you?"}},
					},
					FinishReason: genai.FinishReasonStop,
				}},
				UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
					PromptTokenCount:     10,
					CandidatesTokenCount: 5,
					TotalTokenCount:      15,
				},
			},
			wantErr: false,
			validate: func(t *testing.T, response *openai.ChatCompletionResponse) {
				assert.Len(t, response.Choices, 1)
				assert.Equal(t, "Hello, how can I help you?", *response.Choices[0].Message.Content.String)
				assert.Equal(t, "stop", response.Choices[0].FinishReason)
				assert.Equal(t, int32(10), response.Usage.PromptTokens)
				assert.Equal(t, int32(5), response.Usage.CompletionTokens)
				assert.Equal(t, int32(15), response.Usage.TotalTokens)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response, err := toOpenAiResponse(tt.geminiResponse)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, response)
			if tt.validate != nil {
				tt.validate(t, response)
			}
		})
	}
}

func TestToGeminiSchema(t *testing.T) {
	tests := []struct {
		name     string
		schema   *orderedmap.Map
		wantErr  bool
		validate func(*testing.T, *genai.Schema)
	}{
		{
			name: "simple object schema",
			schema: func() *orderedmap.Map {
				schema := orderedmap.New()
				props := orderedmap.New()
				nameProp := orderedmap.New()
				nameProp.Set("type", "string")
				ageProp := orderedmap.New()
				ageProp.Set("type", "integer")
				props.Set("name", nameProp)
				props.Set("age", ageProp)
				schema.Set("type", "object")
				schema.Set("properties", props)
				return schema
			}(),
			wantErr: false,
			validate: func(t *testing.T, schema *genai.Schema) {
				assert.Equal(t, genai.TypeObject, schema.Type)
				assert.Len(t, schema.Properties, 2)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := toGeminiSchema(tt.schema)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, schema)
			if tt.validate != nil {
				tt.validate(t, schema)
			}
		})
	}
}

func TestEndpoint_Ping(t *testing.T) {
	var pingedModel string
	endpoint := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				pingedModel = model
				return &genai.GenerateContentResponse{}, nil
			},
		},
	}

	_, err := endpoint.Ping(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "gemini-3.8-flash", pingedModel)
}

type mockVertexModels struct {
	genFunc    func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error)
	streamFunc func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error]
	embedFunc  func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error)
	imageFunc  func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error)
}

func (m *mockVertexModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.genFunc(ctx, model, contents, config)
}

func (m *mockVertexModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return m.streamFunc(ctx, model, contents, config)
}

func (m *mockVertexModels) EmbedContent(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
	return m.embedFunc(ctx, model, contents, config)
}

func (m *mockVertexModels) GenerateImages(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
	return m.imageFunc(ctx, model, prompt, config)
}

func TestVertexStreamingAndUsageDetails(t *testing.T) {
	ep := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Index: 0, Content: &genai.Content{Parts: []*genai.Part{{Text: "thought", Thought: true}}}},
						},
					}, nil) {
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Index: 0, FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: "vertex answer"}}}},
						},
						UsageMetadata: &genai.GenerateContentResponseUsageMetadata{
							PromptTokenCount:        30,
							CachedContentTokenCount: 15,
							CandidatesTokenCount:    12,
							ThoughtsTokenCount:      4,
							TotalTokenCount:         42,
						},
					}, nil)
				}
			},
		},
	}

	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gemini-4-neon",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
	})
	var text, thinking strings.Builder
	var usage *openai.Usage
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
			usage = chunk.Usage
		}
	}
	assert.NoError(t, <-errCh)
	assert.Equal(t, "thought", thinking.String())
	assert.Equal(t, "vertex answer", text.String())
	require.NotNil(t, usage)
	require.NotNil(t, usage.PromptTokensDetails)
	assert.Equal(t, int32(15), usage.PromptTokensDetails.CachedTokens)
	require.NotNil(t, usage.CompletionTokensDetails)
	assert.Equal(t, int32(4), usage.CompletionTokensDetails.ReasoningTokens)
}

func TestEndpoint_Shutdown(t *testing.T) {
	endpoint := &Endpoint{
		client: nil,
		region: "us-central1",
	}

	err := endpoint.Shutdown()
	assert.NoError(t, err)
}

func TestVertexGenerateEmbedding(t *testing.T) {
	t.Run("single input with default model and dimensions", func(t *testing.T) {
		var gotModel string
		var gotContents []*genai.Content
		var gotConfig *genai.EmbedContentConfig

		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					gotModel = model
					gotContents = contents
					gotConfig = config
					return &genai.EmbedContentResponse{
						Embeddings: []*genai.ContentEmbedding{
							{Values: []float32{0.5, -0.5, 0.25}},
						},
						Metadata: &genai.EmbedContentMetadata{
							BillableCharacterCount: 20,
						},
					}, nil
				},
			},
		}

		dims := int32(768)
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Input:      []string{"vertex embedding test"},
			Dimensions: &dims,
		})
		require.NoError(t, err)
		assert.Equal(t, defaultEmbeddingModel, gotModel)
		require.Len(t, gotContents, 1)
		assert.Equal(t, "vertex embedding test", gotContents[0].Parts[0].Text)
		require.NotNil(t, gotConfig)
		require.NotNil(t, gotConfig.OutputDimensionality)
		assert.Equal(t, int32(768), *gotConfig.OutputDimensionality)

		assert.Equal(t, "list", resp.Object)
		assert.Equal(t, defaultEmbeddingModel, resp.Model)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []float32{0.5, -0.5, 0.25}, resp.Data[0].Embedding)
		assert.Equal(t, int32(5), resp.Usage.PromptTokens)
		assert.Equal(t, int32(5), resp.Usage.TotalTokens)
	})

	t.Run("batch input with statistics token count", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					require.Equal(t, "text-embedding-005", model)
					require.Len(t, contents, 2)
					return &genai.EmbedContentResponse{
						Embeddings: []*genai.ContentEmbedding{
							{Values: []float32{0.1, 0.9}, Statistics: &genai.ContentEmbeddingStatistics{TokenCount: 3}},
							{Values: []float32{0.9, 0.1}, Statistics: &genai.ContentEmbeddingStatistics{TokenCount: 5}},
						},
					}, nil
				},
			},
		}

		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "text-embedding-005",
			Input: []string{"doc one", "doc two"},
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 2)
		assert.Equal(t, int32(0), resp.Data[0].Index)
		assert.Equal(t, int32(1), resp.Data[1].Index)
		assert.Equal(t, int32(8), resp.Usage.PromptTokens)
	})

	t.Run("validation and error cases", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return nil, errors.New("vertex embed failed")
				},
			},
		}

		_, err := ep.GenerateEmbedding(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2"})
		require.ErrorContains(t, err, "embedding input is required")

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{""}})
		require.ErrorContains(t, err, "empty")

		badDim := int32(-1)
		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{"hello"}, Dimensions: &badDim})
		require.ErrorContains(t, err, "dimensions must be positive")

		_, err = ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{Model: "gemini-embedding-2", Input: []string{"hello"}})
		require.ErrorContains(t, err, "vertex embed failed")
	})

	t.Run("httptest round-trip via Vertex genai SDK", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Contains(t, r.URL.Path, "text-embedding-005")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"predictions":[{"embeddings":{"values":[0.4,0.6],"statistics":{"token_count":4}}}]}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			Project:     "demo-project",
			Location:    "us-central1",
			Backend:     genai.BackendVertexAI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)

		ep := &Endpoint{client: client, models: client.Models, region: "us-central1"}
		resp, err := ep.GenerateEmbedding(context.Background(), &openai.EmbeddingRequest{
			Model: "text-embedding-005",
			Input: []string{"hello vertex"},
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, []float32{0.4, 0.6}, resp.Data[0].Embedding)
		assert.Equal(t, int32(4), resp.Usage.PromptTokens)
	})
}

func TestVertexGenerateImage(t *testing.T) {
	t.Run("imagen model generates b64_json and maps aspect ratio", func(t *testing.T) {
		rawPNG := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a}
		var gotModel, gotPrompt string
		var gotConfig *genai.GenerateImagesConfig
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
					gotModel = model
					gotPrompt = prompt
					gotConfig = config
					return &genai.GenerateImagesResponse{
						GeneratedImages: []*genai.GeneratedImage{
							{
								Image:          &genai.Image{ImageBytes: rawPNG},
								EnhancedPrompt: "vivid sunrise landscape",
							},
						},
					}, nil
				},
			},
		}

		model := "imagen-4.0-generate-001"
		n := int32(1)
		size := "1024x1024"
		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  &model,
			Prompt: "sunrise landscape",
			N:      &n,
			Size:   &size,
		})
		require.NoError(t, err)
		assert.Equal(t, "imagen-4.0-generate-001", gotModel)
		assert.Equal(t, "sunrise landscape", gotPrompt)
		require.NotNil(t, gotConfig)
		assert.Equal(t, int32(1), gotConfig.NumberOfImages)
		assert.Equal(t, "1:1", gotConfig.AspectRatio)

		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].B64JSON)
		assert.Equal(t, base64.StdEncoding.EncodeToString(rawPNG), *resp.Data[0].B64JSON)
		require.NotNil(t, resp.Data[0].RevisedPrompt)
		assert.Equal(t, "vivid sunrise landscape", *resp.Data[0].RevisedPrompt)
	})

	t.Run("imagen model supports GCS URI fallback", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
					return &genai.GenerateImagesResponse{
						GeneratedImages: []*genai.GeneratedImage{
							{Image: &genai.Image{GCSURI: "gs://bucket/output.png"}},
						},
					}, nil
				},
			},
		}

		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Prompt: "ocean waves",
		})
		require.NoError(t, err)
		require.Len(t, resp.Data, 1)
		require.NotNil(t, resp.Data[0].URL)
		assert.Equal(t, "gs://bucket/output.png", *resp.Data[0].URL)
	})

	t.Run("gemini multimodal image model routes to GenerateContent", func(t *testing.T) {
		rawImg := []byte{0x89, 0x50, 0x4e, 0x47}
		var gotModel string
		var gotConfig *genai.GenerateContentConfig
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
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
		size := "16:9"
		resp, err := ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{
			Model:  &model,
			Prompt: "futuristic city skyline",
			Size:   &size,
		})
		require.NoError(t, err)
		assert.Equal(t, "gemini-nano-banana-2.1", gotModel)
		require.NotNil(t, gotConfig)
		assert.Equal(t, []string{string(genai.ModalityImage)}, gotConfig.ResponseModalities)
		require.NotNil(t, gotConfig.ImageConfig)
		assert.Equal(t, "16:9", gotConfig.ImageConfig.AspectRatio)
		require.Len(t, resp.Data, 1)
		assert.Equal(t, base64.StdEncoding.EncodeToString(rawImg), *resp.Data[0].B64JSON)
	})

	t.Run("validation errors", func(t *testing.T) {
		ep := &Endpoint{region: "us-central1", models: &mockVertexModels{}}

		_, err := ep.GenerateImage(context.Background(), nil)
		require.Error(t, err)

		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: ""})
		require.ErrorContains(t, err, "prompt is required")

		badN := int32(-2)
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "tree", N: &badN})
		require.ErrorContains(t, err, "n must be positive")

		badSize := "0x1024"
		_, err = ep.GenerateImage(context.Background(), &openai.ImageGenerationRequest{Prompt: "tree", Size: &badSize})
		require.ErrorContains(t, err, "unsupported image size")
	})
}

// Helper function to create int pointer
func float32Ptr(f float32) *float32 {
	return &f
}

func int32Ptr(i int32) *int32 {
	return &i
}

func stringPtr(s string) *string {
	return &s
}
