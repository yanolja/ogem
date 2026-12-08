package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/goccy/go-json"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/security"
)

const (
	defaultRealtimeUpstreamURL  = "wss://api.openai.com/v1/realtime"
	streamGuardrailOverlapBytes = 128
)

type realtimeAuthorizedContextKey struct{}

// proxyCacheEmbedder adapts ModelProxy.generateEmbedding to cache.Embedder so
// semantic response caching uses the proxy's real configured embedding providers.
type proxyCacheEmbedder struct {
	proxy *ModelProxy
}

func (e *proxyCacheEmbedder) Embed(ctx context.Context, model string, text string) ([]float32, error) {
	if e == nil || e.proxy == nil {
		return nil, fmt.Errorf("proxy is not initialized")
	}
	resolvedModel := strings.TrimSpace(model)
	if resolvedModel == "" {
		resolvedModel = "text-embedding-3-small"
	}
	resp, _, err := e.proxy.generateEmbedding(ctx, &openai.EmbeddingRequest{
		Model: resolvedModel,
		Input: []string{text},
	})
	if err != nil {
		return nil, err
	}
	if resp == nil || len(resp.Data) == 0 || len(resp.Data[0].Embedding) == 0 {
		return nil, fmt.Errorf("empty embedding response")
	}
	return resp.Data[0].Embedding, nil
}

// buildGuardrailsPipeline constructs a fail-closed guardrails.Pipeline from config.
func buildGuardrailsPipeline(cfg *config.GuardrailsConfig, logger *zap.SugaredLogger) (*guardrails.Pipeline, io.Closer, error) {
	if cfg == nil || !cfg.Enabled {
		return nil, nil, nil
	}

	failureMode := guardrails.FailureModeClosed
	if strings.TrimSpace(cfg.FailureMode) != "" {
		parsed, err := guardrails.ParseFailureMode(cfg.FailureMode)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid guardrails.failure_mode: %w", err)
		}
		failureMode = parsed
	}

	pipeline := guardrails.NewPipeline(failureMode)
	if logger != nil {
		pipeline.SetLogger(logger)
	}

	if cfg.BlockPromptInjection {
		pipeline.Add(guardrails.NewPromptInjectionGuardrail(guardrails.PromptInjectionConfig{
			Phases: []guardrails.Phase{guardrails.PhasePreCall},
		}))
	}

	if len(cfg.BlockedKeywords) > 0 {
		kwAction := guardrails.ActionBlock
		if rawAction := strings.TrimSpace(cfg.KeywordAction); rawAction != "" {
			parsedAction, err := guardrails.ParseAction(rawAction)
			if err != nil || (parsedAction != guardrails.ActionBlock && parsedAction != guardrails.ActionMask) {
				return nil, nil, fmt.Errorf("invalid guardrails.keyword_action %q: must be block or mask", cfg.KeywordAction)
			}
			kwAction = parsedAction
		}
		kwRail, err := guardrails.NewTopicKeywordGuardrail(guardrails.TopicKeywordConfig{
			Keywords: cfg.BlockedKeywords,
			Action:   kwAction,
			Phases:   []guardrails.Phase{guardrails.PhasePreCall, guardrails.PhasePostCall, guardrails.PhaseStream},
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to build keyword guardrail: %w", err)
		}
		pipeline.Add(kwRail)
	}

	if cfg.MaxInputChars > 0 {
		maxInRail, err := guardrails.NewMaxContentLengthGuardrail(guardrails.MaxContentLengthConfig{
			Name:     "max_input_length",
			MaxChars: cfg.MaxInputChars,
			Phases:   []guardrails.Phase{guardrails.PhasePreCall},
		})
		if err != nil {
			return nil, nil, err
		}
		pipeline.Add(maxInRail)
	}

	if cfg.MaxOutputChars > 0 {
		maxOutRail, err := guardrails.NewMaxContentLengthGuardrail(guardrails.MaxContentLengthConfig{
			Name:     "max_output_length",
			MaxChars: cfg.MaxOutputChars,
			Phases:   []guardrails.Phase{guardrails.PhasePostCall},
		})
		if err != nil {
			return nil, nil, err
		}
		pipeline.Add(maxOutRail)
	}

	var closer io.Closer
	if strings.TrimSpace(cfg.WebhookURL) != "" {
		var timeout time.Duration
		if strings.TrimSpace(cfg.WebhookTimeout) != "" {
			parsed, err := time.ParseDuration(strings.TrimSpace(cfg.WebhookTimeout))
			if err != nil || parsed <= 0 {
				return nil, nil, fmt.Errorf("invalid guardrails.webhook_timeout %q", cfg.WebhookTimeout)
			}
			timeout = parsed
		}
		webhookRail, err := guardrails.NewWebhookGuardrail(guardrails.WebhookConfig{
			URL:                  cfg.WebhookURL,
			Headers:              cfg.WebhookHeaders,
			Timeout:              timeout,
			FailureMode:          failureMode,
			AllowPrivateNetworks: cfg.AllowPrivateNetworks,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to initialize webhook guardrail: %w", err)
		}
		pipeline.Add(webhookRail)
		closer = webhookRail
	}

	return pipeline, closer, nil
}

func cloneMessagesForGuardrails(src []openai.Message) []openai.Message {
	dst := make([]openai.Message, len(src))
	for i, m := range src {
		cp := m
		if m.Content != nil {
			mc := &openai.MessageContent{}
			if m.Content.String != nil {
				s := *m.Content.String
				mc.String = &s
			}
			if len(m.Content.Parts) > 0 {
				mc.Parts = make([]openai.Part, len(m.Content.Parts))
				for j, p := range m.Content.Parts {
					pc := p
					if p.Text != nil {
						t := *p.Text
						pc.Text = &t
					}
					if p.Content.TextContent != nil {
						tc := *p.Content.TextContent
						pc.Content.TextContent = &tc
					}
					mc.Parts[j] = pc
				}
			}
			cp.Content = mc
		}
		dst[i] = cp
	}
	return dst
}

// applyPreCallGuardrails evaluates PhasePreCall guardrails across all message
// text inputs without mutating req. Blocks return HTTP 400 GuardrailBlockedError;
// masks return a cloned request with sanitized text applied.
func (s *ModelProxy) applyPreCallGuardrails(ctx context.Context, req *openai.ChatCompletionRequest) (*openai.ChatCompletionRequest, error) {
	pipeline := s.getGuardrails()
	if pipeline == nil || req == nil {
		return req, nil
	}

	tenantID := cacheTenantPrefix(ctx)
	var cloned *openai.ChatCompletionRequest
	ensureCloned := func() {
		if cloned == nil {
			cp := *req
			cp.Messages = cloneMessagesForGuardrails(req.Messages)
			cloned = &cp
		}
	}

	for i := range req.Messages {
		msg := req.Messages[i]
		if msg.Content == nil {
			continue
		}
		if msg.Content.String != nil && *msg.Content.String != "" {
			res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePreCall,
				Model:    req.Model,
				TenantID: tenantID,
				Content:  *msg.Content.String,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" {
					reason = "request blocked by guardrail policy"
				}
				return nil, GuardrailBlockedError{Status: http.StatusBadRequest, Reason: reason}
			}
			if res.Action == guardrails.ActionMask {
				ensureCloned()
				masked := res.ModifiedContent
				cloned.Messages[i].Content.String = &masked
			}
		}
		for j, part := range msg.Content.Parts {
			if !part.HasText() {
				continue
			}
			text := part.GetText()
			if text == "" {
				continue
			}
			res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePreCall,
				Model:    req.Model,
				TenantID: tenantID,
				Content:  text,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" {
					reason = "request blocked by guardrail policy"
				}
				return nil, GuardrailBlockedError{Status: http.StatusBadRequest, Reason: reason}
			}
			if res.Action == guardrails.ActionMask {
				ensureCloned()
				masked := res.ModifiedContent
				cloned.Messages[i].Content.Parts[j].Text = &masked
				if cloned.Messages[i].Content.Parts[j].Content.TextContent != nil {
					cloned.Messages[i].Content.Parts[j].Content.TextContent.Text = masked
				}
			}
		}
	}

	if cloned != nil {
		return cloned, nil
	}
	return req, nil
}

// applyPostCallGuardrails evaluates PhasePostCall guardrails on non-streaming
// completion responses. Blocks return HTTP 422 GuardrailBlockedError; masks
// redact response text in place before caching or writing to the client.
func (s *ModelProxy) applyPostCallGuardrails(ctx context.Context, model string, resp *openai.ChatCompletionResponse) error {
	pipeline := s.getGuardrails()
	if pipeline == nil || resp == nil {
		return nil
	}

	tenantID := cacheTenantPrefix(ctx)
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if msg.Content == nil {
			continue
		}
		if msg.Content.String != nil && *msg.Content.String != "" {
			res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePostCall,
				Model:    model,
				TenantID: tenantID,
				Content:  *msg.Content.String,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" {
					reason = "response blocked by guardrail policy"
				}
				return GuardrailBlockedError{Status: http.StatusUnprocessableEntity, Reason: reason}
			}
			if res.Action == guardrails.ActionMask {
				masked := res.ModifiedContent
				msg.Content.String = &masked
			}
		}
		for j := range msg.Content.Parts {
			part := &msg.Content.Parts[j]
			if !part.HasText() {
				continue
			}
			text := part.GetText()
			if text == "" {
				continue
			}
			res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePostCall,
				Model:    model,
				TenantID: tenantID,
				Content:  text,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" {
					reason = "response blocked by guardrail policy"
				}
				return GuardrailBlockedError{Status: http.StatusUnprocessableEntity, Reason: reason}
			}
			if res.Action == guardrails.ActionMask {
				masked := res.ModifiedContent
				part.Text = &masked
				if part.Content.TextContent != nil {
					part.Content.TextContent.Text = masked
				}
			}
		}
	}
	return nil
}

// choiceStreamPolicyState holds isolated per-choice streaming output policy state
// (its own PII redactor lookahead buffer and rolling UTF-8-safe guardrail overlap tail)
// so multi-choice streams (n > 1) never bypass redaction or guardrails on Choices[1+].
type choiceStreamPolicyState struct {
	redactor *security.StreamPIIRedactor
	tail     string
	flushed  bool
}

func trimOverlapTail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func commonUTF8PrefixLen(a, b string) int {
	limit := len(a)
	if len(b) < limit {
		limit = len(b)
	}
	i := 0
	for i < limit && a[i] == b[i] {
		i++
	}
	for i > 0 && !utf8.RuneStart(a[i]) {
		i--
	}
	return i
}

// applyStreamOutputPolicy is the single unified PhaseStream guardrail evaluator used for
// BOTH incremental redacted deltas AND final redactor.Flush() tails. It evaluates both the
// current delta and a rolling boundary overlap window with previously emitted text so banned
// keywords split across chunk boundaries and short responses held entirely in lookahead
// buffers are always enforced.
func applyStreamOutputPolicy(
	ctx context.Context,
	pipeline *guardrails.Pipeline,
	model string,
	ownerID string,
	state *choiceStreamPolicyState,
	text string,
) (string, error) {
	if text == "" {
		return "", nil
	}
	if pipeline == nil {
		if state != nil {
			state.tail = trimOverlapTail(state.tail+text, streamGuardrailOverlapBytes)
		}
		return text, nil
	}

	outText := text
	res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
		Phase:    guardrails.PhaseStream,
		Model:    model,
		TenantID: ownerID,
		Content:  outText,
	})
	if err != nil || res.Action == guardrails.ActionBlock {
		reason := res.Reason
		if reason == "" {
			reason = "stream blocked by guardrail policy"
		}
		return "", GuardrailBlockedError{Status: http.StatusUnprocessableEntity, Reason: reason}
	}
	if res.Action == guardrails.ActionMask {
		outText = res.ModifiedContent
	}

	if state != nil && state.tail != "" && outText != "" {
		combined := state.tail + outText
		winRes, winErr := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    guardrails.PhaseStream,
			Model:    model,
			TenantID: ownerID,
			Content:  combined,
		})
		if winErr != nil || winRes.Action == guardrails.ActionBlock {
			reason := winRes.Reason
			if reason == "" {
				reason = "stream blocked by guardrail policy"
			}
			return "", GuardrailBlockedError{Status: http.StatusUnprocessableEntity, Reason: reason}
		}
		if winRes.Action == guardrails.ActionMask {
			if strings.HasPrefix(winRes.ModifiedContent, state.tail) {
				outText = winRes.ModifiedContent[len(state.tail):]
			} else {
				prefixLen := commonUTF8PrefixLen(state.tail, winRes.ModifiedContent)
				outText = winRes.ModifiedContent[prefixLen:]
			}
		}
	}

	if state != nil {
		state.tail = trimOverlapTail(state.tail+outText, streamGuardrailOverlapBytes)
	}
	return outText, nil
}

// evaluateStreamGuardrail evaluates a single streaming text delta under PhaseStream.
func evaluateStreamGuardrail(ctx context.Context, pipeline *guardrails.Pipeline, model, text string) (string, error) {
	return applyStreamOutputPolicy(ctx, pipeline, model, cacheTenantPrefix(ctx), nil, text)
}

// callerStoreScope maps the verified auth Identity in ctx to the tenant ownerID
// and master flag enforced by protocol.ResponseStore.
func callerStoreScope(ctx context.Context) (ownerID string, isMaster bool) {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return "master", true
	case auth.RoleVirtualKey:
		return "vk:" + id.KeyID(), false
	default:
		return "anon", false
	}
}

func (s *ModelProxy) recordGeneration(ctx context.Context, primaryID string, meta executionMeta) {
	store := s.getResponseStore()
	if store == nil {
		return
	}
	ownerID, _ := callerStoreScope(ctx)
	overheadUs := (meta.TotalLatency - meta.UpstreamLatency).Microseconds()
	if overheadUs < 0 {
		overheadUs = 0
	}
	cacheDisp := string(meta.Cache)
	if cacheDisp == "" {
		cacheDisp = string(cacheStatusBypass)
	}

	saveUnder := func(id string) {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			return
		}
		store.SaveGeneration(protocol.GenerationRecord{
			ID:               trimmed,
			OwnerID:          ownerID,
			Provider:         meta.Provider,
			Region:           meta.Region,
			Model:            meta.Model,
			PromptTokens:     clampInt32(meta.InputTokens),
			CompletionTokens: clampInt32(meta.OutputTokens),
			CachedTokens:     clampInt32(meta.CachedTokens),
			ReasoningTokens:  clampInt32(meta.ReasoningTokens),
			TotalCostUSD:     meta.CostUSD,
			LatencyMs:        max(meta.TotalLatency.Milliseconds(), 0),
			OverheadUs:       overheadUs,
			CacheStatus:      cacheDisp,
			Hedged:           meta.Hedged,
			Streamed:         meta.Streamed,
			CreatedAt:        time.Now(),
		})
	}

	saveUnder(primaryID)
	if reqID := RequestIDFromContext(ctx); reqID != "" && reqID != primaryID {
		saveUnder(reqID)
	}
}

func (s *ModelProxy) authorizeRealtimeModel(ctx context.Context, model string) error {
	if err := s.validateVirtualKeyForModel(ctx, model); err != nil {
		return err
	}
	return s.admitTenantRequest(ctx, model, 0, 0)
}

func (s *ModelProxy) settleRealtimeUsage(hookCtx context.Context, model string, usage protocol.RealtimeUsage) {
	totalTokens := int64(usage.TotalTokens)
	if totalTokens <= 0 {
		totalTokens = int64(usage.InputTokens) + int64(usage.OutputTokens)
	}
	if totalTokens < 0 {
		totalTokens = 0
	}

	oaUsage := openai.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      clampInt32(totalTokens),
	}
	if usage.CachedTokens > 0 {
		oaUsage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens: usage.CachedTokens,
		}
	}

	costUSD := cost.CalculateChatCostForProvider("openai", model, oaUsage)
	settleCtx, cancel := context.WithTimeout(context.Background(), usageSettleTimeout)
	defer cancel()

	s.recordCompletedStats(totalTokens, costUSD)

	if key, ok := auth.IdentityFromContext(hookCtx).VirtualKey(); ok && key != nil && s.authManager != nil {
		if err := s.authManager.UpdateUsage(settleCtx, key.Key, totalTokens, costUSD); err != nil && s.logger != nil {
			s.logger.Warnw("Failed to settle realtime virtual key usage", "error", err, "key_id", key.ID)
		}
	}
	if tenantID := s.resolveTenantID(hookCtx); tenantID != "" {
		if tm := s.getTenantManager(); tm != nil {
			if err := tm.RecordInferenceUsage(settleCtx, tenantID, model, totalTokens, costUSD); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to settle realtime tenant usage", "error", err, "tenant_id", tenantID)
			}
		}
	}

	if s.monitor != nil {
		userID := ""
		if key, ok := auth.IdentityFromContext(hookCtx).VirtualKey(); ok {
			userID = key.ID
		} else if auth.IdentityFromContext(hookCtx).IsMaster() {
			userID = "master"
		}
		_ = s.monitor.RecordRequestMetrics(&monitoring.RequestMetrics{
			Provider:     "openai",
			Model:        model,
			Endpoint:     "/v1/realtime",
			Method:       http.MethodGet,
			StatusCode:   http.StatusOK,
			InputTokens:  int64(usage.InputTokens),
			OutputTokens: int64(usage.OutputTokens),
			TotalTokens:  totalTokens,
			Cost:         costUSD,
			UserID:       userID,
		})
	}
}

// buildRealtimeProxy constructs the fail-closed WebSocket Realtime API proxy
// using GA handshake defaults (optional operator RealtimeHeaders), authorizing
// the effective target model, and settling real token/cost usage on response.done.
func (s *ModelProxy) buildRealtimeProxy(cfg *config.Config) *protocol.RealtimeProxy {
	upstreamURL := strings.TrimSpace(cfg.RealtimeUpstreamURL)
	if upstreamURL == "" {
		upstreamURL = defaultRealtimeUpstreamURL
	}
	isDefaultOpenAI := upstreamURL == defaultRealtimeUpstreamURL

	var configuredHeaders map[string]string
	if len(cfg.RealtimeHeaders) > 0 {
		configuredHeaders = make(map[string]string, len(cfg.RealtimeHeaders))
		for k, v := range cfg.RealtimeHeaders {
			trimmedK := strings.TrimSpace(k)
			trimmedV := strings.TrimSpace(v)
			if trimmedK != "" && trimmedV != "" {
				configuredHeaders[trimmedK] = trimmedV
			}
		}
	}

	resolver := func(ctx context.Context, model string) (protocol.RealtimeUpstream, error) {
		if authorized, _ := ctx.Value(realtimeAuthorizedContextKey{}).(bool); !authorized {
			if err := s.authorizeRealtimeModel(ctx, model); err != nil {
				return protocol.RealtimeUpstream{}, err
			}
		}

		s.mutex.RLock()
		curCfg := s.config
		s.mutex.RUnlock()

		apiKey := ""
		if curCfg != nil {
			apiKey = strings.TrimSpace(curCfg.OpenAiApiKey)
		}
		if isDefaultOpenAI && apiKey == "" {
			return protocol.RealtimeUpstream{}, fmt.Errorf("openai API key is required for realtime upstream")
		}

		headers := make(http.Header)
		if apiKey != "" {
			headers.Set("Authorization", "Bearer "+apiKey)
		}
		for k, v := range configuredHeaders {
			headers.Set(k, v)
		}

		return protocol.RealtimeUpstream{
			URL:     upstreamURL,
			Headers: headers,
		}, nil
	}

	return protocol.NewRealtimeProxy(resolver, protocol.RealtimeConfig{
		AllowedOrigins: cfg.RealtimeAllowedOrigins,
		UsageHook: func(hookCtx context.Context, model string, usage protocol.RealtimeUsage) {
			s.settleRealtimeUsage(hookCtx, model, usage)
		},
	})
}

// HandleRealtime implements GET /v1/realtime WebSocket proxying with single-pass
// virtual-key and tenant model authorization prior to upstream dial and upgrade.
func (s *ModelProxy) HandleRealtime(w http.ResponseWriter, r *http.Request) {
	rt := s.getRealtimeProxy()
	if rt == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "realtime_disabled", "Realtime API proxy is disabled")
		return
	}
	reqToServe := r
	if model := strings.TrimSpace(r.URL.Query().Get("model")); model != "" {
		if err := s.authorizeRealtimeModel(r.Context(), model); err != nil {
			handleError(w, err)
			return
		}
		reqToServe = r.WithContext(context.WithValue(r.Context(), realtimeAuthorizedContextKey{}, true))
	}
	clearStreamDeadlines(w)
	rt.ServeHTTP(w, reqToServe)
}

// HandleMCP implements POST /v1/mcp Streamable-HTTP JSON-RPC 2.0 MCP Gateway.
func (s *ModelProxy) HandleMCP(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleMCP(w, r)
}

// HandleMCPListTools implements GET /v1/mcp/tools returning the caller's authorized MCP tool catalog.
func (s *ModelProxy) HandleMCPListTools(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleListTools(w, r)
}

// Native Google Gemini v1beta inbound API handlers (/v1beta/models...)

// HandleGeminiListModels implements GET /v1beta/models with tenant model allowlist filtering.
func (s *ModelProxy) HandleGeminiListModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "Method not allowed")
		return
	}

	vk, hasVK := auth.IdentityFromContext(r.Context()).VirtualKey()
	models := s.enumerateConfiguredModels()
	items := make([]protocol.GeminiModelInfo, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		items = append(items, protocol.GeminiModelInfo{
			Name:                       "models/" + m.ID,
			DisplayName:                m.ID,
			InputTokenLimit:            clampInt32(int64(m.ContextLength)),
			OutputTokenLimit:           clampInt32(int64(m.MaxOutputTokens)),
			SupportedGenerationMethods: []string{"generateContent", "streamGenerateContent", "countTokens"},
		})
	}

	if err := writeJSON(w, protocol.GeminiModelListResponse{Models: items}); err != nil {
		s.logger.Errorw("Failed to encode Gemini model list response", "error", err)
	}
}

type geminiStreamSink struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	translator *protocol.GeminiStreamTranslator
}

func (g *geminiStreamSink) writeFrames(frames [][]byte) error {
	for _, f := range frames {
		if len(f) == 0 {
			continue
		}
		if _, err := g.w.Write(f); err != nil {
			return err
		}
	}
	g.flusher.Flush()
	return nil
}

func (g *geminiStreamSink) WriteStart(meta executionMeta) error {
	clearStreamDeadlines(g.w)
	g.w.Header().Set("Content-Type", "text/event-stream")
	g.w.Header().Set("Cache-Control", "no-cache, no-store")
	g.w.Header().Set("Connection", "keep-alive")
	writeAttributionHeaders(g.w, meta)
	g.w.WriteHeader(http.StatusOK)
	g.flusher.Flush()
	return nil
}

func (g *geminiStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	frames := g.translator.TranslateChunk(chunk)
	if len(frames) == 0 {
		return nil
	}
	return g.writeFrames(frames)
}

func (g *geminiStreamSink) WriteFinish() error {
	return g.writeFrames(g.translator.FinishFrames())
}

func (g *geminiStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	payload, marshalErr := json.Marshal(protocol.GeminiErrorEnvelope{
		Error: protocol.GeminiErrorDetail{
			Code:    ce.status,
			Message: ce.message,
			Status:  "INTERNAL",
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"error":{"code":500,"message":"Internal server error","status":"INTERNAL"}}`)
	}
	_, _ = fmt.Fprintf(g.w, "data: %s\n\n", payload)
	g.flusher.Flush()
}

// HandleGeminiModelAction implements POST /v1beta/models/{model}:{action} for
// :generateContent, :streamGenerateContent, and :countTokens through the unified
// inference pipeline (circuit breakers, guardrails, hedging, fallbacks, attribution).
func (s *ModelProxy) HandleGeminiModelAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	model, action, ok := protocol.ParseGeminiModelAction(r.URL.Path)
	if !ok {
		protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid Gemini model action path")
		return
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Gemini request body", "error", err)
		writeGeminiBodyReadError(w, err)
		return
	}

	switch action {
	case "countTokens":
		var countReq protocol.GeminiCountTokensRequest
		if err := json.Unmarshal(bodyBytes, &countReq); err != nil {
			s.logger.Warnw("Invalid Gemini countTokens request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		resp, err := protocol.GeminiCountTokens(model, &countReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		if err := writeJSON(w, resp); err != nil {
			s.logger.Errorw("Failed to encode Gemini countTokens response", "error", err)
		}

	case "generateContent":
		var genReq protocol.GeminiGenerateContentRequest
		if err := json.Unmarshal(bodyBytes, &genReq); err != nil {
			s.logger.Warnw("Invalid Gemini generateContent request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		chatReq, err := protocol.GeminiToOpenAI(model, &genReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		chatResp, meta, err := s.executeChatCompletion(r.Context(), chatReq, "/v1beta/models/generateContent")
		if err != nil {
			handleGeminiError(w, err)
			return
		}
		geminiResp := protocol.OpenAIToGemini(chatResp, model)
		writeAttributionHeaders(w, meta)
		if err := writeJSON(w, geminiResp); err != nil {
			s.logger.Errorw("Failed to encode Gemini generateContent response", "error", err)
		}

	case "streamGenerateContent":
		var genReq protocol.GeminiGenerateContentRequest
		if err := json.Unmarshal(bodyBytes, &genReq); err != nil {
			s.logger.Warnw("Invalid Gemini streamGenerateContent request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		chatReq, err := protocol.GeminiToOpenAI(model, &genReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		streamEnabled := true
		chatReq.Stream = &streamEnabled

		flusher, ok := w.(http.Flusher)
		if !ok {
			protocol.WriteGeminiError(w, http.StatusInternalServerError, "INTERNAL", "Streaming unsupported")
			return
		}
		sink := &geminiStreamSink{
			w:          w,
			flusher:    flusher,
			translator: protocol.NewGeminiStreamTranslator(model),
		}
		committed, streamErr := s.executeChatStream(r.Context(), chatReq, "/v1beta/models/streamGenerateContent", sink)
		if streamErr != nil && !committed {
			handleGeminiError(w, streamErr)
		}
	}
}
