package server

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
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
	canonicalRequestIDHeader    = "X-Request-Id"
	maxRequestIDLength          = 128
	canonicalAppRefererHeader   = "Http-Referer"
	appTitleHeader              = "X-Title"
	canonicalOpenRouterTitleHdr = "X-Openrouter-Title"
	canonicalOpenRouterCatHdr   = "X-Openrouter-Categories"
	maxAppAttributionLength     = 256
	maxAlertCallerIDLength      = 128
)

func headerGetCanonical(h http.Header, canonicalKey string) string {
	if len(h) == 0 {
		return ""
	}
	if vals := h[canonicalKey]; len(vals) > 0 {
		return vals[0]
	}
	return ""
}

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
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.callerProjectID = trimmed
		return ctx
	}
	return context.WithValue(ctx, callerProjectIDContextKey{}, trimmed)
}

func callerProjectIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if bag := requestBagFromContext(ctx); bag != nil {
		return bag.callerProjectID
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
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.hasAlertCaller = true
		bag.alertCaller = alertCallerEntry{id: trimmed, explicit: true}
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
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.hasAlertCaller = true
		bag.alertCaller = alertCallerEntry{id: trimmed, explicit: false}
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
	var entry alertCallerEntry
	var hasEntry bool
	if bag := requestBagFromContext(ctx); bag != nil {
		entry, hasEntry = bag.alertCaller, bag.hasAlertCaller
	} else {
		entry, hasEntry = ctx.Value(alertCallerIDContextKey{}).(alertCallerEntry)
	}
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

type requestBagContextKey struct{}

// requestBagContext consolidates per-request gateway context values into a
// single context.Context wrapper created once in WrapHTTPHandler, eliminating
// repeated context.WithValue allocations and 300-byte http.Request clones
// across authentication and handler layers.
type requestBagContext struct {
	parent           context.Context
	requestID        string
	reqIDHdr         [1]string
	requestedModel   string
	identityCtx      context.Context
	hasAppAttr       bool
	appAttr          AppAttribution
	callerProjectID  string
	hasAlertCaller   bool
	alertCaller      alertCallerEntry
	openRouterPrefix bool
}

func (b *requestBagContext) Deadline() (time.Time, bool) { return b.parent.Deadline() }
func (b *requestBagContext) Done() <-chan struct{}       { return b.parent.Done() }
func (b *requestBagContext) Err() error                  { return b.parent.Err() }

func (b *requestBagContext) Value(key any) any {
	switch key.(type) {
	case requestBagContextKey:
		return b
	case requestIDContextKey:
		if b.requestID != "" {
			return b.requestID
		}
	case requestedModelContextKey:
		if b.requestedModel != "" {
			return b.requestedModel
		}
	case appAttributionContextKey:
		if b.hasAppAttr {
			return b.appAttr
		}
	case callerProjectIDContextKey:
		if b.callerProjectID != "" {
			return b.callerProjectID
		}
	case alertCallerIDContextKey:
		if b.hasAlertCaller {
			return b.alertCaller
		}
	case openRouterPrefixContextKey:
		if b.openRouterPrefix {
			return true
		}
	default:
		if b.identityCtx != nil {
			if v := b.identityCtx.Value(key); v != nil {
				return v
			}
		}
	}
	return b.parent.Value(key)
}

func requestBagFromContext(ctx context.Context) *requestBagContext {
	if ctx == nil {
		return nil
	}
	if b, ok := ctx.(*requestBagContext); ok {
		return b
	}
	if b, ok := ctx.Value(requestBagContextKey{}).(*requestBagContext); ok {
		return b
	}
	return nil
}

var (
	masterIdentityCtx  = auth.WithIdentity(context.Background(), auth.MasterIdentity())
	anonIdentityCtx    = auth.WithIdentity(context.Background(), auth.AnonymousIdentity())
	vkIdentityCtxCache sync.Map // map[*auth.VirtualKey]context.Context
	vkIdentityCtxCount atomic.Int64
)

const maxCachedVKIdentityCtx = 4096

func cachedIdentityContext(id auth.Identity) context.Context {
	switch id.Role() {
	case auth.RoleMaster:
		return masterIdentityCtx
	case auth.RoleAnonymous:
		return anonIdentityCtx
	case auth.RoleVirtualKey:
		if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
			if cached, found := vkIdentityCtxCache.Load(vk); found {
				if c, valid := cached.(context.Context); valid {
					return c
				}
			}
			c := auth.WithIdentity(context.Background(), id)
			if vkIdentityCtxCount.Load() < maxCachedVKIdentityCtx {
				if _, loaded := vkIdentityCtxCache.LoadOrStore(vk, c); !loaded {
					vkIdentityCtxCount.Add(1)
				}
			}
			return c
		}
	}
	return auth.WithIdentity(context.Background(), id)
}

func (s *ModelProxy) attachAuthenticatedIdentity(r *http.Request, id auth.Identity) *http.Request {
	ctx := r.Context()
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.identityCtx = cachedIdentityContext(id)
		tenantCtx := s.withCallerTenantContext(ctx)
		if tenantCtx == ctx {
			return r
		}
		return r.WithContext(tenantCtx)
	}
	newCtx := s.withCallerTenantContext(auth.WithIdentity(ctx, id))
	return r.WithContext(newCtx)
}

func withRequestedModel(ctx context.Context, model string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ctx
	}
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.requestedModel = trimmed
		return ctx
	}
	return context.WithValue(ctx, requestedModelContextKey{}, trimmed)
}

func requestedModelFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if bag := requestBagFromContext(ctx); bag != nil {
		return bag.requestedModel
	}
	model, _ := ctx.Value(requestedModelContextKey{}).(string)
	return model
}

func clientIPFromRequest(r *http.Request) string {
	return security.ExtractClientIP(r, false)
}

func (s *ModelProxy) sessionAffinityConfig() *routing.SessionAffinityConfig {
	if s == nil {
		return nil
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.sessionAffinityCfg
	}
	s.mutex.RLock()
	cfg := s.config
	s.mutex.RUnlock()
	if cfg == nil || cfg.Routing == nil {
		return nil
	}
	return cfg.Routing.SessionAffinity
}

// callerIDHeadersCanon returns pre-canonicalized request header names for caller_id_headers.
func (s *ModelProxy) callerIDHeadersCanon() ([]string, bool) {
	if s == nil {
		return nil, true
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.callerIDHeadersCanon, true
	}
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	if s.config == nil {
		return nil, true
	}
	return s.config.CallerIDHeaders, false
}

func (s *ModelProxy) billingMetadataHeadersCanon() ([]string, bool) {
	if s == nil {
		return defaultBillingMetaHdrsCanon, true
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.billingMetadataHeadersCanon, true
	}
	return nil, false
}

var defaultBillingMetaHdrsCanon = []string{http.CanonicalHeaderKey(billing.DefaultMetadataHeader)}

func extractCanonicalHeaderValue(h http.Header, canonNames []string) string {
	if len(h) == 0 {
		return ""
	}
	for _, name := range canonNames {
		if vals := h[name]; len(vals) > 0 {
			if v := strings.TrimSpace(vals[0]); v != "" {
				return v
			}
		}
	}
	return ""
}

func (s *ModelProxy) billingMetadataHeaderName() string {
	if s == nil {
		return billing.DefaultMetadataHeader
	}
	if snap := s.runtimeSnap.Load(); snap != nil {
		return snap.billingMetadataHeader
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

func (s *ModelProxy) attachRequestMetadata(ctx context.Context, r *http.Request) (context.Context, bool) {
	changed := false

	if tags := routing.ParseTagsFromHeaders(r.Header); len(tags) > 0 {
		ctx = routing.WithRequestTags(ctx, tags)
		changed = true
	}

	if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled {
		if sid := routing.ExtractSessionID(r.Header, nil, "", affCfg); sid != "" {
			ctx = routing.WithSessionID(ctx, sid)
			changed = true
		}
	}

	var rawMeta string
	if metaHdrs, isCanon := s.billingMetadataHeadersCanon(); isCanon {
		rawMeta = extractCanonicalHeaderValue(r.Header, metaHdrs)
	} else {
		rawMeta = billing.ExtractMetadataHeader(r.Header, s.billingMetadataHeaderName())
	}
	if rawMeta != "" {
		ctx = withBillingMetadata(ctx, rawMeta)
		changed = true
	}

	projectID := ""
	if callerHdrs, isCanon := s.callerIDHeadersCanon(); len(callerHdrs) > 0 {
		if isCanon {
			for _, canonName := range callerHdrs {
				if raw := headerGetCanonical(r.Header, canonName); raw != "" {
					if projectID = sanitizeAppHeaderValue(raw, maxAlertCallerIDLength); projectID != "" {
						break
					}
				}
			}
		} else {
			for _, name := range callerHdrs {
				if projectID = sanitizeAppHeaderValue(r.Header.Get(name), maxAlertCallerIDLength); projectID != "" {
					break
				}
			}
		}
	}
	if projectID == "" && rawMeta != "" {
		projectID = extractProjectIDFromBillingMetadata(rawMeta)
	}
	if projectID != "" {
		ctx = withCallerProjectID(ctx, projectID)
		ctx = withAlertCallerID(ctx, projectID)
		changed = true
	} else if s != nil && s.getAlertMonitor() != nil {
		if ip := clientIPFromRequest(r); ip != "" {
			ctx = withAlertCallerIDFallback(ctx, ip)
			changed = true
		}
	}

	return ctx, changed
}

// WithOpenRouterPrefix marks ctx as originating from an OpenRouter /api/v1/* drop-in route.
func WithOpenRouterPrefix(ctx context.Context) context.Context {
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.openRouterPrefix = true
		return ctx
	}
	return context.WithValue(ctx, openRouterPrefixContextKey{}, true)
}

// IsOpenRouterPrefix reports whether ctx originated from an OpenRouter /api/v1/* drop-in route.
func IsOpenRouterPrefix(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if bag := requestBagFromContext(ctx); bag != nil {
		return bag.openRouterPrefix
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
	if bag := requestBagFromContext(ctx); bag != nil {
		if bag.hasAppAttr {
			return bag.appAttr
		}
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

func attachAppAttribution(ctx context.Context, r *http.Request) (context.Context, bool) {
	referer := sanitizeAppHeaderValue(headerGetCanonical(r.Header, canonicalAppRefererHeader), maxAppAttributionLength)
	title := sanitizeAppHeaderValue(headerGetCanonical(r.Header, canonicalOpenRouterTitleHdr), maxAppAttributionLength)
	if title == "" {
		title = sanitizeAppHeaderValue(headerGetCanonical(r.Header, appTitleHeader), maxAppAttributionLength)
	}
	categories := sanitizeAppHeaderValue(headerGetCanonical(r.Header, canonicalOpenRouterCatHdr), maxAppAttributionLength)
	if referer == "" && title == "" && categories == "" {
		return ctx, false
	}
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
	if bag := requestBagFromContext(ctx); bag != nil {
		bag.hasAppAttr = true
		bag.appAttr = AppAttribution{
			Referer:    referer,
			Title:      title,
			Categories: categories,
		}
		return ctx, false
	}
	return context.WithValue(ctx, appAttributionContextKey{}, AppAttribution{
		Referer:    referer,
		Title:      title,
		Categories: categories,
	}), true
}

// AppAttributionMiddleware captures sanitized HTTP-Referer, X-OpenRouter-Title (fallback X-Title),
// and X-OpenRouter-Categories headers (bounded length, no control chars) onto the active OTel trace
// span as ogem.app.referer / ogem.app.title / ogem.app.categories and attaches them to request context.
func AppAttributionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, changed := attachAppAttribution(r.Context(), r)
		if !changed {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

const reqIDHexDigits = "0123456789abcdef"

var (
	reqIDPrefixOnce sync.Once
	reqIDPrefix     [16]byte // "req_" + 12 hex chars (6 random seed bytes)
	reqIDSeq        atomic.Uint64
)

func initReqIDPrefix() {
	copy(reqIDPrefix[:4], "req_")
	var seed [6]byte
	if _, err := rand.Read(seed[:]); err != nil {
		var fallback [8]byte
		// #nosec G115 -- wall-clock nanoseconds used only as fallback entropy when crypto/rand fails
		binary.BigEndian.PutUint64(fallback[:], uint64(time.Now().UnixNano()))
		copy(seed[:], fallback[2:])
	}
	for i, b := range seed {
		reqIDPrefix[4+i*2] = reqIDHexDigits[b>>4]
		reqIDPrefix[4+i*2+1] = reqIDHexDigits[b&0x0f]
	}
}

// RequestIDFromContext returns the sanitized request ID attached to ctx, or empty if unset.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if bag := requestBagFromContext(ctx); bag != nil {
		return bag.requestID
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
	reqIDPrefixOnce.Do(initReqIDPrefix)
	var seqBytes [8]byte
	binary.BigEndian.PutUint64(seqBytes[:], reqIDSeq.Add(1))
	var out [28]byte
	copy(out[:16], reqIDPrefix[:])
	for i := 0; i < 6; i++ {
		b := seqBytes[2+i]
		out[16+i*2] = reqIDHexDigits[b>>4]
		out[16+i*2+1] = reqIDHexDigits[b&0x0f]
	}
	return string(out[:])
}

// RequestIDMiddleware preserves a valid inbound X-Request-ID (<= 128 printable ASCII)
// or generates a new req_<hex> identifier, attaching it to both context and response headers.
func RequestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := sanitizeInboundRequestID(headerGetCanonical(r.Header, canonicalRequestIDHeader))
		if reqID == "" {
			reqID = generateRequestID()
		}
		w.Header()[canonicalRequestIDHeader] = []string{reqID}
		next.ServeHTTP(w, r.WithContext(WithRequestID(r.Context(), reqID)))
	})
}

var (
	hdrNoSniff    = []string{"nosniff"}
	hdrFrameDeny  = []string{"DENY"}
	hdrNoReferrer = []string{"no-referrer"}
	hdrNoStore    = []string{"no-store"}
)

func setSecurityHeaders(h http.Header) {
	h["X-Content-Type-Options"] = hdrNoSniff
	h["X-Frame-Options"] = hdrFrameDeny
	h["Referrer-Policy"] = hdrNoReferrer
	h["Cache-Control"] = hdrNoStore
}

// SecurityHeadersMiddleware attaches defense-in-depth HTTP security response headers.
func SecurityHeadersMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setSecurityHeaders(w.Header())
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

var trackingWriterPool = sync.Pool{
	New: func() any {
		return &trackingResponseWriter{}
	},
}

func handleRecoveredPanic(logger *zap.SugaredLogger, tw *trackingResponseWriter, r *http.Request, rec any) {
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

// RecoveryMiddleware recovers from handler panics, logs stack traces safely without
// exposing secrets or request bodies, and writes a JSON error envelope when uncommitted.
func RecoveryMiddleware(logger *zap.SugaredLogger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tw, _ := trackingWriterPool.Get().(*trackingResponseWriter)
			if tw == nil {
				tw = &trackingResponseWriter{}
			}
			tw.ResponseWriter = w
			tw.wroteHeader = false
			tw.statusCode = http.StatusOK
			defer func() {
				if rec := recover(); rec != nil {
					handleRecoveredPanic(logger, tw, r, rec)
				}
				tw.ResponseWriter = nil
				tw.wroteHeader = false
				tw.statusCode = 0
				trackingWriterPool.Put(tw)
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
// AppAttribution -> RequestMetadata -> SecurityHeaders -> Recovery) around rootHandler,
// fusing context attachments and panic recovery into a single middleware frame with
// pooled trackingResponseWriter and a single http.Request clone per request.
func (s *ModelProxy) WrapHTTPHandler(rootHandler http.Handler) http.Handler {
	var logger *zap.SugaredLogger
	if s != nil {
		logger = s.logger
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqID := sanitizeInboundRequestID(headerGetCanonical(r.Header, canonicalRequestIDHeader))
		if reqID == "" {
			reqID = generateRequestID()
		}
		bag := &requestBagContext{
			parent:    r.Context(),
			requestID: reqID,
			reqIDHdr:  [1]string{reqID},
		}
		h := w.Header()
		h[canonicalRequestIDHeader] = bag.reqIDHdr[:1:1]
		setSecurityHeaders(h)

		var ctx context.Context = bag
		ctx, _ = attachAppAttribution(ctx, r)
		if s != nil {
			ctx, _ = s.attachRequestMetadata(ctx, r)
		}
		reqWithCtx := r.WithContext(ctx)

		tw, _ := trackingWriterPool.Get().(*trackingResponseWriter)
		if tw == nil {
			tw = &trackingResponseWriter{}
		}
		tw.ResponseWriter = w
		tw.wroteHeader = false
		tw.statusCode = http.StatusOK
		defer func() {
			if rec := recover(); rec != nil {
				handleRecoveredPanic(logger, tw, reqWithCtx, rec)
			}
			tw.ResponseWriter = nil
			tw.wroteHeader = false
			tw.statusCode = 0
			trackingWriterPool.Put(tw)
		}()
		rootHandler.ServeHTTP(tw, reqWithCtx)
	})
}
