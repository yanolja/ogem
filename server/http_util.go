package server

import (
	stdjson "encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
)

// Closed request body-size tiers enforced across all HTTP handlers.
const (
	// maxControlBodyBytes caps control-plane JSON payloads (/v1/keys).
	maxControlBodyBytes int64 = 64 << 10 // 64 KiB
	// maxEstimateBodyBytes caps /v1/cost/estimate, /v1/fine_tuning/jobs, and /v1/batches JSON payloads.
	maxEstimateBodyBytes int64 = 1 << 20 // 1 MiB
	// maxInferenceBodyBytes caps inference JSON payloads and multipart uploads.
	maxInferenceBodyBytes int64 = 32 << 20 // 32 MiB
	// maxUploadBodyBytes caps multipart file/image/audio upload payloads.
	maxUploadBodyBytes int64 = maxInferenceBodyBytes
	// defaultBodyReadTimeout bounds slow-body request reads while keeping SSE/WS open.
	defaultBodyReadTimeout = 30 * time.Second
)

// bodyReadTimeout is the active ingress request-body deadline (overridable in package tests).
var bodyReadTimeout = defaultBodyReadTimeout

// cacheStatus is the closed 3-state cache disposition reported in X-Ogem-Cache.
type cacheStatus string

const (
	cacheStatusHit    cacheStatus = "HIT"
	cacheStatusMiss   cacheStatus = "MISS"
	cacheStatusBypass cacheStatus = "BYPASS"
)

// executionMeta holds immutable attribution and telemetry metadata for a completed inference call.
type executionMeta struct {
	Provider        string
	Region          string
	Model           string
	RequestedModel  string
	ResponseID      string
	TotalLatency    time.Duration
	UpstreamLatency time.Duration
	CostUSD         float64
	Cache           cacheStatus
	Hedged          bool
	Streamed        bool
	Stream          bool
	InputTokens     int64
	OutputTokens    int64
	CachedTokens    int64
	ReasoningTokens int64
	TotalTokens     int64
}

// extraCostHeaders holds config cost_response_headers: more response headers that
// carry the request cost, for an API gateway in front of Ogem that bills from one.
var extraCostHeaders atomic.Value // []string

func setCostResponseHeaders(names []string) {
	clean := make([]string, 0, len(names))
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" && !strings.EqualFold(n, "X-Ogem-Cost-USD") && !strings.ContainsAny(n, "\r\n:") {
			clean = append(clean, http.CanonicalHeaderKey(n))
		}
	}
	extraCostHeaders.Store(clean)
}

func costResponseHeaders() []string {
	names, _ := extraCostHeaders.Load().([]string)
	return names
}

// writeAttributionHeaders writes real-time proxy attribution headers before the first response byte.
func writeAttributionHeaders(w http.ResponseWriter, meta executionMeta) {
	if w == nil {
		return
	}
	h := w.Header()
	if meta.Provider != "" {
		h.Set("X-Ogem-Provider", meta.Provider)
	}
	if meta.Region != "" {
		h.Set("X-Ogem-Region", meta.Region)
	}
	if meta.Model != "" {
		h.Set("X-Ogem-Model", meta.Model)
	}
	h.Set("X-Ogem-Latency-Ms", strconv.FormatInt(max(meta.TotalLatency.Milliseconds(), 0), 10))
	overheadUs := (meta.TotalLatency - meta.UpstreamLatency).Microseconds()
	if overheadUs < 0 {
		overheadUs = 0
	}
	h.Set("X-Ogem-Overhead-Us", strconv.FormatInt(overheadUs, 10))
	h.Set("X-Ogem-Cost-USD", fmt.Sprintf("%.6f", max(meta.CostUSD, 0)))
	if meta.CostUSD > 0 && !math.IsNaN(meta.CostUSD) && !math.IsInf(meta.CostUSD, 0) {
		for _, name := range costResponseHeaders() {
			h.Set(name, strconv.FormatFloat(meta.CostUSD, 'f', 6, 64))
		}
	}

	cacheDisp := meta.Cache
	if cacheDisp == "" {
		cacheDisp = cacheStatusBypass
	}
	h.Set("X-Ogem-Cache", string(cacheDisp))
	h.Set("X-Ogem-Hedged", strconv.FormatBool(meta.Hedged))
}

// applyBodyReadDeadline enforces a bounded read deadline for the request body phase
// via http.ResponseController and returns a restore callback clearing the deadline
// once reading completes so keep-alive connections and SSE/WebSocket upgrades remain healthy.
func applyBodyReadDeadline(w http.ResponseWriter, timeout time.Duration) func() {
	if w == nil {
		return func() {}
	}
	if timeout <= 0 {
		timeout = defaultBodyReadTimeout
	}
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return func() {}
	}
	return func() {
		_ = rc.SetReadDeadline(time.Time{})
	}
}

// clearStreamDeadlines removes HTTP read/write deadlines before transitioning a
// connection into a long-lived SSE stream or WebSocket session.
func clearStreamDeadlines(w http.ResponseWriter) {
	if w == nil {
		return
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
}

// readBoundedBody wraps r.Body with http.MaxBytesReader enforcing limit and a bounded
// body-phase read deadline, then reads the full payload.
func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("missing request body")
	}
	restore := applyBodyReadDeadline(w, bodyReadTimeout)
	defer restore()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	return io.ReadAll(r.Body)
}

// parseBoundedMultipartForm enforces a bounded body-phase read deadline and size cap
// before parsing a multipart upload form.
func parseBoundedMultipartForm(w http.ResponseWriter, r *http.Request, limit int64) error {
	if r.Body == nil {
		return errors.New("missing request body")
	}
	restore := applyBodyReadDeadline(w, bodyReadTimeout)
	defer restore()
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	// #nosec G120 -- request body bounded by http.MaxBytesReader and read deadline above
	return r.ParseMultipartForm(limit)
}

// classifyDecodeError returns a static, payload-free error classification for
// logging malformed client JSON without ever leaking raw prompt or secret input.
func classifyDecodeError(err error) string {
	if err == nil {
		return "none"
	}
	var goccySyntax *json.SyntaxError
	if errors.As(err, &goccySyntax) {
		return fmt.Sprintf("json_syntax_error_offset_%d", goccySyntax.Offset)
	}
	var stdSyntax *stdjson.SyntaxError
	if errors.As(err, &stdSyntax) {
		return fmt.Sprintf("json_syntax_error_offset_%d", stdSyntax.Offset)
	}
	var goccyType *json.UnmarshalTypeError
	if errors.As(err, &goccyType) {
		if goccyType.Field != "" {
			return "json_type_mismatch:" + goccyType.Field
		}
		return "json_type_mismatch"
	}
	var stdType *stdjson.UnmarshalTypeError
	if errors.As(err, &stdType) {
		if stdType.Field != "" {
			return "json_type_mismatch:" + stdType.Field
		}
		return "json_type_mismatch"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "json_unexpected_eof"
	}
	return "json_decode_error"
}

// isBodyReadTimeout reports whether err indicates an ingress body-read deadline timeout.
func isBodyReadTimeout(err error) bool {
	if err == nil {
		return false
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isBodyTooLarge reports whether err indicates an exceeded request body limit.
func isBodyTooLarge(err error) bool {
	if err == nil {
		return false
	}
	var maxBytesErr *http.MaxBytesError
	return errors.As(err, &maxBytesErr) || errors.Is(err, multipart.ErrMessageTooLarge)
}

// writeBodyReadError writes 413 Request Entity Too Large when the request body exceeded the limit,
// 408 Request Timeout on slow-body read timeouts, and 400 Bad Request for all other body/form read errors.
func writeBodyReadError(w http.ResponseWriter, err error) {
	if isBodyTooLarge(err) {
		protocol.WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if isBodyReadTimeout(err) {
		protocol.WriteOpenAIError(w, http.StatusRequestTimeout, "timeout_error", "request_timeout", "Request body read timed out")
		return
	}
	protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request body")
}

// writeAnthropicBodyReadError writes an Anthropic-native JSON error for body read failures.
func writeAnthropicBodyReadError(w http.ResponseWriter, err error) {
	if isBodyTooLarge(err) {
		protocol.WriteAnthropicError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body too large")
		return
	}
	if isBodyReadTimeout(err) {
		protocol.WriteAnthropicError(w, http.StatusRequestTimeout, "api_error", "Request body read timed out")
		return
	}
	protocol.WriteAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
}

// writeGeminiBodyReadError writes a Google Gemini-native JSON error for body read failures.
func writeGeminiBodyReadError(w http.ResponseWriter, err error) {
	if isBodyTooLarge(err) {
		protocol.WriteGeminiError(w, http.StatusRequestEntityTooLarge, "INVALID_ARGUMENT", "Request body too large")
		return
	}
	if isBodyReadTimeout(err) {
		protocol.WriteGeminiError(w, http.StatusRequestTimeout, "DEADLINE_EXCEEDED", "Request body read timed out")
		return
	}
	protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
}

// writeJSON sets the JSON Content-Type header and encodes v to w.
func writeJSON(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

type classifiedError struct {
	status        int
	openAIType    string
	openAICode    string
	anthropicType string
	message       string
}

// classifyError maps domain/execution errors into an HTTP status code, OpenAI error type/code,
// Anthropic error type, and a sanitized user-facing error message.
func classifyError(err error) classifiedError {
	if err == nil {
		return classifiedError{
			status:        http.StatusInternalServerError,
			openAIType:    "server_error",
			openAICode:    "internal_error",
			anthropicType: "api_error",
			message:       "Internal server error",
		}
	}

	switch {
	case errors.Is(err, files.ErrInvalidPurpose):
		return classifiedError{http.StatusBadRequest, "invalid_request_error", "invalid_purpose", "invalid_request_error", "Invalid request"}
	case errors.Is(err, files.ErrAccessDenied):
		return classifiedError{http.StatusForbidden, "permission_error", "access_denied", "permission_error", "Forbidden"}
	case errors.Is(err, files.ErrNotFound):
		return classifiedError{http.StatusNotFound, "not_found_error", "not_found", "not_found_error", "Not found"}
	case errors.Is(err, ErrPresetNotFound):
		return classifiedError{http.StatusNotFound, "not_found_error", "preset_not_found", "not_found_error", sanitizePublicErrorMessage(err.Error(), "Preset not found")}
	case errors.Is(err, provider.ErrStreamIdleTimeout):
		return classifiedError{http.StatusGatewayTimeout, "timeout_error", "stream_idle_timeout", "api_error", "Upstream stream idle timeout"}
	case errors.Is(err, provider.ErrStreamTruncated):
		return classifiedError{http.StatusBadGateway, "server_error", "stream_truncated", "api_error", "Upstream stream terminated prematurely"}
	}

	var badReqErr BadRequestError
	var guardrailErr GuardrailBlockedError
	var forbiddenErr ForbiddenError
	var notFoundErr NotFoundError
	var unavailableErr UnavailableError
	var rateLimitErr RateLimitError
	var timeoutErr RequestTimeoutError
	var internalErr InternalServerError
	var httpErr *provider.HTTPStatusError

	switch {
	case errors.As(err, &guardrailErr):
		status := guardrailErr.Status
		if status == 0 {
			status = http.StatusBadRequest
		}
		msg := sanitizePublicErrorMessage(guardrailErr.Reason, "Request blocked by content policy")
		errType := "invalid_request_error"
		if status == http.StatusUnprocessableEntity {
			errType = "content_policy_violation"
		}
		return classifiedError{status, errType, "content_policy_violation", "invalid_request_error", msg}
	case errors.As(err, &httpErr) && httpErr != nil && httpErr.StatusCode >= http.StatusBadRequest:
		return classifyUpstreamHTTPStatusError(httpErr)
	case errors.As(err, &badReqErr):
		msg := sanitizePublicErrorMessage(badReqErr.Error(), "Invalid request")
		return classifiedError{http.StatusBadRequest, "invalid_request_error", "invalid_request", "invalid_request_error", msg}
	case errors.As(err, &forbiddenErr):
		msg := sanitizePublicErrorMessage(forbiddenErr.Error(), "Forbidden")
		return classifiedError{http.StatusForbidden, "permission_error", "insufficient_permissions", "permission_error", msg}
	case errors.As(err, &notFoundErr):
		msg := sanitizePublicErrorMessage(notFoundErr.Error(), "Not found")
		return classifiedError{http.StatusNotFound, "not_found_error", "not_found", "not_found_error", msg}
	case errors.As(err, &rateLimitErr):
		msg := sanitizePublicErrorMessage(rateLimitErr.Error(), "Rate limit exceeded")
		return classifiedError{http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "rate_limit_error", msg}
	case errors.As(err, &unavailableErr):
		return classifiedError{http.StatusServiceUnavailable, "server_error", "service_unavailable", "overloaded_error", "No available endpoints"}
	case errors.As(err, &timeoutErr):
		return classifiedError{http.StatusRequestTimeout, "timeout_error", "request_timeout", "timeout_error", "Request timed out"}
	case errors.As(err, &internalErr):
		return classifiedError{http.StatusInternalServerError, "server_error", "internal_error", "api_error", "Internal server error"}
	default:
		return classifiedError{http.StatusInternalServerError, "server_error", "internal_error", "api_error", "Internal server error"}
	}
}

func isValidAnthropicErrorType(t string) bool {
	switch t {
	case "invalid_request_error", "authentication_error", "billing_error",
		"permission_error", "not_found_error", "request_too_large",
		"rate_limit_error", "api_error", "overloaded_error", "timeout_error":
		return true
	default:
		return false
	}
}

func classifyUpstreamHTTPStatusError(httpErr *provider.HTTPStatusError) classifiedError {
	var ce classifiedError
	switch httpErr.StatusCode {
	case http.StatusBadRequest:
		ce = classifiedError{http.StatusBadRequest, "invalid_request_error", "invalid_request", "invalid_request_error", "Invalid request"}
	case http.StatusUnauthorized:
		ce = classifiedError{http.StatusUnauthorized, "authentication_error", "invalid_api_key", "authentication_error", "Unauthorized"}
	case http.StatusPaymentRequired:
		ce = classifiedError{http.StatusPaymentRequired, "billing_error", "billing_error", "billing_error", "Payment required"}
	case http.StatusForbidden:
		ce = classifiedError{http.StatusForbidden, "permission_error", "insufficient_permissions", "permission_error", "Forbidden"}
	case http.StatusNotFound:
		ce = classifiedError{http.StatusNotFound, "not_found_error", "not_found", "not_found_error", "Not found"}
	case http.StatusRequestTimeout:
		ce = classifiedError{http.StatusRequestTimeout, "timeout_error", "timeout_error", "timeout_error", "Request timed out"}
	case http.StatusConflict:
		ce = classifiedError{http.StatusConflict, "conflict_error", "conflict", "invalid_request_error", "Conflict"}
	case http.StatusRequestEntityTooLarge:
		ce = classifiedError{http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "request_too_large", "Request too large"}
	case http.StatusUnprocessableEntity:
		ce = classifiedError{http.StatusUnprocessableEntity, "invalid_request_error", "unprocessable_entity", "invalid_request_error", "Unprocessable entity"}
	case http.StatusTooManyRequests:
		ce = classifiedError{http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "rate_limit_error", "Rate limit exceeded"}
	case http.StatusGatewayTimeout:
		ce = classifiedError{http.StatusGatewayTimeout, "timeout_error", "timeout_error", "timeout_error", "Upstream request timed out"}
	case 529:
		ce = classifiedError{529, "overloaded_error", "overloaded_error", "overloaded_error", "Service overloaded"}
	default:
		if httpErr.StatusCode >= http.StatusBadRequest && httpErr.StatusCode < http.StatusInternalServerError {
			ce = classifiedError{httpErr.StatusCode, "invalid_request_error", "invalid_request", "invalid_request_error", "Invalid request"}
		} else {
			return classifiedError{http.StatusInternalServerError, "server_error", "internal_error", "api_error", "Internal server error"}
		}
	}

	if upType := sanitizePublicErrorMessage(httpErr.Type, ""); upType != "" {
		ce.openAIType = upType
		if isValidAnthropicErrorType(upType) {
			ce.anthropicType = upType
		}
	}
	if upCode := sanitizePublicErrorMessage(httpErr.Code, ""); upCode != "" {
		ce.openAICode = upCode
	}
	if upMsg := sanitizePublicErrorMessage(httpErr.Message, ""); upMsg != "" {
		ce.message = upMsg
	}
	return ce
}

func sanitizePublicErrorMessage(msg, fallback string) string {
	cleaned := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(msg, "\r", " "), "\n", " "))
	if cleaned == "" {
		return fallback
	}
	if len(cleaned) > 256 {
		return cleaned[:256]
	}
	return cleaned
}

func handleError(w http.ResponseWriter, err error) {
	ce := classifyError(err)
	protocol.WriteOpenAIError(w, ce.status, ce.openAIType, ce.openAICode, ce.message)
}

func handleAnthropicError(w http.ResponseWriter, err error) {
	ce := classifyError(err)
	protocol.WriteAnthropicError(w, ce.status, ce.anthropicType, ce.message)
}

func handleGeminiError(w http.ResponseWriter, err error) {
	ce := classifyError(err)
	protocol.WriteGeminiError(w, ce.status, "", ce.message)
}

// clampInt32 saturates n into the signed 32-bit integer range without overflow.
func clampInt32(n int64) int32 {
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	if n < math.MinInt32 {
		return math.MinInt32
	}
	return int32(n)
}
