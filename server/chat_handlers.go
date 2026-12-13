package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goccy/go-json"
	"github.com/tidwall/gjson"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cache"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/diagnostics"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/payload"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/provider/openrouter"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
	"github.com/yanolja/ogem/utils/orderedmap"
)

const (
	cacheStoreTimeout     = 2 * time.Second
	maxCachedStreamChunks = 2048
)

func extractJSONModelField(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	res := gjson.GetBytes(body, "model")
	if res.Type == gjson.String {
		return strings.TrimSpace(res.String())
	}
	return ""
}

func sessionMetadataFromOrderedMap(m *orderedmap.Map) map[string]any {
	if m == nil {
		return nil
	}
	var out map[string]any
	for _, key := range []string{"session_id", "prompt_cache_key"} {
		if v, ok := m.Get(key); ok {
			if out == nil {
				out = make(map[string]any, 2)
			}
			out[key] = v
		}
	}
	return out
}

func sessionMetadataFromStringMap(m map[string]string) map[string]any {
	if len(m) == 0 {
		return nil
	}
	var out map[string]any
	for _, key := range []string{"session_id", "prompt_cache_key"} {
		if v, ok := m[key]; ok {
			if out == nil {
				out = make(map[string]any, 2)
			}
			out[key] = v
		}
	}
	return out
}

func (s *ModelProxy) applyRequestPayloadRules(body []byte, proto string, headers http.Header) []byte {
	eng := s.PayloadEngine()
	if eng == nil || !eng.Enabled() || len(body) == 0 {
		return body
	}
	out, _, err := eng.ApplyRequest(payload.MatchContext{
		Model:    extractJSONModelField(body),
		Protocol: proto,
		Headers:  headers,
	}, body)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Payload request rules skipped due to error", "protocol", proto, "error", err)
		}
		return body
	}
	return out
}

func (s *ModelProxy) applyResponsePayloadRules(body []byte, model, proto, providerName string, headers http.Header) []byte {
	eng := s.PayloadEngine()
	if eng == nil || !eng.Enabled() || len(body) == 0 {
		return body
	}
	out, _, err := eng.ApplyResponse(payload.MatchContext{
		Model:    model,
		Protocol: proto,
		Provider: providerName,
		Headers:  headers,
	}, body)
	if err != nil {
		if s.logger != nil {
			s.logger.Warnw("Payload response rules skipped due to error", "protocol", proto, "error", err)
		}
		return body
	}
	return out
}

func (s *ModelProxy) writeJSONWithPayloadRules(w http.ResponseWriter, r *http.Request, resp any, model, proto, providerName string) error {
	eng := s.PayloadEngine()
	if eng == nil || !eng.Enabled() {
		return writeJSON(w, resp)
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	var headers http.Header
	if r != nil {
		headers = r.Header
	}
	transformed := s.applyResponsePayloadRules(raw, model, proto, providerName, headers)
	w.Header().Set("Content-Type", "application/json")
	// #nosec G705 -- serialized JSON response body with explicit application/json and nosniff headers
	_, err = w.Write(transformed)
	return err
}

func (s *ModelProxy) spoolRequestError(
	r *http.Request,
	reqBody []byte,
	providerName string,
	model string,
	statusCode int,
	latency time.Duration,
	errMsg string,
) {
	sp := s.RequestSpool()
	if sp == nil || !sp.Enabled() {
		return
	}
	if !sp.ShouldCapture(statusCode, errors.New(errMsg)) {
		return
	}
	var method, path, reqID string
	var reqHeaders http.Header
	if r != nil {
		method = r.Method
		path = r.URL.Path
		reqHeaders = r.Header
		reqID = RequestIDFromContext(r.Context())
	}
	if err := sp.RecordError(&diagnostics.WireRecord{
		RequestID:      reqID,
		Timestamp:      time.Now().UTC(),
		Method:         method,
		Path:           path,
		Provider:       providerName,
		Model:          model,
		StatusCode:     statusCode,
		LatencyMs:      max(latency.Milliseconds(), 0),
		RequestHeaders: reqHeaders,
		RequestBody:    string(reqBody),
		Error:          errMsg,
	}); err != nil && s.logger != nil {
		s.logger.Warnw("Failed to spool error wire record", "request_id", reqID, "error", err)
	}
}

type explicitPriceLimitContextKey struct{}

func withExplicitPriceLimit(ctx context.Context, pl *routing.PriceLimit) context.Context {
	if pl == nil {
		return ctx
	}
	return context.WithValue(ctx, explicitPriceLimitContextKey{}, pl)
}

func explicitPriceLimitFromContext(ctx context.Context) *routing.PriceLimit {
	if ctx == nil {
		return nil
	}
	if pl, ok := ctx.Value(explicitPriceLimitContextKey{}).(*routing.PriceLimit); ok {
		return pl
	}
	return nil
}

func extractExplicitPriceLimit(bodyBytes []byte) *routing.PriceLimit {
	var env struct {
		Provider *struct {
			MaxPrice *routing.PriceLimit `json:"max_price"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(bodyBytes, &env); err == nil && env.Provider != nil && env.Provider.MaxPrice != nil {
		return env.Provider.MaxPrice
	}
	return nil
}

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
	w            http.ResponseWriter
	flusher      http.Flusher
	keepaliveCfg *protocol.KeepaliveConfig
	kw           *protocol.KeepaliveWriter
}

var openAIStreamSinkPool = sync.Pool{
	New: func() any {
		return &openAIChatStreamSink{}
	},
}

func acquireOpenAIChatStreamSink(w http.ResponseWriter, flusher http.Flusher, keepaliveCfg *protocol.KeepaliveConfig) *openAIChatStreamSink {
	sink, _ := openAIStreamSinkPool.Get().(*openAIChatStreamSink)
	if sink == nil {
		sink = &openAIChatStreamSink{}
	}
	sink.w = w
	sink.flusher = flusher
	sink.keepaliveCfg = keepaliveCfg
	sink.kw = nil
	return sink
}

func releaseOpenAIChatStreamSink(sink *openAIChatStreamSink) {
	if sink == nil {
		return
	}
	sink.Close()
	sink.w = nil
	sink.flusher = nil
	sink.keepaliveCfg = nil
	openAIStreamSinkPool.Put(sink)
}

func (s *openAIChatStreamSink) Close() {
	if s != nil && s.kw != nil {
		_ = s.kw.Close()
		s.kw = nil
	}
}

var sseFrameBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

const maxPooledSSEBufCap = 64 << 10

func (s *openAIChatStreamSink) writeRaw(b []byte) error {
	if s.kw != nil {
		_, err := s.kw.WriteFrame(b)
		return err
	}
	if _, err := s.w.Write(b); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

var sseDoneFrame = []byte("data: [DONE]\n\n")

func (s *openAIChatStreamSink) writeRawFrameWithBuf(buf *bytes.Buffer, payload []byte) error {
	buf.Reset()
	buf.Grow(len(payload) + 8)
	buf.WriteString("data: ")
	buf.Write(payload)
	buf.WriteString("\n\n")
	return s.writeRaw(buf.Bytes())
}

// WriteRawFrame writes a single raw OpenAI SSE JSON data payload ("data: <payload>\n\n")
// using the pooled frame buffer without JSON struct decoding or re-encoding.
func (s *openAIChatStreamSink) WriteRawFrame(data []byte) error {
	return s.writeSSEDataFrame(data)
}

func (s *openAIChatStreamSink) writeSSEDataFrame(payload []byte) error {
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, len(payload)+8))
	}
	err := s.writeRawFrameWithBuf(buf, payload)
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *openAIChatStreamSink) WriteStart(meta executionMeta) error {
	clearStreamDeadlines(s.w)
	setSSEHeaders(s.w)
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	s.flusher.Flush()
	if s.keepaliveCfg != nil && s.keepaliveCfg.Interval > 0 {
		s.kw = protocol.NewKeepaliveWriterWithConfig(s.w, s.flusher, *s.keepaliveCfg)
	}
	return nil
}

func (s *openAIChatStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	raw := append(buf.Bytes()[:0], "data: "...)
	if fastOut, ok := openai.AppendStreamChunkJSON(raw, chunk); ok {
		fastOut = append(fastOut, '\n', '\n')
		err := s.writeRaw(fastOut)
		if buf.Cap() <= maxPooledSSEBufCap {
			buf.Reset()
			sseFrameBufPool.Put(buf)
		}
		return err
	}
	buf.WriteString("data: ")
	if err := json.NewEncoder(buf).Encode(chunk); err != nil {
		if buf.Cap() <= maxPooledSSEBufCap {
			buf.Reset()
			sseFrameBufPool.Put(buf)
		}
		return err
	}
	// json.Encoder.Encode terminates with a single '\n'; add one more '\n' for SSE frame framing.
	buf.WriteByte('\n')
	err := s.writeRaw(buf.Bytes())
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *openAIChatStreamSink) WriteFinish() error {
	return s.writeRaw(sseDoneFrame)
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
	_ = s.writeSSEDataFrame(payload)
}

func (s *ModelProxy) HandleChatCompletions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	reqStart := time.Now()
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, bodyBuf, err := readBoundedBodyPooled(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}
	defer releaseBodyReadBuf(bodyBuf)

	bodyBytes = s.applyRequestPayloadRules(bodyBytes, "openai", httpRequest.Header)

	var openAiRequest openai.ChatCompletionRequest
	if err := json.Unmarshal(bodyBytes, &openAiRequest); err != nil {
		s.logger.Warnw("Invalid chat completions request JSON", "reason", classifyDecodeError(err))
		s.spoolRequestError(httpRequest, bodyBytes, "", "", http.StatusBadRequest, time.Since(reqStart), err.Error())
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	reqCtx := httpRequest.Context()
	if rawModel := strings.TrimSpace(openAiRequest.Model); rawModel != "" {
		reqCtx = withRequestedModel(reqCtx, rawModel)
	}
	if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled && routing.SessionIDFromContext(reqCtx) == "" {
		if sid := routing.ExtractSessionID(httpRequest.Header, sessionMetadataFromOrderedMap(openAiRequest.Metadata), "", affCfg); sid != "" {
			reqCtx = routing.WithSessionID(reqCtx, sid)
		}
	}
	if openAiRequest.Provider != nil && openAiRequest.Provider.MaxPrice != nil {
		if pl := extractExplicitPriceLimit(bodyBytes); pl != nil {
			reqCtx = withExplicitPriceLimit(reqCtx, pl)
		}
	}

	if openAiRequest.Stream != nil && *openAiRequest.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
			return
		}
		sink := acquireOpenAIChatStreamSink(httpResponse, flusher, s.getKeepaliveConfig())
		defer releaseOpenAIChatStreamSink(sink)
		committed, streamErr := s.executeChatStream(reqCtx, &openAiRequest, "/v1/chat/completions", sink)
		if streamErr != nil {
			ce := classifyError(streamErr)
			s.spoolRequestError(httpRequest, bodyBytes, "", openAiRequest.Model, ce.status, time.Since(reqStart), streamErr.Error())
			if !committed {
				handleError(httpResponse, streamErr)
			}
		}
		return
	}

	openAiResponse, meta, err := s.executeChatCompletion(reqCtx, &openAiRequest, "/v1/chat/completions")
	if err != nil {
		ce := classifyError(err)
		s.spoolRequestError(httpRequest, bodyBytes, meta.Provider, openAiRequest.Model, ce.status, time.Since(reqStart), err.Error())
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := s.writeJSONWithPayloadRules(httpResponse, httpRequest, openAiResponse, meta.Model, "openai", meta.Provider); err != nil {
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

func cloneChatRequestForEndpoint(src *openai.ChatCompletionRequest, ep *endpointStatus, model string) *openai.ChatCompletionRequest {
	var cp *openai.ChatCompletionRequest
	if isNativeGeminiEndpoint(ep) {
		cp = src.StripGatewayExtensionsPreserveSafety()
	} else {
		cp = src.StripGatewayExtensions()
	}
	if ep != nil && ep.endpoint != nil {
		targetProvider := ep.endpoint.Provider()
		if strings.EqualFold(targetProvider, "vertex") && strings.Contains(strings.ToLower(model), "claude") {
			targetProvider = "vclaude"
		}
		cp = routing.SanitizeThinkingForTarget(cp, targetProvider)
	}
	if cp.Model != model {
		if cp == src {
			copied := *cp
			cp = &copied
		}
		cp.Model = model
	}
	return cp
}

func withOpenRouterAttribution(ctx context.Context, ep *endpointStatus) context.Context {
	if ep == nil || ep.endpoint == nil || ep.endpoint.Provider() != "openrouter" {
		return ctx
	}
	attr := AppAttributionFromContext(ctx)
	if attr.Referer == "" && attr.Title == "" && attr.Categories == "" {
		return ctx
	}
	return openrouter.WithAttributionHeaders(ctx, openrouter.AttributionHeaders{
		Referer:    attr.Referer,
		Title:      attr.Title,
		Categories: attr.Categories,
	})
}

type preparedChatRequest struct {
	req              *openai.ChatCompletionRequest
	extraModels      []string
	providerPrefs    *routing.ProviderPreferences
	piiMasker        *security.PIIMasker
	maskPII          bool
	streamRedact     bool
	excludeReasoning bool
	includeUsageCost bool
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
	vk, hasVK := auth.IdentityFromContext(ctx).VirtualKeyReadOnly()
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

func isNonChatSpecialtyModel(modelID, providerName string) bool {
	if isEmbeddingModelID(modelID) || isImageModelID(modelID, providerName) || isAudioModelID(modelID, providerName) {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(lower, "rerank") ||
		strings.Contains(lower, "moderation") ||
		strings.Contains(lower, "scribe") ||
		strings.Contains(lower, "orpheus") ||
		strings.Contains(lower, "aura-") ||
		strings.Contains(lower, "nova-2-sonic") ||
		strings.Contains(lower, "nova-canvas") ||
		strings.Contains(lower, "eleven_")
}

func (s *ModelProxy) isFreeModel(modelID, providerName string) bool {
	if isNonChatSpecialtyModel(modelID, providerName) {
		return false
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(modelID)), ":free") {
		return true
	}
	if pricing, err := cost.GetModelPricingForProvider(providerName, modelID); err == nil {
		// Paid specialty endpoints bill per search/image/audio minute rather than token prices.
		if pricing.RerankCostPer1K > 0 || pricing.ImagePricing != nil || pricing.AudioPricing != nil {
			return false
		}
		return pricing.InputTokenPrice == 0 && pricing.OutputTokenPrice == 0
	}
	if preset, ok := compat.LookupPreset(providerName); ok && preset.Category == compat.CategoryLocal {
		return true
	}
	return false
}

func (s *ModelProxy) availableFreeModelIDs(ctx context.Context) []string {
	vk, hasVK := auth.IdentityFromContext(ctx).VirtualKeyReadOnly()
	models := s.enumerateConfiguredModels()
	out := make([]string, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		if s.isFreeModel(m.ID, m.OwnedBy) {
			out = append(out, m.ID)
		}
	}
	return out
}

// prepareChatRequest validates, resolves ogem/auto, openrouter/free & OpenRouter
// per-request models/provider preferences/reasoning/plugins, applies inbound PII
// masking, evaluates PhasePreCall guardrails, and runs middle-out context compression.
func (s *ModelProxy) prepareChatRequest(
	ctx context.Context,
	openAiRequest *openai.ChatCompletionRequest,
) (preparedChatRequest, error) {
	if openAiRequest == nil {
		return preparedChatRequest{}, BadRequestError{fmt.Errorf("no messages provided")}
	}
	if strings.TrimSpace(openAiRequest.PromptID) != "" {
		resolvedReq, promptErr := s.resolveChatPromptReference(ctx, openAiRequest)
		if promptErr != nil {
			return preparedChatRequest{}, promptErr
		}
		openAiRequest = resolvedReq
	}
	if len(openAiRequest.Messages) == 0 {
		return preparedChatRequest{}, BadRequestError{fmt.Errorf("no messages provided")}
	}
	if strings.TrimSpace(openAiRequest.Model) == "" && len(openAiRequest.Models) == 0 {
		return preparedChatRequest{}, BadRequestError{fmt.Errorf("model is required")}
	}

	effectiveReq, resolvedVariant, resolveErr := s.resolveInboundChatRequestDetailed(openAiRequest)
	if resolveErr != nil {
		return preparedChatRequest{}, resolveErr
	}

	var explicitPriceLimit *routing.PriceLimit
	if resolvedVariant != routing.VariantFree && openAiRequest.Provider != nil && openAiRequest.Provider.MaxPrice != nil {
		explicitPriceLimit = explicitPriceLimitFromContext(ctx)
	}
	providerPrefs, err := parseProviderPreferencesWithPriceLimit(effectiveReq.Provider, explicitPriceLimit)
	if err != nil {
		return preparedChatRequest{}, err
	}
	if resolvedVariant == routing.VariantFree {
		var base routing.ProviderPreferences
		if providerPrefs != nil {
			base = *providerPrefs
		}
		enforced := routing.ApplyVariantToPreferences(routing.VariantFree, base)
		providerPrefs = &enforced
	}

	extraModels := s.resolveFallbackModels(effectiveReq.Models, effectiveReq.Model)

	// Dynamic auto-routing (ogem/auto, openrouter/auto, auto) and free auto-routing (openrouter/free, ogem/free).
	if routing.IsFreeAutoModel(effectiveReq.Model) {
		availableFree := s.availableFreeModelIDs(ctx)
		decision, autoErr := routing.SelectFreeAutoModel(effectiveReq, availableFree)
		if autoErr != nil {
			return preparedChatRequest{}, UnavailableError{autoErr}
		}
		cp := *effectiveReq
		cp.Model = decision.SelectedModel
		effectiveReq = &cp
		extraModels = append(extraModels, decision.Fallbacks...)
		var base routing.ProviderPreferences
		if providerPrefs != nil {
			base = *providerPrefs
		}
		enforced := routing.ApplyVariantToPreferences(routing.VariantFree, base)
		providerPrefs = &enforced
	} else if routing.IsAutoModel(effectiveReq.Model) {
		available := s.availableModelIDs(ctx)
		decision, autoErr := routing.SelectAutoModel(effectiveReq, available, s.getAutoRouterConfig())
		if autoErr != nil {
			return preparedChatRequest{}, UnavailableError{autoErr}
		}
		cp := *effectiveReq
		cp.Model = decision.SelectedModel
		effectiveReq = &cp
		extraModels = append(extraModels, decision.Fallbacks...)
	}

	if providerPrefs != nil && providerPrefs.RequireParameters {
		providerPrefs.RequiredCaps = requiredCapabilitiesForChat(effectiveReq)
	}

	excludeReasoning := openAiRequest.Reasoning != nil && openAiRequest.Reasoning.Exclude != nil && *openAiRequest.Reasoning.Exclude
	includeUsageCost := openAiRequest.Usage != nil && openAiRequest.Usage.Include

	// Apply inbound PII masking before guardrails, transforms, cache lookup, or upstream dispatch.
	piiMasker, maskPII, streamPIIRedact := s.getPIIMasker()
	if maskPII && piiMasker != nil {
		if masked, _, maskErr := piiMasker.MaskChatRequest(effectiveReq); maskErr == nil && masked != nil {
			effectiveReq = masked
		}
	}

	// Evaluate PhasePreCall content guardrails (including adapted ContentFilter rules, fail-closed on block/error).
	guardedReq, guardErr := s.applyPreCallGuardrails(ctx, effectiveReq)
	if guardErr != nil {
		return preparedChatRequest{}, guardErr
	}
	effectiveReq = guardedReq

	// Apply OpenRouter-compatible middle-out context compression with fail-closed context validation.
	if hasMiddleOutTransform(effectiveReq.Transforms) {
		provHint, _, bareModel, parseErr := s.resolveModelIdentifier(effectiveReq.Model)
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
		transformed, applied, trErr := protocol.ApplyMiddleOutTransformStrict(effectiveReq, ctxWindow, reserveOutput)
		if trErr != nil {
			return preparedChatRequest{}, BadRequestError{trErr}
		}
		if applied && transformed != nil {
			effectiveReq = transformed
		}
	}

	return preparedChatRequest{
		req:              effectiveReq,
		extraModels:      extraModels,
		providerPrefs:    providerPrefs,
		piiMasker:        piiMasker,
		maskPII:          maskPII,
		streamRedact:     streamPIIRedact,
		excludeReasoning: excludeReasoning,
		includeUsageCost: includeUsageCost,
	}, nil
}

func stripChatResponseReasoning(resp *openai.ChatCompletionResponse) {
	if resp == nil {
		return
	}
	for i := range resp.Choices {
		resp.Choices[i].Message.ReasoningContent = nil
		resp.Choices[i].Message.ThinkingBlocks = nil
	}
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

func cloneChatCompletionResponse(src *openai.ChatCompletionResponse) (*openai.ChatCompletionResponse, error) {
	if src == nil {
		return nil, nil
	}
	raw, marshalErr := json.Marshal(src)
	if marshalErr != nil {
		return nil, marshalErr
	}
	var out openai.ChatCompletionResponse
	if unmarshalErr := json.Unmarshal(raw, &out); unmarshalErr != nil {
		return nil, unmarshalErr
	}
	return &out, nil
}

func extractSessionIDFromChatMetadata(req *openai.ChatCompletionRequest) string {
	if req == nil || req.Metadata == nil {
		return ""
	}
	raw, ok := req.Metadata.Get("session_id")
	if !ok {
		return ""
	}
	if s, isStr := raw.(string); isStr {
		return strings.TrimSpace(s)
	}
	return ""
}

func (s *ModelProxy) executeChatCompletion(
	ctx context.Context,
	openAiRequest *openai.ChatCompletionRequest,
	endpointPath string,
) (*openai.ChatCompletionResponse, executionMeta, error) {
	reqStart := time.Now()
	if openAiRequest != nil {
		if requestedModelFromContext(ctx) == "" && strings.TrimSpace(openAiRequest.Model) != "" {
			ctx = withRequestedModel(ctx, openAiRequest.Model)
		}
		if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled && routing.SessionIDFromContext(ctx) == "" {
			if sid := extractSessionIDFromChatMetadata(openAiRequest); sid != "" {
				ctx = routing.WithSessionID(ctx, sid)
			}
		}
	}
	prepared, prepErr := s.prepareChatRequest(ctx, openAiRequest)
	if prepErr != nil {
		return nil, executionMeta{Cache: cacheStatusBypass}, prepErr
	}
	effectiveReq := prepared.req
	piiMasker := prepared.piiMasker
	maskPII := prepared.maskPII

	cacheMgr := s.getCacheManager()
	cacheEnabled := s.isCacheEnabled()
	deterministicCacheable := cacheEnabled && isDeterministicCacheable(effectiveReq)
	useCache := cacheMgr != nil || deterministicCacheable

	// Check cache before upstream execution (enforcing virtual key & tenant admission first!).
	if useCache {
		primaryModel := effectiveReq.Model
		if grp, ok := s.resolveResidencyGroup(strings.TrimSpace(effectiveReq.Model)); ok && grp != nil {
			primaryModel = grp.Model
		} else {
			models := s.resolveModelChainWithExtra(effectiveReq.Model, prepared.extraModels)
			if len(models) > 0 {
				primaryModel = models[0]
			}
		}
		if err := s.validateVirtualKeyForModel(ctx, primaryModel); err != nil {
			return nil, executionMeta{Model: primaryModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, err
		}
		if err := s.admitTenantRequest(ctx, primaryModel, 0, 0); err != nil {
			return nil, executionMeta{Model: primaryModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, err
		}

		var (
			rawCachedResp   *openai.ChatCompletionResponse
			cachedRespOwned bool
		)
		if cacheMgr != nil {
			tenantID := cacheTenantPrefix(ctx)
			if lookupRes, err := cacheMgr.Lookup(ctx, effectiveReq, tenantID); err == nil && lookupRes != nil && lookupRes.Found && lookupRes.Entry != nil && lookupRes.Entry.Response != nil {
				rawCachedResp = lookupRes.Entry.Response
			}
		} else if deterministicCacheable && s.stateManager != nil {
			cachedResp, err := s.cachedResponse(ctx, effectiveReq)
			if err != nil {
				if s.logger != nil {
					s.logger.Warnw("Failed to get cached response", "error", err)
				}
			} else if cachedResp != nil {
				rawCachedResp = cachedResp
				cachedRespOwned = true
			}
		}

		if rawCachedResp != nil {
			respCopy := rawCachedResp
			if !cachedRespOwned {
				var cloneErr error
				respCopy, cloneErr = cloneChatCompletionResponse(rawCachedResp)
				if cloneErr != nil {
					return nil, executionMeta{Model: primaryModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, InternalServerError{fmt.Errorf("failed to clone cached response")}
				}
			}
			// Always enforce current outbound PII masking, reasoning exclusion, and PhasePostCall guardrails on cache hits.
			if maskPII && piiMasker != nil {
				maskChatResponsePII(piiMasker, respCopy)
			}
			if prepared.excludeReasoning {
				stripChatResponseReasoning(respCopy)
			}
			hitModel := respCopy.Model
			if hitModel == "" {
				hitModel = primaryModel
			}
			if postErr := s.applyPostCallGuardrails(ctx, hitModel, respCopy); postErr != nil {
				return nil, executionMeta{Model: hitModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, postErr
			}

			hitLease, admitErr := s.admitAndReserveInference(ctx, endpointPath, primaryModel, 0)
			if admitErr != nil {
				return nil, executionMeta{Model: primaryModel, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, admitErr
			}
			s.totalRequests.Add(1)
			meta := executionMeta{
				Provider:       "cache",
				Region:         "local",
				Model:          hitModel,
				RequestedModel: requestedModelFromContext(ctx),
				ResponseID:     respCopy.Id,
				TotalLatency:   time.Since(reqStart),
				CostUSD:        0,
				Cache:          cacheStatusHit,
				Hedged:         false,
			}
			hitLease.Settle(meta.Model, 0, 0)
			s.recordInferenceOutcome(ctx, endpointPath, "POST", 200, meta, "")
			s.recordGeneration(ctx, respCopy.Id, meta)
			return respCopy, meta, nil
		}
	}

	estTokens := protocol.EstimateChatTokens(effectiveReq)

	var (
		filterEndpoint  func(ep *endpointStatus) bool
		filterRejectErr error
	)
	if len(effectiveReq.SafetySettings) > 0 {
		filterEndpoint = isNativeGeminiEndpoint
		filterRejectErr = BadRequestError{fmt.Errorf("explicit safety_settings require a native Gemini backend (studio or vertex)")}
	}

	var (
		resp *openai.ChatCompletionResponse
		meta executionMeta
		err  error
	)
	if duringPipe := s.resolveDuringCallPipeline(ctx); duringPipe != nil {
		type execOutcome struct {
			resp *openai.ChatCompletionResponse
			meta executionMeta
		}
		outcome, duringRes, duringErr := guardrails.EvaluateDuringCall(
			ctx,
			duringPipe,
			guardrails.EvaluationInput{
				Phase:    guardrails.PhasePreCall,
				Model:    effectiveReq.Model,
				TenantID: cacheTenantPrefix(ctx),
				Content:  collectChatRequestPromptText(effectiveReq),
			},
			func(upstreamCtx context.Context) (execOutcome, error) {
				rOut, mOut, eOut := s.runChatUpstream(upstreamCtx, endpointPath, effectiveReq, prepared, estTokens, filterEndpoint, filterRejectErr)
				return execOutcome{resp: rOut, meta: mOut}, eOut
			},
		)
		if duringRes.Action == guardrails.ActionBlock || duringRes.Action == guardrails.ActionFlag {
			reason := duringRes.Reason
			if reason == "" {
				reason = "request blocked by during_call guardrail policy"
			}
			return nil, executionMeta{Model: effectiveReq.Model, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, GuardrailBlockedError{Status: http.StatusBadRequest, Reason: reason}
		}
		if duringErr != nil && errors.Is(duringErr, guardrails.ErrGuardrailFailed) {
			reason := duringRes.Reason
			if reason == "" {
				reason = "request blocked by during_call guardrail policy"
			}
			return nil, executionMeta{Model: effectiveReq.Model, TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, GuardrailBlockedError{Status: http.StatusBadRequest, Reason: reason}
		}
		resp = outcome.resp
		meta = outcome.meta
		err = duringErr
	} else {
		resp, meta, err = s.runChatUpstream(ctx, endpointPath, effectiveReq, prepared, estTokens, filterEndpoint, filterRejectErr)
	}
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

func (s *ModelProxy) runChatUpstream(
	execCtx context.Context,
	endpointPath string,
	effectiveReq *openai.ChatCompletionRequest,
	prepared preparedChatRequest,
	estTokens int,
	filterEndpoint func(ep *endpointStatus) bool,
	filterRejectErr error,
) (*openai.ChatCompletionResponse, executionMeta, error) {
	piiMasker := prepared.piiMasker
	maskPII := prepared.maskPII
	return executeModelOperation(execCtx, s, modelExecOptions[*openai.ChatCompletionResponse]{
		EndpointPath:    endpointPath,
		RawModel:        effectiveReq.Model,
		ExtraModels:     prepared.extraModels,
		ProviderPrefs:   prepared.providerPrefs,
		EstimatedTokens: estTokens,
		FilterEndpoint:  filterEndpoint,
		FilterRejectErr: filterRejectErr,
		ChatRequest:     effectiveReq,
		AllowHedge:      true,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.ChatCompletionResponse], error) {
			reqCopy := cloneChatRequestForEndpoint(effectiveReq, ep, resolvedModel)
			callCtx = withOpenRouterAttribution(callCtx, ep)
			out, callErr := ep.endpoint.GenerateChatCompletion(callCtx, reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, callErr
			}
			if out == nil {
				return endpointCallResult[*openai.ChatCompletionResponse]{}, fmt.Errorf("empty chat completion response")
			}

			// Apply outbound PII masking and OpenRouter reasoning exclusion when enabled.
			if maskPII && piiMasker != nil {
				maskChatResponsePII(piiMasker, out)
			}
			if prepared.excludeReasoning {
				stripChatResponseReasoning(out)
			}

			calculatedCost := cost.CalculateChatCostForProviderRegion(ep.endpoint.Provider(), ep.endpoint.Region(), resolvedModel, out.Usage)
			if out.Usage.Cost == nil && (calculatedCost > 0 || prepared.includeUsageCost) {
				c := calculatedCost
				out.Usage.Cost = &c
			}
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
	if openAiRequest != nil {
		if requestedModelFromContext(ctx) == "" && strings.TrimSpace(openAiRequest.Model) != "" {
			ctx = withRequestedModel(ctx, openAiRequest.Model)
		}
		if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled && routing.SessionIDFromContext(ctx) == "" {
			if sid := extractSessionIDFromChatMetadata(openAiRequest); sid != "" {
				ctx = routing.WithSessionID(ctx, sid)
			}
		}
	}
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

	var residencyGroup *routing.ResidencyGroup
	var modelChainBuf [4]string
	var models []string
	if grp, ok := s.resolveResidencyGroup(strings.TrimSpace(effectiveReq.Model)); ok && grp != nil {
		residencyGroup = grp
		if !grp.AllowFallbacks {
			// Strict data-residency compliance: never expand cross-model or caller-supplied fallbacks.
			models = append(modelChainBuf[:0], grp.Model)
		} else {
			models = s.resolveModelChainWithExtraBuf(modelChainBuf[:0], grp.Model, prepared.extraModels)
		}
	} else {
		models = s.resolveModelChainWithExtraBuf(modelChainBuf[:0], effectiveReq.Model, prepared.extraModels)
	}
	if len(models) == 0 {
		err := BadRequestError{fmt.Errorf("model is required")}
		s.recordInferenceOutcome(ctx, endpointPath, "POST", 400, executionMeta{TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, "invalid_model")
		return false, err
	}

	estInputTokens := protocol.EstimateChatTokens(effectiveReq)
	origPrimaryModel := models[0]
	models = s.applyPreCallFallbackSelection(models, estInputTokens, residencyGroup)
	reqModel := requestedModelFromContext(ctx)
	if reqModel == "" {
		reqModel = origPrimaryModel
	}

	// Check streaming replay cache before upstream dispatch (enforcing virtual-key & tenant admission first).
	if cacheMgr := s.getCacheManager(); cacheMgr != nil && !streamPIIRedact && len(s.resolvePostCallPipelines(ctx)) == 0 && s.resolveDuringCallPipeline(ctx) == nil {
		if err := s.validateVirtualKeyForModel(ctx, models[0]); err != nil {
			return false, err
		}
		if err := s.admitTenantRequest(ctx, models[0], 0, 0); err != nil {
			return false, err
		}
		tenantID := cacheTenantPrefix(ctx)
		if cachedChunks, hit, err := cacheMgr.GetStream(ctx, effectiveReq, tenantID); err == nil && hit && len(cachedChunks) > 0 {
			hitLease, admitErr := s.admitAndReserveInference(ctx, endpointPath, models[0], 0)
			if admitErr != nil {
				return false, admitErr
			}
			hitModel := models[0]
			if cachedChunks[0] != nil && cachedChunks[0].Model != "" {
				hitModel = cachedChunks[0].Model
			}
			meta := executionMeta{
				Provider:       "cache",
				Region:         "local",
				Model:          hitModel,
				RequestedModel: requestedModelFromContext(ctx),
				TotalLatency:   time.Since(reqStart),
				CostUSD:        0,
				Cache:          cacheStatusHit,
				Streamed:       true,
				Stream:         true,
			}
			if startErr := sink.WriteStart(meta); startErr != nil {
				hitLease.Release()
				return true, startErr
			}
			replayCh, replayErrCh := cache.ReplayStream(ctx, cachedChunks, 0)
			for chunk := range replayCh {
				if chunk == nil {
					continue
				}
				if prepared.excludeReasoning && len(chunk.Choices) > 0 {
					cp := *chunk
					cp.Choices = make([]openai.ChoiceDelta, len(chunk.Choices))
					copy(cp.Choices, chunk.Choices)
					for i := range cp.Choices {
						cp.Choices[i].Delta.ReasoningContent = nil
						cp.Choices[i].Delta.ThoughtSignature = nil
						cp.Choices[i].Delta.RedactedThinkingData = nil
					}
					chunk = &cp
				}
				if wErr := sink.WriteChunk(chunk); wErr != nil {
					hitLease.Settle(hitModel, 0, 0)
					return true, wErr
				}
			}
			if rErr := <-replayErrCh; rErr != nil {
				hitLease.Settle(hitModel, 0, 0)
				return true, rErr
			}
			if finErr := sink.WriteFinish(); finErr != nil {
				hitLease.Settle(hitModel, 0, 0)
				return true, finErr
			}
			hitLease.Settle(hitModel, 0, 0)
			s.recordInferenceOutcome(ctx, endpointPath, "POST", http.StatusOK, meta, "")
			return true, nil
		}
	}

	// Atomically reserve virtual-key quota and verify tenant admission before dispatching upstream.
	lease, admitErr := s.admitAndReserveInference(ctx, endpointPath, models[0], int64(estInputTokens))
	if admitErr != nil {
		ce := classifyError(admitErr)
		s.recordInferenceOutcome(ctx, endpointPath, "POST", ce.status, executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, ce.message)
		return false, admitErr
	}
	defer lease.Release()

	if err := s.enforceInboundTokenRateLimit(ctx, endpointPath, models[0], int64(estInputTokens)); err != nil {
		s.recordInferenceOutcome(ctx, endpointPath, "POST", 429, executionMeta{Model: models[0], TotalLatency: time.Since(reqStart), Cache: cacheStatusBypass}, "token_rate_limit_exceeded")
		return false, err
	}

	requireNativeGemini := len(effectiveReq.SafetySettings) > 0
	var seenModels map[string]struct{}

	var lastError error
	for modelIdx := 0; modelIdx < len(models); modelIdx++ {
		candidateModel := models[modelIdx]
		if ctx.Err() != nil {
			lastError = RequestTimeoutError{fmt.Errorf("request canceled")}
			break
		}
		if modelIdx > 0 {
			if err := s.validateVirtualKeyForModel(ctx, candidateModel); err != nil {
				continue
			}
			estCost := s.estimateOperationCost(endpointPath, candidateModel, estInputTokens)
			if err := s.admitTenantRequest(ctx, candidateModel, int64(estInputTokens), estCost); err != nil {
				continue
			}
		}

		desiredProvider, desiredRegion, modelOrAlias, err := s.resolveModelIdentifier(candidateModel)
		if err != nil {
			if s.logger != nil {
				s.logger.Warnw("Invalid model name", "error", err, "model", candidateModel)
			}
			lastError = BadRequestError{fmt.Errorf("invalid model name: %s", candidateModel)}
			continue
		}

		var activeResidency *routing.ResidencyGroup
		if modelIdx == 0 {
			activeResidency = residencyGroup
		}
		affinityModel := modelOrAlias
		if activeResidency != nil && activeResidency.Name != "" {
			affinityModel = activeResidency.Name
		}

		var (
			endpoints      []*endpointStatus
			selectedEP     *endpointStatus
			routerSelected bool
			routeErr       error
		)
		if prepared.providerPrefs != nil {
			endpoints, routeErr = s.sortedEndpointsWithContext(ctx, desiredProvider, desiredRegion, modelOrAlias, activeResidency)
			if routeErr == nil && len(endpoints) > 0 {
				endpoints, routeErr = s.applyProviderPreferences(endpoints, *prepared.providerPrefs)
				if routeErr != nil {
					lastError = routeErr
					continue
				}
				endpoints = s.prioritizeSessionAffinity(ctx, endpoints, affinityModel, effectiveReq)
			}
		} else {
			var allEndpoints []*endpointStatus
			selectedEP, allEndpoints, routerSelected, routeErr = s.intelligentRouteRequestWithResidency(ctx, desiredProvider, desiredRegion, modelOrAlias, effectiveReq, activeResidency)
			if routeErr == nil && len(allEndpoints) > 0 {
				if allEndpoints[0] == selectedEP {
					endpoints = allEndpoints
				} else {
					endpoints = make([]*endpointStatus, 0, len(allEndpoints))
					endpoints = append(endpoints, selectedEP)
					for _, ep := range allEndpoints {
						if ep != selectedEP {
							endpoints = append(endpoints, ep)
						}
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

		if requireNativeGemini {
			filtered := make([]*endpointStatus, 0, len(endpoints))
			selectedKept := false
			for _, ep := range endpoints {
				if isNativeGeminiEndpoint(ep) {
					filtered = append(filtered, ep)
					if ep == selectedEP {
						selectedKept = true
					}
				}
			}
			if routerSelected && !selectedKept && selectedEP != nil && s.router != nil {
				s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
				routerSelected = false
			}
			endpoints = filtered
			if len(endpoints) == 0 {
				lastError = BadRequestError{fmt.Errorf("explicit safety_settings require a native Gemini backend (studio or vertex)")}
				continue
			}
		}

		usedFallbackModel := modelIdx > 0 || !strings.EqualFold(candidateModel, origPrimaryModel)
		committed, succeeded, streamErr := s.streamAcrossEndpoints(
			ctx,
			endpoints,
			selectedEP,
			routerSelected,
			modelOrAlias,
			reqModel,
			usedFallbackModel,
			modelIdx < len(models)-1,
			effectiveReq,
			estInputTokens,
			endpointPath,
			reqStart,
			streamPIIRedact,
			prepared.excludeReasoning,
			prepared.includeUsageCost,
			piiMasker,
			&lease,
			sink,
		)
		if succeeded {
			// Fallback succeeded; return immediately so any earlier attempt error is discarded.
			return true, nil
		}
		if committed {
			// Error occurred after headers & chunks were already sent; emit safe SSE error frame without fake [DONE].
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
		// Inject error-class-specific fallback models (context_window, content_policy, rate_limit, etc.) next.
		if s.getFallbackPolicy() != nil {
			if seenModels == nil {
				seenModels = make(map[string]struct{}, len(models)+4)
				for _, m := range models {
					seenModels[strings.TrimSpace(m)] = struct{}{}
				}
			}
			if classFallbacks := s.resolveErrorClassFallbacks(candidateModel, streamErr, seenModels, residencyGroup); len(classFallbacks) > 0 {
				nextIdx := modelIdx + 1
				expanded := make([]string, 0, len(models)+len(classFallbacks))
				expanded = append(expanded, models[:nextIdx]...)
				expanded = append(expanded, classFallbacks...)
				expanded = append(expanded, models[nextIdx:]...)
				models = expanded
				continue
			}
		}
		if isInvalidRequestError(streamErr) {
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
	reqModel string,
	usedFallbackModel bool,
	hasFallbackModels bool,
	effectiveReq *openai.ChatCompletionRequest,
	estInputTokens int,
	endpointPath string,
	reqStart time.Time,
	streamPIIRedact bool,
	excludeReasoning bool,
	includeUsageCost bool,
	piiMasker *security.PIIMasker,
	lease *inferenceQuotaLease,
	sink streamSink,
) (committed bool, succeeded bool, err error) {
	var routerRecorded atomic.Bool
	defer func() {
		if routerSelected && !routerRecorded.Load() && selectedEP != nil && s.router != nil {
			s.router.ReleaseConnection(selectedEP.endpoint.Provider(), selectedEP.endpoint.Region())
		}
	}()

	if ct := s.CooldownTracker(); ct != nil && ct.HasActiveCooldowns() && len(endpoints) > 0 {
		var avail []*endpointStatus
		for i, ep := range endpoints {
			if ok, _ := ct.IsAvailable(ctx, ep.endpoint.Provider(), ep.endpoint.Region(), ep.modelStatus.Name, ep.endpoint.Region()); !ok {
				if avail == nil {
					avail = make([]*endpointStatus, 0, len(endpoints))
					avail = append(avail, endpoints[:i]...)
				}
				continue
			}
			if avail != nil {
				avail = append(avail, ep)
			}
		}
		if avail != nil {
			if len(avail) > 0 {
				endpoints = avail
			} else if hasFallbackModels {
				return false, false, RateLimitError{fmt.Errorf("all endpoints for model %s are in cooldown", modelOrAlias)}
			}
		}
	}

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

			prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
			if s.circuitBreakers != nil && !s.circuitBreakers.Allow(prov, reg) {
				continue
			}

			accepted, waiting, tpmReserved, rlErr := s.checkEndpointRateLimits(ctx, ep, modelOrAlias, estInputTokens)
			if rlErr != nil {
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				return false, false, rlErr
			}
			if !accepted {
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				if waiting > 0 && (bestEndpoint == nil || waiting < shortestWaiting) {
					bestEndpoint = ep
					shortestWaiting = waiting
				}
				continue
			}

			if ctx.Err() != nil {
				if tpmReserved {
					s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
				}
				if s.circuitBreakers != nil {
					s.circuitBreakers.ReleaseProbe(prov, reg)
				}
				return false, false, RequestTimeoutError{fmt.Errorf("request canceled")}
			}

			epCommitted, epErr := s.streamFromSingleEndpoint(
				ctx,
				ep,
				selectedEP,
				&routerRecorded,
				modelOrAlias,
				reqModel,
				usedFallbackModel,
				effectiveReq,
				estInputTokens,
				tpmReserved,
				endpointPath,
				reqStart,
				streamPIIRedact,
				excludeReasoning,
				includeUsageCost,
				piiMasker,
				lease,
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

		if bestEndpoint != nil && shortestWaiting > 0 {
			if waitAttempt < maxLocalRateLimitWaits {
				waitDur, shouldWait := boundedLocalRateLimitWait(shortestWaiting, hasFallbackModels, len(endpoints))
				if !shouldWait {
					if lastErr == nil {
						lastErr = RateLimitError{fmt.Errorf("local rate limit wait exceeded for model %s", modelOrAlias)}
					}
					break
				}
				if sleepErr := sleepWithContext(ctx, waitDur); sleepErr != nil {
					return false, false, RequestTimeoutError{fmt.Errorf("request canceled")}
				}
				continue
			}
			if lastErr == nil {
				lastErr = RateLimitError{fmt.Errorf("local rate limit exceeded for model %s", modelOrAlias)}
			}
		}
		break
	}

	if lastErr != nil {
		return false, false, lastErr
	}
	return false, false, UnavailableError{fmt.Errorf("no available endpoints")}
}

func choiceDeltaHasNonContentPayload(c *openai.ChoiceDelta) bool {
	if c == nil {
		return false
	}
	return (c.FinishReason != nil && *c.FinishReason != "") ||
		c.Delta.Role != nil ||
		c.Delta.ReasoningContent != nil ||
		(c.Delta.ThoughtSignature != nil && *c.Delta.ThoughtSignature != "") ||
		(c.Delta.RedactedThinkingData != nil && *c.Delta.RedactedThinkingData != "") ||
		c.Delta.Audio != nil ||
		c.Delta.Refusal != nil ||
		len(c.Delta.ToolCalls) > 0 ||
		c.Delta.FunctionCall != nil ||
		c.RawStopReason != "" ||
		c.StopSequence != nil
}

// streamAttemptState holds per-attempt streaming state on the stack of
// streamFromSingleEndpoint, avoiding heap-escaping nested closures and sync.Once.
type streamAttemptState struct {
	s                   *ModelProxy
	ctx                 context.Context
	attemptCancel       context.CancelFunc
	ep                  *endpointStatus
	prov                string
	reg                 string
	modelOrAlias        string
	reqModel            string
	usedFallbackModel   bool
	estInputTokens      int
	tpmReserved         bool
	endpointPath        string
	reqStart            time.Time
	callStart           time.Time
	streamPIIRedact     bool
	excludeReasoning    bool
	includeUsageCost    bool
	piiMasker           *security.PIIMasker
	guardrailPipelines  []*guardrails.Pipeline
	ownerID             string
	captureForCache     bool
	needsChoiceProc     bool
	canReuseChunk       bool
	defaultFingerprint  string
	sink                streamSink
	choiceStates        map[int]*choiceStreamPolicyState
	cachedChunks        []*openai.ChatCompletionStreamResponse
	committed           bool
	settled             bool
	receivedAnyChunk    bool
	usageSeen           bool
	observedUsage       openai.Usage
	emittedQuarterUnits int64
	lastChunkID         string
	lastCreated         int64
	reusableChunk       openai.ChatCompletionStreamResponse
	streamErr           error
}

func (a *streamAttemptState) getChoiceState(choiceIdx int) *choiceStreamPolicyState {
	if a.choiceStates == nil {
		a.choiceStates = make(map[int]*choiceStreamPolicyState, 2)
	}
	st, ok := a.choiceStates[choiceIdx]
	if !ok {
		var redactor *security.StreamPIIRedactor
		if a.streamPIIRedact && a.piiMasker != nil {
			redactor = security.NewStreamPIIRedactor(a.piiMasker, security.DefaultStreamLookaheadBytes)
		}
		st = &choiceStreamPolicyState{redactor: redactor}
		a.choiceStates[choiceIdx] = st
	}
	return st
}

func (a *streamAttemptState) commitStart() error {
	if a.committed {
		return nil
	}
	a.committed = true
	return a.sink.WriteStart(executionMeta{
		Provider:        a.prov,
		Region:          a.reg,
		Model:           a.ep.modelStatus.Name,
		providerHdr:     a.ep.providerHdr,
		regionHdr:       a.ep.regionHdr,
		modelHdr:        a.ep.modelHdr,
		RequestedModel:  a.reqModel,
		TotalLatency:    time.Since(a.reqStart),
		UpstreamLatency: time.Since(a.callStart),
		CostUSD:         0,
		Cache:           cacheStatusBypass,
		Hedged:          false,
		FallbackUsed:    isFallbackServed(a.reqModel, a.ep.modelStatus.Name, a.usedFallbackModel),
	})
}

func (a *streamAttemptState) settleConsumedUsage(lease *inferenceQuotaLease, statusCode int, upstreamLatency time.Duration, errMsg string) executionMeta {
	finalUsage := a.observedUsage
	if !a.usageSeen {
		finalUsage.PromptTokens = clampInt32(int64(a.estInputTokens))
		finalUsage.CompletionTokens = clampInt32(int64(protocol.TokensFromQuarterUnits(a.emittedQuarterUnits)))
		finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
	} else {
		if finalUsage.PromptTokens == 0 && a.estInputTokens > 0 {
			finalUsage.PromptTokens = clampInt32(int64(a.estInputTokens))
		}
		if finalUsage.TotalTokens == 0 || finalUsage.TotalTokens < finalUsage.PromptTokens+finalUsage.CompletionTokens {
			finalUsage.TotalTokens = finalUsage.PromptTokens + finalUsage.CompletionTokens
		}
	}

	var cachedToks, reasoningToks int64
	if finalUsage.PromptTokensDetails != nil {
		cachedToks = int64(finalUsage.PromptTokensDetails.CachedTokens)
	}
	if finalUsage.CompletionTokensDetails != nil {
		reasoningToks = int64(finalUsage.CompletionTokensDetails.ReasoningTokens)
	}

	fallbackUsed := isFallbackServed(a.reqModel, a.ep.modelStatus.Name, a.usedFallbackModel)
	calculatedCost := cost.CalculateChatCostForProviderRegion(a.prov, a.reg, a.ep.modelStatus.Name, finalUsage)
	streamMeta := executionMeta{
		Provider:        a.prov,
		Region:          a.reg,
		Model:           a.ep.modelStatus.Name,
		providerHdr:     a.ep.providerHdr,
		regionHdr:       a.ep.regionHdr,
		modelHdr:        a.ep.modelHdr,
		RequestedModel:  a.reqModel,
		ResponseID:      a.lastChunkID,
		TotalLatency:    time.Since(a.reqStart),
		UpstreamLatency: upstreamLatency,
		CostUSD:         calculatedCost,
		Cache:           cacheStatusBypass,
		Hedged:          false,
		FallbackUsed:    fallbackUsed,
		Streamed:        true,
		Stream:          true,
		InputTokens:     int64(finalUsage.PromptTokens),
		OutputTokens:    int64(finalUsage.CompletionTokens),
		CachedTokens:    cachedToks,
		ReasoningTokens: reasoningToks,
		TotalTokens:     int64(finalUsage.TotalTokens),
	}

	if !a.settled {
		a.settled = true
		if a.tpmReserved {
			a.s.getTPMTracker().Reconcile(tpmKeyFor(a.ep, a.modelOrAlias), a.estInputTokens, int(finalUsage.TotalTokens))
		}
		lease.Settle(a.ep.modelStatus.Name, int64(finalUsage.TotalTokens), calculatedCost)
		if a.s.router != nil && finalUsage.CompletionTokens > 0 && upstreamLatency > 0 {
			a.s.router.RecordOutputTokens(a.prov, a.reg, int(finalUsage.CompletionTokens), upstreamLatency)
		}
		a.s.recordInferenceOutcome(a.ctx, a.endpointPath, "POST", statusCode, streamMeta, errMsg)
		if statusCode < 400 {
			a.s.recordGeneration(a.ctx, a.lastChunkID, streamMeta)
		}
	}
	return streamMeta
}

func (a *streamAttemptState) flushChoice(choiceIdx int, st *choiceStreamPolicyState) error {
	if st == nil || st.redactor == nil || st.flushed {
		return nil
	}
	st.flushed = true
	remaining := st.redactor.Flush()
	if remaining == "" {
		return nil
	}
	safeTail, gErr := applyStreamOutputPolicies(a.ctx, a.guardrailPipelines, a.ep.modelStatus.Name, a.ownerID, st, remaining)
	if gErr != nil {
		return gErr
	}
	if safeTail == "" {
		return nil
	}
	if err := a.commitStart(); err != nil {
		return err
	}
	remCopy := safeTail
	chunk := openai.FinalizeStreamResponse(a.prov, a.reg, a.ep.modelStatus.Name, &openai.ChatCompletionStreamResponse{
		Id:      a.lastChunkID,
		Created: a.lastCreated,
		Choices: []openai.ChoiceDelta{
			{
				Index: clampInt32(int64(choiceIdx)),
				Delta: openai.MessageDelta{
					Content: &remCopy,
				},
			},
		},
	})
	return a.sink.WriteChunk(chunk)
}

func (a *streamAttemptState) flushAllChoices() error {
	if len(a.choiceStates) == 0 {
		return nil
	}
	indices := make([]int, 0, len(a.choiceStates))
	for idx := range a.choiceStates {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	for _, idx := range indices {
		if flushErr := a.flushChoice(idx, a.choiceStates[idx]); flushErr != nil {
			return flushErr
		}
	}
	return nil
}

func (a *streamAttemptState) processChunk(chunk *openai.ChatCompletionStreamResponse) bool {
	if chunk == nil {
		return true
	}
	a.receivedAnyChunk = true

	if chunk.Usage != nil && (chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 || chunk.Usage.TotalTokens > 0) {
		a.usageSeen = true
		if chunk.Usage.PromptTokens > 0 {
			a.observedUsage.PromptTokens = chunk.Usage.PromptTokens
		}
		if chunk.Usage.CompletionTokens > 0 {
			a.observedUsage.CompletionTokens = chunk.Usage.CompletionTokens
		}
		if chunk.Usage.TotalTokens > 0 {
			a.observedUsage.TotalTokens = chunk.Usage.TotalTokens
		}
		if chunk.Usage.PromptTokensDetails != nil {
			a.observedUsage.PromptTokensDetails = chunk.Usage.PromptTokensDetails
		}
		if chunk.Usage.CompletionTokensDetails != nil {
			a.observedUsage.CompletionTokensDetails = chunk.Usage.CompletionTokensDetails
		}
		if chunk.Usage.Cost != nil {
			a.observedUsage.Cost = chunk.Usage.Cost
		}
	}

	// Accumulate quarter-token units incrementally (zero allocation) in case upstream omits Usage.
	if !a.usageSeen && len(chunk.Choices) > 0 {
		for i := range chunk.Choices {
			d := &chunk.Choices[i].Delta
			if d.Content != nil && *d.Content != "" {
				a.emittedQuarterUnits += protocol.AccumulateTextTokenUnits(*d.Content)
			}
			if d.ReasoningContent != nil && *d.ReasoningContent != "" {
				a.emittedQuarterUnits += protocol.AccumulateTextTokenUnits(*d.ReasoningContent)
			}
			for j := range d.ToolCalls {
				if d.ToolCalls[j].Function != nil && d.ToolCalls[j].Function.Arguments != "" {
					a.emittedQuarterUnits += protocol.AccumulateTextTokenUnits(d.ToolCalls[j].Function.Arguments)
				}
			}
		}
	}

	var finalized *openai.ChatCompletionStreamResponse
	if a.canReuseChunk {
		a.reusableChunk = *chunk
		finalized = &a.reusableChunk
	} else {
		cp := *chunk
		finalized = &cp
	}

	if finalized.Id == "" {
		if a.lastChunkID != "" {
			finalized.Id = a.lastChunkID
		} else {
			finalized = openai.FinalizeStreamResponse(a.prov, a.reg, a.ep.modelStatus.Name, finalized)
			if chunk.ServiceTier != nil {
				stCopy := *chunk.ServiceTier
				finalized.ServiceTier = &stCopy
			}
			if chunk.SystemFingerprint != "" {
				finalized.SystemFingerprint = chunk.SystemFingerprint
			}
		}
	}
	if finalized.Created == 0 {
		finalized.Created = time.Now().Unix()
	}
	finalized.Model = a.ep.modelStatus.Name
	finalized.Object = "chat.completion.chunk"
	if finalized.SystemFingerprint == "" {
		finalized.SystemFingerprint = a.defaultFingerprint
	}
	if finalized.Usage != nil && finalized.Usage.Cost == nil {
		chunkCost := cost.CalculateChatCostForProviderRegion(a.prov, a.reg, a.ep.modelStatus.Name, *finalized.Usage)
		if chunkCost > 0 || a.includeUsageCost {
			uCopy := *finalized.Usage
			c := chunkCost
			uCopy.Cost = &c
			finalized.Usage = &uCopy
		}
	}
	a.lastChunkID = finalized.Id
	a.lastCreated = finalized.Created

	if len(finalized.Choices) > 0 {
		if !a.needsChoiceProc {
			// Zero-alloc fast path when PII redaction, stream guardrails, and reasoning exclusion are disabled.
			allKept := true
			for i := range finalized.Choices {
				c := &finalized.Choices[i]
				if (c.Delta.Content == nil || *c.Delta.Content == "") && !choiceDeltaHasNonContentPayload(c) {
					allKept = false
					break
				}
			}
			if !allKept {
				keptChoices := make([]openai.ChoiceDelta, 0, len(finalized.Choices))
				for i := range finalized.Choices {
					c := finalized.Choices[i]
					if (c.Delta.Content != nil && *c.Delta.Content != "") || choiceDeltaHasNonContentPayload(&c) {
						keptChoices = append(keptChoices, c)
					}
				}
				if len(keptChoices) == 0 && finalized.Usage == nil {
					return true
				}
				finalized.Choices = keptChoices
			}
		} else {
			keptChoices := make([]openai.ChoiceDelta, 0, len(finalized.Choices))
			for i := range finalized.Choices {
				c := finalized.Choices[i]
				if a.excludeReasoning {
					c.Delta.ReasoningContent = nil
					c.Delta.ThoughtSignature = nil
					c.Delta.RedactedThinkingData = nil
				}
				choiceIdx := int(c.Index)
				var st *choiceStreamPolicyState
				if a.streamPIIRedact || len(a.guardrailPipelines) > 0 {
					st = a.getChoiceState(choiceIdx)
				}
				hasFinish := c.FinishReason != nil && *c.FinishReason != ""

				if c.Delta.Content != nil && *c.Delta.Content != "" {
					deltaText := *c.Delta.Content
					if st != nil && st.redactor != nil {
						deltaText = st.redactor.Push(deltaText)
					}
					if deltaText == "" {
						c.Delta.Content = nil
					} else if len(a.guardrailPipelines) > 0 {
						safeText, gErr := applyStreamOutputPolicies(a.ctx, a.guardrailPipelines, a.ep.modelStatus.Name, a.ownerID, st, deltaText)
						if gErr != nil {
							a.streamErr = gErr
							a.attemptCancel()
							return false
						}
						safeCopy := safeText
						c.Delta.Content = &safeCopy
					} else if st != nil && st.redactor != nil {
						safeCopy := deltaText
						c.Delta.Content = &safeCopy
					}
				}

				// Flush buffered lookahead bytes through unified output policy BEFORE emitting finish_reason.
				if hasFinish && st != nil {
					if flushErr := a.flushChoice(choiceIdx, st); flushErr != nil {
						a.streamErr = flushErr
						a.attemptCancel()
						return false
					}
				}

				if (c.Delta.Content != nil && *c.Delta.Content != "") || choiceDeltaHasNonContentPayload(&c) {
					keptChoices = append(keptChoices, c)
				}
			}
			if len(keptChoices) == 0 && finalized.Usage == nil {
				// All choices were buffered in lookahead windows with no other metadata; wait for next delta or flush.
				return true
			}
			finalized.Choices = keptChoices
		}
	}

	if startErr := a.commitStart(); startErr != nil {
		a.streamErr = startErr
		a.attemptCancel()
		return false
	}
	if writeErr := a.sink.WriteChunk(finalized); writeErr != nil {
		a.streamErr = writeErr
		a.attemptCancel()
		return false
	}
	if a.captureForCache && len(a.cachedChunks) < maxCachedStreamChunks {
		if len(finalized.Choices) > 0 && &finalized.Choices[0] == &chunk.Choices[0] {
			clonedChoices := make([]openai.ChoiceDelta, len(finalized.Choices))
			copy(clonedChoices, finalized.Choices)
			finalized.Choices = clonedChoices
		}
		a.cachedChunks = append(a.cachedChunks, finalized)
	}
	return true
}

// rawOpenAIFrameHasSubstantiveContent performs a zero-alloc scan of a raw OpenAI
// SSE JSON payload to detect whether it carries substantive content (matching
// protocol.BootstrapChatStream's commit criterion before HTTP 200 headers are flushed).
func rawOpenAIFrameHasSubstantiveContent(raw []byte) bool {
	n := len(raw)
	for i := 0; i < n; {
		if raw[i] != '"' {
			i++
			continue
		}
		keyStart := i + 1
		j := keyStart
		for j < n {
			c := raw[j]
			if c == '"' {
				break
			}
			if c == '\\' {
				j += 2
				continue
			}
			j++
		}
		if j >= n {
			return false
		}
		keyEnd := j
		pos := j + 1
		for pos < n && raw[pos] <= ' ' {
			pos++
		}
		if pos >= n || raw[pos] != ':' {
			i = pos
			continue
		}
		valPos := pos + 1
		for valPos < n && raw[valPos] <= ' ' {
			valPos++
		}
		if valPos >= n {
			return false
		}
		switch string(raw[keyStart:keyEnd]) {
		case "content", "reasoning_content", "refusal", "finish_reason":
			if raw[valPos] == '"' && valPos+1 < n && raw[valPos+1] != '"' {
				return true
			}
		case "tool_calls":
			if raw[valPos] == '[' {
				k := valPos + 1
				for k < n && raw[k] <= ' ' {
					k++
				}
				if k < n && raw[k] != ']' {
					return true
				}
			}
		case "function_call", "audio":
			if raw[valPos] == '{' {
				return true
			}
		}
		i = valPos
	}
	return false
}

const maxPooledBootPendingCap = 16 << 10

// rawStreamAttempt pools per-attempt callback state and frame buffer for the
// zero-transcode RawOpenAIStreamEndpoint fast path, eliminating closure, bool,
// slice, and buffer heap allocations on every OpenAI-compatible SSE stream.
type rawStreamAttempt struct {
	rawSink           *openAIChatStreamSink
	frameBuf          bytes.Buffer
	ep                *endpointStatus
	prov              string
	reg               string
	reqModel          string
	usedFallbackModel bool
	reqStart          time.Time
	callStart         time.Time
	bootstrapActive   bool
	bootMaxFrames     int
	bootMaxBytes      int
	committed         bool
	receivedAny       bool
	bootPendingBuf    []byte
	bootPendingFrames int
	onFrameFn         func([]byte) error
}

var rawStreamAttemptPool = sync.Pool{
	New: func() any {
		a := &rawStreamAttempt{}
		a.frameBuf.Grow(512)
		a.onFrameFn = a.onFrame
		return a
	},
}

func (a *rawStreamAttempt) commitStart() error {
	if a.committed {
		return nil
	}
	a.committed = true
	return a.rawSink.WriteStart(executionMeta{
		Provider:        a.prov,
		Region:          a.reg,
		Model:           a.ep.modelStatus.Name,
		providerHdr:     a.ep.providerHdr,
		regionHdr:       a.ep.regionHdr,
		modelHdr:        a.ep.modelHdr,
		RequestedModel:  a.reqModel,
		TotalLatency:    time.Since(a.reqStart),
		UpstreamLatency: time.Since(a.callStart),
		CostUSD:         0,
		Cache:           cacheStatusBypass,
		Hedged:          false,
		FallbackUsed:    isFallbackServed(a.reqModel, a.ep.modelStatus.Name, a.usedFallbackModel),
	})
}

func (a *rawStreamAttempt) onFrame(data []byte) error {
	if a.committed {
		return a.rawSink.writeRawFrameWithBuf(&a.frameBuf, data)
	}
	if a.bootstrapActive &&
		!rawOpenAIFrameHasSubstantiveContent(data) &&
		a.bootPendingFrames+1 < a.bootMaxFrames &&
		len(a.bootPendingBuf)+len(data)+8 <= a.bootMaxBytes {
		a.bootPendingBuf = append(a.bootPendingBuf, "data: "...)
		a.bootPendingBuf = append(a.bootPendingBuf, data...)
		a.bootPendingBuf = append(a.bootPendingBuf, '\n', '\n')
		a.bootPendingFrames++
		return nil
	}
	if startErr := a.commitStart(); startErr != nil {
		return startErr
	}
	a.receivedAny = true
	if len(a.bootPendingBuf) > 0 {
		if err := a.rawSink.writeRaw(a.bootPendingBuf); err != nil {
			return err
		}
		a.bootPendingBuf = a.bootPendingBuf[:0]
	}
	return a.rawSink.writeRawFrameWithBuf(&a.frameBuf, data)
}

func releaseRawStreamAttempt(a *rawStreamAttempt) {
	if a == nil {
		return
	}
	if a.frameBuf.Cap() > maxPooledSSEBufCap {
		return
	}
	a.frameBuf.Reset()
	a.rawSink = nil
	a.ep = nil
	a.prov = ""
	a.reg = ""
	a.reqModel = ""
	a.usedFallbackModel = false
	a.bootstrapActive = false
	a.bootMaxFrames = 0
	a.bootMaxBytes = 0
	a.committed = false
	a.receivedAny = false
	a.bootPendingFrames = 0
	if cap(a.bootPendingBuf) > maxPooledBootPendingCap {
		a.bootPendingBuf = nil
	} else {
		a.bootPendingBuf = a.bootPendingBuf[:0]
	}
	rawStreamAttemptPool.Put(a)
}

// rawAnthropicStreamAttempt pools per-attempt callback state and frame buffer
// for the zero-transcode RawAnthropicStreamEndpoint fast path on /v1/messages.
type rawAnthropicStreamAttempt struct {
	anthSink          *anthropicStreamSink
	frameBuf          bytes.Buffer
	ep                *endpointStatus
	prov              string
	reg               string
	reqModel          string
	usedFallbackModel bool
	reqStart          time.Time
	callStart         time.Time
	bootstrapActive   bool
	bootMaxFrames     int
	bootMaxBytes      int
	committed         bool
	receivedAny       bool
	bootPendingBuf    []byte
	bootPendingFrames int
	onEventFn         func(eventType, data []byte) error
}

var rawAnthropicStreamAttemptPool = sync.Pool{
	New: func() any {
		a := &rawAnthropicStreamAttempt{}
		a.frameBuf.Grow(512)
		a.onEventFn = a.onEvent
		return a
	},
}

func isSubstantiveAnthropicSSEEvent(eventType []byte) bool {
	switch string(eventType) {
	case "content_block_delta", "message_delta", "message_stop":
		return true
	default:
		return false
	}
}

func appendRawAnthropicSSEFrame(dst, eventType, data []byte) []byte {
	if len(eventType) > 0 {
		dst = append(dst, "event: "...)
		dst = append(dst, eventType...)
		dst = append(dst, '\n')
	}
	dst = append(dst, "data: "...)
	dst = append(dst, data...)
	dst = append(dst, '\n', '\n')
	return dst
}

func (a *rawAnthropicStreamAttempt) commitStart() error {
	if a.committed {
		return nil
	}
	a.committed = true
	return a.anthSink.WriteStart(executionMeta{
		Provider:        a.prov,
		Region:          a.reg,
		Model:           a.ep.modelStatus.Name,
		providerHdr:     a.ep.providerHdr,
		regionHdr:       a.ep.regionHdr,
		modelHdr:        a.ep.modelHdr,
		RequestedModel:  a.reqModel,
		TotalLatency:    time.Since(a.reqStart),
		UpstreamLatency: time.Since(a.callStart),
		CostUSD:         0,
		Cache:           cacheStatusBypass,
		Hedged:          false,
		FallbackUsed:    isFallbackServed(a.reqModel, a.ep.modelStatus.Name, a.usedFallbackModel),
	})
}

func (a *rawAnthropicStreamAttempt) onEvent(eventType, data []byte) error {
	if a.committed {
		return a.anthSink.writeRawAnthropicEventWithBuf(&a.frameBuf, eventType, data)
	}
	need := len(data) + 8
	if len(eventType) > 0 {
		need += len(eventType) + 8
	}
	if a.bootstrapActive &&
		!isSubstantiveAnthropicSSEEvent(eventType) &&
		a.bootPendingFrames+1 < a.bootMaxFrames &&
		len(a.bootPendingBuf)+need <= a.bootMaxBytes {
		a.bootPendingBuf = appendRawAnthropicSSEFrame(a.bootPendingBuf, eventType, data)
		a.bootPendingFrames++
		return nil
	}
	if startErr := a.commitStart(); startErr != nil {
		return startErr
	}
	a.receivedAny = true
	if len(a.bootPendingBuf) > 0 {
		a.bootPendingBuf = appendRawAnthropicSSEFrame(a.bootPendingBuf, eventType, data)
		err := a.anthSink.writeRawBytes(a.bootPendingBuf)
		a.bootPendingBuf = a.bootPendingBuf[:0]
		return err
	}
	return a.anthSink.writeRawAnthropicEventWithBuf(&a.frameBuf, eventType, data)
}

func releaseRawAnthropicStreamAttempt(a *rawAnthropicStreamAttempt) {
	if a == nil {
		return
	}
	if a.frameBuf.Cap() > maxPooledSSEBufCap {
		return
	}
	a.frameBuf.Reset()
	a.anthSink = nil
	a.ep = nil
	a.prov = ""
	a.reg = ""
	a.reqModel = ""
	a.usedFallbackModel = false
	a.bootstrapActive = false
	a.bootMaxFrames = 0
	a.bootMaxBytes = 0
	a.committed = false
	a.receivedAny = false
	a.bootPendingFrames = 0
	if cap(a.bootPendingBuf) > maxPooledBootPendingCap {
		a.bootPendingBuf = nil
	} else {
		a.bootPendingBuf = a.bootPendingBuf[:0]
	}
	rawAnthropicStreamAttemptPool.Put(a)
}

func (s *ModelProxy) tryStreamRawAnthropicEndpoint(
	ctx context.Context,
	ep *endpointStatus,
	selectedEP *endpointStatus,
	routerRecorded *atomic.Bool,
	rawAnthropicEP provider.RawAnthropicStreamEndpoint,
	anthSink *anthropicStreamSink,
	reqCopy *openai.ChatCompletionRequest,
	modelOrAlias string,
	reqModel string,
	usedFallbackModel bool,
	estInputTokens int,
	tpmReserved bool,
	endpointPath string,
	reqStart time.Time,
	bootCfg protocol.BootstrapBufferConfig,
	bootEnabled bool,
	lease *inferenceQuotaLease,
) (handled bool, committed bool, probeSettled bool, err error) {
	prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()
	spanCtx, span := monitoring.StartGenAISpan(ctx, operationNameFromEndpointPath(endpointPath), prov, reg, ep.modelStatus.Name)
	defer span.End()

	callStart := time.Now()
	ra, _ := rawAnthropicStreamAttemptPool.Get().(*rawAnthropicStreamAttempt)
	if ra == nil {
		ra = &rawAnthropicStreamAttempt{}
		ra.frameBuf.Grow(512)
		ra.onEventFn = ra.onEvent
	}
	defer releaseRawAnthropicStreamAttempt(ra)

	bootMaxBytes := bootCfg.MaxBytes
	if bootMaxBytes <= 0 {
		bootMaxBytes = protocol.DefaultBootstrapMaxBytes
	}
	ra.anthSink = anthSink
	ra.ep = ep
	ra.prov = prov
	ra.reg = reg
	ra.reqModel = reqModel
	ra.usedFallbackModel = usedFallbackModel
	ra.reqStart = reqStart
	ra.callStart = callStart
	ra.bootstrapActive = bootEnabled && bootCfg.MaxFrames > 0
	ra.bootMaxFrames = bootCfg.MaxFrames
	ra.bootMaxBytes = bootMaxBytes
	ra.committed = false
	ra.receivedAny = false
	ra.bootPendingBuf = ra.bootPendingBuf[:0]
	ra.bootPendingFrames = 0

	summary, rawErr := rawAnthropicEP.GenerateRawAnthropicStream(withOpenRouterAttribution(spanCtx, ep), reqCopy, ra.onEventFn)
	if rawErr != nil && !ra.committed && errors.Is(rawErr, provider.ErrRawStreamUnsupported) {
		return false, false, false, nil
	}

	inToks := max(summary.InputTokens, 0)
	cachedToks := max(summary.CachedInputTokens, 0)
	cacheCreationToks := max(summary.CacheCreationTokens, 0)
	outToks := max(summary.OutputTokens, 0)
	totalPromptToks := inToks + cachedToks + cacheCreationToks

	var promptDetails openai.PromptTokensDetails
	observedUsage := openai.Usage{
		PromptTokens:     clampInt32(int64(totalPromptToks)),
		CompletionTokens: clampInt32(int64(outToks)),
		TotalTokens:      clampInt32(int64(totalPromptToks + outToks)),
	}
	if cachedToks > 0 || cacheCreationToks > 0 {
		promptDetails.CachedTokens = clampInt32(int64(cachedToks))
		promptDetails.CacheCreationTokens = clampInt32(int64(cacheCreationToks))
		observedUsage.PromptTokensDetails = &promptDetails
	}

	st := streamAttemptState{
		s:                 s,
		ctx:               ctx,
		ep:                ep,
		prov:              prov,
		reg:               reg,
		modelOrAlias:      modelOrAlias,
		reqModel:          reqModel,
		usedFallbackModel: usedFallbackModel,
		estInputTokens:    estInputTokens,
		tpmReserved:       tpmReserved,
		endpointPath:      endpointPath,
		reqStart:          reqStart,
		callStart:         callStart,
		sink:              anthSink,
		committed:         ra.committed,
		receivedAnyChunk:  ra.receivedAny,
		lastChunkID:       summary.ID,
		usageSeen:         totalPromptToks > 0 || outToks > 0,
		observedUsage:     observedUsage,
	}

	upstreamLatency := time.Since(callStart)
	if ep == selectedEP {
		routerRecorded.Store(true)
	}

	if rawErr != nil {
		if ctx.Err() != nil {
			st.streamErr = RequestTimeoutError{fmt.Errorf("request canceled")}
		} else {
			st.streamErr = rawErr
		}
		isClientCancel := ctx.Err() != nil
		if st.receivedAnyChunk || st.committed || isClientCancel {
			ce := classifyError(st.streamErr)
			meta := st.settleConsumedUsage(lease, ce.status, upstreamLatency, ce.message)
			monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, st.streamErr)
		} else {
			if tpmReserved {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
			}
			monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, st.streamErr)
		}

		s.recordRouterOutcome(ep, upstreamLatency, 0, false, st.streamErr.Error())
		_ = s.recordEndpointFailureHealth(ctx, prov, reg, ep.modelStatus.Name, st.streamErr, true)
		probeSettled = true
		if !isClientCancel {
			s.observeUpstreamFailure(ctx, prov, ep.modelStatus.Name, endpointPath, st.streamErr)
		}

		if retryAfter, isRL := classifyRateLimitError(st.streamErr); isRL {
			s.disableRateLimitedEndpointFor(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias), retryAfter)
			return true, st.committed, probeSettled, mapUpstreamRateLimitError(st.streamErr)
		}
		if isClientCancel {
			return true, st.committed, probeSettled, RequestTimeoutError{fmt.Errorf("request canceled")}
		}
		var httpErr *provider.HTTPStatusError
		if errors.As(st.streamErr, &httpErr) && httpErr != nil && httpErr.IsClientError() {
			return true, st.committed, probeSettled, mapUpstreamClientError(httpErr)
		}
		if errors.Is(st.streamErr, provider.ErrStreamTruncated) || errors.Is(st.streamErr, provider.ErrStreamIdleTimeout) {
			return true, st.committed, probeSettled, st.streamErr
		}
		if s.logger != nil {
			s.logger.Warnw("Raw Anthropic streaming endpoint failed",
				"provider", prov,
				"region", reg,
				"model", ep.modelStatus.Name,
				"error", st.streamErr,
			)
		}
		return true, st.committed, probeSettled, mapUpstreamStatusError(st.streamErr, InternalServerError{fmt.Errorf("failed to generate streaming completion")})
	}

	if !st.committed {
		if startErr := st.commitStart(); startErr != nil {
			meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, startErr.Error())
			monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, startErr)
			s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, startErr.Error())
			return true, st.committed, probeSettled, startErr
		}
		if len(ra.bootPendingBuf) > 0 {
			if writeErr := anthSink.writeRawBytes(ra.bootPendingBuf); writeErr != nil {
				meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, writeErr.Error())
				monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, writeErr)
				s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, writeErr.Error())
				return true, st.committed, probeSettled, writeErr
			}
		}
	}

	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(prov, reg)
		probeSettled = true
	}
	s.recordEndpointSuccessHealth(ctx, prov, reg, ep.modelStatus.Name)

	streamMeta := st.settleConsumedUsage(lease, http.StatusOK, upstreamLatency, "")
	monitoring.RecordGenAISpanResult(span, clampInt32(streamMeta.InputTokens), clampInt32(streamMeta.OutputTokens), clampInt32(streamMeta.CachedTokens), streamMeta.CostUSD, nil)
	s.recordRouterOutcome(ep, upstreamLatency, streamMeta.CostUSD, true, "")
	return true, true, probeSettled, nil
}

func (s *ModelProxy) streamFromSingleEndpoint(
	ctx context.Context,
	ep *endpointStatus,
	selectedEP *endpointStatus,
	routerRecorded *atomic.Bool,
	modelOrAlias string,
	reqModel string,
	usedFallbackModel bool,
	effectiveReq *openai.ChatCompletionRequest,
	estInputTokens int,
	tpmReserved bool,
	endpointPath string,
	reqStart time.Time,
	streamPIIRedact bool,
	excludeReasoning bool,
	includeUsageCost bool,
	piiMasker *security.PIIMasker,
	lease *inferenceQuotaLease,
	sink streamSink,
) (committed bool, err error) {
	prov, reg := ep.endpoint.Provider(), ep.endpoint.Region()

	// Guarantee any acquired HalfOpen circuit-breaker probe slot is settled cleanly
	// (either RecordSuccess, RecordFailure, or neutral ReleaseProbe) on every exit.
	probeSettled := false
	defer func() {
		if !probeSettled && s.circuitBreakers != nil {
			s.circuitBreakers.ReleaseProbe(prov, reg)
		}
	}()

	reqCopy := cloneChatRequestForEndpoint(effectiveReq, ep, ep.modelStatus.Name)
	if reqCopy.Stream == nil || !*reqCopy.Stream {
		if reqCopy == effectiveReq {
			cp := *reqCopy
			reqCopy = &cp
		}
		streamEnabled := true
		reqCopy.Stream = &streamEnabled
	}

	guardrailPipelines := s.resolvePostCallPipelines(ctx)
	cacheMgr := s.getCacheManager()
	captureForCache := cacheMgr != nil && !streamPIIRedact && len(guardrailPipelines) == 0
	bootCfg, bootEnabled := s.getStreamBootstrapConfig()
	payloadEng := s.PayloadEngine()

	// Zero-transcode raw Anthropic SSE passthrough fast path for /v1/messages when
	// the endpoint implements provider.RawAnthropicStreamEndpoint and no mutating,
	// caching, payload-rule, guardrail, or custom-overload-pattern features are active.
	if rawAnthropicEP, hasRawAnth := ep.endpoint.(provider.RawAnthropicStreamEndpoint); hasRawAnth {
		if anthSink, isAnthSink := sink.(*anthropicStreamSink); isAnthSink &&
			anthSink != nil &&
			(anthSink.keepaliveCfg == nil || anthSink.keepaliveCfg.Interval <= 0) &&
			!streamPIIRedact &&
			!excludeReasoning &&
			len(guardrailPipelines) == 0 &&
			!captureForCache &&
			(payloadEng == nil || !payloadEng.Enabled()) &&
			(!bootEnabled || len(bootCfg.OverloadPatterns) == 0) {
			handled, rawCommitted, rawProbeSettled, rawErr := s.tryStreamRawAnthropicEndpoint(
				ctx,
				ep,
				selectedEP,
				routerRecorded,
				rawAnthropicEP,
				anthSink,
				reqCopy,
				modelOrAlias,
				reqModel,
				usedFallbackModel,
				estInputTokens,
				tpmReserved,
				endpointPath,
				reqStart,
				bootCfg,
				bootEnabled,
				lease,
			)
			if handled {
				probeSettled = rawProbeSettled
				return rawCommitted, rawErr
			}
		}
	}

	// Zero-transcode raw OpenAI SSE passthrough fast path: eligible only when the
	// endpoint implements provider.RawOpenAIStreamEndpoint, the downstream sink is
	// *openAIChatStreamSink with keepalive disabled, and no stream-mutating, caching,
	// payload-rule, guardrail, or custom-overload-pattern features are active.
	rawEP, hasRawEP := ep.endpoint.(provider.RawOpenAIStreamEndpoint)
	rawSink, isOpenAISink := sink.(*openAIChatStreamSink)
	useRawPassthrough := hasRawEP &&
		isOpenAISink &&
		rawSink != nil &&
		(rawSink.keepaliveCfg == nil || rawSink.keepaliveCfg.Interval <= 0) &&
		!streamPIIRedact &&
		!excludeReasoning &&
		!includeUsageCost &&
		len(guardrailPipelines) == 0 &&
		!captureForCache &&
		(payloadEng == nil || !payloadEng.Enabled()) &&
		(!bootEnabled || len(bootCfg.OverloadPatterns) == 0)

	if useRawPassthrough {
		spanCtx, span := monitoring.StartGenAISpan(ctx, operationNameFromEndpointPath(endpointPath), prov, reg, ep.modelStatus.Name)
		defer span.End()

		callStart := time.Now()
		ra, _ := rawStreamAttemptPool.Get().(*rawStreamAttempt)
		if ra == nil {
			ra = &rawStreamAttempt{}
			ra.frameBuf.Grow(512)
			ra.onFrameFn = ra.onFrame
		}
		defer releaseRawStreamAttempt(ra)

		bootMaxBytes := bootCfg.MaxBytes
		if bootMaxBytes <= 0 {
			bootMaxBytes = protocol.DefaultBootstrapMaxBytes
		}
		ra.rawSink = rawSink
		ra.ep = ep
		ra.prov = prov
		ra.reg = reg
		ra.reqModel = reqModel
		ra.usedFallbackModel = usedFallbackModel
		ra.reqStart = reqStart
		ra.callStart = callStart
		ra.bootstrapActive = bootEnabled && bootCfg.MaxFrames > 0
		ra.bootMaxFrames = bootCfg.MaxFrames
		ra.bootMaxBytes = bootMaxBytes
		ra.committed = false
		ra.receivedAny = false
		ra.bootPendingBuf = ra.bootPendingBuf[:0]
		ra.bootPendingFrames = 0

		summary, rawErr := rawEP.GenerateRawOpenAIStream(withOpenRouterAttribution(spanCtx, ep), reqCopy, ra.onFrameFn)

		st := streamAttemptState{
			s:                 s,
			ctx:               ctx,
			ep:                ep,
			prov:              prov,
			reg:               reg,
			modelOrAlias:      modelOrAlias,
			reqModel:          reqModel,
			usedFallbackModel: usedFallbackModel,
			estInputTokens:    estInputTokens,
			tpmReserved:       tpmReserved,
			endpointPath:      endpointPath,
			reqStart:          reqStart,
			callStart:         callStart,
			sink:              sink,
			committed:         ra.committed,
			receivedAnyChunk:  ra.receivedAny,
			lastChunkID:       summary.ID,
		}
		if summary.Usage != nil {
			st.usageSeen = true
			st.observedUsage = *summary.Usage
		} else if summary.EstimatedOutput > 0 {
			st.emittedQuarterUnits = int64(summary.EstimatedOutput) * 4
		}

		upstreamLatency := time.Since(callStart)
		if ep == selectedEP {
			routerRecorded.Store(true)
		}

		if rawErr != nil {
			if ctx.Err() != nil {
				st.streamErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			} else {
				st.streamErr = rawErr
			}
			isClientCancel := ctx.Err() != nil
			if st.receivedAnyChunk || st.committed || isClientCancel {
				ce := classifyError(st.streamErr)
				meta := st.settleConsumedUsage(lease, ce.status, upstreamLatency, ce.message)
				monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, st.streamErr)
			} else {
				if tpmReserved {
					s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
				}
				monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, st.streamErr)
			}

			s.recordRouterOutcome(ep, upstreamLatency, 0, false, st.streamErr.Error())
			_ = s.recordEndpointFailureHealth(ctx, prov, reg, ep.modelStatus.Name, st.streamErr, true)
			probeSettled = true
			if !isClientCancel {
				s.observeUpstreamFailure(ctx, prov, ep.modelStatus.Name, endpointPath, st.streamErr)
			}

			if retryAfter, isRL := classifyRateLimitError(st.streamErr); isRL {
				s.disableRateLimitedEndpointFor(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias), retryAfter)
				return st.committed, mapUpstreamRateLimitError(st.streamErr)
			}
			if isClientCancel {
				return st.committed, RequestTimeoutError{fmt.Errorf("request canceled")}
			}
			var httpErr *provider.HTTPStatusError
			if errors.As(st.streamErr, &httpErr) && httpErr != nil && httpErr.IsClientError() {
				return st.committed, mapUpstreamClientError(httpErr)
			}
			if errors.Is(st.streamErr, provider.ErrStreamTruncated) || errors.Is(st.streamErr, provider.ErrStreamIdleTimeout) {
				return st.committed, st.streamErr
			}
			if s.logger != nil {
				s.logger.Warnw("Raw streaming endpoint failed",
					"provider", prov,
					"region", reg,
					"model", ep.modelStatus.Name,
					"error", st.streamErr,
				)
			}
			return st.committed, mapUpstreamStatusError(st.streamErr, InternalServerError{fmt.Errorf("failed to generate streaming completion")})
		}

		if !st.committed {
			if startErr := st.commitStart(); startErr != nil {
				meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, startErr.Error())
				monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, startErr)
				s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, startErr.Error())
				return st.committed, startErr
			}
			if len(ra.bootPendingBuf) > 0 {
				if writeErr := rawSink.writeRaw(ra.bootPendingBuf); writeErr != nil {
					meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, writeErr.Error())
					monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, writeErr)
					s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, writeErr.Error())
					return st.committed, writeErr
				}
			}
		}

		if finishErr := sink.WriteFinish(); finishErr != nil {
			meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, finishErr.Error())
			monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, finishErr)
			s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, finishErr.Error())
			return st.committed, finishErr
		}

		if s.circuitBreakers != nil {
			s.circuitBreakers.RecordSuccess(prov, reg)
			probeSettled = true
		}
		s.recordEndpointSuccessHealth(ctx, prov, reg, ep.modelStatus.Name)

		streamMeta := st.settleConsumedUsage(lease, http.StatusOK, upstreamLatency, "")
		monitoring.RecordGenAISpanResult(span, clampInt32(streamMeta.InputTokens), clampInt32(streamMeta.OutputTokens), clampInt32(streamMeta.CachedTokens), streamMeta.CostUSD, nil)
		s.recordRouterOutcome(ep, upstreamLatency, streamMeta.CostUSD, true, "")
		return true, nil
	}

	attemptCtx, attemptCancel := context.WithCancel(ctx)
	defer attemptCancel()

	spanCtx, span := monitoring.StartGenAISpan(attemptCtx, operationNameFromEndpointPath(endpointPath), prov, reg, ep.modelStatus.Name)
	defer span.End()

	callStart := time.Now()
	responseCh, errorCh := ep.endpoint.GenerateChatCompletionStream(withOpenRouterAttribution(spanCtx, ep), reqCopy)

	var (
		streamErr      error
		bootBuf        [4]*openai.ChatCompletionStreamResponse
		bufferedChunks []*openai.ChatCompletionStreamResponse
	)
	// StreamBootstrapBuffering: buffer initial stream frames BEFORE committing HTTP 200 SSE
	// headers so retryable overload/rate-limit errors returned on an HTTP-200 stream fail over
	// transparently to the next healthy endpoint. Uses stack bootBuf for zero-alloc bootstrap.
	if bootEnabled && bootCfg.MaxFrames > 0 {
		var bootErr error
		bufferedChunks, responseCh, errorCh, _, bootErr = protocol.BootstrapChatStreamInto(attemptCtx, responseCh, errorCh, bootCfg.MaxFrames, bootBuf[:0])
		if bootErr != nil {
			responseCh = nil
			errorCh = nil
			if !errors.Is(bootErr, protocol.ErrBootstrapEmpty) {
				streamErr = bootErr
			}
		}
	}

	ownerID := ""
	if captureForCache || len(guardrailPipelines) > 0 {
		ownerID = cacheTenantPrefix(ctx)
	}

	defaultFingerprint := ep.defaultFingerprint
	if defaultFingerprint == "" {
		defaultFingerprint = "open-gemini/" + prov + "/" + reg + "/" + ep.modelStatus.Name
	}

	var canReuseChunk bool
	if !captureForCache {
		switch sink.(type) {
		case *openAIChatStreamSink, *anthropicStreamSink, *responsesStreamSink, *geminiStreamSink:
			canReuseChunk = true
		}
	}

	st := streamAttemptState{
		s:                  s,
		ctx:                ctx,
		attemptCancel:      attemptCancel,
		ep:                 ep,
		prov:               prov,
		reg:                reg,
		modelOrAlias:       modelOrAlias,
		reqModel:           reqModel,
		usedFallbackModel:  usedFallbackModel,
		estInputTokens:     estInputTokens,
		tpmReserved:        tpmReserved,
		endpointPath:       endpointPath,
		reqStart:           reqStart,
		callStart:          callStart,
		streamPIIRedact:    streamPIIRedact,
		excludeReasoning:   excludeReasoning,
		includeUsageCost:   includeUsageCost,
		piiMasker:          piiMasker,
		guardrailPipelines: guardrailPipelines,
		ownerID:            ownerID,
		captureForCache:    captureForCache,
		needsChoiceProc:    streamPIIRedact || len(guardrailPipelines) > 0 || excludeReasoning,
		canReuseChunk:      canReuseChunk,
		defaultFingerprint: defaultFingerprint,
		sink:               sink,
		streamErr:          streamErr,
	}

	for _, chunk := range bufferedChunks {
		if st.streamErr != nil {
			break
		}
		if ctx.Err() != nil {
			st.streamErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			attemptCancel()
			break
		}
		if !st.processChunk(chunk) {
			break
		}
	}

	// Drain BOTH responseCh and errorCh cleanly: when errorCh closes with nil (common because
	// deferred close(errorCh) often runs before close(responseCh)), set errorCh = nil and keep
	// draining responseCh until it closes so final chunks and usage frames are NEVER dropped.
streamLoop:
	for st.streamErr == nil && (responseCh != nil || errorCh != nil) {
		select {
		case chunk, ok := <-responseCh:
			if !ok {
				responseCh = nil
				continue
			}
			if !st.processChunk(chunk) {
				break streamLoop
			}

		case errVal, ok := <-errorCh:
			if !ok {
				errorCh = nil
				continue
			}
			if errVal != nil {
				// Drain any already-queued chunks before propagating the terminal error.
				for responseCh != nil {
					select {
					case chunk, ok := <-responseCh:
						if !ok {
							responseCh = nil
						} else if !st.processChunk(chunk) {
							break streamLoop
						}
					default:
						responseCh = nil
					}
				}
				st.streamErr = errVal
				attemptCancel()
				break streamLoop
			}

		case <-ctx.Done():
			st.streamErr = RequestTimeoutError{fmt.Errorf("request canceled")}
			attemptCancel()
			break streamLoop
		}
	}

	upstreamLatency := time.Since(callStart)
	if ep == selectedEP {
		routerRecorded.Store(true)
	}

	if st.streamErr != nil {
		var gbErr GuardrailBlockedError
		isGuardrailBlock := errors.As(st.streamErr, &gbErr)
		isClientCancel := ctx.Err() != nil

		// Always settle consumed usage if upstream work started (chunks received, bytes committed,
		// guardrail abort, or client disconnect after upstream dispatch). Only skip settlement on
		// pre-commit upstream failure when failing over to another candidate endpoint/model.
		if st.receivedAnyChunk || st.committed || isGuardrailBlock || isClientCancel {
			ce := classifyError(st.streamErr)
			meta := st.settleConsumedUsage(lease, ce.status, upstreamLatency, ce.message)
			monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, st.streamErr)
		} else {
			if tpmReserved {
				s.getTPMTracker().Reconcile(tpmKeyFor(ep, modelOrAlias), estInputTokens, 0)
			}
			monitoring.RecordGenAISpanResult(span, 0, 0, 0, 0, st.streamErr)
		}

		if isGuardrailBlock {
			return st.committed, st.streamErr
		}

		s.recordRouterOutcome(ep, upstreamLatency, 0, false, st.streamErr.Error())
		_ = s.recordEndpointFailureHealth(ctx, prov, reg, ep.modelStatus.Name, st.streamErr, true)
		probeSettled = true
		if !isClientCancel {
			s.observeUpstreamFailure(ctx, prov, ep.modelStatus.Name, endpointPath, st.streamErr)
		}

		if retryAfter, isRL := classifyRateLimitError(st.streamErr); isRL {
			s.disableRateLimitedEndpointFor(ctx, ep, effectiveRateKey(ep.modelStatus, modelOrAlias), retryAfter)
			return st.committed, mapUpstreamRateLimitError(st.streamErr)
		}
		if isClientCancel {
			return st.committed, RequestTimeoutError{fmt.Errorf("request canceled")}
		}
		var httpErr *provider.HTTPStatusError
		if errors.As(st.streamErr, &httpErr) && httpErr != nil && httpErr.IsClientError() {
			return st.committed, mapUpstreamClientError(httpErr)
		}
		if errors.Is(st.streamErr, provider.ErrStreamTruncated) || errors.Is(st.streamErr, provider.ErrStreamIdleTimeout) {
			return st.committed, st.streamErr
		}
		if s.logger != nil {
			s.logger.Warnw("Streaming endpoint failed",
				"provider", prov,
				"region", reg,
				"model", ep.modelStatus.Name,
				"error", st.streamErr,
			)
		}
		return st.committed, mapUpstreamStatusError(st.streamErr, InternalServerError{fmt.Errorf("failed to generate streaming completion")})
	}

	// Flush all remaining buffered text across all choices through unified output policy before terminating.
	if flushErr := st.flushAllChoices(); flushErr != nil {
		ce := classifyError(flushErr)
		meta := st.settleConsumedUsage(lease, ce.status, upstreamLatency, ce.message)
		monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, flushErr)
		var gbErr GuardrailBlockedError
		if errors.As(flushErr, &gbErr) {
			return st.committed, flushErr
		}
		s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, flushErr.Error())
		return st.committed, InternalServerError{fmt.Errorf("failed to flush streaming response")}
	}

	if !st.committed {
		if startErr := st.commitStart(); startErr != nil {
			meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, startErr.Error())
			monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, startErr)
			s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, startErr.Error())
			return st.committed, startErr
		}
	}

	if finishErr := sink.WriteFinish(); finishErr != nil {
		meta := st.settleConsumedUsage(lease, http.StatusInternalServerError, upstreamLatency, finishErr.Error())
		monitoring.RecordGenAISpanResult(span, clampInt32(meta.InputTokens), clampInt32(meta.OutputTokens), clampInt32(meta.CachedTokens), meta.CostUSD, finishErr)
		s.recordRouterOutcome(ep, upstreamLatency, meta.CostUSD, false, finishErr.Error())
		return st.committed, finishErr
	}

	if s.circuitBreakers != nil {
		s.circuitBreakers.RecordSuccess(prov, reg)
		probeSettled = true
	}
	s.recordEndpointSuccessHealth(ctx, prov, reg, ep.modelStatus.Name)

	if captureForCache && len(st.cachedChunks) > 0 && len(st.cachedChunks) < maxCachedStreamChunks {
		cacheCtx, cacheCancel := context.WithTimeout(
			auth.WithIdentity(context.Background(), auth.IdentityFromContext(ctx)),
			cacheStoreTimeout,
		)
		if err := cacheMgr.SetStream(cacheCtx, effectiveReq, st.cachedChunks, ownerID, 0); err != nil && s.logger != nil {
			s.logger.Warnw("Failed to store streaming response in cache", "error", err)
		}
		cacheCancel()
	}

	streamMeta := st.settleConsumedUsage(lease, http.StatusOK, upstreamLatency, "")
	monitoring.RecordGenAISpanResult(span, clampInt32(streamMeta.InputTokens), clampInt32(streamMeta.OutputTokens), clampInt32(streamMeta.CachedTokens), streamMeta.CostUSD, nil)
	s.recordRouterOutcome(ep, upstreamLatency, streamMeta.CostUSD, true, "")

	return true, nil
}

func (s *ModelProxy) cachedResponse(ctx context.Context, request *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	cacheKey, err := generateCacheKeyWithPolicy(ctx, request, s.policyVersion())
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
	cacheKey, err := generateCacheKeyWithPolicy(ctx, request, s.policyVersion())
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

type deterministicCacheKeyEnvelope struct {
	PolicyVersion       string                       `json:"policy_version,omitempty"`
	Model               string                       `json:"model"`
	Messages            []openai.Message             `json:"messages"`
	Tools               []openai.Tool                `json:"tools,omitempty"`
	ToolChoice          *openai.ToolChoice           `json:"tool_choice,omitempty"`
	ParallelToolCalls   *bool                        `json:"parallel_tool_calls,omitempty"`
	Functions           []openai.LegacyFunction      `json:"functions,omitempty"`
	FunctionCall        *openai.LegacyFunctionChoice `json:"function_call,omitempty"`
	ResponseFormat      *openai.ResponseFormat       `json:"response_format,omitempty"`
	Seed                *int32                       `json:"seed,omitempty"`
	Stop                *openai.StopSequences        `json:"stop,omitempty"`
	Temperature         *float32                     `json:"temperature,omitempty"`
	TopP                *float32                     `json:"top_p,omitempty"`
	TopK                *float32                     `json:"top_k,omitempty"`
	MaxTokens           *int32                       `json:"max_tokens,omitempty"`
	MaxCompletionTokens *int32                       `json:"max_completion_tokens,omitempty"`
	CandidateCount      *int32                       `json:"n,omitempty"`
	FrequencyPenalty    *float32                     `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float32                     `json:"presence_penalty,omitempty"`
	LogitBias           map[string]float32           `json:"logit_bias,omitempty"`
	Logprobs            *bool                        `json:"logprobs,omitempty"`
	TopLogprobs         *int32                       `json:"top_logprobs,omitempty"`
	ServiceTier         *string                      `json:"service_tier,omitempty"`
	User                *string                      `json:"user,omitempty"`
	Audio               *openai.Audio                `json:"audio,omitempty"`
	Modalities          *[]string                    `json:"modalities,omitempty"`
	ResponseModalities  []string                     `json:"response_modalities,omitempty"`
	Prediction          *openai.Prediction           `json:"prediction,omitempty"`
	ReasoningEffort     *string                      `json:"reasoning_effort,omitempty"`
	Reasoning           *openai.OpenRouterReasoning  `json:"reasoning,omitempty"`
	Thinking            *openai.ThinkingConfig       `json:"thinking,omitempty"`
	Verbosity           *string                      `json:"verbosity,omitempty"`
	WebSearchOptions    *openai.WebSearchOptions     `json:"web_search_options,omitempty"`
	ProviderPrefs       *openai.ProviderRoutingPrefs `json:"provider_prefs,omitempty"`
	SafetySettings      []openai.SafetySetting       `json:"safety_settings,omitempty"`
	Transforms          []string                     `json:"transforms,omitempty"`
	Plugins             []openai.OpenRouterPlugin    `json:"plugins,omitempty"`
	Route               string                       `json:"route,omitempty"`
}

func generateCacheKey(ctx context.Context, request *openai.ChatCompletionRequest) (string, error) {
	return generateCacheKeyWithPolicy(ctx, request, "")
}

func generateCacheKeyWithPolicy(ctx context.Context, request *openai.ChatCompletionRequest, policyVersion string) (string, error) {
	hasher := sha256.New()
	env := deterministicCacheKeyEnvelope{
		PolicyVersion: policyVersion,
	}
	if request != nil {
		env.Model = request.Model
		env.Messages = request.Messages
		env.Tools = request.Tools
		env.ToolChoice = request.ToolChoice
		env.ParallelToolCalls = request.ParallelToolCalls
		env.Functions = request.Functions
		env.FunctionCall = request.FunctionCall
		env.ResponseFormat = request.ResponseFormat
		env.Seed = request.Seed
		env.Stop = request.StopSequences
		env.Temperature = request.Temperature
		env.TopP = request.TopP
		env.TopK = request.TopK
		env.MaxTokens = request.MaxTokens
		env.MaxCompletionTokens = request.MaxCompletionTokens
		env.CandidateCount = request.CandidateCount
		env.FrequencyPenalty = request.FrequencyPenalty
		env.PresencePenalty = request.PresencePenalty
		env.LogitBias = request.LogitBias
		env.Logprobs = request.Logprobs
		env.TopLogprobs = request.TopLogprobs
		env.ServiceTier = request.ServiceTier
		env.User = request.User
		env.Audio = request.Audio
		env.Modalities = request.Modalities
		env.ResponseModalities = request.ResponseModalities
		env.Prediction = request.Prediction
		env.ReasoningEffort = request.ReasoningEffort
		env.Reasoning = request.Reasoning
		env.Thinking = request.Thinking
		env.Verbosity = request.Verbosity
		env.WebSearchOptions = request.WebSearchOptions
		env.ProviderPrefs = request.Provider
		env.SafetySettings = request.SafetySettings
		env.Transforms = request.Transforms
		env.Plugins = request.Plugins
		env.Route = request.Route
	}
	requestBytes, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	hasher.Write(requestBytes)
	hash := hex.EncodeToString(hasher.Sum(nil))
	return fmt.Sprintf("ogem:cache:%s:%s", cacheTenantPrefix(ctx), hash), nil
}
