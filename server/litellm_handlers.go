package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
)

// HandleListModels implements GET /v1/models with tenant-scoped model allowlist filtering.
func (s *ModelProxy) HandleListModels(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	vk, hasVK := auth.IdentityFromContext(httpRequest.Context()).VirtualKey()

	models := s.enumerateConfiguredModels()
	filtered := make([]openai.ModelObject, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		filtered = append(filtered, m)
	}

	if err := writeJSON(httpResponse, openai.ModelListResponse{
		Object: "list",
		Data:   filtered,
	}); err != nil {
		s.logger.Errorw("Failed to encode model list response", "error", err)
	}
}

// HandleGetModel implements GET /v1/models/{id} with tenant-scoped model allowlist enforcement.
func (s *ModelProxy) HandleGetModel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	rawID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/models/")
	if decoded, err := url.PathUnescape(rawID); err == nil {
		rawID = decoded
	}
	modelID := strings.TrimSpace(rawID)
	if modelID == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model_id", "Model ID is required")
		return
	}

	modelObj, found := s.findConfiguredModel(modelID)
	if !found {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
		return
	}

	if vk, ok := auth.IdentityFromContext(httpRequest.Context()).VirtualKey(); ok {
		if !virtualKeyAllowsModel(vk, modelObj.ID, modelObj.OwnedBy) && !virtualKeyAllowsModel(vk, modelID, modelObj.OwnedBy) {
			protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
			return
		}
	}

	if err := writeJSON(httpResponse, modelObj); err != nil {
		s.logger.Errorw("Failed to encode model object response", "error", err)
	}
}

func enrichModelMetadata(obj openai.ModelObject) openai.ModelObject {
	pricing, err := cost.GetModelPricingForProvider(obj.OwnedBy, obj.ID)
	if err != nil {
		return obj
	}
	obj.ContextLength = pricing.ContextWindow
	obj.MaxOutputTokens = pricing.MaxOutputTokens
	if pricing.InputTokenPrice > 0 || pricing.OutputTokenPrice > 0 || pricing.CachedInputTokenCost > 0 {
		obj.Pricing = &openai.ModelPricingInfo{
			Prompt:     pricing.InputTokenPrice,
			Completion: pricing.OutputTokenPrice,
			CachedRead: pricing.CachedInputTokenCost,
		}
	}
	return obj
}

func (s *ModelProxy) enumerateConfiguredModels() []openai.ModelObject {
	s.mutex.RLock()
	created := s.startedAt.Unix()
	if created <= 0 {
		created = time.Now().Unix()
	}

	byID := make(map[string]openai.ModelObject)
	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		for _, m := range models {
			if m == nil || strings.TrimSpace(m.Name) == "" {
				continue
			}
			if _, exists := byID[m.Name]; !exists {
				byID[m.Name] = enrichModelMetadata(openai.ModelObject{
					ID:      m.Name,
					Object:  "model",
					Created: created,
					OwnedBy: providerName,
				})
			}
		}
		return false
	})
	s.mutex.RUnlock()

	result := make([]openai.ModelObject, 0, len(byID))
	for _, m := range byID {
		result = append(result, m)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})
	return result
}

func (s *ModelProxy) findConfiguredModel(modelID string) (openai.ModelObject, bool) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	created := s.startedAt.Unix()
	if created <= 0 {
		created = time.Now().Unix()
	}

	var matched openai.ModelObject
	found := false

	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		for _, m := range models {
			if m == nil {
				continue
			}
			if m.Name == modelID || providerName+"/"+m.Name == modelID {
				matched = enrichModelMetadata(openai.ModelObject{
					ID:      m.Name,
					Object:  "model",
					Created: created,
					OwnedBy: providerName,
				})
				found = true
				return true
			}
			for _, alias := range m.OtherNames {
				if alias == modelID || providerName+"/"+alias == modelID {
					matched = enrichModelMetadata(openai.ModelObject{
						ID:      alias,
						Object:  "model",
						Created: created,
						OwnedBy: providerName,
					})
					found = true
					return true
				}
			}
		}
		return false
	})

	return matched, found
}

// anthropicStreamSink translates OpenAI stream chunks into native Anthropic SSE frames.
type anthropicStreamSink struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	translator *protocol.AnthropicStreamTranslator
}

func (s *anthropicStreamSink) writeFrames(frames [][]byte) error {
	for _, f := range frames {
		if len(f) == 0 {
			continue
		}
		if _, err := s.w.Write(f); err != nil {
			return err
		}
	}
	s.flusher.Flush()
	return nil
}

func (s *anthropicStreamSink) WriteStart(meta executionMeta) error {
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache, no-store")
	s.w.Header().Set("Connection", "keep-alive")
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	return s.writeFrames(s.translator.StartFrames())
}

func (s *anthropicStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	frames := s.translator.TranslateChunk(chunk)
	if len(frames) == 0 {
		return nil
	}
	return s.writeFrames(frames)
}

func (s *anthropicStreamSink) WriteFinish() error {
	return s.writeFrames(s.translator.FinishFrames())
}

func (s *anthropicStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	payload, marshalErr := json.Marshal(protocol.AnthropicErrorEnvelope{
		Type: "error",
		Error: protocol.AnthropicErrorDetail{
			Type:    ce.anthropicType,
			Message: ce.message,
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`)
	}
	_, _ = fmt.Fprintf(s.w, "event: error\ndata: %s\n\n", payload)
	s.flusher.Flush()
}

// HandleMessages implements the native Anthropic Messages API (POST /v1/messages),
// supporting both synchronous and streaming execution with Anthropic-native JSON errors.
func (s *ModelProxy) HandleMessages(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Anthropic messages request body", "error", err)
		writeAnthropicBodyReadError(httpResponse, err)
		return
	}

	var anthReq protocol.AnthropicMessagesRequest
	if err := json.Unmarshal(bodyBytes, &anthReq); err != nil {
		s.logger.Warnw("Invalid Anthropic messages request JSON", "error", err)
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
		return
	}

	chatReq, err := protocol.AnthropicToOpenAI(&anthReq)
	if err != nil {
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	if anthReq.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteAnthropicError(httpResponse, http.StatusInternalServerError, "api_error", "Streaming unsupported")
			return
		}
		estInput := clampInt32(int64(protocol.EstimateChatTokens(chatReq)))
		sink := &anthropicStreamSink{
			w:          httpResponse,
			flusher:    flusher,
			translator: protocol.NewAnthropicStreamTranslator("", anthReq.Model, estInput),
		}
		committed, streamErr := s.executeChatStream(httpRequest.Context(), chatReq, "/v1/messages", sink)
		if streamErr != nil && !committed {
			handleAnthropicError(httpResponse, streamErr)
		}
		return
	}

	chatResp, meta, err := s.executeChatCompletion(httpRequest.Context(), chatReq, "/v1/messages")
	if err != nil {
		handleAnthropicError(httpResponse, err)
		return
	}

	anthResp := protocol.OpenAIToAnthropic(chatResp, anthReq.Model)
	if anthResp != nil && anthResp.ID != "" && anthResp.ID != chatResp.Id {
		s.recordGeneration(httpRequest.Context(), anthResp.ID, meta)
	}
	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, anthResp); err != nil {
		s.logger.Errorw("Failed to encode Anthropic messages response", "error", err)
	}
}

// HandleMessagesCountTokens implements POST /v1/messages/count_tokens.
func (s *ModelProxy) HandleMessagesCountTokens(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Anthropic count_tokens request body", "error", err)
		writeAnthropicBodyReadError(httpResponse, err)
		return
	}

	var req protocol.AnthropicCountTokensRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid Anthropic count_tokens request JSON", "error", err)
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
		return
	}

	resp, err := protocol.AnthropicCountTokens(&req)
	if err != nil {
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	if err := writeJSON(httpResponse, resp); err != nil {
		s.logger.Errorw("Failed to encode Anthropic count_tokens response", "error", err)
	}
}

// responsesStreamSink translates OpenAI stream chunks into OpenAI Responses API SSE frames.
type responsesStreamSink struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	translator *protocol.ResponsesStreamTranslator
	onComplete func(resp *protocol.ResponsesResponse)
}

func (s *responsesStreamSink) writeFrames(frames [][]byte) error {
	for _, f := range frames {
		if len(f) == 0 {
			continue
		}
		if _, err := s.w.Write(f); err != nil {
			return err
		}
	}
	s.flusher.Flush()
	return nil
}

func (s *responsesStreamSink) WriteStart(meta executionMeta) error {
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache, no-store")
	s.w.Header().Set("Connection", "keep-alive")
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	return s.writeFrames(s.translator.StartFrames())
}

func (s *responsesStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	frames := s.translator.TranslateChunk(chunk)
	if len(frames) == 0 {
		return nil
	}
	return s.writeFrames(frames)
}

func (s *responsesStreamSink) WriteFinish() error {
	frames := s.translator.FinishFrames()
	if err := s.writeFrames(frames); err != nil {
		return err
	}
	if s.onComplete != nil {
		if completed := extractCompletedResponsesPayload(frames); completed != nil {
			s.onComplete(completed)
		}
	}
	return nil
}

func extractCompletedResponsesPayload(frames [][]byte) *protocol.ResponsesResponse {
	for i := len(frames) - 1; i >= 0; i-- {
		for _, line := range strings.Split(string(frames[i]), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var env struct {
				Type     string                      `json:"type"`
				Response *protocol.ResponsesResponse `json:"response"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &env); err == nil && env.Response != nil && env.Type == "response.completed" {
				return env.Response
			}
		}
	}
	return nil
}

func assistantMessageFromResponsesResponse(resp *protocol.ResponsesResponse) (openai.Message, bool) {
	if resp == nil {
		return openai.Message{}, false
	}
	msg := openai.Message{Role: "assistant"}
	if resp.OutputText != "" {
		txt := resp.OutputText
		msg.Content = &openai.MessageContent{String: &txt}
	}
	for _, item := range resp.Output {
		if item.Type == "function_call" && item.Name != "" {
			msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{
				Id:   item.CallID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      item.Name,
					Arguments: item.Arguments,
				},
			})
		}
	}
	if msg.Content == nil && len(msg.ToolCalls) == 0 {
		return openai.Message{}, false
	}
	return msg, true
}

func (s *responsesStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	payload, marshalErr := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    ce.openAIType,
			"code":    ce.openAICode,
			"message": ce.message,
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"type":"error","error":{"type":"server_error","code":"internal_error","message":"Internal server error"}}`)
	}
	_, _ = fmt.Fprintf(s.w, "event: error\ndata: %s\n\n", payload)
	s.flusher.Flush()
}

// HandleResponses implements the OpenAI Responses API (POST /v1/responses),
// supporting synchronous, streaming, and stateful previous_response_id continuation.
func (s *ModelProxy) HandleResponses(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Responses API request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var respReq protocol.ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &respReq); err != nil {
		s.logger.Warnw("Invalid Responses API request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	shouldStore := respReq.Store == nil || *respReq.Store

	var chatReq *openai.ChatCompletionRequest
	if prevID := strings.TrimSpace(respReq.PreviousResponseID); prevID != "" {
		prior, ok := s.getResponseStore().GetResponse(prevID, ownerID, isMaster)
		if !ok || prior == nil {
			protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Previous response not found")
			return
		}
		chatReq, err = protocol.ResponsesToChatWithHistory(&respReq, prior.Messages)
	} else {
		chatReq, err = protocol.ResponsesToChat(&respReq)
	}
	if err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	if respReq.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
			return
		}
		sink := &responsesStreamSink{
			w:          httpResponse,
			flusher:    flusher,
			translator: protocol.NewResponsesStreamTranslator("", respReq.Model),
			onComplete: func(completed *protocol.ResponsesResponse) {
				if !shouldStore || completed == nil {
					return
				}
				history := make([]openai.Message, 0, len(chatReq.Messages)+1)
				history = append(history, chatReq.Messages...)
				if assistantMsg, ok := assistantMessageFromResponsesResponse(completed); ok {
					history = append(history, assistantMsg)
				}
				s.getResponseStore().SaveResponse(protocol.StoredResponse{
					Response:  completed,
					Messages:  history,
					OwnerID:   ownerID,
					CreatedAt: time.Now(),
				})
			},
		}
		committed, streamErr := s.executeChatStream(httpRequest.Context(), chatReq, "/v1/responses", sink)
		if streamErr != nil && !committed {
			handleError(httpResponse, streamErr)
		}
		return
	}

	chatResp, meta, err := s.executeChatCompletion(httpRequest.Context(), chatReq, "/v1/responses")
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	responsesResp := protocol.ChatToResponses(chatResp, &respReq)
	if shouldStore && responsesResp != nil {
		history := make([]openai.Message, 0, len(chatReq.Messages)+1)
		history = append(history, chatReq.Messages...)
		if len(chatResp.Choices) > 0 {
			history = append(history, chatResp.Choices[0].Message)
		}
		s.getResponseStore().SaveResponse(protocol.StoredResponse{
			Response:  responsesResp,
			Messages:  history,
			OwnerID:   ownerID,
			CreatedAt: time.Now(),
		})
	}
	if responsesResp != nil && responsesResp.ID != "" {
		s.recordGeneration(httpRequest.Context(), responsesResp.ID, meta)
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, responsesResp); err != nil {
		s.logger.Errorw("Failed to encode Responses API response", "error", err)
	}
}

// HandleGetResponse implements GET /v1/responses/{id} with strict tenant isolation.
func (s *ModelProxy) HandleGetResponse(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	responseID := strings.TrimSpace(strings.TrimPrefix(httpRequest.URL.Path, "/v1/responses/"))
	if responseID == "" || strings.Contains(responseID, "/") {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	stored, ok := s.getResponseStore().GetResponse(responseID, ownerID, isMaster)
	if !ok || stored == nil || stored.Response == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	if err := writeJSON(httpResponse, stored.Response); err != nil {
		s.logger.Errorw("Failed to encode stored response", "error", err)
	}
}

// HandleDeleteResponse implements DELETE /v1/responses/{id} with strict tenant isolation.
func (s *ModelProxy) HandleDeleteResponse(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodDelete {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	responseID := strings.TrimSpace(strings.TrimPrefix(httpRequest.URL.Path, "/v1/responses/"))
	if responseID == "" || strings.Contains(responseID, "/") {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	if !s.getResponseStore().DeleteResponse(responseID, ownerID, isMaster) {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	if err := writeJSON(httpResponse, map[string]any{
		"id":      responseID,
		"object":  "response.deleted",
		"deleted": true,
	}); err != nil {
		s.logger.Errorw("Failed to encode delete response payload", "error", err)
	}
}

// HandleGetGeneration implements GET /v1/generation?id=... (OpenRouter parity)
// returning tenant-scoped provider attribution, token breakdown, latency, and cost.
func (s *ModelProxy) HandleGetGeneration(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	genID := strings.TrimSpace(httpRequest.URL.Query().Get("id"))
	if genID == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_generation_id", "Query parameter 'id' is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	rec, ok := s.getResponseStore().GetGeneration(genID, ownerID, isMaster)
	if !ok || rec == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "generation_not_found", "Generation record not found")
		return
	}

	if err := writeJSON(httpResponse, rec); err != nil {
		s.logger.Errorw("Failed to encode generation record response", "error", err)
	}
}

// HandleCompletions implements the legacy OpenAI Text Completions API (POST /v1/completions).
// When the selected endpoint implements provider.TextCompletionEndpoint, it is invoked natively;
// otherwise the prompt is seamlessly adapted through GenerateChatCompletion.
func (s *ModelProxy) HandleCompletions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read completions request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.LegacyCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid completions request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}

	promptText, err := req.PromptText()
	if err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_prompt", sanitizePublicErrorMessage(err.Error(), "Prompt is required"))
		return
	}

	estTokens := protocol.EstimateTextTokens(promptText)

	completionResp, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.LegacyCompletionResponse]{
		EndpointPath:    "/v1/completions",
		RawModel:        req.Model,
		EstimatedTokens: estTokens,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.LegacyCompletionResponse], error) {
			if textEP, ok := ep.endpoint.(provider.TextCompletionEndpoint); ok {
				reqCopy := req
				reqCopy.Model = resolvedModel
				resp, callErr := textEP.GenerateCompletion(callCtx, &reqCopy)
				if callErr != nil {
					return endpointCallResult[*openai.LegacyCompletionResponse]{}, callErr
				}
				if resp == nil {
					return endpointCallResult[*openai.LegacyCompletionResponse]{}, fmt.Errorf("empty text completion response")
				}
				totalTokens := int64(resp.Usage.TotalTokens)
				if totalTokens == 0 {
					totalTokens = int64(resp.Usage.PromptTokens + resp.Usage.CompletionTokens)
				}
				return endpointCallResult[*openai.LegacyCompletionResponse]{
					Value:        resp,
					InputTokens:  int64(resp.Usage.PromptTokens),
					OutputTokens: int64(resp.Usage.CompletionTokens),
					TotalTokens:  totalTokens,
					CostUSD:      cost.CalculateChatCost(resolvedModel, resp.Usage),
				}, nil
			}

			// Transparently adapt prompt to ChatCompletionRequest for chat-only providers.
			promptCopy := promptText
			chatReq := &openai.ChatCompletionRequest{
				Model: resolvedModel,
				Messages: []openai.Message{
					{
						Role: "user",
						Content: &openai.MessageContent{
							String: &promptCopy,
						},
					},
				},
				MaxTokens:        req.MaxTokens,
				Temperature:      req.Temperature,
				TopP:             req.TopP,
				CandidateCount:   req.N,
				StopSequences:    req.Stop,
				PresencePenalty:  req.PresencePenalty,
				FrequencyPenalty: req.FrequencyPenalty,
				Seed:             req.Seed,
				User:             req.User,
			}

			chatResp, callErr := ep.endpoint.GenerateChatCompletion(callCtx, chatReq)
			if callErr != nil {
				return endpointCallResult[*openai.LegacyCompletionResponse]{}, callErr
			}
			if chatResp == nil {
				return endpointCallResult[*openai.LegacyCompletionResponse]{}, fmt.Errorf("empty chat completion response")
			}

			adapted := chatToLegacyCompletion(chatResp, resolvedModel)
			totalTokens := int64(adapted.Usage.TotalTokens)
			if totalTokens == 0 {
				totalTokens = int64(adapted.Usage.PromptTokens + adapted.Usage.CompletionTokens)
			}
			return endpointCallResult[*openai.LegacyCompletionResponse]{
				Value:        adapted,
				InputTokens:  int64(adapted.Usage.PromptTokens),
				OutputTokens: int64(adapted.Usage.CompletionTokens),
				TotalTokens:  totalTokens,
				CostUSD:      cost.CalculateChatCost(resolvedModel, adapted.Usage),
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, completionResp); err != nil {
		s.logger.Errorw("Failed to encode completions response", "error", err)
	}
}

func chatToLegacyCompletion(chatResp *openai.ChatCompletionResponse, fallbackModel string) *openai.LegacyCompletionResponse {
	id := chatResp.Id
	if id == "" {
		id = fmt.Sprintf("cmpl-%d", time.Now().UnixNano())
	} else if strings.HasPrefix(id, "chatcmpl-") {
		id = "cmpl-" + strings.TrimPrefix(id, "chatcmpl-")
	}
	created := chatResp.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	model := chatResp.Model
	if model == "" {
		model = fallbackModel
	}

	choices := make([]openai.LegacyCompletionChoice, 0, len(chatResp.Choices))
	for _, ch := range chatResp.Choices {
		text := ""
		if ch.Message.Content != nil {
			if ch.Message.Content.String != nil {
				text = *ch.Message.Content.String
			} else {
				var sb strings.Builder
				for _, part := range ch.Message.Content.Parts {
					if part.HasText() {
						sb.WriteString(part.GetText())
					}
				}
				text = sb.String()
			}
		}
		var finishReason *string
		if ch.FinishReason != "" {
			fr := ch.FinishReason
			finishReason = &fr
		}
		choices = append(choices, openai.LegacyCompletionChoice{
			Text:         text,
			Index:        ch.Index,
			Logprobs:     nil,
			FinishReason: finishReason,
		})
	}

	return &openai.LegacyCompletionResponse{
		ID:                id,
		Object:            "text_completion",
		Created:           created,
		Model:             model,
		SystemFingerprint: chatResp.SystemFingerprint,
		Choices:           choices,
		Usage:             chatResp.Usage,
	}
}

// HandleRerank implements POST /v1/rerank routing to providers implementing provider.RerankEndpoint.
func (s *ModelProxy) HandleRerank(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read rerank request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.RerankRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid rerank request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}
	if strings.TrimSpace(req.Query) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_query", "Query is required")
		return
	}
	if len(req.Documents) == 0 {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_documents", "Documents are required")
		return
	}

	estTokens := protocol.EstimateTextTokens(req.Query)
	for _, doc := range req.Documents {
		estTokens += protocol.EstimateTextTokens(doc.Text)
	}

	rerankResp, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.RerankResponse]{
		EndpointPath:    "/v1/rerank",
		RawModel:        req.Model,
		EstimatedTokens: estTokens,
		FilterEndpoint: func(ep *endpointStatus) bool {
			_, ok := ep.endpoint.(provider.RerankEndpoint)
			return ok
		},
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.RerankResponse], error) {
			rerankEP, ok := ep.endpoint.(provider.RerankEndpoint)
			if !ok {
				return endpointCallResult[*openai.RerankResponse]{}, fmt.Errorf("endpoint does not support rerank")
			}
			reqCopy := req
			reqCopy.Model = resolvedModel
			resp, callErr := rerankEP.Rerank(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.RerankResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.RerankResponse]{}, fmt.Errorf("empty rerank response")
			}
			calcCost := cost.CalculateRerankCost(ep.endpoint.Provider(), resolvedModel, 1)
			var totalTokens int64
			if resp.Usage != nil && resp.Usage.TotalTokens > 0 {
				totalTokens = int64(resp.Usage.TotalTokens)
			} else {
				totalTokens = int64(estTokens)
			}
			return endpointCallResult[*openai.RerankResponse]{
				Value:       resp,
				InputTokens: totalTokens,
				TotalTokens: totalTokens,
				CostUSD:     calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, rerankResp); err != nil {
		s.logger.Errorw("Failed to encode rerank response", "error", err)
	}
}

// Batch API handlers (/v1/batches) with tenant isolation via files.Scope + persisted batchOwners.

func (s *ModelProxy) selectBatchEndpoints() []provider.BatchEndpoint {
	endpoints := s.snapshotEndpoints()
	batchEPs := make([]provider.BatchEndpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		if batchEP, ok := ep.(provider.BatchEndpoint); ok {
			batchEPs = append(batchEPs, batchEP)
		}
	}
	return batchEPs
}

// HandleBatchesCreate implements POST /v1/batches with tenant-scoped input file validation.
func (s *ModelProxy) HandleBatchesCreate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read batch create request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	var req openai.CreateBatchRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid batch create request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.InputFileID) == "" || strings.TrimSpace(req.Endpoint) == "" || strings.TrimSpace(req.CompletionWindow) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "input_file_id, endpoint, and completion_window are required")
		return
	}

	// Verify input_file_id belongs to caller's scope when fileManager is configured.
	if s.fileManager != nil {
		if _, err := s.retrieveFile(httpRequest.Context(), req.InputFileID); err != nil {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "file_not_found", "Input file not found")
			return
		}
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	batch, err := batchEPs[0].CreateBatch(httpRequest.Context(), &req)
	if err != nil {
		s.logger.Warnw("Failed to create batch job", "error", err)
		handleError(httpResponse, err)
		return
	}

	if batch != nil {
		s.getBatchOwners().RecordWithOwner(batch.ID, scope, ownerID)
	}

	if err := writeJSON(httpResponse, batch); err != nil {
		s.logger.Errorw("Failed to encode batch create response", "error", err)
	}
}

// HandleBatchesList implements GET /v1/batches filtered strictly to caller's tenant scope.
func (s *ModelProxy) HandleBatchesList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	query := httpRequest.URL.Query()
	var after *string
	var limit *int32
	if afterParam := query.Get("after"); afterParam != "" {
		after = &afterParam
	}
	if limitParam := query.Get("limit"); limitParam != "" {
		var limitInt int32
		if _, err := fmt.Sscanf(limitParam, "%d", &limitInt); err == nil {
			limit = &limitInt
		}
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	listResp, err := batchEPs[0].ListBatches(httpRequest.Context(), after, limit)
	if err != nil {
		s.logger.Warnw("Failed to list batches", "error", err)
		handleError(httpResponse, err)
		return
	}

	filtered := *listResp
	filtered.Data = s.getBatchOwners().FilterBatches(listResp.Data, scope)

	if err := writeJSON(httpResponse, &filtered); err != nil {
		s.logger.Errorw("Failed to encode batch list response", "error", err)
	}
}

// HandleBatchesGet implements GET /v1/batches/{id} with tenant ownership enforcement.
func (s *ModelProxy) HandleBatchesGet(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 4 || pathParts[3] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_batch_id", "Batch ID required")
		return
	}
	batchID := pathParts[3]

	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	for _, ep := range batchEPs {
		batch, err := ep.GetBatch(httpRequest.Context(), batchID)
		if err == nil {
			if writeErr := writeJSON(httpResponse, batch); writeErr != nil {
				s.logger.Errorw("Failed to encode batch response", "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(httpResponse, RequestTimeoutError{err})
			return
		}
	}

	handleError(httpResponse, NotFoundError{fmt.Errorf("batch not found: %s", batchID)})
}

// HandleBatchesCancel implements POST /v1/batches/{id}/cancel with tenant ownership enforcement.
func (s *ModelProxy) HandleBatchesCancel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope := s.fileScope(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	pathParts := strings.Split(httpRequest.URL.Path, "/")
	if len(pathParts) < 5 || pathParts[3] == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_batch_id", "Batch ID required")
		return
	}
	batchID := pathParts[3]

	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	for _, ep := range batchEPs {
		batch, err := ep.CancelBatch(httpRequest.Context(), batchID)
		if err == nil {
			if writeErr := writeJSON(httpResponse, batch); writeErr != nil {
				s.logger.Errorw("Failed to encode batch cancel response", "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(httpResponse, RequestTimeoutError{err})
			return
		}
	}

	handleError(httpResponse, NotFoundError{fmt.Errorf("failed to cancel batch: %s", batchID)})
}

// tokenCountResponseWithWindow augments openai.TokenCountResponse with context window metadata.
type tokenCountResponseWithWindow struct {
	*openai.TokenCountResponse
	ContextWindow   int  `json:"context_window,omitempty"`
	RemainingTokens int  `json:"remaining_tokens,omitempty"`
	ExceedsWindow   bool `json:"exceeds_window,omitempty"`
}

// HandleCountTokens implements POST /v1/tokens/count with context window metadata.
func (s *ModelProxy) HandleCountTokens(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read token count request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.TokenCountRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid token count request JSON", "error", err)
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	res, err := protocol.CountTokens(&req)
	if err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	prov, _, bareModel, parseErr := parseModelIdentifier(res.Model)
	if parseErr != nil {
		bareModel = res.Model
	}
	cw := protocol.EstimateContextWindow(prov, bareModel, int(res.InputTokens))

	out := tokenCountResponseWithWindow{
		TokenCountResponse: res,
		ContextWindow:      cw.ContextWindow,
		RemainingTokens:    cw.RemainingTokens,
		ExceedsWindow:      cw.ExceedsWindow,
	}

	if err := writeJSON(httpResponse, out); err != nil {
		s.logger.Errorw("Failed to encode token count response", "error", err)
	}
}

// Operational endpoints: /healthz, /readyz, /health, /metrics

// HandleHealthz implements Kubernetes liveness probe (GET /healthz).
func (s *ModelProxy) HandleHealthz(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	_ = writeJSON(httpResponse, map[string]string{"status": "ok"})
}

// HandleReadyz implements Kubernetes readiness probe (GET /readyz).
// Returns 200 if at least one endpoint is registered or configured; 503 otherwise.
func (s *ModelProxy) HandleReadyz(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	activeCount := len(s.endpoints)
	configuredCount := 0
	s.endpointStatus.ForEach(func(_ string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, _ []*ogem.SupportedModel) bool {
		configuredCount++
		return false
	})
	s.mutex.RUnlock()

	if activeCount > 0 || configuredCount > 0 {
		_ = writeJSON(httpResponse, map[string]any{
			"status":               "ready",
			"endpoints":            activeCount,
			"configured_endpoints": configuredCount,
		})
		return
	}

	httpResponse.Header().Set("Content-Type", "application/json")
	httpResponse.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(httpResponse).Encode(map[string]any{
		"status":    "not_ready",
		"endpoints": 0,
	})
}

// HandleHealth implements GET /health returning a non-sensitive component health summary.
func (s *ModelProxy) HandleHealth(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	activeEndpoints := len(s.endpoints)
	metricsEnabled := s.monitor != nil
	cacheEnabled := s.cacheManager != nil
	hedgingEnabled := s.hedgeExecutor != nil && s.hedgeExecutor.Policy().Enabled
	startedAt := s.startedAt
	s.mutex.RUnlock()

	uptime := time.Duration(0)
	if !startedAt.IsZero() {
		uptime = time.Since(startedAt).Round(time.Second)
	}

	routingStrategy := ""
	if s.router != nil {
		routingStrategy = string(s.router.HealthSnapshot().Strategy)
	}

	payload := map[string]any{
		"status":           "ok",
		"uptime":           uptime.String(),
		"endpoints":        activeEndpoints,
		"metrics_enabled":  metricsEnabled,
		"cache_enabled":    cacheEnabled,
		"hedging_enabled":  hedgingEnabled,
		"routing_strategy": routingStrategy,
	}
	if s.circuitBreakers != nil {
		payload["circuit_breakers"] = s.circuitBreakers.Snapshot()
	}

	_ = writeJSON(httpResponse, payload)
}

// HandleMetrics implements GET /metrics serving Prometheus exposition metrics.
func (s *ModelProxy) HandleMetrics(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.monitor == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "metrics_disabled", "Prometheus metrics are disabled")
		return
	}
	handler := s.monitor.GetPrometheusHandler()
	if handler == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "metrics_disabled", "Prometheus metrics handler unavailable")
		return
	}
	handler.ServeHTTP(httpResponse, httpRequest)
}
