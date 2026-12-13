package server

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/yanolja/ogem/provider"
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
	pipelines := s.resolvePreCallPipelines(ctx)
	if len(pipelines) == 0 || req == nil {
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
			res, err := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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
			res, err := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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
	pipelines := s.resolvePostCallPipelines(ctx)
	if len(pipelines) == 0 || resp == nil {
		return nil
	}

	tenantID := cacheTenantPrefix(ctx)
	for i := range resp.Choices {
		msg := &resp.Choices[i].Message
		if msg.Content == nil {
			continue
		}
		if msg.Content.String != nil && *msg.Content.String != "" {
			res, err := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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
			res, err := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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
	if pipeline == nil {
		return applyStreamOutputPolicies(ctx, nil, model, ownerID, state, text)
	}
	return applyStreamOutputPolicies(ctx, []*guardrails.Pipeline{pipeline}, model, ownerID, state, text)
}

func applyStreamOutputPolicies(
	ctx context.Context,
	pipelines []*guardrails.Pipeline,
	model string,
	ownerID string,
	state *choiceStreamPolicyState,
	text string,
) (string, error) {
	if text == "" {
		return "", nil
	}
	if len(pipelines) == 0 {
		return text, nil
	}

	outText := text
	res, err := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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
		winRes, winErr := evaluatePipelinesSequential(ctx, pipelines, guardrails.EvaluationInput{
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

var (
	vkOwnerScopeCache      sync.Map // map[string]string ("keyID" -> "vk:"+keyID)
	vkOwnerScopeCacheCount atomic.Int64
)

const maxVKOwnerScopeCacheEntries = 4096

// callerStoreScope maps the verified auth Identity in ctx to the tenant ownerID
// and master flag enforced by protocol.ResponseStore.
func callerStoreScope(ctx context.Context) (ownerID string, isMaster bool) {
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		return "master", true
	case auth.RoleVirtualKey:
		keyID := id.KeyID()
		if cached, ok := vkOwnerScopeCache.Load(keyID); ok {
			if s, valid := cached.(string); valid {
				return s, false
			}
		}
		scoped := "vk:" + keyID
		if vkOwnerScopeCacheCount.Load() < maxVKOwnerScopeCacheEntries {
			if _, loaded := vkOwnerScopeCache.LoadOrStore(keyID, scoped); !loaded {
				vkOwnerScopeCacheCount.Add(1)
			}
		}
		return scoped, false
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

	attr := AppAttributionFromContext(ctx)
	now := time.Now()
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
			Usage:            meta.CostUSD,
			LatencyMs:        max(meta.TotalLatency.Milliseconds(), 0),
			OverheadUs:       overheadUs,
			CacheStatus:      cacheDisp,
			HTTPReferer:      attr.Referer,
			AppTitle:         attr.Title,
			Hedged:           meta.Hedged,
			Streamed:         meta.Streamed,
			CreatedAt:        now,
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

	if key, ok := auth.IdentityFromContext(hookCtx).VirtualKeyReadOnly(); ok && key != nil && s.authManager != nil {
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
		if key, ok := auth.IdentityFromContext(hookCtx).VirtualKeyReadOnly(); ok {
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
		AllowedOrigins:       cfg.RealtimeAllowedOrigins,
		AllowPrivateNetworks: cfg.RealtimeAllowPrivateNetworks,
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

func extractRealtimeRESTModel(bodyBytes []byte) string {
	trimmed := bytes.TrimSpace(bodyBytes)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		Model   string `json:"model"`
		Session *struct {
			Model string `json:"model"`
		} `json:"session"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return ""
	}
	if m := strings.TrimSpace(env.Model); m != "" {
		return m
	}
	if env.Session != nil {
		return strings.TrimSpace(env.Session.Model)
	}
	return ""
}

func (s *ModelProxy) selectRealtimeRESTEndpoint() provider.RealtimeRESTEndpoint {
	endpoints := s.snapshotEndpoints()
	var fallback provider.RealtimeRESTEndpoint
	for _, ep := range endpoints {
		rtEP, ok := unwrapEndpoint(ep).(provider.RealtimeRESTEndpoint)
		if !ok {
			continue
		}
		if ep.Provider() == "openai" {
			return rtEP
		}
		if fallback == nil {
			fallback = rtEP
		}
	}
	return fallback
}

// HandleRealtimeREST implements POST /v1/realtime/{client_secrets,sessions,transcription_sessions,calls}
// delegating to providers implementing provider.RealtimeRESTEndpoint while enforcing virtual-key
// and tenant model authorization.
func (s *ModelProxy) HandleRealtimeREST(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	subpath := strings.TrimPrefix(r.URL.Path, "/v1/realtime/")
	switch subpath {
	case "client_secrets", "sessions", "transcription_sessions", "calls":
	default:
		protocol.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "not_found", "Not found")
		return
	}

	bodyBytes, err := readBoundedBody(w, r, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read realtime REST request body", "error", err)
		writeBodyReadError(w, err)
		return
	}

	if model := extractRealtimeRESTModel(bodyBytes); model != "" {
		if authErr := s.authorizeRealtimeModel(r.Context(), model); authErr != nil {
			handleError(w, authErr)
			return
		}
	}

	rtEP := s.selectRealtimeRESTEndpoint()
	if rtEP == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "realtime_rest_unavailable", "No endpoint supports Realtime REST API")
		return
	}

	execCtx, cancel := s.withRequestTimeout(r.Context())
	defer cancel()

	respBody, respCT, statusCode, proxyErr := rtEP.ProxyRealtimeREST(execCtx, subpath, r.Header.Get("Content-Type"), bodyBytes)
	if proxyErr != nil {
		handleError(w, mapUpstreamStatusError(proxyErr, InternalServerError{fmt.Errorf("realtime REST request failed")}))
		return
	}
	if strings.TrimSpace(respCT) == "" {
		respCT = "application/json"
	}
	if statusCode == 0 {
		statusCode = http.StatusOK
	}
	w.Header().Set("Content-Type", respCT)
	w.WriteHeader(statusCode)
	// #nosec G705 -- upstream Realtime REST response with explicit Content-Type and nosniff
	if _, writeErr := w.Write(respBody); writeErr != nil {
		s.logger.Warnw("Failed to write realtime REST response", "error", writeErr)
	}
}

// HandleMCP implements POST /v1/mcp Streamable-HTTP JSON-RPC 2.0 MCP Gateway.
func (s *ModelProxy) HandleMCP(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleMCP(w, enrichMCPContext(r))
}

// HandleMCPListTools implements GET /v1/mcp/tools returning the caller's authorized MCP tool catalog.
func (s *ModelProxy) HandleMCPListTools(w http.ResponseWriter, r *http.Request) {
	gw := s.getMCPGateway()
	if gw == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "mcp_disabled", "MCP gateway is not configured")
		return
	}
	gw.HandleListTools(w, enrichMCPContext(r))
}

// Native Google Gemini v1beta inbound API handlers (/v1beta/models...)

func isEmbeddingModelID(modelID string) bool {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(lower, "embedding") ||
		strings.Contains(lower, "embed-") ||
		strings.HasPrefix(lower, "embed") ||
		strings.Contains(lower, "/embed") ||
		strings.Contains(lower, "bge-") ||
		strings.Contains(lower, "e5-") ||
		strings.Contains(lower, "nomic-embed")
}

func isImageModelID(modelID, providerName string) bool {
	if strings.EqualFold(providerName, "bfl") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(lower, "imagen") ||
		strings.Contains(lower, "dall-e") ||
		strings.Contains(lower, "gpt-image") ||
		strings.Contains(lower, "flux") ||
		strings.Contains(lower, "stable-diffusion") ||
		strings.Contains(lower, "grok-2-image") ||
		strings.Contains(lower, "grok-imagine")
}

func isAudioModelID(modelID, providerName string) bool {
	if strings.EqualFold(providerName, "elevenlabs") || strings.EqualFold(providerName, "deepgram") {
		return true
	}
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(lower, "whisper") ||
		strings.Contains(lower, "transcribe") ||
		strings.Contains(lower, "-tts") ||
		strings.HasPrefix(lower, "tts-") ||
		strings.Contains(lower, "voxtral")
}

// isSpeechModelID: text-to-speech models (gpt-4o-mini-tts, tts-1). Other audio models transcribe.
func isSpeechModelID(modelID string) bool {
	lower := strings.ToLower(strings.TrimSpace(modelID))
	return strings.Contains(lower, "-tts") || strings.HasPrefix(lower, "tts-") || strings.Contains(lower, "speech")
}

func geminiSupportedMethodsForModel(modelID, providerName string) []string {
	if isEmbeddingModelID(modelID) {
		return []string{"embedContent", "batchEmbedContents"}
	}
	if isImageModelID(modelID, providerName) {
		return []string{"predict"}
	}
	return []string{"generateContent", "streamGenerateContent", "countTokens"}
}

func toGeminiModelInfo(m openai.ModelObject) protocol.GeminiModelInfo {
	return protocol.GeminiModelInfo{
		Name:                       "models/" + m.ID,
		DisplayName:                m.ID,
		InputTokenLimit:            clampInt32(int64(m.ContextLength)),
		OutputTokenLimit:           clampInt32(int64(m.MaxOutputTokens)),
		SupportedGenerationMethods: geminiSupportedMethodsForModel(m.ID, m.OwnedBy),
	}
}

// HandleGeminiListModels implements GET /v1beta/models with tenant model allowlist
// filtering and pageSize/pageToken pagination.
func (s *ModelProxy) HandleGeminiListModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "Method not allowed")
		return
	}

	q := r.URL.Query()
	pageSize := 0
	if ps := strings.TrimSpace(q.Get("pageSize")); ps != "" {
		parsed, err := strconv.Atoi(ps)
		if err != nil || parsed <= 0 {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "pageSize must be a positive integer")
			return
		}
		if parsed > 1000 {
			parsed = 1000
		}
		pageSize = parsed
	}
	offset := 0
	if pt := strings.TrimSpace(q.Get("pageToken")); pt != "" {
		parsed, err := strconv.Atoi(pt)
		if err != nil || parsed < 0 {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid pageToken")
			return
		}
		offset = parsed
	}

	vk, hasVK := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly()
	models := s.enumerateConfiguredModels()
	items := make([]protocol.GeminiModelInfo, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		items = append(items, toGeminiModelInfo(m))
	}

	if offset >= len(items) {
		items = []protocol.GeminiModelInfo{}
	} else if offset > 0 {
		items = items[offset:]
	}

	nextPageToken := ""
	if pageSize > 0 && len(items) > pageSize {
		items = items[:pageSize]
		nextPageToken = strconv.Itoa(offset + pageSize)
	}

	if err := writeJSON(w, protocol.GeminiModelListResponse{
		Models:        items,
		NextPageToken: nextPageToken,
	}); err != nil {
		s.logger.Errorw("Failed to encode Gemini model list response", "error", err)
	}
}

type geminiStreamSink struct {
	w            http.ResponseWriter
	flusher      http.Flusher
	translator   *protocol.GeminiStreamTranslator
	sse          bool
	emittedCount int
	keepaliveCfg *protocol.KeepaliveConfig
	kw           *protocol.KeepaliveWriter
}

func (g *geminiStreamSink) Close() {
	if g != nil && g.kw != nil {
		_ = g.kw.Close()
		g.kw = nil
	}
}

func extractJSONFromGeminiSSEFrame(frame []byte) []byte {
	trimmed := bytes.TrimSpace(frame)
	trimmed = bytes.TrimPrefix(trimmed, []byte("data:"))
	return bytes.TrimSpace(trimmed)
}

func (g *geminiStreamSink) writeFrames(frames [][]byte) error {
	if g.sse && len(frames) > 1 {
		buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
		if buf == nil {
			buf = bytes.NewBuffer(make([]byte, 0, 512))
		}
		buf.Reset()
		for _, f := range frames {
			if len(f) > 0 {
				buf.Write(f)
			}
		}
		var err error
		if buf.Len() > 0 {
			if g.kw != nil {
				_, err = g.kw.WriteFrame(buf.Bytes())
			} else {
				// #nosec G705 -- SSE text/event-stream JSON frames served with X-Content-Type-Options: nosniff
				_, err = g.w.Write(buf.Bytes())
				if err == nil {
					g.flusher.Flush()
				}
			}
		}
		if buf.Cap() <= maxPooledSSEBufCap {
			buf.Reset()
			sseFrameBufPool.Put(buf)
		}
		return err
	}
	for _, f := range frames {
		if len(f) == 0 {
			continue
		}
		if g.sse {
			if g.kw != nil {
				if _, err := g.kw.WriteFrame(f); err != nil {
					return err
				}
				return nil
			}
			// #nosec G705 -- SSE text/event-stream JSON frames served with X-Content-Type-Options: nosniff
			if _, err := g.w.Write(f); err != nil {
				return err
			}
			continue
		}
		rawJSON := extractJSONFromGeminiSSEFrame(f)
		if len(rawJSON) == 0 {
			continue
		}
		if g.emittedCount > 0 {
			if _, err := g.w.Write([]byte(",\n")); err != nil {
				return err
			}
		}
		// #nosec G705 -- application/json stream payload served with X-Content-Type-Options: nosniff
		if _, err := g.w.Write(rawJSON); err != nil {
			return err
		}
		g.emittedCount++
	}
	if g.kw != nil {
		g.kw.Flush()
	} else {
		g.flusher.Flush()
	}
	return nil
}

func (g *geminiStreamSink) WriteStart(meta executionMeta) error {
	clearStreamDeadlines(g.w)
	if g.sse {
		setSSEHeaders(g.w)
	} else {
		g.w.Header()[hdrContentType] = hdrContentTypeJSON
	}
	writeAttributionHeaders(g.w, meta)
	g.w.WriteHeader(http.StatusOK)
	if !g.sse {
		if _, err := g.w.Write([]byte("[\n")); err != nil {
			return err
		}
	}
	g.flusher.Flush()
	if g.sse && g.keepaliveCfg != nil && g.keepaliveCfg.Interval > 0 {
		g.kw = protocol.NewKeepaliveWriterWithConfig(g.w, g.flusher, *g.keepaliveCfg)
	}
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
	if err := g.writeFrames(g.translator.FinishFrames()); err != nil {
		return err
	}
	if !g.sse {
		if _, err := g.w.Write([]byte("\n]")); err != nil {
			return err
		}
		g.flusher.Flush()
	}
	return nil
}

func (g *geminiStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	statusStr := protocol.DefaultGeminiErrorStatus(ce.status)
	payload, marshalErr := json.Marshal(protocol.GeminiErrorEnvelope{
		Error: protocol.GeminiErrorDetail{
			Code:    ce.status,
			Message: ce.message,
			Status:  statusStr,
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"error":{"code":500,"message":"Internal server error","status":"INTERNAL"}}`)
	}
	if g.sse {
		frame := []byte(fmt.Sprintf("data: %s\n\n", payload))
		if g.kw != nil {
			_, _ = g.kw.WriteFrame(frame)
			return
		}
		_, _ = g.w.Write(frame)
	} else {
		if g.emittedCount > 0 {
			_, _ = g.w.Write([]byte(",\n"))
		}
		_, _ = g.w.Write(payload)
		_, _ = g.w.Write([]byte("\n]"))
	}
	g.flusher.Flush()
}

func normalizeGeminiModelPath(rawPath string) string {
	if strings.HasPrefix(rawPath, "/v1/models/") {
		return "/v1beta/models/" + strings.TrimPrefix(rawPath, "/v1/models/")
	}
	return rawPath
}

func isValidGeminiBareModelID(model string) bool {
	if model == "" || strings.HasPrefix(model, "/") || strings.HasSuffix(model, "/") || strings.Contains(model, "..") {
		return false
	}
	for i := 0; i < len(model); i++ {
		b := model[i]
		if b <= 0x20 || b == 0x7f || b == '\\' || b == '?' || b == '#' || b == '%' {
			return false
		}
	}
	for _, seg := range strings.Split(model, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// HandleGeminiModelAction implements GET /v1beta/models/{model} and
// POST /v1beta/models/{model}:{action} (plus stable /v1/models/{model}:{action})
// for :generateContent, :streamGenerateContent, :countTokens, :embedContent,
// :batchEmbedContents, and :predict through the unified inference pipeline.
func (s *ModelProxy) HandleGeminiModelAction(w http.ResponseWriter, r *http.Request) {
	normPath := normalizeGeminiModelPath(r.URL.Path)

	if r.Method == http.MethodGet {
		rest := strings.TrimPrefix(normPath, "/v1beta/models/")
		if rest == normPath || strings.Contains(rest, ":") {
			protocol.WriteGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "Method not allowed")
			return
		}
		modelID := strings.TrimSpace(rest)
		if !isValidGeminiBareModelID(modelID) {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid Gemini model path")
			return
		}
		modelObj, found := s.findConfiguredModel(modelID)
		if !found {
			protocol.WriteGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Model %q not found", modelID))
			return
		}
		if vk, ok := auth.IdentityFromContext(r.Context()).VirtualKeyReadOnly(); ok {
			if !virtualKeyAllowsModel(vk, modelObj.ID, modelObj.OwnedBy) && !virtualKeyAllowsModel(vk, modelID, modelObj.OwnedBy) {
				protocol.WriteGeminiError(w, http.StatusNotFound, "NOT_FOUND", fmt.Sprintf("Model %q not found", modelID))
				return
			}
		}
		if err := writeJSON(w, toGeminiModelInfo(modelObj)); err != nil {
			s.logger.Errorw("Failed to encode Gemini get model response", "error", err)
		}
		return
	}

	if r.Method != http.MethodPost {
		protocol.WriteGeminiError(w, http.StatusMethodNotAllowed, "INVALID_ARGUMENT", "Method not allowed")
		return
	}
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}

	model, action, ok := protocol.ParseGeminiModelAction(normPath)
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
		if err := s.validateVirtualKeyForModel(r.Context(), model); err != nil {
			handleGeminiError(w, err)
			return
		}
		resolvedModel := s.resolveModelAlias(model)
		if resolvedModel != model {
			if err := s.validateVirtualKeyForModel(r.Context(), resolvedModel); err != nil {
				handleGeminiError(w, err)
				return
			}
		}
		if err := s.admitTenantRequest(r.Context(), resolvedModel, 0, 0); err != nil {
			handleGeminiError(w, err)
			return
		}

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

	case "embedContent":
		var embedReq protocol.GeminiEmbedContentRequest
		if err := json.Unmarshal(bodyBytes, &embedReq); err != nil {
			s.logger.Warnw("Invalid Gemini embedContent request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		openAIReq, err := protocol.GeminiEmbedContentToOpenAI(model, &embedReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		embedResp, meta, err := s.generateEmbedding(r.Context(), openAIReq)
		if err != nil {
			handleGeminiError(w, err)
			return
		}
		writeAttributionHeaders(w, meta)
		if err := writeJSON(w, protocol.OpenAIEmbeddingToGeminiSingle(embedResp)); err != nil {
			s.logger.Errorw("Failed to encode Gemini embedContent response", "error", err)
		}

	case "batchEmbedContents":
		var batchReq protocol.GeminiBatchEmbedContentsRequest
		if err := json.Unmarshal(bodyBytes, &batchReq); err != nil {
			s.logger.Warnw("Invalid Gemini batchEmbedContents request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		openAIReq, err := protocol.GeminiBatchEmbedContentsToOpenAI(model, &batchReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		embedResp, meta, err := s.generateEmbedding(r.Context(), openAIReq)
		if err != nil {
			handleGeminiError(w, err)
			return
		}
		writeAttributionHeaders(w, meta)
		if err := writeJSON(w, protocol.OpenAIEmbeddingToGeminiBatch(embedResp)); err != nil {
			s.logger.Errorw("Failed to encode Gemini batchEmbedContents response", "error", err)
		}

	case "predict":
		var predReq protocol.GeminiPredictRequest
		if err := json.Unmarshal(bodyBytes, &predReq); err != nil {
			s.logger.Warnw("Invalid Gemini predict request JSON", "reason", classifyDecodeError(err))
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Invalid request body")
			return
		}
		imgReq, err := protocol.GeminiPredictToOpenAI(model, &predReq)
		if err != nil {
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
			return
		}
		imgResp, meta, err := s.generateImage(r.Context(), imgReq)
		if err != nil {
			handleGeminiError(w, err)
			return
		}
		writeAttributionHeaders(w, meta)
		if err := writeJSON(w, protocol.OpenAIImageToGeminiPredict(imgResp)); err != nil {
			s.logger.Errorw("Failed to encode Gemini predict response", "error", err)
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
		alt := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("alt")))
		var useSSE bool
		switch alt {
		case "sse":
			useSSE = true
		case "", "json":
			useSSE = false
		default:
			protocol.WriteGeminiError(w, http.StatusBadRequest, "INVALID_ARGUMENT", "Unsupported alt query parameter; expected sse or json")
			return
		}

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
			w:            w,
			flusher:      flusher,
			translator:   protocol.NewGeminiStreamTranslator(model),
			sse:          useSSE,
			keepaliveCfg: s.getKeepaliveConfig(),
		}
		defer sink.Close()
		committed, streamErr := s.executeChatStream(r.Context(), chatReq, "/v1beta/models/streamGenerateContent", sink)
		if streamErr != nil {
			ce := classifyError(streamErr)
			s.spoolRequestError(r, bodyBytes, "", model, ce.status, 0, streamErr.Error())
			if !committed {
				handleGeminiError(w, streamErr)
			}
		}
	}
}
