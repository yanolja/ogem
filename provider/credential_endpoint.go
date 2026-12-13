package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
)

// ErrCapabilityNotSupported is returned when an optional capability method is
// invoked on a CredentialPoolEndpoint whose underlying provider endpoints do
// not implement that capability interface.
var ErrCapabilityNotSupported = errors.New("capability not supported by provider")

// CredentialEndpointFactory constructs an isolated provider AiEndpoint for a
// single enabled CredentialConfig and its dedicated standard/streaming HTTP clients.
type CredentialEndpointFactory func(cred CredentialConfig, client, streamClient *http.Client) (AiEndpoint, error)

var (
	_ AiEndpoint                   = (*CredentialPoolEndpoint)(nil)
	_ ResponsesEndpoint            = (*CredentialPoolEndpoint)(nil)
	_ TextCompletionEndpoint       = (*CredentialPoolEndpoint)(nil)
	_ TextCompletionStreamEndpoint = (*CredentialPoolEndpoint)(nil)
	_ AnthropicTokenCounter        = (*CredentialPoolEndpoint)(nil)
	_ AnthropicBatchEndpoint       = (*CredentialPoolEndpoint)(nil)
	_ ImageEditEndpoint            = (*CredentialPoolEndpoint)(nil)
	_ FineTuningExtendedEndpoint   = (*CredentialPoolEndpoint)(nil)
	_ ModelDeleteEndpoint          = (*CredentialPoolEndpoint)(nil)
	_ BatchEndpoint                = (*CredentialPoolEndpoint)(nil)
	_ FileStagingEndpoint          = (*CredentialPoolEndpoint)(nil)
	_ RealtimeRESTEndpoint         = (*CredentialPoolEndpoint)(nil)
	_ RerankEndpoint               = (*CredentialPoolEndpoint)(nil)
)

// CredentialPoolEndpoint wraps a CredentialPool and one isolated child AiEndpoint
// per enabled credential, providing multi-account routing (fill_first, weighted,
// round_robin), model prefix matching & stripping, excluded_models glob filtering,
// per-credential outbound proxy & custom header isolation, and automatic failover
// with model-scoped and account-level cooldowns on retryable upstream errors.
type CredentialPoolEndpoint struct {
	providerName string
	region       string
	pool         *CredentialPool
	endpoints    map[string]AiEndpoint
	orderedIDs   []string

	shutdownOnce sync.Once
	shutdownErr  error
}

// NewCredentialPoolEndpoint builds a CredentialPoolEndpoint for configs using
// strategy and factory. Each enabled credential receives isolated standard and
// streaming *http.Client instances constructed via NewHTTPClientWithOptions and
// NewStreamHTTPClientWithOptions (enforcing ProxyURL, Headers, and cross-origin
// redirect protection). If a child endpoint implements HTTPClientConfigurable,
// SetHTTPClients is called automatically when the factory has not already applied them.
func NewCredentialPoolEndpoint(
	providerName, region string,
	configs []CredentialConfig,
	strategy CredentialSelectionStrategy,
	factory CredentialEndpointFactory,
) (*CredentialPoolEndpoint, error) {
	if factory == nil {
		return nil, fmt.Errorf("credential endpoint factory is required")
	}
	if len(configs) == 0 {
		return nil, fmt.Errorf("at least one credential configuration is required")
	}

	pool, err := NewCredentialPool(configs, strategy)
	if err != nil {
		return nil, err
	}

	endpoints := make(map[string]AiEndpoint, len(pool.creds))
	type orderedEntry struct {
		id       string
		priority int
		index    int
	}
	ordered := make([]orderedEntry, 0, len(pool.creds))

	cleanup := func() {
		for _, item := range ordered {
			if ep := endpoints[item.id]; ep != nil {
				_ = ep.Shutdown()
			}
		}
		pool.CloseIdleConnections()
	}

	for _, pc := range pool.creds {
		if !pc.config.IsEnabled() {
			continue
		}

		credCfg := pc.config.Clone()
		httpClient := pc.httpClient
		streamClient := pc.streamHTTPClient
		if httpClient == nil {
			httpClient, err = NewHTTPClientWithOptions(credCfg.ProxyURL, credCfg.Headers)
			if err != nil {
				cleanup()
				return nil, fmt.Errorf("credential %q: %w", credCfg.ID, err)
			}
			pc.httpClient = httpClient
		}
		if streamClient == nil {
			streamClient, err = NewStreamHTTPClientWithOptions(credCfg.ProxyURL, credCfg.Headers)
			if err != nil {
				cleanup()
				return nil, fmt.Errorf("credential %q: %w", credCfg.ID, err)
			}
			pc.streamHTTPClient = streamClient
		}

		ep, err := factory(credCfg, httpClient, streamClient)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("credential %q: %w", credCfg.ID, err)
		}
		if ep == nil {
			cleanup()
			return nil, fmt.Errorf("credential %q: factory returned nil endpoint", credCfg.ID)
		}
		if configurable, ok := ep.(HTTPClientConfigurable); ok {
			configurable.SetHTTPClients(httpClient, streamClient)
		}

		endpoints[credCfg.ID] = ep
		ordered = append(ordered, orderedEntry{
			id:       credCfg.ID,
			priority: credCfg.Priority,
			index:    pc.index,
		})
	}

	if len(endpoints) == 0 {
		pool.CloseIdleConnections()
		return nil, fmt.Errorf("%w: no enabled credentials configured for provider %q", ErrNoAvailableCredential, strings.TrimSpace(providerName))
	}

	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].priority != ordered[j].priority {
			return ordered[i].priority < ordered[j].priority
		}
		return ordered[i].index < ordered[j].index
	})
	orderedIDs := make([]string, len(ordered))
	for i, item := range ordered {
		orderedIDs[i] = item.id
	}

	resolvedProvider := strings.TrimSpace(providerName)
	if resolvedProvider == "" {
		resolvedProvider = strings.TrimSpace(endpoints[orderedIDs[0]].Provider())
	}
	resolvedRegion := strings.TrimSpace(region)
	if resolvedRegion == "" {
		resolvedRegion = strings.TrimSpace(endpoints[orderedIDs[0]].Region())
	}
	if resolvedRegion == "" {
		resolvedRegion = "default"
	}

	return &CredentialPoolEndpoint{
		providerName: resolvedProvider,
		region:       resolvedRegion,
		pool:         pool,
		endpoints:    endpoints,
		orderedIDs:   orderedIDs,
	}, nil
}

// Pool returns the underlying CredentialPool for diagnostics or testing.
func (e *CredentialPoolEndpoint) Pool() *CredentialPool {
	if e == nil {
		return nil
	}
	return e.pool
}

// Snapshot returns a masked, thread-safe status view of all credentials in the pool.
func (e *CredentialPoolEndpoint) Snapshot() []CredentialSnapshot {
	if e == nil || e.pool == nil {
		return nil
	}
	return e.pool.Snapshot()
}

// Supports reports whether at least one enabled child endpoint satisfies check.
func (e *CredentialPoolEndpoint) Supports(check func(AiEndpoint) bool) bool {
	if e == nil || check == nil {
		return false
	}
	for _, id := range e.orderedIDs {
		if ep := e.endpoints[id]; ep != nil && check(ep) {
			return true
		}
	}
	return false
}

// Provider returns the configured provider name.
func (e *CredentialPoolEndpoint) Provider() string {
	if e == nil {
		return ""
	}
	return e.providerName
}

// Region returns the configured region label.
func (e *CredentialPoolEndpoint) Region() string {
	if e == nil {
		return ""
	}
	return e.region
}

// Shutdown cleanly shuts down every child endpoint and closes idle connections
// on all per-credential HTTP transports. Safe to call multiple times.
func (e *CredentialPoolEndpoint) Shutdown() error {
	if e == nil {
		return nil
	}
	e.shutdownOnce.Do(func() {
		var errs []error
		for _, id := range e.orderedIDs {
			if ep := e.endpoints[id]; ep != nil {
				if err := ep.Shutdown(); err != nil {
					errs = append(errs, fmt.Errorf("credential %q shutdown: %w", id, err))
				}
			}
		}
		if e.pool != nil {
			e.pool.CloseIdleConnections()
		}
		e.shutdownErr = errors.Join(errs...)
	})
	return e.shutdownErr
}

type credentialErrorAction uint8

const (
	credentialErrorNone credentialErrorAction = iota
	credentialErrorModelCooldown
	credentialErrorAccountCooldown
)

func classifyCredentialError(err error) (action credentialErrorAction, retryAfter time.Duration, reason string) {
	if err == nil {
		return credentialErrorNone, 0, ""
	}
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr == nil {
		return credentialErrorNone, 0, ""
	}
	switch statusErr.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return credentialErrorAccountCooldown, statusErr.RetryAfter, fmt.Sprintf("http_%d", statusErr.StatusCode)
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		529:
		return credentialErrorModelCooldown, statusErr.RetryAfter, fmt.Sprintf("http_%d", statusErr.StatusCode)
	}
	if statusErr.IsRateLimit() {
		return credentialErrorModelCooldown, statusErr.RetryAfter, "rate_limit"
	}
	return credentialErrorNone, 0, ""
}

func (e *CredentialPoolEndpoint) selectNext(
	model string,
	allowPrefixFallback bool,
	tried map[string]struct{},
) (credID string, routedModel string, err error) {
	entry, selErr := e.pool.Select(model)
	if selErr == nil {
		if _, seen := tried[entry.Config.ID]; !seen {
			return entry.Config.ID, entry.RoutedModel, nil
		}
		return "", "", ErrAllCredentialsCooledDown
	}

	if allowPrefixFallback && strings.TrimSpace(model) == "" &&
		errors.Is(selErr, ErrNoAvailableCredential) && !errors.Is(selErr, ErrAllCredentialsCooledDown) {
		for _, id := range e.orderedIDs {
			if _, seen := tried[id]; seen {
				continue
			}
			if avail, _ := e.pool.IsCredentialAvailable(id, ""); avail {
				return id, "", nil
			}
		}
		return "", "", ErrAllCredentialsCooledDown
	}

	return "", "", selErr
}

func executeWithFailover[T any](
	e *CredentialPoolEndpoint,
	ctx context.Context,
	model string,
	allowPrefixFallback bool,
	call func(ep AiEndpoint, routedModel string) (T, error),
) (T, error) {
	var zero T
	if e == nil || e.pool == nil || len(e.endpoints) == 0 {
		return zero, ErrNoAvailableCredential
	}
	if ctx == nil {
		ctx = context.Background()
	}

	maxAttempts := len(e.endpoints)
	tried := make(map[string]struct{}, maxAttempts)
	var lastErr error

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return zero, err
		}

		credID, routedModel, selErr := e.selectNext(model, allowPrefixFallback, tried)
		if selErr != nil {
			if lastErr != nil {
				return zero, lastErr
			}
			return zero, selErr
		}
		tried[credID] = struct{}{}

		ep, ok := e.endpoints[credID]
		if !ok || ep == nil {
			continue
		}

		res, callErr := call(ep, routedModel)
		if callErr == nil {
			e.pool.RecordSuccess(credID, model)
			return res, nil
		}
		if ctx.Err() != nil {
			return zero, callErr
		}

		action, retryAfter, reason := classifyCredentialError(callErr)
		switch action {
		case credentialErrorAccountCooldown:
			e.pool.RecordAccountCooldown(credID, retryAfter, reason)
			lastErr = callErr
			continue
		case credentialErrorModelCooldown:
			e.pool.RecordModelCooldown(credID, model, retryAfter, reason)
			lastErr = callErr
			continue
		default:
			return zero, callErr
		}
	}

	if lastErr != nil {
		return zero, lastErr
	}
	return zero, ErrAllCredentialsCooledDown
}

func executeStreamWithFailover[T any](
	e *CredentialPoolEndpoint,
	ctx context.Context,
	model string,
	openStream func(ep AiEndpoint, routedModel string) (<-chan T, <-chan error),
) (<-chan T, <-chan error) {
	if ctx == nil {
		ctx = context.Background()
	}
	outRespCh := make(chan T, 32)
	outErrCh := make(chan error, 1)

	go func() {
		defer close(outRespCh)
		defer close(outErrCh)

		if e == nil || e.pool == nil || len(e.endpoints) == 0 {
			outErrCh <- ErrNoAvailableCredential
			return
		}

		maxAttempts := len(e.endpoints)
		tried := make(map[string]struct{}, maxAttempts)
		var lastErr error

		for attempt := 0; attempt < maxAttempts; attempt++ {
			if err := ctx.Err(); err != nil {
				return
			}

			credID, routedModel, selErr := e.selectNext(model, false, tried)
			if selErr != nil {
				if lastErr != nil {
					outErrCh <- lastErr
				} else {
					outErrCh <- selErr
				}
				return
			}
			tried[credID] = struct{}{}

			ep, ok := e.endpoints[credID]
			if !ok || ep == nil {
				continue
			}

			childRespCh, childErrCh := openStream(ep, routedModel)
			emittedAny := false
			var streamErr error

			for childRespCh != nil || childErrCh != nil {
				select {
				case chunk, ok := <-childRespCh:
					if !ok {
						childRespCh = nil
						continue
					}
					emittedAny = true
					select {
					case outRespCh <- chunk:
					case <-ctx.Done():
						return
					}
				case err, ok := <-childErrCh:
					if !ok {
						childErrCh = nil
						continue
					}
					if err != nil && streamErr == nil {
						streamErr = err
					}
				case <-ctx.Done():
					return
				}
			}

			if ctx.Err() != nil {
				return
			}
			if streamErr == nil {
				e.pool.RecordSuccess(credID, model)
				return
			}

			action, retryAfter, reason := classifyCredentialError(streamErr)
			switch action {
			case credentialErrorAccountCooldown:
				e.pool.RecordAccountCooldown(credID, retryAfter, reason)
			case credentialErrorModelCooldown:
				e.pool.RecordModelCooldown(credID, model, retryAfter, reason)
			}

			if !emittedAny && action != credentialErrorNone {
				lastErr = streamErr
				continue
			}

			outErrCh <- streamErr
			return
		}

		if lastErr != nil {
			outErrCh <- lastErr
			return
		}
		outErrCh <- ErrAllCredentialsCooledDown
	}()

	return outRespCh, outErrCh
}

// --- AiEndpoint core methods ---

func (e *CredentialPoolEndpoint) GenerateChatCompletion(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (*openai.ChatCompletionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("chat completion request is required")
	}
	return executeWithFailover(e, ctx, request.Model, false, func(ep AiEndpoint, routedModel string) (*openai.ChatCompletionResponse, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.GenerateChatCompletion(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GenerateChatCompletionStream(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if request == nil {
		respCh := make(chan *openai.ChatCompletionStreamResponse)
		errCh := make(chan error, 1)
		errCh <- fmt.Errorf("chat completion request is required")
		close(respCh)
		close(errCh)
		return respCh, errCh
	}
	return executeStreamWithFailover(e, ctx, request.Model, func(ep AiEndpoint, routedModel string) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.GenerateChatCompletionStream(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GenerateEmbedding(
	ctx context.Context,
	request *openai.EmbeddingRequest,
) (*openai.EmbeddingResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("embedding request is required")
	}
	return executeWithFailover(e, ctx, request.Model, false, func(ep AiEndpoint, routedModel string) (*openai.EmbeddingResponse, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.GenerateEmbedding(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GenerateImage(
	ctx context.Context,
	request *openai.ImageGenerationRequest,
) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("image generation request is required")
	}
	model := ""
	if request.Model != nil {
		model = *request.Model
	}
	allowFallback := strings.TrimSpace(model) == ""
	return executeWithFailover(e, ctx, model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.ImageGenerationResponse, error) {
		reqCopy := *request
		if request.Model != nil {
			rm := routedModel
			reqCopy.Model = &rm
		}
		return ep.GenerateImage(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) TranscribeAudio(
	ctx context.Context,
	request *openai.AudioTranscriptionRequest,
) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio transcription request is required")
	}
	allowFallback := strings.TrimSpace(request.Model) == ""
	return executeWithFailover(e, ctx, request.Model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.AudioTranscriptionResponse, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.TranscribeAudio(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) TranslateAudio(
	ctx context.Context,
	request *openai.AudioTranslationRequest,
) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio translation request is required")
	}
	allowFallback := strings.TrimSpace(request.Model) == ""
	return executeWithFailover(e, ctx, request.Model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.AudioTranslationResponse, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.TranslateAudio(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GenerateSpeech(
	ctx context.Context,
	request *openai.TextToSpeechRequest,
) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("text-to-speech request is required")
	}
	allowFallback := strings.TrimSpace(request.Model) == ""
	return executeWithFailover(e, ctx, request.Model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.TextToSpeechResponse, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.GenerateSpeech(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) ModerateContent(
	ctx context.Context,
	request *openai.ModerationRequest,
) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("moderation request is required")
	}
	model := ""
	if request.Model != nil {
		model = *request.Model
	}
	allowFallback := strings.TrimSpace(model) == ""
	return executeWithFailover(e, ctx, model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.ModerationResponse, error) {
		reqCopy := *request
		if request.Model != nil {
			rm := routedModel
			reqCopy.Model = &rm
		}
		return ep.ModerateContent(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) CreateFineTuningJob(
	ctx context.Context,
	request *openai.FineTuningJobRequest,
) (*openai.FineTuningJob, error) {
	if request == nil {
		return nil, fmt.Errorf("fine-tuning job request is required")
	}
	allowFallback := strings.TrimSpace(request.Model) == ""
	return executeWithFailover(e, ctx, request.Model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.FineTuningJob, error) {
		reqCopy := *request
		reqCopy.Model = routedModel
		return ep.CreateFineTuningJob(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJob, error) {
		return ep.GetFineTuningJob(ctx, jobID)
	})
}

func (e *CredentialPoolEndpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJobList, error) {
		return ep.ListFineTuningJobs(ctx, after, limit)
	})
}

func (e *CredentialPoolEndpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJob, error) {
		return ep.CancelFineTuningJob(ctx, jobID)
	})
}

func (e *CredentialPoolEndpoint) Ping(ctx context.Context) (time.Duration, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (time.Duration, error) {
		return ep.Ping(ctx)
	})
}

// --- Optional capability interface forwarding ---

// ResponsesEndpoint

func (e *CredentialPoolEndpoint) CreateResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	origModel := extractJSONModel(rawBody)
	allowFallback := origModel == ""
	return executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, routedModel string) ([]byte, error) {
		respEP, ok := ep.(ResponsesEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Responses API on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return respEP.CreateResponse(ctx, rewriteJSONModel(rawBody, origModel, routedModel))
	})
}

type responseStreamResult struct {
	body        io.ReadCloser
	contentType string
}

func (e *CredentialPoolEndpoint) CreateResponseStream(ctx context.Context, rawBody []byte) (io.ReadCloser, string, error) {
	origModel := extractJSONModel(rawBody)
	allowFallback := origModel == ""
	res, err := executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, routedModel string) (responseStreamResult, error) {
		respEP, ok := ep.(ResponsesEndpoint)
		if !ok {
			return responseStreamResult{}, fmt.Errorf("%w: Responses streaming API on %s", ErrCapabilityNotSupported, e.providerName)
		}
		rc, ct, err := respEP.CreateResponseStream(ctx, rewriteJSONModel(rawBody, origModel, routedModel))
		return responseStreamResult{body: rc, contentType: ct}, err
	})
	return res.body, res.contentType, err
}

func (e *CredentialPoolEndpoint) CompactResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	origModel := extractJSONModel(rawBody)
	allowFallback := origModel == ""
	return executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, routedModel string) ([]byte, error) {
		respEP, ok := ep.(ResponsesEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Responses compact API on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return respEP.CompactResponse(ctx, rewriteJSONModel(rawBody, origModel, routedModel))
	})
}

// TextCompletionEndpoint & TextCompletionStreamEndpoint

func (e *CredentialPoolEndpoint) GenerateCompletion(
	ctx context.Context,
	req *openai.LegacyCompletionRequest,
) (*openai.LegacyCompletionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("completion request is required")
	}
	return executeWithFailover(e, ctx, req.Model, false, func(ep AiEndpoint, routedModel string) (*openai.LegacyCompletionResponse, error) {
		textEP, ok := ep.(TextCompletionEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: text completions on %s", ErrCapabilityNotSupported, e.providerName)
		}
		reqCopy := *req
		reqCopy.Model = routedModel
		return textEP.GenerateCompletion(ctx, &reqCopy)
	})
}

func (e *CredentialPoolEndpoint) GenerateCompletionStream(
	ctx context.Context,
	req *openai.LegacyCompletionRequest,
) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
	if req == nil {
		respCh := make(chan *openai.LegacyCompletionResponse)
		errCh := make(chan error, 1)
		errCh <- fmt.Errorf("completion request is required")
		close(respCh)
		close(errCh)
		return respCh, errCh
	}
	return executeStreamWithFailover(e, ctx, req.Model, func(ep AiEndpoint, routedModel string) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
		streamEP, ok := ep.(TextCompletionStreamEndpoint)
		if !ok {
			respCh := make(chan *openai.LegacyCompletionResponse)
			errCh := make(chan error, 1)
			errCh <- fmt.Errorf("%w: streaming text completions on %s", ErrCapabilityNotSupported, e.providerName)
			close(respCh)
			close(errCh)
			return respCh, errCh
		}
		reqCopy := *req
		reqCopy.Model = routedModel
		return streamEP.GenerateCompletionStream(ctx, &reqCopy)
	})
}

// AnthropicTokenCounter

func (e *CredentialPoolEndpoint) CountAnthropicTokens(ctx context.Context, rawBody []byte, betaHeader string) (int32, error) {
	origModel := extractJSONModel(rawBody)
	allowFallback := origModel == ""
	return executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, routedModel string) (int32, error) {
		counter, ok := ep.(AnthropicTokenCounter)
		if !ok {
			return 0, fmt.Errorf("%w: Anthropic token counting on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return counter.CountAnthropicTokens(ctx, rewriteJSONModel(rawBody, origModel, routedModel), betaHeader)
	})
}

// AnthropicBatchEndpoint

func (e *CredentialPoolEndpoint) CreateMessageBatch(ctx context.Context, rawBody []byte, betaHeader string) ([]byte, error) {
	origModel := extractAnthropicBatchModel(rawBody)
	allowFallback := origModel == ""
	return executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, _ string) ([]byte, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.CreateMessageBatch(ctx, rawBody, betaHeader)
	})
}

func (e *CredentialPoolEndpoint) GetMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) ([]byte, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.GetMessageBatch(ctx, batchID, betaHeader)
	})
}

func (e *CredentialPoolEndpoint) ListMessageBatches(ctx context.Context, rawQuery string, betaHeader string) ([]byte, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) ([]byte, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.ListMessageBatches(ctx, rawQuery, betaHeader)
	})
}

func (e *CredentialPoolEndpoint) CancelMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) ([]byte, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.CancelMessageBatch(ctx, batchID, betaHeader)
	})
}

func (e *CredentialPoolEndpoint) DeleteMessageBatch(ctx context.Context, batchID string, betaHeader string) ([]byte, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) ([]byte, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.DeleteMessageBatch(ctx, batchID, betaHeader)
	})
}

func (e *CredentialPoolEndpoint) GetMessageBatchResults(ctx context.Context, batchID string, betaHeader string) (io.ReadCloser, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (io.ReadCloser, error) {
		batchEP, ok := ep.(AnthropicBatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: Anthropic message batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.GetMessageBatchResults(ctx, batchID, betaHeader)
	})
}

// ImageEditEndpoint

func (e *CredentialPoolEndpoint) EditImage(ctx context.Context, req *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("image edit request is required")
	}
	allowFallback := strings.TrimSpace(req.Model) == ""
	return executeWithFailover(e, ctx, req.Model, allowFallback, func(ep AiEndpoint, routedModel string) (*openai.ImageGenerationResponse, error) {
		editEP, ok := ep.(ImageEditEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: image edits on %s", ErrCapabilityNotSupported, e.providerName)
		}
		reqCopy := *req
		reqCopy.Model = routedModel
		return editEP.EditImage(ctx, &reqCopy)
	})
}

// FineTuningExtendedEndpoint

func (e *CredentialPoolEndpoint) ListFineTuningJobEvents(
	ctx context.Context,
	jobID string,
	after *string,
	limit *int32,
) (*openai.FineTuningJobEventList, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJobEventList, error) {
		extEP, ok := ep.(FineTuningExtendedEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: extended fine-tuning on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return extEP.ListFineTuningJobEvents(ctx, jobID, after, limit)
	})
}

func (e *CredentialPoolEndpoint) ListFineTuningJobCheckpoints(
	ctx context.Context,
	jobID string,
	after *string,
	limit *int32,
) (*openai.FineTuningJobCheckpointList, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJobCheckpointList, error) {
		extEP, ok := ep.(FineTuningExtendedEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: extended fine-tuning on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return extEP.ListFineTuningJobCheckpoints(ctx, jobID, after, limit)
	})
}

func (e *CredentialPoolEndpoint) PauseFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJob, error) {
		extEP, ok := ep.(FineTuningExtendedEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: extended fine-tuning on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return extEP.PauseFineTuningJob(ctx, jobID)
	})
}

func (e *CredentialPoolEndpoint) ResumeFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.FineTuningJob, error) {
		extEP, ok := ep.(FineTuningExtendedEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: extended fine-tuning on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return extEP.ResumeFineTuningJob(ctx, jobID)
	})
}

// ModelDeleteEndpoint

func (e *CredentialPoolEndpoint) DeleteModel(ctx context.Context, modelID string) error {
	allowFallback := strings.TrimSpace(modelID) == ""
	_, err := executeWithFailover(e, ctx, modelID, allowFallback, func(ep AiEndpoint, routedModel string) (struct{}, error) {
		delEP, ok := ep.(ModelDeleteEndpoint)
		if !ok {
			return struct{}{}, fmt.Errorf("%w: model deletion on %s", ErrCapabilityNotSupported, e.providerName)
		}
		target := routedModel
		if target == "" {
			target = modelID
		}
		return struct{}{}, delEP.DeleteModel(ctx, target)
	})
	return err
}

// BatchEndpoint

func (e *CredentialPoolEndpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.BatchObject, error) {
		batchEP, ok := ep.(BatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.CreateBatch(ctx, req)
	})
}

func (e *CredentialPoolEndpoint) GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.BatchObject, error) {
		batchEP, ok := ep.(BatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.GetBatch(ctx, batchID)
	})
}

func (e *CredentialPoolEndpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.BatchListResponse, error) {
		batchEP, ok := ep.(BatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.ListBatches(ctx, after, limit)
	})
}

func (e *CredentialPoolEndpoint) CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (*openai.BatchObject, error) {
		batchEP, ok := ep.(BatchEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: batches on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return batchEP.CancelBatch(ctx, batchID)
	})
}

// FileStagingEndpoint

func (e *CredentialPoolEndpoint) UploadUpstreamFile(ctx context.Context, filename string, purpose string, content []byte) (string, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) (string, error) {
		stagingEP, ok := ep.(FileStagingEndpoint)
		if !ok {
			return "", fmt.Errorf("%w: file staging on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return stagingEP.UploadUpstreamFile(ctx, filename, purpose, content)
	})
}

func (e *CredentialPoolEndpoint) DownloadUpstreamFileContent(ctx context.Context, upstreamFileID string) ([]byte, error) {
	return executeWithFailover(e, ctx, "", true, func(ep AiEndpoint, _ string) ([]byte, error) {
		stagingEP, ok := ep.(FileStagingEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: file staging on %s", ErrCapabilityNotSupported, e.providerName)
		}
		return stagingEP.DownloadUpstreamFileContent(ctx, upstreamFileID)
	})
}

// RealtimeRESTEndpoint

type realtimeRESTResult struct {
	body        []byte
	contentType string
	statusCode  int
}

func (e *CredentialPoolEndpoint) ProxyRealtimeREST(
	ctx context.Context,
	subpath string,
	contentType string,
	body []byte,
) ([]byte, string, int, error) {
	origModel := ""
	if strings.Contains(strings.ToLower(contentType), "json") || len(body) > 0 {
		origModel = extractJSONModel(body)
	}
	allowFallback := origModel == ""
	res, err := executeWithFailover(e, ctx, origModel, allowFallback, func(ep AiEndpoint, routedModel string) (realtimeRESTResult, error) {
		rtEP, ok := ep.(RealtimeRESTEndpoint)
		if !ok {
			return realtimeRESTResult{}, fmt.Errorf("%w: realtime REST on %s", ErrCapabilityNotSupported, e.providerName)
		}
		forwardBody := body
		if origModel != "" {
			forwardBody = rewriteJSONModel(body, origModel, routedModel)
		}
		respBody, respCT, status, err := rtEP.ProxyRealtimeREST(ctx, subpath, contentType, forwardBody)
		return realtimeRESTResult{body: respBody, contentType: respCT, statusCode: status}, err
	})
	return res.body, res.contentType, res.statusCode, err
}

// RerankEndpoint

func (e *CredentialPoolEndpoint) Rerank(ctx context.Context, req *openai.RerankRequest) (*openai.RerankResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("rerank request is required")
	}
	return executeWithFailover(e, ctx, req.Model, false, func(ep AiEndpoint, routedModel string) (*openai.RerankResponse, error) {
		rerankEP, ok := ep.(RerankEndpoint)
		if !ok {
			return nil, fmt.Errorf("%w: rerank on %s", ErrCapabilityNotSupported, e.providerName)
		}
		reqCopy := *req
		reqCopy.Model = routedModel
		return rerankEP.Rerank(ctx, &reqCopy)
	})
}

func extractJSONModel(rawBody []byte) string {
	if len(rawBody) == 0 {
		return ""
	}
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(rawBody, &probe); err != nil {
		return ""
	}
	return strings.TrimSpace(probe.Model)
}

func extractAnthropicBatchModel(rawBody []byte) string {
	if m := extractJSONModel(rawBody); m != "" {
		return m
	}
	if len(rawBody) == 0 {
		return ""
	}
	var probe struct {
		Requests []struct {
			Params struct {
				Model string `json:"model"`
			} `json:"params"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(rawBody, &probe); err != nil || len(probe.Requests) == 0 {
		return ""
	}
	return strings.TrimSpace(probe.Requests[0].Params.Model)
}

func rewriteJSONModel(rawBody []byte, origModel, routedModel string) []byte {
	if len(rawBody) == 0 || routedModel == "" || routedModel == origModel {
		return rawBody
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &obj); err != nil {
		return rawBody
	}
	encodedModel, err := json.Marshal(routedModel)
	if err != nil {
		return rawBody
	}
	obj["model"] = encodedModel
	rewritten, err := json.Marshal(obj)
	if err != nil {
		return rawBody
	}
	return rewritten
}
