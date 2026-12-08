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

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/security"
)

const (
	requestIDHeader    = "X-Request-ID"
	maxRequestIDLength = 128
)

type requestIDContextKey struct{}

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
						case strings.HasPrefix(r.URL.Path, "/v1/messages"):
							protocol.WriteAnthropicError(tw, http.StatusInternalServerError, "api_error", "Internal server error")
						case strings.HasPrefix(r.URL.Path, "/v1beta/models"):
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

// rateLimitSubject derives the rate-limiting identity key from verified auth Identity or client IP.
func rateLimitSubject(r *http.Request) string {
	id := auth.IdentityFromContext(r.Context())
	switch id.Role() {
	case auth.RoleVirtualKey:
		return "vk:" + id.KeyID()
	case auth.RoleMaster:
		return "master"
	default:
		if ip := security.ExtractClientIP(r, false); ip != "" {
			return "ip:" + ip
		}
		return "anonymous"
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

	subject := rateLimitSubject(r)
	res, err := rl.CheckRateLimit(r.Context(), subject, r.URL.Path, "", 0, 0)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Inbound rate limit check failed", "error", err, "path", r.URL.Path)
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
	id := auth.IdentityFromContext(ctx)
	var subject string
	switch id.Role() {
	case auth.RoleVirtualKey:
		subject = "vk:" + id.KeyID()
	case auth.RoleMaster:
		subject = "master"
	default:
		subject = "anonymous"
	}
	res, err := trl.CheckRateLimit(ctx, subject, endpointPath, model, tokens, 0)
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
		case strings.HasPrefix(r.URL.Path, "/v1beta/models"):
			proto = errorProtocolGemini
		}
		if !s.enforceInboundRateLimitWithProtocol(w, r, proto) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// WrapHTTPHandler applies the standard production middleware stack (RequestID ->
// SecurityHeaders -> Recovery) around rootHandler.
func (s *ModelProxy) WrapHTTPHandler(rootHandler http.Handler) http.Handler {
	var logger *zap.SugaredLogger
	if s != nil {
		logger = s.logger
	}
	return RequestIDMiddleware(
		SecurityHeadersMiddleware(
			RecoveryMiddleware(logger)(rootHandler),
		),
	)
}
