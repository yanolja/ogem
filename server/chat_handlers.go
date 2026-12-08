package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/routing"
)

func (s *ModelProxy) HandleChatCompletions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var openAiRequest openai.ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &openAiRequest); err != nil {
		s.logger.Warnw("Invalid request body", "error", err, "body", string(bodyBytes))
		http.Error(httpResponse, "Invalid request body", http.StatusBadRequest)
		return
	}

	models := strings.Split(openAiRequest.Model, ",")
	s.logger.Infow("Received chat completions request", "models", models)

	// Check if streaming is requested
	if openAiRequest.Stream != nil && *openAiRequest.Stream {
		s.handleStreamingChatCompletions(httpResponse, httpRequest, &openAiRequest, models)
		return
	}

	var openAiResponse *openai.ChatCompletionResponse
	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		openAiRequest.Model = strings.TrimSpace(model)
		openAiResponse, err = s.generateChatCompletion(httpRequest.Context(), &openAiRequest, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to get chat completions", "error", err, "model", model)
			lastError = err
			continue
		}

		if len(openAiResponse.Choices) > 0 && openAiResponse.Choices[0].FinishReason == "stop" {
			break
		}
	}

	if openAiResponse == nil {
		handleError(httpResponse, lastError)
		return
	}

	if err := writeJSON(httpResponse, openAiResponse); err != nil {
		s.logger.Errorw("Failed to encode response", "error", err)
		http.Error(httpResponse, "Internal server error", http.StatusInternalServerError)
	}
}

func (s *ModelProxy) handleStreamingChatCompletions(httpResponse http.ResponseWriter, httpRequest *http.Request, openAiRequest *openai.ChatCompletionRequest, models []string) {
	// Set SSE headers
	httpResponse.Header().Set("Content-Type", "text/event-stream")
	httpResponse.Header().Set("Cache-Control", "no-cache")
	httpResponse.Header().Set("Connection", "keep-alive")

	flusher, ok := httpResponse.(http.Flusher)
	if !ok {
		http.Error(httpResponse, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	var lastError error
	lastIndex := len(models) - 1
	for index, model := range models {
		openAiRequest.Model = strings.TrimSpace(model)
		success, err := s.generateChatCompletionStream(httpRequest.Context(), openAiRequest, httpResponse, flusher, index == lastIndex)
		if err != nil {
			s.logger.Warnw("Failed to get streaming chat completions", "error", err, "model", model)
			lastError = err
			continue
		}
		if success {
			break
		}
	}

	if lastError != nil {
		// Write error as SSE event
		errorData := fmt.Sprintf(`{"error": {"message": "%s", "type": "server_error"}}`, lastError.Error())
		if _, err := fmt.Fprintf(httpResponse, "data: %s\n\n", errorData); err != nil {
			s.logger.Warnw("Failed to write SSE error event", "error", err)
			return
		}
		flusher.Flush()
	}

	// Send termination signal
	if _, err := fmt.Fprintf(httpResponse, "data: [DONE]\n\n"); err != nil {
		s.logger.Warnw("Failed to write SSE termination event", "error", err)
		return
	}
	flusher.Flush()
}

func (s *ModelProxy) generateChatCompletionStream(ctx context.Context, openAiRequest *openai.ChatCompletionRequest, httpResponse http.ResponseWriter, flusher http.Flusher, keepRetry bool) (bool, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(openAiRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", openAiRequest.Model)
		return false, BadRequestError{fmt.Errorf("invalid model name: %s", openAiRequest.Model)}
	}

	if len(openAiRequest.Messages) == 0 {
		s.logger.Warn("No messages provided")
		return false, BadRequestError{fmt.Errorf("no messages provided")}
	}

	endpoints, err := s.sortedEndpoints(endpointProvider, endpointRegion, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return false, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return false, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return false, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			openAiRequest.Model = endpoint.modelStatus.Name
			responseCh, errorCh := endpoint.endpoint.GenerateChatCompletionStream(ctx, openAiRequest)

			// Stream the response
			for {
				select {
				case streamResponse, ok := <-responseCh:
					if !ok {
						// Channel closed, streaming finished successfully
						return true, nil
					}

					// Finalize the stream response
					finalizedResponse := openai.FinalizeStreamResponse(endpoint.endpoint.Provider(), endpoint.endpoint.Region(), openAiRequest.Model, streamResponse)

					responseData, err := json.Marshal(finalizedResponse)
					if err != nil {
						s.logger.Warnw("Failed to marshal stream response", "error", err)
						continue
					}

					if _, err := fmt.Fprintf(httpResponse, "data: %s\n\n", string(responseData)); err != nil {
						s.logger.Warnw("Failed to write SSE response chunk", "error", err)
						return false, err
					}
					flusher.Flush()

				case err, ok := <-errorCh:
					if !ok {
						// Error channel closed
						return true, nil
					}
					if err != nil {
						if isRateLimitError(err) {
							s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
							return false, err
						}
						s.logger.Warnw("Failed to generate streaming completion", "error", err)
						return false, InternalServerError{fmt.Errorf("failed to generate streaming completion")}
					}

				case <-ctx.Done():
					s.logger.Warn("Request canceled during streaming")
					return false, RequestTimeoutError{fmt.Errorf("request canceled")}
				}
			}
		}

		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return false, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) generateChatCompletion(ctx context.Context, openAiRequest *openai.ChatCompletionRequest, keepRetry bool) (*openai.ChatCompletionResponse, error) {
	endpointProvider, endpointRegion, modelOrAlias, err := parseModelIdentifier(openAiRequest.Model)
	if err != nil {
		s.logger.Warnw("Invalid model name", "error", err, "model", openAiRequest.Model)
		return nil, BadRequestError{fmt.Errorf("invalid model name: %s", openAiRequest.Model)}
	}

	if len(openAiRequest.Messages) == 0 {
		s.logger.Warn("No messages provided")
		return nil, BadRequestError{fmt.Errorf("no messages provided")}
	}

	// Check virtual key permissions if using virtual key authentication
	if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
		if _, err := s.authManager.ValidateKey(ctx, key.Key, openAiRequest.Model); err != nil {
			s.logger.Warnw("Virtual key validation failed", "error", err, "key_id", key.ID, "model", openAiRequest.Model)
			return nil, BadRequestError{fmt.Errorf("key validation failed: %w", err)}
		}
	}

	cacheable := openAiRequest.Temperature != nil && math.Abs(float64(*openAiRequest.Temperature)-float64(0)) < math.SmallestNonzeroFloat32

	if cacheable {
		cachedResponse, err := s.cachedResponse(ctx, openAiRequest)
		if err != nil {
			s.logger.Warnw("Failed to get cached response", "error", err)
		} else if cachedResponse != nil {
			s.logger.Infow("Returning cached response", "model", openAiRequest.Model)
			return cachedResponse, nil
		}
	}

	// Use intelligent routing if router is available
	selectedEndpoint, allEndpoints, err := s.intelligentRouteRequest(ctx, endpointProvider, endpointRegion, modelOrAlias, openAiRequest)
	if err != nil || len(allEndpoints) == 0 {
		s.logger.Warnw("Failed to select endpoint", "error", err, "provider", endpointProvider, "region", endpointRegion, "model", modelOrAlias)
		return nil, UnavailableError{fmt.Errorf("no available endpoints")}
	}

	// Try the intelligently selected endpoint first, then fall back to others
	endpoints := []*endpointStatus{selectedEndpoint}
	for _, ep := range allEndpoints {
		if ep != selectedEndpoint {
			endpoints = append(endpoints, ep)
		}
	}

	for {
		var bestEndpoint *endpointStatus
		var shortestWaiting time.Duration
		for _, endpoint := range endpoints {
			if ctx.Err() != nil {
				s.logger.Warn("Request canceled")
				return nil, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			accepted, waiting, err := s.stateManager.Allow(
				ctx,
				endpoint.endpoint.Provider(),
				endpoint.endpoint.Region(),
				modelOrAlias,
				requestInterval(endpoint.modelStatus),
			)
			if err != nil {
				s.logger.Warnw("Failed to check rate limit", "error", err, "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias)
				return nil, InternalServerError{fmt.Errorf("rate limit check failed")}
			}
			if !accepted {
				if bestEndpoint == nil || waiting < shortestWaiting {
					bestEndpoint = endpoint
					shortestWaiting = waiting
				}
				s.logger.Infow("Rate limit exceeded", "provider", endpoint.endpoint.Provider(), "region", endpoint.endpoint.Region(), "model", modelOrAlias, "waiting", waiting)
				continue
			}

			openAiRequest.Model = endpoint.modelStatus.Name

			// Record start time for latency tracking
			startTime := time.Now()
			openAiResponse, err := endpoint.endpoint.GenerateChatCompletion(ctx, openAiRequest)
			requestLatency := time.Since(startTime)
			if err != nil {
				// Record failure with router
				if s.router != nil {
					routingEndpoint := &routing.EndpointStatus{
						Endpoint:    endpoint.endpoint,
						Latency:     endpoint.latency,
						ModelStatus: endpoint.modelStatus,
					}
					requestCost := cost.CalculateChatCost(openAiRequest.Model, openai.Usage{PromptTokens: 100}) // Estimate for failed requests
					s.router.RecordRequestResult(routingEndpoint, requestLatency, requestCost, false, err.Error())
				}

				if isRateLimitError(err) {
					s.disableRateLimitedEndpoint(ctx, endpoint, modelOrAlias)
					continue
				}
				s.logger.Warnw("Failed to generate completion", "error", err, "request", openAiRequest, "response", openAiResponse)
				return nil, InternalServerError{fmt.Errorf("failed to generate completion")}
			}

			if cacheable {
				// Caching should be done even if the request has been canceled, preserving tenant scope.
				cacheCtx := auth.WithIdentity(context.Background(), auth.IdentityFromContext(ctx))
				err := s.storeResponseInCache(cacheCtx, openAiRequest, openAiResponse)
				if err != nil {
					s.logger.Warnw("Failed to cache response", "error", err)
				}
			}

			// Calculate request cost
			calculatedCost := cost.CalculateChatCost(openAiRequest.Model, openAiResponse.Usage)

			// Record success with router
			if s.router != nil {
				routingEndpoint := &routing.EndpointStatus{
					Endpoint:    endpoint.endpoint,
					Latency:     endpoint.latency,
					ModelStatus: endpoint.modelStatus,
				}
				s.router.RecordRequestResult(routingEndpoint, requestLatency, calculatedCost, true, "")
			}

			// Update virtual key usage if using virtual key authentication
			if key, ok := auth.IdentityFromContext(ctx).VirtualKey(); ok {
				tokens := int64(openAiResponse.Usage.TotalTokens)
				if err := s.authManager.UpdateUsage(ctx, key.Key, tokens, calculatedCost); err != nil {
					s.logger.Warnw("Failed to update virtual key usage", "error", err, "key_id", key.ID)
				}
			}

			return openAiResponse, nil
		}
		if bestEndpoint == nil {
			if keepRetry {
				s.logger.Warnw("No available endpoints", "waiting", s.retryInterval)
				time.Sleep(s.retryInterval)
				continue
			}
			s.logger.Warn("No available endpoints")
			return nil, UnavailableError{fmt.Errorf("no available endpoints")}
		}
		time.Sleep(shortestWaiting)
	}
}

func (s *ModelProxy) cachedResponse(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	cacheKey, err := generateCacheKey(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to build cache key: %w", err)
	}
	s.logger.Infow("Checking cache", "key", cacheKey)

	data, err := s.stateManager.LoadCache(ctx, cacheKey)
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, nil
	}

	var cachedResponse openai.ChatCompletionResponse
	if err := json.Unmarshal(data, &cachedResponse); err != nil {
		return nil, fmt.Errorf("failed to unmarshal cached response: %w", err)
	}
	return &cachedResponse, nil
}

func (s *ModelProxy) storeResponseInCache(ctx context.Context, request *openai.ChatCompletionRequest, response *openai.ChatCompletionResponse) error {
	cacheKey, err := generateCacheKey(ctx, request)
	if err != nil {
		return fmt.Errorf("failed to build cache key: %w", err)
	}

	jsonBytes, err := json.Marshal(response)
	if err != nil {
		return fmt.Errorf("failed to marshal response for caching: %w", err)
	}

	return s.stateManager.SaveCache(ctx, cacheKey, jsonBytes, 24*time.Hour)
}

func cacheTenantPrefix(ctx context.Context) string {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleVirtualKey:
		return "vk:" + id.KeyID()
	case auth.RoleMaster:
		return "master"
	default:
		return "anon"
	}
}

func generateCacheKey(ctx context.Context, request *openai.ChatCompletionRequest) (string, error) {
	hasher := sha256.New()
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	hasher.Write(requestBytes)
	hash := hex.EncodeToString(hasher.Sum(nil))
	return fmt.Sprintf("ogem:cache:%s:%s", cacheTenantPrefix(ctx), hash), nil
}
