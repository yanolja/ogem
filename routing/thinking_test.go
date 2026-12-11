package routing

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/openai"
)

func TestParseThinkingSuffix(t *testing.T) {
	intPtr := func(v int) *int { return &v }

	tests := []struct {
		input      string
		wantBase   string
		wantEffort string
		wantBudget *int
		wantMatch  bool
	}{
		// CLIProxyAPI named effort levels
		{"claude-opus-4-6(high)", "claude-opus-4-6", "high", nil, true},
		{"claude-sonnet-4-6(medium)", "claude-sonnet-4-6", "medium", nil, true},
		{"gemini-2.5-pro(low)", "gemini-2.5-pro", "low", nil, true},
		{"gpt-5.4(minimal)", "gpt-5.4", "minimal", nil, true},
		{"claude-opus-4-6(max)", "claude-opus-4-6", "max", nil, true},
		{"gemini-2.5-flash(none)", "gemini-2.5-flash", "none", nil, true},
		{"gemini-2.5-pro(auto)", "gemini-2.5-pro", "auto", nil, true},
		{"claude-opus-4-6(HIGH)", "claude-opus-4-6", "high", nil, true},
		{"claude-opus-4-6(high)@batch", "claude-opus-4-6@batch", "high", nil, true},

		// Numeric token budgets
		{"claude-sonnet-4-6(16384)", "claude-sonnet-4-6", "", intPtr(16384), true},
		{"gemini-2.5-flash(0)", "gemini-2.5-flash", "none", intPtr(0), true},

		// OpenRouter :thinking compatibility
		{"claude-sonnet-4-6:thinking", "claude-sonnet-4-6", "high", nil, true},
		{"anthropic/claude-opus-4-6:thinking", "anthropic/claude-opus-4-6", "high", nil, true},
		{"claude-sonnet-4-6:thinking@batch", "claude-sonnet-4-6@batch", "high", nil, true},

		// Non-matching strings preserved verbatim
		{"claude-sonnet-4-6", "claude-sonnet-4-6", "", nil, false},
		{"qwen3.8:27b", "qwen3.8:27b", "", nil, false},
		{"gpt-6.2-sol:nitro", "gpt-6.2-sol:nitro", "", nil, false},
		{"claude-sonnet-4-6(unknown)", "claude-sonnet-4-6(unknown)", "", nil, false},
		{"claude-sonnet-4-6(-100)", "claude-sonnet-4-6(-100)", "", nil, false},
		{"(high)", "(high)", "", nil, false},
		{"", "", "", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			base, effort, budget, ok := ParseThinkingSuffix(tt.input)
			assert.Equal(t, tt.wantMatch, ok)
			assert.Equal(t, tt.wantBase, base)
			assert.Equal(t, tt.wantEffort, effort)
			if tt.wantBudget == nil {
				assert.Nil(t, budget)
			} else {
				require.NotNil(t, budget)
				assert.Equal(t, *tt.wantBudget, *budget)
			}
		})
	}
}

func TestSanitizeThinkingForTarget_CrossProviderIsolationAndImmutability(t *testing.T) {
	strPtr := func(s string) *string { return &s }
	int32Ptr := func(n int32) *int32 { return &n }
	boolPtr := func(b bool) *bool { return &b }

	origReq := &openai.ChatCompletionRequest{
		Model:           "claude-opus-4-6",
		ReasoningEffort: strPtr("high"),
		Thinking: &openai.ThinkingConfig{
			Type:            "enabled",
			BudgetTokens:    int32Ptr(8192),
			ThinkingLevel:   "high",
			IncludeThoughts: boolPtr(true),
			Display:         "summarized",
		},
		Messages: []openai.Message{
			{
				Role:             "assistant",
				ReasoningContent: strPtr("internal chain of thought"),
				ThinkingBlocks: []openai.ThinkingBlock{
					{Type: "thinking", Thinking: "signed claude thought", Signature: "sig-claude-valid"},
					{Type: "thinking", Thinking: "unsigned broken thought", Signature: ""},
					{Type: "redacted_thinking", Data: "encrypted-blob"},
				},
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "thought", Text: strPtr("gemini thought"), ThoughtSignature: "sig-gemini-1"},
						{Type: "text", Text: strPtr("final answer"), ThoughtSignature: "sig-gemini-2"},
						{Type: "encrypted_reasoning", Text: strPtr("openai-enc")},
					},
				},
				ToolCalls: []openai.ToolCall{
					{
						Id:               "call-1",
						Type:             "function",
						Function:         &openai.FunctionCall{Name: "read_file", Arguments: `{"path":"a.go"}`},
						ThoughtSignature: "sig-gemini-tool",
					},
				},
			},
		},
	}

	// 1. Target Claude: strips Gemini ThoughtSignature, thought parts, encrypted_reasoning,
	//    and unsigned Claude ThinkingBlocks; preserves valid signed/redacted Claude blocks.
	claudeReq := SanitizeThinkingForTarget(origReq, "claude")
	require.NotNil(t, claudeReq.Thinking)
	assert.Empty(t, claudeReq.Thinking.ThinkingLevel)
	assert.Nil(t, claudeReq.Thinking.IncludeThoughts)
	assert.Equal(t, "summarized", claudeReq.Thinking.Display)
	require.Len(t, claudeReq.Messages[0].ThinkingBlocks, 2)
	assert.Equal(t, "sig-claude-valid", claudeReq.Messages[0].ThinkingBlocks[0].Signature)
	assert.Equal(t, "redacted_thinking", claudeReq.Messages[0].ThinkingBlocks[1].Type)
	require.Len(t, claudeReq.Messages[0].Content.Parts, 1)
	assert.Equal(t, "text", claudeReq.Messages[0].Content.Parts[0].Type)
	assert.Empty(t, claudeReq.Messages[0].Content.Parts[0].ThoughtSignature)
	assert.Empty(t, claudeReq.Messages[0].ToolCalls[0].ThoughtSignature)

	// 2. Target Gemini: strips Anthropic ThinkingBlocks and encrypted_reasoning;
	//    preserves Gemini thought parts and ThoughtSignatures.
	geminiReq := SanitizeThinkingForTarget(origReq, "vertex")
	require.NotNil(t, geminiReq.Thinking)
	assert.Empty(t, geminiReq.Thinking.Display)
	assert.Equal(t, "high", geminiReq.Thinking.ThinkingLevel)
	assert.Nil(t, geminiReq.Messages[0].ThinkingBlocks)
	require.Len(t, geminiReq.Messages[0].Content.Parts, 2)
	assert.Equal(t, "thought", geminiReq.Messages[0].Content.Parts[0].Type)
	assert.Equal(t, "sig-gemini-1", geminiReq.Messages[0].Content.Parts[0].ThoughtSignature)
	assert.Equal(t, "sig-gemini-tool", geminiReq.Messages[0].ToolCalls[0].ThoughtSignature)

	// 3. Target OpenAI: strips ALL ThinkingBlocks, ThoughtSignatures, thought/encrypted parts,
	//    ReasoningContent, and req.Thinking; preserves ReasoningEffort and visible text/tool_calls.
	openaiReq := SanitizeThinkingForTarget(origReq, "openai")
	assert.Nil(t, openaiReq.Thinking)
	require.NotNil(t, openaiReq.ReasoningEffort)
	assert.Equal(t, "high", *openaiReq.ReasoningEffort)
	assert.Nil(t, openaiReq.Messages[0].ThinkingBlocks)
	assert.Nil(t, openaiReq.Messages[0].ReasoningContent)
	require.Len(t, openaiReq.Messages[0].Content.Parts, 1)
	assert.Equal(t, "final answer", openaiReq.Messages[0].Content.Parts[0].GetText())
	assert.Empty(t, openaiReq.Messages[0].Content.Parts[0].ThoughtSignature)
	assert.Empty(t, openaiReq.Messages[0].ToolCalls[0].ThoughtSignature)

	// 4. Cross-deployment failover within same family (claude -> bedrock) strips signatures!
	bedrockFailover := SanitizeThinkingForFailover(origReq, "claude", "bedrock")
	assert.Nil(t, bedrockFailover.Messages[0].ThinkingBlocks)

	// 5. Original request MUST remain completely unmutated!
	assert.Len(t, origReq.Messages[0].ThinkingBlocks, 3)
	assert.Len(t, origReq.Messages[0].Content.Parts, 3)
	assert.Equal(t, "sig-gemini-tool", origReq.Messages[0].ToolCalls[0].ThoughtSignature)
	assert.NotNil(t, origReq.Thinking)
	assert.NotNil(t, origReq.Messages[0].ReasoningContent)
}
