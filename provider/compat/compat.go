package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const (
	maxFailoverAttempts        = 3
	maxParsedRetryAfter        = 30 * time.Minute
	defaultAuthFailureCooldown = 10 * time.Minute
)

// KeyPoolEntryStatus is a sanitized, read-only status snapshot of one credential slot.
// Raw key material is never exposed.
type KeyPoolEntryStatus struct {
	Index          int                  `json:"index"`
	ID             string               `json:"id,omitempty"`
	MaskedKey      string               `json:"masked_key"`
	Healthy        bool                 `json:"healthy"`
	FailureCount   int64                `json:"failure_count"`
	CooldownUntil  time.Time            `json:"cooldown_until,omitempty"`
	ModelCooldowns map[string]time.Time `json:"model_cooldowns,omitempty"`
}

var (
	_ provider.AiEndpoint             = (*Endpoint)(nil)
	_ provider.RerankEndpoint         = (*Endpoint)(nil)
	_ provider.TextCompletionEndpoint = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable = (*Endpoint)(nil)
)

// Config configures a unified OpenAI-compatible multi-account Endpoint.
type Config struct {
	ProviderName                   string
	Region                         string
	BaseURL                        string
	APIKeys                        []string
	CredentialPool                 *provider.CredentialPool
	CredentialStrategy             provider.CredentialSelectionStrategy
	Headers                        map[string]string
	AuthHeader                     string
	AuthPrefix                     string
	NoAuthPrefix                   bool
	ChatPath                       string
	PingModel                      string
	RequiresAPIKey                 bool
	ZeroDataRetention              bool
	MaxCompletionTokensAsMaxTokens bool
	RerankTopKField                bool
	SupportsWebSearchOptions       bool
	Capabilities                   Capabilities
	HTTPClient                     *http.Client
	StreamHTTPClient               *http.Client
}

// Endpoint implements provider.AiEndpoint, provider.RerankEndpoint, and
// provider.TextCompletionEndpoint for any OpenAI-compatible inference provider,
// backed by provider.CredentialPool for multi-account rotation, model-scoped
// rate-limit cooldowns, and account-level auth-failure isolation.
type Endpoint struct {
	providerName                   string
	region                         string
	baseURL                        *url.URL
	credPool                       *provider.CredentialPool
	ownsCredPool                   bool
	headers                        map[string]string
	authHeader                     string
	authPrefix                     string
	noAuthPrefix                   bool
	chatPath                       string
	pingModel                      string
	requiresAPIKey                 bool
	zeroDataRetention              bool
	maxCompletionTokensAsMaxTokens bool
	rerankTopKField                bool
	supportsWebSearchOptions       bool
	capabilities                   Capabilities
	hasExplicitCapabilities        bool
	httpClient                     *http.Client
	streamClient                   *http.Client
	ownsHTTPClient                 bool
	ownsStreamClient               bool
}

func buildCredentialConfigsFromAPIKeys(keys []string) []provider.CredentialConfig {
	seen := make(map[string]struct{}, len(keys))
	configs := make([]provider.CredentialConfig, 0, len(keys))
	for _, raw := range keys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		configs = append(configs, provider.CredentialConfig{
			ID:     fmt.Sprintf("key-%d", len(configs)),
			APIKey: trimmed,
		})
	}
	return configs
}

func enabledCredentialCount(pool *provider.CredentialPool) int {
	if pool == nil {
		return 0
	}
	count := 0
	for _, snap := range pool.Snapshot() {
		if snap.Enabled {
			count++
		}
	}
	return count
}

// NewEndpoint validates cfg and constructs a ready-to-use OpenAI-compatible Endpoint.
func NewEndpoint(cfg Config) (*Endpoint, error) {
	providerName := strings.TrimSpace(cfg.ProviderName)
	if providerName == "" {
		return nil, fmt.Errorf("provider name is required")
	}

	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "default"
	}

	parsedBase, err := normalizeBaseURL(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL for provider %q: %w", providerName, err)
	}

	pool := cfg.CredentialPool
	ownsPool := false
	if pool == nil {
		credConfigs := buildCredentialConfigsFromAPIKeys(cfg.APIKeys)
		pool, err = provider.NewCredentialPool(credConfigs, cfg.CredentialStrategy)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize credential pool for provider %q: %w", providerName, err)
		}
		ownsPool = true
	}
	if cfg.RequiresAPIKey && enabledCredentialCount(pool) == 0 {
		if ownsPool {
			pool.CloseIdleConnections()
		}
		return nil, fmt.Errorf("provider %q requires at least one non-empty API key", providerName)
	}

	headers := make(map[string]string, len(cfg.Headers))
	for k, v := range cfg.Headers {
		trimmedKey := strings.TrimSpace(k)
		if trimmedKey == "" {
			continue
		}
		headers[trimmedKey] = v
	}

	httpClient := cfg.HTTPClient
	ownsHTTP := false
	if httpClient == nil {
		httpClient = provider.NewHTTPClient()
		ownsHTTP = true
	}

	streamClient := cfg.StreamHTTPClient
	ownsStream := false
	if streamClient == nil {
		streamClient = provider.NewStreamHTTPClient()
		ownsStream = true
	}

	return &Endpoint{
		providerName:                   providerName,
		region:                         region,
		baseURL:                        parsedBase,
		credPool:                       pool,
		ownsCredPool:                   ownsPool,
		headers:                        headers,
		authHeader:                     strings.TrimSpace(cfg.AuthHeader),
		authPrefix:                     cfg.AuthPrefix,
		noAuthPrefix:                   cfg.NoAuthPrefix,
		chatPath:                       strings.TrimSpace(cfg.ChatPath),
		pingModel:                      strings.TrimSpace(cfg.PingModel),
		requiresAPIKey:                 cfg.RequiresAPIKey,
		zeroDataRetention:              cfg.ZeroDataRetention,
		maxCompletionTokensAsMaxTokens: cfg.MaxCompletionTokensAsMaxTokens,
		rerankTopKField:                cfg.RerankTopKField,
		supportsWebSearchOptions:       cfg.SupportsWebSearchOptions,
		capabilities:                   cfg.Capabilities,
		hasExplicitCapabilities:        cfg.Capabilities != (Capabilities{}),
		httpClient:                     httpClient,
		streamClient:                   streamClient,
		ownsHTTPClient:                 ownsHTTP,
		ownsStreamClient:               ownsStream,
	}, nil
}

// NewPresetEndpoint constructs an Endpoint from a built-in preset name.
// If baseURLOverride is non-empty it overrides the preset's DefaultBaseURL.
// If baseURLOverride changes the normalized origin (or fails to match the HTTPS host suffix
// of a {placeholder} template preset) relative to preset.DefaultBaseURL, ZeroDataRetention
// is cleared to false (fail-closed); custom origins must opt in via explicit
// Config.ZeroDataRetention in NewEndpoint.
func NewPresetEndpoint(presetName, region, baseURLOverride string, apiKeys []string) (*Endpoint, error) {
	preset, ok := LookupPreset(presetName)
	if !ok {
		return nil, fmt.Errorf("unknown compat provider preset %q", presetName)
	}

	baseURL := strings.TrimSpace(baseURLOverride)
	zdr := preset.ZeroDataRetention
	if baseURL == "" {
		baseURL = preset.DefaultBaseURL
	} else if zdr && !matchesPresetZDROrigin(preset.DefaultBaseURL, baseURL) {
		zdr = false
	}

	return NewEndpoint(Config{
		ProviderName:                   preset.Name,
		Region:                         region,
		BaseURL:                        baseURL,
		APIKeys:                        apiKeys,
		Headers:                        preset.DefaultHeaders,
		AuthHeader:                     preset.AuthHeader,
		AuthPrefix:                     preset.AuthPrefix,
		NoAuthPrefix:                   preset.NoAuthPrefix,
		ChatPath:                       preset.ChatPath,
		PingModel:                      preset.PingModel,
		RequiresAPIKey:                 preset.RequiresAPIKey,
		ZeroDataRetention:              zdr,
		MaxCompletionTokensAsMaxTokens: preset.MaxCompletionTokensAsMaxTokens,
		RerankTopKField:                preset.RerankTopKField,
		SupportsWebSearchOptions:       preset.SupportsWebSearchOptions,
		Capabilities:                   preset.Capabilities,
	})
}

// NewEndpointWithCredentials constructs a provider.CredentialPoolEndpoint wrapping
// one isolated compat Endpoint per enabled credential in creds, honoring per-credential
// BaseURL overrides (falling back to preset.DefaultBaseURL), ProxyURL, custom Headers,
// priority/weight routing, model prefix stripping, excluded_models filters, and cooldown
// failover.
func NewEndpointWithCredentials(
	preset Preset,
	region string,
	creds []provider.CredentialConfig,
	strategy provider.CredentialSelectionStrategy,
) (*provider.CredentialPoolEndpoint, error) {
	providerName := strings.TrimSpace(preset.Name)
	if providerName == "" {
		return nil, fmt.Errorf("preset name is required")
	}

	return provider.NewCredentialPoolEndpoint(
		providerName,
		region,
		creds,
		strategy,
		func(cred provider.CredentialConfig, client, streamClient *http.Client) (provider.AiEndpoint, error) {
			baseURL := strings.TrimSpace(cred.BaseURL)
			zdr := preset.ZeroDataRetention
			if baseURL == "" {
				baseURL = preset.DefaultBaseURL
			} else if zdr && !matchesPresetZDROrigin(preset.DefaultBaseURL, baseURL) {
				zdr = false
			}

			var headers map[string]string
			if len(preset.DefaultHeaders) > 0 || len(cred.Headers) > 0 {
				headers = make(map[string]string, len(preset.DefaultHeaders)+len(cred.Headers))
				for k, v := range preset.DefaultHeaders {
					headers[k] = v
				}
				for k, v := range cred.Headers {
					headers[k] = v
				}
			}

			var apiKeys []string
			if trimmedKey := strings.TrimSpace(cred.APIKey); trimmedKey != "" {
				apiKeys = []string{trimmedKey}
			}

			return NewEndpoint(Config{
				ProviderName:                   providerName,
				Region:                         region,
				BaseURL:                        baseURL,
				APIKeys:                        apiKeys,
				Headers:                        headers,
				AuthHeader:                     preset.AuthHeader,
				AuthPrefix:                     preset.AuthPrefix,
				NoAuthPrefix:                   preset.NoAuthPrefix,
				ChatPath:                       preset.ChatPath,
				PingModel:                      preset.PingModel,
				RequiresAPIKey:                 preset.RequiresAPIKey,
				ZeroDataRetention:              zdr,
				MaxCompletionTokensAsMaxTokens: preset.MaxCompletionTokensAsMaxTokens,
				RerankTopKField:                preset.RerankTopKField,
				SupportsWebSearchOptions:       preset.SupportsWebSearchOptions,
				Capabilities:                   preset.Capabilities,
				HTTPClient:                     client,
				StreamHTTPClient:               streamClient,
			})
		},
	)
}

func matchesPresetZDROrigin(defaultBaseURL, overrideBaseURL string) bool {
	overrideParsed, overrideErr := url.Parse(overrideBaseURL)
	if overrideErr != nil || overrideParsed.User != nil {
		return false
	}

	if !strings.ContainsAny(defaultBaseURL, "{}") {
		defaultParsed, defaultErr := url.Parse(defaultBaseURL)
		if defaultErr != nil {
			return false
		}
		return provider.SameOrigin(defaultParsed, overrideParsed)
	}

	// Template preset URLs (e.g. https://{workspace}.cloud.databricks.com/serving-endpoints
	// or https://serving.app.predibase.com/{tenant_id}/...) require HTTPS on default port 443
	// and a host matching the template's static host or host suffix.
	if strings.ToLower(strings.TrimSpace(overrideParsed.Scheme)) != "https" {
		return false
	}
	if port := overrideParsed.Port(); port != "" && port != "443" {
		return false
	}
	overrideHost := strings.ToLower(strings.TrimSpace(overrideParsed.Hostname()))
	if overrideHost == "" || net.ParseIP(overrideHost) != nil {
		return false
	}

	lowerDefault := strings.ToLower(strings.TrimSpace(defaultBaseURL))
	if !strings.HasPrefix(lowerDefault, "https://") {
		return false
	}
	rest := strings.TrimPrefix(lowerDefault, "https://")
	if idx := strings.IndexAny(rest, "/?#"); idx >= 0 {
		rest = rest[:idx]
	}
	templateHost := strings.TrimSpace(rest)
	if templateHost == "" || strings.ContainsAny(templateHost, "@:") {
		return false
	}

	// Path-only placeholder preset (static host): require exact hostname match.
	if !strings.ContainsAny(templateHost, "{}") {
		return overrideHost == templateHost
	}

	// Host-placeholder preset: extract static suffix after the final '}' (e.g. ".cloud.databricks.com").
	lastBrace := strings.LastIndex(templateHost, "}")
	hostSuffix := templateHost[lastBrace+1:]
	if !strings.HasPrefix(hostSuffix, ".") || strings.Count(hostSuffix, ".") < 2 || strings.ContainsAny(hostSuffix, "{}") {
		return false
	}
	if !strings.HasSuffix(overrideHost, hostSuffix) {
		return false
	}
	prefix := strings.TrimSuffix(overrideHost, hostSuffix)
	return isValidHostPrefix(prefix)
}

func isValidHostPrefix(prefix string) bool {
	if prefix == "" || strings.HasPrefix(prefix, ".") || strings.HasSuffix(prefix, ".") || strings.Contains(prefix, "..") {
		return false
	}
	for _, r := range prefix {
		isAlpha := r >= 'a' && r <= 'z'
		isDigit := r >= '0' && r <= '9'
		if !isAlpha && !isDigit && r != '-' && r != '.' {
			return false
		}
	}
	return true
}

// Provider returns the endpoint's provider name.
func (e *Endpoint) Provider() string {
	return e.providerName
}

// Region returns the endpoint's configured region.
func (e *Endpoint) Region() string {
	return e.region
}

// BaseURL returns the normalized base URL used for upstream requests.
func (e *Endpoint) BaseURL() string {
	if e.baseURL == nil {
		return ""
	}
	return e.baseURL.String()
}

// ZeroDataRetention reports whether this endpoint has zero-data-retention guarantees enabled.
func (e *Endpoint) ZeroDataRetention() bool {
	return e.zeroDataRetention
}

// MaxCompletionTokensAsMaxTokens reports whether this endpoint rewrites outbound
// max_completion_tokens fields to legacy max_tokens when max_tokens is unset.
func (e *Endpoint) MaxCompletionTokensAsMaxTokens() bool {
	return e.maxCompletionTokensAsMaxTokens
}

// Capabilities returns the declared capabilities for this endpoint.
func (e *Endpoint) Capabilities() Capabilities {
	return e.capabilities
}

// CredentialPool returns the underlying provider.CredentialPool for diagnostics or testing.
func (e *Endpoint) CredentialPool() *provider.CredentialPool {
	if e == nil {
		return nil
	}
	return e.credPool
}

// CredentialSnapshot returns the native masked status snapshot of all credentials in this endpoint's pool.
func (e *Endpoint) CredentialSnapshot() []provider.CredentialSnapshot {
	if e == nil || e.credPool == nil {
		return nil
	}
	return e.credPool.Snapshot()
}

// KeyPoolSnapshot returns a sanitized status view of all credentials in this endpoint's pool.
func (e *Endpoint) KeyPoolSnapshot() []KeyPoolEntryStatus {
	if e == nil || e.credPool == nil {
		return []KeyPoolEntryStatus{}
	}
	snaps := e.credPool.Snapshot()
	out := make([]KeyPoolEntryStatus, len(snaps))
	for i, s := range snaps {
		var cooldownUntil time.Time
		if s.AccountCooldownEnd != nil {
			cooldownUntil = *s.AccountCooldownEnd
		}
		for _, until := range s.ModelCooldowns {
			if cooldownUntil.IsZero() || until.After(cooldownUntil) {
				cooldownUntil = until
			}
		}
		healthy := s.Enabled && !s.AccountCooledDown && len(s.ModelCooldowns) == 0
		out[i] = KeyPoolEntryStatus{
			Index:          i,
			ID:             s.ID,
			MaskedKey:      s.MaskedAPIKey,
			Healthy:        healthy,
			FailureCount:   s.FailureCount,
			CooldownUntil:  cooldownUntil,
			ModelCooldowns: s.ModelCooldowns,
		}
	}
	return out
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (e *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if e == nil {
		return
	}
	if client != nil && e.httpClient != client {
		if e.ownsHTTPClient {
			provider.CloseIdleConnectionsIfDedicated(e.httpClient)
		}
		e.httpClient = client
		e.ownsHTTPClient = false
	}
	if streamClient != nil && e.streamClient != streamClient {
		if e.ownsStreamClient {
			provider.CloseIdleConnectionsIfDedicated(e.streamClient)
		}
		e.streamClient = streamClient
		e.ownsStreamClient = false
	}
}

// Shutdown releases idle connections on HTTP clients and credential pools owned by this endpoint.
func (e *Endpoint) Shutdown() error {
	if e.ownsHTTPClient {
		provider.CloseIdleConnectionsIfDedicated(e.httpClient)
	}
	if e.ownsStreamClient {
		provider.CloseIdleConnectionsIfDedicated(e.streamClient)
	}
	if e.ownsCredPool && e.credPool != nil {
		e.credPool.CloseIdleConnections()
	}
	return nil
}

func (e *Endpoint) resolvedChatPath() string {
	if e.chatPath != "" {
		return e.chatPath
	}
	return "/chat/completions"
}

// GenerateChatCompletion executes POST /chat/completions (or configured ChatPath) with automatic credential rotation.
func (e *Endpoint) GenerateChatCompletion(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (*openai.ChatCompletionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("chat completion request is required")
	}

	reqCopy := e.prepareChatRequest(request, false)

	var response openai.ChatCompletionResponse
	if err := e.postJSON(ctx, request.Model, e.resolvedChatPath(), &reqCopy, &response); err != nil {
		return nil, err
	}
	if response.Object == "" {
		response.Object = "chat.completion"
	}
	if response.Model == "" {
		response.Model = request.Model
	}
	return &response, nil
}

// GenerateChatCompletionStream executes streaming POST /chat/completions (or configured ChatPath) over SSE.
func (e *Endpoint) GenerateChatCompletionStream(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	respCh := make(chan *openai.ChatCompletionStreamResponse, 16)
	errCh := make(chan error, 1)

	if request == nil {
		errCh <- fmt.Errorf("chat completion request is required")
		close(respCh)
		close(errCh)
		return respCh, errCh
	}

	reqCopy := e.prepareChatRequest(request, true)

	payload, err := json.Marshal(&reqCopy)
	if err != nil {
		errCh <- fmt.Errorf("failed to marshal streaming chat request: %w", err)
		close(respCh)
		close(errCh)
		return respCh, errCh
	}

	targetURL := e.endpointURL(e.resolvedChatPath(), nil)

	go func() {
		defer close(respCh)
		defer close(errCh)

		resp, err := e.doWithFailover(ctx, request.Model, true, func(reqCtx context.Context) (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
			if reqErr != nil {
				return nil, fmt.Errorf("failed to build streaming chat request: %w", reqErr)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "text/event-stream")
			return req, nil
		})
		if err != nil {
			errCh <- err
			return
		}
		defer func() { _ = resp.Body.Close() }()

		provider.StreamOpenAICompatibleSSE(ctx, resp.Body, respCh, errCh)
	}()

	return respCh, errCh
}

func (e *Endpoint) prepareChatRequest(request *openai.ChatCompletionRequest, stream bool) openai.ChatCompletionRequest {
	reqCopy := *request.StripGatewayExtensions()
	reqCopy.Thinking = nil
	reqCopy.CacheControl = nil
	if !e.supportsWebSearchOptions {
		reqCopy.WebSearchOptions = nil
	}
	reqCopy.Messages = stripNonOpenAIMessagePartExtensions(reqCopy.Messages)

	if stream {
		streamTrue := true
		reqCopy.Stream = &streamTrue
	} else if reqCopy.Stream != nil && *reqCopy.Stream {
		streamFalse := false
		reqCopy.Stream = &streamFalse
	}
	if e.maxCompletionTokensAsMaxTokens && reqCopy.MaxCompletionTokens != nil && reqCopy.MaxTokens == nil {
		v := *reqCopy.MaxCompletionTokens
		reqCopy.MaxTokens = &v
		reqCopy.MaxCompletionTokens = nil
	}
	return reqCopy
}

func stripNonOpenAIMessagePartExtensions(messages []openai.Message) []openai.Message {
	needsCopy := false
	for i := range messages {
		if messages[i].Content == nil || len(messages[i].Content.Parts) == 0 {
			continue
		}
		for j := range messages[i].Content.Parts {
			p := &messages[i].Content.Parts[j]
			if p.CacheControl != nil || p.ThoughtSignature != "" {
				needsCopy = true
				break
			}
		}
		if needsCopy {
			break
		}
	}
	if !needsCopy {
		return messages
	}
	out := make([]openai.Message, len(messages))
	for i, msg := range messages {
		out[i] = msg
		if msg.Content == nil || len(msg.Content.Parts) == 0 {
			continue
		}
		contentCopy := *msg.Content
		partsCopy := make([]openai.Part, len(msg.Content.Parts))
		for j, part := range msg.Content.Parts {
			part.CacheControl = nil
			part.ThoughtSignature = ""
			partsCopy[j] = part
		}
		contentCopy.Parts = partsCopy
		out[i].Content = &contentCopy
	}
	return out
}

// GenerateEmbedding executes POST /embeddings.
func (e *Endpoint) GenerateEmbedding(
	ctx context.Context,
	request *openai.EmbeddingRequest,
) (*openai.EmbeddingResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("embedding request is required")
	}

	var response openai.EmbeddingResponse
	if err := e.postJSON(ctx, request.Model, "/embeddings", request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// Rerank executes POST /rerank and normalizes both "results" and "data" response envelopes.
func (e *Endpoint) Rerank(
	ctx context.Context,
	request *openai.RerankRequest,
) (*openai.RerankResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("rerank request is required")
	}

	docs := make([]string, len(request.Documents))
	for i, doc := range request.Documents {
		docs[i] = doc.Text
	}

	wireReq := struct {
		Model           string   `json:"model"`
		Query           string   `json:"query"`
		Documents       []string `json:"documents"`
		TopN            *int32   `json:"top_n,omitempty"`
		TopK            *int32   `json:"top_k,omitempty"`
		ReturnDocuments *bool    `json:"return_documents,omitempty"`
		MaxChunksPerDoc *int32   `json:"max_chunks_per_doc,omitempty"`
	}{
		Model:           request.Model,
		Query:           request.Query,
		Documents:       docs,
		ReturnDocuments: request.ReturnDocuments,
		MaxChunksPerDoc: request.MaxChunksPerDoc,
	}
	if e.rerankTopKField {
		wireReq.TopK = request.TopN
	} else {
		wireReq.TopN = request.TopN
	}

	var wireResp struct {
		ID      string                `json:"id,omitempty"`
		Object  string                `json:"object,omitempty"`
		Model   string                `json:"model,omitempty"`
		Results []openai.RerankResult `json:"results"`
		Data    []openai.RerankResult `json:"data"`
		Usage   *openai.Usage         `json:"usage,omitempty"`
	}
	if err := e.postJSON(ctx, request.Model, "/rerank", wireReq, &wireResp); err != nil {
		return nil, err
	}

	results := wireResp.Results
	if len(results) == 0 && len(wireResp.Data) > 0 {
		results = wireResp.Data
	}

	model := wireResp.Model
	if model == "" {
		model = request.Model
	}

	return &openai.RerankResponse{
		ID:      wireResp.ID,
		Object:  wireResp.Object,
		Model:   model,
		Results: results,
		Usage:   wireResp.Usage,
	}, nil
}

// GenerateCompletion executes legacy POST /completions.
func (e *Endpoint) GenerateCompletion(
	ctx context.Context,
	request *openai.LegacyCompletionRequest,
) (*openai.LegacyCompletionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("completion request is required")
	}

	reqCopy := *request
	if reqCopy.Stream != nil && *reqCopy.Stream {
		streamFalse := false
		reqCopy.Stream = &streamFalse
	}

	var response openai.LegacyCompletionResponse
	if err := e.postJSON(ctx, request.Model, "/completions", &reqCopy, &response); err != nil {
		return nil, err
	}
	if response.Object == "" {
		response.Object = "text_completion"
	}
	if response.Model == "" {
		response.Model = request.Model
	}
	return &response, nil
}

// GenerateImage executes POST /images/generations.
func (e *Endpoint) GenerateImage(
	ctx context.Context,
	request *openai.ImageGenerationRequest,
) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("image generation request is required")
	}

	var model string
	if request.Model != nil {
		model = *request.Model
	}
	var response openai.ImageGenerationResponse
	if err := e.postJSON(ctx, model, "/images/generations", request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// TranscribeAudio executes multipart POST /audio/transcriptions using real audio bytes.
func (e *Endpoint) TranscribeAudio(
	ctx context.Context,
	request *openai.AudioTranscriptionRequest,
) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio transcription request is required")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, fmt.Errorf("audio transcription model is required")
	}

	bodyBytes, contentType, err := buildAudioMultipartBody(
		request.Filename,
		request.File,
		request.ContentType,
		request.AudioData,
		request.Model,
		request.Language,
		request.Prompt,
		request.ResponseFormat,
		request.Temperature,
	)
	if err != nil {
		return nil, err
	}

	raw, respContentType, err := e.postRaw(ctx, request.Model, "/audio/transcriptions", contentType, bodyBytes)
	if err != nil {
		return nil, err
	}

	text, err := decodeAudioTextResponse(raw, respContentType, request.ResponseFormat)
	if err != nil {
		return nil, err
	}
	return &openai.AudioTranscriptionResponse{Text: text}, nil
}

// TranslateAudio executes multipart POST /audio/translations using real audio bytes.
func (e *Endpoint) TranslateAudio(
	ctx context.Context,
	request *openai.AudioTranslationRequest,
) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("audio translation request is required")
	}
	if strings.TrimSpace(request.Model) == "" {
		return nil, fmt.Errorf("audio translation model is required")
	}

	bodyBytes, contentType, err := buildAudioMultipartBody(
		request.Filename,
		request.File,
		request.ContentType,
		request.AudioData,
		request.Model,
		nil,
		request.Prompt,
		request.ResponseFormat,
		request.Temperature,
	)
	if err != nil {
		return nil, err
	}

	raw, respContentType, err := e.postRaw(ctx, request.Model, "/audio/translations", contentType, bodyBytes)
	if err != nil {
		return nil, err
	}

	text, err := decodeAudioTextResponse(raw, respContentType, request.ResponseFormat)
	if err != nil {
		return nil, err
	}
	return &openai.AudioTranslationResponse{Text: text}, nil
}

// GenerateSpeech executes POST /audio/speech and returns bounded raw audio bytes.
func (e *Endpoint) GenerateSpeech(
	ctx context.Context,
	request *openai.TextToSpeechRequest,
) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("text-to-speech request is required")
	}

	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal speech request: %w", err)
	}

	data, _, err := e.postRaw(ctx, request.Model, "/audio/speech", "application/json", payload)
	if err != nil {
		return nil, err
	}
	return &openai.TextToSpeechResponse{Data: data}, nil
}

// ModerateContent executes POST /moderations.
func (e *Endpoint) ModerateContent(
	ctx context.Context,
	request *openai.ModerationRequest,
) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("moderation request is required")
	}

	var model string
	if request.Model != nil {
		model = *request.Model
	}
	var response openai.ModerationResponse
	if err := e.postJSON(ctx, model, "/moderations", request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// CreateFineTuningJob executes POST /fine_tuning/jobs.
func (e *Endpoint) CreateFineTuningJob(
	ctx context.Context,
	request *openai.FineTuningJobRequest,
) (*openai.FineTuningJob, error) {
	if request == nil {
		return nil, fmt.Errorf("fine-tuning job request is required")
	}

	var response openai.FineTuningJob
	if err := e.postJSON(ctx, request.Model, "/fine_tuning/jobs", request, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// GetFineTuningJob executes GET /fine_tuning/jobs/{jobID}.
func (e *Endpoint) GetFineTuningJob(
	ctx context.Context,
	jobID string,
) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "jobID"); err != nil {
		return nil, err
	}

	var response openai.FineTuningJob
	if err := e.getJSON(ctx, "", "/fine_tuning/jobs/"+url.PathEscape(jobID), nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// ListFineTuningJobs executes GET /fine_tuning/jobs with optional pagination parameters.
func (e *Endpoint) ListFineTuningJobs(
	ctx context.Context,
	after *string,
	limit *int32,
) (*openai.FineTuningJobList, error) {
	query := url.Values{}
	if after != nil && strings.TrimSpace(*after) != "" {
		query.Set("after", *after)
	}
	if limit != nil && *limit > 0 {
		query.Set("limit", strconv.FormatInt(int64(*limit), 10))
	}

	var response openai.FineTuningJobList
	if err := e.getJSON(ctx, "", "/fine_tuning/jobs", query, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// CancelFineTuningJob executes POST /fine_tuning/jobs/{jobID}/cancel.
func (e *Endpoint) CancelFineTuningJob(
	ctx context.Context,
	jobID string,
) (*openai.FineTuningJob, error) {
	if err := provider.ValidatePathSegmentID(jobID, "jobID"); err != nil {
		return nil, err
	}

	var response openai.FineTuningJob
	if err := e.postJSON(ctx, "", "/fine_tuning/jobs/"+url.PathEscape(jobID)+"/cancel", nil, &response); err != nil {
		return nil, err
	}
	return &response, nil
}

// Ping checks upstream connectivity and returns the round-trip latency.
// Local keyless providers and embed/rerank-only providers are probed via GET /models;
// chat-capable remote providers are probed with a minimal 1-token chat completion.
func (e *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()

	var (
		buildReq  func(context.Context) (*http.Request, error)
		pingModel string
	)
	if e.usesModelsPing() {
		targetURL := e.endpointURL("/models", nil)
		buildReq = func(reqCtx context.Context) (*http.Request, error) {
			req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
			if err != nil {
				return nil, fmt.Errorf("failed to build models ping request: %w", err)
			}
			return req, nil
		}
	} else {
		pingModel = e.pingModel
		pingText := "ping"
		maxTokens := int32(1)
		pingReq := e.prepareChatRequest(&openai.ChatCompletionRequest{
			Model: e.pingModel,
			Messages: []openai.Message{
				{
					Role: "user",
					Content: &openai.MessageContent{
						String: &pingText,
					},
				},
			},
			MaxCompletionTokens: &maxTokens,
		}, false)
		payload, err := json.Marshal(&pingReq)
		if err != nil {
			return 0, fmt.Errorf("failed to marshal ping request: %w", err)
		}
		targetURL := e.endpointURL(e.resolvedChatPath(), nil)
		buildReq = func(reqCtx context.Context) (*http.Request, error) {
			req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
			if reqErr != nil {
				return nil, fmt.Errorf("failed to build chat ping request: %w", reqErr)
			}
			req.Header.Set("Content-Type", "application/json")
			return req, nil
		}
	}

	resp, err := e.doWithFailover(ctx, pingModel, false, buildReq)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	provider.DrainAndClose(resp.Body)
	return time.Since(start), nil
}

func (e *Endpoint) usesModelsPing() bool {
	if !e.requiresAPIKey || e.pingModel == "" || strings.EqualFold(e.pingModel, "default") {
		return true
	}
	if e.hasExplicitCapabilities && !e.capabilities.Chat {
		return true
	}
	return false
}

func (e *Endpoint) getJSON(ctx context.Context, model string, relPath string, query url.Values, dst any) error {
	targetURL := e.endpointURL(relPath, query)
	resp, err := e.doWithFailover(ctx, model, false, func(reqCtx context.Context) (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodGet, targetURL, nil)
		if reqErr != nil {
			return nil, fmt.Errorf("failed to build GET request: %w", reqErr)
		}
		return req, nil
	})
	if err != nil {
		return err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
	}()

	data, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return fmt.Errorf("failed to read upstream response: %w", err)
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("failed to decode upstream response: %w", err)
	}
	return nil
}

func (e *Endpoint) postJSON(ctx context.Context, model string, relPath string, body any, dst any) error {
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return fmt.Errorf("failed to marshal request payload: %w", err)
		}
	}

	data, _, err := e.postRaw(ctx, model, relPath, "application/json", payload)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("failed to decode upstream response: %w", err)
	}
	return nil
}

func (e *Endpoint) postRaw(
	ctx context.Context,
	model string,
	relPath string,
	contentType string,
	payload []byte,
) ([]byte, string, error) {
	targetURL := e.endpointURL(relPath, nil)
	resp, err := e.doWithFailover(ctx, model, false, func(reqCtx context.Context) (*http.Request, error) {
		var reader io.Reader
		if len(payload) > 0 {
			reader = bytes.NewReader(payload)
		}
		req, reqErr := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, reader)
		if reqErr != nil {
			return nil, fmt.Errorf("failed to build POST request: %w", reqErr)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		return req, nil
	})
	if err != nil {
		return nil, "", err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
	}()

	data, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, "", fmt.Errorf("failed to read upstream response: %w", err)
	}
	return data, resp.Header.Get("Content-Type"), nil
}

func (e *Endpoint) earliestCooldownRemaining(model string) time.Duration {
	if e.credPool == nil {
		return 0
	}
	var earliest time.Duration
	for _, snap := range e.credPool.Snapshot() {
		if !snap.Enabled {
			continue
		}
		avail, rem := e.credPool.IsCredentialAvailable(snap.ID, model)
		if avail || rem <= 0 {
			continue
		}
		if earliest == 0 || rem < earliest {
			earliest = rem
		}
	}
	if earliest <= 0 {
		return time.Millisecond
	}
	return earliest
}

func (e *Endpoint) resolveHTTPClient(entry *provider.CredentialEntry, streaming bool) *http.Client {
	if streaming {
		if e.ownsStreamClient && entry != nil && entry.StreamHTTPClient != nil {
			return entry.StreamHTTPClient
		}
		return e.streamClient
	}
	if e.ownsHTTPClient && entry != nil && entry.HTTPClient != nil {
		return entry.HTTPClient
	}
	return e.httpClient
}

// doWithFailover executes an HTTP request using credentials from provider.CredentialPool.
// When multiple credentials exist and upstream responds with 429, only (credential, model)
// enters cooldown so other models remain unaffected; 401/403 places the full credential
// into account-level cooldown. Failing requests transparently rotate to the next eligible
// credential (up to min(enabledCreds, 3) attempts).
func (e *Endpoint) doWithFailover(
	ctx context.Context,
	model string,
	streaming bool,
	buildReq func(context.Context) (*http.Request, error),
) (*http.Response, error) {
	poolLen := enabledCredentialCount(e.credPool)
	maxAttempts := 1
	if poolLen > 1 {
		maxAttempts = min(poolLen, maxFailoverAttempts)
	}

	var (
		tried   map[string]struct{}
		lastErr error
	)
	if maxAttempts > 1 {
		tried = make(map[string]struct{}, maxAttempts)
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var (
			entry  *provider.CredentialEntry
			credID string
			apiKey string
			hasKey bool
		)
		if e.credPool != nil {
			sel, selErr := e.credPool.Select(model)
			switch {
			case selErr == nil:
				entry = sel
				credID = sel.Config.ID
				apiKey = sel.Config.APIKey
				hasKey = strings.TrimSpace(apiKey) != ""
			case errors.Is(selErr, provider.ErrAllCredentialsCooledDown):
				if lastErr != nil {
					return nil, lastErr
				}
				return nil, &provider.HTTPStatusError{
					StatusCode: http.StatusTooManyRequests,
					Code:       "key_pool_exhausted",
					Message:    "all provider credentials are currently cooling down",
					RetryAfter: e.earliestCooldownRemaining(model),
				}
			case errors.Is(selErr, provider.ErrNoAvailableCredential):
				if e.requiresAPIKey {
					return nil, fmt.Errorf("provider %q has no available credentials", e.providerName)
				}
			default:
				return nil, selErr
			}
		} else if e.requiresAPIKey {
			return nil, fmt.Errorf("provider %q has no available credentials", e.providerName)
		}

		if hasKey && tried != nil {
			if _, seen := tried[credID]; seen {
				break
			}
			tried[credID] = struct{}{}
		}

		req, err := buildReq(ctx)
		if err != nil {
			return nil, err
		}
		e.applyHeaders(req, apiKey, hasKey)

		client := e.resolveHTTPClient(entry, streaming)
		// #nosec G704 -- Base URL is validated at endpoint construction (http/https + non-empty host)
		// and every dynamic path segment is checked with provider.ValidatePathSegmentID.
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}

		if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
			if hasKey {
				e.credPool.RecordSuccess(credID, model)
			}
			return resp, nil
		}

		statusErr := provider.CheckHTTPStatus(resp)
		retryAfterHeader := resp.Header.Get("Retry-After")
		statusCode := resp.StatusCode
		provider.DrainAndClose(resp.Body)

		if hasKey {
			switch statusCode {
			case http.StatusTooManyRequests:
				retryAfter := parseRetryAfter(retryAfterHeader, time.Now())
				e.credPool.RecordModelCooldown(credID, model, retryAfter, "rate_limited")
				lastErr = statusErr
				if attempt+1 < maxAttempts {
					continue
				}
				return nil, statusErr
			case http.StatusUnauthorized, http.StatusForbidden:
				e.credPool.RecordAccountCooldown(credID, defaultAuthFailureCooldown, "auth_failure")
				lastErr = statusErr
				if attempt+1 < maxAttempts {
					continue
				}
				return nil, statusErr
			}
		}

		return nil, statusErr
	}

	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("request failed with no available credentials")
}

func (e *Endpoint) applyHeaders(req *http.Request, apiKey string, hasKey bool) {
	for k, v := range e.headers {
		req.Header.Set(k, v)
	}
	if hasKey {
		headerName := e.authHeader
		if headerName == "" {
			headerName = "Authorization"
		}
		if e.noAuthPrefix {
			req.Header.Set(headerName, apiKey)
		} else {
			prefix := e.authPrefix
			if prefix == "" {
				prefix = "Bearer "
			}
			req.Header.Set(headerName, prefix+apiKey)
		}
	}
}

func (e *Endpoint) endpointURL(relPath string, extraQuery url.Values) string {
	u := *e.baseURL

	if !strings.HasPrefix(relPath, "/") {
		relPath = "/" + relPath
	}
	if strings.HasSuffix(u.Path, "/v1") && strings.HasPrefix(relPath, "/v1/") {
		relPath = strings.TrimPrefix(relPath, "/v1")
	}
	u.Path = strings.TrimRight(u.Path, "/") + relPath
	u.RawPath = ""

	if len(extraQuery) > 0 {
		q := u.Query()
		for k, vals := range extraQuery {
			for _, v := range vals {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}

	return u.String()
}

func normalizeBaseURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("base URL is required")
	}
	if strings.ContainsAny(trimmed, "{}") {
		return nil, fmt.Errorf("base URL contains unexpanded placeholder")
	}

	parsed, err := url.Parse(trimmed)
	if err != nil {
		return nil, fmt.Errorf("malformed URL: %w", err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported URL scheme %q (expected http or https)", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("URL host is required")
	}

	cleanPath := strings.TrimRight(parsed.Path, "/")
	for strings.Contains(cleanPath, "/v1/v1") {
		cleanPath = strings.ReplaceAll(cleanPath, "/v1/v1", "/v1")
	}

	parsed.Scheme = scheme
	parsed.Path = cleanPath
	parsed.RawPath = ""
	parsed.Fragment = ""
	return parsed, nil
}

func parseRetryAfter(header string, now time.Time) time.Duration {
	d := provider.ParseRetryAfter(header, now)
	if d > maxParsedRetryAfter {
		return maxParsedRetryAfter
	}
	return d
}

func buildAudioMultipartBody(
	filename string,
	fallbackFile string,
	audioContentType string,
	audioData []byte,
	model string,
	language *string,
	prompt *string,
	responseFormat *string,
	temperature *float32,
) ([]byte, string, error) {
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	if err := provider.WriteAudioFormFile(writer, "file", filename, fallbackFile, audioContentType, audioData); err != nil {
		return nil, "", err
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, "", fmt.Errorf("failed to write model field: %w", err)
	}
	if language != nil && strings.TrimSpace(*language) != "" {
		if err := writer.WriteField("language", *language); err != nil {
			return nil, "", fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if prompt != nil && strings.TrimSpace(*prompt) != "" {
		if err := writer.WriteField("prompt", *prompt); err != nil {
			return nil, "", fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if responseFormat != nil && strings.TrimSpace(*responseFormat) != "" {
		if err := writer.WriteField("response_format", *responseFormat); err != nil {
			return nil, "", fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if temperature != nil {
		if err := writer.WriteField("temperature", strconv.FormatFloat(float64(*temperature), 'f', -1, 32)); err != nil {
			return nil, "", fmt.Errorf("failed to write temperature field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, "", fmt.Errorf("failed to finalize audio multipart body: %w", err)
	}
	return buf.Bytes(), writer.FormDataContentType(), nil
}

func decodeAudioTextResponse(raw []byte, respContentType string, requestedFormat *string) (string, error) {
	if isPlainTextAudioFormat(respContentType, requestedFormat) {
		return string(raw), nil
	}

	var parsed struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("failed to decode audio response: %w", err)
	}
	return parsed.Text, nil
}

func isPlainTextAudioFormat(respContentType string, requestedFormat *string) bool {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(respContentType)), "text/") {
		return true
	}
	if requestedFormat != nil {
		switch strings.ToLower(strings.TrimSpace(*requestedFormat)) {
		case "text", "srt", "vtt":
			return true
		}
	}
	return false
}
