package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/provider"
)

const REGION = "openai"

const (
	BatchJobStatusPending   BatchJobStatus = "pending"
	BatchJobStatusCompleted BatchJobStatus = "completed"
	BatchJobStatusFailed    BatchJobStatus = "failed"
	BatchJobStatusCancelled BatchJobStatus = "cancelled"
	BatchJobStatusExpired   BatchJobStatus = "expired"
)

const (
	ChatCompletionMethod BatchJobMethod = "POST"

	defaultBatchFlushInterval = 10 * time.Second
	defaultBatchPollInterval  = 10 * time.Second
	maxBatchPollInterval      = 24 * time.Hour
)

var (
	_ provider.AiEndpoint                   = (*Endpoint)(nil)
	_ provider.BatchEndpoint                = (*Endpoint)(nil)
	_ provider.TextCompletionEndpoint       = (*Endpoint)(nil)
	_ provider.TextCompletionStreamEndpoint = (*Endpoint)(nil)
	_ provider.ImageEditEndpoint            = (*Endpoint)(nil)
	_ provider.FileStagingEndpoint          = (*Endpoint)(nil)
	_ provider.FineTuningExtendedEndpoint   = (*Endpoint)(nil)
	_ provider.ModelDeleteEndpoint          = (*Endpoint)(nil)
	_ provider.ResponsesEndpoint            = (*Endpoint)(nil)
	_ provider.RealtimeRESTEndpoint         = (*Endpoint)(nil)
	_ provider.HTTPClientConfigurable       = (*Endpoint)(nil)
	_ provider.RawOpenAIStreamEndpoint      = (*Endpoint)(nil)
)

type (
	BatchJobStatus string
	BatchJobMethod string
)

type BatchJob struct {
	Id           string                         `json:"custom_id"`
	Method       BatchJobMethod                 `json:"method"`
	Url          string                         `json:"url"`
	Body         *openai.ChatCompletionRequest  `json:"body"`
	Status       BatchJobStatus                 `json:"-"`
	Result       *openai.ChatCompletionResponse `json:"-"`
	Error        error                          `json:"-"`
	Waiters      []chan struct{}                `json:"-"`
	BatchId      string                         `json:"-"`
	InputFileId  string                         `json:"-"`
	OutputFileId string                         `json:"-"`
}

// EndpointOptions configures optional scoping headers for an OpenAI endpoint.
type EndpointOptions struct {
	Organization string
	Project      string
}

// staticOpenAIHeaders holds immutable pre-canonicalized http.Header maps shared
// read-only across concurrent requests (RoundTripper implementations must never
// mutate req.Header in place; DoHTTPRequest clones req.Header if client.Jar != nil).
type staticOpenAIHeaders struct {
	jsonHeaders http.Header
	sseHeaders  http.Header
	bareHeaders http.Header
}

func buildStaticOpenAIHeaders(authSlice, orgSlice, projSlice []string) *staticOpenAIHeaders {
	build := func(hasJSON, acceptSSE bool) http.Header {
		h := make(http.Header, 5)
		if hasJSON {
			h["Content-Type"] = provider.HeaderContentTypeJSON
		}
		if acceptSSE {
			h["Accept"] = provider.HeaderAcceptSSE
		}
		if len(authSlice) > 0 {
			h["Authorization"] = authSlice
		}
		if len(orgSlice) > 0 {
			h[canonicalOpenAIOrgHeader] = orgSlice
		}
		if len(projSlice) > 0 {
			h[canonicalOpenAIProjHeader] = projSlice
		}
		return h
	}
	return &staticOpenAIHeaders{
		jsonHeaders: build(true, false),
		sseHeaders:  build(true, true),
		bareHeaders: build(false, false),
	}
}

type Endpoint struct {
	apiKey                   string
	authHeaderValue          string
	authHeaderSlice          []string
	baseUrl                  *url.URL
	cachedBaseURL            *url.URL
	chatCompletionsURL       string
	completionsURL           string
	embeddingsURL            string
	chatCompletionsParsedURL *url.URL
	completionsParsedURL     *url.URL
	embeddingsParsedURL      *url.URL
	client                   *http.Client
	streamClient             *http.Client
	providerName             string
	region                   string
	headerMu                 sync.RWMutex
	hasScopingHeaders        atomic.Bool
	organization             string
	project                  string
	orgHeaderSlice           []string
	projHeaderSlice          []string
	staticHeaders            atomic.Pointer[staticOpenAIHeaders]

	batchJobs          map[string]*BatchJob
	batchJobMutex      sync.RWMutex
	batchChan          chan *BatchJob
	batchStartOnce     sync.Once
	batchStopped       bool
	stopOnce           sync.Once
	stopBatchSignal    chan struct{}
	batchWG            sync.WaitGroup
	batchCtx           context.Context
	batchCancel        context.CancelFunc
	batchFlushInterval time.Duration
	batchPollInterval  time.Duration
}

func NewEndpoint(providerName string, region string, baseUrl string, apiKey string) (*Endpoint, error) {
	return NewEndpointWithOptions(providerName, region, baseUrl, apiKey, EndpointOptions{})
}

// NewEndpointWithOptions creates an OpenAI endpoint configured with optional
// organization and project scoping headers.
func NewEndpointWithOptions(providerName string, region string, baseUrl string, apiKey string, opts EndpointOptions) (*Endpoint, error) {
	parsedBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, fmt.Errorf("invalid endpoint: %w", err)
	}

	if parsedBaseUrl.Scheme != "http" && parsedBaseUrl.Scheme != "https" {
		return nil, fmt.Errorf("invalid endpoint: URL must use http or https scheme, got: %s", baseUrl)
	}

	org := sanitizeHeaderValue(opts.Organization)
	proj := sanitizeHeaderValue(opts.Project)
	baseStr := strings.TrimRight(parsedBaseUrl.String(), "/")
	chatURL, _ := url.JoinPath(baseStr, "chat", "completions")
	compURL, _ := url.JoinPath(baseStr, "completions")
	embedURL, _ := url.JoinPath(baseStr, "embeddings")
	chatParsed, _ := url.Parse(chatURL)
	compParsed, _ := url.Parse(compURL)
	embedParsed, _ := url.Parse(embedURL)
	authVal := ""
	var authSlice []string
	if apiKey != "" {
		authVal = "Bearer " + apiKey
		authSlice = []string{authVal}
	}
	var orgSlice, projSlice []string
	if org != "" {
		orgSlice = []string{org}
	}
	if proj != "" {
		projSlice = []string{proj}
	}

	batchCtx, batchCancel := context.WithCancel(context.Background())
	endpoint := &Endpoint{
		providerName:             providerName,
		region:                   region,
		apiKey:                   apiKey,
		authHeaderValue:          authVal,
		authHeaderSlice:          authSlice,
		baseUrl:                  parsedBaseUrl,
		cachedBaseURL:            parsedBaseUrl,
		chatCompletionsURL:       chatURL,
		completionsURL:           compURL,
		embeddingsURL:            embedURL,
		chatCompletionsParsedURL: chatParsed,
		completionsParsedURL:     compParsed,
		embeddingsParsedURL:      embedParsed,
		client:                   provider.NewHTTPClient(),
		streamClient:             provider.NewStreamHTTPClient(),
		organization:             org,
		project:                  proj,
		orgHeaderSlice:           orgSlice,
		projHeaderSlice:          projSlice,
		batchJobs:                make(map[string]*BatchJob),
		batchChan:                make(chan *BatchJob, 16),
		stopBatchSignal:          make(chan struct{}),
		batchCtx:                 batchCtx,
		batchCancel:              batchCancel,
		batchFlushInterval:       defaultBatchFlushInterval,
		batchPollInterval:        defaultBatchPollInterval,
	}
	if org != "" || proj != "" {
		endpoint.hasScopingHeaders.Store(true)
	}
	endpoint.staticHeaders.Store(buildStaticOpenAIHeaders(authSlice, orgSlice, projSlice))

	return endpoint, nil
}

// SetOrganization configures the OpenAI-Organization header sent on upstream requests.
func (p *Endpoint) SetOrganization(org string) {
	cleaned := sanitizeHeaderValue(org)
	var slice []string
	if cleaned != "" {
		slice = []string{cleaned}
	}
	p.headerMu.Lock()
	p.organization = cleaned
	p.orgHeaderSlice = slice
	p.hasScopingHeaders.Store(p.organization != "" || p.project != "")
	p.staticHeaders.Store(buildStaticOpenAIHeaders(p.authHeaderSlice, p.orgHeaderSlice, p.projHeaderSlice))
	p.headerMu.Unlock()
}

// SetProject configures the OpenAI-Project header sent on upstream requests.
func (p *Endpoint) SetProject(project string) {
	cleaned := sanitizeHeaderValue(project)
	var slice []string
	if cleaned != "" {
		slice = []string{cleaned}
	}
	p.headerMu.Lock()
	p.project = cleaned
	p.projHeaderSlice = slice
	p.hasScopingHeaders.Store(p.organization != "" || p.project != "")
	p.staticHeaders.Store(buildStaticOpenAIHeaders(p.authHeaderSlice, p.orgHeaderSlice, p.projHeaderSlice))
	p.headerMu.Unlock()
}

// SetHTTPClients replaces the endpoint's standard and/or streaming HTTP clients.
// Nil arguments are ignored so callers can replace either or both clients safely.
func (p *Endpoint) SetHTTPClients(client, streamClient *http.Client) {
	if p == nil {
		return
	}
	if client != nil && p.client != client {
		provider.CloseIdleConnectionsIfDedicated(p.client)
		p.client = client
	}
	if streamClient != nil && p.streamClient != streamClient {
		provider.CloseIdleConnectionsIfDedicated(p.streamClient)
		p.streamClient = streamClient
	}
}

var (
	headerValueSanitizer       = strings.NewReplacer("\r", "", "\n", "")
	multipartFilenameSanitizer = strings.NewReplacer(`\`, "_", `"`, "_", "\r", "", "\n", "")
	canonicalOpenAIOrgHeader   = http.CanonicalHeaderKey("OpenAI-Organization")
	canonicalOpenAIProjHeader  = http.CanonicalHeaderKey("OpenAI-Project")
	legacySSEPrefixSpace       = []byte("data: ")
	legacySSEPrefixBare        = []byte("data:")
	legacySSEDoneMarker        = []byte("[DONE]")
	legacySSENullLiteral       = []byte("null")
	legacySSEErrorNeedle       = []byte(`"error"`)
)

func sanitizeHeaderValue(v string) string {
	if !strings.ContainsAny(v, "\r\n") {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(headerValueSanitizer.Replace(v))
}

func (p *Endpoint) endpointURL(elem ...string) (string, error) {
	if p.baseUrl == p.cachedBaseURL && p.cachedBaseURL != nil {
		switch len(elem) {
		case 1:
			switch elem[0] {
			case "completions":
				if p.completionsURL != "" {
					return p.completionsURL, nil
				}
			case "embeddings":
				if p.embeddingsURL != "" {
					return p.embeddingsURL, nil
				}
			}
		case 2:
			if elem[0] == "chat" && elem[1] == "completions" && p.chatCompletionsURL != "" {
				return p.chatCompletionsURL, nil
			}
		}
	}
	base := strings.TrimRight(p.baseUrl.String(), "/")
	return url.JoinPath(base, elem...)
}

func (p *Endpoint) endpointParsedURL(elem ...string) (*url.URL, error) {
	if p.baseUrl == p.cachedBaseURL && p.cachedBaseURL != nil {
		switch len(elem) {
		case 1:
			switch elem[0] {
			case "completions":
				if p.completionsParsedURL != nil {
					return p.completionsParsedURL, nil
				}
			case "embeddings":
				if p.embeddingsParsedURL != nil {
					return p.embeddingsParsedURL, nil
				}
			}
		case 2:
			if elem[0] == "chat" && elem[1] == "completions" && p.chatCompletionsParsedURL != nil {
				return p.chatCompletionsParsedURL, nil
			}
		}
	}
	raw, err := p.endpointURL(elem...)
	if err != nil {
		return nil, err
	}
	return url.Parse(raw)
}

func (p *Endpoint) buildRequestHeaders(hasJSONBody, acceptSSE bool) http.Header {
	if sh := p.staticHeaders.Load(); sh != nil {
		if hasJSONBody && acceptSSE {
			return sh.sseHeaders
		}
		if hasJSONBody {
			return sh.jsonHeaders
		}
		if !acceptSSE {
			return sh.bareHeaders
		}
	}
	headers := make(http.Header, 4)
	if hasJSONBody {
		headers["Content-Type"] = provider.HeaderContentTypeJSON
	}
	if acceptSSE {
		headers["Accept"] = provider.HeaderAcceptSSE
	}
	if len(p.authHeaderSlice) > 0 {
		headers["Authorization"] = p.authHeaderSlice
	} else if p.authHeaderValue != "" {
		headers["Authorization"] = []string{p.authHeaderValue}
	} else if p.apiKey != "" {
		headers["Authorization"] = []string{"Bearer " + p.apiKey}
	}
	if !p.hasScopingHeaders.Load() {
		return headers
	}
	p.headerMu.RLock()
	orgSlice := p.orgHeaderSlice
	projSlice := p.projHeaderSlice
	p.headerMu.RUnlock()
	if len(orgSlice) > 0 {
		headers[canonicalOpenAIOrgHeader] = orgSlice
	}
	if len(projSlice) > 0 {
		headers[canonicalOpenAIProjHeader] = projSlice
	}
	return headers
}

func (p *Endpoint) setAuthHeader(req *http.Request) {
	if len(p.authHeaderSlice) > 0 {
		req.Header["Authorization"] = p.authHeaderSlice
	} else if p.authHeaderValue != "" {
		req.Header.Set("Authorization", p.authHeaderValue)
	} else if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	if !p.hasScopingHeaders.Load() {
		return
	}
	p.headerMu.RLock()
	orgSlice := p.orgHeaderSlice
	projSlice := p.projHeaderSlice
	p.headerMu.RUnlock()
	if len(orgSlice) > 0 {
		req.Header[canonicalOpenAIOrgHeader] = orgSlice
	}
	if len(projSlice) > 0 {
		req.Header[canonicalOpenAIProjHeader] = projSlice
	}
}

func (p *Endpoint) doJSONRequest(ctx context.Context, method string, endpointPath string, payload any, out any) error {
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	return p.doJSONRequestURL(ctx, method, parsedURL, payload, out)
}

func (p *Endpoint) doJSONRequestURL(ctx context.Context, method string, parsedURL *url.URL, payload any, out any) error {
	var (
		jb   *provider.JSONBuffer
		body []byte
	)
	if payload != nil {
		jb = provider.AcquireJSONBuffer()
		var err error
		body, err = jb.Encode(payload)
		if err != nil {
			jb.Release()
			return fmt.Errorf("failed to marshal request: %w", err)
		}
	}

	headers := p.buildRequestHeaders(payload != nil, false)
	httpRequest, err := provider.NewDirectHTTPRequestWithURL(ctx, method, parsedURL, body, headers)
	if err != nil {
		jb.Release()
		return fmt.Errorf("failed to create request: %w", err)
	}

	httpResponse, err := provider.DoHTTPRequest(p.client, httpRequest, body)
	jb.Release()
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return err
	}

	if out == nil {
		return nil
	}

	return provider.DecodeBoundedJSON(httpResponse.Body, provider.MaxResponseBodyBytes, out)
}

var (
	maxCompletionTokensModelPrefixes = []string{"o1", "o3", "o4", "gpt-5", "gpt-6"}
	openaiBoolTrue                   = true
	outboundChatReqPool              = sync.Pool{
		New: func() any {
			return new(openai.ChatCompletionRequest)
		},
	}
)

func acquireOutboundChatReq(src *openai.ChatCompletionRequest) *openai.ChatCompletionRequest {
	dst, ok := outboundChatReqPool.Get().(*openai.ChatCompletionRequest)
	if !ok || dst == nil {
		dst = new(openai.ChatCompletionRequest)
	}
	*dst = *src
	return dst
}

func releaseOutboundChatReq(req *openai.ChatCompletionRequest) {
	if req == nil {
		return
	}
	*req = openai.ChatCompletionRequest{}
	outboundChatReqPool.Put(req)
}

// requiresMaxCompletionTokens reports whether model belongs to OpenAI's newer
// reasoning/frontier families that reject legacy max_tokens in favor of max_completion_tokens.
func requiresMaxCompletionTokens(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	for strings.HasPrefix(m, "openai/") {
		m = strings.TrimPrefix(m, "openai/")
	}
	m = strings.TrimSuffix(m, "@batch")
	for _, prefix := range maxCompletionTokensModelPrefixes {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// prepareOutboundChatRequest strips non-OpenAI extension fields and auto-remaps
// legacy max_tokens to max_completion_tokens for newer OpenAI reasoning/frontier
// models when max_completion_tokens is unset, copying on write so openaiRequest
// is never mutated.
func prepareOutboundChatRequest(openaiRequest *openai.ChatCompletionRequest) *openai.ChatCompletionRequest {
	sanitized := openaiRequest.StripOpenAIIncompatibleFields()
	if sanitized != nil && sanitized.MaxTokens != nil && sanitized.MaxCompletionTokens == nil && requiresMaxCompletionTokens(sanitized.Model) {
		if sanitized == openaiRequest {
			cp := *sanitized
			sanitized = &cp
		}
		sanitized.MaxCompletionTokens = sanitized.MaxTokens
		sanitized.MaxTokens = nil
	}
	return sanitized
}

func prepareOutboundChatRequestPooled(openaiRequest *openai.ChatCompletionRequest, forceStream bool) (outbound *openai.ChatCompletionRequest, pooled *openai.ChatCompletionRequest) {
	sanitized := openaiRequest.StripOpenAIIncompatibleFields()
	if sanitized == nil {
		return nil, nil
	}
	needMaxTokRemap := sanitized.MaxTokens != nil && sanitized.MaxCompletionTokens == nil && requiresMaxCompletionTokens(sanitized.Model)
	needStream := forceStream && (sanitized.Stream == nil || !*sanitized.Stream)
	if !needMaxTokRemap && !needStream {
		return sanitized, nil
	}
	if sanitized == openaiRequest {
		pooled = acquireOutboundChatReq(sanitized)
		sanitized = pooled
	}
	if needMaxTokRemap {
		sanitized.MaxCompletionTokens = sanitized.MaxTokens
		sanitized.MaxTokens = nil
	}
	if needStream {
		sanitized.Stream = &openaiBoolTrue
	}
	return sanitized, pooled
}

func (p *Endpoint) GenerateChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	sanitized, pooled := prepareOutboundChatRequestPooled(openaiRequest, false)
	defer releaseOutboundChatReq(pooled)
	if batchModel, found := strings.CutSuffix(sanitized.Model, "@batch"); found {
		if sanitized == openaiRequest {
			pooled = acquireOutboundChatReq(sanitized)
			sanitized = pooled
		}
		sanitized.Model = batchModel
		return p.GenerateBatchChatCompletion(ctx, sanitized)
	}

	parsedURL, err := p.endpointParsedURL("chat", "completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var openAiResponse openai.ChatCompletionResponse
	if err := p.doJSONRequestURL(ctx, http.MethodPost, parsedURL, sanitized, &openAiResponse); err != nil {
		return nil, err
	}
	return &openAiResponse, nil
}

func (p *Endpoint) GenerateChatCompletionStream(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	responseCh := make(chan *openai.ChatCompletionStreamResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if openaiRequest == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		parsedURL, err := p.endpointParsedURL("chat", "completions")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
			return
		}

		outbound, pooled := prepareOutboundChatRequestPooled(openaiRequest, true)
		jb := provider.AcquireJSONBuffer()
		body, err := jb.Encode(outbound)
		releaseOutboundChatReq(pooled)
		if err != nil {
			jb.Release()
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		headers := p.buildRequestHeaders(true, true)
		httpRequest, err := provider.NewDirectHTTPRequestWithURL(ctx, http.MethodPost, parsedURL, body, headers)
		if err != nil {
			jb.Release()
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}

		httpResponse, err := provider.DoHTTPRequest(p.streamClient, httpRequest, body)
		jb.Release()
		if err != nil {
			errorCh <- fmt.Errorf("failed to send request: %w", err)
			return
		}
		defer func() { _ = httpResponse.Body.Close() }()

		if err := provider.CheckHTTPStatus(httpResponse); err != nil {
			provider.DrainAndClose(httpResponse.Body)
			errorCh <- err
			return
		}

		provider.StreamOpenAICompatibleSSE(ctx, httpResponse.Body, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

// GenerateRawOpenAIStream implements provider.RawOpenAIStreamEndpoint, forwarding
// upstream OpenAI SSE data payloads directly to onFrame without struct transcoding.
func (p *Endpoint) GenerateRawOpenAIStream(
	ctx context.Context,
	openaiRequest *openai.ChatCompletionRequest,
	onFrame func(data []byte) error,
) (provider.RawStreamSummary, error) {
	if openaiRequest == nil {
		return provider.RawStreamSummary{}, fmt.Errorf("request is required")
	}
	if onFrame == nil {
		return provider.RawStreamSummary{}, fmt.Errorf("stream frame callback is required")
	}

	parsedURL, err := p.endpointParsedURL("chat", "completions")
	if err != nil {
		return provider.RawStreamSummary{}, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	outbound, pooled := prepareOutboundChatRequestPooled(openaiRequest, true)
	jb := provider.AcquireJSONBuffer()
	body, err := jb.Encode(outbound)
	releaseOutboundChatReq(pooled)
	if err != nil {
		jb.Release()
		return provider.RawStreamSummary{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	headers := p.buildRequestHeaders(true, true)
	httpRequest, err := provider.NewDirectHTTPRequestWithURL(ctx, http.MethodPost, parsedURL, body, headers)
	if err != nil {
		jb.Release()
		return provider.RawStreamSummary{}, fmt.Errorf("failed to create request: %w", err)
	}

	httpResponse, err := provider.DoHTTPRequest(p.streamClient, httpRequest, body)
	jb.Release()
	if err != nil {
		return provider.RawStreamSummary{}, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() { _ = httpResponse.Body.Close() }()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		provider.DrainAndClose(httpResponse.Body)
		return provider.RawStreamSummary{}, err
	}

	return provider.StreamRawOpenAICompatibleSSEWithModel(ctx, httpResponse.Body, openaiRequest.Model, onFrame)
}

// GenerateCompletion implements provider.TextCompletionEndpoint for legacy /v1/completions calls.
func (p *Endpoint) GenerateCompletion(ctx context.Context, req *openai.LegacyCompletionRequest) (*openai.LegacyCompletionResponse, error) {
	if req == nil {
		return nil, fmt.Errorf("request is required")
	}
	parsedURL, err := p.endpointParsedURL("completions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var resp openai.LegacyCompletionResponse
	if err := p.doJSONRequestURL(ctx, http.MethodPost, parsedURL, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GenerateCompletionStream implements provider.TextCompletionStreamEndpoint for SSE streaming /v1/completions calls.
func (p *Endpoint) GenerateCompletionStream(ctx context.Context, req *openai.LegacyCompletionRequest) (<-chan *openai.LegacyCompletionResponse, <-chan error) {
	responseCh := make(chan *openai.LegacyCompletionResponse, 32)
	errorCh := make(chan error, 1)

	go func() {
		defer close(responseCh)
		defer close(errorCh)

		if req == nil {
			errorCh <- fmt.Errorf("request is required")
			return
		}

		streamReq := *req
		streamReq.Stream = &openaiBoolTrue

		parsedURL, err := p.endpointParsedURL("completions")
		if err != nil {
			errorCh <- fmt.Errorf("failed to build endpoint path: %w", err)
			return
		}

		jb := provider.AcquireJSONBuffer()
		body, err := jb.Encode(&streamReq)
		if err != nil {
			jb.Release()
			errorCh <- fmt.Errorf("failed to marshal request: %w", err)
			return
		}

		headers := p.buildRequestHeaders(true, true)
		httpRequest, err := provider.NewDirectHTTPRequestWithURL(ctx, http.MethodPost, parsedURL, body, headers)
		if err != nil {
			jb.Release()
			errorCh <- fmt.Errorf("failed to create request: %w", err)
			return
		}

		httpResponse, err := provider.DoHTTPRequest(p.streamClient, httpRequest, body)
		jb.Release()
		if err != nil {
			errorCh <- fmt.Errorf("failed to send request: %w", err)
			return
		}
		defer func() { _ = httpResponse.Body.Close() }()

		if err := provider.CheckHTTPStatus(httpResponse); err != nil {
			provider.DrainAndClose(httpResponse.Body)
			errorCh <- err
			return
		}

		streamLegacyCompletionSSE(ctx, httpResponse.Body, responseCh, errorCh)
	}()

	return responseCh, errorCh
}

func streamLegacyCompletionSSE(
	ctx context.Context,
	body io.ReadCloser,
	respCh chan<- *openai.LegacyCompletionResponse,
	errCh chan<- error,
) {
	br, releaseReader := provider.AcquireSSEReader(body)
	defer releaseReader()
	var (
		overflow                        bytes.Buffer
		sawDone, sawFinish, sawAnyChunk bool
		readErr                         error
	)

	for {
		line, hasLine, err := provider.ReadSSELine(br, &overflow)
		if hasLine {
			if ctx.Err() != nil {
				return
			}
			if len(line) > 0 && line[0] != ':' {
				var data []byte
				hasData := false
				switch {
				case bytes.HasPrefix(line, legacySSEPrefixSpace):
					data = line[len(legacySSEPrefixSpace):]
					hasData = true
				case bytes.HasPrefix(line, legacySSEPrefixBare):
					data = line[len(legacySSEPrefixBare):]
					hasData = true
				}
				if hasData {
					raw := bytes.TrimSpace(data)
					if len(raw) > 0 {
						if bytes.Equal(raw, legacySSEDoneMarker) {
							sawDone = true
							break
						}

						if bytes.Contains(raw, legacySSEErrorNeedle) {
							var errProbe struct {
								Error json.RawMessage `json:"error"`
							}
							if uErr := json.Unmarshal(raw, &errProbe); uErr != nil {
								errCh <- fmt.Errorf("upstream stream decode error: %w", uErr)
								return
							}
							if trimmedErr := bytes.TrimSpace(errProbe.Error); len(trimmedErr) > 0 && !bytes.Equal(trimmedErr, legacySSENullLiteral) {
								errCh <- fmt.Errorf("upstream stream error: %s", string(trimmedErr))
								return
							}
						}

						var chunk openai.LegacyCompletionResponse
						if uErr := json.Unmarshal(raw, &chunk); uErr != nil {
							errCh <- fmt.Errorf("upstream stream decode error: %w", uErr)
							return
						}
						sawAnyChunk = true
						if !sawFinish {
							for i := range chunk.Choices {
								if fr := chunk.Choices[i].FinishReason; fr != nil && strings.TrimSpace(*fr) != "" {
									sawFinish = true
									break
								}
							}
						}

						select {
						case respCh <- &chunk:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}

		if err != nil {
			if !errors.Is(err, io.EOF) {
				readErr = err
			}
			break
		}
	}

	if ctx.Err() != nil {
		return
	}
	if readErr != nil {
		errCh <- fmt.Errorf("error reading stream: %w", readErr)
		return
	}
	if !sawDone && !sawFinish {
		if sawAnyChunk {
			errCh <- fmt.Errorf("%w: stream ended without [DONE] or finish_reason", provider.ErrStreamTruncated)
		} else {
			errCh <- fmt.Errorf("%w: empty stream without [DONE] or finish_reason", provider.ErrStreamTruncated)
		}
	}
}

func (p *Endpoint) GenerateEmbedding(ctx context.Context, embeddingRequest *openai.EmbeddingRequest) (*openai.EmbeddingResponse, error) {
	if embeddingRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	parsedURL, err := p.endpointParsedURL("embeddings")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var embeddingResponse openai.EmbeddingResponse
	if err := p.doJSONRequestURL(ctx, http.MethodPost, parsedURL, embeddingRequest, &embeddingResponse); err != nil {
		return nil, err
	}
	return &embeddingResponse, nil
}

// CreateBatch implements provider.BatchEndpoint.
func (p *Endpoint) CreateBatch(ctx context.Context, req *openai.CreateBatchRequest) (*openai.BatchObject, error) {
	if req == nil {
		return nil, fmt.Errorf("batch request is required")
	}
	endpointPath, err := p.endpointURL("batches")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, req, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// GetBatch implements provider.BatchEndpoint.
func (p *Endpoint) GetBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("batches", url.PathEscape(batchID))
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

// ListBatches implements provider.BatchEndpoint.
func (p *Endpoint) ListBatches(ctx context.Context, after *string, limit *int32) (*openai.BatchListResponse, error) {
	endpointPath, err := p.endpointURL("batches")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()

	var list openai.BatchListResponse
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL.String(), nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// CancelBatch implements provider.BatchEndpoint.
func (p *Endpoint) CancelBatch(ctx context.Context, batchID string) (*openai.BatchObject, error) {
	if err := provider.ValidatePathSegmentID(batchID, "batch ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("batches", url.PathEscape(batchID), "cancel")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var batch openai.BatchObject
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &batch); err != nil {
		return nil, err
	}
	return &batch, nil
}

func (p *Endpoint) ensureBatchManagerStarted() error {
	p.batchJobMutex.Lock()
	if p.batchStopped {
		p.batchJobMutex.Unlock()
		return fmt.Errorf("endpoint is shutting down")
	}
	p.batchStartOnce.Do(func() {
		p.batchWG.Add(1)
		go p.batchManager()
	})
	p.batchJobMutex.Unlock()
	return nil
}

func (p *Endpoint) GenerateBatchChatCompletion(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*openai.ChatCompletionResponse, error) {
	if openaiRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	if err := p.ensureBatchManagerStarted(); err != nil {
		return nil, err
	}
	sanitized := prepareOutboundChatRequest(openaiRequest)
	job, waiter, err := p.registerOrJoinBatchJob(ctx, sanitized)
	if err != nil {
		return nil, err
	}

	return p.waitForBatchJobHandle(ctx, job, waiter)
}

func (p *Endpoint) registerOrJoinBatchJob(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (*BatchJob, chan struct{}, error) {
	select {
	case <-p.stopBatchSignal:
		return nil, nil, fmt.Errorf("endpoint is shutting down")
	default:
	}

	jobId := generateJobId(openaiRequest)
	waiter := make(chan struct{})

	p.batchJobMutex.Lock()
	if existing, exists := p.batchJobs[jobId]; exists && existing.Status == BatchJobStatusPending {
		existing.Waiters = append(existing.Waiters, waiter)
		p.batchJobMutex.Unlock()
		return existing, waiter, nil
	}

	job := &BatchJob{
		Id:      jobId,
		Method:  ChatCompletionMethod,
		Url:     "/v1/chat/completions",
		Body:    openaiRequest,
		Status:  BatchJobStatusPending,
		Waiters: []chan struct{}{waiter},
	}

	p.batchJobs[jobId] = job
	p.batchJobMutex.Unlock()

	select {
	case p.batchChan <- job:
		return job, waiter, nil
	case <-p.stopBatchSignal:
		err := fmt.Errorf("endpoint is shutting down")
		p.settleBatchJob(job, BatchJobStatusFailed, nil, err)
		return nil, nil, err
	case <-ctx.Done():
		p.settleBatchJob(job, BatchJobStatusFailed, nil, ctx.Err())
		return nil, nil, ctx.Err()
	}
}

func (p *Endpoint) waitForBatchJobHandle(ctx context.Context, job *BatchJob, waiter chan struct{}) (*openai.ChatCompletionResponse, error) {
	select {
	case <-ctx.Done():
		p.removeBatchWaiter(job, waiter)
		return nil, ctx.Err()
	case <-p.stopBatchSignal:
		p.removeBatchWaiter(job, waiter)
		return nil, fmt.Errorf("endpoint is shutting down")
	case <-waiter:
		p.batchJobMutex.RLock()
		res := job.Result
		err := job.Error
		p.batchJobMutex.RUnlock()
		return res, err
	}
}

func (p *Endpoint) removeBatchWaiter(job *BatchJob, target chan struct{}) {
	if job == nil || target == nil {
		return
	}
	p.batchJobMutex.Lock()
	defer p.batchJobMutex.Unlock()
	for i, w := range job.Waiters {
		if w == target {
			last := len(job.Waiters) - 1
			job.Waiters[i] = job.Waiters[last]
			job.Waiters[last] = nil
			job.Waiters = job.Waiters[:last]
			return
		}
	}
}

func (p *Endpoint) createOrGetBatchJob(ctx context.Context, openaiRequest *openai.ChatCompletionRequest) (string, error) {
	select {
	case <-p.stopBatchSignal:
		return "", fmt.Errorf("endpoint is shutting down")
	default:
	}

	jobId := generateJobId(openaiRequest)

	p.batchJobMutex.Lock()
	if existing, exists := p.batchJobs[jobId]; exists && existing.Status == BatchJobStatusPending {
		p.batchJobMutex.Unlock()
		return jobId, nil
	}

	job := &BatchJob{
		Id:      jobId,
		Method:  ChatCompletionMethod,
		Url:     "/v1/chat/completions",
		Body:    openaiRequest,
		Status:  BatchJobStatusPending,
		Waiters: []chan struct{}{},
	}

	p.batchJobs[jobId] = job
	p.batchJobMutex.Unlock()

	select {
	case p.batchChan <- job:
		return jobId, nil
	case <-p.stopBatchSignal:
		err := fmt.Errorf("endpoint is shutting down")
		p.handleBatchError([]*BatchJob{job}, err)
		return "", err
	case <-ctx.Done():
		p.handleBatchError([]*BatchJob{job}, ctx.Err())
		return "", ctx.Err()
	}
}

func (p *Endpoint) waitForBatchJob(ctx context.Context, jobId string) (*BatchJob, error) {
	p.batchJobMutex.Lock()
	job, exists := p.batchJobs[jobId]
	if !exists {
		p.batchJobMutex.Unlock()
		return nil, fmt.Errorf("batch job not found")
	}

	if job.Status != "" && job.Status != BatchJobStatusPending {
		err := job.Error
		p.batchJobMutex.Unlock()
		return job, err
	}

	waiter := make(chan struct{})
	job.Waiters = append(job.Waiters, waiter)
	p.batchJobMutex.Unlock()

	select {
	case <-ctx.Done():
		p.removeBatchWaiter(job, waiter)
		return nil, ctx.Err()
	case <-p.stopBatchSignal:
		p.removeBatchWaiter(job, waiter)
		return nil, fmt.Errorf("endpoint is shutting down")
	case <-waiter:
		p.batchJobMutex.RLock()
		defer p.batchJobMutex.RUnlock()
		return job, job.Error
	}
}

func (p *Endpoint) batchManager() {
	defer p.batchWG.Done()

	var (
		batch  []*BatchJob
		timer  *time.Timer
		timerC <-chan time.Time
	)

	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timerC = nil
		}
	}

	for {
		select {
		case job := <-p.batchChan:
			if job == nil {
				continue
			}
			batch = append(batch, job)
			if len(batch) >= 50000 {
				stopTimer()
				p.sendBatch(batch)
				batch = nil
				continue
			}

			if timer == nil {
				timer = time.NewTimer(p.batchFlushInterval)
			} else {
				stopTimer()
				timer.Reset(p.batchFlushInterval)
			}
			timerC = timer.C

		case <-timerC:
			timerC = nil
			p.sendBatch(batch)
			batch = nil

		case <-p.stopBatchSignal:
			stopTimer()
			if len(batch) > 0 {
				p.handleBatchError(batch, fmt.Errorf("endpoint shutting down"))
			}
			return
		}
	}
}

func (p *Endpoint) sendBatch(batch []*BatchJob) {
	if len(batch) == 0 {
		return
	}

	buffer, fileName, err := p.createBatchFileInMemory(batch)
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	inputFileId, err := p.uploadFileFromBuffer(p.batchCtx, buffer, fileName, "batch")
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	batchId, err := p.createBatchJob(p.batchCtx, inputFileId)
	if err != nil {
		p.handleBatchError(batch, err)
		return
	}

	p.batchJobMutex.Lock()
	for _, job := range batch {
		if job != nil {
			job.BatchId = batchId
			job.InputFileId = inputFileId
		}
	}
	p.batchJobMutex.Unlock()

	p.batchWG.Add(1)
	go func() {
		defer p.batchWG.Done()
		p.monitorBatchJob(p.batchCtx, batchId, batch)
	}()
}

func (p *Endpoint) createBatchFileInMemory(batch []*BatchJob) (*bytes.Buffer, string, error) {
	buffer := &bytes.Buffer{}
	encoder := json.NewEncoder(buffer)
	for _, job := range batch {
		if err := encoder.Encode(job); err != nil {
			return nil, "", err
		}
	}
	fileName := fmt.Sprintf("ogem_openai_batch_%d.jsonl", time.Now().UnixNano())
	return buffer, fileName, nil
}

func (p *Endpoint) uploadFileFromBuffer(ctx context.Context, buffer *bytes.Buffer, fileName string, purpose string) (string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := writer.WriteField("purpose", purpose); err != nil {
		return "", fmt.Errorf("failed to write purpose field: %w", err)
	}

	part, err := writer.CreateFormFile("file", fileName)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(part, buffer); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("files")
	if err != nil {
		return "", fmt.Errorf("failed to build files endpoint path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return "", err
	}
	p.setAuthHeader(req)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return "", fmt.Errorf("file upload failed: %w", err)
	}

	raw, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return "", fmt.Errorf("failed to read file upload response: %w", err)
	}

	var fileResponse struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &fileResponse); err != nil {
		return "", err
	}

	return fileResponse.ID, nil
}

func (p *Endpoint) createBatchJob(ctx context.Context, inputFileId string) (string, error) {
	batch, err := p.CreateBatch(ctx, &openai.CreateBatchRequest{
		InputFileID:      inputFileId,
		Endpoint:         "/v1/chat/completions",
		CompletionWindow: "24h",
	})
	if err != nil {
		return "", fmt.Errorf("batch creation failed: %w", err)
	}
	return batch.ID, nil
}

func (p *Endpoint) monitorBatchJob(ctx context.Context, batchId string, batch []*BatchJob) {
	delay := p.batchPollInterval
	if delay <= 0 {
		delay = defaultBatchPollInterval
	}

	for {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			p.handleBatchError(batch, ctx.Err())
			return
		case <-timer.C:
		}

		status, outputFileId, errorFileId, err := p.checkBatchStatus(ctx, batchId)
		if err != nil {
			p.handleBatchError(batch, err)
			return
		}

		switch status {
		case BatchJobStatusCompleted, BatchJobStatusFailed, BatchJobStatusCancelled, BatchJobStatusExpired:
			p.settleBatchTerminal(ctx, batchId, status, batch, outputFileId, errorFileId)
			return
		}

		delay *= 2
		if delay > maxBatchPollInterval {
			delay = maxBatchPollInterval
		}
	}
}

func (p *Endpoint) checkBatchStatus(ctx context.Context, batchID string) (BatchJobStatus, string, string, error) {
	batch, err := p.GetBatch(ctx, batchID)
	if err != nil {
		return "", "", "", fmt.Errorf("batch status check failed: %w", err)
	}
	var outputFileID, errorFileID string
	if batch.OutputFileID != nil {
		outputFileID = strings.TrimSpace(*batch.OutputFileID)
	}
	if batch.ErrorFileID != nil {
		errorFileID = strings.TrimSpace(*batch.ErrorFileID)
	}
	return BatchJobStatus(batch.Status), outputFileID, errorFileID, nil
}

func (p *Endpoint) settleBatchTerminal(
	ctx context.Context,
	batchID string,
	status BatchJobStatus,
	batch []*BatchJob,
	outputFileID string,
	errorFileID string,
) {
	retrieveErr := p.retrieveBatchResults(ctx, batch, outputFileID, errorFileID)

	if status != BatchJobStatusCompleted {
		fallback := fmt.Errorf("batch %s ended with status %s", batchID, status)
		if retrieveErr != nil {
			fallback = fmt.Errorf("%s: %w", fallback.Error(), retrieveErr)
		}
		p.handleBatchError(batch, fallback)
		return
	}

	if retrieveErr != nil {
		p.handleBatchError(batch, retrieveErr)
		return
	}

	// Guarantee every submitted job waiter is settled exactly once even if its custom_id
	// was absent from both output_file_id and error_file_id.
	for _, job := range batch {
		if job == nil {
			continue
		}
		p.settleBatchJob(
			job,
			BatchJobStatusFailed,
			nil,
			fmt.Errorf("batch %s completed without result or error for custom_id %s", batchID, job.Id),
		)
	}
}

func (p *Endpoint) retrieveBatchResults(ctx context.Context, batch []*BatchJob, outputFileID string, errorFileID string) error {
	jobsByID := make(map[string]*BatchJob, len(batch))
	for _, job := range batch {
		if job != nil && strings.TrimSpace(job.Id) != "" {
			jobsByID[job.Id] = job
		}
	}

	var errs []error

	if outputFileID != "" {
		content, err := p.downloadFileContent(ctx, outputFileID)
		if err != nil {
			errs = append(errs, fmt.Errorf("output file %s: %w", outputFileID, err))
		} else if err := p.processBatchResultFile(content, jobsByID, false); err != nil {
			errs = append(errs, fmt.Errorf("output file %s: %w", outputFileID, err))
		}
	}

	if errorFileID != "" {
		content, err := p.downloadFileContent(ctx, errorFileID)
		if err != nil {
			errs = append(errs, fmt.Errorf("error file %s: %w", errorFileID, err))
		} else if err := p.processBatchResultFile(content, jobsByID, true); err != nil {
			errs = append(errs, fmt.Errorf("error file %s: %w", errorFileID, err))
		}
	}

	return errors.Join(errs...)
}

func (p *Endpoint) processBatchResultFile(content []byte, jobsByID map[string]*BatchJob, isErrorFile bool) error {
	decoder := json.NewDecoder(bytes.NewReader(content))
	for decoder.More() {
		var rawLine json.RawMessage
		if err := decoder.Decode(&rawLine); err != nil {
			return fmt.Errorf("failed to decode batch line: %w", err)
		}

		var envelope struct {
			CustomID string `json:"custom_id"`
			Response *struct {
				StatusCode int             `json:"status_code"`
				Body       json.RawMessage `json:"body"`
			} `json:"response"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rawLine, &envelope); err != nil {
			return fmt.Errorf("failed to parse batch envelope: %w", err)
		}

		// Correlate rows strictly by custom_id; never fall back to slice position.
		customID := strings.TrimSpace(envelope.CustomID)
		if customID == "" {
			continue
		}
		job, ok := jobsByID[customID]
		if !ok || job == nil {
			continue
		}

		if envelope.Error != nil && (strings.TrimSpace(envelope.Error.Message) != "" || strings.TrimSpace(envelope.Error.Code) != "") {
			itemErr := &provider.HTTPStatusError{
				Code:    strings.TrimSpace(envelope.Error.Code),
				Message: strings.TrimSpace(envelope.Error.Message),
			}
			p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s failed: %w", customID, itemErr))
			continue
		}

		if envelope.Response != nil {
			statusCode := envelope.Response.StatusCode
			if isErrorFile || (statusCode != 0 && (statusCode < http.StatusOK || statusCode >= http.StatusMultipleChoices)) {
				if statusCode == 0 || (statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices) {
					statusCode = http.StatusBadGateway
				}
				synthResp := &http.Response{
					StatusCode: statusCode,
					Body:       io.NopCloser(bytes.NewReader(envelope.Response.Body)),
				}
				itemErr := provider.CheckHTTPStatus(synthResp)
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s failed: %w", customID, itemErr))
				continue
			}

			if len(bytes.TrimSpace(envelope.Response.Body)) == 0 {
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s returned empty response body", customID))
				continue
			}

			var response openai.ChatCompletionResponse
			if err := json.Unmarshal(envelope.Response.Body, &response); err != nil {
				p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("failed to decode batch item %s response: %w", customID, err))
				continue
			}

			resCopy := response
			p.settleBatchJob(job, BatchJobStatusCompleted, &resCopy, nil)
			continue
		}

		p.settleBatchJob(job, BatchJobStatusFailed, nil, fmt.Errorf("batch item %s had neither response nor error", customID))
	}

	return nil
}

// UploadUpstreamFile implements provider.FileStagingEndpoint via multipart POST /v1/files.
func (p *Endpoint) UploadUpstreamFile(ctx context.Context, filename string, purpose string, content []byte) (string, error) {
	trimmedPurpose := strings.TrimSpace(purpose)
	if trimmedPurpose == "" {
		return "", fmt.Errorf("purpose is required")
	}
	safeName := sanitizeMultipartFilename(filename, "upload.jsonl")
	fileID, err := p.uploadFileFromBuffer(ctx, bytes.NewBuffer(content), safeName, trimmedPurpose)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(fileID) == "" {
		return "", fmt.Errorf("upstream file upload returned empty file ID")
	}
	return fileID, nil
}

// DownloadUpstreamFileContent implements provider.FileStagingEndpoint via bounded GET /v1/files/{id}/content.
func (p *Endpoint) DownloadUpstreamFileContent(ctx context.Context, upstreamFileID string) ([]byte, error) {
	return p.downloadFileContent(ctx, upstreamFileID)
}

func (p *Endpoint) downloadFileContent(ctx context.Context, fileID string) ([]byte, error) {
	if err := provider.ValidatePathSegmentID(fileID, "file ID"); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("files", url.PathEscape(fileID), "content")
	if err != nil {
		return nil, fmt.Errorf("failed to build file download path: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return nil, err
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, fmt.Errorf("file download failed: %w", err)
	}

	return provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
}

// settleBatchJob transitions an unsettled BatchJob exactly once, closes all registered waiters,
// and removes the completed/failed entry from batchJobs so in-flight deduplication never leaks
// memory or serves stale cached failures to retried requests.
func (p *Endpoint) settleBatchJob(job *BatchJob, status BatchJobStatus, result *openai.ChatCompletionResponse, err error) bool {
	if job == nil {
		return false
	}

	p.batchJobMutex.Lock()
	defer p.batchJobMutex.Unlock()

	if job.Status != "" && job.Status != BatchJobStatusPending {
		if p.batchJobs[job.Id] == job {
			delete(p.batchJobs, job.Id)
		}
		return false
	}

	job.Status = status
	job.Result = result
	job.Error = err
	for _, waiter := range job.Waiters {
		close(waiter)
	}
	job.Waiters = nil
	if p.batchJobs[job.Id] == job {
		delete(p.batchJobs, job.Id)
	}
	return true
}

func (p *Endpoint) handleBatchError(batch []*BatchJob, err error) {
	for _, job := range batch {
		p.settleBatchJob(job, BatchJobStatusFailed, nil, err)
	}
}

func (p *Endpoint) GenerateImage(ctx context.Context, imageRequest *openai.ImageGenerationRequest) (*openai.ImageGenerationResponse, error) {
	if imageRequest == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("images", "generations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var imageResponse openai.ImageGenerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, imageRequest, &imageResponse); err != nil {
		return nil, err
	}
	return &imageResponse, nil
}

// EditImage implements provider.ImageEditEndpoint for multipart POST /v1/images/edits.
func (p *Endpoint) EditImage(ctx context.Context, request *openai.ImageEditRequest) (*openai.ImageGenerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	if len(request.ImageData) == 0 {
		return nil, fmt.Errorf("image data is required")
	}
	if strings.TrimSpace(request.Prompt) == "" {
		return nil, fmt.Errorf("prompt is required")
	}

	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	imageField := "image"
	if len(request.AdditionalImages) > 0 {
		imageField = "image[]"
	}

	imageName := sanitizeMultipartFilename(request.ImageFilename, "image.png")
	imagePart, err := writer.CreateFormFile(imageField, imageName)
	if err != nil {
		return nil, fmt.Errorf("failed to create image form part: %w", err)
	}
	if _, err := imagePart.Write(request.ImageData); err != nil {
		return nil, fmt.Errorf("failed to write image data: %w", err)
	}

	for i, extraData := range request.AdditionalImages {
		if len(extraData) == 0 {
			return nil, fmt.Errorf("additional image %d data is required", i)
		}
		fallback := fmt.Sprintf("image_%d.png", i+1)
		rawName := ""
		if i < len(request.AdditionalImageNames) {
			rawName = request.AdditionalImageNames[i]
		}
		extraName := sanitizeMultipartFilename(rawName, fallback)
		extraPart, err := writer.CreateFormFile("image[]", extraName)
		if err != nil {
			return nil, fmt.Errorf("failed to create additional image form part: %w", err)
		}
		if _, err := extraPart.Write(extraData); err != nil {
			return nil, fmt.Errorf("failed to write additional image data: %w", err)
		}
	}

	if len(request.MaskData) > 0 {
		maskName := sanitizeMultipartFilename(request.MaskFilename, "mask.png")
		maskPart, err := writer.CreateFormFile("mask", maskName)
		if err != nil {
			return nil, fmt.Errorf("failed to create mask form part: %w", err)
		}
		if _, err := maskPart.Write(request.MaskData); err != nil {
			return nil, fmt.Errorf("failed to write mask data: %w", err)
		}
	}

	if err := writer.WriteField("prompt", request.Prompt); err != nil {
		return nil, fmt.Errorf("failed to write prompt field: %w", err)
	}

	model := strings.TrimSpace(request.Model)
	if model == "" {
		model = "gpt-image-1.5"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}

	if request.N != nil && *request.N > 0 {
		if err := writer.WriteField("n", strconv.FormatInt(int64(*request.N), 10)); err != nil {
			return nil, fmt.Errorf("failed to write n field: %w", err)
		}
	}
	if request.Size != nil && strings.TrimSpace(*request.Size) != "" {
		if err := writer.WriteField("size", strings.TrimSpace(*request.Size)); err != nil {
			return nil, fmt.Errorf("failed to write size field: %w", err)
		}
	}
	if request.ResponseFormat != nil && strings.TrimSpace(*request.ResponseFormat) != "" {
		if err := writer.WriteField("response_format", strings.TrimSpace(*request.ResponseFormat)); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.User != nil && strings.TrimSpace(*request.User) != "" {
		if err := writer.WriteField("user", strings.TrimSpace(*request.User)); err != nil {
			return nil, fmt.Errorf("failed to write user field: %w", err)
		}
	}
	if request.Background != nil && strings.TrimSpace(*request.Background) != "" {
		if err := writer.WriteField("background", strings.TrimSpace(*request.Background)); err != nil {
			return nil, fmt.Errorf("failed to write background field: %w", err)
		}
	}
	if request.Quality != nil && strings.TrimSpace(*request.Quality) != "" {
		if err := writer.WriteField("quality", strings.TrimSpace(*request.Quality)); err != nil {
			return nil, fmt.Errorf("failed to write quality field: %w", err)
		}
	}
	if request.InputFidelity != nil && strings.TrimSpace(*request.InputFidelity) != "" {
		if err := writer.WriteField("input_fidelity", strings.TrimSpace(*request.InputFidelity)); err != nil {
			return nil, fmt.Errorf("failed to write input_fidelity field: %w", err)
		}
	}
	if request.OutputFormat != nil && strings.TrimSpace(*request.OutputFormat) != "" {
		if err := writer.WriteField("output_format", strings.TrimSpace(*request.OutputFormat)); err != nil {
			return nil, fmt.Errorf("failed to write output_format field: %w", err)
		}
	}
	if request.OutputCompression != nil {
		if err := writer.WriteField("output_compression", strconv.FormatInt(int64(*request.OutputCompression), 10)); err != nil {
			return nil, fmt.Errorf("failed to write output_compression field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("images", "edits")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	var imageResponse openai.ImageGenerationResponse
	if err := json.Unmarshal(responseBody, &imageResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	return &imageResponse, nil
}

func sanitizeMultipartFilename(raw, fallback string) string {
	name := strings.TrimSpace(raw)
	if name != "" {
		name = filepath.Base(name)
	}
	if name == "" || name == "." || name == "/" || name == ".." {
		name = fallback
	}
	return multipartFilenameSanitizer.Replace(name)
}

func (p *Endpoint) TranscribeAudio(ctx context.Context, request *openai.AudioTranscriptionRequest) (*openai.AudioTranscriptionResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := request.Model
	if model == "" {
		model = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}
	if request.Language != nil {
		if err := writer.WriteField("language", *request.Language); err != nil {
			return nil, fmt.Errorf("failed to write language field: %w", err)
		}
	}
	if request.Prompt != nil {
		if err := writer.WriteField("prompt", *request.Prompt); err != nil {
			return nil, fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if request.ResponseFormat != nil {
		if err := writer.WriteField("response_format", *request.ResponseFormat); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.Temperature != nil {
		if err := writer.WriteField("temperature", fmt.Sprintf("%.2f", *request.Temperature)); err != nil {
			return nil, fmt.Errorf("failed to write temperature field: %w", err)
		}
	}
	for _, granularity := range request.TimestampGranularities {
		if g := strings.TrimSpace(granularity); g != "" {
			if err := writer.WriteField("timestamp_granularities[]", g); err != nil {
				return nil, fmt.Errorf("failed to write timestamp_granularities field: %w", err)
			}
		}
	}
	for _, include := range request.Include {
		if inc := strings.TrimSpace(include); inc != "" {
			if err := writer.WriteField("include[]", inc); err != nil {
				return nil, fmt.Errorf("failed to write include field: %w", err)
			}
		}
	}
	if cs := strings.TrimSpace(request.ChunkingStrategy); cs != "" {
		if err := writer.WriteField("chunking_strategy", cs); err != nil {
			return nil, fmt.Errorf("failed to write chunking_strategy field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "transcriptions")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	respContentType := httpResponse.Header.Get("Content-Type")
	if shouldTreatAudioAsPlainText(request.ResponseFormat, respContentType, responseBody) {
		return &openai.AudioTranscriptionResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: defaultAudioTextContentType(request.ResponseFormat, respContentType),
		}, nil
	}

	var transcriptionResponse openai.AudioTranscriptionResponse
	if err := json.Unmarshal(responseBody, &transcriptionResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	transcriptionResponse.RawBody = responseBody
	transcriptionResponse.ContentType = "application/json"
	return &transcriptionResponse, nil
}

func (p *Endpoint) TranslateAudio(ctx context.Context, request *openai.AudioTranslationRequest) (*openai.AudioTranslationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	if err := provider.WriteAudioFormFile(writer, "file", request.Filename, request.File, request.ContentType, request.AudioData); err != nil {
		return nil, err
	}

	model := request.Model
	if model == "" {
		model = "gpt-4o-transcribe"
	}
	if err := writer.WriteField("model", model); err != nil {
		return nil, fmt.Errorf("failed to write model field: %w", err)
	}
	if request.Prompt != nil {
		if err := writer.WriteField("prompt", *request.Prompt); err != nil {
			return nil, fmt.Errorf("failed to write prompt field: %w", err)
		}
	}
	if request.ResponseFormat != nil {
		if err := writer.WriteField("response_format", *request.ResponseFormat); err != nil {
			return nil, fmt.Errorf("failed to write response_format field: %w", err)
		}
	}
	if request.Temperature != nil {
		if err := writer.WriteField("temperature", fmt.Sprintf("%.2f", *request.Temperature)); err != nil {
			return nil, fmt.Errorf("failed to write temperature field: %w", err)
		}
	}

	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("failed to close multipart writer: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "translations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, body)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", writer.FormDataContentType())
	p.setAuthHeader(httpRequest)

	httpResponse, err := p.client.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	responseBody, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	respContentType := httpResponse.Header.Get("Content-Type")
	if shouldTreatAudioAsPlainText(request.ResponseFormat, respContentType, responseBody) {
		return &openai.AudioTranslationResponse{
			Text:        string(responseBody),
			RawBody:     responseBody,
			ContentType: defaultAudioTextContentType(request.ResponseFormat, respContentType),
		}, nil
	}

	var translationResponse openai.AudioTranslationResponse
	if err := json.Unmarshal(responseBody, &translationResponse); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}
	translationResponse.RawBody = responseBody
	translationResponse.ContentType = "application/json"
	return &translationResponse, nil
}

func isPlainTextAudioFormat(responseFormat *string) bool {
	if responseFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
	case "text", "srt", "vtt":
		return true
	default:
		return false
	}
}

func isJSONAudioFormat(responseFormat *string) bool {
	if responseFormat == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(*responseFormat)) {
	case "json", "verbose_json", "diarized_json":
		return true
	default:
		return false
	}
}

func shouldTreatAudioAsPlainText(responseFormat *string, respContentType string, body []byte) bool {
	if isPlainTextAudioFormat(responseFormat) {
		return true
	}
	if isJSONAudioFormat(responseFormat) {
		return false
	}
	ct := strings.ToLower(strings.TrimSpace(respContentType))
	if strings.HasPrefix(ct, "text/") {
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return true
		}
	}
	return false
}

func defaultAudioTextContentType(responseFormat *string, respContentType string) string {
	if ct := strings.TrimSpace(respContentType); ct != "" {
		return ct
	}
	if responseFormat != nil && strings.EqualFold(strings.TrimSpace(*responseFormat), "vtt") {
		return "text/vtt; charset=utf-8"
	}
	return "text/plain; charset=utf-8"
}

func (p *Endpoint) GenerateSpeech(ctx context.Context, request *openai.TextToSpeechRequest) (*openai.TextToSpeechResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	jsonData, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	endpointPath, err := p.endpointURL("audio", "speech")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(jsonData))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	isSSE := request.StreamFormat != nil && strings.EqualFold(strings.TrimSpace(*request.StreamFormat), "sse")
	if isSSE {
		httpRequest.Header.Set("Accept", "text/event-stream")
	}
	p.setAuthHeader(httpRequest)

	httpClient := p.client
	if isSSE && p.streamClient != nil {
		httpClient = p.streamClient
	}
	httpResponse, err := httpClient.Do(httpRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(httpResponse.Body)
		_ = httpResponse.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(httpResponse); err != nil {
		return nil, err
	}

	audioData, err := provider.ReadBoundedBody(httpResponse.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read audio data: %w", err)
	}

	return &openai.TextToSpeechResponse{
		Data: audioData,
	}, nil
}

func (p *Endpoint) ModerateContent(ctx context.Context, request *openai.ModerationRequest) (*openai.ModerationResponse, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("moderations")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var moderationResponse openai.ModerationResponse
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &moderationResponse); err != nil {
		return nil, err
	}
	return &moderationResponse, nil
}

func (p *Endpoint) CreateFineTuningJob(ctx context.Context, request *openai.FineTuningJobRequest) (*openai.FineTuningJob, error) {
	if request == nil {
		return nil, fmt.Errorf("request is required")
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, request, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) GetFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID))
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodGet, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (p *Endpoint) ListFineTuningJobs(ctx context.Context, after *string, limit *int32) (*openai.FineTuningJobList, error) {
	endpointPath, err := p.endpointURL("fine_tuning", "jobs")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return nil, fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()

	var jobList openai.FineTuningJobList
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL.String(), nil, &jobList); err != nil {
		return nil, err
	}
	return &jobList, nil
}

func (p *Endpoint) CancelFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "cancel")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ListFineTuningJobEvents implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ListFineTuningJobEvents(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobEventList, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "events")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	parsedURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}
	var events openai.FineTuningJobEventList
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL, nil, &events); err != nil {
		return nil, err
	}
	return &events, nil
}

// ListFineTuningJobCheckpoints implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ListFineTuningJobCheckpoints(ctx context.Context, jobID string, after *string, limit *int32) (*openai.FineTuningJobCheckpointList, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "checkpoints")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	parsedURL, err := appendPaginationQuery(endpointPath, after, limit)
	if err != nil {
		return nil, err
	}
	var checkpoints openai.FineTuningJobCheckpointList
	if err := p.doJSONRequest(ctx, http.MethodGet, parsedURL, nil, &checkpoints); err != nil {
		return nil, err
	}
	return &checkpoints, nil
}

// PauseFineTuningJob implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) PauseFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "pause")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// ResumeFineTuningJob implements provider.FineTuningExtendedEndpoint.
func (p *Endpoint) ResumeFineTuningJob(ctx context.Context, jobID string) (*openai.FineTuningJob, error) {
	if err := validateJobID(jobID); err != nil {
		return nil, err
	}
	endpointPath, err := p.endpointURL("fine_tuning", "jobs", url.PathEscape(jobID), "resume")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	var job openai.FineTuningJob
	if err := p.doJSONRequest(ctx, http.MethodPost, endpointPath, nil, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

// DeleteModel implements provider.ModelDeleteEndpoint (DELETE /v1/models/{model}).
func (p *Endpoint) DeleteModel(ctx context.Context, modelID string) error {
	if err := provider.ValidatePathSegmentID(modelID, "model ID"); err != nil {
		return err
	}
	endpointPath, err := p.endpointURL("models", url.PathEscape(modelID))
	if err != nil {
		return fmt.Errorf("failed to build endpoint path: %w", err)
	}
	return p.doJSONRequest(ctx, http.MethodDelete, endpointPath, nil, nil)
}

// CreateResponse implements provider.ResponsesEndpoint (POST /v1/responses).
func (p *Endpoint) CreateResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return nil, fmt.Errorf("request body is required")
	}
	endpointPath, err := p.endpointURL("responses")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	return p.doRawJSONPost(ctx, endpointPath, rawBody)
}

// CreateResponseStream implements provider.ResponsesEndpoint for SSE streaming POST /v1/responses.
func (p *Endpoint) CreateResponseStream(ctx context.Context, rawBody []byte) (io.ReadCloser, string, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return nil, "", fmt.Errorf("request body is required")
	}
	endpointPath, err := p.endpointURL("responses")
	if err != nil {
		return nil, "", fmt.Errorf("failed to build endpoint path: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(rawBody))
	if err != nil {
		return nil, "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	p.setAuthHeader(req)

	httpClient := p.streamClient
	if httpClient == nil {
		httpClient = p.client
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("failed to send request: %w", err)
	}
	if err := provider.CheckHTTPStatus(resp); err != nil {
		provider.DrainAndClose(resp.Body)
		return nil, "", err
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

// CompactResponse implements provider.ResponsesEndpoint (POST /v1/responses/compact).
func (p *Endpoint) CompactResponse(ctx context.Context, rawBody []byte) ([]byte, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return nil, fmt.Errorf("request body is required")
	}
	endpointPath, err := p.endpointURL("responses", "compact")
	if err != nil {
		return nil, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	return p.doRawJSONPost(ctx, endpointPath, rawBody)
}

func (p *Endpoint) doRawJSONPost(ctx context.Context, endpointPath string, rawBody []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bytes.NewReader(rawBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return nil, err
	}
	body, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	return body, nil
}

// ProxyRealtimeREST implements provider.RealtimeRESTEndpoint (POST /v1/realtime/{subpath}).
func (p *Endpoint) ProxyRealtimeREST(ctx context.Context, subpath string, contentType string, body []byte) ([]byte, string, int, error) {
	cleaned := strings.Trim(strings.TrimSpace(subpath), "/")
	if cleaned == "" {
		return nil, "", 0, fmt.Errorf("realtime subpath is required")
	}
	rawSegments := strings.Split(cleaned, "/")
	pathParts := make([]string, 0, len(rawSegments)+1)
	pathParts = append(pathParts, "realtime")
	for _, seg := range rawSegments {
		if err := provider.ValidatePathSegmentID(seg, "realtime subpath segment"); err != nil {
			return nil, "", 0, err
		}
		pathParts = append(pathParts, url.PathEscape(seg))
	}

	endpointPath, err := p.endpointURL(pathParts...)
	if err != nil {
		return nil, "", 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointPath, bodyReader)
	if err != nil {
		return nil, "", 0, fmt.Errorf("failed to create request: %w", err)
	}
	if ct := sanitizeHeaderValue(contentType); ct != "" {
		req.Header.Set("Content-Type", ct)
	} else {
		req.Header.Set("Content-Type", "application/json")
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return nil, "", 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	respBody, err := provider.ReadBoundedBody(resp.Body, provider.MaxResponseBodyBytes)
	if err != nil {
		return nil, "", resp.StatusCode, fmt.Errorf("failed to read response body: %w", err)
	}
	return respBody, resp.Header.Get("Content-Type"), resp.StatusCode, nil
}

func appendPaginationQuery(endpointPath string, after *string, limit *int32) (string, error) {
	parsedURL, err := url.Parse(endpointPath)
	if err != nil {
		return "", fmt.Errorf("failed to parse endpoint URL: %w", err)
	}
	q := parsedURL.Query()
	if after != nil {
		q.Set("after", *after)
	}
	if limit != nil {
		q.Set("limit", fmt.Sprintf("%d", *limit))
	}
	parsedURL.RawQuery = q.Encode()
	return parsedURL.String(), nil
}

func (p *Endpoint) Provider() string {
	return p.providerName
}

func (p *Endpoint) Region() string {
	return p.region
}

func (p *Endpoint) Ping(ctx context.Context) (time.Duration, error) {
	start := time.Now()
	endpointPath, err := p.endpointURL("models")
	if err != nil {
		return 0, fmt.Errorf("failed to build endpoint path: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpointPath, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to create request: %w", err)
	}
	p.setAuthHeader(req)

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		provider.DrainAndClose(resp.Body)
		_ = resp.Body.Close()
	}()

	if err := provider.CheckHTTPStatus(resp); err != nil {
		return 0, err
	}
	return time.Since(start), nil
}

func (p *Endpoint) Shutdown() error {
	p.stopOnce.Do(func() {
		p.batchJobMutex.Lock()
		p.batchStopped = true
		p.batchJobMutex.Unlock()

		if p.batchCancel != nil {
			p.batchCancel()
		}
		if p.stopBatchSignal != nil {
			close(p.stopBatchSignal)
		}
	})
	p.batchWG.Wait()

	if p.batchChan != nil {
		var pending []*BatchJob
	drainLoop:
		for {
			select {
			case job, ok := <-p.batchChan:
				if !ok {
					break drainLoop
				}
				if job != nil {
					pending = append(pending, job)
				}
			default:
				break drainLoop
			}
		}
		if len(pending) > 0 {
			p.handleBatchError(pending, fmt.Errorf("endpoint shutting down"))
		}
	}

	provider.CloseIdleConnectionsIfDedicated(p.client)
	provider.CloseIdleConnectionsIfDedicated(p.streamClient)
	return nil
}

func validateJobID(jobID string) error {
	return provider.ValidatePathSegmentID(jobID, "job ID")
}

func generateJobId(openAiRequest *openai.ChatCompletionRequest) string {
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(openAiRequest)
	return "ogem-" + hex.EncodeToString(h.Sum(nil))
}
