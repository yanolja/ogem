// Package gateway provides an embeddable, in-process Go facade over the ogem
// AI gateway runtime.
//
// Callers construct a [Service] via [NewBuilder] and may use it in three modes:
//
//   - Mode A (Zero-Socket Direct Go): invoke [Service.ChatCompletion],
//     [Service.ChatCompletionStream], [Service.RegisterEndpoint], and
//     [Service.Reload] directly in-process with no HTTP framing or TCP sockets.
//   - Mode B (Zero-Socket In-Process HTTP): use [Service.Handler],
//     [Service.RoundTripper], or [Service.HTTPClient] to exercise the full
//     OpenAI, Anthropic, Gemini, OpenRouter (/api/v1/*), and control-plane HTTP
//     surfaces -- including live Server-Sent Events (SSE) streaming -- directly
//     in memory without binding a TCP port.
//   - Mode C (Embedded Loopback / Network Server): call [Service.Start] or
//     [Service.Run] to bind a hardened [net/http.Server] with graceful draining
//     and idempotent [Service.Close].
package gateway
