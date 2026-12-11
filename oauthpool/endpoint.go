package oauthpool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	defaultAnthropicVersion  = "2023-06-01"
	anthropicOAuthBetaHeader = "oauth-2025-04-20"
	defaultClaudeMaxTokens   = int32(4096)
	maxFailoverAttempts      = 16
)

var _ provider.AiEndpoint = (*Endpoint)(nil)

// EndpointOption configures optional overrides on an oauthpool.Endpoint.
type EndpointOption func(*Endpoint)

// WithRegion overrides the value returned by Endpoint.Region().
func WithRegion(region string) EndpointOption {
	return func(e *Endpoint) {
		if trimmed := strings.TrimSpace(region); trimmed != "" {
			e.region = trimmed
		}
	}
}

// WithAPIBaseURL overrides the upstream API base URL for this endpoint.
func WithAPIBaseURL(baseURL string) EndpointOption {
	return func(e *Endpoint) {
		if trimmed := strings.TrimSpace(baseURL); trimmed != "" {
			e.apiBaseURLOverride = trimmed
		}
	}
}

// WithStreamIdleTimeout overrides the per-read idle timeout for SSE streams.
func WithStreamIdleTimeout(d time.Duration) EndpointOption {
	return func(e *Endpoint) {
		if d > 0 {
			e.streamIdleTimeout = d
		}
	}
}

// Endpoint adapts a Pool for a single ProviderType to ogem's provider.AiEndpoint
// interface, executing real HTTP chat completions and SSE streaming with
// automatic in-pool multi-account failover on HTTP 401/403/429/529/5xx.
type Endpoint struct {
	pool               *Pool
	providerType       ProviderType
	region             string
	apiBaseURLOverride string
	streamIdleTimeout  time.Duration

	clientMu           sync.Mutex
	defaultClient      *http.Client
	defaultStream      *http.Client
	proxyClients       map[string]*http.Client
	proxyStreamClients map[string]*http.Client
}

// NewEndpoint creates a provider.AiEndpoint backed by pool for providerType.
func NewEndpoint(pool *Pool, providerType ProviderType, opts ...EndpointOption) (*Endpoint, error) {
	if pool == nil {
		return nil, fmt.Errorf("oauthpool: pool is required")
	}
	if !providerType.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidProvider, providerType)
	}
	ep := &Endpoint{
		pool:               pool,
		providerType:       providerType,
		region:             string(providerType),
		streamIdleTimeout:  provider.DefaultStreamIdleTimeout,
		defaultClient:      provider.NewHTTPClient(),
		defaultStream:      provider.NewStreamHTTPClient(),
		proxyClients:       make(map[string]*http.Client),
		proxyStreamClients: make(map[string]*http.Client),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(ep)
		}
	}
	if ep.apiBaseURLOverride != "" {
		if err := validateHTTPURL(ep.apiBaseURLOverride); err != nil {
			return nil, fmt.Errorf("oauthpool: invalid api_base_url override: %w", err)
		}
	}
	return ep, nil
}

// NewEndpoints creates provider.AiEndpoint adapters for all supported OAuth
// providers (oauth-claude, oauth-codex, oauth-copilot, oauth-gemini).
// When pool is nil or disabled, it returns an empty map and nil error.
func NewEndpoints(pool *Pool) (map[string]*Endpoint, error) {
	if pool == nil || !pool.Enabled() {
		return map[string]*Endpoint{}, nil
	}
	out := make(map[string]*Endpoint, len(AllProviders()))
	for _, prov := range AllProviders() {
		ep, err := NewEndpoint(pool, prov)
		if err != nil {
			return nil, err
		}
		out[prov.EndpointName()] = ep
	}
	return out, nil
}

// Provider returns the registered endpoint name (e.g., "oauth-claude").
func (e *Endpoint) Provider() string {
	return e.providerType.EndpointName()
}

// Region returns the endpoint region identifier.
func (e *Endpoint) Region() string {
	return e.region
}

// Ping verifies that the pool is enabled and has at least one active account
// available for this provider without consuming upstream prompt quota.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	if !e.pool.Enabled() {
		return 0, ErrDisabled
	}
	if _, err := e.pool.SelectAccount(ctx, e.providerType, ""); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

// Shutdown closes idle HTTP connections held by this endpoint.
// It does not shut down the shared Pool.
func (e *Endpoint) Shutdown() error {
	e.clientMu.Lock()
	defClient := e.defaultClient
	defStream := e.defaultStream
	proxyClients := e.proxyClients
	proxyStreamClients := e.proxyStreamClients
	e.proxyClients = make(map[string]*http.Client)
	e.proxyStreamClients = make(map[string]*http.Client)
	e.clientMu.Unlock()

	if defClient != nil {
		defClient.CloseIdleConnections()
	}
	if defStream != nil {
		defStream.CloseIdleConnections()
	}
	for _, c := range proxyClients {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
	for _, c := range proxyStreamClients {
		if c != nil {
			c.CloseIdleConnections()
		}
	}
	return nil
}

// GenerateChatCompletion executes a non-streaming chat completion request using
// pool-selected consumer OAuth credentials with transparent multi-account failover.
func (e *Endpoint) GenerateChatCompletion(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (*openai.ChatCompletionResponse, error) {
	if !e.pool.Enabled() {
		return nil, ErrDisabled
	}
	if request == nil {
		return nil, fmt.Errorf("oauthpool: chat completion request is required")
	}

	resp, _, err := e.executeWithFailover(ctx, request, false)
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: read upstream response: %w", err)
	}

	if e.providerType == ProviderClaude {
		parsed, err := parseAnthropicMessageResponse(body, request.Model)
		if err != nil {
			return nil, err
		}
		if parsed.SystemFingerprint == "" {
			parsed.SystemFingerprint = fmt.Sprintf("open-gemini/%s/%s/%s", e.Provider(), e.Region(), parsed.Model)
		}
		return parsed, nil
	}

	var completion openai.ChatCompletionResponse
	if err := json.Unmarshal(body, &completion); err != nil {
		return nil, fmt.Errorf("oauthpool: decode upstream response: %w", err)
	}
	if completion.Id == "" {
		completion.Id = "chatcmpl-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	}
	if completion.Created == 0 {
		completion.Created = time.Now().Unix()
	}
	if completion.Model == "" {
		completion.Model = request.Model
	}
	if completion.Object == "" {
		completion.Object = "chat.completion"
	}
	return &completion, nil
}

// GenerateChatCompletionStream executes a streaming SSE chat completion request
// with transparent pre-stream failover across multiple pool accounts on 401/403/429/529/5xx.
func (e *Endpoint) GenerateChatCompletionStream(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if !e.pool.Enabled() {
			errorCh <- ErrDisabled
			return
		}
		if request == nil {
			errorCh <- fmt.Errorf("oauthpool: chat completion request is required")
			return
		}

		resp, _, err := e.executeWithFailover(ctx, request, true)
		if err != nil {
			errorCh <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if e.providerType == ProviderClaude {
			e.streamAnthropicSSE(ctx, resp.Body, request.Model, responseCh, errorCh)
			return
		}
		provider.StreamOpenAICompatibleSSEWithIdleTimeout(ctx, resp.Body, e.streamIdleTimeout, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

func (e *Endpoint) executeWithFailover(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
	streaming bool,
) (*http.Response, *Account, error) {
	pcfg, err := e.pool.Config().ProviderConfig(e.providerType)
	if err != nil {
		return nil, nil, err
	}
	apiBaseURL := pcfg.APIBaseURL
	if e.apiBaseURLOverride != "" {
		apiBaseURL = e.apiBaseURLOverride
	}
	if err := validateHTTPURL(apiBaseURL); err != nil {
		return nil, nil, fmt.Errorf("oauthpool: invalid api_base_url for %s: %w", e.providerType, err)
	}

	payload, err := e.encodeRequestBody(request, streaming)
	if err != nil {
		return nil, nil, err
	}

	var (
		excluded      []string
		refreshedOnce = make(map[string]bool)
		overrideAcct  *Account
		lastErr       error
	)

	for range maxFailoverAttempts {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		var acct *Account
		if overrideAcct != nil {
			acct = overrideAcct
			overrideAcct = nil
		} else {
			acct, err = e.pool.SelectAccount(ctx, e.providerType, request.Model, excluded...)
			if err != nil {
				if lastErr != nil {
					return nil, nil, fmt.Errorf("oauthpool: all accounts exhausted for %s: %w", e.Provider(), lastErr)
				}
				return nil, nil, err
			}
		}

		httpReq, err := e.buildUpstreamRequest(ctx, apiBaseURL, pcfg, acct, request, payload, streaming)
		if err != nil {
			return nil, nil, err
		}

		proxyURL := firstNonEmpty(acct.ProxyURL, pcfg.ProxyURL)
		client, err := e.httpClientForProxy(proxyURL, streaming)
		if err != nil {
			excluded = append(excluded, acct.ID)
			lastErr = err
			continue
		}

		resp, doErr := client.Do(httpReq)
		if doErr != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			lastErr = fmt.Errorf("oauthpool: upstream request failed for %s: %w", e.Provider(), doErr)
			excluded = append(excluded, acct.ID)
			continue
		}

		statusErr := provider.CheckHTTPStatus(resp)
		if statusErr == nil {
			return resp, acct, nil
		}
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()

		var httpErr *provider.HTTPStatusError
		if !errors.As(statusErr, &httpErr) || httpErr == nil {
			return nil, nil, statusErr
		}

		switch {
		case httpErr.StatusCode == http.StatusUnauthorized || httpErr.StatusCode == http.StatusForbidden:
			if !refreshedOnce[acct.ID] {
				refreshedOnce[acct.ID] = true
				fresh, retrySame := e.pool.MarkAccountError(ctx, acct.ID, httpErr.StatusCode, httpErr)
				if retrySame && fresh != nil {
					overrideAcct = fresh
					lastErr = httpErr
					continue
				}
			} else {
				e.pool.MarkAccountFatalError(acct.ID, httpErr.Error())
			}
			excluded = append(excluded, acct.ID)
			lastErr = httpErr
			continue

		case httpErr.StatusCode == http.StatusTooManyRequests || httpErr.StatusCode == 529 || httpErr.IsRateLimit():
			e.pool.MarkCooldown(acct.ID, request.Model, httpErr.RetryAfter, httpErr.Error())
			excluded = append(excluded, acct.ID)
			lastErr = httpErr
			continue

		case httpErr.StatusCode >= http.StatusInternalServerError || httpErr.StatusCode == http.StatusRequestTimeout:
			excluded = append(excluded, acct.ID)
			lastErr = httpErr
			continue

		default:
			// Non-retryable 4xx client request error (e.g., 400/404/422): do not penalize account.
			return nil, nil, httpErr
		}
	}

	if lastErr != nil {
		return nil, nil, fmt.Errorf("oauthpool: failover attempts exhausted for %s: %w", e.Provider(), lastErr)
	}
	return nil, nil, fmt.Errorf("%w for %s", ErrNoAvailableAccount, e.Provider())
}

func (e *Endpoint) encodeRequestBody(request *openai.ChatCompletionRequest, streaming bool) ([]byte, error) {
	if e.providerType == ProviderClaude {
		wire, err := buildAnthropicMessagesRequest(request, streaming)
		if err != nil {
			return nil, err
		}
		return json.Marshal(wire)
	}

	clean := request.StripOpenAIIncompatibleFields()
	streamVal := streaming
	clean.Stream = &streamVal
	return json.Marshal(clean)
}

func (e *Endpoint) buildUpstreamRequest(
	ctx context.Context,
	apiBaseURL string,
	pcfg ProviderOAuthConfig,
	acct *Account,
	origReq *openai.ChatCompletionRequest,
	payload []byte,
	streaming bool,
) (*http.Request, error) {
	base := strings.TrimRight(strings.TrimSpace(apiBaseURL), "/")
	var targetURL string
	if e.providerType == ProviderClaude {
		if strings.HasSuffix(base, "/v1") {
			targetURL = base + "/messages"
		} else {
			targetURL = base + "/v1/messages"
		}
	} else {
		targetURL = base + "/chat/completions"
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("oauthpool: create upstream request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if streaming {
		httpReq.Header.Set("Accept", "text/event-stream")
	} else {
		httpReq.Header.Set("Accept", "application/json")
	}
	httpReq.Header.Set("Authorization", "Bearer "+acct.EffectiveToken())

	switch e.providerType {
	case ProviderClaude:
		version := defaultAnthropicVersion
		if origReq != nil && strings.TrimSpace(origReq.AnthropicVersion) != "" {
			version = sanitizeSingleLineHeader(origReq.AnthropicVersion)
		}
		httpReq.Header.Set("anthropic-version", version)
		beta := anthropicOAuthBetaHeader
		if origReq != nil && strings.TrimSpace(origReq.AnthropicBeta) != "" {
			extraBeta := sanitizeSingleLineHeader(origReq.AnthropicBeta)
			if !strings.Contains(extraBeta, anthropicOAuthBetaHeader) {
				beta = extraBeta + "," + anthropicOAuthBetaHeader
			} else {
				beta = extraBeta
			}
		}
		httpReq.Header.Set("anthropic-beta", beta)

	case ProviderCopilot:
		httpReq.Header.Set("Copilot-Integration-Id", "vscode-chat")
		httpReq.Header.Set("Editor-Version", copilotEditorVersion)
		httpReq.Header.Set("Editor-Plugin-Version", copilotEditorPluginVersion)
		httpReq.Header.Set("Openai-Intent", "conversation-panel")
		httpReq.Header.Set("User-Agent", copilotUserAgent)

	case ProviderCodex:
		if acct.Metadata != nil {
			if acctID := sanitizeSingleLineHeader(acct.Metadata["account_id"]); acctID != "" {
				httpReq.Header.Set("ChatGPT-Account-Id", acctID)
			}
		}
	}

	applyExtraHeaders(httpReq, pcfg.ExtraHeaders)
	return httpReq, nil
}

func (e *Endpoint) httpClientForProxy(proxyURL string, streaming bool) (*http.Client, error) {
	trimmed := strings.TrimSpace(proxyURL)
	if trimmed == "" {
		if streaming {
			return e.defaultStream, nil
		}
		return e.defaultClient, nil
	}
	if err := validateProxyURL(trimmed); err != nil {
		return nil, fmt.Errorf("oauthpool: invalid proxy URL: %w", err)
	}

	e.clientMu.Lock()
	var existing *http.Client
	if streaming {
		existing = e.proxyStreamClients[trimmed]
	} else {
		existing = e.proxyClients[trimmed]
	}
	e.clientMu.Unlock()
	if existing != nil {
		return existing, nil
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("oauthpool: parse proxy URL: %w", err)
	}
	headerTimeout := 60 * time.Second
	if streaming {
		headerTimeout = 120 * time.Second
	}
	tr := provider.NewTransport(headerTimeout)
	tr.Proxy = http.ProxyURL(parsed)
	client := &http.Client{
		Transport:     tr,
		CheckRedirect: provider.RejectCrossOriginRedirects,
	}

	e.clientMu.Lock()
	if streaming {
		if prev := e.proxyStreamClients[trimmed]; prev != nil {
			e.clientMu.Unlock()
			client.CloseIdleConnections()
			return prev, nil
		}
		e.proxyStreamClients[trimmed] = client
	} else {
		if prev := e.proxyClients[trimmed]; prev != nil {
			e.clientMu.Unlock()
			client.CloseIdleConnections()
			return prev, nil
		}
		e.proxyClients[trimmed] = client
	}
	e.clientMu.Unlock()
	return client, nil
}

// Unsupported modalities return clean structured errors wrapping ErrUnsupportedModality.

func (e *Endpoint) GenerateEmbedding(_ context.Context, _ *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	return nil, fmt.Errorf("%w: embeddings are not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) GenerateImage(_ context.Context, _ *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	return nil, fmt.Errorf("%w: image generation is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) TranscribeAudio(_ context.Context, _ *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	return nil, fmt.Errorf("%w: audio transcription is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) TranslateAudio(_ context.Context, _ *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	return nil, fmt.Errorf("%w: audio translation is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) GenerateSpeech(_ context.Context, _ *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	return nil, fmt.Errorf("%w: speech generation is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) ModerateContent(_ context.Context, _ *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	return nil, fmt.Errorf("%w: content moderation is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) CreateFineTuningJob(_ context.Context, _ *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("%w: fine-tuning is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) GetFineTuningJob(_ context.Context, _ string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("%w: fine-tuning is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) ListFineTuningJobs(_ context.Context, _ *string, _ *int32) (*openai.FineTuningJobList, error) {
	return nil, fmt.Errorf("%w: fine-tuning is not supported by %s", ErrUnsupportedModality, e.Provider())
}

func (e *Endpoint) CancelFineTuningJob(_ context.Context, _ string) (*openai.FineTuningJob, error) {
	return nil, fmt.Errorf("%w: fine-tuning is not supported by %s", ErrUnsupportedModality, e.Provider())
}

// --- Anthropic Messages wire translation for ProviderClaude ---

type anthropicMessageRequest struct {
	Model         string               `json:"model"`
	Messages      []anthropicMessage   `json:"messages"`
	System        string               `json:"system,omitempty"`
	MaxTokens     int32                `json:"max_tokens"`
	Temperature   *float32             `json:"temperature,omitempty"`
	TopP          *float32             `json:"top_p,omitempty"`
	TopK          *int32               `json:"top_k,omitempty"`
	StopSequences []string             `json:"stop_sequences,omitempty"`
	Tools         []anthropicToolDef   `json:"tools,omitempty"`
	ToolChoice    *anthropicToolChoice `json:"tool_choice,omitempty"`
	Stream        bool                 `json:"stream,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

type anthropicContentBlock struct {
	Type      string         `json:"type"`
	Text      string         `json:"text,omitempty"`
	ID        string         `json:"id,omitempty"`
	Name      string         `json:"name,omitempty"`
	Input     any            `json:"input,omitempty"`
	ToolUseID string         `json:"tool_use_id,omitempty"`
	Content   string         `json:"content,omitempty"`
	IsError   bool           `json:"is_error,omitempty"`
	Source    map[string]any `json:"source,omitempty"`
}

type anthropicToolDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	InputSchema any    `json:"input_schema"`
}

type anthropicToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

func buildAnthropicMessagesRequest(req *openai.ChatCompletionRequest, streaming bool) (*anthropicMessageRequest, error) {
	maxTokens := defaultClaudeMaxTokens
	if req.MaxCompletionTokens != nil && *req.MaxCompletionTokens > 0 {
		maxTokens = *req.MaxCompletionTokens
	} else if req.MaxTokens != nil && *req.MaxTokens > 0 {
		maxTokens = *req.MaxTokens
	}

	var (
		systemParts []string
		messages    []anthropicMessage
	)

	for _, msg := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(msg.Role))
		if role == "system" || role == "developer" {
			if txt := extractPlainText(msg.Content); txt != "" {
				systemParts = append(systemParts, txt)
			}
			continue
		}

		if role == "tool" || role == "function" {
			toolUseID := ""
			if msg.ToolCallId != nil {
				toolUseID = *msg.ToolCallId
			}
			block := anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: toolUseID,
				Content:   extractPlainText(msg.Content),
				IsError:   msg.IsError != nil && *msg.IsError,
			}
			messages = appendAnthropicMessage(messages, "user", []anthropicContentBlock{block})
			continue
		}

		targetRole := "user"
		if role == "assistant" {
			targetRole = "assistant"
		}

		blocks := extractAnthropicContentBlocks(msg)
		if len(blocks) == 0 {
			continue
		}
		messages = appendAnthropicMessage(messages, targetRole, blocks)
	}

	out := &anthropicMessageRequest{
		Model:       req.Model,
		Messages:    messages,
		System:      strings.Join(systemParts, "\n\n"),
		MaxTokens:   maxTokens,
		Temperature: req.Temperature,
		TopP:        req.TopP,
		Stream:      streaming,
	}
	if req.TopK != nil && *req.TopK > 0 {
		topK := clampInt64ToInt32(int64(*req.TopK))
		out.TopK = &topK
	}
	if req.StopSequences != nil && len(req.StopSequences.Sequences) > 0 {
		out.StopSequences = req.StopSequences.Sequences
	}
	if len(req.Tools) > 0 {
		out.Tools = make([]anthropicToolDef, 0, len(req.Tools))
		for _, t := range req.Tools {
			if t.Type != "function" {
				continue
			}
			var schema any = map[string]any{"type": "object", "properties": map[string]any{}}
			if t.Function.Parameters != nil {
				schema = t.Function.Parameters
			}
			desc := ""
			if t.Function.Description != nil {
				desc = *t.Function.Description
			}
			out.Tools = append(out.Tools, anthropicToolDef{
				Name:        t.Function.Name,
				Description: desc,
				InputSchema: schema,
			})
		}
	}
	if req.ToolChoice != nil {
		if req.ToolChoice.Value != nil {
			switch *req.ToolChoice.Value {
			case openai.ToolChoiceAuto:
				out.ToolChoice = &anthropicToolChoice{Type: "auto"}
			case openai.ToolChoiceRequired:
				out.ToolChoice = &anthropicToolChoice{Type: "any"}
			case openai.ToolChoiceNone:
				out.ToolChoice = &anthropicToolChoice{Type: "none"}
			}
		} else if req.ToolChoice.Struct != nil && req.ToolChoice.Struct.Function != nil {
			out.ToolChoice = &anthropicToolChoice{
				Type: "tool",
				Name: req.ToolChoice.Struct.Function.Name,
			}
		}
	}

	return out, nil
}

func appendAnthropicMessage(msgs []anthropicMessage, role string, blocks []anthropicContentBlock) []anthropicMessage {
	if len(msgs) > 0 && msgs[len(msgs)-1].Role == role {
		msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
		return msgs
	}
	return append(msgs, anthropicMessage{Role: role, Content: blocks})
}

func extractPlainText(content *openai.MessageContent) string {
	if content == nil {
		return ""
	}
	if content.String != nil {
		return *content.String
	}
	var sb strings.Builder
	for _, p := range content.Parts {
		if p.Type == "text" {
			sb.WriteString(p.GetText())
		}
	}
	return sb.String()
}

func extractAnthropicContentBlocks(msg openai.Message) []anthropicContentBlock {
	var blocks []anthropicContentBlock
	if msg.Content != nil {
		if msg.Content.String != nil && *msg.Content.String != "" {
			blocks = append(blocks, anthropicContentBlock{Type: "text", Text: *msg.Content.String})
		}
		for _, p := range msg.Content.Parts {
			switch p.Type {
			case "text":
				if txt := p.GetText(); txt != "" {
					blocks = append(blocks, anthropicContentBlock{Type: "text", Text: txt})
				}
			case "image_url", "image":
				if img := p.GetImageURL(); img != nil && strings.TrimSpace(img.URL) != "" {
					if src := parseDataURLImageSource(img.URL); src != nil {
						blocks = append(blocks, anthropicContentBlock{Type: "image", Source: src})
					} else {
						blocks = append(blocks, anthropicContentBlock{
							Type:   "image",
							Source: map[string]any{"type": "url", "url": img.URL},
						})
					}
				}
			}
		}
	}
	for _, tc := range msg.ToolCalls {
		if tc.Function == nil {
			continue
		}
		var inputObj any = map[string]any{}
		if strings.TrimSpace(tc.Function.Arguments) != "" {
			var decoded any
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &decoded); err == nil {
				inputObj = decoded
			}
		}
		blocks = append(blocks, anthropicContentBlock{
			Type:  "tool_use",
			ID:    tc.Id,
			Name:  tc.Function.Name,
			Input: inputObj,
		})
	}
	return blocks
}

func parseDataURLImageSource(rawURL string) map[string]any {
	if !strings.HasPrefix(rawURL, "data:") {
		return nil
	}
	meta, payload, ok := strings.Cut(strings.TrimPrefix(rawURL, "data:"), ",")
	if !ok {
		return nil
	}
	mediaType, rest, _ := strings.Cut(meta, ";")
	if !strings.Contains(strings.ToLower(rest), "base64") || strings.TrimSpace(mediaType) == "" {
		return nil
	}
	return map[string]any{
		"type":       "base64",
		"media_type": strings.TrimSpace(mediaType),
		"data":       payload,
	}
}

type anthropicMessageResponse struct {
	ID         string `json:"id"`
	Type       string `json:"type"`
	Role       string `json:"role"`
	Model      string `json:"model"`
	StopReason string `json:"stop_reason"`
	Content    []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	} `json:"content"`
	Usage struct {
		InputTokens              int64 `json:"input_tokens"`
		OutputTokens             int64 `json:"output_tokens"`
		CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
		CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"`
}

func parseAnthropicMessageResponse(body []byte, fallbackModel string) (*openai.ChatCompletionResponse, error) {
	var raw anthropicMessageResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("oauthpool: decode anthropic response: %w", err)
	}

	var (
		textBuilder     strings.Builder
		thinkingBuilder strings.Builder
		toolCalls       []openai.ToolCall
	)
	for _, blk := range raw.Content {
		switch blk.Type {
		case "text":
			textBuilder.WriteString(blk.Text)
		case "thinking":
			thinkingBuilder.WriteString(blk.Thinking)
		case "tool_use":
			args := strings.TrimSpace(string(blk.Input))
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, openai.ToolCall{
				Id:   blk.ID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      blk.Name,
					Arguments: args,
				},
			})
		}
	}

	msg := openai.Message{Role: "assistant"}
	if textBuilder.Len() > 0 {
		s := textBuilder.String()
		msg.Content = &openai.MessageContent{String: &s}
	}
	if thinkingBuilder.Len() > 0 {
		s := thinkingBuilder.String()
		msg.ReasoningContent = &s
	}
	if len(toolCalls) > 0 {
		msg.ToolCalls = toolCalls
	}

	model := raw.Model
	if model == "" {
		model = fallbackModel
	}
	id := raw.ID
	if id == "" {
		id = "chatcmpl-" + strings.ReplaceAll(uuid.New().String(), "-", "")
	}

	totalPrompt := raw.Usage.InputTokens + raw.Usage.CacheReadInputTokens + raw.Usage.CacheCreationInputTokens
	usage := openai.Usage{
		PromptTokens:     clampInt64ToInt32(totalPrompt),
		CompletionTokens: clampInt64ToInt32(raw.Usage.OutputTokens),
		TotalTokens:      clampInt64ToInt32(totalPrompt + raw.Usage.OutputTokens),
	}
	if raw.Usage.CacheReadInputTokens > 0 || raw.Usage.CacheCreationInputTokens > 0 {
		usage.PromptTokensDetails = &openai.PromptTokensDetails{
			CachedTokens:        clampInt64ToInt32(raw.Usage.CacheReadInputTokens),
			CacheCreationTokens: clampInt64ToInt32(raw.Usage.CacheCreationInputTokens),
		}
	}

	return &openai.ChatCompletionResponse{
		Id:      id,
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   model,
		Choices: []openai.Choice{
			{
				Index:         0,
				Message:       msg,
				FinishReason:  mapAnthropicStopReason(raw.StopReason),
				RawStopReason: raw.StopReason,
			},
		},
		Usage: usage,
	}, nil
}

func (e *Endpoint) streamAnthropicSSE(
	ctx context.Context,
	body io.ReadCloser,
	fallbackModel string,
	respCh chan<- *openai.ChatCompletionStreamResponse,
	errCh chan<- error,
) {
	if ctx == nil {
		ctx = context.Background()
	}
	idleTimeout := e.streamIdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = provider.DefaultStreamIdleTimeout
	}
	idleReader := newStreamIdleReader(ctx, body, idleTimeout)
	defer func() { _ = idleReader.Close() }()

	scanner := provider.NewSSEScanner(idleReader)
	var (
		msgID          = "chatcmpl-" + strings.ReplaceAll(uuid.New().String(), "-", "")
		model          = fallbackModel
		created        = time.Now().Unix()
		sentRole       bool
		sawFinish      bool
		inputTokens    int64
		cacheReadTok   int64
		cacheCreateTok int64
		toolIdxByBlock = make(map[int]int32)
		nextToolIdx    int32
	)

	emit := func(chunk *openai.ChatCompletionStreamResponse) bool {
		select {
		case respCh <- chunk:
			return true
		case <-ctx.Done():
			return false
		}
	}

	sendErr := func(err error) {
		select {
		case errCh <- err:
		default:
		}
	}

	for scanner.Scan() {
		if ctx.Err() != nil {
			return
		}
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		var data string
		switch {
		case strings.HasPrefix(line, "data: "):
			data = strings.TrimPrefix(line, "data: ")
		case strings.HasPrefix(line, "data:"):
			data = strings.TrimPrefix(line, "data:")
		default:
			continue
		}
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}

		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message *struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage struct {
					InputTokens              int64 `json:"input_tokens"`
					CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
					CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
			ContentBlock *struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta *struct {
				Type        string `json:"type"`
				Text        string `json:"text"`
				Thinking    string `json:"thinking"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
			Usage *struct {
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			sendErr(fmt.Errorf("oauthpool: decode anthropic SSE event: %w", err))
			return
		}

		switch ev.Type {
		case "error":
			msg := "anthropic stream error"
			errType := ""
			if ev.Error != nil {
				errType = ev.Error.Type
				if ev.Error.Message != "" {
					msg = ev.Error.Message
				}
			}
			sendErr(&provider.HTTPStatusError{Type: errType, Message: msg})
			return

		case "message_start":
			if ev.Message != nil {
				if ev.Message.ID != "" {
					msgID = ev.Message.ID
				}
				if ev.Message.Model != "" {
					model = ev.Message.Model
				}
				inputTokens = ev.Message.Usage.InputTokens
				cacheReadTok = ev.Message.Usage.CacheReadInputTokens
				cacheCreateTok = ev.Message.Usage.CacheCreationInputTokens
			}
			if !sentRole {
				sentRole = true
				role := "assistant"
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Role: &role}}},
				}) {
					return
				}
			}

		case "content_block_start":
			if ev.ContentBlock != nil && ev.ContentBlock.Type == "tool_use" {
				tIdx := nextToolIdx
				nextToolIdx++
				toolIdxByBlock[ev.Index] = tIdx
				id := ev.ContentBlock.ID
				typ := "function"
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{{
								Index:    &tIdx,
								Id:       &id,
								Type:     &typ,
								Function: &openai.FunctionCall{Name: ev.ContentBlock.Name},
							}},
						},
					}},
				}) {
					return
				}
			}

		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				txt := ev.Delta.Text
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: &txt}}},
				}) {
					return
				}
			case "thinking_delta":
				th := ev.Delta.Thinking
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{ReasoningContent: &th}}},
				}) {
					return
				}
			case "input_json_delta":
				tIdx := toolIdxByBlock[ev.Index]
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{
						Index: 0,
						Delta: openai.MessageDelta{
							ToolCalls: []openai.ToolCallDelta{{
								Index:    &tIdx,
								Function: &openai.FunctionCall{Arguments: ev.Delta.PartialJSON},
							}},
						},
					}},
				}) {
					return
				}
			}

		case "message_delta":
			var finishReason *string
			rawStop := ""
			if ev.Delta != nil && ev.Delta.StopReason != "" {
				rawStop = ev.Delta.StopReason
				mapped := mapAnthropicStopReason(rawStop)
				finishReason = &mapped
				sawFinish = true
			}
			var usage *openai.Usage
			if ev.Usage != nil {
				totalPrompt := inputTokens + cacheReadTok + cacheCreateTok
				u := openai.Usage{
					PromptTokens:     clampInt64ToInt32(totalPrompt),
					CompletionTokens: clampInt64ToInt32(ev.Usage.OutputTokens),
					TotalTokens:      clampInt64ToInt32(totalPrompt + ev.Usage.OutputTokens),
				}
				usage = &u
			}
			if finishReason != nil || usage != nil {
				if !emit(&openai.ChatCompletionStreamResponse{
					Id:      msgID,
					Object:  "chat.completion.chunk",
					Created: created,
					Model:   model,
					Choices: []openai.ChoiceDelta{{
						Index:         0,
						FinishReason:  finishReason,
						RawStopReason: rawStop,
					}},
					Usage: usage,
				}) {
					return
				}
			}

		case "message_stop":
			return
		}
	}

	if ctx.Err() != nil {
		return
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, provider.ErrStreamIdleTimeout) {
			sendErr(fmt.Errorf("%w: no anthropic stream data received for %s", provider.ErrStreamIdleTimeout, idleTimeout))
		} else {
			sendErr(fmt.Errorf("oauthpool: read anthropic stream: %w", err))
		}
		return
	}
	if !sawFinish {
		sendErr(fmt.Errorf("%w: anthropic stream ended without message_stop", provider.ErrStreamTruncated))
	}
}

type streamIdleReader struct {
	ctx       context.Context
	rc        io.ReadCloser
	timeout   time.Duration
	closeOnce sync.Once
	mu        sync.Mutex
	timedOut  bool
}

func newStreamIdleReader(ctx context.Context, rc io.ReadCloser, timeout time.Duration) *streamIdleReader {
	return &streamIdleReader{
		ctx:     ctx,
		rc:      rc,
		timeout: timeout,
	}
}

func (r *streamIdleReader) Close() error {
	var err error
	r.closeOnce.Do(func() {
		err = r.rc.Close()
	})
	return err
}

func (r *streamIdleReader) Read(p []byte) (int, error) {
	r.mu.Lock()
	alreadyTimedOut := r.timedOut
	r.mu.Unlock()
	if alreadyTimedOut {
		return 0, provider.ErrStreamIdleTimeout
	}
	if err := r.ctx.Err(); err != nil {
		_ = r.Close()
		return 0, err
	}

	var (
		mu       sync.Mutex
		finished bool
		fired    = make(chan struct{})
	)
	timer := time.AfterFunc(r.timeout, func() {
		defer close(fired)
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		mu.Unlock()
		r.mu.Lock()
		r.timedOut = true
		r.mu.Unlock()
		_ = r.Close()
	})

	var (
		ctxFired chan struct{}
		stopCtx  func() bool
	)
	if r.ctx.Done() != nil {
		ctxFired = make(chan struct{})
		stopCtx = context.AfterFunc(r.ctx, func() {
			defer close(ctxFired)
			mu.Lock()
			if finished {
				mu.Unlock()
				return
			}
			mu.Unlock()
			_ = r.Close()
		})
	}

	n, err := r.rc.Read(p)

	mu.Lock()
	finished = true
	mu.Unlock()

	if !timer.Stop() {
		<-fired
	}
	if stopCtx != nil && !stopCtx() {
		<-ctxFired
	}

	r.mu.Lock()
	didTimeout := r.timedOut
	r.mu.Unlock()
	if didTimeout && (err != nil || n == 0) {
		return n, provider.ErrStreamIdleTimeout
	}
	return n, err
}

func mapAnthropicStopReason(reason string) string {
	switch reason {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default:
		return "stop"
	}
}

func clampInt64ToInt32(v int64) int32 {
	if v > math.MaxInt32 {
		return math.MaxInt32
	}
	if v < math.MinInt32 {
		return math.MinInt32
	}
	return int32(v)
}

func sanitizeSingleLineHeader(v string) string {
	return strings.TrimSpace(strings.NewReplacer("\r", "", "\n", "").Replace(v))
}
