package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/vertex"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
)

var fallbackRespIDSeq atomic.Uint64

func generateResponseID() string {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("resp_%024x", fallbackRespIDSeq.Add(1))
	}
	return "resp_" + hex.EncodeToString(buf[:])
}

func (s *ModelProxy) registerInflightResponse(id, ownerID, model string, cancel context.CancelFunc) {
	if s == nil || id == "" || cancel == nil {
		return
	}
	s.inflightRespMu.Lock()
	if s.inflightResps == nil {
		s.inflightResps = make(map[string]*inflightResponse)
	}
	s.inflightResps[id] = &inflightResponse{
		ownerID: ownerID,
		cancel:  cancel,
		model:   model,
	}
	s.inflightRespMu.Unlock()
}

func (s *ModelProxy) unregisterInflightResponse(id string) {
	if s == nil || id == "" {
		return
	}
	s.inflightRespMu.Lock()
	delete(s.inflightResps, id)
	s.inflightRespMu.Unlock()
}

func (s *ModelProxy) cancelInflightResponse(id, callerOwnerID string, isMaster bool) (*inflightResponse, bool) {
	if s == nil || id == "" {
		return nil, false
	}
	s.inflightRespMu.Lock()
	entry, ok := s.inflightResps[id]
	if ok && (isMaster || entry.ownerID == callerOwnerID) {
		delete(s.inflightResps, id)
		s.inflightRespMu.Unlock()
		entry.cancel()
		return entry, true
	}
	s.inflightRespMu.Unlock()
	return nil, false
}

// extractRawResponseInputItems captures turn input items as JSON objects for
// GET /v1/responses/{id}/input_items persistence.
func extractRawResponseInputItems(req *protocol.ResponsesRequest) []json.RawMessage {
	if req == nil || req.Input.IsZero() {
		return nil
	}
	if len(req.Input.Items) > 0 {
		items := make([]json.RawMessage, 0, len(req.Input.Items))
		for i, item := range req.Input.Items {
			raw, err := json.Marshal(item)
			if err != nil {
				continue
			}
			var obj map[string]any
			if unmarshalErr := json.Unmarshal(raw, &obj); unmarshalErr == nil {
				if _, hasID := obj["id"]; !hasID {
					obj["id"] = fmt.Sprintf("item_%d", i+1)
					if enriched, mErr := json.Marshal(obj); mErr == nil {
						raw = enriched
					}
				}
			}
			items = append(items, json.RawMessage(raw))
		}
		return items
	}
	if req.Input.IsText || req.Input.Text != "" {
		raw, err := json.Marshal(map[string]any{
			"id":   "item_1",
			"type": "message",
			"role": "user",
			"content": []map[string]any{
				{
					"type": "input_text",
					"text": req.Input.Text,
				},
			},
		})
		if err == nil {
			return []json.RawMessage{json.RawMessage(raw)}
		}
	}
	return nil
}

func extractJSONObjectID(raw json.RawMessage) string {
	var env struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &env); err == nil {
		return env.ID
	}
	return ""
}

func needsNativeResponsesPassthrough(req *protocol.ResponsesRequest) bool {
	if req == nil {
		return false
	}
	if req.Background != nil && *req.Background {
		return true
	}
	for _, t := range req.Tools {
		switch strings.ToLower(strings.TrimSpace(t.Type)) {
		case "code_interpreter", "file_search", "shell", "apply_patch", "mcp":
			return true
		}
	}
	return false
}

func (s *ModelProxy) findNativeResponsesEndpoint(model string) (*endpointStatus, provider.ResponsesEndpoint) {
	resolved := s.resolveModelAlias(strings.TrimSpace(model))
	if resolved == "" {
		return nil, nil
	}
	prov, reg, modelOrAlias, err := s.resolveModelIdentifier(resolved)
	if err != nil {
		return nil, nil
	}
	endpoints, err := s.sortedEndpoints(prov, reg, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		return nil, nil
	}
	for _, ep := range endpoints {
		if respEP, ok := unwrapEndpoint(ep.endpoint).(provider.ResponsesEndpoint); ok {
			return ep, respEP
		}
	}
	return nil, nil
}

func rewriteJSONTopLevelModel(bodyBytes []byte, resolvedModel string) []byte {
	if resolvedModel == "" {
		return bodyBytes
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &obj); err != nil {
		return bodyBytes
	}
	encodedModel, err := json.Marshal(resolvedModel)
	if err != nil {
		return bodyBytes
	}
	obj["model"] = json.RawMessage(encodedModel)
	updated, err := json.Marshal(obj)
	if err != nil {
		return bodyBytes
	}
	return updated
}

// handleNativeResponsesPassthrough proxies OpenAI-hosted Responses API features
// (code_interpreter, file_search, shell, apply_patch, mcp, background: true)
// directly to a provider implementing provider.ResponsesEndpoint while still
// enforcing virtual-key allowlists, tenant admission, quota reservation, guardrails,
// response storage, and generation attribution.
func (s *ModelProxy) handleNativeResponsesPassthrough(
	ctx context.Context,
	w http.ResponseWriter,
	reqStart time.Time,
	bodyBytes []byte,
	respReq *protocol.ResponsesRequest,
	ep *endpointStatus,
	respEP provider.ResponsesEndpoint,
	ownerID string,
	shouldStore bool,
	prevID string,
	turnInputs []openai.Message,
	rawInputItems []json.RawMessage,
) {
	resolvedModel := ep.modelStatus.Name
	if resolvedModel == "" {
		resolvedModel = s.resolveModelAlias(strings.TrimSpace(respReq.Model))
	}

	// Enforce virtual-key allowlist & pre-call guardrails before dispatching upstream.
	if err := s.validateVirtualKeyForModel(ctx, respReq.Model); err != nil {
		handleError(w, err)
		return
	}
	if resolvedModel != respReq.Model {
		if err := s.validateVirtualKeyForModel(ctx, resolvedModel); err != nil {
			handleError(w, err)
			return
		}
	}

	estTokens := protocol.EstimateTextTokens(respReq.Instructions)
	for _, msg := range turnInputs {
		if msg.Content != nil {
			if msg.Content.String != nil {
				estTokens += protocol.EstimateTextTokens(*msg.Content.String)
			}
			for _, p := range msg.Content.Parts {
				if p.HasText() {
					estTokens += protocol.EstimateTextTokens(p.GetText())
				}
			}
		}
	}

	if pipeline := s.getGuardrails(); pipeline != nil {
		checkReq := &openai.ChatCompletionRequest{
			Model:    resolvedModel,
			Messages: turnInputs,
		}
		if strings.TrimSpace(respReq.Instructions) != "" {
			instr := respReq.Instructions
			checkReq.Messages = append([]openai.Message{{Role: "system", Content: &openai.MessageContent{String: &instr}}}, checkReq.Messages...)
		}
		if _, gErr := s.applyPreCallGuardrails(ctx, checkReq); gErr != nil {
			handleError(w, gErr)
			return
		}
	}

	lease, admitErr := s.admitAndReserveInference(ctx, "/v1/responses", resolvedModel, int64(estTokens))
	if admitErr != nil {
		handleError(w, admitErr)
		return
	}
	defer lease.Release()

	if err := s.enforceInboundTokenRateLimit(ctx, "/v1/responses", resolvedModel, int64(estTokens)); err != nil {
		handleError(w, err)
		return
	}

	upstreamBody := bodyBytes
	if resolvedModel != "" && resolvedModel != respReq.Model {
		upstreamBody = rewriteJSONTopLevelModel(bodyBytes, resolvedModel)
	}

	prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
	callStart := time.Now()

	if respReq.Stream {
		flusher, ok := w.(http.Flusher)
		if !ok {
			protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
			return
		}
		rc, contentType, streamErr := respEP.CreateResponseStream(ctx, upstreamBody)
		if streamErr != nil {
			handleError(w, mapUpstreamStatusError(streamErr, InternalServerError{fmt.Errorf("native responses stream failed")}))
			return
		}
		defer func() { _ = rc.Close() }()

		clearStreamDeadlines(w)
		if strings.TrimSpace(contentType) == "" {
			contentType = "text/event-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("Connection", "keep-alive")
		writeAttributionHeaders(w, executionMeta{
			Provider:        prov,
			Region:          reg,
			Model:           resolvedModel,
			TotalLatency:    time.Since(reqStart),
			UpstreamLatency: time.Since(callStart),
			Cache:           cacheStatusBypass,
			Streamed:        true,
		})
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		var kw *protocol.KeepaliveWriter
		if kaCfg := s.getKeepaliveConfig(); kaCfg != nil && kaCfg.Interval > 0 {
			kw = protocol.NewKeepaliveWriterWithConfig(w, flusher, *kaCfg)
			defer func() { _ = kw.Close() }()
		}

		var completedResp *protocol.ResponsesResponse
		scanner := bufio.NewScanner(rc)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := scanner.Bytes()
			if bytes.HasPrefix(line, []byte("data: ")) {
				var env struct {
					Type     string                      `json:"type"`
					Response *protocol.ResponsesResponse `json:"response"`
				}
				if err := json.Unmarshal(bytes.TrimPrefix(line, []byte("data: ")), &env); err == nil && env.Response != nil &&
					(env.Type == "response.completed" || env.Type == "response.incomplete") {
					completedResp = env.Response
				}
			}
			outLine := append(append([]byte(nil), line...), '\n')
			if kw != nil {
				if _, wErr := kw.Write(outLine); wErr != nil {
					break
				}
				kw.Flush()
			} else {
				// #nosec G705 -- SSE stream passthrough from vetted upstream ResponsesEndpoint with text/event-stream and nosniff
				if _, wErr := w.Write(outLine); wErr != nil {
					break
				}
				flusher.Flush()
			}
		}

		var inToks, outToks, totalToks int64
		var respID string
		if completedResp != nil {
			respID = completedResp.ID
			if completedResp.Usage != nil {
				inToks = int64(completedResp.Usage.InputTokens)
				outToks = int64(completedResp.Usage.OutputTokens)
				totalToks = int64(completedResp.Usage.TotalTokens)
			}
			if shouldStore {
				turnMsgs := make([]openai.Message, 0, len(turnInputs)+1)
				turnMsgs = append(turnMsgs, turnInputs...)
				if assistantMsg, ok := assistantMessageFromResponsesResponse(completedResp); ok {
					turnMsgs = append(turnMsgs, assistantMsg)
				}
				s.getResponseStore().SaveResponse(protocol.StoredResponse{
					Response:         completedResp,
					ParentResponseID: prevID,
					TurnMessages:     turnMsgs,
					RawInputItems:    rawInputItems,
					OwnerID:          ownerID,
					CreatedAt:        time.Now(),
				})
			}
		}
		if totalToks == 0 {
			inToks = int64(estTokens)
			totalToks = inToks + outToks
		}
		costUSD := cost.CalculateChatCostForProviderRegion(prov, reg, resolvedModel, openai.Usage{
			PromptTokens:     clampInt32(inToks),
			CompletionTokens: clampInt32(outToks),
			TotalTokens:      clampInt32(totalToks),
		})
		meta := executionMeta{
			Provider:        prov,
			Region:          reg,
			Model:           resolvedModel,
			ResponseID:      respID,
			TotalLatency:    time.Since(reqStart),
			UpstreamLatency: time.Since(callStart),
			CostUSD:         costUSD,
			Cache:           cacheStatusBypass,
			Streamed:        true,
			InputTokens:     inToks,
			OutputTokens:    outToks,
			TotalTokens:     totalToks,
		}
		lease.Settle(resolvedModel, totalToks, costUSD)
		s.recordInferenceOutcome(ctx, "/v1/responses", http.MethodPost, http.StatusOK, meta, "")
		if respID != "" {
			s.recordGeneration(ctx, respID, meta)
		}
		return
	}

	execCtx, cancelTimeout := s.withRequestTimeout(ctx)
	defer cancelTimeout()

	rawResp, callErr := respEP.CreateResponse(execCtx, upstreamBody)
	if callErr != nil {
		handleError(w, mapUpstreamStatusError(callErr, InternalServerError{fmt.Errorf("native responses request failed")}))
		return
	}

	var parsed protocol.ResponsesResponse
	_ = json.Unmarshal(rawResp, &parsed)

	var inToks, outToks, totalToks int64
	if parsed.Usage != nil {
		inToks = int64(parsed.Usage.InputTokens)
		outToks = int64(parsed.Usage.OutputTokens)
		totalToks = int64(parsed.Usage.TotalTokens)
	}
	if totalToks == 0 {
		inToks = int64(estTokens)
		totalToks = inToks + outToks
	}
	costUSD := cost.CalculateChatCostForProviderRegion(prov, reg, resolvedModel, openai.Usage{
		PromptTokens:     clampInt32(inToks),
		CompletionTokens: clampInt32(outToks),
		TotalTokens:      clampInt32(totalToks),
	})
	meta := executionMeta{
		Provider:        prov,
		Region:          reg,
		Model:           resolvedModel,
		ResponseID:      parsed.ID,
		TotalLatency:    time.Since(reqStart),
		UpstreamLatency: time.Since(callStart),
		CostUSD:         costUSD,
		Cache:           cacheStatusBypass,
		InputTokens:     inToks,
		OutputTokens:    outToks,
		TotalTokens:     totalToks,
	}
	lease.Settle(resolvedModel, totalToks, costUSD)
	s.recordInferenceOutcome(ctx, "/v1/responses", http.MethodPost, http.StatusOK, meta, "")

	if shouldStore && parsed.ID != "" {
		respCopy := parsed
		turnMsgs := make([]openai.Message, 0, len(turnInputs)+1)
		turnMsgs = append(turnMsgs, turnInputs...)
		if assistantMsg, ok := assistantMessageFromResponsesResponse(&respCopy); ok {
			turnMsgs = append(turnMsgs, assistantMsg)
		}
		s.getResponseStore().SaveResponse(protocol.StoredResponse{
			Response:         &respCopy,
			ParentResponseID: prevID,
			TurnMessages:     turnMsgs,
			RawInputItems:    rawInputItems,
			OwnerID:          ownerID,
			CreatedAt:        time.Now(),
		})
	}
	if parsed.ID != "" {
		s.recordGeneration(ctx, parsed.ID, meta)
	}

	writeAttributionHeaders(w, meta)
	w.Header().Set("Content-Type", "application/json")
	// #nosec G705 -- upstream JSON response from vetted ResponsesEndpoint with application/json and nosniff
	if _, writeErr := w.Write(rawResp); writeErr != nil {
		s.logger.Warnw("Failed to write native responses payload", "error", writeErr)
	}
}

// HandleResponsesInputTokens implements POST /v1/responses/input_tokens returning
// {"object":"response.input_tokens","input_tokens":N} with virtual-key model allowlist enforcement.
func (s *ModelProxy) HandleResponsesInputTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		writeBodyReadError(w, err)
		return
	}

	var req protocol.ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}

	if err := s.validateVirtualKeyForModel(r.Context(), req.Model); err != nil {
		handleError(w, err)
		return
	}
	resolvedModel := s.resolveModelAlias(strings.TrimSpace(req.Model))
	if resolvedModel != req.Model {
		if err := s.validateVirtualKeyForModel(r.Context(), resolvedModel); err != nil {
			handleError(w, err)
			return
		}
	}
	if err := s.admitTenantRequest(r.Context(), resolvedModel, 0, 0); err != nil {
		handleError(w, err)
		return
	}

	ownerID, isMaster := callerStoreScope(r.Context())
	var chatReq *openai.ChatCompletionRequest
	if prevID := strings.TrimSpace(req.PreviousResponseID); prevID != "" {
		priorHistory, histErr := s.getResponseStore().GetConversationHistory(prevID, ownerID, isMaster)
		if histErr != nil {
			if errors.Is(histErr, protocol.ErrResponseNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "response_not_found", "Previous response not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_previous_response_id", sanitizePublicErrorMessage(histErr.Error(), "Invalid conversation history"))
			return
		}
		chatReq, err = protocol.ResponsesToChatWithHistory(&req, priorHistory)
	} else {
		chatReq, err = protocol.ResponsesToChat(&req)
	}
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	inputTokens := protocol.EstimateChatTokens(chatReq)
	if err := writeJSON(w, map[string]any{
		"object":       "response.input_tokens",
		"input_tokens": inputTokens,
	}); err != nil {
		s.logger.Errorw("Failed to encode responses input_tokens payload", "error", err)
	}
}

// HandleResponsesCompact implements POST /v1/responses/compact, delegating to a native
// provider.ResponsesEndpoint.CompactResponse when available or performing deterministic
// middle-out context compaction locally.
func (s *ModelProxy) HandleResponsesCompact(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		writeBodyReadError(w, err)
		return
	}

	var req protocol.ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}
	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}

	if err := s.validateVirtualKeyForModel(r.Context(), req.Model); err != nil {
		handleError(w, err)
		return
	}
	resolvedModel := s.resolveModelAlias(strings.TrimSpace(req.Model))
	if resolvedModel != req.Model {
		if err := s.validateVirtualKeyForModel(r.Context(), resolvedModel); err != nil {
			handleError(w, err)
			return
		}
	}
	if err := s.admitTenantRequest(r.Context(), resolvedModel, 0, 0); err != nil {
		handleError(w, err)
		return
	}

	if ep, respEP := s.findNativeResponsesEndpoint(req.Model); ep != nil && respEP != nil {
		execCtx, cancel := s.withRequestTimeout(r.Context())
		defer cancel()
		upstreamBody := bodyBytes
		if ep.modelStatus != nil && ep.modelStatus.Name != "" && ep.modelStatus.Name != req.Model {
			upstreamBody = rewriteJSONTopLevelModel(bodyBytes, ep.modelStatus.Name)
		}
		rawOut, compactErr := respEP.CompactResponse(execCtx, upstreamBody)
		if compactErr != nil {
			handleError(w, mapUpstreamStatusError(compactErr, InternalServerError{fmt.Errorf("response compaction failed")}))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G705 -- upstream JSON response from vetted ResponsesEndpoint with application/json and nosniff
		if _, wErr := w.Write(rawOut); wErr != nil {
			s.logger.Warnw("Failed to write native compact response", "error", wErr)
		}
		return
	}

	ownerID, isMaster := callerStoreScope(r.Context())
	var chatReq *openai.ChatCompletionRequest
	if prevID := strings.TrimSpace(req.PreviousResponseID); prevID != "" {
		priorHistory, histErr := s.getResponseStore().GetConversationHistory(prevID, ownerID, isMaster)
		if histErr != nil {
			if errors.Is(histErr, protocol.ErrResponseNotFound) {
				protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "response_not_found", "Previous response not found")
				return
			}
			protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_previous_response_id", sanitizePublicErrorMessage(histErr.Error(), "Invalid conversation history"))
			return
		}
		chatReq, err = protocol.ResponsesToChatWithHistory(&req, priorHistory)
	} else {
		chatReq, err = protocol.ResponsesToChat(&req)
	}
	if err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	inputTokens := protocol.EstimateChatTokens(chatReq)
	provHint, _, bareModel, parseErr := s.resolveModelIdentifier(resolvedModel)
	if parseErr != nil {
		bareModel = resolvedModel
	}
	ctxWindow := cost.ContextWindow(provHint, bareModel)
	if ctxWindow <= 0 {
		ctxWindow = cost.ContextWindow("", bareModel)
	}
	if ctxWindow <= 0 {
		ctxWindow = 8192
	}
	reserveOutput := 0
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		reserveOutput = int(*req.MaxOutputTokens)
	}
	compacted, _ := protocol.ApplyMiddleOutTransform(chatReq, ctxWindow, reserveOutput)
	if compacted == nil {
		compacted = chatReq
	}

	outputItems := make([]map[string]any, 0, len(compacted.Messages))
	for i, msg := range compacted.Messages {
		text := ""
		if msg.Content != nil {
			if msg.Content.String != nil {
				text = *msg.Content.String
			} else {
				var sb strings.Builder
				for _, p := range msg.Content.Parts {
					if p.HasText() {
						sb.WriteString(p.GetText())
					}
				}
				text = sb.String()
			}
		}
		partType := "input_text"
		if strings.EqualFold(msg.Role, "assistant") {
			partType = "output_text"
		}
		outputItems = append(outputItems, map[string]any{
			"id":   fmt.Sprintf("msg_%d", i+1),
			"type": "message",
			"role": msg.Role,
			"content": []map[string]any{
				{
					"type": partType,
					"text": text,
				},
			},
		})
	}
	outputTokens := protocol.EstimateChatTokens(compacted)
	if err := writeJSON(w, map[string]any{
		"id":         generateResponseID(),
		"object":     "response.compaction",
		"created_at": time.Now().Unix(),
		"output":     outputItems,
		"usage": map[string]any{
			"input_tokens":  inputTokens,
			"output_tokens": outputTokens,
			"total_tokens":  inputTokens + outputTokens,
		},
	}); err != nil {
		s.logger.Errorw("Failed to encode responses compaction payload", "error", err)
	}
}

// HandleCancelResponse implements POST /v1/responses/{id}/cancel cancelling an active
// in-flight response for the caller's tenant or marking a stored response cancelled.
func (s *ModelProxy) HandleCancelResponse(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "cancel" {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "not_found", "Not found")
		return
	}
	responseID := strings.TrimSpace(parts[0])
	if responseID == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(r.Context())
	if active, canceled := s.cancelInflightResponse(responseID, ownerID, isMaster); canceled {
		resp := protocol.ResponsesResponse{
			ID:        responseID,
			Object:    "response",
			CreatedAt: time.Now().Unix(),
			Status:    "cancelled",
			Model:     active.model,
			Output:    []protocol.ResponseOutputItem{},
		}
		if err := writeJSON(w, resp); err != nil {
			s.logger.Errorw("Failed to encode cancelled response payload", "error", err)
		}
		return
	}

	stored, ok := s.getResponseStore().GetResponse(responseID, ownerID, isMaster)
	if !ok || stored == nil || stored.Response == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	updatedResp := *stored.Response
	updatedResp.Status = "cancelled"
	updatedStored := *stored
	updatedStored.Response = &updatedResp
	s.getResponseStore().SaveResponse(updatedStored)

	if err := writeJSON(w, &updatedResp); err != nil {
		s.logger.Errorw("Failed to encode cancelled stored response", "error", err)
	}
}

// HandleGetResponseInputItems implements GET /v1/responses/{id}/input_items returning
// stored turn input items strictly scoped to the caller's tenant.
func (s *ModelProxy) HandleGetResponseInputItems(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/responses/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != "input_items" {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "not_found", "Not found")
		return
	}
	responseID := strings.TrimSpace(parts[0])
	if responseID == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(r.Context())
	stored, ok := s.getResponseStore().GetResponse(responseID, ownerID, isMaster)
	if !ok || stored == nil {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	items := stored.RawInputItems
	if items == nil {
		items = make([]json.RawMessage, 0)
	}

	var firstID, lastID *string
	if len(items) > 0 {
		if fid := extractJSONObjectID(items[0]); fid != "" {
			firstID = &fid
		}
		if lid := extractJSONObjectID(items[len(items)-1]); lid != "" {
			lastID = &lid
		}
	}

	if err := writeJSON(w, map[string]any{
		"object":   "list",
		"data":     items,
		"first_id": firstID,
		"last_id":  lastID,
		"has_more": false,
	}); err != nil {
		s.logger.Errorw("Failed to encode response input_items list", "error", err)
	}
}

// Legacy /v1/completions SSE streaming support (native TextCompletionStreamEndpoint
// + transparent chat-adapter streaming fallback via executeChatStream).

type legacyCompletionStreamSink struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	model     string
	reqStart  time.Time
	startMeta executionMeta
	lastID    string
	lastUsage *openai.Usage
	onDone    func(cmplID string, meta executionMeta, usage *openai.Usage)
}

func normalizeCompletionChunkID(id string) string {
	if id == "" {
		return fmt.Sprintf("cmpl-%d", time.Now().UnixNano())
	}
	if strings.HasPrefix(id, "chatcmpl-") {
		return "cmpl-" + strings.TrimPrefix(id, "chatcmpl-")
	}
	return id
}

func (l *legacyCompletionStreamSink) WriteStart(meta executionMeta) error {
	l.startMeta = meta
	clearStreamDeadlines(l.w)
	setSSEHeaders(l.w)
	writeAttributionHeaders(l.w, meta)
	l.w.WriteHeader(http.StatusOK)
	l.flusher.Flush()
	return nil
}

func (l *legacyCompletionStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	if chunk == nil {
		return nil
	}
	if chunk.Usage != nil {
		u := *chunk.Usage
		l.lastUsage = &u
	}
	id := normalizeCompletionChunkID(chunk.Id)
	l.lastID = id
	model := chunk.Model
	if model == "" {
		model = l.model
	}
	created := chunk.Created
	if created == 0 {
		created = time.Now().Unix()
	}

	choices := make([]openai.LegacyCompletionChoice, 0, len(chunk.Choices))
	for _, c := range chunk.Choices {
		text := ""
		if c.Delta.Content != nil {
			text = *c.Delta.Content
		}
		if text == "" && (c.FinishReason == nil || *c.FinishReason == "") {
			continue
		}
		choices = append(choices, openai.LegacyCompletionChoice{
			Text:         text,
			Index:        c.Index,
			Logprobs:     nil,
			FinishReason: c.FinishReason,
		})
	}
	if len(choices) == 0 && chunk.Usage == nil {
		return nil
	}

	wire := map[string]any{
		"id":      id,
		"object":  "text_completion",
		"created": created,
		"model":   model,
		"choices": choices,
	}
	if chunk.SystemFingerprint != "" {
		wire["system_fingerprint"] = chunk.SystemFingerprint
	}
	if chunk.Usage != nil {
		wire["usage"] = chunk.Usage
	}
	payload, err := json.Marshal(wire)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(l.w, "data: %s\n\n", payload); err != nil {
		return err
	}
	l.flusher.Flush()
	return nil
}

func (l *legacyCompletionStreamSink) WriteFinish() error {
	if _, err := fmt.Fprintf(l.w, "data: [DONE]\n\n"); err != nil {
		return err
	}
	l.flusher.Flush()
	if l.onDone != nil && l.lastID != "" {
		l.onDone(l.lastID, l.startMeta, l.lastUsage)
	}
	return nil
}

func (l *legacyCompletionStreamSink) WriteMidStreamError(err error) {
	(&openAIChatStreamSink{w: l.w, flusher: l.flusher}).WriteMidStreamError(err)
}

func (s *ModelProxy) findNativeTextCompletionStreamEndpoint(model string, providerPrefs *routing.ProviderPreferences) (*endpointStatus, provider.TextCompletionStreamEndpoint) {
	prov, reg, modelOrAlias, err := s.resolveModelIdentifier(model)
	if err != nil {
		return nil, nil
	}
	endpoints, err := s.sortedEndpoints(prov, reg, modelOrAlias)
	if err != nil || len(endpoints) == 0 {
		return nil, nil
	}
	if providerPrefs != nil {
		endpoints, err = s.applyProviderPreferences(endpoints, *providerPrefs)
		if err != nil || len(endpoints) == 0 {
			return nil, nil
		}
	}
	for _, ep := range endpoints {
		if tsEP, ok := unwrapEndpoint(ep.endpoint).(provider.TextCompletionStreamEndpoint); ok {
			return ep, tsEP
		}
	}
	return nil, nil
}

func (s *ModelProxy) handleCompletionsStream(
	ctx context.Context,
	w http.ResponseWriter,
	req *openai.LegacyCompletionRequest,
	resolvedChat *openai.ChatCompletionRequest,
	promptText string,
	presetSystemMsg *openai.Message,
	extraModels []string,
	providerPrefs *routing.ProviderPreferences,
	estTokens int,
) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		protocol.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
		return
	}

	reqStart := time.Now()
	if ep, nativeStreamEP := s.findNativeTextCompletionStreamEndpoint(req.Model, providerPrefs); ep != nil && nativeStreamEP != nil {
		s.executeNativeLegacyCompletionStream(ctx, w, flusher, reqStart, req, ep, nativeStreamEP, estTokens)
		return
	}

	// Fallback: adapt prompt to streaming chat completion through the unified executeChatStream pipeline.
	promptCopy := promptText
	messages := make([]openai.Message, 0, 2)
	if presetSystemMsg != nil {
		messages = append(messages, *presetSystemMsg)
	}
	messages = append(messages, openai.Message{
		Role: "user",
		Content: &openai.MessageContent{
			String: &promptCopy,
		},
	})
	streamEnabled := true
	chatReq := &openai.ChatCompletionRequest{
		Model:            req.Model,
		Models:           extraModels,
		Provider:         resolvedChat.Provider,
		Messages:         messages,
		MaxTokens:        req.MaxTokens,
		Temperature:      req.Temperature,
		TopP:             req.TopP,
		CandidateCount:   req.N,
		Stream:           &streamEnabled,
		StreamOptions:    req.StreamOptions,
		StopSequences:    req.Stop,
		PresencePenalty:  req.PresencePenalty,
		FrequencyPenalty: req.FrequencyPenalty,
		Seed:             req.Seed,
		User:             req.User,
		ReasoningEffort:  resolvedChat.ReasoningEffort,
		WebSearchOptions: resolvedChat.WebSearchOptions,
	}

	sink := &legacyCompletionStreamSink{
		w:        w,
		flusher:  flusher,
		model:    req.Model,
		reqStart: reqStart,
		onDone: func(cmplID string, meta executionMeta, usage *openai.Usage) {
			meta.ResponseID = cmplID
			meta.Streamed = true
			meta.TotalLatency = time.Since(reqStart)
			if usage != nil {
				meta.InputTokens = int64(usage.PromptTokens)
				meta.OutputTokens = int64(usage.CompletionTokens)
				meta.TotalTokens = int64(usage.TotalTokens)
				if meta.TotalTokens == 0 {
					meta.TotalTokens = meta.InputTokens + meta.OutputTokens
				}
				meta.CostUSD = cost.CalculateChatCostForProviderRegion(meta.Provider, meta.Region, meta.Model, *usage)
			}
			s.recordGeneration(ctx, cmplID, meta)
		},
	}

	committed, streamErr := s.executeChatStream(ctx, chatReq, "/v1/completions", sink)
	if streamErr != nil && !committed {
		handleError(w, streamErr)
	}
}

func (s *ModelProxy) executeNativeLegacyCompletionStream(
	ctx context.Context,
	w http.ResponseWriter,
	flusher http.Flusher,
	reqStart time.Time,
	req *openai.LegacyCompletionRequest,
	ep *endpointStatus,
	nativeStreamEP provider.TextCompletionStreamEndpoint,
	estTokens int,
) {
	s.totalRequests.Add(1)
	s.activeRequests.Add(1)
	defer s.activeRequests.Add(-1)

	resolvedModel := ep.modelStatus.Name
	if resolvedModel == "" {
		resolvedModel = req.Model
	}
	if err := s.validateVirtualKeyForModel(ctx, req.Model); err != nil {
		handleError(w, err)
		return
	}
	if resolvedModel != req.Model {
		if err := s.validateVirtualKeyForModel(ctx, resolvedModel); err != nil {
			handleError(w, err)
			return
		}
	}
	prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()

	lease, admitErr := s.admitAndReserveInference(ctx, "/v1/completions", resolvedModel, int64(estTokens))
	if admitErr != nil {
		handleError(w, admitErr)
		return
	}
	defer lease.Release()

	if err := s.enforceInboundTokenRateLimit(ctx, "/v1/completions", resolvedModel, int64(estTokens)); err != nil {
		handleError(w, err)
		return
	}

	if s.circuitBreakers != nil && !s.circuitBreakers.Allow(prov, reg) {
		handleError(w, UnavailableError{fmt.Errorf("endpoint circuit breaker open")})
		return
	}
	probeSettled := false
	defer func() {
		if !probeSettled && s.circuitBreakers != nil {
			s.circuitBreakers.ReleaseProbe(prov, reg)
		}
	}()

	reqCopy := *req
	reqCopy.Model = resolvedModel
	streamEnabled := true
	reqCopy.Stream = &streamEnabled

	attemptCtx, attemptCancel := context.WithCancel(ctx)
	defer attemptCancel()

	spanCtx, span := monitoring.StartGenAISpan(attemptCtx, "text_completion", prov, reg, resolvedModel)
	defer span.End()

	callStart := time.Now()
	chunkCh, errCh := nativeStreamEP.GenerateCompletionStream(withOpenRouterAttribution(spanCtx, ep), &reqCopy)

	piiMasker, _, streamPIIRedact := s.getPIIMasker()
	pipeline := s.getGuardrails()
	ownerID := cacheTenantPrefix(ctx)

	var (
		committed     bool
		streamErr     error
		observedUsage openai.Usage
		usageSeen     bool
		emittedText   strings.Builder
		lastID        string
	)
	choiceStates := make(map[int]*choiceStreamPolicyState)
	getState := func(idx int) *choiceStreamPolicyState {
		st, ok := choiceStates[idx]
		if !ok {
			var redactor *security.StreamPIIRedactor
			if streamPIIRedact && piiMasker != nil {
				redactor = security.NewStreamPIIRedactor(piiMasker, security.DefaultStreamLookaheadBytes)
			}
			st = &choiceStreamPolicyState{redactor: redactor}
			choiceStates[idx] = st
		}
		return st
	}

	commitStart := func() {
		if committed {
			return
		}
		committed = true
		clearStreamDeadlines(w)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-store")
		w.Header().Set("Connection", "keep-alive")
		writeAttributionHeaders(w, executionMeta{
			Provider:        prov,
			Region:          reg,
			Model:           resolvedModel,
			TotalLatency:    time.Since(reqStart),
			UpstreamLatency: time.Since(callStart),
			Cache:           cacheStatusBypass,
			Streamed:        true,
		})
		w.WriteHeader(http.StatusOK)
		flusher.Flush()
	}

	writeSSEChunk := func(resp *openai.LegacyCompletionResponse) error {
		commitStart()
		if resp.Object == "" {
			resp.Object = "text_completion"
		}
		if resp.ID == "" {
			resp.ID = fmt.Sprintf("cmpl-%d", time.Now().UnixNano())
		}
		lastID = resp.ID
		payload, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}

	var settleOnce sync.Once
	settle := func(statusCode int, errMsg string) executionMeta {
		finalUsage := observedUsage
		if !usageSeen {
			finalUsage.PromptTokens = clampInt32(int64(estTokens))
			finalUsage.CompletionTokens = clampInt32(int64(protocol.EstimateTextTokens(emittedText.String())))
			finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
		} else if finalUsage.TotalTokens == 0 {
			finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
		}
		costUSD := cost.CalculateChatCostForProviderRegion(prov, reg, resolvedModel, finalUsage)
		meta := executionMeta{
			Provider:        prov,
			Region:          reg,
			Model:           resolvedModel,
			ResponseID:      lastID,
			TotalLatency:    time.Since(reqStart),
			UpstreamLatency: time.Since(callStart),
			CostUSD:         costUSD,
			Cache:           cacheStatusBypass,
			Streamed:        true,
			InputTokens:     int64(finalUsage.PromptTokens),
			OutputTokens:    int64(finalUsage.CompletionTokens),
			TotalTokens:     int64(finalUsage.TotalTokens),
		}
		settleOnce.Do(func() {
			lease.Settle(resolvedModel, meta.TotalTokens, costUSD)
			s.recordInferenceOutcome(ctx, "/v1/completions", http.MethodPost, statusCode, meta, errMsg)
			if statusCode < 400 && lastID != "" {
				s.recordGeneration(ctx, lastID, meta)
			}
		})
		return meta
	}

streamLoop:
	for chunkCh != nil || errCh != nil {
		select {
		case chunk, ok := <-chunkCh:
			if !ok {
				chunkCh = nil
				continue
			}
			if chunk == nil {
				continue
			}
			if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 || chunk.Usage.TotalTokens > 0 {
				usageSeen = true
				observedUsage = chunk.Usage
			}
			chunkCopy := *chunk
			if len(chunk.Choices) > 0 {
				chunkCopy.Choices = make([]openai.LegacyCompletionChoice, len(chunk.Choices))
				copy(chunkCopy.Choices, chunk.Choices)
				for i := range chunkCopy.Choices {
					c := &chunkCopy.Choices[i]
					if c.Text != "" {
						emittedText.WriteString(c.Text)
						st := getState(int(c.Index))
						txt := c.Text
						if st.redactor != nil {
							txt = st.redactor.Push(txt)
						}
						if txt != "" {
							safe, gErr := applyStreamOutputPolicy(ctx, pipeline, resolvedModel, ownerID, st, txt)
							if gErr != nil {
								streamErr = gErr
								attemptCancel()
								break streamLoop
							}
							txt = safe
						}
						c.Text = txt
					}
				}
			}
			if wErr := writeSSEChunk(&chunkCopy); wErr != nil {
				streamErr = wErr
				attemptCancel()
				break streamLoop
			}
		case errVal, ok := <-errCh:
			if !ok {
				errCh = nil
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

	if streamErr == nil {
		for idx, st := range choiceStates {
			if st != nil && st.redactor != nil && !st.flushed {
				st.flushed = true
				if tail := st.redactor.Flush(); tail != "" {
					safeTail, gErr := applyStreamOutputPolicy(ctx, pipeline, resolvedModel, ownerID, st, tail)
					if gErr != nil {
						streamErr = gErr
						break
					}
					if safeTail != "" {
						if wErr := writeSSEChunk(&openai.LegacyCompletionResponse{
							ID:      lastID,
							Object:  "text_completion",
							Created: time.Now().Unix(),
							Model:   resolvedModel,
							Choices: []openai.LegacyCompletionChoice{{Index: clampInt32(int64(idx)), Text: safeTail}},
						}); wErr != nil {
							streamErr = wErr
							break
						}
					}
				}
			}
		}
	}

	if streamErr != nil {
		mapped := mapUpstreamStatusError(streamErr, streamErr)
		if _, isRL := classifyRateLimitError(streamErr); isRL {
			mapped = mapUpstreamRateLimitError(streamErr)
		}
		ce := classifyError(mapped)
		meta := settle(ce.status, ce.message)
		monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), 0, meta.CostUSD, streamErr)
		if s.circuitBreakers != nil && isCircuitBreakerFailure(streamErr) {
			s.circuitBreakers.RecordFailure(prov, reg)
			probeSettled = true
		}
		if !committed {
			handleError(w, mapped)
		} else {
			(&openAIChatStreamSink{w: w, flusher: flusher}).WriteMidStreamError(mapped)
		}
		return
	}

	commitStart()
	_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
	flusher.Flush()

	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(prov, reg)
		probeSettled = true
	}
	meta := settle(http.StatusOK, "")
	monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), 0, meta.CostUSD, nil)
}

// DELETE /v1/models/{id}

// HandleDeleteModel implements DELETE /v1/models/{id} delegating to providers
// implementing provider.ModelDeleteEndpoint.
func (s *ModelProxy) HandleDeleteModel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	rawID := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	if decoded, err := url.PathUnescape(rawID); err == nil {
		rawID = decoded
	}
	modelID := strings.TrimSpace(rawID)
	if modelID == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model_id", "Model ID is required")
		return
	}

	// Enforce authorization: master is always allowed; virtual keys must be allowed
	// access to modelID; anonymous fails closed when auth is enabled.
	id := auth.IdentityFromContext(r.Context())
	switch id.Role() {
	case auth.RoleMaster:
	case auth.RoleVirtualKey:
		vk, ok := id.VirtualKeyReadOnly()
		if !ok || vk == nil || !virtualKeyAllowsModel(vk, modelID, "") {
			protocol.WriteOpenAIError(w, http.StatusForbidden, "permission_error", "insufficient_permissions", "Forbidden")
			return
		}
	default:
		s.mutex.RLock()
		cfg := s.config
		s.mutex.RUnlock()
		if cfg != nil && (cfg.EnableVirtualKeys || cfg.OgemApiKey != "") {
			protocol.WriteOpenAIError(w, http.StatusForbidden, "permission_error", "insufficient_permissions", "Forbidden")
			return
		}
	}

	endpoints := s.snapshotEndpoints()
	type delHandle struct {
		ep  provider.AiEndpoint
		del provider.ModelDeleteEndpoint
	}
	var handles []delHandle
	for _, ep := range endpoints {
		if delEP, ok := unwrapEndpoint(ep).(provider.ModelDeleteEndpoint); ok {
			handles = append(handles, delHandle{ep: ep, del: delEP})
		}
	}
	if len(handles) == 0 {
		handleError(w, UnavailableError{fmt.Errorf("no endpoint supports model deletion")})
		return
	}

	execCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()

	var lastErr error
	for _, h := range handles {
		targetID := strings.TrimPrefix(modelID, h.ep.Provider()+"/")
		err := h.del.DeleteModel(execCtx, targetID)
		if err == nil {
			if writeErr := writeJSON(w, map[string]any{
				"id":      modelID,
				"object":  "model",
				"deleted": true,
			}); writeErr != nil {
				s.logger.Errorw("Failed to encode delete model response", "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(w, RequestTimeoutError{err})
			return
		}
		lastErr = err
	}
	handleError(w, mapUpstreamStatusError(lastErr, NotFoundError{fmt.Errorf("failed to delete model: %s", modelID)}))
}

// Anthropic Message Batches API (/v1/messages/batches*)

func (s *ModelProxy) selectAnthropicBatchEndpoints() []provider.AnthropicBatchEndpoint {
	endpoints := s.snapshotEndpoints()
	out := make([]provider.AnthropicBatchEndpoint, 0, len(endpoints))
	for _, ep := range endpoints {
		if b, ok := unwrapEndpoint(ep).(provider.AnthropicBatchEndpoint); ok {
			out = append(out, b)
		}
	}
	return out
}

const (
	canonicalAnthropicRequestIDHeader = "Request-Id"
	canonicalAnthropicBetaHeader      = "Anthropic-Beta"
	canonicalAnthropicVersionHeader   = "Anthropic-Version"
)

func setAnthropicRequestIDHeader(w http.ResponseWriter, r *http.Request) {
	if bag := requestBagFromContext(r.Context()); bag != nil && bag.requestID != "" {
		w.Header()[canonicalAnthropicRequestIDHeader] = bag.reqIDHdr[:1:1]
		return
	}
	if reqID := RequestIDFromContext(r.Context()); reqID != "" {
		w.Header()[canonicalAnthropicRequestIDHeader] = []string{reqID}
	}
}

func extractSanitizedCanonicalHeaderValues(r *http.Request, canonicalName string, maxBytes int) string {
	vals := r.Header[canonicalName]
	if len(vals) == 0 {
		return ""
	}
	if len(vals) == 1 {
		return sanitizeAppHeaderValue(vals[0], maxBytes)
	}
	parts := make([]string, 0, len(vals))
	for _, v := range vals {
		if cleaned := sanitizeAppHeaderValue(v, maxBytes); cleaned != "" {
			parts = append(parts, cleaned)
		}
	}
	return sanitizeAppHeaderValue(strings.Join(parts, ","), maxBytes)
}

func extractAnthropicBatchID(path, expectedAction string) (batchID string, status int) {
	rest := strings.TrimPrefix(path, "/v1/messages/batches/")
	if expectedAction == "" {
		if rest == "" {
			return "", http.StatusBadRequest
		}
		if strings.Contains(rest, "/") {
			return "", http.StatusNotFound
		}
		return rest, 0
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != expectedAction {
		return "", http.StatusNotFound
	}
	if parts[0] == "" {
		return "", http.StatusBadRequest
	}
	return parts[0], 0
}

// HandleAnthropicMessageBatchCreate implements POST /v1/messages/batches.
func (s *ModelProxy) HandleAnthropicMessageBatchCreate(w http.ResponseWriter, r *http.Request) {
	setAnthropicRequestIDHeader(w, r)
	if r.Method != http.MethodPost {
		protocol.WriteAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	scope, ownerID := s.fileScopeAndOwner(r.Context())
	if scope == (files.Scope{}) {
		handleAnthropicError(w, files.ErrAccessDenied)
		return
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		writeAnthropicBodyReadError(w, err)
		return
	}

	var env struct {
		Requests []struct {
			CustomID string `json:"custom_id"`
			Params   struct {
				Model string `json:"model"`
			} `json:"params"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(bodyBytes, &env); err != nil {
		protocol.WriteAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
		return
	}
	if len(env.Requests) == 0 {
		protocol.WriteAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "requests must be a non-empty array")
		return
	}
	for _, item := range env.Requests {
		if m := strings.TrimSpace(item.Params.Model); m != "" {
			if err := s.validateVirtualKeyForModel(r.Context(), m); err != nil {
				handleAnthropicError(w, err)
				return
			}
		}
	}

	batchEPs := s.selectAnthropicBatchEndpoints()
	vb := s.getVertexBatch()
	firstModel := s.resolveModelAlias(strings.TrimSpace(env.Requests[0].Params.Model))

	var targetEP provider.AnthropicBatchEndpoint
	if vb != nil && (vertex.SupportsModel(firstModel) || len(batchEPs) == 0) {
		targetEP = vb
	} else if len(batchEPs) > 0 {
		targetEP = batchEPs[0]
	} else {
		handleAnthropicError(w, UnavailableError{fmt.Errorf("no endpoint supports Anthropic message batches")})
		return
	}

	execCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()

	effectiveBody := s.rewriteAnthropicBatchAliases(bodyBytes)
	betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)
	respBytes, err := targetEP.CreateMessageBatch(execCtx, effectiveBody, betaHeader)
	if err != nil {
		handleAnthropicError(w, mapUpstreamStatusError(err, InternalServerError{fmt.Errorf("failed to create message batch")}))
		return
	}

	var created struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(respBytes, &created) == nil && created.ID != "" {
		s.getBatchOwners().RecordWithOwner(created.ID, scope, ownerID)
	}

	w.Header().Set("Content-Type", "application/json")
	// #nosec G705 -- upstream JSON response from vetted AnthropicBatchEndpoint with application/json and nosniff
	if _, wErr := w.Write(respBytes); wErr != nil {
		s.logger.Warnw("Failed to write Anthropic batch create response", "error", wErr)
	}
}

func (s *ModelProxy) rewriteAnthropicBatchAliases(bodyBytes []byte) []byte {
	if s.getModelAliases() == nil {
		return bodyBytes
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &root); err != nil {
		return bodyBytes
	}
	rawReqs, ok := root["requests"]
	if !ok {
		return bodyBytes
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(rawReqs, &items); err != nil || len(items) == 0 {
		return bodyBytes
	}
	changed := false
	for i, item := range items {
		rawParams, hasParams := item["params"]
		if !hasParams {
			continue
		}
		var params map[string]json.RawMessage
		if err := json.Unmarshal(rawParams, &params); err != nil {
			continue
		}
		rawModel, hasModel := params["model"]
		if !hasModel {
			continue
		}
		var modelStr string
		if err := json.Unmarshal(rawModel, &modelStr); err != nil {
			continue
		}
		resolved := s.resolveModelAlias(strings.TrimSpace(modelStr))
		if resolved != "" && resolved != modelStr {
			if enc, mErr := json.Marshal(resolved); mErr == nil {
				params["model"] = json.RawMessage(enc)
				if encParams, pErr := json.Marshal(params); pErr == nil {
					items[i]["params"] = json.RawMessage(encParams)
					changed = true
				}
			}
		}
	}
	if !changed {
		return bodyBytes
	}
	if encReqs, err := json.Marshal(items); err == nil {
		root["requests"] = json.RawMessage(encReqs)
		if updated, err := json.Marshal(root); err == nil {
			return updated
		}
	}
	return bodyBytes
}

func extractBatchCreatedAt(raw json.RawMessage) time.Time {
	var env struct {
		CreatedAt string `json:"created_at"`
	}
	if json.Unmarshal(raw, &env) == nil && env.CreatedAt != "" {
		if ts, err := time.Parse(time.RFC3339Nano, env.CreatedAt); err == nil {
			return ts
		}
		if ts, err := time.Parse(time.RFC3339, env.CreatedAt); err == nil {
			return ts
		}
	}
	return time.Time{}
}

// HandleAnthropicMessageBatchList implements GET /v1/messages/batches.
func (s *ModelProxy) HandleAnthropicMessageBatchList(w http.ResponseWriter, r *http.Request) {
	setAnthropicRequestIDHeader(w, r)
	if r.Method != http.MethodGet {
		protocol.WriteAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	scope, _ := s.fileScopeAndOwner(r.Context())
	if scope == (files.Scope{}) {
		handleAnthropicError(w, files.ErrAccessDenied)
		return
	}

	batchEPs := s.selectAnthropicBatchEndpoints()
	vb := s.getVertexBatch()
	if len(batchEPs) == 0 && vb == nil {
		handleAnthropicError(w, UnavailableError{fmt.Errorf("no endpoint supports Anthropic message batches")})
		return
	}

	execCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()

	betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)

	// Fast path: only native Anthropic batch endpoint configured and caller is admin.
	if vb == nil && len(batchEPs) > 0 && scope == files.AdminScope() {
		respBytes, err := batchEPs[0].ListMessageBatches(execCtx, r.URL.RawQuery, betaHeader)
		if err != nil {
			handleAnthropicError(w, mapUpstreamStatusError(err, InternalServerError{fmt.Errorf("failed to list message batches")}))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G705 -- upstream JSON response from vetted AnthropicBatchEndpoint with application/json and nosniff
		if _, wErr := w.Write(respBytes); wErr != nil {
			s.logger.Warnw("Failed to write Anthropic batch list response", "error", wErr)
		}
		return
	}

	type batchListEnvelope struct {
		Data    []json.RawMessage `json:"data"`
		FirstID *string           `json:"first_id"`
		LastID  *string           `json:"last_id"`
		HasMore bool              `json:"has_more"`
	}

	backends := make([]provider.AnthropicBatchEndpoint, 0, 2)
	if len(batchEPs) > 0 {
		backends = append(backends, batchEPs[0])
	}
	if vb != nil {
		backends = append(backends, vb)
	}

	var (
		combined  []json.RawMessage
		hasMore   bool
		succeeded int
		lastErr   error
	)
	for _, ep := range backends {
		respBytes, err := ep.ListMessageBatches(execCtx, r.URL.RawQuery, betaHeader)
		if err != nil {
			lastErr = err
			if s.logger != nil && len(backends) > 1 {
				s.logger.Warnw("Message batch backend list failed", "error", err)
			}
			continue
		}
		succeeded++
		var env batchListEnvelope
		if json.Unmarshal(respBytes, &env) == nil {
			combined = append(combined, env.Data...)
			if env.HasMore {
				hasMore = true
			}
		}
	}
	if succeeded == 0 {
		handleAnthropicError(w, mapUpstreamStatusError(lastErr, InternalServerError{fmt.Errorf("failed to list message batches")}))
		return
	}

	if len(backends) > 1 && len(combined) > 1 {
		sort.SliceStable(combined, func(i, j int) bool {
			ti := extractBatchCreatedAt(combined[i])
			tj := extractBatchCreatedAt(combined[j])
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			return extractJSONObjectID(combined[i]) > extractJSONObjectID(combined[j])
		})
	}

	items := combined
	if items == nil {
		items = make([]json.RawMessage, 0)
	}
	if scope != files.AdminScope() {
		filtered := make([]json.RawMessage, 0, len(items))
		owners := s.getBatchOwners()
		for _, item := range items {
			if id := extractJSONObjectID(item); id != "" && owners.CanAccess(id, scope) {
				filtered = append(filtered, item)
			}
		}
		items = filtered
	}

	var firstID, lastID *string
	if len(items) > 0 {
		if fid := extractJSONObjectID(items[0]); fid != "" {
			firstID = &fid
		}
		if lid := extractJSONObjectID(items[len(items)-1]); lid != "" {
			lastID = &lid
		}
	}
	if writeErr := writeJSON(w, map[string]any{
		"data":     items,
		"first_id": firstID,
		"last_id":  lastID,
		"has_more": hasMore,
	}); writeErr != nil {
		s.logger.Errorw("Failed to encode Anthropic batch list", "error", writeErr)
	}
}

func (s *ModelProxy) executeAnthropicBatchJSONOp(
	w http.ResponseWriter,
	r *http.Request,
	method string,
	expectedAction string,
	invoke func(ctx context.Context, ep provider.AnthropicBatchEndpoint, batchID, betaHeader string) ([]byte, error),
) {
	setAnthropicRequestIDHeader(w, r)
	if r.Method != method {
		protocol.WriteAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	scope, _ := s.fileScopeAndOwner(r.Context())
	if scope == (files.Scope{}) {
		handleAnthropicError(w, files.ErrAccessDenied)
		return
	}
	batchID, status := extractAnthropicBatchID(r.URL.Path, expectedAction)
	if status != 0 {
		if status == http.StatusNotFound {
			protocol.WriteAnthropicError(w, http.StatusNotFound, "not_found_error", "Not found")
		} else {
			protocol.WriteAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Batch ID required")
		}
		return
	}
	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleAnthropicError(w, files.ErrNotFound)
		return
	}

	if vertex.IsVertexBatchID(batchID) {
		vb := s.getVertexBatch()
		if vb == nil {
			handleAnthropicError(w, UnavailableError{fmt.Errorf("vertex AI message batch backend is not configured")})
			return
		}
		execCtx, cancel := s.withRequestTimeout(r.Context())
		defer cancel()
		betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)
		respBytes, err := invoke(execCtx, vb, batchID, betaHeader)
		if err != nil {
			handleAnthropicError(w, mapUpstreamStatusError(err, NotFoundError{fmt.Errorf("message batch not found: %s", batchID)}))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G705 -- upstream JSON response from vetted VertexBatchClient with application/json and nosniff
		_, _ = w.Write(respBytes)
		return
	}

	batchEPs := s.selectAnthropicBatchEndpoints()
	if len(batchEPs) == 0 {
		handleAnthropicError(w, UnavailableError{fmt.Errorf("no endpoint supports Anthropic message batches")})
		return
	}

	execCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()

	betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)
	var lastErr error
	for _, ep := range batchEPs {
		respBytes, err := invoke(execCtx, ep, batchID, betaHeader)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			// #nosec G705 -- upstream JSON response from vetted AnthropicBatchEndpoint with application/json and nosniff
			_, _ = w.Write(respBytes)
			return
		}
		lastErr = err
	}
	handleAnthropicError(w, mapUpstreamStatusError(lastErr, NotFoundError{fmt.Errorf("message batch not found: %s", batchID)}))
}

// HandleAnthropicMessageBatchGet implements GET /v1/messages/batches/{id}.
func (s *ModelProxy) HandleAnthropicMessageBatchGet(w http.ResponseWriter, r *http.Request) {
	s.executeAnthropicBatchJSONOp(w, r, http.MethodGet, "", func(ctx context.Context, ep provider.AnthropicBatchEndpoint, batchID, betaHeader string) ([]byte, error) {
		return ep.GetMessageBatch(ctx, batchID, betaHeader)
	})
}

// HandleAnthropicMessageBatchDelete implements DELETE /v1/messages/batches/{id}.
func (s *ModelProxy) HandleAnthropicMessageBatchDelete(w http.ResponseWriter, r *http.Request) {
	s.executeAnthropicBatchJSONOp(w, r, http.MethodDelete, "", func(ctx context.Context, ep provider.AnthropicBatchEndpoint, batchID, betaHeader string) ([]byte, error) {
		return ep.DeleteMessageBatch(ctx, batchID, betaHeader)
	})
}

// HandleAnthropicMessageBatchCancel implements POST /v1/messages/batches/{id}/cancel.
func (s *ModelProxy) HandleAnthropicMessageBatchCancel(w http.ResponseWriter, r *http.Request) {
	s.executeAnthropicBatchJSONOp(w, r, http.MethodPost, "cancel", func(ctx context.Context, ep provider.AnthropicBatchEndpoint, batchID, betaHeader string) ([]byte, error) {
		return ep.CancelMessageBatch(ctx, batchID, betaHeader)
	})
}

// HandleAnthropicMessageBatchResults implements GET /v1/messages/batches/{id}/results.
func (s *ModelProxy) HandleAnthropicMessageBatchResults(w http.ResponseWriter, r *http.Request) {
	setAnthropicRequestIDHeader(w, r)
	if r.Method != http.MethodGet {
		protocol.WriteAnthropicError(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	scope, _ := s.fileScopeAndOwner(r.Context())
	if scope == (files.Scope{}) {
		handleAnthropicError(w, files.ErrAccessDenied)
		return
	}
	batchID, status := extractAnthropicBatchID(r.URL.Path, "results")
	if status != 0 {
		if status == http.StatusNotFound {
			protocol.WriteAnthropicError(w, http.StatusNotFound, "not_found_error", "Not found")
		} else {
			protocol.WriteAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Batch ID required")
		}
		return
	}
	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleAnthropicError(w, files.ErrNotFound)
		return
	}
	if vertex.IsVertexBatchID(batchID) {
		vb := s.getVertexBatch()
		if vb == nil {
			handleAnthropicError(w, UnavailableError{fmt.Errorf("vertex AI message batch backend is not configured")})
			return
		}
		betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)
		rc, err := vb.GetMessageBatchResults(r.Context(), batchID, betaHeader)
		if err != nil {
			handleAnthropicError(w, mapUpstreamStatusError(err, NotFoundError{fmt.Errorf("message batch results not found: %s", batchID)}))
			return
		}
		defer func() { _ = rc.Close() }()
		w.Header().Set("Content-Type", "application/x-jsonl")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		_, _ = io.Copy(w, rc)
		return
	}
	batchEPs := s.selectAnthropicBatchEndpoints()
	if len(batchEPs) == 0 {
		handleAnthropicError(w, UnavailableError{fmt.Errorf("no endpoint supports Anthropic message batches")})
		return
	}

	betaHeader := extractSanitizedCanonicalHeaderValues(r, canonicalAnthropicBetaHeader, 1024)
	var lastErr error
	for _, ep := range batchEPs {
		rc, err := ep.GetMessageBatchResults(r.Context(), batchID, betaHeader)
		if err == nil {
			defer func() { _ = rc.Close() }()
			w.Header().Set("Content-Type", "application/x-jsonl")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			_, _ = io.Copy(w, rc)
			return
		}
		lastErr = err
	}
	handleAnthropicError(w, mapUpstreamStatusError(lastErr, NotFoundError{fmt.Errorf("message batch results not found: %s", batchID)}))
}

// OpenRouter Model Discovery Endpoints & Pricing Formatter

type openRouterModelPricing struct {
	Prompt         string `json:"prompt,omitempty"`
	Completion     string `json:"completion,omitempty"`
	InputCacheRead string `json:"input_cache_read,omitempty"`
	Request        string `json:"request,omitempty"`
	Image          string `json:"image,omitempty"`
}

func isExplicitlyFreeModel(modelID, providerName string) bool {
	lowerID := strings.ToLower(strings.TrimSpace(modelID))
	if strings.HasSuffix(lowerID, ":free") {
		return true
	}
	return cost.IsLocalZeroCostProvider(providerName)
}

func buildOpenRouterPricing(modelID, providerName string, enriched openai.ModelObject) openRouterModelPricing {
	var pricing openRouterModelPricing
	if enriched.Pricing != nil {
		pricing.Prompt = formatPerTokenUSDString(enriched.Pricing.Prompt)
		pricing.Completion = formatPerTokenUSDString(enriched.Pricing.Completion)
		if enriched.Pricing.CachedRead > 0 {
			pricing.InputCacheRead = formatPerTokenUSDString(enriched.Pricing.CachedRead)
		}
		return pricing
	}
	if isExplicitlyFreeModel(modelID, providerName) {
		pricing.Prompt = "0"
		pricing.Completion = "0"
		return pricing
	}
	if rawPricing, err := cost.GetModelPricingForProvider(providerName, modelID); err == nil {
		if rawPricing.ImagePricing != nil && rawPricing.ImagePricing.StandardPrice > 0 {
			pricing.Image = strconv.FormatFloat(rawPricing.ImagePricing.StandardPrice, 'f', -1, 64)
		}
	}
	return pricing
}

type openRouterModelArchitecture struct {
	Modality         string   `json:"modality"`
	InputModalities  []string `json:"input_modalities"`
	OutputModalities []string `json:"output_modalities"`
	Tokenizer        string   `json:"tokenizer"`
}

type openRouterTopProvider struct {
	ContextLength       int  `json:"context_length,omitempty"`
	MaxCompletionTokens int  `json:"max_completion_tokens,omitempty"`
	IsModerated         bool `json:"is_moderated"`
}

type openRouterModelObject struct {
	ID                  string                      `json:"id"`
	Name                string                      `json:"name"`
	Created             int64                       `json:"created"`
	ContextLength       int                         `json:"context_length,omitempty"`
	Pricing             openRouterModelPricing      `json:"pricing"`
	Architecture        openRouterModelArchitecture `json:"architecture"`
	TopProvider         openRouterTopProvider       `json:"top_provider"`
	SupportedParameters []string                    `json:"supported_parameters,omitempty"`
}

func formatPerTokenUSDString(per1M float64) string {
	if per1M <= 0 || math.IsNaN(per1M) || math.IsInf(per1M, 0) {
		return "0"
	}
	// Twelve significant digits: per1M/1e6 carries float noise (0.1/1e6 is
	// 1.0000000000000001e-07) that would otherwise print as a different price.
	rounded, err := strconv.ParseFloat(strconv.FormatFloat(per1M/1e6, 'g', 12, 64), 64)
	if err != nil {
		return "0"
	}
	return strconv.FormatFloat(rounded, 'f', -1, 64)
}

func inferModelModalitiesAndParams(modelID, providerName string) (inputMods, outputMods, supportedParams []string) {
	if isEmbeddingModelID(modelID) {
		return []string{"text"}, []string{"embeddings"}, []string{"encoding_format", "dimensions"}
	}
	if isImageModelID(modelID, providerName) {
		return []string{"text"}, []string{"image"}, []string{"size", "quality", "n"}
	}
	if isAudioModelID(modelID, providerName) {
		// One way each: speech models take text and return audio, transcription models
		// take audio and return text. Neither answers a chat request.
		if isSpeechModelID(modelID) {
			return []string{"text"}, []string{"audio"}, []string{"voice", "response_format", "speed"}
		}
		return []string{"audio"}, []string{"text"}, []string{"response_format", "temperature", "language"}
	}
	return []string{"text", "image"}, []string{"text"}, []string{
		"max_tokens", "temperature", "top_p", "stop", "seed",
		"tools", "tool_choice", "response_format", "structured_outputs", "reasoning",
	}
}

func (s *ModelProxy) modelHasZDREndpoint(modelID string) bool {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	found := false
	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		hasModel := false
		for _, m := range models {
			if m != nil && (m.Name == modelID || providerName+"/"+m.Name == modelID) {
				hasModel = true
				break
			}
		}
		if !hasModel {
			return false
		}
		acctPrefix := region + "#acct-"
		for _, ep := range s.endpoints {
			if ep != nil && ep.Provider() == providerName && (ep.Region() == region || strings.HasPrefix(ep.Region(), acctPrefix)) {
				if isEndpointZDR(ep) {
					found = true
					return true
				}
			}
		}
		return false
	})
	return found
}

func sliceContainsAllFold(haystack []string, needles []string) bool {
	if len(needles) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(haystack))
	for _, h := range haystack {
		set[strings.ToLower(strings.TrimSpace(h))] = struct{}{}
	}
	for _, n := range needles {
		if _, ok := set[strings.ToLower(strings.TrimSpace(n))]; !ok {
			return false
		}
	}
	return true
}

func parseCSVQuery(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func (s *ModelProxy) filterOpenRouterModels(r *http.Request) []openRouterModelObject {
	q := r.URL.Query()
	wantZDR := strings.EqualFold(strings.TrimSpace(q.Get("zdr")), "true")
	wantOutMods := parseCSVQuery(q.Get("output_modalities"))
	wantParams := parseCSVQuery(q.Get("supported_parameters"))

	vk, hasVK := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly()
	models := s.enumerateConfiguredModels()
	out := make([]openRouterModelObject, 0, len(models))

	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		if wantZDR && !s.modelHasZDREndpoint(m.ID) {
			continue
		}
		inMods, outMods, params := inferModelModalitiesAndParams(m.ID, m.OwnedBy)
		if !sliceContainsAllFold(outMods, wantOutMods) {
			continue
		}
		if !sliceContainsAllFold(params, wantParams) {
			continue
		}

		pricing := buildOpenRouterPricing(m.ID, m.OwnedBy, m)

		modality := strings.Join(inMods, "+") + "->" + strings.Join(outMods, "+")
		out = append(out, openRouterModelObject{
			ID:            m.ID,
			Name:          m.ID,
			Created:       m.Created,
			ContextLength: m.ContextLength,
			Pricing:       pricing,
			Architecture: openRouterModelArchitecture{
				Modality:         modality,
				InputModalities:  inMods,
				OutputModalities: outMods,
				Tokenizer:        m.OwnedBy,
			},
			TopProvider: openRouterTopProvider{
				ContextLength:       m.ContextLength,
				MaxCompletionTokens: m.MaxOutputTokens,
				IsModerated:         false,
			},
			SupportedParameters: params,
		})
	}
	return out
}

func (s *ModelProxy) handleOpenRouterListModels(w http.ResponseWriter, r *http.Request) {
	items := s.filterOpenRouterModels(r)
	if err := writeJSON(w, map[string]any{
		"data": items,
	}); err != nil {
		s.logger.Errorw("Failed to encode OpenRouter model list response", "error", err)
	}
}

// HandleModelsCount implements GET /v1/models/count (OpenRouter /api/v1/models/count).
func (s *ModelProxy) HandleModelsCount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	items := s.filterOpenRouterModels(r)
	if err := writeJSON(w, map[string]any{
		"data": map[string]int{
			"count": len(items),
		},
	}); err != nil {
		s.logger.Errorw("Failed to encode models count response", "error", err)
	}
}

type openRouterEndpointDescriptor struct {
	Name                string                 `json:"name"`
	ModelName           string                 `json:"model_name"`
	ProviderName        string                 `json:"provider_name"`
	Tag                 string                 `json:"tag"`
	ContextLength       int                    `json:"context_length,omitempty"`
	MaxCompletionTokens int                    `json:"max_completion_tokens,omitempty"`
	Pricing             openRouterModelPricing `json:"pricing"`
	SupportedParameters []string               `json:"supported_parameters,omitempty"`
	ZDR                 bool                   `json:"zdr"`
	Status              int                    `json:"status"`
}

func (s *ModelProxy) buildEndpointDescriptor(providerName, region, modelID string, ep provider.AiEndpoint) openRouterEndpointDescriptor {
	enriched := enrichModelMetadata(openai.ModelObject{ID: modelID, OwnedBy: providerName})
	_, _, params := inferModelModalitiesAndParams(modelID, providerName)
	pricing := buildOpenRouterPricing(modelID, providerName, enriched)
	tag := providerName
	if region != "" && region != providerName {
		tag = providerName + "/" + region
	}
	return openRouterEndpointDescriptor{
		Name:                fmt.Sprintf("%s | %s", providerName, modelID),
		ModelName:           modelID,
		ProviderName:        providerName,
		Tag:                 tag,
		ContextLength:       enriched.ContextLength,
		MaxCompletionTokens: enriched.MaxOutputTokens,
		Pricing:             pricing,
		SupportedParameters: params,
		ZDR:                 isEndpointZDR(ep),
		Status:              0,
	}
}

// HandleModelEndpoints implements GET /v1/models/{author}/{slug}/endpoints (OpenRouter parity).
func (s *ModelProxy) HandleModelEndpoints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	raw := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	raw = strings.TrimSuffix(raw, "/endpoints")
	if decoded, err := url.PathUnescape(raw); err == nil {
		raw = decoded
	}
	modelID := strings.TrimSpace(raw)
	if modelID == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model_id", "Model ID is required")
		return
	}

	modelObj, found := s.findConfiguredModel(modelID)
	if !found {
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
		return
	}
	if vk, ok := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly(); ok {
		if !virtualKeyAllowsModel(vk, modelObj.ID, modelObj.OwnedBy) && !virtualKeyAllowsModel(vk, modelID, modelObj.OwnedBy) {
			protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
			return
		}
	}

	prov, reg, bareModel, err := s.resolveModelIdentifier(modelID)
	if err != nil {
		prov, reg, bareModel = "", "", modelObj.ID
	}
	matchedEPs, _ := s.sortedEndpoints(prov, reg, bareModel)
	if len(matchedEPs) == 0 && bareModel != modelObj.ID {
		matchedEPs, _ = s.sortedEndpoints("", "", modelObj.ID)
	}

	descriptors := make([]openRouterEndpointDescriptor, 0, len(matchedEPs))
	for _, ep := range matchedEPs {
		if ep == nil || ep.endpoint == nil {
			continue
		}
		mName := modelObj.ID
		if ep.modelStatus != nil && ep.modelStatus.Name != "" {
			mName = ep.modelStatus.Name
		}
		descriptors = append(descriptors, s.buildEndpointDescriptor(ep.endpoint.Provider(), ep.endpoint.Region(), mName, ep.endpoint))
	}

	if err := writeJSON(w, map[string]any{
		"data": map[string]any{
			"id":        modelObj.ID,
			"name":      modelObj.ID,
			"endpoints": descriptors,
		},
	}); err != nil {
		s.logger.Errorw("Failed to encode model endpoints response", "error", err)
	}
}

// HandleZDREndpoints implements GET /v1/endpoints/zdr (OpenRouter /api/v1/endpoints/zdr parity).
func (s *ModelProxy) HandleZDREndpoints(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	vk, hasVK := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly()

	s.mutex.RLock()
	descriptors := make([]openRouterEndpointDescriptor, 0)
	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		acctPrefix := region + "#acct-"
		var zdrEP provider.AiEndpoint
		for _, ep := range s.endpoints {
			if ep != nil && ep.Provider() == providerName && (ep.Region() == region || strings.HasPrefix(ep.Region(), acctPrefix)) {
				if isEndpointZDR(ep) {
					zdrEP = ep
					break
				}
			}
		}
		if zdrEP == nil {
			return false
		}
		for _, m := range models {
			if m == nil || strings.TrimSpace(m.Name) == "" {
				continue
			}
			if hasVK && !virtualKeyAllowsModel(vk, m.Name, providerName) {
				continue
			}
			descriptors = append(descriptors, s.buildEndpointDescriptor(providerName, region, m.Name, zdrEP))
		}
		return false
	})
	s.mutex.RUnlock()

	sort.Slice(descriptors, func(i, j int) bool {
		if descriptors[i].ProviderName != descriptors[j].ProviderName {
			return descriptors[i].ProviderName < descriptors[j].ProviderName
		}
		return descriptors[i].ModelName < descriptors[j].ModelName
	})

	if err := writeJSON(w, map[string]any{
		"data": descriptors,
	}); err != nil {
		s.logger.Errorw("Failed to encode ZDR endpoints response", "error", err)
	}
}

// HandleEmbeddingModels implements GET /v1/embeddings/models (OpenRouter /api/v1/embeddings/models).
func (s *ModelProxy) HandleEmbeddingModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	all := s.filterOpenRouterModels(r)
	embedModels := make([]openRouterModelObject, 0)
	for _, m := range all {
		if isEmbeddingModelID(m.ID) {
			embedModels = append(embedModels, m)
		}
	}
	if err := writeJSON(w, map[string]any{
		"data": embedModels,
	}); err != nil {
		s.logger.Errorw("Failed to encode embedding models response", "error", err)
	}
}

// LiteLLM Drop-In Endpoints: GET /model/info, GET /v1/model/info, POST /spend/calculate

// HandleLiteLLMModelInfo implements GET /model/info and GET /v1/model/info
// returning non-secret LiteLLM-compatible model metadata filtered by caller virtual key.
func (s *ModelProxy) HandleLiteLLMModelInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	vk, hasVK := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly()
	models := s.enumerateConfiguredModels()
	data := make([]map[string]any, 0, len(models))

	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		mode := "chat"
		if isEmbeddingModelID(m.ID) {
			mode = "embedding"
		} else if isImageModelID(m.ID, m.OwnedBy) {
			mode = "image_generation"
		} else if isAudioModelID(m.ID, m.OwnedBy) {
			mode = "audio_transcription"
		}

		var inputCostPerToken, outputCostPerToken float64
		if m.Pricing != nil {
			inputCostPerToken = m.Pricing.Prompt / 1e6
			outputCostPerToken = m.Pricing.Completion / 1e6
		}
		litellmModel := m.ID
		if m.OwnedBy != "" && !strings.Contains(m.ID, "/") {
			litellmModel = m.OwnedBy + "/" + m.ID
		}

		data = append(data, map[string]any{
			"model_name": m.ID,
			"litellm_params": map[string]any{
				"model": litellmModel,
			},
			"model_info": map[string]any{
				"id":                    m.ID,
				"max_tokens":            m.MaxOutputTokens,
				"max_input_tokens":      m.ContextLength,
				"max_output_tokens":     m.MaxOutputTokens,
				"input_cost_per_token":  inputCostPerToken,
				"output_cost_per_token": outputCostPerToken,
				"litellm_provider":      m.OwnedBy,
				"mode":                  mode,
			},
		})
	}

	if err := writeJSON(w, map[string]any{
		"data": data,
	}); err != nil {
		s.logger.Errorw("Failed to encode LiteLLM model info response", "error", err)
	}
}

type spendCalculateRequest struct {
	Model              string                         `json:"model"`
	PromptTokens       int32                          `json:"prompt_tokens,omitempty"`
	CompletionTokens   int32                          `json:"completion_tokens,omitempty"`
	Messages           []openai.Message               `json:"messages,omitempty"`
	CompletionResponse *openai.ChatCompletionResponse `json:"completion_response,omitempty"`
}

// HandleSpendCalculate implements POST /spend/calculate (LiteLLM drop-in parity).
func (s *ModelProxy) HandleSpendCalculate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		writeBodyReadError(w, err)
		return
	}

	var req spendCalculateRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	model := strings.TrimSpace(req.Model)
	if model == "" && req.CompletionResponse != nil {
		model = strings.TrimSpace(req.CompletionResponse.Model)
	}
	if model == "" {
		protocol.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}
	resolvedModel := s.resolveModelAlias(model)

	var usage openai.Usage
	if req.CompletionResponse != nil &&
		(req.CompletionResponse.Usage.PromptTokens > 0 || req.CompletionResponse.Usage.CompletionTokens > 0 || req.CompletionResponse.Usage.TotalTokens > 0) {
		usage = req.CompletionResponse.Usage
	} else {
		usage = openai.Usage{
			PromptTokens:     req.PromptTokens,
			CompletionTokens: req.CompletionTokens,
		}
		if usage.PromptTokens == 0 && len(req.Messages) > 0 {
			usage.PromptTokens = clampInt32(int64(protocol.EstimateChatTokens(&openai.ChatCompletionRequest{
				Model:    resolvedModel,
				Messages: req.Messages,
			})))
		}
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	}

	prov, reg, bareModel, parseErr := s.resolveModelIdentifier(resolvedModel)
	if parseErr != nil {
		bareModel = resolvedModel
	}
	calculatedCost := cost.CalculateChatCostForProviderRegion(prov, reg, bareModel, usage)

	if err := writeJSON(w, map[string]any{
		"cost":              calculatedCost,
		"response_cost":     calculatedCost,
		"model":             resolvedModel,
		"prompt_tokens":     usage.PromptTokens,
		"completion_tokens": usage.CompletionTokens,
		"total_tokens":      usage.TotalTokens,
	}); err != nil {
		s.logger.Errorw("Failed to encode spend calculate response", "error", err)
	}
}
