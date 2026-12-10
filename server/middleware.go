package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goccy/go-json"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/billing"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
)

const (
	requestIDHeader             = "X-Request-ID"
	maxRequestIDLength          = 128
	appRefererHeader            = "HTTP-Referer"
	appTitleHeader              = "X-Title"
	appOpenRouterTitleHeader    = "X-OpenRouter-Title"
	appOpenRouterCategoryHeader = "X-OpenRouter-Categories"
	maxAppAttributionLength     = 256
	maxAlertCallerIDLength      = 128
)

type requestIDContextKey struct{}
type appAttributionContextKey struct{}
type openRouterPrefixContextKey struct{}
type billingMetadataContextKey struct{}
type callerProjectIDContextKey struct{}
type alertCallerIDContextKey struct{}
type requestedModelContextKey struct{}

// withCallerProjectID records the project a caller ID header named (config caller_id_headers).
func withCallerProjectID(ctx context.Context, projectID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(projectID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, callerProjectIDContextKey{}, trimmed)
}

func callerProjectIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(callerProjectIDContextKey{}).(string)
	return id
}

func extractProjectIDFromBillingMetadata(rawMeta string) string {
	trimmed := strings.TrimSpace(rawMeta)
	if trimmed == "" || trimmed[0] != '{' || len(trimmed) > billing.MaxMetadataBytes {
		return ""
	}
	var env struct {
		ProjectID      string `json:"projectId"`
		ProjectIDSnake string `json:"project_id"`
	}
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return ""
	}
	if pid := sanitizeAppHeaderValue(env.ProjectID, maxAlertCallerIDLength); pid != "" {
		return pid
	}
	return sanitizeAppHeaderValue(env.ProjectIDSnake, maxAlertCallerIDLength)
}

type alertCallerEntry struct {
	id       string
	explicit bool
}

func withBillingMetadata(ctx context.Context, raw string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, billingMetadataContextKey{}, trimmed)
}

func billingMetadataFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	raw, _ := ctx.Value(billingMetadataContextKey{}).(string)
	return raw
}

func withAlertCallerID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, alertCallerIDContextKey{}, alertCallerEntry{
		id:       trimmed,
		explicit: true,
	})
}

func withAlertCallerIDFallback(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, alertCallerIDContextKey{}, alertCallerEntry{
		id:       trimmed,
		explicit: false,
	})
}

// alertCallerIDFromContext resolves the caller identifier for alerting (e.g., 4xx bursts):
//  1. Explicit caller ID (a caller_id_headers header or direct withAlertCallerID),
//  2. Authenticated virtual key ID (when no caller ID header was present),
//  3. Fallback client IP captured from the inbound request.
func alertCallerIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	entry, hasEntry := ctx.Value(alertCallerIDContextKey{}).(alertCallerEntry)
	if hasEntry && entry.explicit && entry.id != "" {
		return entry.id
	}
	if keyID := auth.IdentityFromContext(ctx).KeyID(); keyID != "" {
		return keyID
	}
	if hasEntry {
		return entry.id
	}
	return ""
}

func (s *ModelProxy) alertCallerID(ctx context.Context) string {
	return alertCallerIDFromContext(ctx)
}

func withRequestedModel(ctx context.Context, model string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, requestedModelContextKey{}, trimmed)
}

func requestedModelFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	model, _ := ctx.Value(requestedModelContextKey{}).(string)
	return model
}

func clientIPFromRequest(r *http.Request) string {
	return security.ExtractClientIP(r, false)
}

func extractMetadataFromBody(bodyBytes []byte) map[string]any {
	if len(bodyBytes) == 0 {
		return nil
	}
	var env struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.Unmarshal(bodyBytes, &env); err != nil || len(env.Metadata) == 0 {
		return nil
	}
	return env.Metadata
}

func (s *ModelProxy) sessionAffinityConfig() *routing.SessionAffinityConfig {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg == nil || cfg.Routing == nil {
		return nil
	}
	return cfg.Routing.SessionAffinity
}

// callerIDHeaders are the request headers that name the calling project (config caller_id_headers).
func (s *ModelProxy) callerIDHeaders() []string {
	if s == nil {
		return nil
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if s.config == nil {
		return nil
	}
	return s.config.CallerIDHeaders
}

func (s *ModelProxy) billingMetadataHeaderName() string {
	if s == nil {
		return billing.DefaultMetadataHeader
	}
	if cb := s.getUsageCallback(); cb != nil {
		return cb.MetadataHeader()
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg != nil && cfg.UsageCallback != nil && strings.TrimSpace(cfg.UsageCallback.MetadataHeader) != "" {
		return strings.TrimSpace(cfg.UsageCallback.MetadataHeader)
	}
	return billing.DefaultMetadataHeader
}

func (s *ModelProxy) requestMetadataMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		changed := false

		if tags := routing.ParseTagsFromHeaders(r.Header); len(tags) > 0 {
			ctx = routing.WithRequestTags(ctx, tags)
			changed = true
		}

		if sid := routing.ExtractSessionID(r.Header, nil, "", s.sessionAffinityConfig()); sid != "" {
			ctx = routing.WithSessionID(ctx, sid)
			changed = true
		}

		rawMeta := billing.ExtractMetadataHeader(r.Header, s.billingMetadataHeaderName())
		if rawMeta != "" {
			ctx = withBillingMetadata(ctx, rawMeta)
			changed = true
		}

		projectID := ""
		for _, name := range s.callerIDHeaders() {
			if projectID = sanitizeAppHeaderValue(r.Header.Get(name), maxAlertCallerIDLength); projectID != "" {
				break
			}
		}
		if projectID == "" && rawMeta != "" {
			projectID = extractProjectIDFromBillingMetadata(rawMeta)
		}
		if projectID != "" {
			ctx = withCallerProjectID(ctx, projectID)
			ctx = withAlertCallerID(ctx, projectID)
			changed = true
		} else if ip := clientIPFromRequest(r); ip != "" {
			ctx = withAlertCallerIDFallback(ctx, ip)
			changed = true
		}

		if changed {
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// WithOpenRouterPrefix marks ctx as originating from an OpenRouter /api/v1/* drop-in route.
func WithOpenRouterPrefix(ctx context.Context) context.Context {
	return context.WithValue(ctx, openRouterPrefixContextKey{}, true)
}

// IsOpenRouterPrefix reports whether ctx originated from an OpenRouter /api/v1/* drop-in route.
func IsOpenRouterPrefix(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(openRouterPrefixContextKey{}).(bool)
	return v
}

// AppAttribution captures sanitized OpenRouter-compatible application attribution
// headers (HTTP-Referer, X-OpenRouter-Title/X-Title, X-OpenRouter-Categories)
// without ever recording prompt content or secrets.
type AppAttribution struct {
	Referer    string
	Title      string
	Categories string
}

// AppAttributionFromContext returns any sanitized AppAttribution attached to ctx.
func AppAttributionFromContext(ctx context.Context) AppAttribution {
	if ctx == nil {
		return AppAttribution{}
	}
	if attr, ok := ctx.Value(appAttributionContextKey{}).(AppAttribution); ok {
		return attr
	}
	return AppAttribution{}
}

func sanitizeAppHeaderValue(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || maxBytes <= 0 {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(trimmed), maxBytes))
	for _, r := range trimmed {
		if unicode.IsControl(r) {
			continue
		}
		if b.Len()+utf8.RuneLen(r) > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// AppAttributionMiddleware captures sanitized HTTP-Referer, X-OpenRouter-Title (fallback X-Title),
// and X-OpenRouter-Categories headers (bounded length, no control chars) onto the active OTel trace
// span as ogem.app.referer / ogem.app.title / ogem.app.categories and attaches them to request context.
func AppAttributionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		referer := sanitizeAppHeaderValue(r.Header.Get(appRefererHeader), maxAppAttributionLength)
		title := sanitizeAppHeaderValue(r.Header.Get(appOpenRouterTitleHeader), maxAppAttributionLength)
		if title == "" {
			title = sanitizeAppHeaderValue(r.Header.Get(appTitleHeader), maxAppAttributionLength)
		}
		categories := sanitizeAppHeaderValue(r.Header.Get(appOpenRouterCategoryHeader), maxAppAttributionLength)
		if referer == "" && title == "" && categories == "" {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		if span := trace.SpanFromContext(ctx); span.IsRecording() {
			attrs := make([]attribute.KeyValue, 0, 3)
			if referer != "" {
				attrs = append(attrs, attribute.String("ogem.app.referer", referer))
			}
			if title != "" {
				attrs = append(attrs, attribute.String("ogem.app.title", title))
			}
			if categories != "" {
				attrs = append(attrs, attribute.String("ogem.app.categories", categories))
			}
			span.SetAttributes(attrs...)
		}
		ctx = context.WithValue(ctx, appAttributionContextKey{}, AppAttribution{
			Referer:    referer,
			Title:      title,
			Categories: categories,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

var fallbackReqIDSeq atomic.Uint64

// RequestIDFromContext returns the sanitized request ID attached to ctx, or empty if unset.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(requestIDContextKey{}).(string); ok {
		return id
	}
	return ""
}

// WithRequestID attaches requestID to ctx using an unexported typed key.
func WithRequestID(ctx context.Context, requestID string) context.Context {
	return context.WithValue(ctx, requestIDContextKey{}, requestID)
}

func sanitizeInboundRequestID(raw string) string {
	if len(raw) == 0 || len(raw) > maxRequestIDLength {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		// Strictly printable non-whitespace ASCII (0x21..0x7E) prevents header/log injection.
		if b < 0x21 || b > 0x7E {
			return ""
		}
	}
	return raw
}

func generateRequestID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("req_%024x", fallbackReqIDSeq.Add(1))
	}
	return "req_" + hex.EncodeToString(buf[:])
}

// RequestIDMiddleware preserves a valid inbound X-Request-ID (<= 128 printable ASCII)
// or generates a new req_<hex> identifier, attaching it to both context and response headers.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := sanitizeInboundRequestID(r.Header.Get(requestIDHeader))
		if reqID == "" {
			reqID = generateRequestID()
		}
		w.Header().Set(requestIDHeader, reqID)
		next.ServeHTTP(w, r.WithContext(WithRequestID(r.Context(), reqID)))
	})
}

// SecurityHeadersMiddleware attaches defense-in-depth HTTP security response headers.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// trackingResponseWriter records whether a response header/body has been committed while
// preserving http.Flusher and http.ResponseController Unwrap support for SSE streams.
type trackingResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	statusCode  int
}

var (
	_ http.Flusher  = (*trackingResponseWriter)(nil)
	_ http.Hijacker = (*trackingResponseWriter)(nil)
)

func (w *trackingResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *trackingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *trackingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *trackingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *trackingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// RecoveryMiddleware recovers from handler panics, logs stack traces safely without
// exposing secrets or request bodies, and writes a JSON error envelope when uncommitted.
func RecoveryMiddleware(logger *zap.SugaredLogger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tw := &trackingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			defer func() {
				if rec := recover(); rec != nil {
					if logger != nil {
						logger.Errorw("Recovered from HTTP handler panic",
							"request_id", RequestIDFromContext(r.Context()),
							"method", r.Method,
							"path", r.URL.Path,
							"panic", fmt.Sprint(rec),
							"stack", string(debug.Stack()),
						)
					}
					if !tw.wroteHeader {
						switch {
						case strings.HasPrefix(r.URL.Path, "/v1/messages") || strings.HasPrefix(r.URL.Path, "/api/v1/messages"):
							protocol.WriteAnthropicError(tw, http.StatusInternalServerError, "api_error", "Internal server error")
						case strings.HasPrefix(r.URL.Path, "/v1beta/models") || (r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/models/") && strings.Contains(r.URL.Path, ":")):
							protocol.WriteGeminiError(tw, http.StatusInternalServerError, "INTERNAL", "Internal server error")
						default:
							protocol.WriteOpenAIError(tw, http.StatusInternalServerError, "server_error", "internal_error", "Internal server error")
						}
					}
				}
			}()
			next.ServeHTTP(tw, r)
		})
	}
}

// normalizeRouteTemplate collapses dynamic path parameters (IDs, model names)
// into bounded route templates so rate-limit buckets cannot be bypassed or
// cardinality-exploded by varying resource identifiers.
func normalizeRouteTemplate(rawPath string) string {
	path := rawPath
	if idx := strings.IndexByte(path, '?'); idx >= 0 {
		path = path[:idx]
	}
	if len(path) > 1 {
		path = strings.TrimRight(path, "/")
	}
	switch {
	case strings.HasPrefix(path, "/v1/files/"):
		if strings.HasSuffix(path, "/content") {
			return "/v1/files/{id}/content"
		}
		return "/v1/files/{id}"
	case strings.HasPrefix(path, "/v1/batches/"):
		if strings.HasSuffix(path, "/cancel") {
			return "/v1/batches/{id}/cancel"
		}
		return "/v1/batches/{id}"
	case strings.HasPrefix(path, "/v1/fine_tuning/jobs/"):
		switch {
		case strings.HasSuffix(path, "/cancel"):
			return "/v1/fine_tuning/jobs/{id}/cancel"
		case strings.HasSuffix(path, "/events"):
			return "/v1/fine_tuning/jobs/{id}/events"
		case strings.HasSuffix(path, "/checkpoints"):
			return "/v1/fine_tuning/jobs/{id}/checkpoints"
		case strings.HasSuffix(path, "/pause"):
			return "/v1/fine_tuning/jobs/{id}/pause"
		case strings.HasSuffix(path, "/resume"):
			return "/v1/fine_tuning/jobs/{id}/resume"
		default:
			return "/v1/fine_tuning/jobs/{id}"
		}
	case path == "/v1/responses/input_tokens":
		return "/v1/responses/input_tokens"
	case path == "/v1/responses/compact":
		return "/v1/responses/compact"
	case strings.HasPrefix(path, "/v1/responses/"):
		switch {
		case strings.HasSuffix(path, "/cancel"):
			return "/v1/responses/{id}/cancel"
		case strings.HasSuffix(path, "/input_items"):
			return "/v1/responses/{id}/input_items"
		default:
			return "/v1/responses/{id}"
		}
	case strings.HasPrefix(path, "/v1/messages/batches/"):
		switch {
		case strings.HasSuffix(path, "/cancel"):
			return "/v1/messages/batches/{id}/cancel"
		case strings.HasSuffix(path, "/results"):
			return "/v1/messages/batches/{id}/results"
		default:
			return "/v1/messages/batches/{id}"
		}
	case path == "/v1/models/count":
		return "/v1/models/count"
	case strings.HasPrefix(path, "/v1/models/"):
		if strings.HasSuffix(path, "/endpoints") {
			return "/v1/models/{id}/endpoints"
		}
		return "/v1/models/{id}"
	case strings.HasPrefix(path, "/v1/providers/"):
		return "/v1/providers/{id}"
	case strings.HasPrefix(path, "/v1beta/models/"):
		return "/v1beta/models/{model}"
	case strings.HasPrefix(path, "/v1/keys/"):
		return "/v1/keys/{id}"
	case strings.HasPrefix(path, "/tenants/"):
		rest := strings.TrimPrefix(path, "/tenants/")
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			return "/tenants/{id}" + rest[slash:]
		}
		return "/tenants/{id}"
	case strings.HasPrefix(path, "/cache/stats/tenant/"):
		return "/cache/stats/tenant/{tenant_id}"
	case strings.HasPrefix(path, "/cache/clear/tenant/"):
		return "/cache/clear/tenant/{tenant_id}"
	case strings.HasPrefix(path, "/v1/routing/circuit-breakers/"):
		if strings.HasSuffix(path, "/reset") {
			return "/v1/routing/circuit-breakers/{provider}/{region}/reset"
		}
		return "/v1/routing/circuit-breakers/{provider}/{region}"
	case strings.HasPrefix(path, "/v1/alerts/"):
		return "/v1/alerts/status"
	default:
		return path
	}
}

// rateLimitUserID derives the authenticated caller subject for rate limiting:
// virtual key ID, "master", or "" for unauthenticated callers (which fall back to ClientIP).
func rateLimitUserID(ctx context.Context) string {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleVirtualKey:
		return id.KeyID()
	case auth.RoleMaster:
		return "master"
	default:
		return ""
	}
}

type errorProtocol uint8

const (
	errorProtocolOpenAI errorProtocol = iota
	errorProtocolAnthropic
	errorProtocolGemini
)

// enforceInboundRateLimit applies the configured per-key/per-IP inbound RPM rate limiter.
// Returns true iff the request is permitted to proceed.
func (s *ModelProxy) enforceInboundRateLimit(w http.ResponseWriter, r *http.Request, anthropic bool) bool {
	proto := errorProtocolOpenAI
	if anthropic {
		proto = errorProtocolAnthropic
	}
	return s.enforceInboundRateLimitWithProtocol(w, r, proto)
}

func (s *ModelProxy) enforceInboundRateLimitWithProtocol(w http.ResponseWriter, r *http.Request, proto errorProtocol) bool {
	rl := s.getRateLimiter()
	if rl == nil {
		return true
	}

	userID := rateLimitUserID(r.Context())
	clientIP := security.ExtractClientIP(r, false)
	if userID == "" && clientIP == "" {
		clientIP = "unknown"
	}
	tenantID := s.resolveTenantID(r.Context())
	routeTemplate := normalizeRouteTemplate(r.URL.Path)

	res, err := rl.CheckRateLimitRequest(r.Context(), security.RateLimitRequest{
		UserID:   userID,
		ClientIP: clientIP,
		TenantID: tenantID,
		Endpoint: routeTemplate,
	})
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Inbound rate limit check failed", "error", err, "route", routeTemplate)
		}
		return true
	}
	if res == nil || res.Allowed {
		return true
	}

	if !res.ResetTime.IsZero() {
		secs := int(time.Until(res.ResetTime).Seconds())
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
	}
	switch proto {
	case errorProtocolAnthropic:
		protocol.WriteAnthropicError(w, http.StatusTooManyRequests, "rate_limit_error", "Rate limit exceeded")
	case errorProtocolGemini:
		protocol.WriteGeminiError(w, http.StatusTooManyRequests, "RESOURCE_EXHAUSTED", "Rate limit exceeded")
	default:
		protocol.WriteOpenAIError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limit_exceeded", "Rate limit exceeded")
	}
	return false
}

// enforceInboundTokenRateLimit checks per-key/per-IP inbound TPM limits when configured.
func (s *ModelProxy) enforceInboundTokenRateLimit(ctx context.Context, endpointPath, model string, tokens int64) error {
	if tokens <= 0 {
		return nil
	}
	trl := s.getTokenRateLimiter()
	if trl == nil {
		return nil
	}
	userID := rateLimitUserID(ctx)
	if userID == "" {
		userID = "anonymous"
	}
	res, err := trl.CheckRateLimitRequest(ctx, security.RateLimitRequest{
		UserID:     userID,
		TenantID:   s.resolveTenantID(ctx),
		Endpoint:   normalizeRouteTemplate(endpointPath),
		Model:      model,
		TokenCount: tokens,
	})
	if err != nil || res == nil || res.Allowed {
		return nil
	}
	return RateLimitError{fmt.Errorf("token rate limit exceeded")}
}

// RateLimitMiddleware wraps next with inbound per-key/per-IP RPM enforcement.
func (s *ModelProxy) RateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto := errorProtocolOpenAI
		switch {
		case strings.HasPrefix(r.URL.Path, "/v1/messages"):
			proto = errorProtocolAnthropic
		case strings.HasPrefix(r.URL.Path, "/v1beta/models") || (r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/models/") && strings.Contains(r.URL.Path, ":")):
			proto = errorProtocolGemini
		}
		if !s.enforceInboundRateLimitWithProtocol(w, r, proto) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WrapHTTPHandler applies the standard production middleware stack (RequestID ->
// AppAttribution -> RequestMetadata -> SecurityHeaders -> Recovery) around rootHandler.
func (s *ModelProxy) WrapHTTPHandler(rootHandler http.Handler) http.Handler {
	var logger *zap.SugaredLogger
	if s != nil {
		logger = s.logger
	}
	return RequestIDMiddleware(
		AppAttributionMiddleware(
			s.requestMetadataMiddleware(
				SecurityHeadersMiddleware(
					RecoveryMiddleware(logger)(rootHandler),
				),
			),
		),
	)
}
