package studio

import (
	"context"
	"encoding/json"
	"iter"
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
}

func (m *mockStudioModels) GenerateContent(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) (*genai.GenerateContentResponse, error) {
	return m.genFunc(ctx, model, contents, config)
}

func (m *mockStudioModels) GenerateContentStream(ctx context.Context, model string, contents []*genai.Content, config *genai.GenerateContentConfig) iter.Seq2[*genai.GenerateContentResponse, error] {
	return m.streamFunc(ctx, model, contents, config)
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
