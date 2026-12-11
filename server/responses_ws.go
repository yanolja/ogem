package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/config"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/monitoring"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
)

const responsesWSBridgeProviderSentinel = "__ogem_bridge__"

// responsesWSBridgeSink bridges ModelProxy.executeChatStream into the channel pair
// consumed by protocol.ResponsesWSProxy in WS-to-HTTP/SSE bridge mode.
type responsesWSBridgeSink struct {
	ctx       context.Context
	chunks    chan *openai.ChatCompletionStreamResponse
	errs      chan error
	started   chan struct{}
	startOnce sync.Once
	closeOnce sync.Once

	mu       sync.Mutex
	provider string
}

func newResponsesWSBridgeSink(ctx context.Context) *responsesWSBridgeSink {
	return &responsesWSBridgeSink{
		ctx:     ctx,
		chunks:  make(chan *openai.ChatCompletionStreamResponse, 32),
		errs:    make(chan error, 1),
		started: make(chan struct{}),
	}
}

func (b *responsesWSBridgeSink) WriteStart(meta executionMeta) error {
	b.mu.Lock()
	b.provider = meta.Provider
	b.mu.Unlock()
	b.startOnce.Do(func() { close(b.started) })
	return nil
}

func (b *responsesWSBridgeSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	if chunk == nil {
		return nil
	}
	select {
	case b.chunks <- chunk:
		return nil
	case <-b.ctx.Done():
		return b.ctx.Err()
	}
}

func (b *responsesWSBridgeSink) WriteFinish() error {
	b.closeOnce.Do(func() {
		close(b.chunks)
		close(b.errs)
	})
	return nil
}

func (b *responsesWSBridgeSink) WriteMidStreamError(err error) {
	b.closeOnce.Do(func() {
		if err != nil {
			select {
			case b.errs <- err:
			default:
			}
		}
		close(b.chunks)
		close(b.errs)
	})
}

func (b *responsesWSBridgeSink) Provider() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.provider
}

func (s *ModelProxy) executeResponsesWSTurn(
	ctx context.Context,
	respReq *protocol.ResponsesRequest,
	_ http.Header,
) (*protocol.HTTPResponseStream, error) {
	if respReq == nil {
		return nil, BadRequestError{fmt.Errorf("responses request is required")}
	}

	var priorMessages []openai.Message
	if prevID := strings.TrimSpace(respReq.PreviousResponseID); prevID != "" {
		ownerID, isMaster := callerStoreScope(ctx)
		if history, histErr := s.getResponseStore().GetConversationHistory(prevID, ownerID, isMaster); histErr == nil {
			priorMessages = history
		}
	}

	chatReq, err := protocol.ResponsesToChatWithHistory(respReq, priorMessages)
	if err != nil {
		return nil, BadRequestError{err}
	}
	streamEnabled := true
	chatReq.Stream = &streamEnabled

	sink := newResponsesWSBridgeSink(ctx)
	preStartErrCh := make(chan error, 1)

	go func() {
		committed, streamErr := s.executeChatStream(ctx, chatReq, "/v1/responses", sink)
		if !committed {
			if streamErr == nil {
				streamErr = errors.New("stream did not start")
			}
			select {
			case preStartErrCh <- streamErr:
			default:
			}
			sink.WriteMidStreamError(streamErr)
			return
		}
		if streamErr != nil {
			sink.WriteMidStreamError(streamErr)
		} else {
			_ = sink.WriteFinish()
		}
	}()

	select {
	case <-sink.started:
		return &protocol.HTTPResponseStream{
			ChatChunks: sink.chunks,
			ChatErrs:   sink.errs,
			Provider:   responsesWSBridgeProviderSentinel,
		}, nil
	case preErr := <-preStartErrCh:
		return nil, preErr
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *ModelProxy) settleResponsesWSUsage(ctx context.Context, usage protocol.ResponsesWSUsage) {
	if s == nil {
		return
	}
	// HTTP bridge turns execute via executeChatStream which already records usage,
	// virtual key billing, tenant usage, activity, and async SpendLogs.
	if usage.Provider == responsesWSBridgeProviderSentinel {
		return
	}
	totalTokens := int64(usage.TotalTokens)
	if totalTokens == 0 {
		totalTokens = int64(usage.InputTokens) + int64(usage.OutputTokens)
	}
	if totalTokens <= 0 {
		return
	}
	prov := strings.TrimSpace(usage.Provider)
	if prov == "" {
		prov = "openai"
	}
	model := strings.TrimSpace(usage.Model)
	costUSD := cost.CalculateChatCostForProvider(prov, model, openai.Usage{
		PromptTokens:     usage.InputTokens,
		CompletionTokens: usage.OutputTokens,
		TotalTokens:      clampInt32(totalTokens),
	})

	s.recordCompletedStats(totalTokens, costUSD)

	hookCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), usageSettleTimeout)
	defer cancel()

	if authMgr := s.getAuthManager(); authMgr != nil {
		if key, ok := auth.IdentityFromContext(hookCtx).VirtualKeyReadOnly(); ok && key != nil {
			if err := authMgr.UpdateUsage(hookCtx, key.Key, totalTokens, costUSD); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to update virtual key usage for Responses WS turn", "error", err)
			}
		}
	}

	if tm := s.getTenantManager(); tm != nil {
		if tenantID := s.resolveTenantID(hookCtx); tenantID != "" {
			if err := tm.RecordInferenceUsage(hookCtx, tenantID, model, totalTokens, costUSD); err != nil && s.logger != nil {
				s.logger.Warnw("Failed to record tenant usage for Responses WS turn", "tenant_id", tenantID, "error", err)
			}
		}
	}

	if mon := s.getMonitor(); mon != nil {
		userID := ""
		if key, ok := auth.IdentityFromContext(hookCtx).VirtualKeyReadOnly(); ok {
			userID = key.ID
		} else if auth.IdentityFromContext(hookCtx).IsMaster() {
			userID = "master"
		}
		_ = mon.RecordRequestMetrics(&monitoring.RequestMetrics{
			Provider:     prov,
			Model:        model,
			Endpoint:     "/v1/responses",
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

func (s *ModelProxy) buildResponsesWSProxy(cfg *config.Config) *protocol.ResponsesWSProxy {
	if cfg == nil {
		return nil
	}
	upstreamURL := strings.TrimSpace(cfg.ResponsesWSUpstreamURL)
	var allowedOrigins []string
	if len(cfg.AllowedOrigins) > 0 {
		allowedOrigins = append([]string(nil), cfg.AllowedOrigins...)
	} else if len(cfg.RealtimeAllowedOrigins) > 0 {
		allowedOrigins = append([]string(nil), cfg.RealtimeAllowedOrigins...)
	}

	var bootstrapCfg protocol.BootstrapBufferConfig
	if cfg.StreamBootstrap != nil {
		bootstrapCfg = *cfg.StreamBootstrap
	}

	resolver := func(ctx context.Context, _ *http.Request, model string) ([]protocol.ResponsesWSUpstream, error) {
		if strings.TrimSpace(model) != "" {
			if err := s.validateVirtualKeyForModel(ctx, model); err != nil {
				return nil, err
			}
		}
		candidates := make([]protocol.ResponsesWSUpstream, 0, 2)
		if upstreamURL != "" {
			s.mutex.RLock()
			curCfg := s.config
			s.mutex.RUnlock()

			headers := make(http.Header)
			if curCfg != nil {
				if apiKey := strings.TrimSpace(curCfg.OpenAiApiKey); apiKey != "" {
					headers.Set("Authorization", "Bearer "+apiKey)
				}
				for k, v := range curCfg.RealtimeHeaders {
					tk, tv := strings.TrimSpace(k), strings.TrimSpace(v)
					if tk != "" && tv != "" {
						headers.Set(tk, tv)
					}
				}
			}
			candidates = append(candidates, protocol.ResponsesWSUpstream{
				Mode:     protocol.ResponsesWSModeDirect,
				URL:      upstreamURL,
				Headers:  headers,
				Provider: "openai",
			})
		}
		candidates = append(candidates, protocol.ResponsesWSUpstream{
			Mode:     protocol.ResponsesWSModeHTTPBridge,
			Provider: "ogem",
		})
		return candidates, nil
	}

	return protocol.NewResponsesWSProxy(resolver, protocol.ResponsesWSConfig{
		AllowedOrigins: allowedOrigins,
		Bootstrap:      bootstrapCfg,
		HTTPExecutor:   s.executeResponsesWSTurn,
		UsageHook: func(hookCtx context.Context, usage protocol.ResponsesWSUsage) {
			s.settleResponsesWSUsage(hookCtx, usage)
		},
	})
}

// HandleResponsesWS implements WebSocket Responses API sessions on
// GET /v1/responses (when Upgrade: websocket) and /backend-api/codex/responses.
func (s *ModelProxy) HandleResponsesWS(w http.ResponseWriter, r *http.Request) {
	wsProxy := s.getResponsesWSProxy()
	if wsProxy == nil {
		protocol.WriteOpenAIError(w, http.StatusServiceUnavailable, "server_error", "responses_ws_disabled", "Responses WebSocket API is disabled")
		return
	}
	clearStreamDeadlines(w)
	wsProxy.ServeHTTP(w, r)
}
