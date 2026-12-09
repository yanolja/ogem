package routing

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func strPtr(s string) *string { return &s }

func textMsg(role, content string) openai.Message {
	c := content
	return openai.Message{
		Role:    role,
		Content: &openai.MessageContent{String: &c},
	}
}

func TestIsAutoModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "ogem/auto", want: true},
		{model: "openrouter/auto", want: true},
		{model: "auto", want: true},
		{model: "  OGEM/AUTO  ", want: true},
		{model: "OpenRouter/Auto", want: true},
		{model: "AUTO", want: true},
		{model: "gpt-6.2-sol", want: false},
		{model: "openai/auto", want: false},
		{model: "openrouter/free", want: false},
		{model: "ogem/free", want: false},
		{model: "", want: false},
	}

	for _, tc := range tests {
		if got := IsAutoModel(tc.model); got != tc.want {
			t.Errorf("IsAutoModel(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestIsFreeAutoModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{model: "openrouter/free", want: true},
		{model: "ogem/free", want: true},
		{model: "  OPENROUTER/FREE  ", want: true},
		{model: "Ogem/Free", want: true},
		{model: "openrouter/auto", want: false},
		{model: "ogem/auto", want: false},
		{model: "auto", want: false},
		{model: "free", want: false},
		{model: "meta-llama/llama-4-scout:free", want: false},
		{model: "", want: false},
	}

	for _, tc := range tests {
		if got := IsFreeAutoModel(tc.model); got != tc.want {
			t.Errorf("IsFreeAutoModel(%q) = %v, want %v", tc.model, got, tc.want)
		}
	}
}

func TestComplexityTierString(t *testing.T) {
	if TierFast.String() != "fast" {
		t.Fatalf("TierFast.String() = %q", TierFast.String())
	}
	if TierBalanced.String() != "balanced" {
		t.Fatalf("TierBalanced.String() = %q", TierBalanced.String())
	}
	if TierFrontier.String() != "frontier" {
		t.Fatalf("TierFrontier.String() = %q", TierFrontier.String())
	}
	if got := ComplexityTier(9).String(); got != "ComplexityTier(9)" {
		t.Fatalf("unknown tier String() = %q", got)
	}
}

func TestDefaultAutoRouterConfigIsolation(t *testing.T) {
	cfg1 := DefaultAutoRouterConfig()
	if len(cfg1.FastModels) == 0 || len(cfg1.BalancedModels) == 0 || len(cfg1.FrontierModels) == 0 {
		t.Fatalf("default config tiers must be non-empty: %+v", cfg1)
	}
	cfg1.FastModels[0] = "mutated"
	cfg2 := DefaultAutoRouterConfig()
	if cfg2.FastModels[0] == "mutated" {
		t.Fatal("mutating DefaultAutoRouterConfig() result affected subsequent calls")
	}
}

func TestSelectAutoModelClassification(t *testing.T) {
	allTierModels := []string{
		"gpt-6-luna",
		"gemini-3.5-flash-lite",
		"gpt-6.2-sol",
		"claude-sonnet-5-5",
		"gpt-6.2-astra",
		"claude-opus-5-5",
	}

	schema := orderedmap.New()
	schema.Set("type", "object")

	budget := int32(4096)

	tests := []struct {
		name      string
		req       *openai.ChatCompletionRequest
		wantTier  ComplexityTier
		wantModel string
	}{
		{
			name: "short simple QA selects fast tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", "What is the capital of France?")},
			},
			wantTier:  TierFast,
			wantModel: "gpt-6-luna",
		},
		{
			name: "disabled thinking and none reasoning stay fast",
			req: &openai.ChatCompletionRequest{
				Model:           "ogem/auto",
				ReasoningEffort: strPtr("none"),
				Thinking:        &openai.ThinkingConfig{Type: "disabled"},
				Messages:        []openai.Message{textMsg("user", "Improve this short greeting: hi")},
			},
			wantTier:  TierFast,
			wantModel: "gpt-6-luna",
		},
		{
			name: "tool definitions select balanced tier",
			req: &openai.ChatCompletionRequest{
				Model:    "openrouter/auto",
				Messages: []openai.Message{textMsg("user", "Check the weather in Seoul")},
				Tools: []openai.Tool{
					{
						Type: "function",
						Function: openai.FunctionTool{
							Name:        "get_weather",
							Description: strPtr("Fetch weather"),
							Parameters:  schema,
						},
					},
				},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "multimodal image part selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model: "ogem/auto",
				Messages: []openai.Message{
					{
						Role: "user",
						Content: &openai.MessageContent{
							Parts: []openai.Part{
								{Type: "text", Text: strPtr("What is in this photo?")},
								{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/cat.png"}},
							},
						},
					},
				},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "audio output selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Audio:    &openai.Audio{Format: "mp3", Voice: "alloy"},
				Messages: []openai.Message{textMsg("user", "Say hello")},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "structured json schema selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", "Extract name and age")},
				ResponseFormat: &openai.ResponseFormat{
					Type: "json_schema",
					JsonSchema: &openai.JsonSchema{
						Name:   "person",
						Schema: schema,
					},
				},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "single code block selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", "Explain:\n```go\nfunc add(a, b int) int { return a + b }\n```")},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "moderate multi-turn conversation selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model: "ogem/auto",
				Messages: []openai.Message{
					textMsg("user", "turn 1"),
					textMsg("assistant", "reply 1"),
					textMsg("user", "turn 2"),
					textMsg("assistant", "reply 2"),
					textMsg("user", "turn 3"),
					textMsg("assistant", "reply 3"),
				},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "moderate prompt length selects balanced tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", strings.Repeat("word ", 500))},
			},
			wantTier:  TierBalanced,
			wantModel: "gpt-6.2-sol",
		},
		{
			name: "explicit reasoning_effort selects frontier tier",
			req: &openai.ChatCompletionRequest{
				Model:           "ogem/auto",
				ReasoningEffort: strPtr("high"),
				Messages:        []openai.Message{textMsg("user", "Solve this puzzle")},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
		{
			name: "explicit thinking config selects frontier tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Thinking: &openai.ThinkingConfig{Type: "enabled", BudgetTokens: &budget},
				Messages: []openai.Message{textMsg("user", "Think carefully")},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
		{
			name: "very large input selects frontier tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", strings.Repeat("analysis text ", 3000))},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
		{
			name: "complex reasoning keyword selects frontier tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", "Perform a security audit and root cause analysis for this deadlock.")},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
		{
			name: "heavy multi-block coding selects frontier tier",
			req: &openai.ChatCompletionRequest{
				Model: "ogem/auto",
				Messages: []openai.Message{
					textMsg("user", "Compare these two implementations:\n```go\n"+strings.Repeat("x := 1\n", 200)+"```\n```go\n"+strings.Repeat("y := 2\n", 200)+"```"),
				},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
		{
			name: "many tools select frontier tier",
			req: &openai.ChatCompletionRequest{
				Model:    "ogem/auto",
				Messages: []openai.Message{textMsg("user", "Orchestrate deployment")},
				Functions: []openai.LegacyFunction{
					{Name: "f1"}, {Name: "f2"}, {Name: "f3"}, {Name: "f4"},
					{Name: "f5"}, {Name: "f6"}, {Name: "f7"}, {Name: "f8", Description: strPtr("last"), Parameters: schema},
				},
			},
			wantTier:  TierFrontier,
			wantModel: "gpt-6.2-astra",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			availCopy := append([]string(nil), allTierModels...)
			decision, err := SelectAutoModel(tc.req, allTierModels, AutoRouterConfig{})
			if err != nil {
				t.Fatalf("SelectAutoModel unexpected error: %v", err)
			}
			if !reflect.DeepEqual(allTierModels, availCopy) {
				t.Fatal("SelectAutoModel mutated availableModels slice")
			}
			if decision.Tier != tc.wantTier {
				t.Fatalf("Tier = %v, want %v (reason=%q)", decision.Tier, tc.wantTier, decision.Reason)
			}
			if decision.SelectedModel != tc.wantModel {
				t.Fatalf("SelectedModel = %q, want %q", decision.SelectedModel, tc.wantModel)
			}
			if decision.Reason == "" {
				t.Fatal("Reason must be non-empty")
			}
			if len(decision.Fallbacks) != len(allTierModels)-1 {
				t.Fatalf("Fallbacks len = %d, want %d (%v)", len(decision.Fallbacks), len(allTierModels)-1, decision.Fallbacks)
			}
		})
	}
}

func TestSelectAutoModelPrefixMatchingAndFallbacks(t *testing.T) {
	t.Run("provider-prefixed available models match case-insensitively", func(t *testing.T) {
		available := []string{
			"OpenAI/GPT-6.2-Sol",
			"anthropic/claude-opus-5-5",
			"groq/openai/gpt-oss-20b",
		}
		req := &openai.ChatCompletionRequest{
			Model:    "ogem/auto",
			Messages: []openai.Message{textMsg("user", "Refactor this code")},
		}
		decision, err := SelectAutoModel(req, available, AutoRouterConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.Tier != TierBalanced {
			t.Fatalf("Tier = %v, want balanced", decision.Tier)
		}
		if decision.SelectedModel != "OpenAI/GPT-6.2-Sol" {
			t.Fatalf("SelectedModel = %q, want OpenAI/GPT-6.2-Sol", decision.SelectedModel)
		}
		wantFallbacks := []string{"anthropic/claude-opus-5-5", "groq/openai/gpt-oss-20b"}
		if !reflect.DeepEqual(decision.Fallbacks, wantFallbacks) {
			t.Fatalf("Fallbacks = %v, want %v", decision.Fallbacks, wantFallbacks)
		}
	})

	t.Run("unprefixed available matches prefixed default", func(t *testing.T) {
		available := []string{"gpt-oss-20b"}
		req := &openai.ChatCompletionRequest{
			Model:    "auto",
			Messages: []openai.Message{textMsg("user", "hi")},
		}
		decision, err := SelectAutoModel(req, available, AutoRouterConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.SelectedModel != "gpt-oss-20b" {
			t.Fatalf("SelectedModel = %q, want gpt-oss-20b", decision.SelectedModel)
		}
	})

	t.Run("adjacent tier fallback when target tier unavailable", func(t *testing.T) {
		// Fast request, only balanced & frontier models available -> falls back to balanced first.
		available := []string{"claude-opus-5-5", "gemini-3.8-flash"}
		req := &openai.ChatCompletionRequest{
			Model:    "ogem/auto",
			Messages: []openai.Message{textMsg("user", "Hello!")},
		}
		decision, err := SelectAutoModel(req, available, AutoRouterConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.Tier != TierFast {
			t.Fatalf("Tier = %v, want fast", decision.Tier)
		}
		if decision.SelectedModel != "gemini-3.8-flash" {
			t.Fatalf("SelectedModel = %q, want gemini-3.8-flash", decision.SelectedModel)
		}
		if !reflect.DeepEqual(decision.Fallbacks, []string{"claude-opus-5-5"}) {
			t.Fatalf("Fallbacks = %v, want [claude-opus-5-5]", decision.Fallbacks)
		}
		if !strings.Contains(decision.Reason, "fell back to balanced tier") {
			t.Fatalf("expected fallback rationale in Reason, got %q", decision.Reason)
		}
	})

	t.Run("custom config overrides defaults", func(t *testing.T) {
		cfg := AutoRouterConfig{
			FastModels:     []string{"my-fast-model"},
			BalancedModels: []string{"my-balanced-model"},
			FrontierModels: []string{"my-frontier-model"},
		}
		available := []string{"my-frontier-model", "my-fast-model", "extra-custom"}
		req := &openai.ChatCompletionRequest{
			Model:    "ogem/auto",
			Messages: []openai.Message{textMsg("user", "Hello")},
		}
		decision, err := SelectAutoModel(req, available, cfg)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.SelectedModel != "my-fast-model" {
			t.Fatalf("SelectedModel = %q, want my-fast-model", decision.SelectedModel)
		}
		wantFallbacks := []string{"my-frontier-model", "extra-custom"}
		if !reflect.DeepEqual(decision.Fallbacks, wantFallbacks) {
			t.Fatalf("Fallbacks = %v, want %v", decision.Fallbacks, wantFallbacks)
		}
	})

	t.Run("unlisted custom models fall back cleanly", func(t *testing.T) {
		available := []string{"selfhosted/alpha", "selfhosted/beta"}
		req := &openai.ChatCompletionRequest{
			Model:    "ogem/auto",
			Messages: []openai.Message{textMsg("user", "hi")},
		}
		decision, err := SelectAutoModel(req, available, AutoRouterConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.SelectedModel != "selfhosted/alpha" {
			t.Fatalf("SelectedModel = %q, want selfhosted/alpha", decision.SelectedModel)
		}
		if !reflect.DeepEqual(decision.Fallbacks, []string{"selfhosted/beta"}) {
			t.Fatalf("Fallbacks = %v", decision.Fallbacks)
		}
	})

	t.Run("tool history and reasoning content signals", func(t *testing.T) {
		rc := strings.Repeat("reasoning ", 10)
		req := &openai.ChatCompletionRequest{
			Model: "ogem/auto",
			Messages: []openai.Message{
				textMsg("user", "run it"),
				{
					Role:             "assistant",
					ReasoningContent: &rc,
					ToolCalls: []openai.ToolCall{
						{Id: "c1", Type: "function", Function: &openai.FunctionCall{Name: "run", Arguments: "{}"}},
					},
					FunctionCall: &openai.FunctionCall{Name: "legacy", Arguments: "{}"},
				},
			},
		}
		decision, err := SelectAutoModel(req, []string{"gpt-6-luna", "gpt-6.2-sol"}, AutoRouterConfig{})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.Tier != TierBalanced || decision.SelectedModel != "gpt-6.2-sol" {
			t.Fatalf("got tier=%v model=%q, want balanced/gpt-6.2-sol", decision.Tier, decision.SelectedModel)
		}
	})
}

func TestSelectAutoModelFailClosed(t *testing.T) {
	req := &openai.ChatCompletionRequest{
		Model:    "ogem/auto",
		Messages: []openai.Message{textMsg("user", "hello")},
	}

	if _, err := SelectAutoModel(nil, []string{"gpt-6-luna"}, AutoRouterConfig{}); err == nil {
		t.Fatal("nil request expected error, got nil")
	}
	if _, err := SelectAutoModel(req, nil, AutoRouterConfig{}); !errors.Is(err, ErrNoAvailableModels) {
		t.Fatalf("empty available models error = %v, want ErrNoAvailableModels", err)
	}
	if _, err := SelectAutoModel(req, []string{"ogem/auto", "openrouter/auto", "auto", "openrouter/free", "ogem/free", "  "}, AutoRouterConfig{}); !errors.Is(err, ErrNoAvailableModels) {
		t.Fatalf("only auto aliases error = %v, want ErrNoAvailableModels", err)
	}
}

func TestSelectFreeAutoModel(t *testing.T) {
	freePool := []string{
		"openrouter/free",
		"ogem/free",
		"mistral-small-2603:free",
		"claude-sonnet-5-5:free",
		"gpt-6.2-astra:free",
		"ollama/qwen3.8:27b",
	}

	t.Run("selects matching :free fast tier model for simple query", func(t *testing.T) {
		poolCopy := append([]string(nil), freePool...)
		req := &openai.ChatCompletionRequest{
			Model:    "openrouter/free",
			Messages: []openai.Message{textMsg("user", "Say hi")},
		}
		decision, err := SelectFreeAutoModel(req, freePool)
		if err != nil {
			t.Fatalf("SelectFreeAutoModel unexpected error: %v", err)
		}
		if !reflect.DeepEqual(freePool, poolCopy) {
			t.Fatal("SelectFreeAutoModel mutated input slice")
		}
		if decision.Tier != TierFast {
			t.Fatalf("Tier = %v, want fast", decision.Tier)
		}
		if decision.SelectedModel != "mistral-small-2603:free" {
			t.Fatalf("SelectedModel = %q, want mistral-small-2603:free", decision.SelectedModel)
		}
		if !strings.HasPrefix(decision.Reason, "free auto-router:") {
			t.Fatalf("Reason = %q, want prefix 'free auto-router:'", decision.Reason)
		}
		// Meta-router aliases must be stripped from fallbacks.
		wantFallbacks := []string{"claude-sonnet-5-5:free", "gpt-6.2-astra:free", "ollama/qwen3.8:27b"}
		if !reflect.DeepEqual(decision.Fallbacks, wantFallbacks) {
			t.Fatalf("Fallbacks = %v, want %v", decision.Fallbacks, wantFallbacks)
		}
	})

	t.Run("selects frontier :free model for complex reasoning query", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model:           "ogem/free",
			ReasoningEffort: strPtr("high"),
			Messages:        []openai.Message{textMsg("user", "Prove this theorem")},
		}
		decision, err := SelectFreeAutoModel(req, freePool)
		if err != nil {
			t.Fatalf("SelectFreeAutoModel unexpected error: %v", err)
		}
		if decision.Tier != TierFrontier || decision.SelectedModel != "gpt-6.2-astra:free" {
			t.Fatalf("got tier=%v model=%q, want frontier/gpt-6.2-astra:free", decision.Tier, decision.SelectedModel)
		}
	})

	t.Run("matches unprefixed :free model against prefixed default", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model:    "openrouter/free",
			Messages: []openai.Message{textMsg("user", "hello")},
		}
		decision, err := SelectFreeAutoModel(req, []string{"custom/free", "gpt-oss-20b:free"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.SelectedModel != "gpt-oss-20b:free" {
			t.Fatalf("SelectedModel = %q, want gpt-oss-20b:free", decision.SelectedModel)
		}
	})

	t.Run("falls back deterministically for custom local free models", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model:    "ogem/free",
			Messages: []openai.Message{textMsg("user", "hello")},
		}
		decision, err := SelectFreeAutoModel(req, []string{"ollama/qwen3.8:27b", "ollama/llama4:scout"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if decision.SelectedModel != "ollama/qwen3.8:27b" {
			t.Fatalf("SelectedModel = %q, want ollama/qwen3.8:27b", decision.SelectedModel)
		}
		if !reflect.DeepEqual(decision.Fallbacks, []string{"ollama/llama4:scout"}) {
			t.Fatalf("Fallbacks = %v, want [ollama/llama4:scout]", decision.Fallbacks)
		}
	})

	t.Run("fails closed on nil request or no routable free models", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model:    "openrouter/free",
			Messages: []openai.Message{textMsg("user", "hi")},
		}
		if _, err := SelectFreeAutoModel(nil, []string{"ollama/qwen3.8:27b"}); err == nil {
			t.Fatal("nil request expected error")
		}
		if _, err := SelectFreeAutoModel(req, nil); !errors.Is(err, ErrNoAvailableModels) {
			t.Fatalf("nil pool error = %v, want ErrNoAvailableModels", err)
		}
		if _, err := SelectFreeAutoModel(req, []string{"openrouter/free", "ogem/free", "ogem/auto", "  "}); !errors.Is(err, ErrNoAvailableModels) {
			t.Fatalf("meta-only pool error = %v, want ErrNoAvailableModels", err)
		}
	})
}
