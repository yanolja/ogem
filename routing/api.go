package routing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/openai"
)

const maxRoutingConfigBodyBytes = 64 << 10 // 64 KiB

// APIHandler provides authenticated HTTP handlers for routing management and statistics.
type APIHandler struct {
	router *Router
	guard  auth.Guard
	logger *zap.SugaredLogger
}

// NewAPIHandler creates a new routing API handler protected by guard.
// A nil guard fails closed (denying all requests with 403 Forbidden).
func NewAPIHandler(router *Router, guard auth.Guard, logger *zap.SugaredLogger) *APIHandler {
	if guard == nil {
		guard = auth.DenyAllGuard()
	}
	return &APIHandler{
		router: router,
		guard:  guard,
		logger: logger,
	}
}

// HandleRoutingStats returns overall routing statistics.
func (h *APIHandler) HandleRoutingStats(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	stats := h.router.GetRoutingStats()

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(stats); err != nil {
		h.logger.Errorw("Failed to encode routing stats", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleEndpointMetrics returns metrics for a specific endpoint or usage hint.
func (h *APIHandler) HandleEndpointMetrics(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pathParts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/routing/endpoints/"), "/")

	response := make(map[string]interface{})

	if len(pathParts) == 2 && pathParts[0] != "" && pathParts[1] != "" {
		provider := pathParts[0]
		region := pathParts[1]

		endpointStatus := &EndpointStatus{
			Endpoint: &dummyEndpoint{provider: provider, region: region},
		}

		metrics := h.router.GetEndpointMetrics(endpointStatus)
		if metrics != nil {
			response[fmt.Sprintf("%s/%s", provider, region)] = metrics
		} else {
			response[fmt.Sprintf("%s/%s", provider, region)] = map[string]string{
				"status": "no_metrics_available",
			}
		}
	} else {
		response["message"] = "Specify endpoint as /v1/routing/endpoints/{provider}/{region} for metrics"
		response["available_endpoints"] = []string{
			"Format: /v1/routing/endpoints/{provider}/{region}",
			"Example: /v1/routing/endpoints/openai/openai",
			"Example: /v1/routing/endpoints/vertex/us-central1",
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		h.logger.Errorw("Failed to encode endpoint metrics", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleUpdateRoutingConfig updates routing configuration safely via Router.UpdateConfig.
func (h *APIHandler) HandleUpdateRoutingConfig(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodPatch {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxRoutingConfigBodyBytes)
	var patch ConfigPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		h.logger.Warnw("Invalid request body", "error", err)
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	updated, err := h.router.UpdateConfig(patch)
	if err != nil {
		h.logger.Warnw("Invalid routing config update", "error", err)
		http.Error(w, "Invalid routing configuration", http.StatusBadRequest)
		return
	}

	response := map[string]interface{}{
		"status": "updated",
		"config": updated,
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		h.logger.Errorw("Failed to encode config update response", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleRoutingHealth returns routing system health status.
func (h *APIHandler) HandleRoutingHealth(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	snap := h.router.HealthSnapshot()
	health := map[string]interface{}{
		"status":             "healthy",
		"router_initialized": snap.Initialized,
		"strategy":           snap.Strategy,
		"monitoring_enabled": snap.MonitoringEnabled,
	}
	if snap.HasAdaptive {
		health["adaptive_strategy"] = snap.AdaptiveStrategy
		health["last_evaluation"] = snap.LastEvaluation
		health["strategy_changes"] = snap.StrategyChanges
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(health); err != nil {
		h.logger.Errorw("Failed to encode routing health", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleCircuitBreakerStatus returns circuit breaker status for endpoints.
func (h *APIHandler) HandleCircuitBreakerStatus(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pathParts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/routing/circuit-breakers/"), "/")

	response := make(map[string]interface{})

	if len(pathParts) == 2 && pathParts[0] != "" && pathParts[1] != "" {
		provider := pathParts[0]
		region := pathParts[1]

		endpointStatus := &EndpointStatus{
			Endpoint: &dummyEndpoint{provider: provider, region: region},
		}

		metrics := h.router.GetEndpointMetrics(endpointStatus)
		if metrics != nil {
			response[fmt.Sprintf("%s/%s", provider, region)] = map[string]interface{}{
				"circuit_state":         metrics.CircuitState,
				"consecutive_failures":  metrics.ConsecutiveFailures,
				"consecutive_successes": metrics.ConsecutiveSuccesses,
				"last_failure_time":     metrics.LastFailureTime,
			}
		} else {
			response[fmt.Sprintf("%s/%s", provider, region)] = map[string]string{
				"status": "no_circuit_breaker_data",
			}
		}
	} else {
		response["message"] = "Specify endpoint as /v1/routing/circuit-breakers/{provider}/{region}"
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		h.logger.Errorw("Failed to encode circuit breaker status", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// HandleResetCircuitBreaker manually resets a circuit breaker.
func (h *APIHandler) HandleResetCircuitBreaker(w http.ResponseWriter, r *http.Request) {
	if !auth.Enforce(h.guard, w, r) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pathParts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/routing/circuit-breakers/"), "/")

	if len(pathParts) < 3 || pathParts[0] == "" || pathParts[1] == "" || pathParts[2] != "reset" {
		http.Error(w, "Invalid endpoint format. Use: /v1/routing/circuit-breakers/{provider}/{region}/reset", http.StatusBadRequest)
		return
	}
	if len(pathParts) > 3 {
		http.Error(w, "Endpoint not found", http.StatusNotFound)
		return
	}

	provider := pathParts[0]
	region := pathParts[1]

	if !h.router.ResetCircuitBreaker(provider, region) {
		http.Error(w, "Endpoint not found", http.StatusNotFound)
		return
	}

	endpointKey := fmt.Sprintf("%s/%s", provider, region)
	h.logger.Infow("Circuit breaker manually reset", "endpoint", endpointKey)

	response := map[string]interface{}{
		"status":        "reset",
		"endpoint":      endpointKey,
		"circuit_state": "closed",
	}

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		h.logger.Errorw("Failed to encode circuit breaker reset response", "error", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}

// RegisterRoutes registers all routing API routes guarded by h.guard.
func (h *APIHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/routing/stats", auth.Protect(h.guard, h.HandleRoutingStats))
	mux.HandleFunc("/v1/routing/health", auth.Protect(h.guard, h.HandleRoutingHealth))
	mux.HandleFunc("/v1/routing/config", auth.Protect(h.guard, h.HandleUpdateRoutingConfig))
	mux.HandleFunc("/v1/routing/endpoints/", auth.Protect(h.guard, h.HandleEndpointMetrics))
	mux.HandleFunc("/v1/routing/circuit-breakers/", auth.Protect(h.guard, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reset") {
			h.HandleResetCircuitBreaker(w, r)
		} else {
			h.HandleCircuitBreakerStatus(w, r)
		}
	}))
}

// dummyEndpoint is a helper for API operations that need an endpoint interface
type dummyEndpoint struct {
	provider string
	region   string
}

func (d *dummyEndpoint) Provider() string                                { return d.provider }
func (d *dummyEndpoint) Region() string                                  { return d.region }
func (d *dummyEndpoint) Ping(ctx context.Context) (time.Duration, error) { return 0, nil }
func (d *dummyEndpoint) GenerateChatCompletion(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) GenerateChatCompletionStream(ctx context.Context, req *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	return nil, nil
}
func (d *dummyEndpoint) GenerateEmbedding(ctx context.Context, req *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) GenerateImage(ctx context.Context, req *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) TranscribeAudio(ctx context.Context, req *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) TranslateAudio(ctx context.Context, req *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) GenerateSpeech(ctx context.Context, req *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) ModerateContent(ctx context.Context, req *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, nil
}
func (d *dummyEndpoint) CreateFineTuningJob(ctx context.Context, req *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, nil
}
func (d *dummyEndpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, nil
}
func (d *dummyEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return nil, nil
}
func (d *dummyEndpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return nil, nil
}
func (d *dummyEndpoint) Shutdown() error { return nil }
