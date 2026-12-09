package protocol

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/orderedmap"
)

func testStrPtr(s string) *string { return &s }

func testMsg(role, text string) openai.Message {
	t := text
	return openai.Message{
		Role:    role,
		Content: &openai.MessageContent{String: &t},
	}
}

func assertNoOrphanedToolMessages(t *testing.T, msgs []openai.Message) {
	t.Helper()
	var activeToolCallIDs map[string]bool
	for i, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		switch role {
		case "assistant":
			if len(m.ToolCalls) > 0 {
				activeToolCallIDs = make(map[string]bool, len(m.ToolCalls))
				for _, tc := range m.ToolCalls {
					activeToolCallIDs[tc.Id] = true
				}
			} else if m.FunctionCall != nil {
				activeToolCallIDs = map[string]bool{"__legacy__": true}
			} else {
				activeToolCallIDs = nil
			}
		case "tool":
			if len(activeToolCallIDs) == 0 {
				t.Fatalf("orphaned tool message at index %d (tool_call_id=%v)", i, m.ToolCallId)
			}
			if m.ToolCallId != nil && !activeToolCallIDs[*m.ToolCallId] {
				t.Fatalf("tool message at index %d references unknown tool_call_id %q", i, *m.ToolCallId)
			}
		case "function":
			if len(activeToolCallIDs) == 0 {
				t.Fatalf("orphaned function message at index %d", i)
			}
		default:
			activeToolCallIDs = nil
		}
	}
}

func TestApplyMiddleOutTransformNoOps(t *testing.T) {
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			testMsg("system", "Be concise."),
			testMsg("user", "Hi!"),
		},
	}

	if out, changed := ApplyMiddleOutTransform(nil, 1000, 100); out != nil || changed {
		t.Fatalf("nil req: got (%v, %v), want (nil, false)", out, changed)
	}
	if out, changed := ApplyMiddleOutTransform(req, 0, 0); out != req || changed {
		t.Fatalf("non-positive context window: got changed=%v, want false", changed)
	}
	if out, changed := ApplyMiddleOutTransform(req, 100, 100); out != req || changed {
		t.Fatalf("zero effective budget: got changed=%v, want false", changed)
	}
	if out, changed := ApplyMiddleOutTransform(&openai.ChatCompletionRequest{Model: "m"}, 100, 10); changed || out == nil {
		t.Fatalf("empty messages: got changed=%v, want false", changed)
	}
	if out, changed := ApplyMiddleOutTransform(req, 4096, 512); out != req || changed {
		t.Fatalf("under-budget request: got changed=%v, want false", changed)
	}
	if out, changed := ApplyMiddleOutTransform(req, 4096, -50); out != req || changed {
		t.Fatalf("negative reserve under budget: got changed=%v, want false", changed)
	}
}

func TestApplyMiddleOutTransformMultiTurnOmission(t *testing.T) {
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			testMsg("developer", "Follow org policy."),
			testMsg("system", "You are a concise assistant."),
			testMsg("user", "Initial objective: summarize logs."),
			testMsg("assistant", "Middle turn 1: "+strings.Repeat("alpha ", 60)),
			testMsg("user", "Middle turn 2: "+strings.Repeat("beta ", 60)),
			testMsg("assistant", "Middle turn 3: "+strings.Repeat("gamma ", 60)),
			testMsg("user", "Middle turn 4: "+strings.Repeat("delta ", 60)),
			testMsg("assistant", "Recent reply before latest."),
			testMsg("user", "Final question: what failed?"),
		},
	}

	origSnapshot := cloneMessages(req.Messages)
	origTokens := EstimateChatTokens(req)
	budget := 160
	reserve := 40
	contextWindow := budget + reserve
	if origTokens <= budget {
		t.Fatalf("test setup error: origTokens=%d should exceed budget=%d", origTokens, budget)
	}

	out, changed := ApplyMiddleOutTransform(req, contextWindow, reserve)
	if !changed {
		t.Fatal("expected middle-out transform to trigger")
	}
	if out == req {
		t.Fatal("transformed request must be a new struct, not the input pointer")
	}
	if !reflect.DeepEqual(req.Messages, origSnapshot) {
		t.Fatal("ApplyMiddleOutTransform mutated caller req.Messages")
	}
	if gotTokens := EstimateChatTokens(out); gotTokens > budget {
		t.Fatalf("transformed tokens %d exceeds budget %d", gotTokens, budget)
	}

	// Leading developer + system + first user must be preserved in order.
	if len(out.Messages) < 5 {
		t.Fatalf("unexpectedly short message list: %d", len(out.Messages))
	}
	if out.Messages[0].Role != "developer" || *out.Messages[0].Content.String != "Follow org policy." {
		t.Fatalf("leading developer message altered: %+v", out.Messages[0])
	}
	if out.Messages[1].Role != "system" || *out.Messages[1].Content.String != "You are a concise assistant." {
		t.Fatalf("leading system message altered: %+v", out.Messages[1])
	}
	if out.Messages[2].Role != "user" || *out.Messages[2].Content.String != "Initial objective: summarize logs." {
		t.Fatalf("first user message altered: %+v", out.Messages[2])
	}

	// Single omission notice must appear between first user and recent tail.
	noticeText := *out.Messages[3].Content.String
	if !strings.Contains(noticeText, "[middle-out:") || !strings.Contains(noticeText, "earlier messages omitted to fit context window]") {
		t.Fatalf("expected middle-out notice at index 3, got %q", noticeText)
	}

	// Most recent turn must be preserved at the tail.
	last := out.Messages[len(out.Messages)-1]
	if last.Role != "user" || *last.Content.String != "Final question: what failed?" {
		t.Fatalf("latest user turn not preserved: %+v", last)
	}
}

func TestApplyMiddleOutTransformAtomicToolPairs(t *testing.T) {
	t.Run("drops middle tool_call and tool_result pair atomically", func(t *testing.T) {
		call1 := "call_old_1"
		call2 := "call_recent_2"
		call3 := "call_recent_3"
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				testMsg("system", "Use tools carefully."),
				testMsg("user", "Inspect cluster health."),
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: call1, Type: "function", Function: &openai.FunctionCall{Name: "dump_logs", Arguments: `{"node":"a"}`}},
					},
				},
				{
					Role:       "tool",
					ToolCallId: &call1,
					Content:    &openai.MessageContent{String: testStrPtr(strings.Repeat("logline ", 160))},
				},
				{
					Role: "assistant",
					ToolCalls: []openai.ToolCall{
						{Id: call2, Type: "function", Function: &openai.FunctionCall{Name: "get_cpu", Arguments: `{}`}},
						{Id: call3, Type: "function", Function: &openai.FunctionCall{Name: "get_mem", Arguments: `{}`}},
					},
				},
				{
					Role:       "tool",
					ToolCallId: &call2,
					Content:    &openai.MessageContent{String: testStrPtr(`{"cpu": 42}`)},
				},
				{
					Role:       "tool",
					ToolCallId: &call3,
					Content:    &openai.MessageContent{String: testStrPtr(`{"mem": 64}`)},
				},
				testMsg("assistant", "CPU is 42% and memory is 64%."),
				testMsg("user", "Great, anything else?"),
			},
		}

		// Budget fits system + user1 + notice + recent parallel tool pair + final turns,
		// forcing the older assistant+tool pair to be omitted atomically.
		budget := 220
		out, changed := ApplyMiddleOutTransform(req, budget+50, 50)
		if !changed {
			t.Fatal("expected middle-out transform to trigger")
		}
		if EstimateChatTokens(out) > budget {
			t.Fatalf("tokens %d > budget %d", EstimateChatTokens(out), budget)
		}
		assertNoOrphanedToolMessages(t, out.Messages)

		// Verify the notice reports 2 omitted messages (assistant + tool).
		foundNotice := false
		foundRecentTool2 := false
		foundRecentTool3 := false
		for _, m := range out.Messages {
			if m.Content != nil && m.Content.String != nil && strings.Contains(*m.Content.String, "[middle-out: 2 earlier messages omitted") {
				foundNotice = true
			}
			if m.Role == "tool" && m.ToolCallId != nil {
				if *m.ToolCallId == call1 {
					t.Fatal("old tool result call_old_1 should have been dropped atomically with its assistant call")
				}
				if *m.ToolCallId == call2 {
					foundRecentTool2 = true
				}
				if *m.ToolCallId == call3 {
					foundRecentTool3 = true
				}
			}
		}
		if !foundNotice {
			t.Fatalf("expected 2-message omission notice in %+v", out.Messages)
		}
		if !foundRecentTool2 || !foundRecentTool3 {
			t.Fatalf("expected recent parallel tool pair to remain intact (call2=%v, call3=%v)", foundRecentTool2, foundRecentTool3)
		}
	})

	t.Run("drops legacy function_call + function pair atomically", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				testMsg("user", "Start"),
				{
					Role:         "assistant",
					FunctionCall: &openai.FunctionCall{Name: "big_fetch", Arguments: `{}`},
				},
				{
					Role:    "function",
					Name:    testStrPtr("big_fetch"),
					Content: &openai.MessageContent{String: testStrPtr(strings.Repeat("payload ", 200))},
				},
				testMsg("user", "Final short question"),
			},
		}

		out, changed := ApplyMiddleOutTransform(req, 120, 20)
		if !changed {
			t.Fatal("expected transform")
		}
		if EstimateChatTokens(out) > 100 {
			t.Fatalf("tokens %d > 100", EstimateChatTokens(out))
		}
		assertNoOrphanedToolMessages(t, out.Messages)
	})
}

func TestApplyMiddleOutTransformSingleHugeMessageTruncation(t *testing.T) {
	head := "HEAD_MARKER_START "
	middle := strings.Repeat("middle filler content with 한국어 and 🚀 emojis ", 200)
	tail := " TAIL_MARKER_END"
	hugeText := head + middle + tail

	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			testMsg("system", "Keep me intact."),
			testMsg("user", hugeText),
		},
	}

	budget := 150
	out, changed := ApplyMiddleOutTransform(req, budget+50, 50)
	if !changed {
		t.Fatal("expected truncation to trigger")
	}
	if EstimateChatTokens(out) > budget {
		t.Fatalf("tokens %d > budget %d", EstimateChatTokens(out), budget)
	}
	// Short system prompt must remain completely untouched via water-filling.
	if *out.Messages[0].Content.String != "Keep me intact." {
		t.Fatalf("system message was unexpectedly truncated: %q", *out.Messages[0].Content.String)
	}
	gotUser := *out.Messages[1].Content.String
	if !strings.HasPrefix(gotUser, "HEAD_MARKER") {
		t.Fatalf("truncated user message lost head: %q", gotUser)
	}
	if !strings.HasSuffix(gotUser, "TAIL_MARKER_END") {
		t.Fatalf("truncated user message lost tail: %q", gotUser)
	}
	if !strings.Contains(gotUser, "... [truncated] ...") {
		t.Fatalf("truncated user message missing marker: %q", gotUser)
	}
	// Verify caller input remained untouched.
	if *req.Messages[1].Content.String != hugeText {
		t.Fatal("caller's huge message string was mutated")
	}
}

func TestApplyMiddleOutTransformMultimodalAndEdgeCases(t *testing.T) {
	t.Run("multimodal parts, reasoning content, and deep copy immutability", func(t *testing.T) {
		longPart := "BEGIN_PART " + strings.Repeat("multimodal text content ", 180) + " END_PART"
		longReasoning := "REASON_START " + strings.Repeat("thinking step ", 150) + " REASON_END"
		anns := []openai.Annotation{
			{Type: "url_citation", UrlCitation: &openai.UrlCitation{Title: "doc", Url: "https://example.com"}},
		}
		audioData := "abc"
		exp := int64(12345)
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				{
					Role:             "assistant",
					ReasoningContent: &longReasoning,
					Content: &openai.MessageContent{
						Parts: []openai.Part{
							newTextPart(longPart, &openai.CacheControl{Type: "ephemeral"}),
							newImagePart("https://example.com/img.png", "low", nil),
						},
					},
					Annotations: &anns,
					Audio:       &openai.AudioResponse{Data: &audioData, ExpiresAt: &exp},
				},
			},
		}

		budget := 220
		out, changed := ApplyMiddleOutTransform(req, budget, 0)
		if !changed {
			t.Fatal("expected transform on oversized multimodal message")
		}
		if EstimateChatTokens(out) > budget {
			t.Fatalf("tokens %d > budget %d", EstimateChatTokens(out), budget)
		}
		// Mutate transformed output and verify caller data is isolated.
		out.Messages[0].Content.Parts[1].ImageURL.URL = "https://mutated.example"
		(*out.Messages[0].Annotations)[0].UrlCitation.Title = "mutated"
		*out.Messages[0].Audio.Data = "mutated"

		if req.Messages[0].Content.Parts[0].GetText() != longPart {
			t.Fatal("caller Part text was mutated")
		}
		if req.Messages[0].Content.Parts[1].ImageURL.URL != "https://example.com/img.png" {
			t.Fatal("caller ImageURL was mutated")
		}
		if (*req.Messages[0].Annotations)[0].UrlCitation.Title != "doc" {
			t.Fatal("caller Annotations were mutated")
		}
		if *req.Messages[0].Audio.Data != "abc" {
			t.Fatal("caller Audio was mutated")
		}
	})

	t.Run("leading assistant before first user omits pre-user turn", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				testMsg("assistant", "Greeting "+strings.Repeat("intro ", 120)),
				testMsg("user", "My actual question."),
				testMsg("assistant", "Short answer."),
			},
		}
		out, changed := ApplyMiddleOutTransform(req, 90, 10)
		if !changed {
			t.Fatal("expected pre-user assistant message to be omitted")
		}
		if EstimateChatTokens(out) > 80 {
			t.Fatalf("tokens %d > 80", EstimateChatTokens(out))
		}
		if out.Messages[0].Role != "user" || *out.Messages[0].Content.String != "My actual question." {
			t.Fatalf("first user message not anchored at index 0: %+v", out.Messages[0])
		}
	})

	t.Run("huge latest turn keeps latest turn truncated while omitting middle", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				testMsg("system", "Sys"),
				testMsg("user", "First"),
				testMsg("assistant", "Old middle reply"),
				testMsg("user", "HEAD_LATEST "+strings.Repeat("giant dump ", 200)+" TAIL_LATEST"),
			},
		}
		budget := 120
		out, changed := ApplyMiddleOutTransform(req, budget, 0)
		if !changed {
			t.Fatal("expected middle omission plus tail truncation")
		}
		if EstimateChatTokens(out) > budget {
			t.Fatalf("tokens %d > budget %d", EstimateChatTokens(out), budget)
		}
		last := *out.Messages[len(out.Messages)-1].Content.String
		if !strings.HasPrefix(last, "HEAD_LATEST") || !strings.HasSuffix(last, "TAIL_LATEST") {
			t.Fatalf("latest turn head/tail not preserved: %q", last)
		}
	})

	t.Run("truncateMiddleToTokens small token budgets", func(t *testing.T) {
		long := "abcdefghij1234567890klmnopqrstuvwxyz"
		if got := truncateMiddleToTokens(long, 0); got != "" {
			t.Fatalf("maxTokens=0 got %q, want empty", got)
		}
		if got := truncateMiddleToTokens("hi", 100); got != "hi" {
			t.Fatalf("under-budget got %q, want hi", got)
		}
		if got := truncateMiddleToTokens(long, 5); got != "[truncated]" {
			t.Fatalf("small budget 5 got %q, want [truncated]", got)
		}
		if got := truncateMiddleToTokens(long, 2); EstimateTextTokens(got) > 2 {
			t.Fatalf("tiny budget 2 exceeded: %q (%d tokens)", got, EstimateTextTokens(got))
		}
	})
}

func TestApplyMiddleOutTransformStrict(t *testing.T) {
	t.Run("fails closed when reserveOutputTokens >= contextWindow", func(t *testing.T) {
		maxTok := int32(4096)
		req := &openai.ChatCompletionRequest{
			Model:     "gpt-6.2-sol",
			MaxTokens: &maxTok,
			Messages:  []openai.Message{testMsg("user", "hi")},
		}
		out, applied, err := ApplyMiddleOutTransformStrict(req, 4096, 4096)
		if !errors.Is(err, ErrContextWindowExceeded) || out != nil || applied {
			t.Fatalf("got (%v, %v, %v), want (nil, false, ErrContextWindowExceeded)", out, applied, err)
		}
		// Must never mutate caller's MaxTokens.
		if *req.MaxTokens != 4096 {
			t.Fatalf("MaxTokens was mutated to %d", *req.MaxTokens)
		}
	})

	t.Run("fails closed when fixed tool schemas exceed remaining window", func(t *testing.T) {
		params := orderedmap.New()
		params.Set("type", "object")
		params.Set("description", strings.Repeat("schema_field_doc ", 300))
		desc := strings.Repeat("giant tool description ", 100)
		req := &openai.ChatCompletionRequest{
			Model:    "gpt-6.2-sol",
			Messages: []openai.Message{testMsg("user", "call the tool")},
			Tools: []openai.Tool{{
				Type: "function",
				Function: openai.FunctionTool{
					Name:        "huge_tool",
					Description: &desc,
					Parameters:  params,
				},
			}},
		}

		out, applied, err := ApplyMiddleOutTransformStrict(req, 200, 50)
		if !errors.Is(err, ErrContextWindowExceeded) || out != nil || applied {
			t.Fatalf("fixed tool schema overflow got (%v, %v, %v), want ErrContextWindowExceeded", out, applied, err)
		}
	})

	t.Run("fails closed when fixed high-detail images exceed remaining window", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						newImagePart("https://example.com/1.png", "high", nil),
						newImagePart("https://example.com/2.png", "high", nil),
					},
				},
			}},
		}
		// Two high-detail images cost ~1530 fixed tokens; window 1000 with reserve 100 cannot fit.
		out, applied, err := ApplyMiddleOutTransformStrict(req, 1000, 100)
		if !errors.Is(err, ErrContextWindowExceeded) || out != nil || applied {
			t.Fatalf("fixed image overflow got (%v, %v, %v), want ErrContextWindowExceeded", out, applied, err)
		}
	})

	t.Run("succeeds when compressible text fits within contextWindow - reserveOutputTokens", func(t *testing.T) {
		req := &openai.ChatCompletionRequest{
			Model: "gpt-6.2-sol",
			Messages: []openai.Message{
				testMsg("system", "Be brief."),
				testMsg("user", "START "+strings.Repeat("word ", 400)+" END"),
			},
		}
		out, applied, err := ApplyMiddleOutTransformStrict(req, 200, 50)
		if err != nil || !applied || out == nil {
			t.Fatalf("expected successful compression, got (%v, %v, %v)", out, applied, err)
		}
		if EstimateChatTokens(out)+50 > 200 {
			t.Fatalf("compressed tokens %d + reserve 50 > 200", EstimateChatTokens(out))
		}
	})
}

func TestTransformsWaveA2_DeepCloneAndSignedThoughtProtection(t *testing.T) {
	boolPtr := func(b bool) *bool { return &b }
	signedThoughtText := "SIGNED_THOUGHT " + strings.Repeat("immutable thought ", 60)
	longUserText := "USER_HEAD " + strings.Repeat("compressible user text ", 200) + " USER_TAIL"

	req := &openai.ChatCompletionRequest{
		Model: "gemini-3.8-flash",
		Messages: []openai.Message{
			{
				Role:         "user",
				IsError:      boolPtr(true),
				CacheControl: &openai.CacheControl{Type: "ephemeral", TTL: testStrPtr("1h")},
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: testStrPtr(longUserText)},
						{Type: "input_audio", InputAudio: &openai.InputAudio{Data: "AA==", Format: "wav"}},
						{Type: "file", File: &openai.FilePart{
							FileID:   "file_1",
							FileData: "ZGF0YQ==",
							Filename: "a.pdf",
						}},
						{Type: "refusal", Refusal: testStrPtr("orig refusal")},
						{Type: "document", Document: &openai.DocumentPart{
							SourceType:       "text",
							Text:             "doc text",
							Title:            "Title",
							Context:          "Ctx",
							CitationsEnabled: boolPtr(true),
						}},
					},
				},
			},
			{
				Role: "assistant",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "thought", Text: testStrPtr(signedThoughtText), ThoughtSignature: "sig_must_not_corrupt"},
						{Type: "text", Text: testStrPtr("VISIBLE_HEAD " + strings.Repeat("visible filler ", 180) + " VISIBLE_TAIL")},
					},
				},
				ThinkingBlocks: []openai.ThinkingBlock{
					{Type: "thinking", Thinking: "step", Signature: "sig_a"},
					{Type: "redacted_thinking", Data: "enc"},
				},
			},
		},
	}

	out, changed := ApplyMiddleOutTransform(req, 500, 0)
	if !changed {
		t.Fatal("expected middle-out truncation to run")
	}

	// Signed thought part MUST NOT be truncated (would invalidate upstream signature).
	gotSignedThought := out.Messages[1].Content.Parts[0].GetText()
	if gotSignedThought != signedThoughtText {
		t.Fatalf("signed thought part was corrupted: got len=%d, want len=%d", len(gotSignedThought), len(signedThoughtText))
	}

	// Mutating cloned fields must NOT affect original req.
	*out.Messages[0].CacheControl.TTL = "mutated"
	out.Messages[0].Content.Parts[1].InputAudio.Data = "mutated"
	out.Messages[0].Content.Parts[2].File.FileID = "mutated"
	*out.Messages[0].Content.Parts[3].Refusal = "mutated"
	*out.Messages[0].Content.Parts[4].Document.CitationsEnabled = false
	out.Messages[1].ThinkingBlocks[0].Thinking = "mutated"

	if *req.Messages[0].CacheControl.TTL != "1h" {
		t.Fatal("caller CacheControl was mutated")
	}
	if req.Messages[0].Content.Parts[1].InputAudio.Data != "AA==" {
		t.Fatal("caller InputAudio was mutated")
	}
	if req.Messages[0].Content.Parts[2].File.FileID != "file_1" {
		t.Fatal("caller FilePart was mutated")
	}
	if *req.Messages[0].Content.Parts[3].Refusal != "orig refusal" {
		t.Fatal("caller Refusal was mutated")
	}
	if !*req.Messages[0].Content.Parts[4].Document.CitationsEnabled {
		t.Fatal("caller Document.CitationsEnabled was mutated")
	}
	if req.Messages[1].ThinkingBlocks[0].Thinking != "step" {
		t.Fatal("caller ThinkingBlocks was mutated")
	}
}
