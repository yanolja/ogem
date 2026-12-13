package gateway_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/gateway"
	"github.com/yanolja/ogem/provider/claude"
	openaiprov "github.com/yanolja/ogem/provider/openai"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

type benchDiscardResponseWriter struct {
	hdr    http.Header
	status int
	bytes  int
	errBuf []byte
}

func (w *benchDiscardResponseWriter) Header() http.Header { return w.hdr }
func (w *benchDiscardResponseWriter) WriteHeader(code int) {
	w.status = code
}
func (w *benchDiscardResponseWriter) Write(p []byte) (int, error) {
	if w.status >= 400 && len(w.errBuf) < 512 {
		w.errBuf = append(w.errBuf, p...)
	}
	w.bytes += len(p)
	return len(p), nil
}
func (w *benchDiscardResponseWriter) Flush() {}
func (w *benchDiscardResponseWriter) reset() {
	clear(w.hdr)
	w.status = 0
	w.bytes = 0
	w.errBuf = w.errBuf[:0]
}

type staticBytesRT struct {
	contentType string
	bodies      [][]byte
	hdr         http.Header
	next        atomic.Uint64
}

func newStaticBytesRT(contentType string, bodies ...[]byte) *staticBytesRT {
	return &staticBytesRT{
		contentType: contentType,
		bodies:      bodies,
		hdr:         http.Header{"Content-Type": {contentType}},
	}
}

func (rt *staticBytesRT) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_, _ = io.Copy(io.Discard, req.Body)
		_ = req.Body.Close()
	}
	idx := rt.next.Add(1) % uint64(len(rt.bodies))
	body := rt.bodies[idx]
	return &http.Response{
		StatusCode:    http.StatusOK,
		Status:        "200 OK",
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        rt.hdr,
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       req,
	}, nil
}

type staticTokenSource struct{ tok *oauth2.Token }

func (s staticTokenSource) Token() (*oauth2.Token, error) { return s.tok, nil }

func buildOpenAISyncFixtures(n int) [][]byte {
	out := make([][]byte, n)
	for i := 0; i < n; i++ {
		out[i] = []byte(fmt.Sprintf(`{"id":"chatcmpl-e2e-sync-%03d","object":"chat.completion","created":1765670000,"model":"gpt-6.2-sol","choices":[{"index":0,"message":{"role":"assistant","content":"The quick brown fox jumps over the lazy dog."},"finish_reason":"stop"}],"usage":{"prompt_tokens":120,"completion_tokens":15,"total_tokens":135}}`, i))
	}
	return out
}

func buildOpenAISSEFixtures(n, chunks int) [][]byte {
	out := make([][]byte, n)
	tokens := []string{" the", " quick", " brown", " fox", " jumps", " over", " a", " lazy", " dog", "."}
	for s := 0; s < n; s++ {
		var b strings.Builder
		id := fmt.Sprintf("chatcmpl-e2e-%03d", s)
		for i := 0; i < chunks; i++ {
			tok := tokens[i%len(tokens)]
			fmt.Fprintf(&b, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1765670000,\"model\":\"gpt-6.2-sol\",\"system_fingerprint\":\"fp_e2e\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q},\"finish_reason\":null}]}\n\n", id, tok)
		}
		fmt.Fprintf(&b, "data: {\"id\":%q,\"object\":\"chat.completion.chunk\",\"created\":1765670000,\"model\":\"gpt-6.2-sol\",\"system_fingerprint\":\"fp_e2e\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":120,\"completion_tokens\":50,\"total_tokens\":170}}\n\n", id)
		b.WriteString("data: [DONE]\n\n")
		out[s] = []byte(b.String())
	}
	return out
}

func buildClaudeSSEFixtures(n, chunks int) [][]byte {
	out := make([][]byte, n)
	tokens := []string{" the", " quick", " brown", " fox", " jumps", " over", " a", " lazy", " dog", "."}
	for s := 0; s < n; s++ {
		var b strings.Builder
		fmt.Fprintf(&b, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_e2e_%03d\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-5-5\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":120,\"output_tokens\":0}}}\n\n", s)
		b.WriteString("event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		for i := 0; i < chunks; i++ {
			tok := tokens[i%len(tokens)]
			fmt.Fprintf(&b, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", tok)
		}
		b.WriteString("event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		b.WriteString("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":50}}\n\n")
		b.WriteString("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		out[s] = []byte(b.String())
	}
	return out
}

func buildE2EGatewayHandler(b *testing.B, openaiSyncBodies, openaiStreamBodies, claudeStreamBodies [][]byte) (http.Handler, string, func()) {
	b.Helper()

	sm, cleanup := state.NewMemoryManager(64 * 1024 * 1024)
	authMgr := auth.NewMemoryManager()
	vk, err := authMgr.CreateKey(context.Background(), &auth.KeyRequest{
		Name:   "bench-e2e-key",
		Models: []string{"*"},
	})
	if err != nil {
		b.Fatalf("create virtual key: %v", err)
	}
	rawKey := vk.Key

	cfg := &config.Config{ //nolint:gosec // synthetic benchmark fixture key
		Port:                8080,
		OgemApiKey:          "master-key-e2e",
		EnableVirtualKeys:   true,
		EnableMetrics:       true,
		RetryInterval:       "15s",
		RequestTimeout:      "30s",
		AllowedOrigins:      []string{"https://console.example.com"},
		CostResponseHeaders: []string{"X-Billing-Cost"},
		CallerIDHeaders:     []string{"X-Caller-Project-ID"},
		Providers: ogem.ProvidersStatus{
			"openai": {
				Regions: map[string]*ogem.RegionStatus{
					"openai": {
						Models: []*ogem.SupportedModel{
							{Name: "gpt-6.2-sol", MaxRequestsPerMinute: 0, RateKey: "gpt-6.2-sol"},
						},
					},
				},
			},
			"vertex": {
				Regions: map[string]*ogem.RegionStatus{
					"global": {
						Models: []*ogem.SupportedModel{
							{Name: "claude-sonnet-5-5", MaxRequestsPerMinute: 0, RateKey: "claude-sonnet-5-5"},
						},
					},
				},
			},
		},
	}

	proxy, err := server.NewProxyServer(sm, cleanup, cfg, authMgr, zap.NewNop().Sugar())
	if err != nil {
		b.Fatalf("create proxy: %v", err)
	}

	openAIEP, err := openaiprov.NewEndpoint("openai", "openai", "https://api.openai.com/v1", "sk-test")
	if err != nil {
		b.Fatalf("create openai endpoint: %v", err)
	}
	openAIEP.SetHTTPClients(
		&http.Client{Transport: newStaticBytesRT("application/json", openaiSyncBodies...)},
		&http.Client{Transport: newStaticBytesRT("text/event-stream", openaiStreamBodies...)},
	)
	if err := proxy.RegisterEndpoint(openAIEP, "gpt-6.2-sol"); err != nil {
		b.Fatalf("register openai endpoint: %v", err)
	}

	fakeCreds := &google.Credentials{
		ProjectID:   "bench-project",
		TokenSource: staticTokenSource{tok: &oauth2.Token{AccessToken: "tok", Expiry: time.Now().Add(time.Hour)}},
	}
	claudeEP, err := claude.NewVertexEndpointWithCredentials("bench-project", "global", fakeCreds)
	if err != nil {
		b.Fatalf("create claude vertex endpoint: %v", err)
	}
	claudeEP.SetHTTPClients(
		&http.Client{Transport: newStaticBytesRT("application/json", []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`))},
		&http.Client{Transport: newStaticBytesRT("text/event-stream", claudeStreamBodies...)},
	)
	if err := proxy.RegisterEndpoint(claudeEP, "claude-sonnet-5-5"); err != nil {
		b.Fatalf("register claude endpoint: %v", err)
	}

	handler := gateway.BuildHTTPHandler(proxy, cfg)
	return handler, rawKey, func() {
		proxy.Shutdown()
	}
}

func BenchmarkGatewayE2E_OpenAISync(b *testing.B) {
	handler, apiKey, closeFn := buildE2EGatewayHandler(b, buildOpenAISyncFixtures(128), buildOpenAISSEFixtures(1, 1), buildClaudeSSEFixtures(1, 1))
	defer closeFn()

	reqBody := []byte(`{"model":"gpt-6.2-sol","messages":[{"role":"user","content":"Tell me a quick sentence."}]}`)
	reqURL, _ := url.Parse("http://localhost:8080/v1/chat/completions")
	authHeader := "Bearer " + apiKey

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &benchDiscardResponseWriter{hdr: make(http.Header, 16)}
		baseHdr := http.Header{
			"Authorization":       {authHeader},
			"Content-Type":        {"application/json"},
			"X-Caller-Project-ID": {"proj-123"},
		}
		var br bytes.Reader
		for pb.Next() {
			rw.reset()
			br.Reset(reqBody)
			req := &http.Request{
				Method:        http.MethodPost,
				URL:           reqURL,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        baseHdr,
				Body:          io.NopCloser(&br),
				ContentLength: int64(len(reqBody)),
				Host:          "localhost:8080",
				RemoteAddr:    "127.0.0.1:12345",
			}
			handler.ServeHTTP(rw, req)
			if rw.status != http.StatusOK && rw.status != 0 {
				b.Fatalf("unexpected status %d: %s", rw.status, string(rw.errBuf))
			}
		}
	})
}

func BenchmarkGatewayE2E_OpenAIStream50(b *testing.B) {
	handler, apiKey, closeFn := buildE2EGatewayHandler(b, buildOpenAISyncFixtures(1), buildOpenAISSEFixtures(128, 50), buildClaudeSSEFixtures(1, 1))
	defer closeFn()

	reqBody := []byte(`{"model":"gpt-6.2-sol","stream":true,"messages":[{"role":"user","content":"Tell me a quick sentence."}]}`)
	reqURL, _ := url.Parse("http://localhost:8080/v1/chat/completions")
	authHeader := "Bearer " + apiKey

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &benchDiscardResponseWriter{hdr: make(http.Header, 16)}
		baseHdr := http.Header{
			"Authorization":       {authHeader},
			"Content-Type":        {"application/json"},
			"X-Caller-Project-ID": {"proj-123"},
		}
		var br bytes.Reader
		for pb.Next() {
			rw.reset()
			br.Reset(reqBody)
			req := &http.Request{
				Method:        http.MethodPost,
				URL:           reqURL,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        baseHdr,
				Body:          io.NopCloser(&br),
				ContentLength: int64(len(reqBody)),
				Host:          "localhost:8080",
				RemoteAddr:    "127.0.0.1:12345",
			}
			handler.ServeHTTP(rw, req)
			if rw.status != http.StatusOK && rw.status != 0 {
				b.Fatalf("unexpected status %d: %s", rw.status, string(rw.errBuf))
			}
		}
	})
}

func BenchmarkGatewayE2E_ClaudeVertexStream50(b *testing.B) {
	handler, apiKey, closeFn := buildE2EGatewayHandler(b, buildOpenAISyncFixtures(1), buildOpenAISSEFixtures(1, 1), buildClaudeSSEFixtures(128, 50))
	defer closeFn()

	reqBody := []byte(`{"model":"claude-sonnet-5-5","max_tokens":256,"stream":true,"messages":[{"role":"user","content":"Tell me a quick sentence."}]}`)
	reqURL, _ := url.Parse("http://localhost:8080/v1/messages")

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		rw := &benchDiscardResponseWriter{hdr: make(http.Header, 16)}
		baseHdr := http.Header{
			"X-Api-Key":           {apiKey},
			"Anthropic-Version":   {"2023-06-01"},
			"Content-Type":        {"application/json"},
			"X-Caller-Project-ID": {"proj-123"},
		}
		var br bytes.Reader
		for pb.Next() {
			rw.reset()
			br.Reset(reqBody)
			req := &http.Request{
				Method:        http.MethodPost,
				URL:           reqURL,
				Proto:         "HTTP/1.1",
				ProtoMajor:    1,
				ProtoMinor:    1,
				Header:        baseHdr,
				Body:          io.NopCloser(&br),
				ContentLength: int64(len(reqBody)),
				Host:          "localhost:8080",
				RemoteAddr:    "127.0.0.1:12345",
			}
			handler.ServeHTTP(rw, req)
			if rw.status != http.StatusOK && rw.status != 0 {
				b.Fatalf("unexpected status %d: %s", rw.status, string(rw.errBuf))
			}
		}
	})
}
