package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
)

const cacheStoreTimeout = 2 * time.Second

// streamSink abstracts wire-level SSE serialization across OpenAI Chat Completions,
// Anthropic Messages API, and OpenAI Responses API so all streaming endpoints share
// a single hardened streaming execution pipeline.
type streamSink interface {
	WriteStart(meta executionMeta) error
	WriteChunk(chunk *openai.ChatCompletionStreamResponse) error
	WriteFinish() error
	WriteMidStreamError(err error)
}

type openAIChatStreamSink struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

func (s *openAIChatStreamSink) WriteStart(meta executionMeta) error {
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache, no-store")
	s.w.Header().Set("Connection", "keep-alive")
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	s.flusher.Flush()
	return nil
}

func (s *openAIChatStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	responseData, err := json.Marshal(chunk)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", responseData); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func (s *openAIChatStreamSink) WriteFinish() error {
	if _, err := fmt.Fprintf(s.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

func (s *openAIChatStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	var codePtr *string
	if ce.openAICode != "" {
		c := ce.openAICode
		codePtr = &c
	}
	payload, marshalErr := json.Marshal(protocol.OpenAIErrorEnvelope{
		Error: protocol.OpenAIErrorDetail{
			Message: ce.message,
			Type:    ce.openAIType,
			Param:   nil,
			Code:    codePtr,
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"error":{"message":"Internal server error","type":"server_error","param":null,"code":"internal_error"}}`)
	}
	_, _ = fmt.Fprintf(s.w, "data: %s\n\n", payload)
	_, _ = fmt.Fprintf(s.w, "data: [DONE]\n\n")
	s.flusher.Flush()
}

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
		s.logger.Warnw("Invalid chat completions request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if openAiRequest.Stream != nil && *openAiRequest.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
			return
		}
		sink := &openAIChatStreamSink{w: httpResponse, flusher: flusher}
		committed, streamErr := s.executeChatStream(httpRequest.Context(), &openAiRequest, "/v1/chat/completions", sink)
		if streamErr != nil && !committed {
			handleError(httpResponse, streamErr)
		}
		return
	}

	openAiResponse, meta, err := s.executeChatCompletion(httpRequest.Context(), &openAiRequest, "/v1/chat/completions")
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, openAiResponse); err != nil {
		s.logger.Errorw("Failed to encode chat completion response", "error", err)
	}
}

// generateChatCompletion preserves backward compatibility for internal callers and tests.
func (s *ModelProxy) generateChatCompletion(ctx context.Context, openAiRequest *openai.ChatCompletionRequest, _ bool) (*openai.ChatCompletionResponse, error) {
	resp, _, err := s.executeChatCompletion(ctx, openAiRequest, "/v1/chat/completions")
	return resp, err
}

func isDeterministicCacheable(req *openai.ChatCompletionRequest) bool {
	return req != nil && req.Temperature != nil && math.Abs(float64(*req.Temperature)) < math.SmallestNonzeroFloat32
}

func cloneChatRequestWithModel(src *openai.ChatCompletionRequest, model string) *openai.ChatCompletionRequest {
	cp := src.StripGatewayExtensions()
	cp.Model = model
	return cp
}

type preparedChatRequest struct {
	req           *openai.ChatCompletionRequest
	extraModels   []string
	providerPrefs *routing.ProviderPreferences
	piiMasker     *security.PIIMasker
	maskPII       bool
	streamRedact  bool
}

func hasMiddleOutTransform(transforms []string) bool {
	for _, t := range transforms {
		if strings.EqualFold(strings.TrimSpace(t), "middle-out") {
			return true
		}
	}
	return false
}

func (s *ModelProxy) availableModelIDs(ctx context.Context) []string {
	vk, hasVK := auth.IdentityFromContext(ctx).VirtualKey()
	models := s.enumerateConfiguredModels()
	out := make([]string, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		out = append(out, m.ID)
	}
	return out
}

// prepareChatRequest validates, resolves ogem/auto & OpenRouter per-request
// models/provider preferences, applies inbound PII masking, evaluates
// PhasePreCall guardrails, and runs middle-out context compression if requested.
func (s *ModelProxy) prepareChatRequest(
	ctx context.Context,
	openAiRequest *openai.ChatCompletionRequest,
) (*preparedChatRequest, error) {
	if openAiRequest == nil || len(openAiRequest.Messages) == 0 {
		return nil, BadRequestError{fmt.Errorf("no messages provided")}
	}
	if strings.TrimSpace(openAiRequest.Model) == "" {
		return nil, BadRequestError{fmt.Errorf("model is required")}
	}

	providerPrefs, err := parseProviderPreferences(openAiRequest.Provider)
	if err != nil {
		return nil, err
	}

	effectiveReq := openAiRequest
	extraModels := make([]string, 0, len(openAiRequest.Models))
	for _, m := range openAiRequest.Models {
		if trimmed := strings.TrimSpace(m); trimmed != "" {
			extraModels = append(extraModels, trimmed)
		}
	}

	// Dynamic auto-routing (ogem/auto, openrouter/auto, auto).
	if routing.IsAutoModel(effectiveReq.Model) {
		available := s.availableModelIDs(ctx)
		decision, autoErr := routing.SelectAutoModel(effectiveReq, available, s.getAutoRouterConfig())
		if autoErr != nil {
			return nil, UnavailableError{autoErr}
		}
		cp := *effectiveReq
		cp.Model = decision.SelectedModel
		effectiveReq = &cp
		extraModels = append(extraModels, decision.Fallbacks...)
	}

	// Apply inbound PII masking before guardrails, transforms, cache lookup, or upstream dispatch.
	piiMasker, maskPII, streamPIIRedact := s.getPIIMasker()
	if maskPII && piiMasker != nil {
		if masked, _, maskErr := piiMasker.MaskChatRequest(effectiveReq); maskErr == nil && masked != nil {
			effectiveReq = masked
		}
	}

	// Evaluate PhasePreCall content guardrails (fail-closed on block/error).
	guardedReq, guardErr := s.applyPreCallGuardrails(ctx, effectiveReq)
	if guardErr != nil {
		return nil, guardErr
	}
	effectiveReq = guardedReq

	// Apply OpenRouter-compatible middle-out context compression when requested.
	if hasMiddleOutTransform(effectiveReq.Transforms) {
		provHint, _, bareModel, parseErr := parseModelIdentifier(effectiveReq.Model)
		if parseErr != nil {
			bareModel = effectiveReq.Model
		}
		ctxWindow := cost.ContextWindow(provHint, bareModel)
		if ctxWindow <= 0 {
			ctxWindow = cost.ContextWindow("", bareModel)
		}
		reserveOutput := 0
		if effectiveReq.MaxCompletionTokens != nil && *effectiveReq.MaxCompletionTokens > 0 {
			reserveOutput = int(*effectiveReq.MaxCompletionTokens)
		} else if effectiveReq.MaxTokens != nil && *effectiveReq.MaxTokens > 0 {
			reserveOutput = int(*effectiveReq.MaxTokens)
		}
		if ctxWindow > 0 && reserveOutput >= ctxWindow {
			reserveOutput = ctxWindow / 4
		}
		if transformed, applied := protocol.ApplyMiddleOutTransform(effectiveReq, ctxWindow, reserveOutput); applied && transformed != nil {
			effectiveReq = transformed
		}
	}

	return &preparedChatRequest{
		req:           effectiveReq,
		extraModels:   extraModels,
		providerPrefs: providerPrefs,
		piiMasker:     piiMasker,
		maskPII:       maskPII,
		streamRedact:  streamPIIRedact,
	}, nil
}

func maskChatResponsePII(masker *security.PIIMasker, resp *openai.ChatCompletionResponse) {
	if masker == nil || resp == nil {
		return
	}
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if msg.Content != nil {
			if msg.Content.String != nil {
				if masked, _, err := masker.MaskText(*msg.Content.String); err == nil {
					msg.Content.String = &masked
				}
			}
			for j := range msg.Content.Parts {
				if msg.Content.Parts[j].Content.TextContent != nil {
					if masked, _, err := masker.MaskText(msg.Content.Parts[j].Content.TextContent.Text); err == nil {
						msg.Content.Parts[j].Content.TextContent.Text = masked
						if msg.Content.Parts[j].Text != nil {
							msg.Content.Parts[j].Text = &masked
						}
					}
				}
			}
		}
	}
}

func (s *ModelProxy) executeChatCompletion(
	ctx context.Context,
	openAiRequest *openai.ChatCompletionRequest,
	endpointPath string,
) (*openai.ChatCompletionResponse, executionMeta, error) {
	reqStart := time.Now()
	prepared, prepErr := s.prepareChatRequest(ctx, openAiRequest)
	if prepErr != nil {
		return nil, executionMeta{Cache: cacheStatusBypass}, prepErr
	}
	effectiveReq := prepared.req
	piiMasker := prepared.piiMasker
	maskPII := prepared.maskPII

	cacheMgr := s.getCacheManager()
	deterministicCacheable := isDeterministicCacheable(effectiveReq)
	useCache := deterministicCacheable || cacheMgr != nil

	// Check cache before upstream execution (enforcing virtual key permissions first!).
	if useCache {
		models := s.resolveModelChainWithExtra(effectiveReq.Model, prepared.extraModels)
		primaryModel := effectiveReq.Model
		if len(models) > 0 {
			primaryModel = models[0]
		}
		if err := s.validateVirtualKeyForModel(ctx, primaryModel); err != nil {
			return nil, executionMeta{Model: primaryModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, err
		}

		if cacheMgr != nil {
			tenantID := cacheTenantPrefix(ctx)
			if lookupRes, err := cacheMgr.Lookup(ctx, effectiveReq, tenantID); err == nil && lookupRes != nil && lookupRes.Found && lookupRes.Entry != nil && lookupRes.Entry.Response != nil {
				s.totalRequests.Add(1)
				meta := executionMeta{
					Provider:     "cache",
					Region:       "local",
					Model:        lookupRes.Entry.Response.Model,
					ResponseID:   lookupRes.Entry.Response.Id,
					TotalLatency: time.Since(reqStart),
					CostUSD:      0,
					Cache:        cacheStatusHit,
					Hedged:       false,
				}
				if meta.Model == "" {
					meta.Model = primaryModel
				}
				s.recordInferenceOutcome(ctx, endpointPath, "POST", 200, meta, "")
				s.recordGeneration(ctx, lookupRes.Entry.Response.Id, meta)
				return lookupRes.Entry.Response, meta, nil
			}
		} else if deterministicCacheable && s.stateManager != nil {
			cachedResp, err := s.cachedResponse(ctx, effectiveReq)
			if err != nil {
				if s.logger != nil {
					s.logger.Warnw("Failed to get cached response", "error", err)
				}
			} else if cachedResp != nil {
				s.totalRequests.Add(1)
				meta := executionMeta{
					Provider:     "cache",
					Region:       "local",
					Model:        cachedResp.Model,
					ResponseID:   cachedResp.Id,
					TotalLatency: time.Since(reqStart),
					CostUSD:      0,
					Cache:        cacheStatusHit,
					Hedged:       false,
				}
				if meta.Model == "" {
					meta.Model = primaryModel
				}
				s.recordInferenceOutcome(ctx, endpointPath, "POST", 200, meta, "")
				s.recordGeneration(ctx, cachedResp.Id, meta)
				return cachedResp, meta, nil
			}
		}
	}

	estTokens := protocol.EstimateChatTokens(effectiveReq)

	resp, meta, err := executeModelOperation(ctx, s, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath:    endpointPath,
		RawModel:        effectiveReq.Model,
		ExtraModels:     prepared.extraModels,
		ProviderPrefs:   prepared.providerPrefs,
		EstimatedTokens: estTokens,
		ChatRequest:     effectiveReq,
		AllowHedge:      true,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			reqCopy := cloneChatRequestWithModel(effectiveReq, resolvedModel)
			out, callErr := ep.endpoint.GenerateChatCompletion(callCtx, reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, callErr
			}
			if out == nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, fmt.Errorf("empty chat completion response")
			}

			// Apply outbound PII masking when enabled.
			if maskPII && piiMasker != nil {
				maskChatResponsePII(piiMasker, out)
			}

			calculatedCost := cost.CalculateChatCost(resolvedModel, out.Usage)
			totalToks := int64(out.Usage.TotalTokens)
			if totalToks == 0 {
				totalToks = int64(out.Usage.PromptTokens + out.Usage.CompletionTokens)
			}
			var cachedToks, reasoningToks int64
			if out.Usage.PromptTokensDetails != nil {
				cachedToks = int64(out.Usage.PromptTokensDetails.CachedTokens)
			}
			if out.Usage.CompletionTokensDetails != nil {
				reasoningToks = int64(out.Usage.CompletionTokensDetails.ReasoningTokens)
			}
			return endpointCallResult[*openai.ChatCompletionResponse]{
				Value:           out,
				ResponseID:      out.Id,
				InputTokens:     int64(out.Usage.PromptTokens),
				OutputTokens:    int64(out.Usage.CompletionTokens),
				CachedTokens:    cachedToks,
				ReasoningTokens: reasoningToks,
				TotalTokens:     totalToks,
				CostUSD:         calculatedCost,
			}, nil
		},
	})
	if err != nil {
		return nil, meta, err
	}

	// Evaluate PhasePostCall content guardrails before caching or returning to caller.
	if postErr := s.applyPostCallGuardrails(ctx, meta.Model, resp); postErr != nil {
		return nil, meta, postErr
	}

	if useCache {
		meta.Cache = cacheStatusMiss
		// Store in cache using a bounded 2s background timeout while preserving tenant scope.
		cacheCtx, cacheCancel := context.WithTimeout(
			auth.WithIdentity(context.Background(), auth.IdentityFromContext(ctx)),
			cacheStoreTimeout,
		)
		defer cacheCancel()

		if cacheMgr != nil {
			if storeErr := cacheMgr.Store(cacheCtx, effectiveReq, resp, cacheTenantPrefix(ctx)); storeErr != nil && s.logger != nil {
				s.logger.Warnw("Failed to store response in cache manager", "error", storeErr)
			}
		} else if deterministicCacheable && s.stateManager != nil {
			if storeErr := s.storeResponseInCache(cacheCtx, effectiveReq, resp); storeErr != nil && s.logger != nil {
				s.logger.Warnw("Failed to store response in state cache", "error", storeErr)
			}
		}
	}

	s.recordGeneration(ctx, resp.Id, meta)
	return resp, meta, nil
}

// executeChatStream runs streaming chat completions across OpenAI, Anthropic, and Responses APIs
// with virtual-key validation, usage accounting, intelligent routing, fallback model chains,
// RPM/TPM enforcement, safe SSE error marshaling, complete channel draining, and streaming PII redaction.
// Returns (headersCommitted, error).
func (s *ModelProxy) executeChatStream(
	ctx context.Context,
	openAiRequest *openai.ChatCompletionRequest,
	endpointPath string,
	sink streamSink,
) (bool, error) {
	reqStart := time.Now()
	prepared, prepErr := s.prepareChatRequest(ctx, openAiRequest)
	if prepErr != nil {
		return false, prepErr
	}
	effectiveReq := prepared.req
	piiMasker := prepared.piiMasker
	streamPIIRedact := prepared.streamRedact

	s.totalRequests.Add(1)
	s.activeRequests.Add(1)
	defer s.activeRequests.Add(-1)

	models := s.resolveModelChainWithExtra(effectiveReq.Model, prepared.extraModels)
	if len(models) == 0 {
		err := BadRequestError{fmt.Errorf("model is required")}
		s.recordInferenceOutcome(ctx, endpointPath, "POST", 400, executionMeta{TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, "invalid_model")
		return false, err
	}

	// Enforce virtual key permissions on primary model before trying any upstream endpoint.
	if err := s.validateVirtualKeyForModel(ctx, models[0]); err != nil {
		ce := classifyError(err)
		s.recordInferenceOutcome(ctx, endpointPath, "POST", ce.status, executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, ce.message)
		return false, err
	}

	estInputTokens := protocol.EstimateChatTokens(effectiveReq)
	if err := s.enforceInboundTokenRateLimit(ctx, endpointPath, models[0], int64(estInputTokens)); err != nil {
		s.recordInferenceOutcome(ctx, endpointPath, "POST", 429, executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, "token_rate_limit_exceeded")
		return false, err
	}

	var lastError error
	for modelIdx, candidateModel := range models {
		if ctx.Err() != nil {
			lastError = RequestTimeoutError{fmt.Errorf("request canceled")}
			break
		}
		if modelIdx > 0 {
			if err := s.validateVirtualKeyForModel(ctx, candidateModel); err != nil {
				continue
			}
		}

		desiredProvider, desiredRegion, modelOrAlias, err := parseModelIdentifier(candidateModel)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Invalid model name", "error", err, "model", candidateModel)
			}
			lastError = BadRequestError{fmt.Errorf("invalid model name: %s", candidateModel)}
			continue
		}

		var (
			endpoints      []*endpointStatus
			selectedEP     *endpointStatus
			routerSelected bool
			routeErr       error
		)
		if prepared.providerPrefs != nil {
			endpoints, routeErr = s.sortedEndpoints(desiredProvider, desiredRegion, modelOrAlias)
			if routeErr == nil && len(endpoints) > 0 {
				endpoints, routeErr = s.applyProviderPreferences(endpoints, *prepared.providerPrefs)
				if routeErr != nil {
					lastError = routeErr
					continue
				}
			}
		} else {
			var allEndpoints []*endpointStatus
			selectedEP, allEndpoints, routerSelected, routeErr = s.intelligentRouteRequest(ctx, desiredProvider, desiredRegion, modelOrAlias, effectiveReq)
			if routeErr == nil && len(allEndpoints) > 0 {
				endpoints = make([]*endpointStatus, 0, len(allEndpoints))
				endpoints = append(endpoints, selectedEP)
				for _, ep := range allEndpoints {
					if ep != selectedEP {
						endpoints = append(endpoints, ep)
					}
				}
			}
		}
		if routeErr != nil || len(endpoints) == 0 {
			if routerSelected && selectedEP != nil && s.router != nil {
				s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
			}
			lastError = UnavailableError{fmt.Errorf("no available endpoints")}
			continue
		}

		committed, succeeded, streamErr := s.streamAcrossEndpoints(
			ctx,
			endpoints,
			selectedEP,
			routerSelected,
			modelOrAlias,
			effectiveReq,
			estInputTokens,
			endpointPath,
			reqStart,
			streamPIIRedact,
			piiMasker,
			sink,
		)
		if succeeded {
			// Fallback succeeded; return immediately so any earlier attempt error is discarded.
			return true, nil
		}
		if committed {
			// Error occurred after headers & chunks were already sent; emit safe SSE error frame.
			sink.WriteMidStreamError(streamErr)
			return true, streamErr
		}
		lastError = streamErr
		if ctx.Err() != nil {
			break
		}
		// Never fail over to another model after a content-policy guardrail block.
		var gbErr GuardrailBlockedError
		if errors.As(streamErr, &gbErr) {
			break
		}
	}

	if lastError == nil {
		lastError = UnavailableError{fmt.Errorf("no available endpoints")}
	}
	ce := classifyError(lastError)
	s.recordInferenceOutcome(ctx, endpointPath, "POST", ce.status, executionMeta{
		Model:        models[0],
		TotalLatency: time.Since(reqStart),
		Cache:        cacheStatusBypass,
	}, ce.message)
	return false, lastError
}

func (s *ModelProxy) streamAcrossEndpoints(
	ctx context.Context,
	endpoints []*endpointStatus,
	selectedEP *endpointStatus,
	routerSelected bool,
	modelOrAlias string,
	effectiveReq *openai.ChatCompletionRequest,
	estInputTokens int,
	endpointPath string,
	reqStart time.Time,
	streamPIIRedact bool,
	piiMasker *security.PIIMasker,
	sink streamSink,
) (committed bool, succeeded bool, err error) {
	var routerRecorded atomic.Bool
	defer func() {
		if routerSelected && !routerRecorded.Load() && selectedEP != nil && s.router != nil {
			s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
		}
	}()

	var lastErr error
	for waitAttempt := 0; waitAttempt <= maxLocalRateLimitWaits; waitAttempt++ {
		var (
			bestEndpoint    *endpointStatus
			shortestWaiting time.Duration
		)

		for _, ep := range endpoints {
			if ctx.Err() != nil {
				return false, false, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			if s.circuitBreakers != nil && !s.circuitBreakers.Allow(ep.endpoint.Provider(), ep.endpoint.Region()) {
				continue
			}

			accepted, waiting, tpmReserved, rlErr := s.checkEndpointRateLimits(ctx, ep, modelOrAlias, estInputTokens)
			if rlErr != nil {
				return false, false, rlErr
			}
			if !accepted {
				if waiting > 0 && (bestEndpoint == nil || waiting < shortestWaiting) {
					bestEndpoint = ep
					shortestWaiting = waiting
				}
				continue
			}

			epCommitted, epErr := s.streamFromSingleEndpoint(
				ctx,
				ep,
				selectedEP,
				&routerRecorded,
				modelOrAlias,
				effectiveReq,
				estInputTokens,
				tpmReserved,
				endpointPath,
				reqStart,
				streamPIIRedact,
				piiMasker,
				sink,
			)
			if epErr == nil {
				return true, true, nil
			}
			if epCommitted {
				// Once bytes have been written to the client, we cannot transparently switch endpoints.
				return true, false, epErr
			}
			var gbErr GuardrailBlockedError
			if errors.As(epErr, &gbErr) {
				return false, false, epErr
			}
			lastErr = epErr
			if ctx.Err() != nil {
				return false, false, RequestTimeoutError{fmt.Errorf("request canceled")}
			}
		}

		if bestEndpoint != nil && shortestWaiting > 0 && waitAttempt < maxLocalRateLimitWaits {
			waitDur := shortestWaiting
			if waitDur > maxLocalRateLimitWait {
				waitDur = maxLocalRateLimitWait
			}
			if sleepErr := sleepWithContext(ctx, waitDur); sleepErr != nil {
				return false, false, RequestTimeoutError{fmt.Errorf("request canceled")}
			}
			continue
		}
		break
	}

	if lastErr != nil {
		return false, false, lastErr
	}
	return false, false, UnavailableError{fmt.Errorf("no available endpoints")}
}

func (s *ModelProxy) streamFromSingleEndpoint(
	ctx context.Context,
	ep *endpointStatus,
	selectedEP *endpointStatus,
	routerRecorded *atomic.Bool,
	modelOrAlias string,
	effectiveReq *openai.ChatCompletionRequest,
	estInputTokens int,
	tpmReserved bool,
	endpointPath string,
	reqStart time.Time,
	streamPIIRedact bool,
	piiMasker *security.PIIMasker,
	sink streamSink,
) (committed bool, err error) {
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	defer attemptCancel()

	spanCtx, span := monitoring.StartGenAISpan(attemptCtx, operationNameFromEndpointPath(endpointPath), ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name)
	defer span.End()

	reqCopy := cloneChatRequestWithModel(effectiveReq, ep.modelStatus.Name)
	streamEnabled := true
	reqCopy.Stream = &streamEnabled

	callStart := time.Now()
	responseCh, errorCh := ep.endpoint.GenerateChatCompletionStream(spanCtx, reqCopy)
	guardrailPipeline := s.getGuardrails()

	var redactor *security.StreamPIIRedactor
	if streamPIIRedact && piiMasker != nil {
		redactor = security.NewStreamPIIRedactor(piiMasker, security.DefaultStreamLookaheadBytes)
	}

	var (
		usageSeen     bool
		observedUsage openai.Usage
		emittedText   strings.Builder
		lastChunkID   string
		lastCreated   int64
	)

	commitStart := func() error {
		if committed {
			return nil
		}
		committed = true
		return sink.WriteStart(executionMeta{
			Provider:        ep.endpoint.Provider(),
			Region:          ep.endpoint.Region(),
			Model:           ep.modelStatus.Name,
			TotalLatency:    time.Since(reqStart),
			UpstreamLatency: time.Since(callStart),
			CostUSD:         0,
			Cache:           cacheStatusBypass,
			Hedged:          false,
		})
	}

	flushRedactor := func() error {
		if redactor == nil {
			return nil
		}
		remaining := redactor.Flush()
		if remaining == "" {
			return nil
		}
		if err := commitStart(); err != nil {
			return err
		}
		remCopy := remaining
		chunk := openai.FinalizeStreamResponse(ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name, &openai.ChatCompletionStreamResponse{
			Id:      lastChunkID,
			Created: lastCreated,
			Choices: []openai.ChoiceDelta{
				{
					Index: 0,
					Delta: openai.MessageDelta{
						Content: &remCopy,
					},
				},
			},
		})
		return sink.WriteChunk(chunk)
	}

	var streamErr error
	// Drain BOTH responseCh and errorCh cleanly: when errorCh closes with nil (common because
	// deferred close(errorCh) often runs before close(responseCh)), set errorCh = nil and keep
	// draining responseCh until it closes so final chunks and usage frames are NEVER dropped.
streamLoop:
	for responseCh != nil || errorCh != nil {
		select {
		case chunk, ok := <-responseCh:
			if !ok {
				responseCh = nil
				continue
			}
			if chunk == nil {
				continue
			}

			if chunk.Usage != nil {
				usageSeen = true
				observedUsage = *chunk.Usage
			}

			// Shallow-copy chunk and Choices slice before finalizing/redacting.
			chunkCopy := *chunk
			if len(chunk.Choices) > 0 {
				chunkCopy.Choices = make([]openai.ChoiceDelta, len(chunk.Choices))
				copy(chunkCopy.Choices, chunk.Choices)
				if chunkCopy.Choices[0].Delta.Content != nil && *chunkCopy.Choices[0].Delta.Content != "" {
					emittedText.WriteString(*chunkCopy.Choices[0].Delta.Content)
				}
			}

			finalized := openai.FinalizeStreamResponse(ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name, &chunkCopy)
			lastChunkID = finalized.Id
			lastCreated = finalized.Created

			if redactor != nil && len(finalized.Choices) > 0 {
				c0 := &finalized.Choices[0]
				hasFinish := c0.FinishReason != nil && *c0.FinishReason != ""
				if c0.Delta.Content != nil && *c0.Delta.Content != "" {
					safe := redactor.Push(*c0.Delta.Content)
					if safe == "" {
						c0.Delta.Content = nil
						if !hasFinish &&
							c0.Delta.Role == nil &&
							c0.Delta.ReasoningContent == nil &&
							c0.Delta.Refusal == nil &&
							len(c0.Delta.ToolCalls) == 0 &&
							c0.Delta.FunctionCall == nil &&
							finalized.Usage == nil {
							// Held in lookahead window; emit once safe or on flush.
							continue
						}
					} else {
						safeCopy := safe
						c0.Delta.Content = &safeCopy
					}
				}
				// Flush buffered lookahead bytes BEFORE emitting finish_reason chunk.
				if hasFinish {
					if flushErr := flushRedactor(); flushErr != nil {
						streamErr = flushErr
						attemptCancel()
						break streamLoop
					}
				}
			}

			// Evaluate PhaseStream guardrails on streaming text chunks cleanly.
			if guardrailPipeline != nil && len(finalized.Choices) > 0 && finalized.Choices[0].Delta.Content != nil && *finalized.Choices[0].Delta.Content != "" {
				safeText, gErr := evaluateStreamGuardrail(ctx, guardrailPipeline, ep.modelStatus.Name, *finalized.Choices[0].Delta.Content)
				if gErr != nil {
					streamErr = gErr
					attemptCancel()
					break streamLoop
				}
				safeCopy := safeText
				finalized.Choices[0].Delta.Content = &safeCopy
			}

			if startErr := commitStart(); startErr != nil {
				streamErr = startErr
				attemptCancel()
				break streamLoop
			}
			if writeErr := sink.WriteChunk(finalized); writeErr != nil {
				streamErr = writeErr
				attemptCancel()
				break streamLoop
			}

		case errVal, ok := <-errorCh:
			if !ok {
				errorCh = nil
				continue
			}
			if errVal != nil {
				streamErr = errVal
				attemptCancel()
				break streamLoop
			}

		case <-ctx.Done():
			streamErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			attemptCancel()
			break streamLoop
		}
	}

	upstreamLatency := time.Since(callStart)
	if ep == selectedEP {
		routerRecorded.Store(true)
	}

	if streamErr != nil {
		if tpmReserved {
			s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
		}
		monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, streamErr)
		var gbErr GuardrailBlockedError
		if errors.As(streamErr, &gbErr) {
			return committed, streamErr
		}
		s.recordRouterOutcome(ep, upstreamLatency, 0, false, streamErr.Error())
		if s.circuitBreakers != nil && isCircuitBreakerFailure(streamErr) {
			s.circuitBreakers.RecordFailure(ep.endpoint.Provider(), ep.endpoint.Region())
		}
		if isRateLimitError(streamErr) {
			s.disableRateLimitedEndpoint(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias))
			return committed, RateLimitError{fmt.Errorf("upstream rate limit exceeded")}
		}
		if ctx.Err() != nil {
			return committed, RequestTimeoutError{fmt.Errorf("request canceled")}
		}
		if s.logger != nil {
			s.logger.Warnw("Streaming endpoint failed",
				"provider", ep.endpoint.Provider(),
				"region", ep.endpoint.Region(),
				"model", ep.modelStatus.Name,
				"error", streamErr,
			)
		}
		return committed, InternalServerError{fmt.Errorf("failed to generate streaming completion")}
	}

	// Flush any remaining buffered text in the streaming PII redactor before terminating.
	if flushErr := flushRedactor(); flushErr != nil {
		if tpmReserved {
			s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
		}
		monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, flushErr)
		s.recordRouterOutcome(ep, upstreamLatency, 0, false, flushErr.Error())
		return committed, InternalServerError{fmt.Errorf("failed to flush streaming response")}
	}

	if !committed {
		if startErr := commitStart(); startErr != nil {
			monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, startErr)
			s.recordRouterOutcome(ep, upstreamLatency, 0, false, startErr.Error())
			return committed, startErr
		}
	}

	if finishErr := sink.WriteFinish(); finishErr != nil {
		monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, finishErr)
		s.recordRouterOutcome(ep, upstreamLatency, 0, false, finishErr.Error())
		return committed, finishErr
	}

	// Compute actual or estimated token usage and cost for billing, router, stats, and Prometheus.
	finalUsage := observedUsage
	if !usageSeen {
		finalUsage.PromptTokens = clampInt32(int64(estInputTokens))
		finalUsage.CompletionTokens = clampInt32(int64(protocol.EstimateTextTokens(emittedText.String())))
		finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
	} else if finalUsage.TotalTokens == 0 {
		finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
	}

	var cachedToks, reasoningToks int64
	if finalUsage.PromptTokensDetails != nil {
		cachedToks = int64(finalUsage.PromptTokensDetails.CachedTokens)
	}
	if finalUsage.CompletionTokensDetails != nil {
		reasoningToks = int64(finalUsage.CompletionTokensDetails.ReasoningTokens)
	}

	calculatedCost := cost.CalculateChatCost(ep.modelStatus.Name, finalUsage)
	if tpmReserved {
		s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, int(finalUsage.TotalTokens))
	}

	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(ep.endpoint.Provider(), ep.endpoint.Region())
	}
	monitoring.RecordGenAISpanResult(span, finalUsage.PromptTokens, finalUsage.CompletionTokens, clampInt32(cachedToks), calculatedCost, nil)

	streamMeta := executionMeta{
		Provider:        ep.endpoint.Provider(),
		Region:          ep.endpoint.Region(),
		Model:           ep.modelStatus.Name,
		ResponseID:      lastChunkID,
		TotalLatency:    time.Since(reqStart),
		UpstreamLatency: upstreamLatency,
		CostUSD:         calculatedCost,
		Cache:           cacheStatusBypass,
		Hedged:          false,
		Streamed:        true,
		InputTokens:     int64(finalUsage.PromptTokens),
		OutputTokens:    int64(finalUsage.CompletionTokens),
		CachedTokens:    cachedToks,
		ReasoningTokens: reasoningToks,
		TotalTokens:     int64(finalUsage.TotalTokens),
	}
	s.recordRouterOutcome(ep, upstreamLatency, calculatedCost, true, "")
	s.recordInferenceOutcome(ctx, endpointPath, "POST", 200, streamMeta, "")
	s.recordGeneration(ctx, lastChunkID, streamMeta)

	return true, nil
}

func (s *ModelProxy) cachedResponse(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	cacheKey, err := generateCacheKey(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("failed to build cache key: %w", err)
	}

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
