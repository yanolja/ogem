package vertex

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

var sampleVertexPNG = []byte{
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

func TestVertexLifecycleUnsupportedMethodsAndInitGuards(t *testing.T) {
	ctx := context.Background()

	// Uninitialized endpoint guards
	uninit := &Endpoint{region: "us-central1"}
	assert.Equal(t, "vertex", uninit.Provider())
	assert.Equal(t, "us-central1", uninit.Region())
	_, err := uninit.Ping(ctx)
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	})
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"hi"}})
	require.ErrorContains(t, err, "not initialized")
	_, err = uninit.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat"})
	require.ErrorContains(t, err, "not initialized")

	// Ping error
	epPingErr := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("vertex ping failed")
			},
		},
	}
	_, err = epPingErr.Ping(ctx)
	require.ErrorContains(t, err, "vertex ping failed")

	// Unsupported methods
	_, err = uninit.TranscribeAudio(ctx, &openai.AudioTranscriptionRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.TranslateAudio(ctx, &openai.AudioTranslationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.GenerateSpeech(ctx, &openai.TextToSpeechRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.ModerateContent(ctx, &openai.ModerationRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.CreateFineTuningJob(ctx, &openai.FineTuningJobRequest{})
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.GetFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.ListFineTuningJobs(ctx, nil, nil)
	assert.ErrorContains(t, err, "not supported")
	_, err = uninit.CancelFineTuningJob(ctx, "job-1")
	assert.ErrorContains(t, err, "not supported")
}

func TestVertexChatCompletionMultimodalToolsAndHTTPTest(t *testing.T) {
	ctx := context.Background()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/img.png" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(sampleVertexPNG)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer imgSrv.Close()

	t.Run("full chat completion with multimodal image, tool calls, tool/function responses, refusal, thinking", func(t *testing.T) {
		var gotContents []*genai.Content
		var gotConfig *genai.GenerateContentConfig
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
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
										{Text: "reasoning", Thought: true},
										{Text: "using tool"},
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
			MaxCompletionTokens: int32Ptr(512),
			CandidateCount:      int32Ptr(1),
			Temperature:         float32Ptr(0.3),
			TopP:                float32Ptr(0.9),
			StopSequences:       &openai.StopSequences{Sequences: []string{"END"}},
			Thinking:            &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
			ResponseFormat:      &openai.ResponseFormat{Type: "json_object"},
			Tools: []openai.Tool{
				{Type: "function", Function: openai.FunctionTool{Name: "get_weather", Description: stringPtr("Weather"), Parameters: paramsSchema}},
				{Type: "function", Function: openai.FunctionTool{Name: "no_desc"}},
			},
			ToolChoice: &openai.ToolChoice{Struct: &openai.ToolChoiceStruct{Type: "function", Function: &openai.Function{Name: "get_weather"}}},
			Messages: []openai.Message{
				{Role: "system", Content: nil},
				{Role: "system", Content: &openai.MessageContent{String: stringPtr("sys str")}},
				{Role: "system", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: stringPtr("sys part")}}}},
				{
					Role: "user",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "text", Text: stringPtr("check image")},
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
				{Role: "tool", ToolCallId: stringPtr("tc-1"), Content: &openai.MessageContent{String: stringPtr(`{"temp":21}`)}},
				{Role: "assistant", FunctionCall: &openai.FunctionCall{Name: "legacy_fn", Arguments: `{"a":1}`}},
				{Role: "function", Name: stringPtr("legacy_fn"), Content: &openai.MessageContent{String: stringPtr(`{"b":2}`)}},
				{Role: "assistant", Refusal: stringPtr("cannot do that")},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, gotConfig)
		require.NotNil(t, gotConfig.SystemInstruction)
		assert.Len(t, gotConfig.SystemInstruction.Parts, 2)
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
		assert.Equal(t, "using tool", *resp.Choices[0].Message.Content.String)
		assert.Equal(t, "reasoning", *resp.Choices[0].Message.ReasoningContent)
		require.Len(t, resp.Choices[0].Message.ToolCalls, 1)
		assert.Equal(t, "get_weather", resp.Choices[0].Message.ToolCalls[0].Function.Name)
	})

	t.Run("GenerateChatCompletion errors and Vertex httptest round-trip", func(t *testing.T) {
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, errors.New("vertex upstream error")
				},
			},
		}

		_, err := ep.GenerateChatCompletion(ctx, nil)
		require.ErrorContains(t, err, "request is required")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:          "gemini-3.8-flash",
			CandidateCount: int32Ptr(3),
			Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.ErrorContains(t, err, "unsupported candidate count")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{},
		})
		require.ErrorContains(t, err, "non-system")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.ErrorContains(t, err, "vertex upstream error")

		epNilResp := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, nil
				},
			},
		}
		_, err = epNilResp.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.ErrorContains(t, err, "nil Gemini response")

		// Real genai Vertex SDK wire round-trip via client.Models fallback (ep.models == nil)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"vertex wire ok"}]}}],
				"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3,"totalTokenCount":8}
			}`))
		}))
		defer srv.Close()

		client, err := genai.NewClient(ctx, &genai.ClientConfig{
			Project:     "demo-project",
			Location:    "us-central1",
			Backend:     genai.BackendVertexAI,
			HTTPClient:  srv.Client(),
			HTTPOptions: genai.HTTPOptions{BaseURL: srv.URL},
		})
		require.NoError(t, err)

		epWire := &Endpoint{client: client, region: "us-central1"}
		wireResp, err := epWire.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, "vertex wire ok", *wireResp.Choices[0].Message.Content.String)
	})
}

func TestVertexConfigToolsFunctionsSchemaAndPartsErrors(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-central1"}

	// processImageURL without downloader
	_, err := ep.processImageURL(ctx, &openai.ImageURL{URL: "https://example.com/a.png"})
	require.ErrorContains(t, err, "image downloader is not configured")

	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:  image.SchemeHTTPAndHTTPS,
		Network: image.NetworkAllowPrivate,
	}))
	_, err = ep.processImageURL(ctx, nil)
	require.ErrorContains(t, err, "image url is required")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "  "})
	require.ErrorContains(t, err, "image url is required")
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:text/plain;base64,aGk="})
	require.ErrorContains(t, err, "failed to process image")

	// toGeminiParts errors
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool"}, nil)
	require.ErrorContains(t, err, "string content")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: stringPtr("t1"), Content: &openai.MessageContent{String: stringPtr("not-json")}}, map[string]string{"t1": "fn"})
	require.ErrorContains(t, err, "valid JSON object")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: stringPtr("missing"), Content: &openai.MessageContent{String: stringPtr(`{"a":1}`)}}, map[string]string{})
	require.ErrorContains(t, err, "not found")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function"}, nil)
	require.ErrorContains(t, err, "string content")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function", Name: stringPtr("fn"), Content: &openai.MessageContent{String: stringPtr("not-json")}}, nil)
	require.ErrorContains(t, err, "valid JSON object")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "audio"}}}}, nil)
	require.ErrorContains(t, err, "unsupported content part type")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:text/plain;base64,aGk="}}}}}, nil)
	require.ErrorContains(t, err, "failed to process image")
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

	// setToolsAndFunctions: mutual exclusion, functions, tools, errors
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

	for _, mode := range []string{"auto", "any", "none"} {
		m := mode
		cfg, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Functions: []openai.LegacyFunction{
				{Name: "f1", Description: stringPtr("desc")},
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

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		ResponseFormat: &openai.ResponseFormat{Type: "xml"},
	})
	require.Error(t, err)

	// Full schema coverage including $defs, $ref, format, description, nullable, enum, items, required, and errors
	nilSchema, err := toGeminiSchema(nil)
	require.NoError(t, err)
	assert.Nil(t, nilSchema)
	nilObj, err := toGeminiSchemaObject(nil, nil)
	require.NoError(t, err)
	assert.Nil(t, nilObj)

	var richMap orderedmap.Map
	require.NoError(t, json.Unmarshal([]byte(`{
		"type": "object",
		"extra": "ignored",
		"required": ["user", "tags"],
		"properties": {
			"user": {"$ref": "#/$defs/User"},
			"tags": {"type": "array", "items": {"type": "string", "enum": ["a", "b"]}},
			"score": {"type": "number", "nullable": true},
			"active": {"type": "boolean"}
		},
		"$defs": {
			"User": {
				"type": "object",
				"description": "User record",
				"properties": {
					"email": {"type": "string", "format": "email"}
				}
			}
		}
	}`), &richMap))
	richSchema, err := toGeminiSchema(&richMap)
	require.NoError(t, err)
	assert.Equal(t, genai.TypeObject, richSchema.Type)
	assert.Equal(t, []string{"user", "tags"}, richSchema.Required)
	assert.Equal(t, genai.TypeNumber, richSchema.Properties["score"].Type)
	assert.Equal(t, utils.ToPtr(true), richSchema.Properties["score"].Nullable)
	assert.Equal(t, genai.TypeBoolean, richSchema.Properties["active"].Type)
	assert.Equal(t, genai.TypeArray, richSchema.Properties["tags"].Type)
	assert.Equal(t, []string{"a", "b"}, richSchema.Properties["tags"].Items.Enum)
	assert.Equal(t, "email", richSchema.Properties["user"].Properties["email"].Format)

	for name, raw := range map[string]string{
		"bad $ref type":         `{"$ref":123}`,
		"bad $ref nested slash": `{"$ref":"#/$defs/a/b"}`,
		"missing $ref target":   `{"$ref":"#/$defs/Nope"}`,
		"bad type value":        `{"type":123}`,
		"unsupported type":      `{"type":"bogus"}`,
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

	var badDefs orderedmap.Map
	require.NoError(t, json.Unmarshal([]byte(`{"type":"string","$defs":"oops"}`), &badDefs))
	assert.Empty(t, extractDefinitions(&badDefs))
}

func TestVertexResponseStreamingEmbeddingImageEdgeCases(t *testing.T) {
	ctx := context.Background()

	// toOpenAiUsage nil
	assert.Equal(t, openai.Usage{}, toOpenAiUsage(nil))

	// toOpenAiResponse & toOpenAiMessage edge cases
	_, err := toOpenAiResponse(&genai.GenerateContentResponse{Candidates: []*genai.Candidate{nil}})
	require.ErrorContains(t, err, "does not have content")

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

	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{InlineData: &genai.Blob{Data: []byte("x")}}}}, 0)
	require.ErrorContains(t, err, "unsupported part type")
	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{nil}}, 0)
	require.ErrorContains(t, err, "must have content or tool calls")
	assert.Equal(t, "content_filter", toOpenAiFinishReason(genai.FinishReasonSafety))

	// Streaming edge cases
	uninit := &Endpoint{region: "us-central1"}
	respCh, errCh := uninit.GenerateChatCompletionStream(ctx, nil)
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "request is required")

	respCh, errCh = uninit.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "not initialized")

	epStream := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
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
					yield(nil, errors.New("vertex mid-stream error"))
				}
			},
		},
	}

	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:          "gemini-3.8-flash",
		CandidateCount: int32Ptr(2),
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "unsupported candidate count")

	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
	})
	for range respCh {
	}
	require.ErrorContains(t, <-errCh, "non-system")

	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("go")}}},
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
	require.ErrorContains(t, <-errCh, "vertex mid-stream error")
	assert.True(t, sawTool)
	assert.True(t, sawUsage)

	// Embedding edge cases + usage fallbacks + clamps
	epEmptyEmb := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{}, nil
			},
		},
	}
	_, err = epEmptyEmb.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "empty embedding response")

	epNilElem := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{nil}}, nil
			},
		},
	}
	_, err = epNilElem.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "embedding at index 0 is empty")

	u1 := toOpenAIEmbeddingUsage(&genai.EmbedContentResponse{UsageMetadata: &genai.UsageMetadata{PromptTokenCount: 9}}, nil)
	assert.Equal(t, int32(9), u1.TotalTokens)
	u2 := toOpenAIEmbeddingUsage(&genai.EmbedContentResponse{UsageMetadata: &genai.UsageMetadata{TotalTokenCount: 11}}, nil)
	assert.Equal(t, int32(11), u2.PromptTokens)
	u3 := toOpenAIEmbeddingUsage(nil, []string{"12345678"})
	assert.Equal(t, int32(2), u3.TotalTokens)

	assert.Equal(t, int32(math.MaxInt32), clampInt64ToInt32(int64(math.MaxInt32)+5))
	assert.Equal(t, int32(math.MinInt32), clampInt64ToInt32(int64(math.MinInt32)-5))
	assert.Equal(t, int32(math.MaxInt32), clampIntToInt32(math.MaxInt32+1))
	assert.Equal(t, int32(math.MinInt32), clampIntToInt32(math.MinInt32-1))

	// mapSizeToAspectRatio edge cases
	for sz, want := range map[string]string{
		"1792x1024": "16:9",
		"1024x1792": "9:16",
		"1536x1024": "4:3",
		"1024x1536": "3:4",
		"   ":       "",
	} {
		s := sz
		got, err := mapSizeToAspectRatio(&s)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	badSz := "not-a-size"
	_, err = mapSizeToAspectRatio(&badSz)
	require.ErrorContains(t, err, "unsupported image size")

	// GenerateImage edge cases: bad response_format, upstream errors, empty outputs, multimodal n > 1
	badFmt := "svg"
	_, err = epEmptyEmb.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "cat", ResponseFormat: &badFmt})
	require.ErrorContains(t, err, "unsupported response_format")

	epImgErr := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return nil, errors.New("vertex imagen error")
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("vertex multimodal error")
			},
		},
	}
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "fail"})
	require.ErrorContains(t, err, "vertex imagen error")

	mmModel := "gemini-nano-banana-2.1"
	n2 := int32(2)
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "fail", N: &n2})
	require.ErrorContains(t, err, "vertex multimodal error")

	epImgEmpty := &Endpoint{
		region: "us-central1",
		models: &mockVertexModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{GeneratedImages: []*genai.GeneratedImage{nil, {Image: &genai.Image{}}}}, nil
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
		region: "us-central1",
		models: &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, nil
			},
		},
	}
	_, err = epMMNil.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "nil"})
	require.ErrorContains(t, err, "empty image generation response")
}

func TestVertexSchemaCycleDepthAndNodeBounds(t *testing.T) {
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
						"city": {"type": "string"}
					}
				}
			}
		}`), &m))

		got, err := toGeminiSchema(&m)
		require.NoError(t, err)
		require.NotNil(t, got.Properties["billing"])
		require.NotNil(t, got.Properties["shipping"])
		assert.Equal(t, genai.TypeString, got.Properties["billing"].Properties["city"].Type)
		assert.Equal(t, genai.TypeString, got.Properties["shipping"].Properties["city"].Type)
	})

	t.Run("exponential non-cyclic DAG triggers max node cap", func(t *testing.T) {
		defs := orderedmap.New()
		for i := 0; i < 12; i++ {
			node := orderedmap.New()
			node.Set("type", "object")
			props := orderedmap.New()
			left := orderedmap.New()
			left.Set("$ref", "#/$defs/L"+string(rune('a'+i+1)))
			right := orderedmap.New()
			right.Set("$ref", "#/$defs/L"+string(rune('a'+i+1)))
			props.Set("left", left)
			props.Set("right", right)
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
		cur := orderedmap.New()
		cur.Set("type", "string")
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

func TestVertexSafetySettingsForwarding(t *testing.T) {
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
			},
		})
		require.NoError(t, err)
		require.Len(t, cfg.SafetySettings, 1)
		assert.Equal(t, genai.HarmCategoryHateSpeech, cfg.SafetySettings[0].Category)
		assert.Equal(t, genai.HarmBlockThresholdBlockLowAndAbove, cfg.SafetySettings[0].Threshold)
	})

	t.Run("blank category or threshold rejected cleanly", func(t *testing.T) {
		_, err := toGeminiConfig(&openai.ChatCompletionRequest{
			Model:          "gemini-4-carbon",
			SafetySettings: []openai.SafetySetting{{Category: "", Threshold: "BLOCK_ONLY_HIGH"}},
		})
		require.ErrorContains(t, err, "category is required")

		_, err = toGeminiConfig(&openai.ChatCompletionRequest{
			Model:          "gemini-4-carbon",
			SafetySettings: []openai.SafetySetting{{Category: "HARM_CATEGORY_HARASSMENT", Threshold: "   "}},
		})
		require.ErrorContains(t, err, "threshold is required")
	})
}

func TestVertexThoughtSignatureRoundTrip(t *testing.T) {
	ctx := context.Background()
	toolSigRaw := []byte("vertex-tool-sig")
	toolSigB64 := base64.StdEncoding.EncodeToString(toolSigRaw)
	textSigRaw := []byte("vertex-text-sig")
	textSigB64 := base64.StdEncoding.EncodeToString(textSigRaw)
	thoughtSigRaw := []byte("vertex-thought-sig")
	thoughtSigB64 := base64.StdEncoding.EncodeToString(thoughtSigRaw)

	t.Run("sync inbound and outbound round-trip preserves thought signatures", func(t *testing.T) {
		resp, err := toOpenAiResponse(&genai.GenerateContentResponse{
			Candidates: []*genai.Candidate{
				{
					Index:        0,
					FinishReason: genai.FinishReasonStop,
					Content: &genai.Content{
						Role: "model",
						Parts: []*genai.Part{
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
		require.Len(t, msg.Content.Parts, 1)
		assert.Equal(t, textSigB64, msg.Content.Parts[0].ThoughtSignature)
		require.Len(t, msg.ToolCalls, 1)
		assert.Equal(t, toolSigB64, msg.ToolCalls[0].ThoughtSignature)

		var captured []*genai.Content
		ep := &Endpoint{
			region: "us-central1",
			models: &mockVertexModels{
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
				{Role: "user", Content: &openai.MessageContent{String: stringPtr("weather?")}},
				{
					Role: "assistant",
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							{Type: "thought", Text: stringPtr("reason"), ThoughtSignature: thoughtSigB64},
							{Type: "text", Text: stringPtr("final answer"), ThoughtSignature: textSigB64},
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
				{Role: "tool", ToolCallId: stringPtr("tc-1"), Content: &openai.MessageContent{String: stringPtr(`{"temp":20}`)}},
			},
		})
		require.NoError(t, err)
		require.Len(t, captured, 3)
		assistantParts := captured[1].Parts
		require.Len(t, assistantParts, 3)
		assert.True(t, assistantParts[0].Thought)
		assert.Equal(t, thoughtSigRaw, assistantParts[0].ThoughtSignature)
		assert.Equal(t, textSigRaw, assistantParts[1].ThoughtSignature)
		require.NotNil(t, assistantParts[2].FunctionCall)
		assert.Equal(t, toolSigRaw, assistantParts[2].ThoughtSignature)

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
			region: "us-central1",
			models: &mockVertexModels{
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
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
						}, nil)
					}
				},
			},
		}

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-4-carbon",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("go")}}},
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

func TestVertexSharedImageRequestBudgetFailsClosed(t *testing.T) {
	ctx := context.Background()
	var fetches int
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(sampleVertexPNG)
	}))
	defer imgSrv.Close()

	ep := &Endpoint{region: "us-central1"}
	ep.SetImageDownloader(image.NewDownloaderWithPolicy(nil, image.Policy{
		Scheme:              image.SchemeHTTPAndHTTPS,
		Network:             image.NetworkAllowPrivate,
		MaxBytes:            1024,
		MaxImagesPerRequest: 2,
		MaxTotalBytes:       int64(len(sampleVertexPNG) * 2),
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
