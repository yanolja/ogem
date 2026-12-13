package protocol

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/goccy/go-json"
	"io"
	"strings"

	"github.com/yanolja/ogem/openai"
)

const (
	// DefaultBootstrapMaxFrames is the default maximum number of SSE frames
	// buffered before committing a stream to the client.
	DefaultBootstrapMaxFrames = 48

	// DefaultBootstrapMaxBytes is the default maximum byte budget buffered
	// before committing a stream to the client (1 MiB).
	DefaultBootstrapMaxBytes = 1 << 20

	bootstrapReaderBufSize = 4096
)

var (
	// ErrBootstrapRetryable indicates an upstream returned HTTP 200 for an SSE
	// (or WebSocket) stream but emitted a retryable overload, quota, rate-limit,
	// or transient internal error frame before any substantive content arrived.
	ErrBootstrapRetryable = errors.New("stream bootstrap detected retryable upstream error")

	// ErrBootstrapEmpty indicates the upstream stream reached EOF without
	// emitting any substantive content or terminal done marker.
	ErrBootstrapEmpty = errors.New("stream bootstrap ended with empty stream")
)

var defaultOverloadPatterns = []string{
	"server_is_overloaded",
	"overloaded_error",
	"overloaded",
	"insufficient_quota",
	"rate_limit_exceeded",
	"rate_limit_error",
	"capacity_exceeded",
	"resource_exhausted",
	"internal_error",
	"api_error",
	"service_unavailable",
	"server_error",
	"temporarily_unavailable",
	"too_many_requests",
}

// DefaultOverloadPatterns returns a copy of the built-in case-insensitive
// overload/retryable error tokens recognized during stream bootstrap buffering.
func DefaultOverloadPatterns() []string {
	cp := make([]string, len(defaultOverloadPatterns))
	copy(cp, defaultOverloadPatterns)
	return cp
}

// BootstrapRetryableError wraps ErrBootstrapRetryable with structured error
// details extracted from the upstream SSE/WS error frame or channel error.
type BootstrapRetryableError struct {
	Code    string
	Type    string
	Message string
	Raw     string
	Cause   error
}

// Error implements the error interface.
func (e *BootstrapRetryableError) Error() string {
	var parts []string
	if e.Type != "" {
		parts = append(parts, "type="+e.Type)
	}
	if e.Code != "" {
		parts = append(parts, "code="+e.Code)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if len(parts) == 0 {
		return ErrBootstrapRetryable.Error()
	}
	return fmt.Sprintf("%s: %s", ErrBootstrapRetryable.Error(), strings.Join(parts, " "))
}

// Unwrap allows errors.Is(err, ErrBootstrapRetryable) and errors.Is(err, cause)
// to match cleanly.
func (e *BootstrapRetryableError) Unwrap() []error {
	if e.Cause != nil {
		return []error{ErrBootstrapRetryable, e.Cause}
	}
	return []error{ErrBootstrapRetryable}
}

// BootstrapBufferConfig configures StreamBootstrapBuffering limits and overload
// pattern matching. Zero values fall back to safe defaults.
type BootstrapBufferConfig struct {
	// MaxFrames bounds how many non-substantive SSE frames may be buffered before
	// committing the stream (default 48).
	MaxFrames int `yaml:"max_frames,omitempty" json:"max_frames,omitempty"`
	// MaxBytes bounds how many raw bytes may be buffered before committing the
	// stream (default 1 MiB).
	MaxBytes int `yaml:"max_bytes,omitempty" json:"max_bytes,omitempty"`
	// OverloadPatterns appends additional case-insensitive tokens that classify
	// an in-stream error frame as retryable.
	OverloadPatterns []string `yaml:"overload_patterns,omitempty" json:"overload_patterns,omitempty"`
}

func (c BootstrapBufferConfig) normalized() (maxFrames int, maxBytes int, patterns []string) {
	maxFrames = c.MaxFrames
	if maxFrames <= 0 {
		maxFrames = DefaultBootstrapMaxFrames
	}
	maxBytes = c.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultBootstrapMaxBytes
	}
	patterns = mergeOverloadPatterns(c.OverloadPatterns)
	return maxFrames, maxBytes, patterns
}

func mergeOverloadPatterns(extra []string) []string {
	if len(extra) == 0 {
		return defaultOverloadPatterns
	}
	out := make([]string, 0, len(defaultOverloadPatterns)+len(extra))
	seen := make(map[string]struct{}, len(defaultOverloadPatterns)+len(extra))
	for _, p := range defaultOverloadPatterns {
		out = append(out, p)
		seen[p] = struct{}{}
	}
	for _, raw := range extra {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if _, ok := seen[p]; !ok {
			seen[p] = struct{}{}
			out = append(out, p)
		}
	}
	return out
}

// BootstrappedStream is an io.ReadCloser that seamlessly replays all bytes
// buffered during bootstrap inspection followed by the remaining live upstream
// stream without losing any buffered lookahead bytes.
type BootstrappedStream struct {
	reader           io.Reader
	closer           io.Closer
	bufferedBytes    int
	bufferedFrames   int
	committedByLimit bool
}

// Read implements io.Reader, replaying buffered bootstrap bytes first and then
// streaming directly from the live upstream reader.
func (s *BootstrappedStream) Read(p []byte) (int, error) {
	return s.reader.Read(p)
}

// Close closes the underlying upstream stream if it implements io.Closer.
func (s *BootstrappedStream) Close() error {
	if s.closer != nil {
		return s.closer.Close()
	}
	return nil
}

// BufferedBytes returns the number of raw bytes buffered prior to commit.
func (s *BootstrappedStream) BufferedBytes() int {
	return s.bufferedBytes
}

// BufferedFrames returns the number of SSE frames inspected prior to commit.
func (s *BootstrappedStream) BufferedFrames() int {
	return s.bufferedFrames
}

// CommittedByLimit reports whether the stream committed because MaxFrames or
// MaxBytes was reached before a substantive content frame arrived.
func (s *BootstrappedStream) CommittedByLimit() bool {
	return s.committedByLimit
}

type bootstrapDecision int

const (
	bootstrapDecisionBuffer bootstrapDecision = iota
	bootstrapDecisionCommit
	bootstrapDecisionRetryableError
)

// BootstrapStream reads SSE frames from upstream until one of:
//  1. A substantive content, tool, reasoning, finish, non-retryable error, or
//     [DONE] frame arrives -> returns BootstrappedStream with err == nil.
//  2. A retryable overload/quota/rate-limit/internal error frame arrives before
//     any substantive content -> returns *BootstrapRetryableError (matching
//     errors.Is(err, ErrBootstrapRetryable)) so the caller can fail over to the
//     next upstream before writing a single byte to the client.
//  3. MaxFrames or MaxBytes is reached -> commits buffered bytes cleanly.
//  4. EOF is reached with zero substantive content -> returns ErrBootstrapEmpty.
func BootstrapStream(ctx context.Context, upstream io.Reader, cfg BootstrapBufferConfig) (*BootstrappedStream, error) {
	if upstream == nil {
		return nil, ErrBootstrapEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxFrames, maxBytes, patterns := cfg.normalized()
	br := bufio.NewReaderSize(upstream, bootstrapReaderBufSize)
	closer, _ := upstream.(io.Closer)

	var (
		buffered      bytes.Buffer
		frameEvent    string
		frameData     []string
		frameHasLines bool
		frameCount    int
	)

	commit := func(byLimit bool) *BootstrappedStream {
		snapshot := make([]byte, buffered.Len())
		copy(snapshot, buffered.Bytes())
		return &BootstrappedStream{
			reader:           io.MultiReader(bytes.NewReader(snapshot), br),
			closer:           closer,
			bufferedBytes:    len(snapshot),
			bufferedFrames:   frameCount,
			committedByLimit: byLimit,
		}
	}

	resetFrame := func() {
		frameEvent = ""
		frameData = frameData[:0]
		frameHasLines = false
	}

	evaluateFrame := func() (bootstrapDecision, *BootstrapRetryableError) {
		if !frameHasLines {
			return bootstrapDecisionBuffer, nil
		}
		frameCount++
		if len(frameData) == 0 {
			// Comment-only or empty-data frame (e.g. ": keepalive").
			return bootstrapDecisionBuffer, nil
		}
		joined := strings.TrimSpace(strings.Join(frameData, "\n"))
		return classifyBootstrapEvent(frameEvent, []byte(joined), patterns)
	}

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		line, exceededBytes, readErr := readBoundedSSELine(br, maxBytes-buffered.Len())
		if len(line) > 0 {
			buffered.Write(line)
		}

		if exceededBytes {
			// Commit immediately to honor MaxBytes strictly even on an unbounded line.
			return commit(true), nil
		}

		if len(line) > 0 {
			trimmedEOL := trimLineEnding(line)
			if len(trimmedEOL) == 0 {
				// Blank line terminates the current SSE frame.
				decision, retryErr := evaluateFrame()
				resetFrame()
				switch decision {
				case bootstrapDecisionRetryableError:
					return nil, retryErr
				case bootstrapDecisionCommit:
					return commit(false), nil
				}
				if frameCount >= maxFrames || buffered.Len() >= maxBytes {
					return commit(true), nil
				}
			} else {
				frameHasLines = true
				parseSSEFieldLine(trimmedEOL, &frameEvent, &frameData)
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				// Inspect any trailing unterminated frame before EOF.
				if frameHasLines {
					decision, retryErr := evaluateFrame()
					resetFrame()
					switch decision {
					case bootstrapDecisionRetryableError:
						return nil, retryErr
					case bootstrapDecisionCommit:
						return commit(false), nil
					}
				}
				return nil, ErrBootstrapEmpty
			}
			// Transport read error before committing content: check if retryable.
			if isRetryableErrorString(readErr.Error(), patterns) {
				return nil, &BootstrapRetryableError{
					Message: readErr.Error(),
					Cause:   readErr,
				}
			}
			return nil, readErr
		}

		if buffered.Len() >= maxBytes {
			return commit(true), nil
		}
	}
}

// readBoundedSSELine reads up to the next '\n' without exceeding remaining bytes.
// If remaining bytes are exhausted before encountering '\n', exceeded is true.
func readBoundedSSELine(br *bufio.Reader, remaining int) (line []byte, exceeded bool, err error) {
	if remaining <= 0 {
		return nil, true, nil
	}
	var out []byte
	for {
		chunk, sliceErr := br.ReadSlice('\n')
		if len(chunk) > 0 {
			out = append(out, chunk...)
		}
		if len(out) >= remaining && errors.Is(sliceErr, bufio.ErrBufferFull) {
			return out, true, nil
		}
		if errors.Is(sliceErr, bufio.ErrBufferFull) {
			continue
		}
		if len(out) > remaining {
			return out, true, nil
		}
		return out, false, sliceErr
	}
}

func trimLineEnding(line []byte) []byte {
	line = bytes.TrimSuffix(line, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line
}

func parseSSEFieldLine(line []byte, eventName *string, dataLines *[]string) {
	if len(line) == 0 || line[0] == ':' {
		return
	}
	s := string(line)
	colon := strings.IndexByte(s, ':')
	var field, value string
	if colon < 0 {
		field = s
	} else {
		field = s[:colon]
		value = strings.TrimPrefix(s[colon+1:], " ")
	}
	switch field {
	case "event":
		*eventName = strings.TrimSpace(value)
	case "data":
		*dataLines = append(*dataLines, value)
	}
}

// classifyBootstrapEvent inspects a single SSE (or WebSocket) event payload and
// classifies it as buffer (preamble/keepalive), commit (substantive content,
// terminal done, or non-retryable error), or retryableError.
func classifyBootstrapEvent(eventName string, data []byte, patterns []string) (bootstrapDecision, *BootstrapRetryableError) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return bootstrapDecisionBuffer, nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return bootstrapDecisionCommit, nil
	}

	lowerEvent := strings.ToLower(strings.TrimSpace(eventName))

	// Fast non-JSON text error check when event explicitly says "error".
	if trimmed[0] != '{' {
		if lowerEvent == "error" {
			if isRetryableErrorString(string(trimmed), patterns) {
				return bootstrapDecisionRetryableError, &BootstrapRetryableError{
					Type:    "error",
					Message: string(trimmed),
					Raw:     string(trimmed),
				}
			}
			return bootstrapDecisionCommit, nil
		}
		return bootstrapDecisionCommit, nil
	}

	var env map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return bootstrapDecisionCommit, nil
	}

	eventType := lowerEvent
	if rawType, ok := env["type"]; ok {
		var t string
		if json.Unmarshal(rawType, &t) == nil && strings.TrimSpace(t) != "" {
			eventType = strings.ToLower(strings.TrimSpace(t))
		}
	}

	// 1. Check for error frames first (Anthropic, OpenAI Chat/Responses, Gemini, generic).
	if retryErr, isErrorFrame := detectStreamErrorFrame(eventType, env, trimmed, patterns); isErrorFrame {
		if retryErr != nil {
			return bootstrapDecisionRetryableError, retryErr
		}
		// Non-retryable error (e.g. 400 invalid_request_error): commit so client sees it.
		return bootstrapDecisionCommit, nil
	}

	// 2. Protocol-specific preamble vs substantive content classification.
	switch eventType {
	// Anthropic preambles / keepalives
	case "ping", "message_start":
		return bootstrapDecisionBuffer, nil
	case "content_block_start":
		if isAnthropicToolUseBlockStart(env["content_block"]) {
			return bootstrapDecisionCommit, nil
		}
		return bootstrapDecisionBuffer, nil
	case "content_block_delta", "content_block_stop", "message_delta", "message_stop":
		return bootstrapDecisionCommit, nil

	// OpenAI Responses API preambles vs substantive frames
	case "response.created", "response.in_progress", "response.queued", "session.created", "session.updated":
		return bootstrapDecisionBuffer, nil
	case "response.output_text.delta",
		"response.output_text.done",
		"response.refusal.delta",
		"response.refusal.done",
		"response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done",
		"response.reasoning_text.delta",
		"response.function_call_arguments.delta",
		"response.function_call_arguments.done",
		"response.completed",
		"response.incomplete",
		"response.done":
		return bootstrapDecisionCommit, nil
	case "response.output_item.added", "response.output_item.done":
		if isResponsesSubstantiveOutputItem(env["item"]) {
			return bootstrapDecisionCommit, nil
		}
		return bootstrapDecisionBuffer, nil
	case "response.content_part.added", "response.reasoning_summary_part.added":
		return bootstrapDecisionBuffer, nil
	}

	// 3. OpenAI Chat Completions chunk inspection.
	if rawChoices, ok := env["choices"]; ok {
		if openAIChoicesHaveContent(rawChoices) {
			return bootstrapDecisionCommit, nil
		}
		// Role-only or empty delta preamble frame: keep buffering.
		return bootstrapDecisionBuffer, nil
	}

	// 4. Gemini SSE candidate inspection.
	if rawCandidates, ok := env["candidates"]; ok {
		if geminiCandidatesHaveContent(rawCandidates) {
			return bootstrapDecisionCommit, nil
		}
		return bootstrapDecisionBuffer, nil
	}

	// Unknown JSON event (not error, not recognized preamble): commit so we never stall.
	return bootstrapDecisionCommit, nil
}

func detectStreamErrorFrame(
	eventType string,
	env map[string]json.RawMessage,
	raw []byte,
	patterns []string,
) (retryErr *BootstrapRetryableError, isErrorFrame bool) {
	var (
		errType    string
		errCode    string
		errStatus  string
		errMessage string
		httpCode   int
	)

	extractErrorObj := func(rawObj json.RawMessage) bool {
		trimmed := bytes.TrimSpace(rawObj)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return false
		}
		if trimmed[0] == '"' {
			var s string
			if json.Unmarshal(trimmed, &s) == nil && strings.TrimSpace(s) != "" {
				errMessage = s
				return true
			}
			return false
		}
		var obj struct {
			Type    string          `json:"type"`
			Code    json.RawMessage `json:"code"`
			Status  string          `json:"status"`
			Message string          `json:"message"`
		}
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return false
		}
		errType = strings.TrimSpace(obj.Type)
		errStatus = strings.TrimSpace(obj.Status)
		errMessage = strings.TrimSpace(obj.Message)
		if len(obj.Code) > 0 && !bytes.Equal(bytes.TrimSpace(obj.Code), []byte("null")) {
			var codeStr string
			if json.Unmarshal(obj.Code, &codeStr) == nil {
				errCode = strings.TrimSpace(codeStr)
			} else {
				var codeNum int
				if json.Unmarshal(obj.Code, &codeNum) == nil {
					httpCode = codeNum
					errCode = fmt.Sprintf("%d", codeNum)
				}
			}
		}
		return errType != "" || errCode != "" || errStatus != "" || errMessage != ""
	}

	// Case 1: top-level "error" key present and non-null.
	if rawErr, ok := env["error"]; ok && extractErrorObj(rawErr) {
		isErrorFrame = true
	}

	// Case 2: event type is "error" (flat Responses error frame without nested "error").
	if !isErrorFrame && eventType == "error" {
		isErrorFrame = true
		extractErrorObj(raw)
	}

	// Case 3: Responses API "response.failed" frame with response.error.
	if !isErrorFrame && eventType == "response.failed" {
		isErrorFrame = true
		if rawResp, ok := env["response"]; ok {
			var respWrap struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(rawResp, &respWrap) == nil {
				extractErrorObj(respWrap.Error)
			}
		}
	}

	if !isErrorFrame {
		return nil, false
	}

	if errCode == "" && errStatus != "" {
		errCode = errStatus
	}

	retryable := isRetryableHTTPStatus(httpCode) ||
		isRetryableErrorString(errType, patterns) ||
		isRetryableErrorString(errCode, patterns) ||
		isRetryableErrorString(errStatus, patterns) ||
		isRetryableErrorString(errMessage, patterns) ||
		isRetryableErrorString(string(raw), patterns)

	if !retryable {
		return nil, true
	}

	return &BootstrapRetryableError{
		Code:    errCode,
		Type:    errType,
		Message: errMessage,
		Raw:     string(raw),
	}, true
}

func isRetryableHTTPStatus(code int) bool {
	switch code {
	case 429, 500, 502, 503, 504, 529:
		return true
	default:
		return false
	}
}

func isRetryableErrorString(s string, patterns []string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, p := range patterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return false
}

func isAnthropicToolUseBlockStart(rawBlock json.RawMessage) bool {
	if len(rawBlock) == 0 {
		return false
	}
	var block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rawBlock, &block); err != nil {
		return false
	}
	if block.Type == "tool_use" || block.Type == "server_tool_use" {
		return true
	}
	return block.Text != ""
}

func isResponsesSubstantiveOutputItem(rawItem json.RawMessage) bool {
	if len(rawItem) == 0 {
		return false
	}
	var item struct {
		Type    string `json:"type"`
		Name    string `json:"name"`
		Content []struct {
			Text    string `json:"text"`
			Refusal string `json:"refusal"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawItem, &item); err != nil {
		return false
	}
	if item.Type == "function_call" || item.Type == "custom_tool_call" || item.Name != "" {
		return true
	}
	for _, c := range item.Content {
		if c.Text != "" || c.Refusal != "" {
			return true
		}
	}
	return false
}

func openAIChoicesHaveContent(rawChoices json.RawMessage) bool {
	var choices []struct {
		Delta struct {
			Content          string            `json:"content"`
			ReasoningContent string            `json:"reasoning_content"`
			Reasoning        string            `json:"reasoning"`
			Refusal          string            `json:"refusal"`
			ToolCalls        []json.RawMessage `json:"tool_calls"`
			FunctionCall     json.RawMessage   `json:"function_call"`
			Audio            json.RawMessage   `json:"audio"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	}
	if err := json.Unmarshal(rawChoices, &choices); err != nil {
		return true
	}
	for _, ch := range choices {
		if ch.Delta.Content != "" ||
			ch.Delta.ReasoningContent != "" ||
			ch.Delta.Reasoning != "" ||
			ch.Delta.Refusal != "" ||
			len(ch.Delta.ToolCalls) > 0 ||
			isNonEmptyJSON(ch.Delta.FunctionCall) ||
			isNonEmptyJSON(ch.Delta.Audio) {
			return true
		}
		if ch.FinishReason != nil && strings.TrimSpace(*ch.FinishReason) != "" {
			return true
		}
	}
	return false
}

func geminiCandidatesHaveContent(rawCandidates json.RawMessage) bool {
	var candidates []struct {
		FinishReason string `json:"finishReason"`
		Content      *struct {
			Parts []struct {
				Text         string          `json:"text"`
				FunctionCall json.RawMessage `json:"functionCall"`
				InlineData   json.RawMessage `json:"inlineData"`
			} `json:"parts"`
		} `json:"content"`
	}
	if err := json.Unmarshal(rawCandidates, &candidates); err != nil {
		return true
	}
	for _, cand := range candidates {
		if strings.TrimSpace(cand.FinishReason) != "" {
			return true
		}
		if cand.Content != nil {
			for _, p := range cand.Content.Parts {
				if p.Text != "" || isNonEmptyJSON(p.FunctionCall) || isNonEmptyJSON(p.InlineData) {
					return true
				}
			}
		}
	}
	return false
}

// BootstrappedChatStream holds pre-buffered canonical OpenAI stream chunks
// together with the remaining live chunk/error channels returned by
// BootstrapChatStream.
//
// Callers on the hot path can consume Buffered in order and then read directly
// from Chunks and Errs with zero extra relay goroutines, or call Replay(ctx)
// when a unified (chunks, errs) channel pair is preferred.
type BootstrappedChatStream struct {
	Buffered         []*openai.ChatCompletionStreamResponse
	Chunks           <-chan *openai.ChatCompletionStreamResponse
	Errs             <-chan error
	CommittedByLimit bool
}

// Replay returns a unified (chunks, errs) channel pair that replays all
// Buffered chunks in order and then forwards remaining items from Chunks and
// Errs cleanly while honoring ctx cancellation without leaking goroutines.
func (b *BootstrappedChatStream) Replay(ctx context.Context) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if ctx == nil {
		ctx = context.Background()
	}
	outChunks := make(chan *openai.ChatCompletionStreamResponse, 16)
	outErrs := make(chan error, 1)
	if b == nil {
		close(outChunks)
		close(outErrs)
		return outChunks, outErrs
	}

	go func() {
		defer close(outChunks)
		defer close(outErrs)

		for _, chunk := range b.Buffered {
			select {
			case outChunks <- chunk:
			case <-ctx.Done():
				return
			}
		}

		srcChunks := b.Chunks
		srcErrs := b.Errs
		for srcChunks != nil || srcErrs != nil {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-srcChunks:
				if !ok {
					srcChunks = nil
					continue
				}
				select {
				case outChunks <- chunk:
				case <-ctx.Done():
					return
				}
			case err, ok := <-srcErrs:
				if !ok {
					srcErrs = nil
					continue
				}
				if err == nil {
					continue
				}
				// Drain any already-queued chunks before emitting the terminal error.
				for srcChunks != nil {
					select {
					case chunk, ok := <-srcChunks:
						if !ok {
							srcChunks = nil
						} else {
							select {
							case outChunks <- chunk:
							case <-ctx.Done():
								return
							}
						}
					default:
						srcChunks = nil
					}
				}
				select {
				case outErrs <- err:
				case <-ctx.Done():
					return
				}
				return
			}
		}
	}()

	return outChunks, outErrs
}

// BootstrapChatStream buffers initial *openai.ChatCompletionStreamResponse
// chunks from channel-based provider streams until substantive content (text,
// reasoning, refusal, tool call, audio, or finish_reason) arrives or maxFrames
// is reached.
//
// If a retryable overload/rate-limit/server error arrives on errs before any
// substantive content is received, BootstrapChatStream returns a
// *BootstrapRetryableError (matching errors.Is(err, ErrBootstrapRetryable)) so
// server/chat_handlers.go can fail over transparently to the next endpoint.
// Non-retryable errors before content are returned directly; an empty stream
// returns ErrBootstrapEmpty.
// BootstrapChatStreamInto buffers initial chunks into dst (allowing callers to
// pass a stack-allocated backing array for zero-allocation bootstrap) until
// substantive content arrives or maxFrames is reached.
func BootstrapChatStreamInto(
	ctx context.Context,
	chunks <-chan *openai.ChatCompletionStreamResponse,
	errs <-chan error,
	maxFrames int,
	dst []*openai.ChatCompletionStreamResponse,
) ([]*openai.ChatCompletionStreamResponse, <-chan *openai.ChatCompletionStreamResponse, <-chan error, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if maxFrames <= 0 {
		maxFrames = DefaultBootstrapMaxFrames
	}
	patterns := defaultOverloadPatterns

	buffered := dst[:0]
	srcChunks := chunks
	srcErrs := errs

	for srcChunks != nil || srcErrs != nil {
		select {
		case <-ctx.Done():
			return nil, nil, nil, false, ctx.Err()

		case err, ok := <-srcErrs:
			if !ok {
				srcErrs = nil
				continue
			}
			if err == nil {
				continue
			}
			if isRetryableErrorString(err.Error(), patterns) || hasRetryableHTTPCodeInError(err.Error()) {
				return nil, nil, nil, false, &BootstrapRetryableError{
					Message: err.Error(),
					Cause:   err,
				}
			}
			return nil, nil, nil, false, err

		case chunk, ok := <-srcChunks:
			if !ok {
				srcChunks = nil
				continue
			}
			if chunk == nil {
				continue
			}
			buffered = append(buffered, chunk)
			hasContent := chatChunkHasSubstantiveContent(chunk)
			if hasContent || len(buffered) >= maxFrames {
				return buffered, srcChunks, srcErrs, !hasContent, nil
			}
		}
	}

	return nil, nil, nil, false, ErrBootstrapEmpty
}

func BootstrapChatStream(
	ctx context.Context,
	chunks <-chan *openai.ChatCompletionStreamResponse,
	errs <-chan error,
	maxFrames int,
) (*BootstrappedChatStream, error) {
	buffered, srcChunks, srcErrs, byLimit, err := BootstrapChatStreamInto(ctx, chunks, errs, maxFrames, nil)
	if err != nil {
		return nil, err
	}
	return &BootstrappedChatStream{
		Buffered:         buffered,
		Chunks:           srcChunks,
		Errs:             srcErrs,
		CommittedByLimit: byLimit,
	}, nil
}

func chatChunkHasSubstantiveContent(chunk *openai.ChatCompletionStreamResponse) bool {
	if chunk == nil {
		return false
	}
	for _, ch := range chunk.Choices {
		d := ch.Delta
		if (d.Content != nil && *d.Content != "") ||
			(d.ReasoningContent != nil && *d.ReasoningContent != "") ||
			(d.Refusal != nil && *d.Refusal != "") ||
			len(d.ToolCalls) > 0 ||
			d.FunctionCall != nil ||
			d.Audio != nil {
			return true
		}
		if ch.FinishReason != nil && strings.TrimSpace(*ch.FinishReason) != "" {
			return true
		}
	}
	return false
}

func hasRetryableHTTPCodeInError(msg string) bool {
	for _, token := range []string{"status 429", "status 500", "status 502", "status 503", "status 504", "status 529", "http 429", "http 500", "http 502", "http 503", "http 504", "http 529", " 429 ", " 503 ", " 529 "} {
		if strings.Contains(strings.ToLower(msg), token) {
			return true
		}
	}
	return false
}
