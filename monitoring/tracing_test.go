package monitoring

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func setupInMemoryTracing(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	t.Cleanup(func() {
		_ = tp.Shutdown(context.Background())
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})
	return exp
}

func attrMap(attrs []attribute.KeyValue) map[string]attribute.Value {
	m := make(map[string]attribute.Value, len(attrs))
	for _, a := range attrs {
		m[string(a.Key)] = a.Value
	}
	return m
}

func TestInitTracerProvider(t *testing.T) {
	prevTP := otel.GetTracerProvider()
	prevProp := otel.GetTextMapPropagator()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetTextMapPropagator(prevProp)
	})

	t.Run("disabled returns noop shutdown", func(t *testing.T) {
		shutdown, err := InitTracerProvider(context.Background(), TracingConfig{Enabled: false})
		require.NoError(t, err)
		require.NotNil(t, shutdown)
		assert.NoError(t, shutdown(context.Background()))
	})

	t.Run("enabled without endpoint installs in-process provider with traceparent propagation", func(t *testing.T) {
		shutdown, err := InitTracerProvider(context.Background(), TracingConfig{
			Enabled: true,
		})
		require.NoError(t, err)
		require.NotNil(t, shutdown)
		defer func() { assert.NoError(t, shutdown(context.Background())) }()

		ctx, span := StartGenAISpan(context.Background(), "chat", "openai", "openai", "gpt-6.2-sol")
		defer span.End()

		h := http.Header{}
		InjectTraceHeaders(ctx, h)
		assert.True(t, strings.HasPrefix(h.Get("Traceparent"), "00-"))
	})

	t.Run("enabled with HTTP URL endpoint and host:port endpoint initializes cleanly", func(t *testing.T) {
		shutdownURL, err := InitTracerProvider(context.Background(), TracingConfig{
			Enabled:     true,
			Endpoint:    "http://127.0.0.1:4318/v1/traces",
			ServiceName: "ogem-test",
		})
		require.NoError(t, err)
		assert.NoError(t, shutdownURL(context.Background()))

		shutdownHost, err := InitTracerProvider(context.Background(), TracingConfig{
			Enabled:     true,
			Endpoint:    "127.0.0.1:4318",
			ServiceName: "ogem-test-insecure",
			Insecure:    true,
		})
		require.NoError(t, err)
		assert.NoError(t, shutdownHost(context.Background()))
	})
}

type mockHijackableWriter struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (m *mockHijackableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	m.hijacked = true
	return nil, nil, nil
}

func TestTracingMiddleware_PropagationAndInterfaces(t *testing.T) {
	exp := setupInMemoryTracing(t)

	const (
		inboundTraceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		inboundParent  = "00f067aa0ba902b7"
		inboundHeader  = "00-" + inboundTraceID + "-" + inboundParent + "-01"
	)

	var (
		capturedTraceID string
		flushed         bool
		unwrappedOK     bool
		outboundHeaders http.Header
	)

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sc := trace.SpanFromContext(r.Context()).SpanContext()
		capturedTraceID = sc.TraceID().String()

		// Verify http.Flusher & http.ResponseController Unwrap support.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
			flushed = true
		}
		if u, ok := w.(interface{ Unwrap() http.ResponseWriter }); ok && u.Unwrap() != nil {
			unwrappedOK = true
		}

		// Start a nested GenAI span and inject outbound headers.
		genCtx, genSpan := StartGenAISpan(r.Context(), "chat", "openai", "us-east", "gpt-6.2-sol")
		outboundHeaders = http.Header{}
		InjectTraceHeaders(genCtx, outboundHeaders)
		RecordGenAISpanResult(genSpan, 120, 45, 30, 0.0042, nil)
		genSpan.End()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	handler := TracingMiddleware("ogem-gateway")(inner)

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("traceparent", inboundHeader)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, inboundTraceID, capturedTraceID)
	assert.Equal(t, inboundTraceID, rec.Header().Get("X-Trace-ID"))
	assert.Contains(t, rec.Header().Get("Traceparent"), inboundTraceID)
	assert.Contains(t, outboundHeaders.Get("Traceparent"), inboundTraceID)
	assert.True(t, flushed)
	assert.True(t, unwrappedOK)

	spans := exp.GetSpans()
	require.Len(t, spans, 2)

	// Child GenAI span ends first.
	genSpan := spans[0]
	assert.Equal(t, "chat gpt-6.2-sol", genSpan.Name)
	assert.Equal(t, trace.SpanKindClient, genSpan.SpanKind)
	assert.Equal(t, inboundTraceID, genSpan.SpanContext.TraceID().String())
	assert.Equal(t, codes.Ok, genSpan.Status.Code)

	genAttrs := attrMap(genSpan.Attributes)
	assert.Equal(t, "chat", genAttrs["gen_ai.operation.name"].AsString())
	assert.Equal(t, "openai", genAttrs["gen_ai.system"].AsString())
	assert.Equal(t, "gpt-6.2-sol", genAttrs["gen_ai.request.model"].AsString())
	assert.Equal(t, "us-east", genAttrs["ogem.region"].AsString())
	assert.Equal(t, int64(120), genAttrs["gen_ai.usage.input_tokens"].AsInt64())
	assert.Equal(t, int64(45), genAttrs["gen_ai.usage.output_tokens"].AsInt64())
	assert.Equal(t, int64(30), genAttrs["gen_ai.usage.cached_tokens"].AsInt64())
	assert.InDelta(t, 0.0042, genAttrs["ogem.cost_usd"].AsFloat64(), 1e-9)

	// Parent HTTP server span ends second.
	srvSpan := spans[1]
	assert.Equal(t, "POST /v1/chat/completions", srvSpan.Name)
	assert.Equal(t, trace.SpanKindServer, srvSpan.SpanKind)
	srvAttrs := attrMap(srvSpan.Attributes)
	assert.Equal(t, int64(200), srvAttrs["http.status_code"].AsInt64())
}

func TestTracingMiddleware_5xxAndHijacker(t *testing.T) {
	exp := setupInMemoryTracing(t)

	// 500 response marks server span with Error status.
	errHandler := TracingMiddleware("")(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	rec := httptest.NewRecorder()
	errHandler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	assert.Equal(t, http.StatusBadGateway, rec.Code)

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, codes.Error, spans[0].Status.Code)

	// Non-hijackable writer returns http.ErrNotSupported.
	twPlain := &tracingResponseWriter{ResponseWriter: httptest.NewRecorder()}
	_, _, err := twPlain.Hijack()
	assert.ErrorIs(t, err, http.ErrNotSupported)

	// Hijackable writer delegates Hijack cleanly for WebSocket upgrade.
	hw := &mockHijackableWriter{ResponseRecorder: httptest.NewRecorder()}
	twHijack := &tracingResponseWriter{ResponseWriter: hw}
	_, _, err = twHijack.Hijack()
	assert.NoError(t, err)
	assert.True(t, hw.hijacked)
}

func TestGenAISpan_ErrorAndNilSafety(t *testing.T) {
	exp := setupInMemoryTracing(t)

	// Nil span and nil headers must never panic.
	RecordGenAISpanResult(nil, 10, 5, 0, 0.01, errors.New("ignored"))
	InjectTraceHeaders(context.Background(), nil)

	_, span := StartGenAISpan(context.Background(), "", "claude", "", "")
	RecordGenAISpanResult(span, 0, 0, 0, 0, errors.New("upstream\n"+strings.Repeat("x", 300)))
	span.End()

	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "chat", spans[0].Name)
	assert.Equal(t, codes.Error, spans[0].Status.Code)
	assert.NotContains(t, spans[0].Status.Description, "\n")
	assert.LessOrEqual(t, len(spans[0].Status.Description), maxSpanErrorMessageLen)
}

func BenchmarkStartGenAISpan_Disabled(b *testing.B) {
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, span := StartGenAISpan(ctx, "chat", "vertex", "us-central1", "gemini-3.8-flash")
		RecordGenAISpanResult(span, 1200, 350, 400, 0.0024, nil)
		span.End()
	}
}

func BenchmarkStartGenAISpan_Disabled_Parallel(b *testing.B) {
	ctx := context.Background()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, span := StartGenAISpan(ctx, "chat", "vertex", "us-central1", "gemini-3.8-flash")
			RecordGenAISpanResult(span, 1200, 350, 400, 0.0024, nil)
			span.End()
		}
	})
}
