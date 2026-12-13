package vertex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/genai"

	"github.com/yanolja/ogem/image"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/internal/gemini"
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
	toGeminiToolConfig         = gemini.ToGeminiToolConfig
	toGeminiAllowedToolsConfig = gemini.ToGeminiAllowedToolsConfig
	toOpenAiResponse           = gemini.ToOpenAIResponse
	toOpenAiMessage            = gemini.ToOpenAIMessage
	toOpenAiFinishReason       = gemini.ToOpenAIFinishReason
	toOpenAiUsage              = gemini.ToOpenAIUsage
	toOpenAIEmbeddingUsage     = gemini.ToOpenAIEmbeddingUsage
	mapSizeToAspectRatio       = gemini.MapSizeToAspectRatio
	mapImageSizeHint           = gemini.MapImageSizeHint
	wrapGenAIError             = gemini.WrapGenAIError
	applyGeminiThinkingConfig  = gemini.ApplyGeminiThinkingConfig
	clampIntToInt32            = gemini.ClampIntToInt32
	clampInt64ToInt32          = gemini.ClampInt64ToInt32
	decodeBoundedBase64        = gemini.DecodeBoundedBase64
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
			name: "valid candidate count up to 8",
			openaiRequest: &openai.ChatCompletionRequest{
				Model:          "gemini-4-carbon",
				CandidateCount: int32Ptr(4),
			},
			wantErr: false,
			validate: func(t *testing.T, config *genai.GenerateContentConfig) {
				assert.Equal(t, int32(4), config.CandidateCount)
			},
		},
		{
			name: "invalid candidate count",
			openaiRequest: &openai.ChatCompletionRequest{
				Model:          "gemini-4-carbon",
				CandidateCount: int32Ptr(9),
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

func TestToGeminiJSONSchema(t *testing.T) {
	tests := []struct {
		name     string
		schema   *orderedmap.Map
		wantErr  bool
		validate func(*testing.T, map[string]any)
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
			validate: func(t *testing.T, schema map[string]any) {
				assert.Equal(t, "object", schema["type"])
				props := schema["properties"].(map[string]any)
				assert.Len(t, props, 2)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema, err := toGeminiJSONSchema(tt.schema)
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
		core: newCore("us-central1", nil, &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				pingedModel = model
				return &genai.GenerateContentResponse{}, nil
			},
		}, nil),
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
		core: newCore("us-central1", nil, &mockVertexModels{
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
		}, nil),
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
	endpoint := &Endpoint{region: "us-central1"}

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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
				embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
					return nil, errors.New("vertex embed failed")
				},
			}, nil),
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

		ep := &Endpoint{region: "us-central1", core: newCore("us-central1", client, client.Models, nil)}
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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
				imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
					return &genai.GenerateImagesResponse{
						GeneratedImages: []*genai.GeneratedImage{
							{Image: &genai.Image{GCSURI: "gs://bucket/output.png"}},
						},
					}, nil
				},
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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
		ep := &Endpoint{region: "us-central1", core: newCore("us-central1", nil, &mockVertexModels{}, nil)}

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
		core: newCore("us-central1", nil, &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("vertex ping failed")
			},
		}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, errors.New("vertex upstream error")
				},
			}, nil),
		}

		_, err := ep.GenerateChatCompletion(ctx, nil)
		require.ErrorContains(t, err, "request is required")
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:          "gemini-3.8-flash",
			CandidateCount: int32Ptr(9),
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
			core: newCore("us-central1", nil, &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					return nil, nil
				},
			}, nil),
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

		epWire := &Endpoint{region: "us-central1", core: newCore("us-central1", client, nil, nil)}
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
	_, err = ep.processImageURL(ctx, &openai.ImageURL{URL: "data:application/x-executable;base64,aGk="})
	require.ErrorContains(t, err, "failed to process image")

	// toGeminiParts: non-object tool/function outputs wrap as {"output": ...}, error branches remain fail-closed
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool"}, nil)
	require.ErrorContains(t, err, "string content")
	plainToolParts, err := ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: stringPtr("t1"), Content: &openai.MessageContent{String: stringPtr("not-json")}}, map[string]string{"t1": "fn"})
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"output": "not-json"}, plainToolParts[0].FunctionResponse.Response)
	assert.Equal(t, "t1", plainToolParts[0].FunctionResponse.ID)

	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "tool", ToolCallId: stringPtr("missing"), Content: &openai.MessageContent{String: stringPtr(`{"a":1}`)}}, map[string]string{})
	require.ErrorContains(t, err, "not found")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "function"}, nil)
	require.ErrorContains(t, err, "string content")
	plainFnParts, err := ep.toGeminiParts(ctx, openai.Message{Role: "function", Name: stringPtr("fn"), Content: &openai.MessageContent{String: stringPtr("not-json")}}, nil)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"output": "not-json"}, plainFnParts[0].FunctionResponse.Response)
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "audio"}}}}, nil)
	require.ErrorContains(t, err, "unsupported content part type")
	_, err = ep.toGeminiParts(ctx, openai.Message{Role: "user", Content: &openai.MessageContent{Parts: []openai.Part{{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:application/x-executable;base64,aGk="}}}}}, nil)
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

	// applyGeminiThinkingConfig: disabled + minimal/low/medium/high/xhigh/unknown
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

	// setToolsAndFunctions: mutual exclusion, functions, tools, errors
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

	for _, mode := range []string{"auto", "any", "none", "validated"} {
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

	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		ResponseFormat: &openai.ResponseFormat{Type: "xml"},
	})
	require.Error(t, err)
	_, err = toGeminiConfig(&openai.ChatCompletionRequest{
		ResponseFormat: &openai.ResponseFormat{Type: "json_schema"},
	})
	require.ErrorContains(t, err, "missing json_schema")

	// JSON Schema preservation (nil, $defs, $ref, anyOf, nullable union, minimum, additionalProperties)
	nilSchema, err := toGeminiJSONSchema(nil)
	require.NoError(t, err)
	assert.Nil(t, nilSchema)

	var richMap orderedmap.Map
	require.NoError(t, json.Unmarshal([]byte(`{
		"type": "object",
		"additionalProperties": false,
		"required": ["user", "tags"],
		"properties": {
			"user": {"$ref": "#/$defs/User"},
			"tags": {"type": "array", "items": {"type": "string", "enum": ["a", "b"]}},
			"score": {"type": ["number", "null"], "minimum": 0},
			"active": {"anyOf": [{"type": "boolean"}, {"type": "string"}]}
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
	richSchema, err := toGeminiJSONSchema(&richMap)
	require.NoError(t, err)
	assert.Equal(t, "object", richSchema["type"])
	assert.Equal(t, false, richSchema["additionalProperties"])
	props := richSchema["properties"].(map[string]any)
	assert.Equal(t, float64(0), props["score"].(map[string]any)["minimum"])
	assert.Len(t, props["active"].(map[string]any)["anyOf"], 2)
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

	inlineMsg, err := toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{InlineData: &genai.Blob{MIMEType: "image/png", Data: []byte("x")}}}}, 0)
	require.NoError(t, err)
	require.Len(t, inlineMsg.Content.Parts, 1)
	assert.Equal(t, "image_url", inlineMsg.Content.Parts[0].Type)
	assert.Equal(t, "data:image/png;base64,eA==", inlineMsg.Content.Parts[0].ImageURL.URL)

	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{{FunctionResponse: &genai.FunctionResponse{Name: "x"}}}}, 0)
	require.ErrorContains(t, err, "unsupported part type")
	_, err = toOpenAiMessage(&genai.Content{Parts: []*genai.Part{nil}}, 0)
	require.ErrorContains(t, err, "must have content or tool calls")
	assert.Equal(t, "content_filter", toOpenAiFinishReason(genai.FinishReasonSafety))
	assert.Equal(t, "recitation", toOpenAiFinishReason(genai.FinishReasonRecitation))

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
		core: newCore("us-central1", nil, &mockVertexModels{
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
		}, nil),
	}

	respCh, errCh = epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:          "gemini-3.8-flash",
		CandidateCount: int32Ptr(0),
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
		core: newCore("us-central1", nil, &mockVertexModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{}, nil
			},
		}, nil),
	}
	_, err = epEmptyEmb.GenerateEmbedding(ctx, &openai.EmbeddingRequest{Input: []string{"x"}})
	require.ErrorContains(t, err, "empty embedding response")

	epNilElem := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return &genai.EmbedContentResponse{Embeddings: []*genai.ContentEmbedding{nil}}, nil
			},
		}, nil),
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
		"1536x1024": "3:2",
		"1024x1536": "2:3",
		"1024x768":  "4:3",
		"768x1024":  "3:4",
		"1024x1280": "4:5",
		"1280x1024": "5:4",
		"2560x1080": "21:9",
		"21:9":      "21:9",
		"2K":        "",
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
		core: newCore("us-central1", nil, &mockVertexModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return nil, errors.New("vertex imagen error")
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, errors.New("vertex multimodal error")
			},
		}, nil),
	}
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "fail"})
	require.ErrorContains(t, err, "vertex imagen error")

	mmModel := "gemini-nano-banana-2.1"
	n2 := int32(2)
	_, err = epImgErr.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "fail", N: &n2})
	require.ErrorContains(t, err, "vertex multimodal error")

	epImgEmpty := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return &genai.GenerateImagesResponse{GeneratedImages: []*genai.GeneratedImage{nil, {Image: &genai.Image{}}}}, nil
			},
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return &genai.GenerateContentResponse{Candidates: []*genai.Candidate{nil, {Content: &genai.Content{Parts: []*genai.Part{nil}}}}}, nil
			},
		}, nil),
	}
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")
	_, err = epImgEmpty.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "empty"})
	require.ErrorContains(t, err, "no images generated")

	epMMNil := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, nil
			},
		}, nil),
	}
	_, err = epMMNil.GenerateImage(ctx, &openai.ImageGenerationRequest{Model: &mmModel, Prompt: "nil"})
	require.ErrorContains(t, err, "empty image generation response")
}

func TestVertexSchemaDepthAndNodeBounds(t *testing.T) {
	t.Run("excessive node count triggers max node cap", func(t *testing.T) {
		root := orderedmap.New()
		root.Set("type", "object")
		props := orderedmap.New()
		for i := 0; i <= maxSchemaNodes; i++ {
			leaf := orderedmap.New()
			leaf.Set("type", "string")
			props.Set(fmt.Sprintf("p_%d", i), leaf)
		}
		root.Set("properties", props)

		_, err := toGeminiJSONSchema(root)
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
		_, err := toGeminiJSONSchema(cur)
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
			core: newCore("us-central1", nil, &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					captured = contents
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{
							{Index: 0, FinishReason: genai.FinishReasonStop, Content: &genai.Content{Parts: []*genai.Part{{Text: "ok"}}}},
						},
					}, nil
				},
			}, nil),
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
			core: newCore("us-central1", nil, &mockVertexModels{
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
			}, nil),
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

func TestVertexWrapGenAIError(t *testing.T) {
	ctx := context.Background()

	assert.Nil(t, wrapGenAIError(nil))
	plain := errors.New("conn reset")
	assert.Equal(t, plain, wrapGenAIError(plain))

	valErr := genai.APIError{Code: 400, Status: "INVALID_ARGUMENT", Message: "bad request"}
	wrappedVal := wrapGenAIError(valErr)
	var he *provider.HTTPStatusError
	require.ErrorAs(t, wrappedVal, &he)
	assert.Equal(t, 400, he.StatusCode)
	assert.True(t, he.IsClientError())
	assert.Contains(t, wrappedVal.Error(), "400")
	var apiErr genai.APIError
	require.ErrorAs(t, wrappedVal, &apiErr)

	ptrErr := &genai.APIError{Code: 429, Status: "RESOURCE_EXHAUSTED", Message: "rate limited"}
	wrappedPtr := wrapGenAIError(ptrErr)
	require.ErrorAs(t, wrappedPtr, &he)
	assert.Equal(t, 429, he.StatusCode)
	assert.True(t, he.IsRateLimit())
	_, isRL := provider.IsRateLimitError(wrappedPtr)
	assert.True(t, isRL)

	ep := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
				return nil, valErr
			},
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(nil, ptrErr)
				}
			},
			embedFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.EmbedContentConfig) (*genai.EmbedContentResponse, error) {
				return nil, valErr
			},
			imageFunc: func(ctx context.Context, model string, prompt string, config *genai.GenerateImagesConfig) (*genai.GenerateImagesResponse, error) {
				return nil, ptrErr
			},
		}, nil),
	}

	req := &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	}
	_, err := ep.GenerateChatCompletion(ctx, req)
	require.ErrorAs(t, err, &he)
	assert.Equal(t, 400, he.StatusCode)

	respCh, errCh := ep.GenerateChatCompletionStream(ctx, req)
	for range respCh {
	}
	require.ErrorAs(t, <-errCh, &he)
	assert.Equal(t, 429, he.StatusCode)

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

	// Wire HTTP 400 test through real genai Vertex client
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"Bad Vertex request","status":"INVALID_ARGUMENT"}}`))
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
	epWire := &Endpoint{region: "us-central1", core: newCore("us-central1", client, nil, nil)}
	_, err = epWire.GenerateChatCompletion(ctx, req)
	require.ErrorAs(t, err, &he)
	assert.Equal(t, 400, he.StatusCode)
	assert.True(t, he.IsClientError())
}

func TestVertexParallelToolsThinkingStructuredMultimodalAndSafety(t *testing.T) {
	ctx := context.Background()
	ep := &Endpoint{region: "us-central1"}

	// Coalesced parallel tool responses + non-object outputs + FunctionCall/FunctionResponse IDs
	contents, err := ep.buildContents(ctx, []openai.Message{
		{Role: "developer", Content: &openai.MessageContent{String: stringPtr("dev rule")}},
		{Role: "user", Content: &openai.MessageContent{String: stringPtr("go")}},
		{
			Role: "assistant",
			ToolCalls: []openai.ToolCall{
				{Id: "c1", Type: "function", Function: &openai.FunctionCall{Name: "f1", Arguments: ""}},
				{Id: "c2", Type: "function", Function: &openai.FunctionCall{Name: "f2", Arguments: `{"x":1}`}},
			},
		},
		{Role: "tool", ToolCallId: stringPtr("c1"), Content: &openai.MessageContent{String: stringPtr("plain")}},
		{Role: "tool", ToolCallId: stringPtr("c2"), Content: &openai.MessageContent{Parts: []openai.Part{{Type: "text", Text: stringPtr("[1,2]")}}}},
	})
	require.NoError(t, err)
	require.Len(t, contents, 3)
	assert.Equal(t, genai.RoleUser, contents[2].Role)
	require.Len(t, contents[2].Parts, 2)
	assert.Equal(t, "c1", contents[2].Parts[0].FunctionResponse.ID)
	assert.Equal(t, map[string]any{"output": "plain"}, contents[2].Parts[0].FunctionResponse.Response)
	assert.Equal(t, "c2", contents[2].Parts[1].FunctionResponse.ID)
	assert.Equal(t, map[string]any{"output": []any{float64(1), float64(2)}}, contents[2].Parts[1].FunctionResponse.Response)
	assert.Equal(t, map[string]any{"output": nil}, parseToolResponsePayload("null"))

	// Tool call with Name fallback
	namedParts, err := ep.toGeminiParts(ctx, openai.Message{
		Role:       "tool",
		ToolCallId: stringPtr("ext"),
		Name:       stringPtr("ext_fn"),
		Content:    &openai.MessageContent{String: stringPtr("42")},
	}, map[string]string{})
	require.NoError(t, err)
	assert.Equal(t, "ext_fn", namedParts[0].FunctionResponse.Name)
	assert.Equal(t, map[string]any{"output": float64(42)}, namedParts[0].FunctionResponse.Response)

	// Streaming tool calls across chunks get monotonic IDs + finish_reason "tool_calls" + ExecutableCode + CodeExecutionResult
	epStream := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					if !yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Index: 0,
							Content: &genai.Content{Parts: []*genai.Part{
								{ExecutableCode: &genai.ExecutableCode{Language: genai.LanguagePython, Code: "print(1)"}},
								{CodeExecutionResult: &genai.CodeExecutionResult{Outcome: genai.OutcomeOK, Output: "1"}},
								{FunctionCall: &genai.FunctionCall{Name: "lookup", Args: map[string]any{"a": 1}}},
							}},
						}},
					}, nil) {
						return
					}
					yield(&genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Index:        0,
							FinishReason: genai.FinishReasonStop,
							Content:      &genai.Content{Parts: []*genai.Part{{FunctionCall: &genai.FunctionCall{Name: "lookup", Args: map[string]any{"a": 2}}}}},
						}},
					}, nil)
				}
			},
		}, nil),
	}
	respCh, errCh := epStream.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-4-carbon",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	})
	var ids []string
	var content strings.Builder
	var finish string
	for chunk := range respCh {
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != nil {
				content.WriteString(*ch.Delta.Content)
			}
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Id != nil {
					ids = append(ids, *tc.Id)
				}
			}
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
	}
	require.NoError(t, <-errCh)
	assert.Equal(t, []string{"call_lookup_0", "call_lookup_1"}, ids)
	assert.Equal(t, "tool_calls", finish)
	assert.Contains(t, content.String(), "```python\nprint(1)\n```")

	// ThinkingLevel, IncludeThoughts *bool, ReasoningEffort on Gemini 3+/4+ vs 2.5
	incFalse := false
	budget := int32(2048)
	cfgThink, err := toGeminiConfig(&openai.ChatCompletionRequest{
		Model: "gemini-4-carbon",
		Thinking: &openai.ThinkingConfig{
			Type:            "enabled",
			ThinkingLevel:   "xhigh",
			BudgetTokens:    &budget,
			IncludeThoughts: &incFalse,
		},
	})
	require.NoError(t, err)
	assert.Equal(t, genai.ThinkingLevelXhigh, cfgThink.ThinkingConfig.ThinkingLevel)
	assert.Nil(t, cfgThink.ThinkingConfig.ThinkingBudget)
	assert.False(t, cfgThink.ThinkingConfig.IncludeThoughts)

	zero := int32(0)
	cfgZero := &genai.GenerateContentConfig{}
	applyGeminiThinkingConfig(cfgZero, &openai.ChatCompletionRequest{
		Model:    "gemini-2.5-pro",
		Thinking: &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &zero},
	})
	assert.Nil(t, cfgZero.ThinkingConfig.ThinkingBudget)

	for _, eff := range []string{"none", "minimal", "low", "medium", "high", "xhigh"} {
		e := eff
		c := &genai.GenerateContentConfig{}
		applyGeminiThinkingConfig(c, &openai.ChatCompletionRequest{Model: "gemini-4-carbon", ReasoningEffort: &e})
		require.NotNil(t, c.ThinkingConfig)
		assert.Nil(t, c.ThinkingConfig.ThinkingBudget)
		assert.NotEmpty(t, c.ThinkingConfig.ThinkingLevel)
	}
	noneEff := "none"
	c25None := &genai.GenerateContentConfig{}
	applyGeminiThinkingConfig(c25None, &openai.ChatCompletionRequest{Model: "gemini-2.5-pro", ReasoningEffort: &noneEff})
	require.NotNil(t, c25None.ThinkingConfig)
	assert.Nil(t, c25None.ThinkingConfig.ThinkingBudget)
	assert.False(t, c25None.ThinkingConfig.IncludeThoughts)

	// Structured outputs, omitted ResponseMIMEType when nil, WebSearchOptions, VALIDATED, TopK/Seed/Penalties/Modalities/Method
	cfgNil, err := toGeminiConfig(&openai.ChatCompletionRequest{Model: "gemini-4-carbon"})
	require.NoError(t, err)
	assert.Empty(t, cfgNil.ResponseMIMEType)

	cfgText, err := toGeminiConfig(&openai.ChatCompletionRequest{
		Model:          "gemini-4-carbon",
		ResponseFormat: &openai.ResponseFormat{Type: "text"},
	})
	require.NoError(t, err)
	assert.Equal(t, "text/plain", cfgText.ResponseMIMEType)

	var rSchema orderedmap.Map
	require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"x":{"type":["integer","null"],"minimum":1}},"additionalProperties":false}`), &rSchema))
	topK := float32(32)
	seed := int32(99)
	pres := float32(0.4)
	freq := float32(0.2)
	strict := true
	autoVal := openai.ToolChoiceAuto
	mods := []string{"text", "audio"}
	cfgFull, err := toGeminiConfig(&openai.ChatCompletionRequest{
		Model:            "gemini-4-carbon",
		TopK:             &topK,
		Seed:             &seed,
		PresencePenalty:  &pres,
		FrequencyPenalty: &freq,
		Modalities:       &mods,
		SafetySettings:   []openai.SafetySetting{{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_ONLY_HIGH", Method: "SEVERITY"}},
		ResponseFormat:   &openai.ResponseFormat{Type: "json_schema", JsonSchema: &openai.JsonSchema{Name: "s", Schema: &rSchema}},
		Tools: []openai.Tool{
			{Type: "function", Function: openai.FunctionTool{Name: "fn", Parameters: &rSchema, Strict: &strict}},
			{Type: "google_search"},
			{Type: "code_execution"},
		},
		ToolChoice:       &openai.ToolChoice{Value: &autoVal},
		WebSearchOptions: &openai.WebSearchOptions{},
		Messages: []openai.Message{
			{Role: "developer", Content: &openai.MessageContent{String: stringPtr("dev sys")}},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "application/json", cfgFull.ResponseMIMEType)
	assert.NotNil(t, cfgFull.ResponseJsonSchema)
	assert.Nil(t, cfgFull.ResponseSchema)
	assert.Equal(t, float32(32), *cfgFull.TopK)
	assert.Equal(t, int32(99), *cfgFull.Seed)
	assert.Equal(t, float32(0.4), *cfgFull.PresencePenalty)
	assert.Equal(t, float32(0.2), *cfgFull.FrequencyPenalty)
	assert.Equal(t, []string{"TEXT", "AUDIO"}, cfgFull.ResponseModalities)
	assert.Equal(t, genai.HarmBlockMethodSeverity, cfgFull.SafetySettings[0].Method)
	assert.Equal(t, genai.FunctionCallingConfigModeValidated, cfgFull.ToolConfig.FunctionCallingConfig.Mode)
	assert.Equal(t, "dev sys", cfgFull.SystemInstruction.Parts[0].Text)
	require.Len(t, cfgFull.Tools, 4)

	// Vertex HTTP wire round-trip with SafetySetting.Method + ResponseJsonSchema + ParametersJsonSchema
	var wireBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&wireBody))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"index":0,"finishReason":"STOP","content":{"role":"model","parts":[{"text":"{\"x\":2}"}]}}]}`))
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
	epWire := &Endpoint{region: "us-central1", core: newCore("us-central1", client, nil, nil)}
	_, err = epWire.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
		Model:          "gemini-4-carbon",
		SafetySettings: []openai.SafetySetting{{Category: "HARM_CATEGORY_HATE_SPEECH", Threshold: "BLOCK_ONLY_HIGH", Method: "SEVERITY"}},
		ResponseFormat: &openai.ResponseFormat{Type: "json_schema", JsonSchema: &openai.JsonSchema{Name: "s", Schema: &rSchema}},
		Tools:          []openai.Tool{{Type: "function", Function: openai.FunctionTool{Name: "fn", Parameters: &rSchema}}},
		Messages:       []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("go")}}},
	})
	require.NoError(t, err)
	genCfg := wireBody["generationConfig"].(map[string]any)
	assert.Equal(t, "application/json", genCfg["responseMimeType"])
	assert.NotNil(t, genCfg["responseJsonSchema"])

	// Multimodal non-image inlineData, gs://, Files API, input_audio, file, document, refusal
	pdfB64 := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))
	refText := "nope"
	mmParts, err := ep.toGeminiParts(ctx, openai.Message{
		Role: "user",
		Content: &openai.MessageContent{
			Parts: []openai.Part{
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:application/pdf;base64," + pdfB64}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "data:text/plain,hello%20world"}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "gs://bucket/doc.pdf"}},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://generativelanguage.googleapis.com/v1beta/files/f1"}},
				{Type: "input_audio", InputAudio: &openai.InputAudio{Data: base64.StdEncoding.EncodeToString([]byte("wav")), Format: "wav"}},
				{Type: "file", File: &openai.FilePart{FileData: pdfB64, Filename: "a.pdf"}},
				{Type: "file", File: &openai.FilePart{FileID: "gs://bucket/a.mp4"}},
				{Type: "document", Document: &openai.DocumentPart{MediaType: "application/pdf", Data: pdfB64}},
				{Type: "document", Document: &openai.DocumentPart{Text: "hello doc"}},
				{Type: "document", Document: &openai.DocumentPart{URL: "gs://bucket/notes.txt"}},
				{Type: "document", Document: &openai.DocumentPart{FileID: "https://generativelanguage.googleapis.com/v1beta/files/f2"}},
				{Type: "refusal", Refusal: &refText},
			},
		},
	}, nil)
	require.NoError(t, err)
	require.Len(t, mmParts, 12)
	assert.Equal(t, "application/pdf", mmParts[0].InlineData.MIMEType)
	assert.Equal(t, "gs://bucket/doc.pdf", mmParts[2].FileData.FileURI)
	assert.Equal(t, "audio/wav", mmParts[4].InlineData.MIMEType)

	// Empty/safety-blocked candidates, PromptFeedback, no TrimSpace, no signed thought duplication
	respEmpty, err := toOpenAiResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{
			{Index: 0, Content: nil, FinishReason: genai.FinishReasonSafety},
			{Index: 1, Content: &genai.Content{Parts: []*genai.Part{}}, FinishReason: genai.FinishReasonRecitation},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "content_filter", respEmpty.Choices[0].FinishReason)
	assert.Equal(t, "recitation", respEmpty.Choices[1].FinishReason)

	respPF, err := toOpenAiResponse(&genai.GenerateContentResponse{
		PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety},
	})
	require.NoError(t, err)
	assert.Equal(t, "content_filter", respPF.Choices[0].FinishReason)

	indented := "  yaml:\n    k: v\n"
	sig := []byte("v-sig")
	respNoTrim, err := toOpenAiResponse(&genai.GenerateContentResponse{
		Candidates: []*genai.Candidate{{
			Index:        0,
			FinishReason: genai.FinishReasonStop,
			Content: &genai.Content{Parts: []*genai.Part{
				{Text: "hidden", Thought: true, ThoughtSignature: sig},
				{Text: indented},
				{ExecutableCode: &genai.ExecutableCode{Language: genai.LanguagePython, Code: "1+1"}},
				{CodeExecutionResult: &genai.CodeExecutionResult{Outcome: genai.OutcomeFailed, Output: "err"}},
				{FunctionCall: &genai.FunctionCall{ID: "fc_1", Name: "f", Args: map[string]any{}}},
			}},
		}},
	})
	require.NoError(t, err)
	assert.Nil(t, respNoTrim.Choices[0].Message.ReasoningContent)
	assert.Equal(t, indented, respNoTrim.Choices[0].Message.Content.Parts[1].GetText())
	assert.Equal(t, "fc_1", respNoTrim.Choices[0].Message.ToolCalls[0].Id)

	// Additional error branches for coverage parity
	_, _, err = parseInlineDataURI(ctx, "data:bad")
	require.Error(t, err)
	_, err = decodeBoundedBase64("", 10)
	require.Error(t, err)
	_, err = decodeBoundedBase64(base64.StdEncoding.EncodeToString([]byte("0123456789abcdef")), 4)
	require.Error(t, err)
	_, err = processInputAudioPart(ctx, nil, nil)
	require.Error(t, err)
	_, err = processInputAudioPart(ctx, &openai.InputAudio{Data: "aGk=", Format: "bad"}, nil)
	require.Error(t, err)
	_, err = processFilePart(ctx, nil, nil)
	require.Error(t, err)
	_, err = processFilePart(ctx, &openai.FilePart{}, nil)
	require.Error(t, err)
	_, err = processFilePart(ctx, &openai.FilePart{FileID: "file-bad"}, nil)
	require.Error(t, err)
	_, err = processDocumentPart(ctx, nil, nil)
	require.Error(t, err)
	_, err = processDocumentPart(ctx, &openai.DocumentPart{}, nil)
	require.Error(t, err)
	_, err = processDocumentPart(ctx, &openai.DocumentPart{Data: "aGk=", MediaType: "application/x-bad"}, nil)
	require.Error(t, err)
	_, err = processDocumentPart(ctx, &openai.DocumentPart{URL: "https://example.com/a.pdf"}, nil)
	require.Error(t, err)
	_, err = processDocumentPart(ctx, &openai.DocumentPart{FileID: "file-bad"}, nil)
	require.Error(t, err)
	_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{bad`))
	require.Error(t, err)
	_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{"mode":"auto","tools":[{}]}`))
	require.Error(t, err)
	_, err = toGeminiAllowedToolsConfig(json.RawMessage(`{"mode":"bad","tools":[{"name":"a"}]}`))
	require.Error(t, err)
	tcAT, err := toGeminiToolConfig(&openai.ToolChoice{
		Struct: &openai.ToolChoiceStruct{
			Type:         "allowed_tools",
			AllowedTools: json.RawMessage(`{"mode":"auto","tools":[{"type":"function","function":{"name":"f"}}]}`),
		},
	})
	require.NoError(t, err)
	assert.Equal(t, genai.FunctionCallingConfigModeValidated, tcAT.FunctionCallingConfig.Mode)
	size4K := "4096x4096"
	qualHD := "hd"
	size2K := "2K"
	size512 := "512"
	size512Px := "512x512"
	size4KLabel := "4K"
	qual4K := "4k"
	qual1K := "1k"
	qual512 := "512"
	assert.Equal(t, "4K", mapImageSizeHint(&size4K, nil, true))
	assert.Equal(t, "2K", mapImageSizeHint(&size4K, nil, false))
	assert.Equal(t, "2K", mapImageSizeHint(&size2K, nil, true))
	assert.Equal(t, "512", mapImageSizeHint(&size512, nil, true))
	assert.Equal(t, "1K", mapImageSizeHint(&size512, nil, false))
	assert.Equal(t, "512", mapImageSizeHint(&size512Px, nil, true))
	assert.Equal(t, "4K", mapImageSizeHint(&size4KLabel, nil, true))
	assert.Equal(t, "2K", mapImageSizeHint(&size4KLabel, nil, false))
	assert.Equal(t, "2K", mapImageSizeHint(nil, &qualHD, true))
	assert.Equal(t, "4K", mapImageSizeHint(nil, &qual4K, true))
	assert.Equal(t, "2K", mapImageSizeHint(nil, &qual4K, false))
	assert.Equal(t, "1K", mapImageSizeHint(nil, &qual1K, false))
	assert.Equal(t, "512", mapImageSizeHint(nil, &qual512, true))
	assert.Equal(t, "1K", mapImageSizeHint(nil, &qual512, false))

	for raw, want := range map[string]genai.ThinkingLevel{
		"minimal": genai.ThinkingLevelMinimal,
		"low":     genai.ThinkingLevelLow,
		"medium":  genai.ThinkingLevelMedium,
		"high":    genai.ThinkingLevelHigh,
		"xhigh":   genai.ThinkingLevelXhigh,
	} {
		lvl, ok := parseGeminiThinkingLevel(raw)
		assert.True(t, ok)
		assert.Equal(t, want, lvl)
	}
	assert.True(t, usesGeminiThinkingLevel("models/gemini-3.8-flash"))
	assert.False(t, usesGeminiThinkingLevel("gpt-5"))

	// Streaming PromptFeedback block reason
	epPF := &Endpoint{
		region: "us-central1",
		core: newCore("us-central1", nil, &mockVertexModels{
			streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
				return func(yield func(*genai.GenerateContentResponse, error) bool) {
					yield(&genai.GenerateContentResponse{
						PromptFeedback: &genai.GenerateContentResponsePromptFeedback{BlockReason: genai.BlockedReasonSafety},
					}, nil)
				}
			},
		}, nil),
	}
	pfCh, pfErrCh := epPF.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("blocked")}}},
	})
	var pfFinish string
	for chunk := range pfCh {
		for _, ch := range chunk.Choices {
			if ch.FinishReason != nil {
				pfFinish = *ch.FinishReason
			}
		}
	}
	require.NoError(t, <-pfErrCh)
	assert.Equal(t, "content_filter", pfFinish)

	// Remaining multimodal + budget + schema branches
	budgetCtx := image.WithBudget(ctx, image.NewBudget(1, 1024))
	_, _, err = parseInlineDataURI(budgetCtx, "data:text/plain;base64,aGk=")
	require.NoError(t, err)
	_, _, err = parseInlineDataURI(budgetCtx, "data:text/plain;base64,aGk=")
	require.ErrorIs(t, err, image.ErrImageBudgetExceeded)
	_, err = processInputAudioPart(ctx, &openai.InputAudio{Data: "", Format: "mp3"}, nil)
	require.Error(t, err)
	pAudURI, err := processInputAudioPart(ctx, &openai.InputAudio{Data: "data:audio/ogg;base64,aGk=", Format: "audio/ogg"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "audio/ogg", pAudURI.InlineData.MIMEType)
	pAudMime, err := processInputAudioPart(ctx, &openai.InputAudio{Data: "aGk=", Format: "audio/flac"}, nil)
	require.NoError(t, err)
	assert.Equal(t, "audio/flac", pAudMime.InlineData.MIMEType)
	pFileURI, err := processFilePart(ctx, &openai.FilePart{FileData: "data:application/pdf;base64," + pdfB64}, nil)
	require.NoError(t, err)
	assert.Equal(t, "application/pdf", pFileURI.InlineData.MIMEType)
	pFileSniff, err := processFilePart(ctx, &openai.FilePart{FileData: pdfB64}, nil)
	require.NoError(t, err)
	assert.Equal(t, "application/pdf", pFileSniff.InlineData.MIMEType)
	pDocURI, err := processDocumentPart(ctx, &openai.DocumentPart{Data: "data:text/plain;base64,aGk="}, nil)
	require.NoError(t, err)
	assert.Equal(t, "text/plain", pDocURI.InlineData.MIMEType)
	pDocURLURI, err := processDocumentPart(ctx, &openai.DocumentPart{URL: "data:application/pdf;base64," + pdfB64}, nil)
	require.NoError(t, err)
	assert.Equal(t, "application/pdf", pDocURLURI.InlineData.MIMEType)
	pDocSniff, err := processDocumentPart(ctx, &openai.DocumentPart{Data: pdfB64}, nil)
	require.NoError(t, err)
	assert.Equal(t, "application/pdf", pDocSniff.InlineData.MIMEType)
	nestedMap := orderedmap.New()
	nestedMap.Set("m", map[string]any{"a": 1})
	gotNested, err := toGeminiJSONSchema(nestedMap)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"a": 1}, gotNested["m"])

	assert.Equal(t, "", formatExecutableCode(nil))
	assert.Equal(t, "```\nx\n```", formatExecutableCode(&genai.ExecutableCode{Language: genai.LanguageUnspecified, Code: "x"}))
	assert.Equal(t, "", formatCodeExecutionResult(nil))
	assert.Equal(t, "[Code execution: OUTCOME_OK]", formatCodeExecutionResult(&genai.CodeExecutionResult{Outcome: genai.OutcomeOK}))
	assert.Equal(t, "", inlineDataToDataURI(nil))
}

type mockVertexClaudeBackend struct {
	chatFunc         func(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error)
	streamFunc       func(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error)
	gotDownloader    *image.Downloader
	shutdownCalled   bool
	shutdownErr      error
	chatCallCount    int
	streamCallCount  int
	lastRequestModel string
}

func (m *mockVertexClaudeBackend) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	m.chatCallCount++
	if req != nil {
		m.lastRequestModel = req.Model
	}
	if m.chatFunc != nil {
		return m.chatFunc(ctx, req)
	}
	content := "claude-reply"
	return &openai.ChatCompletionResponse{
		Id:    "msg_vertex_claude_1",
		Model: req.Model,
		Choices: []openai.Choice{
			{
				Index:        0,
				Message:      openai.Message{Role: "assistant", Content: &openai.MessageContent{String: &content}},
				FinishReason: "stop",
			},
		},
	}, nil
}

func (m *mockVertexClaudeBackend) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	m.streamCallCount++
	if req != nil {
		m.lastRequestModel = req.Model
	}
	if m.streamFunc != nil {
		return m.streamFunc(ctx, req)
	}
	respCh := make(chan *openai.ChatCompletionStreamResponse, 1)
	errCh := make(chan error, 1)
	chunkText := "claude-stream-chunk"
	respCh <- &openai.ChatCompletionStreamResponse{
		Id:    "msg_vertex_claude_stream_1",
		Model: req.Model,
		Choices: []openai.ChoiceDelta{
			{
				Index: 0,
				Delta: openai.MessageDelta{Content: &chunkText},
			},
		},
	}
	close(respCh)
	close(errCh)
	return respCh, errCh
}

func (m *mockVertexClaudeBackend) SetImageDownloader(downloader *image.Downloader) {
	m.gotDownloader = downloader
}

func (m *mockVertexClaudeBackend) Shutdown() error {
	m.shutdownCalled = true
	return m.shutdownErr
}

func TestIsVertexClaudeModel(t *testing.T) {
	cases := []struct {
		model string
		want  bool
	}{
		{"claude-opus-5-5", true},
		{"claude-sonnet-5-5", true},
		{"  CLAUDE-HAIKU-5-5  ", true},
		{"anthropic/claude-haiku-5-5", true},
		{"publishers/anthropic/models/claude-sonnet-4-6", true},
		{"PUBLISHERS/ANTHROPIC/MODELS/CLAUDE-OPUS-4-6", true},
		{"claude_3_5_sonnet", true},
		{"claude", true},
		{"gemini-3.8-pro", false},
		{"gemini-4-carbon", false},
		{"imagen-4.0-generate-001", false},
		{"text-embedding-005", false},
		{"", false},
		{"   ", false},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, isVertexClaudeModel(tc.model), "model=%q", tc.model)
	}
}

func TestVertexUnifiedClaudeAndGeminiDelegation(t *testing.T) {
	ctx := context.Background()

	t.Run("GenerateChatCompletion routes claude-* to claudeEndpoint and gemini-* to genai models", func(t *testing.T) {
		geminiCalls := 0
		claudeMock := &mockVertexClaudeBackend{}
		ep := &Endpoint{
			region: "us-east5",
			core: newCore("us-east5", nil, &mockVertexModels{
				genFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
					geminiCalls++
					return &genai.GenerateContentResponse{
						Candidates: []*genai.Candidate{{
							Index:        0,
							FinishReason: genai.FinishReasonStop,
							Content:      &genai.Content{Role: "model", Parts: []*genai.Part{{Text: "gemini-reply"}}},
						}},
					}, nil
				},
			}, claudeMock),
		}
		assert.Equal(t, "vertex", ep.Provider())

		// Claude model delegates to claudeEndpoint
		claudeResp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-sonnet-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi claude")}}},
		})
		require.NoError(t, err)
		require.NotNil(t, claudeResp)
		assert.Equal(t, "claude-reply", *claudeResp.Choices[0].Message.Content.String)
		assert.Equal(t, 1, claudeMock.chatCallCount)
		assert.Equal(t, "claude-sonnet-5-5", claudeMock.lastRequestModel)
		assert.Equal(t, 0, geminiCalls)

		// Publisher-prefixed Claude model also delegates to claudeEndpoint
		_, err = ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "publishers/anthropic/models/claude-sonnet-4-6",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi claude")}}},
		})
		require.NoError(t, err)
		assert.Equal(t, 2, claudeMock.chatCallCount)
		assert.Equal(t, 0, geminiCalls)

		// Gemini model routes to genai models
		geminiResp, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-pro",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi gemini")}}},
		})
		require.NoError(t, err)
		require.NotNil(t, geminiResp)
		assert.Equal(t, "gemini-reply", *geminiResp.Choices[0].Message.Content.String)
		assert.Equal(t, 1, geminiCalls)
		assert.Equal(t, 2, claudeMock.chatCallCount)
	})

	t.Run("GenerateChatCompletionStream routes claude-* to claudeEndpoint and gemini-* to genai models", func(t *testing.T) {
		geminiStreamCalls := 0
		claudeMock := &mockVertexClaudeBackend{}
		ep := &Endpoint{
			region: "us-east5",
			core: newCore("us-east5", nil, &mockVertexModels{
				streamFunc: func(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
					geminiStreamCalls++
					return func(yield func(*genai.GenerateContentResponse, error) bool) {
						yield(&genai.GenerateContentResponse{
							Candidates: []*genai.Candidate{{
								Index:        0,
								FinishReason: genai.FinishReasonStop,
								Content:      &genai.Content{Parts: []*genai.Part{{Text: "gemini-stream"}}},
							}},
						}, nil)
					}
				},
			}, claudeMock),
		}

		// Claude stream
		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "anthropic/claude-haiku-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("stream claude")}}},
		})
		var claudeOut strings.Builder
		for chunk := range respCh {
			for _, c := range chunk.Choices {
				if c.Delta.Content != nil {
					claudeOut.WriteString(*c.Delta.Content)
				}
			}
		}
		require.NoError(t, <-errCh)
		assert.Equal(t, "claude-stream-chunk", claudeOut.String())
		assert.Equal(t, 1, claudeMock.streamCallCount)
		assert.Equal(t, 0, geminiStreamCalls)

		// Gemini stream
		gCh, gErrCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "gemini-3.8-flash",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("stream gemini")}}},
		})
		var geminiOut strings.Builder
		for chunk := range gCh {
			for _, c := range chunk.Choices {
				if c.Delta.Content != nil {
					geminiOut.WriteString(*c.Delta.Content)
				}
			}
		}
		require.NoError(t, <-gErrCh)
		assert.Equal(t, "gemini-stream", geminiOut.String())
		assert.Equal(t, 1, geminiStreamCalls)
		assert.Equal(t, 1, claudeMock.streamCallCount)
	})

	t.Run("SetImageDownloader and Shutdown forward to claudeEndpoint", func(t *testing.T) {
		claudeMock := &mockVertexClaudeBackend{}
		ep := &Endpoint{
			region: "us-east5",
			core:   newCore("us-east5", nil, nil, claudeMock),
		}
		dl := &image.Downloader{}
		ep.SetImageDownloader(dl)
		assert.Same(t, dl, ep.geminiCore().ImageDownloader())
		assert.Same(t, dl, claudeMock.gotDownloader)

		require.NoError(t, ep.Shutdown())
		assert.True(t, claudeMock.shutdownCalled)

		claudeMock.shutdownErr = errors.New("claude shutdown failure")
		require.ErrorContains(t, ep.Shutdown(), "claude shutdown failure")
	})

	t.Run("clean error when claudeEndpoint is nil", func(t *testing.T) {
		ep := &Endpoint{region: "us-east5"}

		_, err := ep.GenerateChatCompletion(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-opus-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
		})
		require.ErrorContains(t, err, "vertex claude backend is not initialized")

		respCh, errCh := ep.GenerateChatCompletionStream(ctx, &openai.ChatCompletionRequest{
			Model:    "claude-opus-5-5",
			Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
		})
		for range respCh {
			t.Fatal("expected no stream chunks when claudeEndpoint is nil")
		}
		require.ErrorContains(t, <-errCh, "vertex claude backend is not initialized")
	})
}

type vertexInterceptRoundTripper struct {
	target    *url.URL
	transport http.RoundTripper
	mu        sync.Mutex
	seenURLs  []string
	seenAuth  []string
}

func (rt *vertexInterceptRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.seenURLs = append(rt.seenURLs, req.URL.String())
	rt.seenAuth = append(rt.seenAuth, req.Header.Get("Authorization"))
	rt.mu.Unlock()

	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = rt.target.Scheme
	cloned.URL.Host = rt.target.Host
	cloned.Host = rt.target.Host
	return rt.transport.RoundTrip(cloned)
}

func TestVertexGlobalRegionURLAndNoRetryForGeminiAndClaude(t *testing.T) {
	var claudeHits atomic.Int32
	var forceClaude429 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/publishers/anthropic/") {
			claudeHits.Add(1)
			if forceClaude429.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"RESOURCE_EXHAUSTED"}}`))
				return
			}
			if strings.HasSuffix(r.URL.Path, ":streamRawPredict") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = w.Write([]byte(
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"vmsg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n" +
						"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"vertex-global-claude\"}}\n\n" +
						"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":2}}\n\n" +
						"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"vmsg_sync","type":"message","role":"assistant","model":"claude-sonnet-5-5","stop_reason":"end_turn","content":[{"type":"text","text":"claude-ok"}],"usage":{"input_tokens":5,"output_tokens":2}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"index":0,"content":{"role":"model","parts":[{"text":"gemini-ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":4,"candidatesTokenCount":2,"totalTokenCount":6}}`))
	}))
	defer srv.Close()

	targetURL, err := url.Parse(srv.URL)
	require.NoError(t, err)
	fakeCreds := &google.Credentials{
		ProjectID:   "prod-proj",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "shared-adc-token"}),
	}

	rt := &vertexInterceptRoundTripper{target: targetURL, transport: srv.Client().Transport}
	customClient := &http.Client{Transport: rt}

	ep, err := NewEndpointWithCredentials("prod-proj", "GLOBAL", fakeCreds, customClient)
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()
	assert.Equal(t, "global", ep.Region())

	// 1. Gemini sync request on region=="global" must use https://aiplatform.googleapis.com/...
	gResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
	})
	require.NoError(t, err)
	require.Len(t, gResp.Choices, 1)
	assert.Equal(t, "gemini-ok", *gResp.Choices[0].Message.Content.String)

	// 2. Claude-on-Vertex sync request on region=="global" must use https://aiplatform.googleapis.com/...:rawPredict
	cResp, err := ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
	})
	require.NoError(t, err)
	require.Len(t, cResp.Choices, 1)
	assert.Equal(t, "claude-ok", *cResp.Choices[0].Message.Content.String)

	// 3. Claude-on-Vertex stream request on region=="global" must use https://aiplatform.googleapis.com/...:streamRawPredict
	respCh, errCh := ep.GenerateChatCompletionStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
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
	assert.Equal(t, "vertex-global-claude", out.String())

	rt.mu.Lock()
	require.Len(t, rt.seenURLs, 3)
	assert.True(t, strings.HasPrefix(rt.seenURLs[0], "https://aiplatform.googleapis.com/"), "gemini global URL must use aiplatform.googleapis.com, got %s", rt.seenURLs[0])
	assert.Contains(t, rt.seenURLs[0], "/projects/prod-proj/locations/global/publishers/google/models/gemini-3.8-flash:generateContent")
	assert.Equal(t, "https://aiplatform.googleapis.com/v1/projects/prod-proj/locations/global/publishers/anthropic/models/claude-sonnet-5-5:rawPredict", rt.seenURLs[1])
	assert.Equal(t, "https://aiplatform.googleapis.com/v1/projects/prod-proj/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict", rt.seenURLs[2])
	for _, u := range rt.seenURLs {
		assert.NotContains(t, u, "global-aiplatform.googleapis.com")
	}
	for _, auth := range rt.seenAuth {
		assert.Equal(t, "Bearer shared-adc-token", auth)
	}
	rt.mu.Unlock()

	// 4. Claude-on-Vertex 429 through vertex.Endpoint must NOT sleep/retry internally.
	claudeHits.Store(0)
	forceClaude429.Store(true)
	start := time.Now()
	_, err = ep.GenerateChatCompletion(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello")}}},
	})
	elapsed := time.Since(start)
	require.Error(t, err)
	assert.Equal(t, int32(1), claudeHits.Load(), "Vertex Claude delegate must receive exactly 1 attempt on 429")
	assert.Less(t, elapsed, 50*time.Millisecond)

	// 5. Default HTTP client mode shares provider.SharedDefaultTransport() across regions.
	epA, err := NewEndpointWithCredentials("prod-proj", "global", fakeCreds, nil)
	require.NoError(t, err)
	defer func() { _ = epA.Shutdown() }()
	epB, err := NewEndpointWithCredentials("prod-proj", "us-east5", fakeCreds, nil)
	require.NoError(t, err)
	defer func() { _ = epB.Shutdown() }()

	trA, ok := epA.httpClient.Transport.(*oauth2.Transport)
	require.True(t, ok)
	trB, ok := epB.httpClient.Transport.(*oauth2.Transport)
	require.True(t, ok)
	assert.Same(t, provider.SharedDefaultTransport(), trA.Base)
	assert.Same(t, provider.SharedDefaultTransport(), trB.Base)
}

type vertexRawRoundTripFunc func(*http.Request) (*http.Response, error)

func (f vertexRawRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestVertexEndpoint_GenerateRawAnthropicStream(t *testing.T) {
	ssePayload := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_vtx_delegate","model":"claude-sonnet-5-5","usage":{"input_tokens":33,"output_tokens":0,"cache_read_input_tokens":5,"cache_creation_input_tokens":2}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello from vertex"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	var (
		hits        atomic.Int32
		capturedURL string
	)
	rt := vertexRawRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		hits.Add(1)
		capturedURL = req.URL.String()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(ssePayload)),
		}, nil
	})

	vertexAuthVal := "unit-vertex-raw-val"
	fakeCreds := &google.Credentials{
		ProjectID:   "proj-vtx-raw",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: vertexAuthVal}),
	}
	ep, err := NewEndpointWithCredentials("proj-vtx-raw", "global", fakeCreds, &http.Client{Transport: rt})
	require.NoError(t, err)
	defer func() { _ = ep.Shutdown() }()

	var rawEP provider.RawAnthropicStreamEndpoint = ep

	// 1. Gemini models return ErrRawStreamUnsupported without hitting upstream.
	_, err = rawEP.GenerateRawAnthropicStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	}, func(eventType, data []byte) error {
		return nil
	})
	require.ErrorIs(t, err, provider.ErrRawStreamUnsupported)
	assert.Zero(t, hits.Load())

	// 2. Claude models delegate to Vertex streamRawPredict with zero transcoding.
	var seen []string
	summary, err := rawEP.GenerateRawAnthropicStream(context.Background(), &openai.ChatCompletionRequest{
		Model:    "claude-sonnet-5-5",
		Messages: []openai.Message{{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi")}}},
	}, func(eventType, data []byte) error {
		seen = append(seen, string(eventType))
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), hits.Load())
	assert.Equal(t,
		"https://aiplatform.googleapis.com/v1/projects/proj-vtx-raw/locations/global/publishers/anthropic/models/claude-sonnet-5-5:streamRawPredict",
		capturedURL,
	)
	assert.Equal(t, []string{"message_start", "content_block_delta", "message_delta", "message_stop"}, seen)
	assert.Equal(t, "msg_vtx_delegate", summary.ID)
	assert.Equal(t, 33, summary.InputTokens)
	assert.Equal(t, 9, summary.OutputTokens)
	assert.Equal(t, 5, summary.CachedInputTokens)
	assert.Equal(t, 2, summary.CacheCreationTokens)
	assert.Equal(t, "end_turn", summary.StopReason)
	assert.Equal(t, 4, summary.EventCount)
}
