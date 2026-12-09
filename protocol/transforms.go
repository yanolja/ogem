package protocol

import (
	"errors"
	"fmt"
	"strings"

	"github.com/yanolja/ogem/openai"
)

const middleTruncateMarker = " ... [truncated] ... "

// ErrContextWindowExceeded indicates that a request's fixed non-droppable
// content (such as tool schemas, images, or message framing) plus the requested
// reserved output tokens exceed the model's context window even after applying
// middle-out compression.
var ErrContextWindowExceeded = errors.New("request fixed content and requested output exceed model context window")

type turnUnit struct {
	messages []openai.Message
	tokens   int
}

type textSlot struct {
	get func() string
	set func(string)
}

// ApplyMiddleOutTransform compresses an over-budget chat completion request
// using OpenRouter-style middle-out truncation without mutating req or its
// message slice.
//
// Returns (req, false) untouched when req is nil, contextWindow is non-positive,
// the resulting input budget is non-positive, or the request already fits within
// contextWindow - reserveOutputTokens.
func ApplyMiddleOutTransform(req *openai.ChatCompletionRequest, contextWindow int, reserveOutputTokens int) (*openai.ChatCompletionRequest, bool) {
	if req == nil || contextWindow <= 0 || len(req.Messages) == 0 {
		return req, false
	}
	if reserveOutputTokens < 0 {
		reserveOutputTokens = 0
	}
	budget := contextWindow - reserveOutputTokens
	if budget <= 0 {
		return req, false
	}
	if EstimateChatTokens(req) <= budget {
		return req, false
	}
	return applyMiddleOutCore(req, budget)
}

// ApplyMiddleOutTransformStrict applies middle-out compression while strictly
// honoring reserveOutputTokens and failing closed with ErrContextWindowExceeded
// whenever reserveOutputTokens >= contextWindow or the compressed request plus
// reserveOutputTokens still exceeds contextWindow (for example, due to large
// fixed tool schemas or images). It never mutates req or shrinks an explicit
// reserveOutputTokens allowance.
func ApplyMiddleOutTransformStrict(req *openai.ChatCompletionRequest, contextWindow int, reserveOutputTokens int) (*openai.ChatCompletionRequest, bool, error) {
	if req == nil || contextWindow <= 0 {
		return req, false, nil
	}
	if reserveOutputTokens < 0 {
		reserveOutputTokens = 0
	}
	if reserveOutputTokens >= contextWindow {
		return nil, false, ErrContextWindowExceeded
	}
	budget := contextWindow - reserveOutputTokens
	if len(req.Messages) == 0 {
		if EstimateChatTokens(req)+reserveOutputTokens > contextWindow {
			return nil, false, ErrContextWindowExceeded
		}
		return req, false, nil
	}
	if EstimateChatTokens(req) <= budget {
		return req, false, nil
	}

	out, applied := applyMiddleOutCore(req, budget)
	if EstimateChatTokens(out)+reserveOutputTokens > contextWindow {
		return nil, false, ErrContextWindowExceeded
	}
	return out, applied, nil
}

func applyMiddleOutCore(req *openai.ChatCompletionRequest, budget int) (*openai.ChatCompletionRequest, bool) {
	nonMessageTokens := estimateNonMessageTokens(req)
	fixedOverhead := nonMessageTokens + chatReplyPrimingTokens

	// Separate leading system/developer instructions from conversational turns.
	systemEnd := 0
	for systemEnd < len(req.Messages) && isLeadingSystemRole(req.Messages[systemEnd].Role) {
		systemEnd++
	}
	prefixSystem := req.Messages[:systemEnd]
	rest := req.Messages[systemEnd:]

	units := groupAtomicTurnUnits(rest)

	// Anchor the first user turn so original task intent is preserved.
	firstUserIdx := -1
	for i, u := range units {
		if len(u.messages) > 0 && isUserRole(u.messages[0].Role) {
			firstUserIdx = i
			break
		}
	}

	var (
		headMsgs        []openai.Message
		preUserMsgCount int
		tailUnits       []turnUnit
	)
	if firstUserIdx >= 0 {
		headMsgs = make([]openai.Message, 0, len(prefixSystem)+len(units[firstUserIdx].messages))
		headMsgs = append(headMsgs, prefixSystem...)
		headMsgs = append(headMsgs, units[firstUserIdx].messages...)
		for i := 0; i < firstUserIdx; i++ {
			preUserMsgCount += len(units[i].messages)
		}
		tailUnits = units[firstUserIdx+1:]
	} else {
		headMsgs = prefixSystem
		tailUnits = units
	}

	headTokens := 0
	for _, m := range headMsgs {
		headTokens += estimateSingleMessageTokens(m)
	}

	// Precompute suffix token totals and omitted message counts so we keep the
	// largest possible contiguous suffix of recent atomic turns.
	mCount := len(tailUnits)
	suffixTokens := make([]int, mCount+1)
	for i := mCount - 1; i >= 0; i-- {
		suffixTokens[i] = suffixTokens[i+1] + tailUnits[i].tokens
	}

	omittedPrefixMsgs := make([]int, mCount+1)
	omittedPrefixMsgs[0] = preUserMsgCount
	for i := 0; i < mCount; i++ {
		omittedPrefixMsgs[i+1] = omittedPrefixMsgs[i] + len(tailUnits[i].messages)
	}

	selectedStart := -1
	for k := 0; k < mCount; k++ {
		omitted := omittedPrefixMsgs[k]
		if omitted == 0 {
			continue
		}
		notice := makeMiddleOutNotice(omitted)
		total := fixedOverhead + headTokens + estimateSingleMessageTokens(notice) + suffixTokens[k]
		if total <= budget {
			selectedStart = k
			break
		}
	}

	var (
		keptMsgs     []openai.Message
		noticeIdx    = -1
		omittedCount int
	)

	if selectedStart >= 0 {
		omittedCount = omittedPrefixMsgs[selectedStart]
		keptMsgs = assembleKeptMessages(headMsgs, omittedCount, tailUnits[selectedStart:], &noticeIdx)
	} else {
		// Even the smallest multi-turn suffix exceeds budget; keep head plus the
		// latest atomic turn (if any) and middle-truncate oversized text to fit.
		var keptTail []turnUnit
		if mCount > 0 {
			omittedCount = omittedPrefixMsgs[mCount-1]
			keptTail = tailUnits[mCount-1:]
		} else {
			omittedCount = preUserMsgCount
		}
		keptMsgs = assembleKeptMessages(headMsgs, omittedCount, keptTail, &noticeIdx)
	}

	out := *req
	out.Messages = keptMsgs

	truncated := false
	if EstimateChatTokens(&out) > budget {
		truncated = truncateOversizedMessages(&out, budget, noticeIdx)
	}

	if omittedCount == 0 && !truncated {
		return req, false
	}
	return &out, true
}

func isLeadingSystemRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "system", "developer":
		return true
	default:
		return false
	}
}

func isUserRole(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), "user")
}

func isToolResultRole(role string) bool {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "tool", "function":
		return true
	default:
		return false
	}
}

// groupAtomicTurnUnits keeps each assistant tool-call message bound to its
// immediately following tool/function response messages so dropping middle
// history never produces orphaned tool responses rejected by providers.
func groupAtomicTurnUnits(messages []openai.Message) []turnUnit {
	units := make([]turnUnit, 0, len(messages))
	for i := 0; i < len(messages); {
		m := messages[i]
		end := i + 1
		if strings.EqualFold(strings.TrimSpace(m.Role), "assistant") &&
			(len(m.ToolCalls) > 0 || m.FunctionCall != nil) {
			for end < len(messages) && isToolResultRole(messages[end].Role) {
				end++
			}
		}
		group := messages[i:end]
		toks := 0
		for _, gm := range group {
			toks += estimateSingleMessageTokens(gm)
		}
		units = append(units, turnUnit{
			messages: group,
			tokens:   toks,
		})
		i = end
	}
	return units
}

func makeMiddleOutNotice(omittedCount int) openai.Message {
	text := fmt.Sprintf("[middle-out: %d earlier messages omitted to fit context window]", omittedCount)
	return openai.Message{
		Role:    "system",
		Content: &openai.MessageContent{String: &text},
	}
}

func assembleKeptMessages(head []openai.Message, omittedCount int, tail []turnUnit, noticeIdx *int) []openai.Message {
	totalMsgs := len(head)
	if omittedCount > 0 {
		totalMsgs++
	}
	for _, u := range tail {
		totalMsgs += len(u.messages)
	}

	out := make([]openai.Message, 0, totalMsgs)
	for _, m := range head {
		out = append(out, cloneMessage(m))
	}
	if omittedCount > 0 {
		*noticeIdx = len(out)
		out = append(out, makeMiddleOutNotice(omittedCount))
	}
	for _, u := range tail {
		for _, m := range u.messages {
			out = append(out, cloneMessage(m))
		}
	}
	return out
}

func estimateNonMessageTokens(req *openai.ChatCompletionRequest) int {
	if req == nil {
		return 0
	}
	return EstimateChatTokens(&openai.ChatCompletionRequest{
		Tools:          req.Tools,
		Functions:      req.Functions,
		ToolChoice:     req.ToolChoice,
		ResponseFormat: req.ResponseFormat,
	})
}

func estimateSingleMessageTokens(msg openai.Message) int {
	return EstimateChatTokens(&openai.ChatCompletionRequest{
		Messages: []openai.Message{msg},
	}) - chatReplyPrimingTokens
}

func truncateOversizedMessages(req *openai.ChatCompletionRequest, budget int, noticeIdx int) bool {
	currentTotal := EstimateChatTokens(req)
	if currentTotal <= budget {
		return false
	}

	slots := collectTruncatableSlots(req.Messages, noticeIdx)
	if len(slots) == 0 {
		return false
	}

	slotTokens := make([]int, len(slots))
	sumSlotTokens := 0
	maxSlotTokens := 0
	for i, slot := range slots {
		t := EstimateTextTokens(slot.get())
		slotTokens[i] = t
		sumSlotTokens += t
		if t > maxSlotTokens {
			maxSlotTokens = t
		}
	}

	excess := currentTotal - budget
	targetSlotTotal := sumSlotTokens - excess
	if targetSlotTotal < 0 {
		targetSlotTotal = 0
	}

	// Water-filling cap leaves short messages untouched and trims only the
	// largest text blocks equally down to fit the remaining token budget.
	lo, hi := 0, maxSlotTokens
	bestCap := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		cappedSum := 0
		for _, t := range slotTokens {
			if t > mid {
				cappedSum += mid
			} else {
				cappedSum += t
			}
		}
		if cappedSum <= targetSlotTotal {
			bestCap = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	changed := false
	for i, slot := range slots {
		if slotTokens[i] <= bestCap {
			continue
		}
		orig := slot.get()
		trimmed := truncateMiddleToTokens(orig, bestCap)
		if trimmed != orig {
			slot.set(trimmed)
			changed = true
		}
	}

	return changed
}

func collectTruncatableSlots(messages []openai.Message, noticeIdx int) []textSlot {
	slots := make([]textSlot, 0, len(messages))
	for i := range messages {
		if i == noticeIdx {
			continue
		}
		msg := &messages[i]
		if msg.Content != nil {
			if msg.Content.String != nil && *msg.Content.String != "" {
				strPtr := msg.Content.String
				slots = append(slots, textSlot{
					get: func() string { return *strPtr },
					set: func(s string) { *strPtr = s },
				})
			}
			for j := range msg.Content.Parts {
				part := &msg.Content.Parts[j]
				// Never mutate signed thought parts so cryptographic signatures remain valid.
				if part.Type == "thought" && part.ThoughtSignature != "" {
					continue
				}
				if part.HasText() && part.GetText() != "" {
					p := part
					slots = append(slots, textSlot{
						get: func() string { return p.GetText() },
						set: func(s string) {
							p.SetText(s)
						},
					})
				}
			}
		}
		if msg.ReasoningContent != nil && *msg.ReasoningContent != "" {
			rcPtr := msg.ReasoningContent
			slots = append(slots, textSlot{
				get: func() string { return *rcPtr },
				set: func(s string) { *rcPtr = s },
			})
		}
	}
	return slots
}

// truncateMiddleToTokens preserves head and tail runes separated by
// " ... [truncated] ... " so EstimateTextTokens(result) <= maxTokens.
func truncateMiddleToTokens(text string, maxTokens int) string {
	if maxTokens <= 0 {
		return ""
	}
	if EstimateTextTokens(text) <= maxTokens {
		return text
	}

	runes := []rune(text)
	markerTokens := EstimateTextTokens(middleTruncateMarker)
	if maxTokens < markerTokens {
		shortMarker := "[truncated]"
		if maxTokens >= EstimateTextTokens(shortMarker) {
			return shortMarker
		}
		lo, hi := 0, len(runes)
		best := 0
		for lo <= hi {
			mid := lo + (hi-lo)/2
			if EstimateTextTokens(string(runes[:mid])) <= maxTokens {
				best = mid
				lo = mid + 1
			} else {
				hi = mid - 1
			}
		}
		return string(runes[:best])
	}

	lo, hi := 0, len(runes)-1
	best := 0
	for lo <= hi {
		mid := lo + (hi-lo)/2
		headLen := (mid + 1) / 2
		tailLen := mid - headLen
		candidate := string(runes[:headLen]) + middleTruncateMarker + string(runes[len(runes)-tailLen:])
		if EstimateTextTokens(candidate) <= maxTokens {
			best = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}

	headLen := (best + 1) / 2
	tailLen := best - headLen
	return string(runes[:headLen]) + middleTruncateMarker + string(runes[len(runes)-tailLen:])
}

func cloneStringPtr(v *string) *string {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneInt64Ptr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func cloneMessage(m openai.Message) openai.Message {
	cp := openai.Message{
		Role:             m.Role,
		ReasoningContent: cloneStringPtr(m.ReasoningContent),
		IsError:          cloneBoolPtr(m.IsError),
		CacheControl:     cloneCacheControl(m.CacheControl),
		Name:             cloneStringPtr(m.Name),
		Refusal:          cloneStringPtr(m.Refusal),
		ToolCallId:       cloneStringPtr(m.ToolCallId),
	}

	if len(m.ThinkingBlocks) > 0 {
		cp.ThinkingBlocks = make([]openai.ThinkingBlock, len(m.ThinkingBlocks))
		copy(cp.ThinkingBlocks, m.ThinkingBlocks)
	}

	if m.Content != nil {
		mc := &openai.MessageContent{
			String: cloneStringPtr(m.Content.String),
		}
		if len(m.Content.Parts) > 0 {
			mc.Parts = make([]openai.Part, len(m.Content.Parts))
			for i, p := range m.Content.Parts {
				pc := openai.Part{
					Type:             p.Type,
					Text:             cloneStringPtr(p.Text),
					Refusal:          cloneStringPtr(p.Refusal),
					CacheControl:     cloneCacheControl(p.CacheControl),
					ThoughtSignature: p.ThoughtSignature,
				}
				if p.ImageURL != nil {
					img := *p.ImageURL
					pc.ImageURL = &img
				}
				if p.InputAudio != nil {
					ia := *p.InputAudio
					pc.InputAudio = &ia
				}
				if p.File != nil {
					f := *p.File
					pc.File = &f
				}
				if p.Document != nil {
					doc := *p.Document
					doc.CitationsEnabled = cloneBoolPtr(p.Document.CitationsEnabled)
					pc.Document = &doc
				}
				if p.Content.TextContent != nil {
					tc := *p.Content.TextContent
					pc.Content.TextContent = &tc
				}
				if p.Content.ImageContent != nil {
					ic := *p.Content.ImageContent
					pc.Content.ImageContent = &ic
				}
				mc.Parts[i] = pc
			}
		}
		cp.Content = mc
	}

	if len(m.ToolCalls) > 0 {
		cp.ToolCalls = make([]openai.ToolCall, len(m.ToolCalls))
		for i, tc := range m.ToolCalls {
			tcc := openai.ToolCall{
				Id:               tc.Id,
				Type:             tc.Type,
				ThoughtSignature: tc.ThoughtSignature,
			}
			if tc.Function != nil {
				fn := *tc.Function
				tcc.Function = &fn
			}
			cp.ToolCalls[i] = tcc
		}
	}

	if m.FunctionCall != nil {
		fn := *m.FunctionCall
		cp.FunctionCall = &fn
	}

	if m.Annotations != nil {
		anns := make([]openai.Annotation, len(*m.Annotations))
		for i, a := range *m.Annotations {
			ac := openai.Annotation{Type: a.Type}
			if a.UrlCitation != nil {
				uc := *a.UrlCitation
				ac.UrlCitation = &uc
			}
			anns[i] = ac
		}
		cp.Annotations = &anns
	}

	if m.Audio != nil {
		cp.Audio = &openai.AudioResponse{
			Data:       cloneStringPtr(m.Audio.Data),
			ExpiresAt:  cloneInt64Ptr(m.Audio.ExpiresAt),
			Id:         cloneStringPtr(m.Audio.Id),
			Transcript: cloneStringPtr(m.Audio.Transcript),
		}
	}

	return cp
}

func cloneMessages(msgs []openai.Message) []openai.Message {
	if msgs == nil {
		return nil
	}
	cp := make([]openai.Message, len(msgs))
	for i, m := range msgs {
		cp[i] = cloneMessage(m)
	}
	return cp
}
