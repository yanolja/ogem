package server

import (
	"bytes"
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
	"sync"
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
	providerHdr     []string
	regionHdr       []string
	modelHdr        []string
	RequestedModel  string
	ResponseID      string
	TotalLatency    time.Duration
	UpstreamLatency time.Duration
	CostUSD         float64
	Cache           cacheStatus
	Hedged          bool
	FallbackUsed    bool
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

const (
	hdrOgemProvider       = "X-Ogem-Provider"
	hdrOgemRegion         = "X-Ogem-Region"
	hdrOgemModel          = "X-Ogem-Model"
	hdrOgemLatencyMs      = "X-Ogem-Latency-Ms"
	hdrOgemOverheadUs     = "X-Ogem-Overhead-Us"
	hdrOgemCostUsd        = "X-Ogem-Cost-Usd"
	hdrOgemCache          = "X-Ogem-Cache"
	hdrOgemHedged         = "X-Ogem-Hedged"
	hdrOgemFallback       = "X-Ogem-Fallback"
	hdrOgemRequestedModel = "X-Ogem-Requested-Model"
	hdrContentType        = "Content-Type"
	hdrCacheControl       = "Cache-Control"
	hdrConnection         = "Connection"
)

var (
	hdrTrue                   = []string{"true"}
	hdrFalse                  = []string{"false"}
	hdrCacheBypass            = []string{string(cacheStatusBypass)}
	hdrCacheHit               = []string{string(cacheStatusHit)}
	hdrCacheMiss              = []string{string(cacheStatusMiss)}
	hdrZeroCost               = []string{"0.000000"}
	hdrZeroInt                = []string{"0"}
	hdrContentTypeJSON        = []string{"application/json"}
	hdrContentTypeEventStream = []string{"text/event-stream"}
	hdrCacheControlNoCache    = []string{"no-cache, no-store"}
	hdrConnectionKeepAlive    = []string{"keep-alive"}
	noopDeadlineRestore       = func() {}
)

func setSSEHeaders(w http.ResponseWriter) {
	h := w.Header()
	h[hdrContentType] = hdrContentTypeEventStream
	h[hdrCacheControl] = hdrCacheControlNoCache
	h[hdrConnection] = hdrConnectionKeepAlive
}

const (
	smallIntHdrLimit     = 4096
	smallCostMicrosLimit = 8192 // $0.000000 .. $0.008191 at 6 decimal places
)

var (
	smallIntHdrOnce  sync.Once
	smallIntHdrVals  [smallIntHdrLimit][]string
	smallCostHdrOnce sync.Once
	smallCostHdrVals [smallCostMicrosLimit][]string
)

func initSmallIntHdrVals() {
	backing := make([]string, smallIntHdrLimit)
	for i := 0; i < smallIntHdrLimit; i++ {
		backing[i] = strconv.Itoa(i)
		smallIntHdrVals[i] = backing[i : i+1 : i+1]
	}
}

func initSmallCostHdrVals() {
	raw := make([]byte, smallCostMicrosLimit*8)
	for i := 0; i < smallCostMicrosLimit; i++ {
		off := i * 8
		raw[off] = '0'
		raw[off+1] = '.'
		v := i
		for d := 7; d >= 2; d-- {
			raw[off+d] = byte('0' + v%10)
			v /= 10
		}
	}
	packed := string(raw)
	backing := make([]string, smallCostMicrosLimit)
	for i := 0; i < smallCostMicrosLimit; i++ {
		off := i * 8
		backing[i] = packed[off : off+8]
		smallCostHdrVals[i] = backing[i : i+1 : i+1]
	}
}

func formatSmallIntHeader(v int64) []string {
	if v <= 0 {
		return hdrZeroInt
	}
	if v < smallIntHdrLimit {
		smallIntHdrOnce.Do(initSmallIntHdrVals)
		return smallIntHdrVals[v]
	}
	return []string{strconv.FormatInt(v, 10)}
}

func formatCostHeader(costUSD float64) []string {
	var costBuf [32]byte
	costBytes := strconv.AppendFloat(costBuf[:0], costUSD, 'f', 6, 64)
	if len(costBytes) == 8 && costBytes[0] == '0' && costBytes[1] == '.' {
		micros := 0
		valid := true
		for i := 2; i < 8; i++ {
			d := costBytes[i] - '0'
			if d > 9 {
				valid = false
				break
			}
			micros = micros*10 + int(d)
		}
		if valid {
			if micros == 0 {
				return hdrZeroCost
			}
			if micros < smallCostMicrosLimit {
				smallCostHdrOnce.Do(initSmallCostHdrVals)
				return smallCostHdrVals[micros]
			}
		}
	}
	return []string{string(costBytes)}
}

// writeAttributionHeaders writes real-time proxy attribution headers before the first response byte.
func writeAttributionHeaders(w http.ResponseWriter, meta executionMeta) {
	if w == nil {
		return
	}
	h := w.Header()

	// Fast path: pre-sliced immutable provider/region/model slices from routingSnapshot
	// plus lazily-populated smallIntHdrVals table yield zero allocations for common headers.
	if len(meta.providerHdr) > 0 {
		h[hdrOgemProvider] = meta.providerHdr
	} else if meta.Provider != "" {
		h[hdrOgemProvider] = []string{meta.Provider}
	}
	if len(meta.regionHdr) > 0 {
		h[hdrOgemRegion] = meta.regionHdr
	} else if meta.Region != "" {
		h[hdrOgemRegion] = []string{meta.Region}
	}
	if len(meta.modelHdr) > 0 {
		h[hdrOgemModel] = meta.modelHdr
	} else if meta.Model != "" {
		h[hdrOgemModel] = []string{meta.Model}
	}

	h[hdrOgemLatencyMs] = formatSmallIntHeader(meta.TotalLatency.Milliseconds())
	h[hdrOgemOverheadUs] = formatSmallIntHeader((meta.TotalLatency - meta.UpstreamLatency).Microseconds())

	if meta.CostUSD > 0 && !math.IsNaN(meta.CostUSD) && !math.IsInf(meta.CostUSD, 0) {
		costSlice := formatCostHeader(meta.CostUSD)
		h[hdrOgemCostUsd] = costSlice
		for _, name := range costResponseHeaders() {
			h[name] = costSlice
		}
	} else {
		h[hdrOgemCostUsd] = hdrZeroCost
	}

	switch meta.Cache {
	case "", cacheStatusBypass:
		h[hdrOgemCache] = hdrCacheBypass
	case cacheStatusHit:
		h[hdrOgemCache] = hdrCacheHit
	case cacheStatusMiss:
		h[hdrOgemCache] = hdrCacheMiss
	default:
		h[hdrOgemCache] = []string{string(meta.Cache)}
	}
	if meta.Hedged {
		h[hdrOgemHedged] = hdrTrue
	} else {
		h[hdrOgemHedged] = hdrFalse
	}
	if meta.FallbackUsed {
		h[hdrOgemFallback] = hdrTrue
		if meta.RequestedModel != "" {
			h[hdrOgemRequestedModel] = []string{meta.RequestedModel}
		}
	}
}

type readDeadlineSetter interface {
	SetReadDeadline(time.Time) error
}

type writeDeadlineSetter interface {
	SetWriteDeadline(time.Time) error
}

type responseWriterUnwrapper interface {
	Unwrap() http.ResponseWriter
}

func unwrapReadDeadlineSetter(w http.ResponseWriter) readDeadlineSetter {
	for i := 0; i < 16 && w != nil; i++ {
		if rds, ok := w.(readDeadlineSetter); ok {
			return rds
		}
		u, ok := w.(responseWriterUnwrapper)
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
}

func unwrapWriteDeadlineSetter(w http.ResponseWriter) writeDeadlineSetter {
	for i := 0; i < 16 && w != nil; i++ {
		if wds, ok := w.(writeDeadlineSetter); ok {
			return wds
		}
		u, ok := w.(responseWriterUnwrapper)
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
}

// applyBodyReadDeadline enforces a bounded read deadline for the request body phase
// without allocating http.ResponseController / fmt.Errorf when w does not support deadlines.
func applyBodyReadDeadline(w http.ResponseWriter, timeout time.Duration) func() {
	rds := unwrapReadDeadlineSetter(w)
	if rds == nil {
		return noopDeadlineRestore
	}
	if timeout <= 0 {
		timeout = defaultBodyReadTimeout
	}
	if err := rds.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return noopDeadlineRestore
	}
	return func() {
		_ = rds.SetReadDeadline(time.Time{})
	}
}

// clearStreamDeadlines removes HTTP read/write deadlines before transitioning a
// connection into a long-lived SSE stream or WebSocket session.
func clearStreamDeadlines(w http.ResponseWriter) {
	if w == nil {
		return
	}
	if rds := unwrapReadDeadlineSetter(w); rds != nil {
		_ = rds.SetReadDeadline(time.Time{})
	}
	if wds := unwrapWriteDeadlineSetter(w); wds != nil {
		_ = wds.SetWriteDeadline(time.Time{})
	}
}

const (
	maxPreallocBodyBytes int64 = 1 << 20
	maxPooledBodyBufCap        = 64 << 10
)

type pooledBodyBuf struct {
	data []byte
}

var bodyReadBufPool = sync.Pool{
	New: func() any {
		return &pooledBodyBuf{data: make([]byte, 0, 4096)}
	},
}

func releaseBodyReadBuf(pb *pooledBodyBuf) {
	if pb != nil && cap(pb.data) <= maxPooledBodyBufCap {
		pb.data = pb.data[:0]
		bodyReadBufPool.Put(pb)
	}
}

type overflowTriggerReader struct{}

func (overflowTriggerReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = 'x'
	return 1, nil
}

func (overflowTriggerReader) Close() error { return nil }

// notifyRequestTooLarge invokes net/http's internal requestTooLarge signal on w
// without touching the network body, matching http.MaxBytesReader connection-close
// behavior exclusively on HTTP 413 error paths.
func notifyRequestTooLarge(w http.ResponseWriter) {
	if w == nil {
		return
	}
	var one [1]byte
	_, _ = http.MaxBytesReader(w, overflowTriggerReader{}, 0).Read(one[:])
}

func readBoundedIntoSlice(w http.ResponseWriter, body io.Reader, limit int64, buf []byte) ([]byte, error) {
	if limit < 0 {
		limit = 0
	}
	maxRead := limit + 1
	if limit == math.MaxInt64 {
		maxRead = math.MaxInt64
	}
	for {
		if len(buf) == cap(buf) {
			nextCap := cap(buf) * 2
			if nextCap < 4096 {
				nextCap = 4096
			}
			if int64(nextCap) > maxRead && maxRead > 0 {
				// #nosec G115 -- maxRead < int64(nextCap) where nextCap is a positive int
				nextCap = int(maxRead)
			}
			grown := make([]byte, len(buf), nextCap)
			copy(grown, buf)
			buf = grown
		}
		avail := cap(buf) - len(buf)
		rem := maxRead - int64(len(buf))
		if int64(avail) > rem {
			// #nosec G115 -- rem is bounded in [0, avail] where avail is int
			avail = int(rem)
		}
		n, err := body.Read(buf[len(buf) : len(buf)+avail])
		buf = buf[:len(buf)+n]
		if int64(len(buf)) > limit {
			notifyRequestTooLarge(w)
			return buf[:0], &http.MaxBytesError{Limit: limit}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return buf[:0], err
		}
	}
}

// readBoundedBodyPooled reads r.Body up to limit into a pooled buffer without
// allocating http.MaxBytesReader, returning the buffer to recycle via
// releaseBodyReadBuf once the caller finishes handling the request.
// Callers must NOT retain the returned slice past releaseBodyReadBuf.
func readBoundedBodyPooled(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *pooledBodyBuf, error) {
	if r.Body == nil {
		return nil, nil, errors.New("missing request body")
	}
	if limit < 0 {
		limit = 0
	}
	if r.ContentLength > limit {
		notifyRequestTooLarge(w)
		return nil, nil, &http.MaxBytesError{Limit: limit}
	}
	if rds := unwrapReadDeadlineSetter(w); rds != nil {
		timeout := bodyReadTimeout
		if timeout <= 0 {
			timeout = defaultBodyReadTimeout
		}
		if err := rds.SetReadDeadline(time.Now().Add(timeout)); err == nil {
			defer func() {
				_ = rds.SetReadDeadline(time.Time{})
			}()
		}
	}
	pb, _ := bodyReadBufPool.Get().(*pooledBodyBuf)
	if pb == nil {
		pb = &pooledBodyBuf{data: make([]byte, 0, 4096)}
	}
	buf := pb.data[:0]
	if r.ContentLength > 0 && r.ContentLength <= maxPreallocBodyBytes {
		need := int(r.ContentLength) + 1
		if cap(buf) < need {
			buf = make([]byte, 0, need)
		}
	}
	out, err := readBoundedIntoSlice(w, r.Body, limit, buf)
	if err != nil {
		pb.data = out[:0]
		releaseBodyReadBuf(pb)
		return nil, nil, err
	}
	pb.data = out
	return out, pb, nil
}

// readBoundedBody enforces limit and a bounded body-phase read deadline directly
// without allocating http.MaxBytesReader, then returns the full payload.
func readBoundedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if r.Body == nil {
		return nil, errors.New("missing request body")
	}
	if limit < 0 {
		limit = 0
	}
	if r.ContentLength > limit {
		notifyRequestTooLarge(w)
		return nil, &http.MaxBytesError{Limit: limit}
	}
	if rds := unwrapReadDeadlineSetter(w); rds != nil {
		timeout := bodyReadTimeout
		if timeout <= 0 {
			timeout = defaultBodyReadTimeout
		}
		if err := rds.SetReadDeadline(time.Now().Add(timeout)); err == nil {
			defer func() {
				_ = rds.SetReadDeadline(time.Time{})
			}()
		}
	}
	initCap := 512
	if r.ContentLength > 0 && r.ContentLength <= maxPreallocBodyBytes {
		initCap = int(r.ContentLength) + 1
	} else if limit < int64(initCap) {
		initCap = int(limit) + 1
	}
	return readBoundedIntoSlice(w, r.Body, limit, make([]byte, 0, initCap))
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

var jsonRespBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 1024))
	},
}

const maxPooledJSONRespBufCap = 128 << 10

// writeJSON sets the JSON Content-Type header and encodes v to w using a pooled buffer.
func writeJSON(w http.ResponseWriter, v any) error {
	buf, _ := jsonRespBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 1024))
	}
	buf.Reset()
	err := json.NewEncoder(buf).Encode(v)
	if err != nil {
		if buf.Cap() <= maxPooledJSONRespBufCap {
			buf.Reset()
			jsonRespBufPool.Put(buf)
		}
		return err
	}
	w.Header()[hdrContentType] = hdrContentTypeJSON
	// #nosec G705 -- serialized JSON response body with explicit application/json and nosniff headers
	_, writeErr := w.Write(buf.Bytes())
	if buf.Cap() <= maxPooledJSONRespBufCap {
		buf.Reset()
		jsonRespBufPool.Put(buf)
	}
	return writeErr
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
