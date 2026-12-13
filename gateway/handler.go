package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/cors"
	"github.com/valkey-io/valkey-go"

	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/server"
	"github.com/yanolja/ogem/state"
)

const (
	defaultReadHeaderTimeout = 10 * time.Second
	defaultIdleTimeout       = 120 * time.Second
	defaultMaxHeaderBytes    = 1 << 20 // 1 MiB
	defaultMemoryCacheBytes  = 2 * 1024 * 1024 * 1024
)

func writeMethodNotAllowed(w http.ResponseWriter) {
	protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
}

func writeNotFound(w http.ResponseWriter) {
	protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "not_found", "Not found")
}

func writeAnthropicMethodNotAllowed(w http.ResponseWriter) {
	protocol.WriteAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
}

func writeAnthropicNotFound(w http.ResponseWriter) {
	protocol.WriteAnthropicError(w, http.StatusNotFound, "not_found_error", "Not found")
}

// BuildHTTPHandler constructs the canonical ogem HTTP handler separating
// data-plane routes (explicitly configured CORS only and /api/v1/* OpenRouter
// drop-in aliasing), control-plane routes (/admin/*, /v1/keys*, /v1/routing/*,
// optional /tenants* and /cache/* -- master-key guarded, never CORS), and
// operational probes (/healthz, /readyz, /health, /metrics).
//
// Standard production middleware (RequestID, AppAttribution, SecurityHeaders,
// Recovery) is applied via proxy.WrapHTTPHandler, followed by optional OTel
// HTTP tracing when cfg.EnableOTelTracing is true.
//
// Any non-nil user middlewares are wrapped outside the standard stack in
// registration order: middlewares[0] is outermost (runs first on inbound
// requests and last on outbound responses).
func BuildHTTPHandler(proxy *server.ModelProxy, cfg *config.Config, middlewares ...func(http.Handler) http.Handler) http.Handler {
	if proxy == nil {
		var unavailable http.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "service_unavailable", "Gateway proxy is not initialized")
		})
		return applyUserMiddlewares(unavailable, middlewares)
	}

	apiMux := http.NewServeMux()
	registeredAPIPatterns := make(map[string]struct{}, 64)
	registerAPI := func(pattern string, handler http.HandlerFunc) {
		registeredAPIPatterns[pattern] = struct{}{}
		apiMux.HandleFunc(pattern, handler)
	}

	// Model & provider discovery and caller key self-inspection (tenant-filtered;
	// read-only discovery endpoints optionally allow anonymous GET when cfg.PublicCatalog is enabled).
	registerAPI("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("anthropic-version")) != "" {
			proxy.HandleAnthropicAuthentication(proxy.HandleListModels)(w, r)
			return
		}
		proxy.HandlePublicCatalogAuthentication(proxy.HandleListModels)(w, r)
	})
	registerAPI("/v1/models/count", proxy.HandlePublicCatalogAuthentication(proxy.HandleModelsCount))
	registerAPI("/v1/models/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/models/")
		if strings.HasSuffix(rest, "/endpoints") {
			if r.Method == http.MethodGet {
				proxy.HandlePublicCatalogAuthentication(proxy.HandleModelEndpoints)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
			return
		}
		if r.Method == http.MethodPost && strings.Contains(rest, ":") {
			proxy.HandleGeminiAuthentication(proxy.HandleGeminiModelAction)(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if strings.TrimSpace(r.Header.Get("anthropic-version")) != "" {
				proxy.HandleAnthropicAuthentication(proxy.HandleGetModel)(w, r)
				return
			}
			proxy.HandlePublicCatalogAuthentication(proxy.HandleGetModel)(w, r)
		case http.MethodDelete:
			proxy.HandleAuthentication(proxy.HandleDeleteModel)(w, r)
		default:
			if strings.TrimSpace(r.Header.Get("anthropic-version")) != "" {
				writeAnthropicMethodNotAllowed(w)
				return
			}
			writeMethodNotAllowed(w)
		}
	})
	registerAPI("/v1/endpoints/zdr", proxy.HandlePublicCatalogAuthentication(proxy.HandleZDREndpoints))
	registerAPI("/v1/embeddings/models", proxy.HandlePublicCatalogAuthentication(proxy.HandleEmbeddingModels))
	registerAPI("/v1/providers", proxy.HandlePublicCatalogAuthentication(proxy.HandleListProviders))
	registerAPI("/v1/key", proxy.HandleAuthentication(proxy.HandleAuthKeyInfo))
	registerAPI("/v1/auth/key", proxy.HandleAuthentication(proxy.HandleAuthKeyInfo))
	registerAPI("/v1/credits", proxy.HandleAuthentication(proxy.HandleGetCredits))
	registerAPI("/v1/generation", proxy.HandleAuthentication(proxy.HandleGetGeneration))
	registerAPI("/v1/activity", proxy.HandleAuthentication(proxy.HandleGetActivity))
	registerAPI("/v1/gateway/health", proxy.HandlePublicCatalogAuthentication(proxy.HandleGatewayHealth))

	// Core inference & protocol-translation endpoints
	registerAPI("/v1/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	registerAPI("/v1/completions", proxy.HandleAuthentication(proxy.HandleCompletions))
	responsesEndpointHandler := func(w http.ResponseWriter, r *http.Request) {
		if protocol.IsWebSocketUpgrade(r) {
			proxy.HandleRealtimeAuthentication(proxy.HandleResponsesWS)(w, r)
			return
		}
		proxy.HandleAuthentication(proxy.HandleResponses)(w, r)
	}
	registerAPI("/v1/responses", responsesEndpointHandler)
	registerAPI("/backend-api/codex/responses", responsesEndpointHandler)
	registerAPI("/v1/responses/input_tokens", proxy.HandleAuthentication(proxy.HandleResponsesInputTokens))
	registerAPI("/v1/responses/compact", proxy.HandleAuthentication(proxy.HandleResponsesCompact))
	registerAPI("/v1/responses/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
		parts := strings.Split(rest, "/")
		switch len(parts) {
		case 1:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			switch r.Method {
			case http.MethodGet:
				proxy.HandleAuthentication(proxy.HandleGetResponse)(w, r)
			case http.MethodDelete:
				proxy.HandleAuthentication(proxy.HandleDeleteResponse)(w, r)
			default:
				writeMethodNotAllowed(w)
			}
		case 2:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			switch parts[1] {
			case "cancel":
				if r.Method == http.MethodPost {
					proxy.HandleAuthentication(proxy.HandleCancelResponse)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			case "input_items":
				if r.Method == http.MethodGet {
					proxy.HandleAuthentication(proxy.HandleGetResponseInputItems)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			default:
				writeNotFound(w)
			}
		default:
			writeNotFound(w)
		}
	})
	registerAPI("/v1/messages", proxy.HandleAnthropicAuthentication(proxy.HandleMessages))
	registerAPI("/v1/messages/count_tokens", proxy.HandleAnthropicAuthentication(proxy.HandleMessagesCountTokens))
	registerAPI("/v1/messages/batches", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchList)(w, r)
		default:
			writeAnthropicMethodNotAllowed(w)
		}
	})
	registerAPI("/v1/messages/batches/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/messages/batches/")
		parts := strings.Split(rest, "/")
		switch len(parts) {
		case 1:
			if parts[0] == "" {
				writeAnthropicNotFound(w)
				return
			}
			switch r.Method {
			case http.MethodGet:
				proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchGet)(w, r)
			case http.MethodDelete:
				proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchDelete)(w, r)
			default:
				writeAnthropicMethodNotAllowed(w)
			}
		case 2:
			if parts[0] == "" {
				writeAnthropicNotFound(w)
				return
			}
			switch parts[1] {
			case "cancel":
				if r.Method == http.MethodPost {
					proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchCancel)(w, r)
				} else {
					writeAnthropicMethodNotAllowed(w)
				}
			case "results":
				if r.Method == http.MethodGet {
					proxy.HandleAnthropicAuthentication(proxy.HandleAnthropicMessageBatchResults)(w, r)
				} else {
					writeAnthropicMethodNotAllowed(w)
				}
			default:
				writeAnthropicNotFound(w)
			}
		default:
			writeAnthropicNotFound(w)
		}
	})
	registerAPI("/v1/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))
	registerAPI("/v1/rerank", proxy.HandleAuthentication(proxy.HandleRerank))
	registerAPI("/v1/tokens/count", proxy.HandleAuthentication(proxy.HandleCountTokens))
	registerAPI("/v1/images/generations", proxy.HandleAuthentication(proxy.HandleImages))
	registerAPI("/v1/images/edits", proxy.HandleAuthentication(proxy.HandleImageEdits))
	registerAPI("/v1/audio/transcriptions", proxy.HandleAuthentication(proxy.HandleAudioTranscriptions))
	registerAPI("/v1/audio/translations", proxy.HandleAuthentication(proxy.HandleAudioTranslations))
	registerAPI("/v1/audio/speech", proxy.HandleAuthentication(proxy.HandleAudioSpeech))
	registerAPI("/v1/moderations", proxy.HandleAuthentication(proxy.HandleModerations))
	registeredAPIPatterns["/v1/cost/estimate"] = struct{}{}
	apiMux.Handle("/v1/cost/estimate", proxy.RateLimitMiddleware(http.HandlerFunc(proxy.HandleCostEstimate)))

	// Native Google Gemini v1beta inbound endpoints (x-goog-api-key, ?key=, or Bearer auth)
	registerAPI("/v1beta/models", proxy.HandleGeminiAuthentication(proxy.HandleGeminiListModels))
	registerAPI("/v1beta/models/", proxy.HandleGeminiAuthentication(proxy.HandleGeminiModelAction))

	// MCP Tool Gateway (Streamable-HTTP, Legacy HTTP+SSE, OAuth 2.1 Bearer) & Realtime API (WebSocket + REST)
	registerAPI("/v1/mcp", proxy.HandleMCPAuthentication(proxy.HandleMCP))
	registerAPI("/v1/mcp/tools", proxy.HandleMCPAuthentication(proxy.HandleMCPListTools))
	registerAPI("/v1/mcp/sse", proxy.HandleMCPAuthentication(proxy.HandleMCPLegacySSE))
	registerAPI("/v1/mcp/messages", proxy.HandleMCPAuthentication(proxy.HandleMCPLegacyMessages))
	registerAPI("/v1/realtime", proxy.HandleRealtimeAuthentication(proxy.HandleRealtime))
	registerAPI("/v1/realtime/client_secrets", proxy.HandleAuthentication(proxy.HandleRealtimeREST))
	registerAPI("/v1/realtime/sessions", proxy.HandleAuthentication(proxy.HandleRealtimeREST))
	registerAPI("/v1/realtime/transcription_sessions", proxy.HandleAuthentication(proxy.HandleRealtimeREST))
	registerAPI("/v1/realtime/calls", proxy.HandleAuthentication(proxy.HandleRealtimeREST))

	// A2A Protocol Proxy & Agent Registry (/a2a/{id}*, /v1/agents*)
	registerAPI("/a2a/", proxy.HandleAuthentication(proxy.HandleA2ARoute))
	registerAPI("/v1/agents", proxy.HandleAuthentication(proxy.HandleA2AAgentsCRUD))
	registerAPI("/v1/agents/", proxy.HandleAuthentication(proxy.HandleA2AAgentsCRUD))

	// Native Cloud SDK Passthroughs (/bedrock/*, /vertex_ai/live, /vertex_ai/*, /v1beta/live)
	registerAPI("/bedrock/", proxy.HandleAuthentication(proxy.HandleBedrockPassthrough))
	registerAPI("/vertex_ai/live", proxy.HandleLiveWSAuthentication(proxy.HandleLiveWSPassthrough))
	registerAPI("/vertex_ai/", proxy.HandleAuthentication(proxy.HandleVertexPassthrough))
	registerAPI("/v1beta/live", proxy.HandleLiveWSAuthentication(proxy.HandleLiveWSPassthrough))

	// Specialized Enterprise Data-Plane APIs (Vector Stores/RAG, Videos, OCR, Search, Prompts, Evals)
	registerAPI("/v1/vector_stores", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	registerAPI("/v1/vector_stores/", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	registerAPI("/v1/rag/", proxy.HandleAuthentication(proxy.HandleVectorRAG))
	registerAPI("/v1/videos", proxy.HandleAuthentication(proxy.HandleVideos))
	registerAPI("/v1/videos/", proxy.HandleAuthentication(proxy.HandleVideos))
	registerAPI("/v1/ocr", proxy.HandleAuthentication(proxy.HandleOCR))
	registerAPI("/v1/search", proxy.HandleAuthentication(proxy.HandleSearch))
	registerAPI("/v1/prompts", proxy.HandleAuthentication(proxy.HandlePrompts))
	registerAPI("/v1/prompts/", proxy.HandleAuthentication(proxy.HandlePrompts))
	registerAPI("/v1/evals", proxy.HandleAuthentication(proxy.HandleEvals))
	registerAPI("/v1/evals/", proxy.HandleAuthentication(proxy.HandleEvals))

	// Files API endpoints (tenant-scoped, exact segment validation)
	registerAPI("/v1/files", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFilesUpload)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFilesList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	registerAPI("/v1/files/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/files/")
		parts := strings.Split(rest, "/")
		switch len(parts) {
		case 1:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			switch r.Method {
			case http.MethodGet:
				proxy.HandleAuthentication(proxy.HandleFilesRetrieve)(w, r)
			case http.MethodDelete:
				proxy.HandleAuthentication(proxy.HandleFilesDelete)(w, r)
			default:
				writeMethodNotAllowed(w)
			}
		case 2:
			if parts[0] == "" || parts[1] != "content" {
				writeNotFound(w)
				return
			}
			if r.Method == http.MethodGet {
				proxy.HandleAuthentication(proxy.HandleFilesContent)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
		default:
			writeNotFound(w)
		}
	})

	// Fine-tuning API endpoints (tenant-scoped, exact segment validation)
	registerAPI("/v1/fine_tuning/jobs", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleFineTuningJobList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	registerAPI("/v1/fine_tuning/jobs/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/fine_tuning/jobs/")
		parts := strings.Split(rest, "/")
		switch len(parts) {
		case 1:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			if r.Method == http.MethodGet {
				proxy.HandleAuthentication(proxy.HandleFineTuningJobGet)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
		case 2:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			switch parts[1] {
			case "cancel":
				if r.Method == http.MethodPost {
					proxy.HandleAuthentication(proxy.HandleFineTuningJobCancel)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			case "events":
				if r.Method == http.MethodGet {
					proxy.HandleAuthentication(proxy.HandleFineTuningJobEvents)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			case "checkpoints":
				if r.Method == http.MethodGet {
					proxy.HandleAuthentication(proxy.HandleFineTuningJobCheckpoints)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			case "pause":
				if r.Method == http.MethodPost {
					proxy.HandleAuthentication(proxy.HandleFineTuningJobPause)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			case "resume":
				if r.Method == http.MethodPost {
					proxy.HandleAuthentication(proxy.HandleFineTuningJobResume)(w, r)
				} else {
					writeMethodNotAllowed(w)
				}
			default:
				writeNotFound(w)
			}
		default:
			writeNotFound(w)
		}
	})

	// Batch API endpoints (tenant-scoped, exact segment validation)
	registerAPI("/v1/batches", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			proxy.HandleAuthentication(proxy.HandleBatchesCreate)(w, r)
		case http.MethodGet:
			proxy.HandleAuthentication(proxy.HandleBatchesList)(w, r)
		default:
			writeMethodNotAllowed(w)
		}
	})
	registerAPI("/v1/batches/", func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, "/v1/batches/")
		parts := strings.Split(rest, "/")
		switch len(parts) {
		case 1:
			if parts[0] == "" {
				writeNotFound(w)
				return
			}
			if r.Method == http.MethodGet {
				proxy.HandleAuthentication(proxy.HandleBatchesGet)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
		case 2:
			if parts[0] == "" || parts[1] != "cancel" {
				writeNotFound(w)
				return
			}
			if r.Method == http.MethodPost {
				proxy.HandleAuthentication(proxy.HandleBatchesCancel)(w, r)
			} else {
				writeMethodNotAllowed(w)
			}
		default:
			writeNotFound(w)
		}
	})

	// LiteLLM drop-in data-plane endpoints & unprefixed OpenAI aliases
	registerAPI("/rerank", proxy.HandleAuthentication(proxy.HandleRerank))
	registerAPI("/model/info", proxy.HandleAuthentication(proxy.HandleLiteLLMModelInfo))
	registerAPI("/v1/model/info", proxy.HandleAuthentication(proxy.HandleLiteLLMModelInfo))
	registerAPI("/key/info", proxy.HandleAuthentication(proxy.HandleLiteLLMKeyInfo))
	registerAPI("/spend/calculate", proxy.HandleAuthentication(proxy.HandleSpendCalculate))
	registerAPI("/utils/token_counter", proxy.HandleAuthentication(proxy.HandleCountTokens))
	registerAPI("/chat/completions", proxy.HandleAuthentication(proxy.HandleChatCompletions))
	registerAPI("/completions", proxy.HandleAuthentication(proxy.HandleCompletions))
	registerAPI("/embeddings", proxy.HandleAuthentication(proxy.HandleEmbeddings))
	registerAPI("/models", proxy.HandleAuthentication(proxy.HandleListModels))
	registerAPI("/responses", responsesEndpointHandler)

	// Config-defined generic HTTP pass-through routes (authenticated, never clobbering canonical routes)
	for _, prefix := range proxy.PassthroughPrefixes() {
		if prefix == "" || prefix == "/" {
			continue
		}
		if _, exists := registeredAPIPatterns[prefix]; !exists {
			registerAPI(prefix, proxy.HandleAuthentication(proxy.HandlePassthrough))
		}
		if !strings.HasSuffix(prefix, "/") {
			subPrefix := prefix + "/"
			if _, exists := registeredAPIPatterns[subPrefix]; !exists {
				registerAPI(subPrefix, proxy.HandleAuthentication(proxy.HandlePassthrough))
			}
		}
	}

	// Optional built-in static web UI (served at "/" when cfg.UIDir contains index.html).
	if cfg != nil && strings.TrimSpace(cfg.UIDir) != "" {
		if uiHandler := newUIHandler(cfg.UIDir, proxy.PassthroughPrefixes()); uiHandler != nil {
			apiMux.Handle("/", uiHandler)
		}
	}

	apiHandler := rewriteOpenRouterAPIPrefix(apiMux)
	if cfg != nil && len(cfg.AllowedOrigins) > 0 {
		corsMiddleware := cors.New(cors.Options{
			AllowedOrigins: cfg.AllowedOrigins,
			AllowedMethods: []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
			AllowedHeaders: append([]string{
				"Authorization", "Content-Type", "x-api-key", "x-goog-api-key",
				"anthropic-version", "anthropic-beta", "anthropic-dangerous-direct-browser-access",
				"anthropic-workspace-id", "anthropic-user-profile-id",
				"x-goog-api-client", "x-goog-user-project",
				"MCP-Protocol-Version", "Mcp-Session-Id", "Last-Event-ID", "X-MCP-Toolset",
				"OpenAI-Beta", "OpenAI-Organization", "OpenAI-Project",
				"X-Request-ID", "traceparent",
				"HTTP-Referer", "X-Title", "X-OpenRouter-Title", "X-OpenRouter-Categories",
				"x-litellm-api-key", "API-KEY",
				"X-Ogem-Tags", "x-litellm-tags",
				"X-Session-ID", "X-Ogem-Session-ID",
				"X-Ogem-Caller-ID", "X-Ogem-Usage-Metadata",
			}, corsExtraHeaders(cfg)...),
			ExposedHeaders: append([]string{
				"Mcp-Session-Id", "MCP-Protocol-Version", "X-Request-ID", "request-id",
				"X-Ogem-Provider", "X-Ogem-Region", "X-Ogem-Model", "X-Ogem-Cost-USD",
				"X-Ogem-Latency-MS", "X-Ogem-Overhead-US", "X-Ogem-Cache", "X-Ogem-Hedged",
			}, costHeaders(cfg)...),
			Debug: false,
		})
		apiHandler = corsMiddleware.Handler(apiHandler)
	}

	// Control-plane mux: master-key guarded, no CORS headers exposed to cross-origin browsers.
	controlMux := http.NewServeMux()
	if cfg != nil && cfg.EnableVirtualKeys {
		controlMux.HandleFunc("/v1/keys", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				proxy.HandleCreateKey(w, r)
			case http.MethodGet:
				proxy.HandleListKeys(w, r)
			default:
				writeMethodNotAllowed(w)
			}
		})
		controlMux.HandleFunc("/v1/keys/", proxy.HandleKeysSubpath)
		controlMux.HandleFunc("/key/generate", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				writeMethodNotAllowed(w)
				return
			}
			proxy.HandleLiteLLMCreateKey(w, r)
		})
	}
	proxy.RegisterAdminRoutes(controlMux)
	proxy.RegisterControlPlaneRoutes(controlMux)
	proxy.RegisterRoutingRoutes(controlMux)
	proxy.RegisterAlertsRoutes(controlMux)
	if cfg != nil && cfg.EnableTenancyAPI {
		proxy.RegisterTenancyRoutes(controlMux)
	}
	if cfg != nil && cfg.EnableCacheAPI {
		proxy.RegisterCacheRoutes(controlMux)
	}

	rootMux := http.NewServeMux()
	// Operational probes & Prometheus metrics (standard K8s, LiteLLM, and Prometheus scrape paths)
	rootMux.HandleFunc("/healthz", proxy.HandleHealthz)
	rootMux.HandleFunc("/health/liveliness", proxy.HandleHealthz)
	rootMux.HandleFunc("/health/liveness", proxy.HandleHealthz)
	rootMux.HandleFunc("/readyz", proxy.HandleReadyz)
	rootMux.HandleFunc("/health/readiness", proxy.HandleReadyz)
	rootMux.HandleFunc("/health", proxy.HandleHealth)
	rootMux.HandleFunc("/metrics", proxy.HandleMetrics)

	// Browser OIDC & SAML 2.0 SSO lifecycle routes (unauthenticated; CSRF-protected on POST)
	rootMux.HandleFunc("/auth/config", proxy.HandleAuthConfig)
	rootMux.HandleFunc("/auth/login", proxy.HandleAuthLogin)
	rootMux.HandleFunc("/auth/callback", proxy.HandleAuthCallback)
	rootMux.HandleFunc("/auth/me", proxy.HandleAuthMe)
	rootMux.HandleFunc("/auth/logout", proxy.HandleAuthLogout)
	rootMux.HandleFunc("/auth/saml/metadata", proxy.HandleSAMLMetadata)
	rootMux.HandleFunc("/auth/saml/login", proxy.HandleSAMLLogin)
	rootMux.HandleFunc("/auth/saml/acs", proxy.HandleSAMLACS)

	// SCIM v2 Provisioning routes (bypasses LLM data-plane auth; SCIMHandler enforces constant-time Bearer auth)
	rootMux.HandleFunc("/scim/v2", proxy.HandleSCIM)
	rootMux.HandleFunc("/scim/v2/", proxy.HandleSCIM)

	// MCP OAuth 2.1 discovery, Dynamic Client Registration, Authorization & Token endpoints
	rootMux.HandleFunc("/.well-known/oauth-protected-resource", proxy.HandleMCPOAuthProtectedResourceMetadata)
	rootMux.HandleFunc("/.well-known/oauth-protected-resource/v1/mcp", proxy.HandleMCPOAuthProtectedResourceMetadata)
	rootMux.HandleFunc("/.well-known/oauth-authorization-server", proxy.HandleMCPOAuthAuthorizationServerMetadata)
	rootMux.HandleFunc("/v1/mcp/oauth/register", proxy.HandleMCPOAuthRegister)
	rootMux.HandleFunc("/v1/mcp/oauth/authorize", proxy.HandleMCPOAuthAuthorize)
	rootMux.HandleFunc("/v1/mcp/oauth/token", proxy.HandleMCPOAuthToken)

	// A2A Well-Known Gateway Agent Discovery Card
	rootMux.HandleFunc("/.well-known/agent.json", proxy.HandleA2ACatalogCard)
	rootMux.HandleFunc("/.well-known/agent-card.json", proxy.HandleA2ACatalogCard)

	// Control-plane routes (never CORS)
	rootMux.Handle("/admin", controlMux)
	rootMux.Handle("/admin/", controlMux)
	rootMux.Handle("/v1/keys", controlMux)
	rootMux.Handle("/v1/keys/", controlMux)
	rootMux.Handle("/v1/oauth-pool", controlMux)
	rootMux.Handle("/v1/oauth-pool/", controlMux)
	rootMux.Handle("/key/generate", controlMux)
	rootMux.Handle("/v1/routing/", controlMux)
	rootMux.Handle("/v1/alerts/", controlMux)
	if cfg != nil && cfg.EnableTenancyAPI {
		rootMux.Handle("/tenants", controlMux)
		rootMux.Handle("/tenants/", controlMux)
	}
	if cfg != nil && cfg.EnableCacheAPI {
		rootMux.Handle("/cache/", controlMux)
	}

	// Data-plane routes
	rootMux.Handle("/", apiHandler)

	wrapped := proxy.WrapHTTPHandler(rootMux)
	if cfg != nil && cfg.EnableOTelTracing {
		wrapped = monitoring.TracingMiddleware(cfg.OTelServiceName)(wrapped)
	}
	return applyUserMiddlewares(wrapped, middlewares)
}

func applyUserMiddlewares(handler http.Handler, middlewares []func(http.Handler) http.Handler) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		if middlewares[i] != nil {
			handler = middlewares[i](handler)
		}
	}
	return handler
}

// rewriteOpenRouterAPIPrefix transparently maps OpenRouter drop-in /api/v1/*
// data-plane requests onto the canonical /v1/* handlers without route duplication
// and without exposing control-plane routes (/admin/*, /v1/keys*, /v1/routing/*).
func rewriteOpenRouterAPIPrefix(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			cloned := r.Clone(server.WithOpenRouterPrefix(r.Context()))
			urlCopy := *r.URL
			urlCopy.Path = strings.TrimPrefix(r.URL.Path, "/api")
			if urlCopy.RawPath != "" && strings.HasPrefix(urlCopy.RawPath, "/api/v1/") {
				urlCopy.RawPath = strings.TrimPrefix(urlCopy.RawPath, "/api")
			}
			cloned.URL = &urlCopy
			next.ServeHTTP(w, cloned)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// SetupStateManager creates either the default 2 GiB in-memory state.Manager
// (when valkeyEndpoint is empty) or a Valkey-backed state.Manager.
func SetupStateManager(valkeyEndpoint string) (sm state.Manager, memCleanup func(), valkeyClose func(), err error) {
	endpoint := strings.TrimSpace(valkeyEndpoint)
	if endpoint == "" {
		memoryManager, cleanup := state.NewMemoryManager(defaultMemoryCacheBytes)
		return memoryManager, cleanup, nil, nil
	}

	valkeyClient, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{endpoint},
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to create Valkey client: %w", err)
	}
	return state.NewValkeyManager(valkeyClient), nil, valkeyClient.Close, nil
}

// NewHTTPServer constructs an http.Server configured with ogem's hardened
// defaults (ReadHeaderTimeout 10s, IdleTimeout 120s, MaxHeaderBytes 1 MiB).
func NewHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: defaultReadHeaderTimeout,
		IdleTimeout:       defaultIdleTimeout,
		MaxHeaderBytes:    defaultMaxHeaderBytes,
	}
}

// corsExtraHeaders: config cors_extra_headers and caller_id_headers, which
// browsers in a host console send cross-origin.
func corsExtraHeaders(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	out := append([]string{}, cfg.CORSExtraHeaders...)
	out = append(out, cfg.CallerIDHeaders...)
	if cfg.UsageCallback != nil {
		for _, name := range strings.Split(cfg.UsageCallback.MetadataHeader, ",") {
			if name = strings.TrimSpace(name); name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// costHeaders: config cost_response_headers, exposed to cross-origin browsers.
func costHeaders(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	return cfg.CostResponseHeaders
}
