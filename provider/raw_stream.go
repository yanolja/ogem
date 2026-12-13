package provider

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
)

// ErrRawStreamUnsupported indicates that an endpoint cannot execute zero-transcode
// raw SSE streaming for the given request (for example, a mock SDK client in tests
// or a non-Claude model on a multi-family Vertex AI endpoint), signaling callers to
// fall back cleanly to the typed streaming path.
var ErrRawStreamUnsupported = errors.New("raw stream passthrough unsupported")

// RawStreamSummary reports metadata and usage observed during raw OpenAI SSE passthrough.
type RawStreamSummary struct {
	ID              string
	Model           string
	Usage           *openai.Usage
	FinishReason    string
	EstimatedOutput int
	ChunkCount      int
}

// RawOpenAIStreamEndpoint is optionally implemented by OpenAI-compatible endpoints
// to forward upstream OpenAI SSE data payloads directly without struct transcoding.
type RawOpenAIStreamEndpoint interface {
	GenerateRawOpenAIStream(
		ctx context.Context,
		req *openai.ChatCompletionRequest,
		onFrame func(data []byte) error,
	) (RawStreamSummary, error)
}

// RawAnthropicStreamSummary reports metadata and usage observed during raw Anthropic SSE forwarding.
type RawAnthropicStreamSummary struct {
	ID                  string
	Model               string
	InputTokens         int
	OutputTokens        int
	CachedInputTokens   int
	CacheCreationTokens int
	StopReason          string
	EventCount          int
}

// RawAnthropicStreamEndpoint is optionally implemented by native Anthropic/Vertex-Claude endpoints
// to forward upstream Anthropic SSE events directly to /v1/messages callers without OpenAI transcoding.
type RawAnthropicStreamEndpoint interface {
	GenerateRawAnthropicStream(
		ctx context.Context,
		req *openai.ChatCompletionRequest,
		onEvent func(eventType, data []byte) error,
	) (RawAnthropicStreamSummary, error)
}

var (
	rawNullFinishObfuscationPrefix    = []byte(`,"finish_reason":null}],"obfuscation":"`)
	rawLogprobsNullFinishObfuscPrefix = []byte(`,"logprobs":null,"finish_reason":null}],"obfuscation":"`)
)

// StreamRawOpenAICompatibleSSE forwards raw OpenAI-compatible SSE data payloads to onFrame
// using DefaultStreamIdleTimeout without decoding each chunk into Go response structs.
func StreamRawOpenAICompatibleSSE(
	ctx context.Context,
	body io.ReadCloser,
	onFrame func(data []byte) error,
) (RawStreamSummary, error) {
	return streamRawOpenAICompatibleSSE(ctx, body, DefaultStreamIdleTimeout, "", onFrame)
}

// StreamRawOpenAICompatibleSSEWithModel forwards raw OpenAI-compatible SSE data payloads
// using DefaultStreamIdleTimeout and reuses hintModel without allocating when the upstream
// stream echoes the same model identifier.
func StreamRawOpenAICompatibleSSEWithModel(
	ctx context.Context,
	body io.ReadCloser,
	hintModel string,
	onFrame func(data []byte) error,
) (RawStreamSummary, error) {
	return streamRawOpenAICompatibleSSE(ctx, body, DefaultStreamIdleTimeout, hintModel, onFrame)
}

// StreamRawOpenAICompatibleSSEWithIdleTimeout reads an OpenAI-compatible SSE stream from body
// with an idle timeout, invoking onFrame directly with each raw JSON data payload until [DONE].
// The slice passed to onFrame is valid only for the duration of the callback.
func StreamRawOpenAICompatibleSSEWithIdleTimeout(
	ctx context.Context,
	body io.ReadCloser,
	idleTimeout time.Duration,
	onFrame func(data []byte) error,
) (RawStreamSummary, error) {
	return streamRawOpenAICompatibleSSE(ctx, body, idleTimeout, "", onFrame)
}

func streamRawOpenAICompatibleSSE(
	ctx context.Context,
	body io.ReadCloser,
	idleTimeout time.Duration,
	hintModel string,
	onFrame func(data []byte) error,
) (RawStreamSummary, error) {
	var summary RawStreamSummary
	if ctx == nil {
		ctx = context.Background()
	}
	if body == nil {
		return summary, fmt.Errorf("nil stream body")
	}
	if onFrame == nil {
		return summary, fmt.Errorf("nil stream frame callback")
	}
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}

	idleReader := acquireIdleTimeoutReadCloser(ctx, body, idleTimeout)
	defer idleReader.closeAndRecycle()

	br := acquireSSEReader(idleReader)
	defer releaseSSEReader(br)

	var (
		overflow        bytes.Buffer
		unescapeBuf     []byte
		prefixBuf       [256]byte
		cachedPrefix    []byte
		sawDone         bool
		sawFinish       bool
		outputTextBytes int
		readErr         error
	)

	for {
		line, hasLine, err := ReadSSELine(br, &overflow)
		if hasLine && len(line) > 0 && line[0] != ':' {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			var data []byte
			hasData := false
			if len(line) >= 6 && string(line[:6]) == "data: " {
				data = line[6:]
				hasData = true
			} else if len(line) >= 5 && string(line[:5]) == "data:" {
				data = line[5:]
				hasData = true
			}
			if hasData {
				raw := data
				if len(raw) > 0 && (raw[0] <= ' ' || raw[len(raw)-1] <= ' ') {
					raw = trimASCIIWhitespace(raw)
				}
				if len(raw) > 0 {
					if len(raw) == 6 && string(raw) == "[DONE]" {
						sawDone = true
						break
					}

					wantOutputLen := summary.Usage == nil
					if len(cachedPrefix) > 0 && bytes.HasPrefix(raw, cachedPrefix) {
						if outBytes, ok := inspectRawDeltaFast(raw, len(cachedPrefix)); ok {
							if wantOutputLen {
								outputTextBytes += outBytes
							}
							summary.ChunkCount++
							if cbErr := onFrame(raw); cbErr != nil {
								if outputTextBytes > 0 {
									summary.EstimatedOutput = (outputTextBytes + 3) / 4
								}
								return summary, cbErr
							}
							goto nextLine
						}
					}

					{
						info := inspectRawSSEFrameSlow(
							raw,
							summary.ID == "",
							summary.Model == "",
							wantOutputLen,
							hintModel,
							&summary.ID,
							&summary.Model,
							&unescapeBuf,
						)
						if summary.ChunkCount < 2 &&
							!info.hasError && !info.hasUsage &&
							info.deltaValPos > 0 && info.deltaValPos <= len(prefixBuf) {
							cachedPrefix = append(prefixBuf[:0], raw[:info.deltaValPos]...)
						}

						if info.hasError {
							var errProbe struct {
								Error json.RawMessage `json:"error"`
							}
							if uErr := json.Unmarshal(raw, &errProbe); uErr != nil {
								return summary, fmt.Errorf("upstream stream decode error: %w", uErr)
							}
							if trimmedErr := trimASCIIWhitespace(errProbe.Error); len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, sseNullLiteral) {
								return summary, buildSSEInlineError(raw, trimmedErr)
							}
						}

						if info.hasUsage {
							if u := decodeRawSSEUsage(raw, info.usageStart); u != nil {
								summary.Usage = u
							}
						}

						if info.finishReason != "" {
							summary.FinishReason = info.finishReason
							sawFinish = true
						}

						if summary.Usage == nil {
							outputTextBytes += info.outputBytes
						}

						summary.ChunkCount++
						if cbErr := onFrame(raw); cbErr != nil {
							if outputTextBytes > 0 {
								summary.EstimatedOutput = (outputTextBytes + 3) / 4
							}
							return summary, cbErr
						}
					}
				}
			}
		}

	nextLine:
		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	if outputTextBytes > 0 {
		summary.EstimatedOutput = (outputTextBytes + 3) / 4
	}
	if ctx.Err() != nil {
		return summary, ctx.Err()
	}
	if readErr != nil {
		if errors.Is(readErr, ErrStreamIdleTimeout) {
			return summary, fmt.Errorf("%w: no data received for %s", ErrStreamIdleTimeout, idleTimeout)
		}
		return summary, fmt.Errorf("error reading stream: %w", readErr)
	}
	if !sawDone && !sawFinish {
		if summary.ChunkCount > 0 {
			return summary, fmt.Errorf("%w: stream ended without [DONE] or finish_reason", ErrStreamTruncated)
		}
		return summary, fmt.Errorf("%w: empty stream without [DONE] or finish_reason", ErrStreamTruncated)
	}
	return summary, nil
}

// decodeRawSSEUsage decodes the top-level "usage" JSON object directly from raw[usageStart:]
// when the object bounds can be sliced cleanly, falling back to full-frame unmarshal otherwise.
func decodeRawSSEUsage(raw []byte, usageStart int) *openai.Usage {
	if usageStart >= 0 && usageStart < len(raw) && raw[usageStart] == '{' {
		if end := scanJSONObjectEnd(raw, usageStart); end > usageStart {
			u := new(openai.Usage)
			if err := json.Unmarshal(raw[usageStart:end], u); err == nil {
				return u
			}
		}
	}
	var usageWrap struct {
		Usage *openai.Usage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &usageWrap); err == nil && usageWrap.Usage != nil {
		return usageWrap.Usage
	}
	return nil
}

// scanJSONObjectEnd returns the exclusive end index of the JSON object starting at
// raw[start] == '{', or -1 if malformed or unterminated.
func scanJSONObjectEnd(raw []byte, start int) int {
	n := len(raw)
	if start < 0 || start >= n || raw[start] != '{' {
		return -1
	}
	depth := 0
	for i := start; i < n; {
		switch raw[i] {
		case '{':
			depth++
			i++
		case '}':
			depth--
			i++
			if depth == 0 {
				return i
			}
		case '"':
			end := scanJSONStringEnd(raw, i+1)
			if end < 0 {
				return -1
			}
			i = end + 1
		default:
			i++
		}
	}
	return -1
}

// scanJSONStringEnd returns the index of the unescaped closing '"' for a JSON string
// whose body begins at start, or -1 if unterminated.
func scanJSONStringEnd(raw []byte, start int) int {
	n := len(raw)
	k := start
	for k < n {
		c := raw[k]
		if c == '"' {
			return k
		}
		if c == '\\' {
			k += 2
			continue
		}
		k++
	}
	return -1
}

type rawSSEInspectResult struct {
	hasError     bool
	hasUsage     bool
	usageStart   int
	deltaValPos  int
	finishReason string
	outputBytes  int
}

// inspectRawDeltaFast verifies a standard single-choice text/reasoning delta starting at pos
// (immediately after a verified, cached frame prefix up to `"delta":`) and matches the exact
// closing choice/root suffix with zero allocations and zero substring scanning.
func inspectRawDeltaFast(raw []byte, pos int) (outputBytes int, ok bool) {
	n := len(raw)
	if pos >= n || raw[pos] != '{' {
		return 0, false
	}

	var afterDelta int
	rest := raw[pos:]
	// Support optional leading `"role":"assistant",` emitted on every chunk by some OpenAI-compatible servers.
	deltaOff := pos
	if len(rest) >= 20 && string(rest[:20]) == `{"role":"assistant",` {
		// Re-anchor rest to look like `{...` after the leading `"role":"assistant",`.
		sub := rest[20:]
		switch {
		case len(sub) >= 11 && string(sub[:11]) == `"content":"`:
			vStart := deltaOff + 31
			k := scanJSONStringEnd(raw, vStart)
			if k < 0 || k+1 >= n || raw[k+1] != '}' {
				return 0, false
			}
			outputBytes = k - vStart
			afterDelta = k + 2
		case len(sub) >= 21 && string(sub[:21]) == `"reasoning_content":"`:
			vStart := deltaOff + 41
			k := scanJSONStringEnd(raw, vStart)
			if k < 0 || k+1 >= n || raw[k+1] != '}' {
				return 0, false
			}
			outputBytes = k - vStart
			afterDelta = k + 2
		default:
			return 0, false
		}
	} else {
		switch {
		case len(rest) >= 12 && string(rest[:12]) == `{"content":"`:
			vStart := pos + 12
			k := scanJSONStringEnd(raw, vStart)
			if k < 0 || k+1 >= n || raw[k+1] != '}' {
				return 0, false
			}
			outputBytes = k - vStart
			afterDelta = k + 2
		case len(rest) >= 22 && string(rest[:22]) == `{"reasoning_content":"`:
			vStart := pos + 22
			k := scanJSONStringEnd(raw, vStart)
			if k < 0 || k+1 >= n || raw[k+1] != '}' {
				return 0, false
			}
			outputBytes = k - vStart
			afterDelta = k + 2
		case len(rest) >= 2 && rest[1] == '}':
			afterDelta = pos + 2
		default:
			return 0, false
		}
	}

	tail := raw[afterDelta:]
	switch len(tail) {
	case 3:
		if string(tail) == `}]}` {
			return outputBytes, true
		}
		return 0, false
	case 24:
		if string(tail) == `,"finish_reason":null}]}` {
			return outputBytes, true
		}
		return 0, false
	case 40:
		if string(tail) == `,"logprobs":null,"finish_reason":null}]}` {
			return outputBytes, true
		}
		return 0, false
	case 37:
		if string(tail) == `,"finish_reason":null}],"usage":null}` {
			return outputBytes, true
		}
		return 0, false
	case 53:
		if string(tail) == `,"logprobs":null,"finish_reason":null}],"usage":null}` {
			return outputBytes, true
		}
		return 0, false
	}

	// Single choice with null finish_reason followed only by OpenAI's trailing "obfuscation" string.
	if bytes.HasPrefix(tail, rawLogprobsNullFinishObfuscPrefix) {
		end := scanJSONStringEnd(tail, len(rawLogprobsNullFinishObfuscPrefix))
		if end >= 0 && end+2 == len(tail) && tail[end+1] == '}' {
			return outputBytes, true
		}
	} else if bytes.HasPrefix(tail, rawNullFinishObfuscationPrefix) {
		end := scanJSONStringEnd(tail, len(rawNullFinishObfuscationPrefix))
		if end >= 0 && end+2 == len(tail) && tail[end+1] == '}' {
			return outputBytes, true
		}
	}

	return 0, false
}

// inspectRawSSEFrameSlow scans a single OpenAI SSE JSON object in one exact structural pass
// tracking brace nesting depth, detecting top-level "error"/"usage"/"id"/"model",
// choice "finish_reason", delta value offset for prefix caching, and delta text byte length.
func inspectRawSSEFrameSlow(
	raw []byte,
	wantID, wantModel, wantOutputLen bool,
	hintModel string,
	idOut, modelOut *string,
	unescapeBuf *[]byte,
) rawSSEInspectResult {
	res := rawSSEInspectResult{usageStart: -1}
	n := len(raw)
	depth := 0
	i := 0

	for i < n {
		c := raw[i]
		if c == '{' {
			depth++
			i++
			continue
		}
		if c == '}' {
			depth--
			i++
			continue
		}
		if c != '"' {
			i++
			continue
		}

		strStart := i + 1
		j := scanJSONStringEnd(raw, strStart)
		if j < 0 {
			break
		}
		strEnd := j
		pos := j + 1
		if pos < n && raw[pos] <= ' ' {
			pos = skipJSONWS(raw, pos)
		}
		if pos >= n || raw[pos] != ':' {
			i = pos
			continue
		}

		valPos := pos + 1
		if valPos < n && raw[valPos] <= ' ' {
			valPos = skipJSONWS(raw, valPos)
		}
		if valPos >= n {
			break
		}

		key := raw[strStart:strEnd]
		switch string(key) {
		case "delta":
			if depth == 2 && res.deltaValPos == 0 && raw[valPos] == '{' {
				res.deltaValPos = valPos
			}
			i = valPos
		case "error":
			if depth == 1 && raw[valPos] != 'n' {
				res.hasError = true
			}
			i = valPos
		case "id":
			if wantID && depth == 1 && raw[valPos] == '"' {
				if val, next, ok := ScanJSONStringBytes(raw, valPos, unescapeBuf); ok {
					if len(val) > 0 {
						*idOut = string(val)
						wantID = false
					}
					i = next
					continue
				}
			}
			i = valPos
		case "model":
			if wantModel && depth == 1 && raw[valPos] == '"' {
				if val, next, ok := ScanJSONStringBytes(raw, valPos, unescapeBuf); ok {
					if len(val) > 0 {
						if hintModel != "" && string(val) == hintModel {
							*modelOut = hintModel
						} else {
							*modelOut = string(val)
						}
						wantModel = false
					}
					i = next
					continue
				}
			}
			i = valPos
		case "usage":
			if depth == 1 && raw[valPos] == '{' {
				res.hasUsage = true
				res.usageStart = valPos
			}
			i = valPos
		case "finish_reason":
			if raw[valPos] == '"' {
				if val, next, ok := ScanJSONStringBytes(raw, valPos, unescapeBuf); ok {
					if trimmed := trimASCIIWhitespace(val); len(trimmed) > 0 {
						res.finishReason = internFinishReasonBytes(trimmed)
					}
					i = next
					continue
				}
			}
			i = valPos
		case "content", "reasoning_content", "arguments":
			if wantOutputLen && raw[valPos] == '"' {
				vStart := valPos + 1
				k := scanJSONStringEnd(raw, vStart)
				if k >= 0 {
					res.outputBytes += k - vStart
					i = k + 1
					continue
				}
			}
			i = valPos
		default:
			i = valPos
		}
	}

	return res
}

// StreamRawAnthropicSSE forwards raw Anthropic Messages / Vertex streamRawPredict SSE events
// directly to onEvent using DefaultStreamIdleTimeout without OpenAI struct transcoding.
func StreamRawAnthropicSSE(
	ctx context.Context,
	body io.ReadCloser,
	onEvent func(eventType, data []byte) error,
) (RawAnthropicStreamSummary, error) {
	return StreamRawAnthropicSSEWithIdleTimeout(ctx, body, DefaultStreamIdleTimeout, onEvent)
}

// StreamRawAnthropicSSEWithIdleTimeout reads an Anthropic SSE stream from body with an idle
// timeout and forwards each (eventType, data) pair directly to onEvent. Only message_start,
// message_delta, and error events are decoded for metadata/usage/failover; all content block,
// ping, and message_stop events are forwarded with zero JSON parsing.
// The slices passed to onEvent are valid only for the duration of the callback.
func StreamRawAnthropicSSEWithIdleTimeout(
	ctx context.Context,
	body io.ReadCloser,
	idleTimeout time.Duration,
	onEvent func(eventType, data []byte) error,
) (RawAnthropicStreamSummary, error) {
	var summary RawAnthropicStreamSummary
	if ctx == nil {
		ctx = context.Background()
	}
	if body == nil {
		return summary, fmt.Errorf("nil stream body")
	}
	if onEvent == nil {
		return summary, fmt.Errorf("nil stream event callback")
	}
	if idleTimeout <= 0 {
		idleTimeout = DefaultStreamIdleTimeout
	}

	idleReader := acquireIdleTimeoutReadCloser(ctx, body, idleTimeout)
	defer idleReader.closeAndRecycle()

	br := acquireSSEReader(idleReader)
	defer releaseSSEReader(br)

	var (
		overflow        bytes.Buffer
		eventTypeBuf    [64]byte
		eventType       []byte
		sawMessageStop  bool
		sawMessageDelta bool
		readErr         error
	)

	for {
		line, hasLine, err := ReadSSELine(br, &overflow)
		if hasLine {
			if len(line) == 0 {
				eventType = eventType[:0]
			} else if line[0] != ':' {
				if ctx.Err() != nil {
					return summary, ctx.Err()
				}
				switch {
				case len(line) >= 7 && string(line[:7]) == "event: ":
					ev := line[7:]
					if len(ev) > 0 && (ev[0] <= ' ' || ev[len(ev)-1] <= ' ') {
						ev = trimASCIIWhitespace(ev)
					}
					eventType = append(eventTypeBuf[:0], ev...)
				case len(line) >= 6 && string(line[:6]) == "event:":
					ev := trimASCIIWhitespace(line[6:])
					eventType = append(eventTypeBuf[:0], ev...)
				case (len(line) >= 6 && string(line[:6]) == "data: ") || (len(line) >= 5 && string(line[:5]) == "data:"):
					var data []byte
					if len(line) >= 6 && line[5] == ' ' {
						data = line[6:]
					} else {
						data = line[5:]
					}
					raw := data
					if len(raw) > 0 && (raw[0] <= ' ' || raw[len(raw)-1] <= ' ') {
						raw = trimASCIIWhitespace(raw)
					}
					if len(raw) > 0 {
						evType := eventType
						if len(evType) == 0 {
							evType = extractAnthropicEventType(raw, eventTypeBuf[:0])
						}
						// Reset eventType before dispatching so subsequent events without
						// an explicit event: line never inherit a stale event name.
						eventType = eventType[:0]

						switch string(evType) {
						case "content_block_delta", "content_block_start", "content_block_stop", "ping":
							// Hot path: zero JSON parsing, direct raw forwarding.
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
						case "message_stop":
							sawMessageStop = true
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
						case "message_start":
							if decErr := parseAnthropicMessageStart(raw, &summary); decErr != nil {
								return summary, decErr
							}
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
						case "message_delta":
							sawMessageDelta = true
							if decErr := parseAnthropicMessageDelta(raw, &summary); decErr != nil {
								return summary, decErr
							}
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
						case "error":
							statusErr := parseAnthropicStreamError(raw)
							if summary.EventCount == 0 {
								return summary, statusErr
							}
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
							return summary, statusErr
						default:
							if bytes.Equal(raw, sseDoneMarker) {
								break
							}
							summary.EventCount++
							if cbErr := onEvent(evType, raw); cbErr != nil {
								return summary, cbErr
							}
						}
					}
				}
			}
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	if ctx.Err() != nil {
		return summary, ctx.Err()
	}
	if readErr != nil {
		if errors.Is(readErr, ErrStreamIdleTimeout) {
			return summary, fmt.Errorf("%w: no data received for %s", ErrStreamIdleTimeout, idleTimeout)
		}
		return summary, fmt.Errorf("error reading anthropic stream: %w", readErr)
	}
	if !sawMessageStop && !sawMessageDelta {
		if summary.EventCount > 0 {
			return summary, fmt.Errorf("%w: anthropic stream ended without message_stop or message_delta", ErrStreamTruncated)
		}
		return summary, fmt.Errorf("%w: empty anthropic stream without message_stop or message_delta", ErrStreamTruncated)
	}
	return summary, nil
}

// extractAnthropicEventType reads the top-level "type" string field from an Anthropic
// SSE JSON payload when an upstream omits the SSE "event:" line.
func extractAnthropicEventType(raw []byte, dst []byte) []byte {
	n := len(raw)
	depth := 0
	i := 0
	for i < n {
		c := raw[i]
		if c == '{' {
			depth++
			i++
			continue
		}
		if c == '}' {
			depth--
			i++
			continue
		}
		if c != '"' {
			i++
			continue
		}
		strStart := i + 1
		j := scanJSONStringEnd(raw, strStart)
		if j < 0 {
			return dst[:0]
		}
		pos := j + 1
		if pos < n && raw[pos] <= ' ' {
			pos = skipJSONWS(raw, pos)
		}
		if pos >= n || raw[pos] != ':' {
			i = pos
			continue
		}
		valPos := pos + 1
		if valPos < n && raw[valPos] <= ' ' {
			valPos = skipJSONWS(raw, valPos)
		}
		if valPos >= n {
			return dst[:0]
		}
		if depth == 1 && string(raw[strStart:j]) == "type" && raw[valPos] == '"' {
			vEnd := scanJSONStringEnd(raw, valPos+1)
			if vEnd > valPos+1 {
				return append(dst[:0], raw[valPos+1:vEnd]...)
			}
			return dst[:0]
		}
		i = valPos
	}
	return dst[:0]
}

func parseAnthropicMessageStart(raw []byte, summary *RawAnthropicStreamSummary) error {
	var startEv struct {
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				InputTokens              int64 `json:"input_tokens"`
				OutputTokens             int64 `json:"output_tokens"`
				CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
				CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				CacheCreation            struct {
					Ephemeral5mInputTokens int64 `json:"ephemeral_5m_input_tokens"`
					Ephemeral1hInputTokens int64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
			} `json:"usage"`
		} `json:"message"`
	}
	if err := json.Unmarshal(raw, &startEv); err != nil {
		return fmt.Errorf("upstream anthropic stream decode error: %w", err)
	}
	if startEv.Message.ID != "" {
		summary.ID = startEv.Message.ID
	}
	if startEv.Message.Model != "" {
		summary.Model = startEv.Message.Model
	}
	u := startEv.Message.Usage
	summary.InputTokens = clampNonNegativeInt(u.InputTokens)
	summary.OutputTokens = clampNonNegativeInt(u.OutputTokens)
	summary.CachedInputTokens = clampNonNegativeInt(u.CacheReadInputTokens)
	cacheCreation := u.CacheCreationInputTokens
	if cacheCreation <= 0 && (u.CacheCreation.Ephemeral5mInputTokens > 0 || u.CacheCreation.Ephemeral1hInputTokens > 0) {
		cacheCreation = u.CacheCreation.Ephemeral5mInputTokens + u.CacheCreation.Ephemeral1hInputTokens
	}
	summary.CacheCreationTokens = clampNonNegativeInt(cacheCreation)
	return nil
}

func parseAnthropicMessageDelta(raw []byte, summary *RawAnthropicStreamSummary) error {
	var deltaEv struct {
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage struct {
			InputTokens              int64 `json:"input_tokens"`
			OutputTokens             int64 `json:"output_tokens"`
			CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &deltaEv); err != nil {
		return fmt.Errorf("upstream anthropic stream decode error: %w", err)
	}
	if deltaEv.Delta.StopReason != "" {
		summary.StopReason = internAnthropicStopReason(deltaEv.Delta.StopReason)
	}
	if deltaEv.Usage.InputTokens > 0 {
		summary.InputTokens = clampNonNegativeInt(deltaEv.Usage.InputTokens)
	}
	if deltaEv.Usage.CacheReadInputTokens > 0 {
		summary.CachedInputTokens = clampNonNegativeInt(deltaEv.Usage.CacheReadInputTokens)
	}
	if deltaEv.Usage.CacheCreationInputTokens > 0 {
		summary.CacheCreationTokens = clampNonNegativeInt(deltaEv.Usage.CacheCreationInputTokens)
	}
	if deltaEv.Usage.OutputTokens > 0 {
		summary.OutputTokens = clampNonNegativeInt(deltaEv.Usage.OutputTokens)
	}
	return nil
}

func parseAnthropicStreamError(raw []byte) error {
	var errEv struct {
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &errEv); err == nil && errEv.Error != nil {
		errType := strings.TrimSpace(errEv.Error.Type)
		msg := strings.TrimSpace(errEv.Error.Message)
		return &HTTPStatusError{
			StatusCode: anthropicInlineErrorStatus(errType),
			Type:       errType,
			Message:    msg,
		}
	}
	return &HTTPStatusError{
		Message: sanitizeSnippet(string(raw)),
	}
}

func anthropicInlineErrorStatus(errType string) int {
	switch strings.ToLower(strings.TrimSpace(errType)) {
	case "rate_limit_error", "rate_limit_exceeded":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return 529
	case "api_error":
		return http.StatusInternalServerError
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	default:
		return 0
	}
}

func internAnthropicStopReason(s string) string {
	switch s {
	case "end_turn":
		return "end_turn"
	case "max_tokens":
		return "max_tokens"
	case "stop_sequence":
		return "stop_sequence"
	case "tool_use":
		return "tool_use"
	case "refusal":
		return "refusal"
	case "pause_turn":
		return "pause_turn"
	case "model_context_window_exceeded":
		return "model_context_window_exceeded"
	default:
		return s
	}
}

func clampNonNegativeInt(v int64) int {
	if v <= 0 {
		return 0
	}
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(v)
}
