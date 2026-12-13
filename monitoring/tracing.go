package monitoring

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.21.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	defaultTracingServiceName = "ogem"
	genAITracerName           = "ogem/gen_ai"
	maxSpanErrorMessageLen    = 256
)

type cachedTracerState struct {
	tp       trace.TracerProvider
	tracer   trace.Tracer
	disabled bool
}

var genAITracerState atomic.Pointer[cachedTracerState]

func isNoopTracerProvider(tp trace.TracerProvider) bool {
	if tp == nil {
		return true
	}
	if _, ok := tp.(noop.TracerProvider); ok {
		return true
	}
	if _, ok := tp.(*noop.TracerProvider); ok {
		return true
	}
	rt := reflect.TypeOf(tp)
	if rt.Kind() == reflect.Pointer {
		elem := rt.Elem()
		if elem.Name() == "tracerProvider" && elem.PkgPath() == "go.opentelemetry.io/otel/internal/global" {
			return true
		}
	}
	return false
}

// resolveGenAITracer returns (tracer, disabled) for the currently active global TracerProvider.
// Because only comparable TracerProvider values are cached in genAITracerState, comparing
// cached.tp == tp is guaranteed panic-free and zero-allocation on the hot path.
func resolveGenAITracer() (trace.Tracer, bool) {
	tp := otel.GetTracerProvider()
	if tp == nil {
		return nil, true
	}
	if cached := genAITracerState.Load(); cached != nil && cached.tp == tp {
		return cached.tracer, cached.disabled
	}

	disabled := isNoopTracerProvider(tp)
	var tr trace.Tracer
	if !disabled {
		tr = tp.Tracer(genAITracerName)
	}
	if reflect.TypeOf(tp).Comparable() {
		genAITracerState.Store(&cachedTracerState{
			tp:       tp,
			tracer:   tr,
			disabled: disabled,
		})
	}
	return tr, disabled
}

// TracingConfig configures global OpenTelemetry distributed tracing.
type TracingConfig struct {
	Enabled     bool
	Endpoint    string
	ServiceName string
	Insecure    bool
}

// InitTracerProvider configures the global OpenTelemetry TracerProvider and
// W3C TraceContext + Baggage propagators.
//
// When cfg.Enabled is false, a no-op shutdown function is returned.
// When cfg.Enabled is true and cfg.Endpoint is empty, an in-process SDK
// TracerProvider is installed so trace IDs and traceparent headers propagate
// cleanly without requiring an external collector.
func InitTracerProvider(ctx context.Context, cfg TracingConfig) (func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }
	if !cfg.Enabled {
		return noop, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	serviceName := strings.TrimSpace(cfg.ServiceName)
	if serviceName == "" {
		serviceName = defaultTracingServiceName
	}

	res, err := resource.New(ctx,
		resource.WithAttributes(semconv.ServiceName(serviceName)),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create tracing resource: %w", err)
	}

	opts := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
	}

	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint != "" {
		expOpts := make([]otlptracehttp.Option, 0, 2)
		if strings.HasPrefix(endpoint, "http://") || strings.HasPrefix(endpoint, "https://") {
			expOpts = append(expOpts, otlptracehttp.WithEndpointURL(endpoint))
		} else {
			expOpts = append(expOpts, otlptracehttp.WithEndpoint(endpoint))
			if cfg.Insecure {
				expOpts = append(expOpts, otlptracehttp.WithInsecure())
			}
		}
		exporter, expErr := otlptracehttp.New(ctx, expOpts...)
		if expErr != nil {
			return nil, fmt.Errorf("failed to create OTLP trace exporter: %w", expErr)
		}
		opts = append(opts, sdktrace.WithBatcher(exporter))
	}

	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	return tp.Shutdown, nil
}

type tracingResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	statusCode  int
}

var (
	_ http.Flusher  = (*tracingResponseWriter)(nil)
	_ http.Hijacker = (*tracingResponseWriter)(nil)
)

func (w *tracingResponseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *tracingResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *tracingResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *tracingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, http.ErrNotSupported
}

func (w *tracingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// TracingMiddleware extracts inbound W3C traceparent headers, starts an HTTP
// server span, injects traceparent and X-Trace-ID onto response headers, and
// preserves http.Flusher, http.Hijacker, and Unwrap for SSE and WebSocket routes.
func TracingMiddleware(serviceName string) func(http.Handler) http.Handler {
	name := strings.TrimSpace(serviceName)
	if name == "" {
		name = defaultTracingServiceName
	}

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, disabled := resolveGenAITracer(); disabled && r.Header.Get("Traceparent") == "" {
				next.ServeHTTP(w, r)
				return
			}

			propagator := otel.GetTextMapPropagator()
			extractedCtx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))

			tracer := otel.Tracer(name)
			spanName := r.Method + " " + r.URL.Path
			ctx, span := tracer.Start(
				extractedCtx,
				spanName,
				trace.WithSpanKind(trace.SpanKindServer),
				trace.WithAttributes(
					attribute.String("http.method", r.Method),
					attribute.String("url.path", r.URL.Path),
				),
			)
			defer span.End()

			propagator.Inject(ctx, propagation.HeaderCarrier(w.Header()))
			if sc := span.SpanContext(); sc.HasTraceID() {
				w.Header().Set("X-Trace-ID", sc.TraceID().String())
			}

			tw := &tracingResponseWriter{ResponseWriter: w, statusCode: http.StatusOK}
			next.ServeHTTP(tw, r.WithContext(ctx))

			if span.IsRecording() {
				span.SetAttributes(attribute.Int("http.status_code", tw.statusCode))
				if tw.statusCode >= http.StatusInternalServerError {
					span.SetStatus(codes.Error, http.StatusText(tw.statusCode))
				}
			}
		})
	}
}

// StartGenAISpan starts an OpenTelemetry client span annotated with GenAI
// semantic convention attributes for an upstream LLM provider call.
// When tracing is disabled, it returns immediately with zero allocations.
func StartGenAISpan(ctx context.Context, operation, provider, region, model string) (context.Context, trace.Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	tracer, disabled := resolveGenAITracer()
	if disabled || tracer == nil {
		return ctx, trace.SpanFromContext(ctx)
	}

	op := strings.TrimSpace(operation)
	if op == "" {
		op = "chat"
	}
	m := strings.TrimSpace(model)
	spanName := op
	if m != "" {
		spanName = op + " " + m
	}

	var attrs [4]attribute.KeyValue
	n := 0
	attrs[n] = attribute.String("gen_ai.operation.name", op)
	n++
	if p := strings.TrimSpace(provider); p != "" {
		attrs[n] = attribute.String("gen_ai.system", p)
		n++
	}
	if m != "" {
		attrs[n] = attribute.String("gen_ai.request.model", m)
		n++
	}
	if r := strings.TrimSpace(region); r != "" {
		attrs[n] = attribute.String("ogem.region", r)
		n++
	}

	return tracer.Start(
		ctx,
		spanName,
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attrs[:n]...),
	)
}

// RecordGenAISpanResult annotates span with token usage, cost, and outcome status
// following OTel GenAI semantic conventions. Nil and non-recording spans are ignored with zero allocations.
func RecordGenAISpanResult(span trace.Span, promptTokens, completionTokens, cachedTokens int32, costUSD float64, err error) {
	if span == nil || !span.IsRecording() {
		return
	}

	var attrs [4]attribute.KeyValue
	n := 0
	if promptTokens > 0 {
		attrs[n] = attribute.Int64("gen_ai.usage.input_tokens", int64(promptTokens))
		n++
	}
	if completionTokens > 0 {
		attrs[n] = attribute.Int64("gen_ai.usage.output_tokens", int64(completionTokens))
		n++
	}
	if cachedTokens > 0 {
		attrs[n] = attribute.Int64("gen_ai.usage.cached_tokens", int64(cachedTokens))
		n++
	}
	if costUSD > 0 {
		attrs[n] = attribute.Float64("ogem.cost_usd", costUSD)
		n++
	}
	if n > 0 {
		span.SetAttributes(attrs[:n]...)
	}

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, sanitizeSpanError(err.Error()))
		return
	}
	span.SetStatus(codes.Ok, "")
}

// InjectTraceHeaders injects active W3C trace context headers from ctx onto h
// for outbound HTTP propagation.
func InjectTraceHeaders(ctx context.Context, h http.Header) {
	if ctx == nil || h == nil {
		return
	}
	if !trace.SpanContextFromContext(ctx).IsValid() {
		if _, disabled := resolveGenAITracer(); disabled {
			return
		}
	}
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(h))
}

func sanitizeSpanError(msg string) string {
	cleaned := strings.TrimSpace(strings.NewReplacer("\r", " ", "\n", " ").Replace(msg))
	if len(cleaned) > maxSpanErrorMessageLen {
		return cleaned[:maxSpanErrorMessageLen]
	}
	return cleaned
}
