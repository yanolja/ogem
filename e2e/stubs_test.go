package e2e_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// minimalPNGBytes is a valid 1x1 transparent PNG image for deterministic image stubs.
var minimalPNGBytes = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
	0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
	0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
	0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
	0x42, 0x60, 0x82,
}

var minimalPNGBase64 = base64.StdEncoding.EncodeToString(minimalPNGBytes)

// StubSuite wires deterministic upstream wire stubs for every external provider
// plus a local Streamable-HTTP MCP server.
type StubSuite struct {
	proxy *SandboxProxy

	mu                    sync.Mutex
	fineTuningStatus      map[string]string
	batchStatus           map[string]string
	openAIImageEditFields []string
	realtimeHeaders       []http.Header
	bflPollCounts         map[string]int
	bflSampleHadXKey      bool
	openAIChatSeq         atomic.Int64
	watsonxIAMCount       atomic.Int64
	watsonxAuthRetryCount atomic.Int64
	gcpOAuthTokenCount    atomic.Int64
	circuitFailRemaining  atomic.Int32
	hedgeSlowCalls        atomic.Int64
	hedgeFastCalls        atomic.Int64
	mcpDeletedSessions    []string

	mcpServer *httptest.Server
}

func newStubSuite(t testing.TB, proxy *SandboxProxy) *StubSuite {
	t.Helper()

	s := &StubSuite{
		proxy:            proxy,
		fineTuningStatus: make(map[string]string),
		batchStatus:      make(map[string]string),
		bflPollCounts:    make(map[string]int),
	}

	proxy.RegisterHost("api.openai.com", http.HandlerFunc(s.handleOpenAI))
	proxy.RegisterHost("api.anthropic.com", http.HandlerFunc(s.handleAnthropic))
	proxy.RegisterHost("generativelanguage.googleapis.com", http.HandlerFunc(s.handleGemini))
	proxy.RegisterHost("openrouter.ai", http.HandlerFunc(s.handleOpenRouter))
	proxy.RegisterHost("api.cohere.com", http.HandlerFunc(s.handleCohere))
	proxy.RegisterHost("api.groq.com", http.HandlerFunc(s.handleGroq))
	proxy.RegisterHost("api.mistral.ai", http.HandlerFunc(s.handleMistral))
	proxy.RegisterHost("api.x.ai", http.HandlerFunc(s.handleXAI))
	proxy.RegisterHost("router.huggingface.co", http.HandlerFunc(s.handleHuggingFace))
	proxy.RegisterHost("api.bfl.ai", http.HandlerFunc(s.handleBFLMain))
	proxy.RegisterHost("api.us1.bfl.ai", http.HandlerFunc(s.handleBFLRegional))
	proxy.RegisterHost("api.elevenlabs.io", http.HandlerFunc(s.handleElevenLabs))
	proxy.RegisterHost("api.deepgram.com", http.HandlerFunc(s.handleDeepgram))
	proxy.RegisterHost("iam.cloud.ibm.com", http.HandlerFunc(s.handleIBMCloudIAM))
	proxy.RegisterHost("us-south.ml.cloud.ibm.com", http.HandlerFunc(s.handleWatsonx))
	proxy.RegisterHost("api.deepseek.com", http.HandlerFunc(s.handleDeepSeek))
	proxy.RegisterHost("sandbox-res.openai.azure.com", http.HandlerFunc(s.handleAzureOpenAI))
	proxy.RegisterHost("oauth2.googleapis.com", http.HandlerFunc(s.handleGCPOAuth2))
	proxy.RegisterHost("us-central1-aiplatform.googleapis.com", s.vertexAIHandler("us-central1-aiplatform.googleapis.com"))
	proxy.RegisterHost("us-east5-aiplatform.googleapis.com", s.vertexAIHandler("us-east5-aiplatform.googleapis.com"))
	proxy.RegisterHost("aiplatform.googleapis.com", s.vertexAIHandler("aiplatform.googleapis.com"))
	proxy.RegisterHost("bedrock-runtime.us-east-1.amazonaws.com", s.bedrockHandler("bedrock-runtime.us-east-1.amazonaws.com"))
	proxy.RegisterHost("bedrock-runtime.eu-west-1.amazonaws.com", s.bedrockHandler("bedrock-runtime.eu-west-1.amazonaws.com"))
	proxy.RegisterHost("api.writer.com", http.HandlerFunc(s.handleWriter))
	proxy.RegisterHost("llm-gateway.assemblyai.com", http.HandlerFunc(s.handleAssemblyAI))
	proxy.RegisterHost("api.voyageai.com", http.HandlerFunc(s.handleVoyage))
	proxy.RegisterHost("hedge-slow.sandbox.test", http.HandlerFunc(s.handleHedgeSlow))
	proxy.RegisterHost("hedge-fast.sandbox.test", http.HandlerFunc(s.handleHedgeFast))

	s.mcpServer = httptest.NewServer(http.HandlerFunc(s.handleLocalMCP))
	t.Cleanup(s.mcpServer.Close)

	return s
}

func (s *StubSuite) SetCircuitFailRemaining(n int32) {
	s.circuitFailRemaining.Store(n)
}

func (s *StubSuite) MCPURL() string {
	return s.mcpServer.URL + "/mcp"
}

func (s *StubSuite) ImageEditFields() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.openAIImageEditFields...)
}

func (s *StubSuite) RealtimeUpstreamHeaders() []http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]http.Header, len(s.realtimeHeaders))
	for i, h := range s.realtimeHeaders {
		out[i] = h.Clone()
	}
	return out
}

func (s *StubSuite) BFLPollCount(jobID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bflPollCounts[jobID]
}

func (s *StubSuite) BFLSampleHadXKey() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bflSampleHadXKey
}

func (s *StubSuite) MCPDeletedSessions() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.mcpDeletedSessions...)
}

// -----------------------------------------------------------------------------
// 1. api.openai.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleOpenAI(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "Bearer sk-openai-rate-limited" {
		w.Header().Set("Retry-After", "30")
		writeStubJSON(w, http.StatusTooManyRequests, map[string]any{
			"error": map[string]any{
				"message": "rate limit reached for account",
				"type":    "requests",
				"code":    "rate_limit_exceeded",
			},
		})
		return
	}

	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/v1/chat/completions":
		s.handleOpenAIChat(w, r)
	case r.Method == http.MethodPost && path == "/v1/completions":
		s.handleOpenAICompletions(w, r)
	case r.Method == http.MethodPost && path == "/v1/responses":
		s.handleOpenAIResponses(w, r)
	case r.Method == http.MethodPost && path == "/v1/responses/compact":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":         "resp_compact_sandbox_1",
			"object":     "response.compaction",
			"created_at": time.Now().Unix(),
			"output": []map[string]any{
				{
					"id":   "msg_compact_1",
					"type": "message",
					"role": "user",
					"content": []map[string]any{
						{"type": "input_text", "text": "compacted summary"},
					},
				},
			},
			"usage": map[string]any{
				"input_tokens":  40,
				"output_tokens": 12,
				"total_tokens":  52,
			},
		})
	case r.Method == http.MethodPost && path == "/v1/embeddings":
		s.handleOpenAIEmbeddings(w, r)
	case r.Method == http.MethodPost && path == "/v1/images/generations":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"created": time.Now().Unix(),
			"data": []map[string]any{
				{"b64_json": minimalPNGBase64, "revised_prompt": "sandbox openai image"},
			},
		})
	case r.Method == http.MethodPost && path == "/v1/images/edits":
		s.handleOpenAIImageEdits(w, r)
	case r.Method == http.MethodPost && path == "/v1/audio/speech":
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ID3\x03\x00\x00\x00\x00\x00\x00sandbox-openai-tts"))
	case r.Method == http.MethodPost && path == "/v1/audio/transcriptions":
		s.handleOpenAITranscriptions(w, r)
	case r.Method == http.MethodPost && path == "/v1/audio/translations":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"text": "sandbox openai translation",
		})
	case r.Method == http.MethodPost && path == "/v1/moderations":
		s.handleOpenAIModerations(w, r)
	case r.Method == http.MethodPost && (path == "/v1/realtime/client_secrets" || path == "/v1/realtime/sessions"):
		writeStubJSON(w, http.StatusOK, map[string]any{
			"value":      "ek_sandbox_realtime_secret",
			"expires_at": time.Now().Add(10 * time.Minute).Unix(),
			"session": map[string]any{
				"id":    "sess_sandbox_rt_1",
				"model": "gpt-realtime",
			},
		})
	case r.Method == http.MethodPost && path == "/v1/realtime/transcription_sessions":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":     "tsess_sandbox_1",
			"object": "realtime.transcription_session",
			"client_secret": map[string]any{
				"value":      "ek_sandbox_transcription_secret",
				"expires_at": time.Now().Add(10 * time.Minute).Unix(),
			},
		})
	case r.Method == http.MethodPost && path == "/v1/realtime/calls":
		w.Header().Set("Content-Type", "application/sdp")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=sandbox-sdp-answer\r\nt=0 0\r\n"))
	case r.Method == http.MethodGet && path == "/v1/realtime":
		s.handleOpenAIRealtimeWS(w, r)
	case r.Method == http.MethodPost && path == "/v1/files":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":         "file-upstream-ft-1",
			"object":     "file",
			"bytes":      64,
			"created_at": time.Now().Unix(),
			"filename":   "training.jsonl",
			"purpose":    "fine-tune",
			"status":     "processed",
		})
	case strings.HasPrefix(path, "/v1/batches"):
		s.handleOpenAIBatches(w, r)
	case strings.HasPrefix(path, "/v1/fine_tuning/jobs"):
		s.handleOpenAIFineTuning(w, r)
	case r.Method == http.MethodDelete && strings.HasPrefix(path, "/v1/models/"):
		modelID := strings.TrimPrefix(path, "/v1/models/")
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      modelID,
			"object":  "model",
			"deleted": true,
		})
	case r.Method == http.MethodGet && path == "/v1/models":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "gpt-6.2-sol", "object": "model", "owned_by": "openai"}},
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.openai.com")
	}
}

func (s *StubSuite) handleOpenAIChat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	model, _ := body["model"].(string)
	if model == "" {
		model = "gpt-6.2-sol"
	}
	if model == "gpt-6.2-fail-503" {
		writeStubJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": map[string]any{
				"message": "simulated upstream 503",
				"type":    "server_error",
				"code":    "service_unavailable",
			},
		})
		return
	}
	if model == "gpt-circuit-400" {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message": "simulated client 400 error",
				"type":    "invalid_request_error",
				"code":    "invalid_request",
			},
		})
		return
	}
	if model == "gpt-circuit-500" {
		if s.circuitFailRemaining.Add(-1) >= 0 {
			writeStubJSON(w, http.StatusInternalServerError, map[string]any{
				"error": map[string]any{
					"message": "simulated upstream 500 failure",
					"type":    "server_error",
					"code":    "internal_error",
				},
			})
			return
		}
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-circuit-recovered",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "circuit-recovered-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
		return
	}

	stream, _ := body["stream"].(bool)
	_, hasTools := body["tools"]
	promptJoined := extractAllStrings(body["messages"])
	wantToolCall := hasTools && strings.Contains(promptJoined, "use_tool")
	replyText := "openai-ok:" + model
	if strings.Contains(promptJoined, "emit_forbidden_post") {
		replyText = "safe output with forbidden_secret_token inside"
	}

	chatID := "chatcmpl-sandbox-" + strconv.FormatInt(s.openAIChatSeq.Add(1), 10)
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		writeSSEChunk := func(v any) {
			b, _ := json.Marshal(v)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		now := time.Now().Unix()
		writeSSEChunk(map[string]any{
			"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant"}}},
		})
		switch {
		case wantToolCall:
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{
					"tool_calls": []map[string]any{{
						"index": 0, "id": "call_sandbox_stream_1", "type": "function",
						"function": map[string]any{"name": "get_weather", "arguments": `{"city":"Seoul"}`},
					}},
				}}},
			})
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
				"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 7, "total_tokens": 18},
			})
		case strings.Contains(promptJoined, "emit_forbidden_stream"):
			for _, tok := range []string{"safe prefix ", "forbidden_", "secret_token", " trailing"} {
				writeSSEChunk(map[string]any{
					"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
					"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": tok}}},
				})
			}
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 8, "total_tokens": 18},
			})
		case strings.Contains(promptJoined, "emit_pii_stream"):
			for _, tok := range []string{"reach ", "bob.smith@", "example.org", " or ssn ", "987-65-", "4321", " please"} {
				writeSSEChunk(map[string]any{
					"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
					"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": tok}}},
				})
			}
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 9, "total_tokens": 19},
			})
		default:
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{"content": replyText}}},
			})
			writeSSEChunk(map[string]any{
				"id": chatID, "object": "chat.completion.chunk", "created": now, "model": model,
				"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 8, "total_tokens": 20},
			})
		}
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	msg := map[string]any{"role": "assistant", "content": replyText}
	finishReason := "stop"
	if wantToolCall {
		msg = map[string]any{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []map[string]any{{
				"id":   "call_sandbox_sync_1",
				"type": "function",
				"function": map[string]any{
					"name":      "get_weather",
					"arguments": `{"city":"Seoul"}`,
				},
			}},
		}
		finishReason = "tool_calls"
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":      chatID,
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{
			{"index": 0, "message": msg, "finish_reason": finishReason},
		},
		"usage": map[string]any{
			"prompt_tokens":     15,
			"completion_tokens": 9,
			"total_tokens":      24,
		},
	})
}

func (s *StubSuite) handleOpenAICompletions(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	model, _ := body["model"].(string)
	stream, _ := body["stream"].(bool)
	now := time.Now().Unix()

	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		chunk1, _ := json.Marshal(map[string]any{
			"id": "cmpl-sandbox-1", "object": "text_completion", "created": now, "model": model,
			"choices": []map[string]any{{"text": "legacy ", "index": 0, "finish_reason": nil}},
		})
		chunk2, _ := json.Marshal(map[string]any{
			"id": "cmpl-sandbox-1", "object": "text_completion", "created": now, "model": model,
			"choices": []map[string]any{{"text": "stream-ok", "index": 0, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", chunk1, chunk2)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":      "cmpl-sandbox-sync",
		"object":  "text_completion",
		"created": now,
		"model":   model,
		"choices": []map[string]any{{"text": "legacy-sync-ok", "index": 0, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 4, "total_tokens": 9},
	})
}

func (s *StubSuite) handleOpenAIResponses(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	model, _ := body["model"].(string)
	stream, _ := body["stream"].(bool)
	now := time.Now().Unix()

	completedObj := map[string]any{
		"id":          "resp_native_sandbox_1",
		"object":      "response",
		"created_at":  now,
		"status":      "completed",
		"model":       model,
		"output_text": "native-responses-ok",
		"output": []map[string]any{
			{
				"id":     "msg_resp_1",
				"type":   "message",
				"role":   "assistant",
				"status": "completed",
				"content": []map[string]any{
					{"type": "output_text", "text": "native-responses-ok"},
				},
			},
		},
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 6, "total_tokens": 16},
	}

	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		ev1, _ := json.Marshal(map[string]any{"type": "response.created", "response": map[string]any{"id": "resp_native_sandbox_1", "object": "response", "status": "in_progress", "model": model}})
		ev2, _ := json.Marshal(map[string]any{"type": "response.output_text.delta", "delta": "native-responses-ok"})
		ev3, _ := json.Marshal(map[string]any{"type": "response.completed", "response": completedObj})
		_, _ = fmt.Fprintf(w, "event: response.created\ndata: %s\n\nevent: response.output_text.delta\ndata: %s\n\nevent: response.completed\ndata: %s\n\n", ev1, ev2, ev3)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	writeStubJSON(w, http.StatusOK, completedObj)
}

func (s *StubSuite) handleOpenAIEmbeddings(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		EncodingFormat string          `json:"encoding_format"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}

	vec := []float32{0.125, -0.25, 0.5, 0.75}
	var embVal any = vec
	if strings.EqualFold(body.EncodingFormat, "base64") {
		embVal = encodeFloat32Base64(vec)
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"model":  body.Model,
		"data": []map[string]any{
			{"object": "embedding", "index": 0, "embedding": embVal},
		},
		"usage": map[string]any{"prompt_tokens": 4, "total_tokens": 4},
	})
}

func (s *StubSuite) handleOpenAIImageEdits(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	// #nosec G120 -- request body bounded by http.MaxBytesReader above
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid multipart"}})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	var fields []string
	if r.MultipartForm != nil {
		for k, files := range r.MultipartForm.File {
			for range files {
				fields = append(fields, k)
			}
		}
	}
	sort.Strings(fields)
	s.mu.Lock()
	s.openAIImageEditFields = fields
	s.mu.Unlock()

	writeStubJSON(w, http.StatusOK, map[string]any{
		"created": time.Now().Unix(),
		"data": []map[string]any{
			{"b64_json": minimalPNGBase64},
		},
	})
}

func (s *StubSuite) handleOpenAITranscriptions(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	// #nosec G120 -- request body bounded by http.MaxBytesReader above
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "invalid multipart"}})
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()

	format := strings.ToLower(strings.TrimSpace(r.FormValue("response_format")))
	switch format {
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("sandbox plain transcript\n"))
	case "verbose_json":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"task":     "transcribe",
			"language": "english",
			"duration": 1.5,
			"text":     "sandbox verbose transcript",
			"segments": []map[string]any{
				{"id": 0, "start": 0.0, "end": 1.5, "text": "sandbox verbose transcript"},
			},
		})
	default:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"text": "sandbox json transcript",
		})
	}
}

func (s *StubSuite) handleOpenAIModerations(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}
	model := body.Model
	if model == "" {
		model = "omni-moderation-latest"
	}

	applied := map[string][]string{"illicit": {"text"}, "violence": {"text"}}
	if strings.Contains(string(body.Input), "image_url") {
		applied["illicit"] = []string{"text", "image"}
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":    "modr-sandbox-1",
		"model": model,
		"results": []map[string]any{
			{
				"flagged": true,
				"categories": map[string]bool{
					"illicit":  true,
					"violence": false,
				},
				"category_scores": map[string]float64{
					"illicit":  0.91,
					"violence": 0.02,
				},
				"category_applied_input_types": applied,
			},
		},
	})
}

func (s *StubSuite) handleOpenAIRealtimeWS(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.realtimeHeaders = append(s.realtimeHeaders, r.Header.Clone())
	s.mu.Unlock()

	upgrader := websocket.Upgrader{
		Subprotocols: []string{"realtime"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()

	for {
		msgType, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		switch msgType {
		case websocket.TextMessage:
			if err := conn.WriteMessage(websocket.TextMessage, append([]byte("echo:"), payload...)); err != nil {
				return
			}
		case websocket.BinaryMessage:
			rev := make([]byte, len(payload))
			for i := range payload {
				rev[len(payload)-1-i] = payload[i]
			}
			if err := conn.WriteMessage(websocket.BinaryMessage, rev); err != nil {
				return
			}
		}
	}
}

func (s *StubSuite) handleOpenAIFineTuning(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/fine_tuning/jobs")
	now := time.Now().Unix()

	if rest == "" {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				Model        string `json:"model"`
				TrainingFile string `json:"training_file"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			jobID := "ftjob-sandbox-1"
			s.mu.Lock()
			s.fineTuningStatus[jobID] = "running"
			s.mu.Unlock()
			writeStubJSON(w, http.StatusOK, map[string]any{
				"id":            jobID,
				"object":        "fine_tuning.job",
				"model":         body.Model,
				"training_file": body.TrainingFile,
				"status":        "running",
				"created_at":    now,
			})
			return
		case http.MethodGet:
			writeStubJSON(w, http.StatusOK, map[string]any{
				"object":   "list",
				"data":     []map[string]any{{"id": "ftjob-sandbox-1", "object": "fine_tuning.job", "model": "gpt-5.4-mini", "status": "running", "training_file": "file-upstream-ft-1", "created_at": now}},
				"has_more": false,
			})
			return
		}
	}

	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	jobID := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	s.mu.Lock()
	status := s.fineTuningStatus[jobID]
	if status == "" {
		status = "running"
	}
	s.mu.Unlock()

	switch {
	case action == "" && r.Method == http.MethodGet:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id": jobID, "object": "fine_tuning.job", "model": "gpt-5.4-mini",
			"training_file": "file-upstream-ft-1", "status": status, "created_at": now,
		})
	case action == "events" && r.Method == http.MethodGet:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": "ftevent-1", "object": "fine_tuning.job.event", "created_at": now, "level": "info", "message": "sandbox step 10"},
			},
			"has_more": false,
		})
	case action == "checkpoints" && r.Method == http.MethodGet:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{
					"id":                          "ftckpt-1",
					"object":                      "fine_tuning.job.checkpoint",
					"created_at":                  now,
					"fine_tuned_model_checkpoint": "ft:gpt-5.4-mini:sandbox:ckpt1",
					"step_number":                 10,
					"metrics":                     map[string]any{"step": 10, "train_loss": 0.14},
				},
			},
			"has_more": false,
		})
	case action == "pause" && r.Method == http.MethodPost:
		s.mu.Lock()
		s.fineTuningStatus[jobID] = "paused"
		s.mu.Unlock()
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id": jobID, "object": "fine_tuning.job", "model": "gpt-5.4-mini",
			"training_file": "file-upstream-ft-1", "status": "paused", "created_at": now,
		})
	case action == "resume" && r.Method == http.MethodPost:
		s.mu.Lock()
		s.fineTuningStatus[jobID] = "running"
		s.mu.Unlock()
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id": jobID, "object": "fine_tuning.job", "model": "gpt-5.4-mini",
			"training_file": "file-upstream-ft-1", "status": "running", "created_at": now,
		})
	case action == "cancel" && r.Method == http.MethodPost:
		s.mu.Lock()
		s.fineTuningStatus[jobID] = "cancelled"
		s.mu.Unlock()
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id": jobID, "object": "fine_tuning.job", "model": "gpt-5.4-mini",
			"training_file": "file-upstream-ft-1", "status": "cancelled", "created_at": now,
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.openai.com")
	}
}

// -----------------------------------------------------------------------------
// 2. api.anthropic.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleAnthropic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case r.Method == http.MethodPost && path == "/v1/messages":
		s.handleAnthropicMessages(w, r)
	case r.Method == http.MethodPost && path == "/v1/messages/count_tokens":
		writeStubJSON(w, http.StatusOK, map[string]any{"input_tokens": 123})
	case r.Method == http.MethodPost && path == "/v1/messages/batches":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":                "msgbatch_sandbox_1",
			"type":              "message_batch",
			"processing_status": "in_progress",
			"created_at":        "2026-12-09T00:00:00Z",
			"request_counts":    map[string]int{"processing": 1, "succeeded": 0, "errored": 0, "canceled": 0, "expired": 0},
		})
	case r.Method == http.MethodGet && path == "/v1/messages/batches":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"data": []map[string]any{
				{"id": "msgbatch_sandbox_1", "type": "message_batch", "processing_status": "in_progress"},
			},
			"has_more": false,
			"first_id": "msgbatch_sandbox_1",
			"last_id":  "msgbatch_sandbox_1",
		})
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/v1/messages/batches/") && !strings.HasSuffix(path, "/results"):
		batchID := strings.TrimPrefix(path, "/v1/messages/batches/")
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":                batchID,
			"type":              "message_batch",
			"processing_status": "in_progress",
		})
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/messages/batches/") && strings.HasSuffix(path, "/cancel"):
		batchID := strings.TrimSuffix(strings.TrimPrefix(path, "/v1/messages/batches/"), "/cancel")
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":                batchID,
			"type":              "message_batch",
			"processing_status": "canceling",
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.anthropic.com")
	}
}

func (s *StubSuite) handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error", "message": "bad json"}})
		return
	}
	model := body.Model
	if model == "" {
		model = "claude-opus-5-5"
	}

	if body.Stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		emit := func(eventName string, payload any) {
			b, _ := json.Marshal(payload)
			_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		emit("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_sandbox_stream_1", "type": "message", "role": "assistant", "model": model, "content": []any{},
				"stop_reason": nil, "stop_sequence": nil,
				"usage": map[string]any{
					"input_tokens":                50,
					"output_tokens":               1,
					"cache_creation_input_tokens": 15,
					"cache_read_input_tokens":     35,
					"cache_creation": map[string]any{
						"ephemeral_5m_input_tokens": 10,
						"ephemeral_1h_input_tokens": 5,
					},
				},
			},
		})
		emit("content_block_start", map[string]any{
			"type": "content_block_start", "index": 0,
			"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
		})
		emit("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "thinking_delta", "thinking": "anthropic stream thinking"},
		})
		emit("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "signature_delta", "signature": "sig_stream_anth_1"},
		})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})

		emit("content_block_start", map[string]any{
			"type": "content_block_start", "index": 1,
			"content_block": map[string]any{"type": "redacted_thinking", "data": "redacted_stream_xyz"},
		})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})

		emit("content_block_start", map[string]any{
			"type": "content_block_start", "index": 2,
			"content_block": map[string]any{"type": "text", "text": ""},
		})
		emit("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 2,
			"delta": map[string]any{"type": "text_delta", "text": "anthropic-stream-ok"},
		})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 2})

		emit("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": 22},
		})
		emit("message_stop", map[string]any{"type": "message_stop"})
		return
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":            "msg_sandbox_sync_1",
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"content": []map[string]any{
			{"type": "thinking", "thinking": "anthropic sync thinking", "signature": "sig_sync_anth_1"},
			{"type": "redacted_thinking", "data": "redacted_sync_xyz"},
			{"type": "text", "text": "anthropic-sync-ok"},
		},
		"usage": map[string]any{
			"input_tokens":                50,
			"output_tokens":               20,
			"cache_creation_input_tokens": 15,
			"cache_read_input_tokens":     35,
			"cache_creation": map[string]any{
				"ephemeral_5m_input_tokens": 10,
				"ephemeral_1h_input_tokens": 5,
			},
		},
	})
}

// -----------------------------------------------------------------------------
// 3. generativelanguage.googleapis.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleGemini(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.proxy.RecordUnexpected(w, r, "generativelanguage.googleapis.com")
		return
	}
	var rest string
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1beta/models/"):
		rest = strings.TrimPrefix(r.URL.Path, "/v1beta/models/")
	case strings.HasPrefix(r.URL.Path, "/v1/models/"):
		rest = strings.TrimPrefix(r.URL.Path, "/v1/models/")
	default:
		s.proxy.RecordUnexpected(w, r, "generativelanguage.googleapis.com")
		return
	}
	model, action, ok := strings.Cut(rest, ":")
	if !ok {
		s.proxy.RecordUnexpected(w, r, "generativelanguage.googleapis.com")
		return
	}

	switch action {
	case "generateContent":
		var body struct {
			GenerationConfig struct {
				ResponseModalities []string `json:"responseModalities"`
			} `json:"generationConfig"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, mod := range body.GenerationConfig.ResponseModalities {
			if strings.EqualFold(mod, "IMAGE") {
				writeStubJSON(w, http.StatusOK, map[string]any{
					"candidates": []map[string]any{
						{
							"index": 0,
							"content": map[string]any{
								"role": "model",
								"parts": []map[string]any{
									{"inlineData": map[string]any{"mimeType": "image/png", "data": minimalPNGBase64}},
								},
							},
							"finishReason": "STOP",
						},
					},
					"usageMetadata": map[string]any{"promptTokenCount": 5, "candidatesTokenCount": 1, "totalTokenCount": 6},
				})
				return
			}
		}

		sigB64 := base64.StdEncoding.EncodeToString([]byte("gemini-thought-sig-sync"))
		writeStubJSON(w, http.StatusOK, map[string]any{
			"candidates": []map[string]any{
				{
					"index": 0,
					"content": map[string]any{
						"role": "model",
						"parts": []map[string]any{
							{"thought": true, "text": "gemini reasoning trace", "thoughtSignature": sigB64},
							{"text": "gemini-sync-ok:" + model},
						},
					},
					"finishReason": "STOP",
				},
			},
			"usageMetadata": map[string]any{
				"promptTokenCount":     14,
				"candidatesTokenCount": 9,
				"thoughtsTokenCount":   5,
				"totalTokenCount":      28,
			},
		})

	case "streamGenerateContent":
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		sigB64 := base64.StdEncoding.EncodeToString([]byte("gemini-thought-sig-stream"))
		c1, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{
					"index": 0,
					"content": map[string]any{
						"role":  "model",
						"parts": []map[string]any{{"thought": true, "text": "gemini stream thought", "thoughtSignature": sigB64}},
					},
				},
			},
		})
		c2, _ := json.Marshal(map[string]any{
			"candidates": []map[string]any{
				{
					"index":        0,
					"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": "gemini-stream-ok"}}},
					"finishReason": "STOP",
				},
			},
			"usageMetadata": map[string]any{"promptTokenCount": 10, "candidatesTokenCount": 6, "totalTokenCount": 16},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", c1, c2)
		if flusher != nil {
			flusher.Flush()
		}

	case "embedContent":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"embedding": map[string]any{"values": []float64{0.1, 0.2, 0.3, 0.4}},
		})

	case "batchEmbedContents":
		var body struct {
			Requests []json.RawMessage `json:"requests"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		n := len(body.Requests)
		if n == 0 {
			n = 1
		}
		embs := make([]map[string]any, n)
		for i := range n {
			embs[i] = map[string]any{"values": []float64{0.1 + float64(i)*0.1, 0.2, 0.3, 0.4}}
		}
		writeStubJSON(w, http.StatusOK, map[string]any{
			"embeddings": embs,
		})

	case "predict":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"predictions": []map[string]any{
				{"bytesBase64Encoded": minimalPNGBase64, "mimeType": "image/png"},
			},
		})

	default:
		s.proxy.RecordUnexpected(w, r, "generativelanguage.googleapis.com")
	}
}

// -----------------------------------------------------------------------------
// 4. openrouter.ai
// -----------------------------------------------------------------------------

func (s *StubSuite) handleOpenRouter(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/chat/completions":
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "gen-openrouter-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "openrouter-ok:" + body.Model}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 8, "completion_tokens": 6, "total_tokens": 14},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/embeddings":
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"model":  body.Model,
			"data":   []map[string]any{{"object": "embedding", "index": 0, "embedding": []float64{0.5, 0.25}}},
			"usage":  map[string]any{"prompt_tokens": 3, "total_tokens": 3},
		})
	default:
		s.proxy.RecordUnexpected(w, r, "openrouter.ai")
	}
}

// -----------------------------------------------------------------------------
// 5. api.cohere.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleCohere(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v2/chat":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":            "cohere-chat-sandbox-1",
			"finish_reason": "COMPLETE",
			"message": map[string]any{
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": "cohere-v2-ok"}},
			},
			"usage": map[string]any{
				"billed_units": map[string]int{"input_tokens": 10, "output_tokens": 5},
				"tokens":       map[string]int{"input_tokens": 10, "output_tokens": 5},
			},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v2/rerank":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id": "cohere-rerank-sandbox-1",
			"results": []map[string]any{
				{"index": 1, "relevance_score": 0.96},
				{"index": 0, "relevance_score": 0.41},
			},
			"meta": map[string]any{
				"billed_units": map[string]int{"search_units": 1},
			},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v2/embed":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":         "cohere-embed-sandbox-1",
			"embeddings": map[string]any{"float": [][]float64{{0.11, 0.22, 0.33}}},
			"meta": map[string]any{
				"billed_units": map[string]int{"input_tokens": 4},
				"tokens":       map[string]int{"input_tokens": 4},
			},
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.cohere.com")
	}
}

// -----------------------------------------------------------------------------
// 6. api.groq.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleGroq(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/openai/v1/chat/completions":
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-groq-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role":      "assistant",
						"reasoning": "groq chain of thought",
						"content":   "groq-ok",
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 9, "completion_tokens": 7, "total_tokens": 16},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/openai/v1/audio/speech":
		w.Header().Set("Content-Type", "audio/wav")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("RIFF\x24\x00\x00\x00WAVEfmt groq-orpheus-tts"))
	default:
		s.proxy.RecordUnexpected(w, r, "api.groq.com")
	}
}

// -----------------------------------------------------------------------------
// 7. api.mistral.ai
// -----------------------------------------------------------------------------

func (s *StubSuite) handleMistral(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"message": "bad json"})
			return
		}
		if _, hasForbidden := body["max_completion_tokens"]; hasForbidden {
			writeStubJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"detail": "max_completion_tokens is forbidden on Mistral API",
			})
			return
		}
		if msgs, ok := body["messages"].([]any); ok {
			for _, rawMsg := range msgs {
				msg, ok := rawMsg.(map[string]any)
				if !ok {
					continue
				}
				if tcID, ok := msg["tool_call_id"].(string); ok && tcID != "" && !isAlphaNum9(tcID) {
					writeStubJSON(w, http.StatusUnprocessableEntity, map[string]any{
						"detail": fmt.Sprintf("invalid Mistral tool_call_id %q: must be 9 alphanumeric chars", tcID),
					})
					return
				}
				if tcs, ok := msg["tool_calls"].([]any); ok {
					for _, rawTC := range tcs {
						if tc, ok := rawTC.(map[string]any); ok {
							if id, ok := tc["id"].(string); ok && id != "" && !isAlphaNum9(id) {
								writeStubJSON(w, http.StatusUnprocessableEntity, map[string]any{
									"detail": fmt.Sprintf("invalid Mistral tool_call id %q: must be 9 alphanumeric chars", id),
								})
								return
							}
						}
					}
				}
			}
		}

		model, _ := body["model"].(string)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "cmpl-mistral-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{
				{
					"index": 0,
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{
							{
								"type": "thinking",
								"thinking": []map[string]any{
									{"type": "text", "text": "magistral reasoning step"},
								},
							},
							{"type": "text", "text": "mistral-magistral-ok"},
						},
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 8, "total_tokens": 19},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/v1/moderations":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":    "mod-mistral-sandbox-1",
			"model": "mistral-moderation-latest",
			"results": []map[string]any{
				{
					"categories":      map[string]bool{"sexual": false, "hate_and_discrimination": true},
					"category_scores": map[string]float64{"sexual": 0.01, "hate_and_discrimination": 0.87},
				},
			},
		})

	default:
		s.proxy.RecordUnexpected(w, r, "api.mistral.ai")
	}
}

// -----------------------------------------------------------------------------
// 8. api.x.ai
// -----------------------------------------------------------------------------

func (s *StubSuite) handleXAI(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": "bad json"})
			return
		}
		if _, hasPP := body["presence_penalty"]; hasPP {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": "presence_penalty is not supported by xAI"})
			return
		}
		if _, hasFP := body["frequency_penalty"]; hasFP {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": "frequency_penalty is not supported by xAI"})
			return
		}
		model, _ := body["model"].(string)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-xai-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "xai-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 4, "total_tokens": 11},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/images/generations":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"created": time.Now().Unix(),
			"data":    []map[string]any{{"b64_json": minimalPNGBase64}},
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.x.ai")
	}
}

// -----------------------------------------------------------------------------
// 9. router.huggingface.co
// -----------------------------------------------------------------------------

func (s *StubSuite) handleHuggingFace(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-hf-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "huggingface-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/embeddings":
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"model":  body.Model,
			"data":   []map[string]any{{"object": "embedding", "index": 0, "embedding": []float64{0.3, 0.6, 0.9}}},
			"usage":  map[string]any{"prompt_tokens": 3, "total_tokens": 3},
		})
	default:
		s.proxy.RecordUnexpected(w, r, "router.huggingface.co")
	}
}

// -----------------------------------------------------------------------------
// 10. api.bfl.ai + api.us1.bfl.ai
// -----------------------------------------------------------------------------

func (s *StubSuite) handleBFLMain(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/flux-") {
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":          "job-1",
			"polling_url": "https://api.us1.bfl.ai/v1/get_result?id=job-1",
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "api.bfl.ai")
}

func (s *StubSuite) handleBFLRegional(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/get_result":
		jobID := r.URL.Query().Get("id")
		s.mu.Lock()
		s.bflPollCounts[jobID]++
		pollNum := s.bflPollCounts[jobID]
		s.mu.Unlock()

		if pollNum == 1 {
			writeStubJSON(w, http.StatusOK, map[string]any{
				"id":     jobID,
				"status": "Generating",
			})
			return
		}
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":     jobID,
			"status": "Ready",
			"result": map[string]any{
				"sample": "https://api.us1.bfl.ai/sample.png",
			},
		})
	case r.Method == http.MethodGet && r.URL.Path == "/sample.png":
		if strings.TrimSpace(r.Header.Get("x-key")) != "" {
			s.mu.Lock()
			s.bflSampleHadXKey = true
			s.mu.Unlock()
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(minimalPNGBytes)
	default:
		s.proxy.RecordUnexpected(w, r, "api.us1.bfl.ai")
	}
}

// -----------------------------------------------------------------------------
// 11. api.elevenlabs.io & api.deepgram.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleElevenLabs(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/text-to-speech/"):
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ID3\x03\x00elevenlabs-tts-audio"))
	case r.Method == http.MethodPost && r.URL.Path == "/v1/speech-to-text":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"text": "elevenlabs scribe transcript",
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.elevenlabs.io")
	}
}

func (s *StubSuite) handleDeepgram(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v1/listen":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"results": map[string]any{
				"channels": []map[string]any{
					{
						"alternatives": []map[string]any{
							{"transcript": "deepgram nova3 transcript"},
						},
					},
				},
			},
		})
	case r.Method == http.MethodPost && r.URL.Path == "/v1/speak":
		w.Header().Set("Content-Type", "audio/mpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ID3\x03\x00deepgram-aura2-audio"))
	default:
		s.proxy.RecordUnexpected(w, r, "api.deepgram.com")
	}
}

// -----------------------------------------------------------------------------
// 12. iam.cloud.ibm.com & us-south.ml.cloud.ibm.com
// -----------------------------------------------------------------------------

func (s *StubSuite) handleIBMCloudIAM(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/identity/token" {
		n := s.watsonxIAMCount.Add(1)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"access_token": "ibm-iam-token-" + strconv.FormatInt(n, 10),
			"expires_in":   3600,
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "iam.cloud.ibm.com")
}

func (s *StubSuite) handleWatsonx(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/ml/v1/text/chat" {
		authHdr := r.Header.Get("Authorization")
		if authHdr == "Bearer ibm-iam-token-1" {
			s.watsonxAuthRetryCount.Add(1)
			writeStubJSON(w, http.StatusUnauthorized, map[string]any{
				"errors": []map[string]any{
					{"code": "authentication_token_expired", "message": "IAM token expired"},
				},
			})
			return
		}
		var body struct {
			ModelID string `json:"model_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":       "chatcmpl-watsonx-sandbox-1",
			"object":   "chat.completion",
			"created":  time.Now().Unix(),
			"model_id": body.ModelID,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "watsonx-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 8, "completion_tokens": 5, "total_tokens": 13},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "us-south.ml.cloud.ibm.com")
}

// -----------------------------------------------------------------------------
// 13. api.deepseek.com (compat preset)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleDeepSeek(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-deepseek-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "deepseek-compat-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 5, "total_tokens": 12},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "api.deepseek.com")
}

// -----------------------------------------------------------------------------
// 14. sandbox-res.openai.azure.com (Azure OpenAI v1 + Entra ID Bearer auth)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleAzureOpenAI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/openai/v1/chat/completions" {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || r.Header.Get("api-key") != "" {
			writeStubJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"message": "Entra ID Bearer auth expected without api-key"},
			})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-azure-v1-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "azure-v1-entra-ok"}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 9, "completion_tokens": 5, "total_tokens": 14},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "sandbox-res.openai.azure.com")
}

// -----------------------------------------------------------------------------
// 15. Local Streamable-HTTP MCP Server (127.0.0.1:0)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleLocalMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		sid := r.Header.Get("Mcp-Session-Id")
		s.mu.Lock()
		s.mcpDeletedSessions = append(s.mcpDeletedSessions, sid)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json-rpc"})
		return
	}

	w.Header().Set("MCP-Protocol-Version", "2025-11-25")

	switch rpc.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "mcp-upstream-sess-1")
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"protocolVersion": "2025-11-25",
				"capabilities": map[string]any{
					"tools":     map[string]any{},
					"resources": map[string]any{},
					"prompts":   map[string]any{},
				},
				"serverInfo": map[string]any{"name": "sandbox-mcp", "version": "1.0.0"},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"tools": []map[string]any{
					{
						"name":        "echo_tool",
						"title":       "Echo Tool",
						"description": "Echoes a message back",
						"inputSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"text": map[string]any{"type": "string"},
							},
						},
					},
				},
			},
		})
	case "tools/call":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		_ = json.Unmarshal(rpc.Params, &params)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": "mcp-echo:" + params.Arguments["text"]},
				},
			},
		})
	case "resources/list":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"resources": []map[string]any{
					{"uri": "file:///sandbox/readme.txt", "name": "readme", "mimeType": "text/plain"},
				},
			},
		})
	case "resources/read":
		var params struct {
			URI string `json:"uri"`
		}
		_ = json.Unmarshal(rpc.Params, &params)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"contents": []map[string]any{
					{"uri": params.URI, "mimeType": "text/plain", "text": "sandbox mcp readme body"},
				},
			},
		})
	case "prompts/list":
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"prompts": []map[string]any{
					{
						"name":        "summarize",
						"description": "Summarize a topic",
						"arguments":   []map[string]any{{"name": "topic", "required": true}},
					},
				},
			},
		})
	case "prompts/get":
		var params struct {
			Name      string            `json:"name"`
			Arguments map[string]string `json:"arguments"`
		}
		_ = json.Unmarshal(rpc.Params, &params)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"result": map[string]any{
				"description": "Summary prompt",
				"messages": []map[string]any{
					{
						"role":    "user",
						"content": map[string]any{"type": "text", "text": "Summarize: " + params.Arguments["topic"]},
					},
				},
			},
		})
	default:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"jsonrpc": "2.0",
			"id":      rpc.ID,
			"error":   map[string]any{"code": -32601, "message": "method not found: " + rpc.Method},
		})
	}
}

// -----------------------------------------------------------------------------
// 16. OpenAI Batches API (/v1/batches*)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleOpenAIBatches(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/batches")
	now := time.Now().Unix()

	if rest == "" {
		switch r.Method {
		case http.MethodPost:
			var body struct {
				InputFileID      string `json:"input_file_id"`
				Endpoint         string `json:"endpoint"`
				CompletionWindow string `json:"completion_window"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			batchID := "batch_sandbox_1"
			s.mu.Lock()
			s.batchStatus[batchID] = "in_progress"
			s.mu.Unlock()
			writeStubJSON(w, http.StatusOK, map[string]any{
				"id":                batchID,
				"object":            "batch",
				"endpoint":          body.Endpoint,
				"input_file_id":     body.InputFileID,
				"completion_window": body.CompletionWindow,
				"status":            "in_progress",
				"created_at":        now,
			})
			return
		case http.MethodGet:
			s.mu.Lock()
			st := s.batchStatus["batch_sandbox_1"]
			if st == "" {
				st = "in_progress"
			}
			s.mu.Unlock()
			writeStubJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []map[string]any{
					{
						"id":                "batch_sandbox_1",
						"object":            "batch",
						"endpoint":          "/v1/chat/completions",
						"input_file_id":     "file-upstream-ft-1",
						"completion_window": "24h",
						"status":            st,
						"created_at":        now,
					},
				},
				"first_id": "batch_sandbox_1",
				"last_id":  "batch_sandbox_1",
				"has_more": false,
			})
			return
		}
	}

	parts := strings.Split(strings.TrimPrefix(rest, "/"), "/")
	batchID := parts[0]
	action := ""
	if len(parts) == 2 {
		action = parts[1]
	}

	s.mu.Lock()
	st := s.batchStatus[batchID]
	if st == "" {
		st = "in_progress"
	}
	s.mu.Unlock()

	switch {
	case action == "" && r.Method == http.MethodGet:
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":                batchID,
			"object":            "batch",
			"endpoint":          "/v1/chat/completions",
			"input_file_id":     "file-upstream-ft-1",
			"completion_window": "24h",
			"status":            st,
			"created_at":        now,
		})
	case action == "cancel" && r.Method == http.MethodPost:
		s.mu.Lock()
		s.batchStatus[batchID] = "cancelling"
		s.mu.Unlock()
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":                batchID,
			"object":            "batch",
			"endpoint":          "/v1/chat/completions",
			"input_file_id":     "file-upstream-ft-1",
			"completion_window": "24h",
			"status":            "cancelling",
			"created_at":        now,
		})
	default:
		s.proxy.RecordUnexpected(w, r, "api.openai.com")
	}
}

// -----------------------------------------------------------------------------
// 17. GCP OAuth2 (oauth2.googleapis.com) & Vertex AI (*.aiplatform.googleapis.com)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleGCPOAuth2(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/token" {
		s.gcpOAuthTokenCount.Add(1)
		// #nosec G101 -- synthetic OAuth2 token returned by local air-gapped MITM test stub
		writeStubJSON(w, http.StatusOK, map[string]any{
			"access_token": "sandbox-gcp-token",
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "oauth2.googleapis.com")
}

func (s *StubSuite) vertexAIHandler(host string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sandbox-gcp-token" {
			writeStubJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{
					"code":    401,
					"message": "expected Authorization: Bearer sandbox-gcp-token",
					"status":  "UNAUTHENTICATED",
				},
			})
			return
		}

		path := r.URL.Path

		// Model Garden MaaS OpenAI-compatible endpoints (/v1/... or /v1beta1/.../endpoints/openapi/...)
		if strings.Contains(path, "/endpoints/openapi/") {
			switch {
			case r.Method == http.MethodPost && strings.HasSuffix(path, "/endpoints/openapi/chat/completions"):
				s.handleModelGardenChat(w, r)
				return
			case r.Method == http.MethodPost && strings.HasSuffix(path, "/endpoints/openapi/embeddings"):
				var body struct {
					Model string `json:"model"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				writeStubJSON(w, http.StatusOK, map[string]any{
					"object": "list",
					"model":  body.Model,
					"data":   []map[string]any{{"object": "embedding", "index": 0, "embedding": []float64{0.2, 0.4, 0.6}}},
					"usage":  map[string]any{"prompt_tokens": 4, "total_tokens": 4},
				})
				return
			}
			s.proxy.RecordUnexpected(w, r, host)
			return
		}

		// Vertex AI Anthropic Claude (:rawPredict & :streamRawPredict)
		if idx := strings.Index(path, "/publishers/anthropic/models/"); idx >= 0 && r.Method == http.MethodPost {
			rest := path[idx+len("/publishers/anthropic/models/"):]
			model, action, ok := strings.Cut(rest, ":")
			if ok {
				switch action {
				case "rawPredict":
					s.handleVertexClaudeSync(w, model)
					return
				case "streamRawPredict":
					s.handleVertexClaudeStream(w, model)
					return
				}
			}
			s.proxy.RecordUnexpected(w, r, host)
			return
		}

		// Vertex AI Gemini (:generateContent & :streamGenerateContent)
		if idx := strings.Index(path, "/publishers/google/models/"); idx >= 0 && r.Method == http.MethodPost {
			rest := path[idx+len("/publishers/google/models/"):]
			model, action, ok := strings.Cut(rest, ":")
			if ok {
				switch action {
				case "generateContent":
					s.handleVertexGeminiSync(w, model)
					return
				case "streamGenerateContent":
					s.handleVertexGeminiStream(w, model)
					return
				}
			}
			s.proxy.RecordUnexpected(w, r, host)
			return
		}

		s.proxy.RecordUnexpected(w, r, host)
	})
}

func (s *StubSuite) handleVertexGeminiSync(w http.ResponseWriter, model string) {
	sigB64 := base64.StdEncoding.EncodeToString([]byte("vertex-gemini-sig"))
	writeStubJSON(w, http.StatusOK, map[string]any{
		"candidates": []map[string]any{
			{
				"index": 0,
				"content": map[string]any{
					"role": "model",
					"parts": []map[string]any{
						{"thought": true, "text": "vertex reasoning", "thoughtSignature": sigB64},
						{"text": "vertex-gemini-sync-ok:" + model},
					},
				},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{
			"promptTokenCount":     12,
			"candidatesTokenCount": 7,
			"thoughtsTokenCount":   3,
			"totalTokenCount":      22,
		},
	})
}

func (s *StubSuite) handleVertexGeminiStream(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	c1, _ := json.Marshal(map[string]any{
		"candidates": []map[string]any{
			{
				"index":   0,
				"content": map[string]any{"role": "model", "parts": []map[string]any{{"text": "vertex-gemini-stream-ok:" + model}}},
			},
		},
	})
	c2, _ := json.Marshal(map[string]any{
		"candidates": []map[string]any{
			{
				"index":        0,
				"content":      map[string]any{"role": "model", "parts": []map[string]any{{"text": ""}}},
				"finishReason": "STOP",
			},
		},
		"usageMetadata": map[string]any{"promptTokenCount": 9, "candidatesTokenCount": 5, "totalTokenCount": 14},
	})
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\n", c1, c2)
	if flusher != nil {
		flusher.Flush()
	}
}

func (s *StubSuite) handleVertexClaudeSync(w http.ResponseWriter, model string) {
	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":            "msg_vertex_claude_sync_1",
		"type":          "message",
		"role":          "assistant",
		"model":         model,
		"stop_reason":   "end_turn",
		"stop_sequence": nil,
		"content": []map[string]any{
			{"type": "text", "text": "vertex-claude-sync-ok:" + model},
		},
		"usage": map[string]any{
			"input_tokens":  18,
			"output_tokens": 9,
		},
	})
}

func (s *StubSuite) handleVertexClaudeStream(w http.ResponseWriter, model string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	emit := func(eventName string, payload any) {
		b, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", eventName, b)
		if flusher != nil {
			flusher.Flush()
		}
	}

	emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": "msg_vertex_claude_stream_1", "type": "message", "role": "assistant", "model": model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 16, "output_tokens": 1},
		},
	})
	emit("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
	emit("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": 0,
		"delta": map[string]any{"type": "text_delta", "text": "vertex-claude-stream-ok:" + model},
	})
	emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	emit("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": 11},
	})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

func (s *StubSuite) handleModelGardenChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model         string `json:"model"`
		Stream        bool   `json:"stream"`
		StreamOptions *struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeStubJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": "bad json"}})
		return
	}

	now := time.Now().Unix()
	if body.Stream {
		if body.StreamOptions == nil || !body.StreamOptions.IncludeUsage {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"message": "modelgarden streaming requires stream_options.include_usage=true"},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		c1, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-mg-stream-1", "object": "chat.completion.chunk", "created": now, "model": body.Model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": "modelgarden-stream-ok:" + body.Model}}},
		})
		c2, _ := json.Marshal(map[string]any{
			"id": "chatcmpl-mg-stream-1", "object": "chat.completion.chunk", "created": now, "model": body.Model,
			"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 6, "total_tokens": 16},
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", c1, c2)
		if flusher != nil {
			flusher.Flush()
		}
		return
	}

	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-mg-sync-1",
		"object":  "chat.completion",
		"created": now,
		"model":   body.Model,
		"choices": []map[string]any{
			{"index": 0, "message": map[string]any{"role": "assistant", "content": "modelgarden-ok:" + body.Model}, "finish_reason": "stop"},
		},
		"usage": map[string]any{"prompt_tokens": 9, "completion_tokens": 5, "total_tokens": 14},
	})
}

// -----------------------------------------------------------------------------
// 18. AWS Bedrock (bedrock-runtime.*.amazonaws.com)
// -----------------------------------------------------------------------------

func (s *StubSuite) bedrockHandler(host string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
			writeStubJSON(w, http.StatusForbidden, map[string]any{
				"message": "missing AWS SigV4 Authorization header",
			})
			return
		}
		if r.Method != http.MethodPost || !strings.HasPrefix(r.URL.Path, "/model/") {
			s.proxy.RecordUnexpected(w, r, host)
			return
		}

		rest := strings.TrimPrefix(r.URL.Path, "/model/")
		var (
			modelID  string
			isStream bool
		)
		switch {
		case strings.HasSuffix(rest, "/invoke-with-response-stream"):
			modelID = strings.TrimSuffix(rest, "/invoke-with-response-stream")
			isStream = true
		case strings.HasSuffix(rest, "/invoke"):
			modelID = strings.TrimSuffix(rest, "/invoke")
		default:
			s.proxy.RecordUnexpected(w, r, host)
			return
		}
		if unescaped, err := url.PathUnescape(modelID); err == nil {
			modelID = unescaped
		}

		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"message": "bad json"})
			return
		}

		if isStream {
			s.handleBedrockStream(w, modelID)
			return
		}

		switch {
		case strings.Contains(modelID, "anthropic.claude"):
			_, hasTools := body["tools"]
			promptJoined := extractAllStrings(body["messages"])
			if hasTools && strings.Contains(promptJoined, "use_tool") {
				writeStubJSON(w, http.StatusOK, map[string]any{
					"id":          "msg_bedrock_tool_1",
					"type":        "message",
					"role":        "assistant",
					"stop_reason": "tool_use",
					"content": []map[string]any{
						{
							"type":  "tool_use",
							"id":    "toolu_bedrock_1",
							"name":  "get_weather",
							"input": map[string]any{"city": "Seoul"},
						},
					},
					"usage": map[string]any{"input_tokens": 14, "output_tokens": 9},
				})
				return
			}
			writeStubJSON(w, http.StatusOK, map[string]any{
				"id":          "msg_bedrock_sync_1",
				"type":        "message",
				"role":        "assistant",
				"stop_reason": "end_turn",
				"content": []map[string]any{
					{"type": "text", "text": "bedrock-claude-ok:" + modelID},
				},
				"usage": map[string]any{"input_tokens": 12, "output_tokens": 7},
			})

		case strings.Contains(modelID, "meta.llama"):
			promptStr, _ := body["prompt"].(string)
			if !strings.Contains(promptStr, "<|begin_of_text|>") || !strings.Contains(promptStr, "<|start_header_id|>user<|end_header_id|>") {
				writeStubJSON(w, http.StatusBadRequest, map[string]any{
					"message": "expected Llama 3 special-token prompt format",
				})
				return
			}
			writeStubJSON(w, http.StatusOK, map[string]any{
				"generation":             "bedrock-llama-ok:" + modelID,
				"prompt_token_count":     11,
				"generation_token_count": 6,
				"stop_reason":            "stop",
			})

		case strings.Contains(modelID, "titan-embed"):
			writeStubJSON(w, http.StatusOK, map[string]any{
				"embedding":           []float64{0.1, 0.2, 0.3, 0.4},
				"inputTextTokenCount": 5,
			})

		case strings.Contains(modelID, "cohere.embed"):
			writeStubJSON(w, http.StatusOK, map[string]any{
				"embeddings": map[string]any{
					"float": [][]float64{{0.25, 0.5, 0.75}},
				},
			})

		case strings.Contains(modelID, "nova-canvas"):
			taskType, _ := body["taskType"].(string)
			if taskType != "TEXT_IMAGE" {
				writeStubJSON(w, http.StatusBadRequest, map[string]any{"message": "expected TEXT_IMAGE taskType"})
				return
			}
			writeStubJSON(w, http.StatusOK, map[string]any{
				"images": []string{minimalPNGBase64},
			})

		default:
			s.proxy.RecordUnexpected(w, r, host)
		}
	})
}

func (s *StubSuite) handleBedrockStream(w http.ResponseWriter, modelID string) {
	w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)

	events := []map[string]any{
		{
			"type": "message_start",
			"message": map[string]any{
				"id": "msg_br_stream_1", "type": "message", "role": "assistant", "content": []any{},
				"usage": map[string]any{"input_tokens": 11},
			},
		},
		{
			"type":          "content_block_start",
			"index":         0,
			"content_block": map[string]any{"type": "text", "text": ""},
		},
		{
			"type":  "content_block_delta",
			"index": 0,
			"delta": map[string]any{"type": "text_delta", "text": "bedrock-claude-stream-ok:" + modelID},
		},
		{"type": "content_block_stop", "index": 0},
		{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": "end_turn"},
			"usage": map[string]any{"output_tokens": 8},
		},
		{"type": "message_stop"},
	}

	for _, ev := range events {
		raw, _ := json.Marshal(ev)
		frame := encodeBedrockEventStreamFrame(raw)
		_, _ = w.Write(frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// encodeBedrockEventStreamFrame encodes a single AWS EventStream binary frame
// carrying a Bedrock PayloadPart JSON envelope ({"bytes":"<base64>"}).
func encodeBedrockEventStreamFrame(chunkJSON []byte) []byte {
	payload, _ := json.Marshal(map[string]string{
		"bytes": base64.StdEncoding.EncodeToString(chunkJSON),
	})

	var hdrBuf bytes.Buffer
	writeStrHeader := func(name, val string) {
		// #nosec G115 -- static short AWS header names are always < 32 bytes
		hdrBuf.WriteByte(byte(len(name)))
		hdrBuf.WriteString(name)
		hdrBuf.WriteByte(7) // AWS EventStream string value type
		var valLen [2]byte
		// #nosec G115 -- static short AWS header values are always < 64 bytes
		binary.BigEndian.PutUint16(valLen[:], uint16(len(val)))
		hdrBuf.Write(valLen[:])
		hdrBuf.WriteString(val)
	}
	writeStrHeader(":message-type", "event")
	writeStrHeader(":event-type", "chunk")
	writeStrHeader(":content-type", "application/json")

	headers := hdrBuf.Bytes()
	totalLen := 12 + len(headers) + len(payload) + 4

	frame := make([]byte, 0, totalLen)
	var prelude [8]byte
	// #nosec G115 -- test stub EventStream frames are small (< 4 KiB)
	binary.BigEndian.PutUint32(prelude[0:4], uint32(totalLen))
	// #nosec G115 -- test stub EventStream header length is < 128 bytes
	binary.BigEndian.PutUint32(prelude[4:8], uint32(len(headers)))

	var preludeCRC [4]byte
	binary.BigEndian.PutUint32(preludeCRC[:], crc32.ChecksumIEEE(prelude[:]))

	frame = append(frame, prelude[:]...)
	frame = append(frame, preludeCRC[:]...)
	frame = append(frame, headers...)
	frame = append(frame, payload...)

	var msgCRC [4]byte
	binary.BigEndian.PutUint32(msgCRC[:], crc32.ChecksumIEEE(frame))
	frame = append(frame, msgCRC[:]...)
	return frame
}

// -----------------------------------------------------------------------------
// 19. Special Compat Presets (api.writer.com, llm-gateway.assemblyai.com, api.voyageai.com)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleWriter(w http.ResponseWriter, r *http.Request) {
	// Writer preset MUST POST to /v1/chat (NOT /v1/chat/completions).
	if r.Method == http.MethodPost && r.URL.Path == "/v1/chat" {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-writer-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "writer-chat-path-ok:" + body.Model}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 4, "total_tokens": 11},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "api.writer.com")
}

func (s *StubSuite) handleAssemblyAI(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if authHdr == "" || strings.HasPrefix(strings.ToLower(authHdr), "bearer ") {
			writeStubJSON(w, http.StatusUnauthorized, map[string]any{
				"error": map[string]any{"message": "AssemblyAI requires raw Authorization header without Bearer prefix"},
			})
			return
		}
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl-assemblyai-sandbox-1",
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{
				{"index": 0, "message": map[string]any{"role": "assistant", "content": "assemblyai-raw-auth-ok:" + body.Model}, "finish_reason": "stop"},
			},
			"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "llm-gateway.assemblyai.com")
}

func (s *StubSuite) handleVoyage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/v1/rerank" {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"detail": "bad json"})
			return
		}
		if _, hasTopN := body["top_n"]; hasTopN {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"detail": "Voyage AI expects top_k, not top_n"})
			return
		}
		if _, hasTopK := body["top_k"]; !hasTopK {
			writeStubJSON(w, http.StatusBadRequest, map[string]any{"detail": "Voyage AI requires top_k"})
			return
		}
		model, _ := body["model"].(string)
		writeStubJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"model":  model,
			"data": []map[string]any{
				{"index": 1, "relevance_score": 0.95},
				{"index": 0, "relevance_score": 0.42},
			},
			"usage": map[string]any{"prompt_tokens": 8, "total_tokens": 8},
		})
		return
	}
	s.proxy.RecordUnexpected(w, r, "api.voyageai.com")
}

// -----------------------------------------------------------------------------
// 20. Deterministic Speculative Hedging Stubs (hedge-slow / hedge-fast)
// -----------------------------------------------------------------------------

func (s *StubSuite) handleHedgeSlow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		s.proxy.RecordUnexpected(w, r, "hedge-slow.sandbox.test")
		return
	}
	s.hedgeSlowCalls.Add(1)
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		return
	case <-timer.C:
	}
	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-hedge-slow-1",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   "gpt-hedge-test",
		"choices": []map[string]any{
			{"index": 0, "message": map[string]any{"role": "assistant", "content": "hedge-slow-ok"}, "finish_reason": "stop"},
		},
		"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
	})
}

func (s *StubSuite) handleHedgeFast(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
		s.proxy.RecordUnexpected(w, r, "hedge-fast.sandbox.test")
		return
	}
	s.hedgeFastCalls.Add(1)
	timer := time.NewTimer(5 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-r.Context().Done():
		return
	case <-timer.C:
	}
	writeStubJSON(w, http.StatusOK, map[string]any{
		"id":      "chatcmpl-hedge-fast-1",
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   "gpt-hedge-test",
		"choices": []map[string]any{
			{"index": 0, "message": map[string]any{"role": "assistant", "content": "hedge-fast-ok"}, "finish_reason": "stop"},
		},
		"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
	})
}

// -----------------------------------------------------------------------------
// 21. Local Mock Ollama Server (for --detect-local)
// -----------------------------------------------------------------------------

func newMockOllamaServer(t testing.TB) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/tags":
			writeStubJSON(w, http.StatusOK, map[string]any{
				"models": []map[string]any{
					{"name": "llama4-local:8b"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			writeStubJSON(w, http.StatusOK, map[string]any{
				"id":      "chatcmpl-ollama-local-1",
				"object":  "chat.completion",
				"created": time.Now().Unix(),
				"model":   body.Model,
				"choices": []map[string]any{
					{"index": 0, "message": map[string]any{"role": "assistant", "content": "ollama-local-ok:" + body.Model}, "finish_reason": "stop"},
				},
				"usage": map[string]any{"prompt_tokens": 6, "completion_tokens": 4, "total_tokens": 10},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// -----------------------------------------------------------------------------
// Helpers
// -----------------------------------------------------------------------------

func writeStubJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func isAlphaNum9(s string) bool {
	if len(s) != 9 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
			return false
		}
	}
	return true
}

func encodeFloat32Base64(vec []float32) string {
	buf := make([]byte, len(vec)*4)
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func extractAllStrings(v any) string {
	var sb strings.Builder
	var walk func(any)
	walk = func(x any) {
		switch val := x.(type) {
		case string:
			sb.WriteString(val)
			sb.WriteByte(' ')
		case []any:
			for _, elem := range val {
				walk(elem)
			}
		case map[string]any:
			for _, elem := range val {
				walk(elem)
			}
		}
	}
	walk(v)
	return sb.String()
}
