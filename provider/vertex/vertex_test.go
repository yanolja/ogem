package vertex

import (
	"context"
	"iter"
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
}

func (m *mockVertexModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.genFunc(ctx, model, contents, config)
}

func (m *mockVertexModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return m.streamFunc(ctx, model, contents, config)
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
