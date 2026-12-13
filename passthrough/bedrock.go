package passthrough

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultBedrockRegion        = "us-east-1"
	bedrockSigningService       = "bedrock"
	bedrockEventStreamMediaType = "application/vnd.amazon.eventstream"
	maxEventStreamDecodeBuf     = 64 << 10
)

// BedrockPassthroughConfig configures the native AWS Bedrock SDK passthrough handler.
type BedrockPassthroughConfig struct {
	Enabled               bool   `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Region                string `yaml:"region,omitempty" json:"region,omitempty"`
	AccessKeyID           string `yaml:"access_key_id,omitempty" json:"access_key_id,omitempty"`
	SecretAccessKey       string `yaml:"secret_access_key,omitempty" json:"-"`
	SessionToken          string `yaml:"session_token,omitempty" json:"-"`
	EndpointOverride      string `yaml:"endpoint_override,omitempty" json:"endpoint_override,omitempty"`
	AgentEndpointOverride string `yaml:"agent_endpoint_override,omitempty" json:"agent_endpoint_override,omitempty"`
	// AgentSigningService overrides the SigV4 service name used for Bedrock Agent Runtime
	// requests. Defaults to "bedrock" (may be set to "bedrock-agent-runtime").
	AgentSigningService  string                  `yaml:"agent_signing_service,omitempty" json:"agent_signing_service,omitempty"`
	CredentialsProvider  aws.CredentialsProvider `yaml:"-" json:"-"`
	AllowPrivateNetworks bool                    `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration           `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxBodyBytes         int64                   `yaml:"max_body_bytes,omitempty" json:"max_body_bytes,omitempty"`
	UsageCallback        UsageCallback           `yaml:"-" json:"-"`
	Logger               *zap.Logger             `yaml:"-" json:"-"`
}

// BedrockHandler proxies native AWS Bedrock Runtime and Bedrock Agent Runtime
// HTTP/EventStream requests, re-signing outbound calls with AWS SigV4 and
// extracting real token usage and USD cost.
type BedrockHandler struct {
	region              string
	runtimeBaseURL      *url.URL
	agentBaseURL        *url.URL
	agentSigningService string
	allowPrivate        bool
	maxBodyBytes        int64
	usageCallback       UsageCallback
	logger              *zap.Logger

	httpClient *http.Client
	signer     *v4.Signer

	credsMu sync.Mutex
	creds   aws.CredentialsProvider
}

// NewBedrockHandler constructs a validated BedrockHandler backed by an
// SSRF-hardened safenet HTTP client.
func NewBedrockHandler(cfg BedrockPassthroughConfig) (*BedrockHandler, error) {
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultBedrockRegion
	}
	if !isValidIdentifier(region) {
		return nil, fmt.Errorf("passthrough/bedrock: invalid AWS region %q", region)
	}

	runtimeRaw := strings.TrimSpace(cfg.EndpointOverride)
	if runtimeRaw == "" {
		runtimeRaw = fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
	}
	runtimeURL, err := safenet.ValidateHTTPURL(runtimeRaw, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("passthrough/bedrock: invalid runtime endpoint: %w", err)
	}

	agentRaw := strings.TrimSpace(cfg.AgentEndpointOverride)
	if agentRaw == "" {
		if strings.TrimSpace(cfg.EndpointOverride) != "" {
			agentRaw = strings.TrimSpace(cfg.EndpointOverride)
		} else {
			agentRaw = fmt.Sprintf("https://bedrock-agent-runtime.%s.amazonaws.com", region)
		}
	}
	agentURL, err := safenet.ValidateHTTPURL(agentRaw, cfg.AllowPrivateNetworks)
	if err != nil {
		return nil, fmt.Errorf("passthrough/bedrock: invalid agent endpoint: %w", err)
	}

	agentSvc := strings.TrimSpace(cfg.AgentSigningService)
	if agentSvc == "" {
		agentSvc = bedrockSigningService
	}
	if agentSvc != "bedrock" && agentSvc != "bedrock-agent-runtime" {
		return nil, fmt.Errorf("passthrough/bedrock: unsupported agent signing service %q", agentSvc)
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultPassthroughTimeout
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxRequestBodyBytes
	}

	credsProvider := cfg.CredentialsProvider
	if credsProvider == nil && strings.TrimSpace(cfg.AccessKeyID) != "" && strings.TrimSpace(cfg.SecretAccessKey) != "" {
		credsProvider = credentials.NewStaticCredentialsProvider(
			strings.TrimSpace(cfg.AccessKeyID),
			strings.TrimSpace(cfg.SecretAccessKey),
			strings.TrimSpace(cfg.SessionToken),
		)
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	client := safenet.SafeHTTPClient(timeout, cfg.AllowPrivateNetworks, safenet.WithMaxRedirects(0))

	return &BedrockHandler{
		region:              region,
		runtimeBaseURL:      runtimeURL,
		agentBaseURL:        agentURL,
		agentSigningService: agentSvc,
		allowPrivate:        cfg.AllowPrivateNetworks,
		maxBodyBytes:        maxBody,
		usageCallback:       cfg.UsageCallback,
		logger:              logger,
		httpClient:          client,
		signer:              v4.NewSigner(),
		creds:               credsProvider,
	}, nil
}

// RegisterRoutes mounts the Bedrock passthrough handler on mux under /bedrock/.
func (h *BedrockHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/bedrock/", h)
}

type bedrockRoute struct {
	modelID        string
	action         string
	upstreamPath   string
	upstreamRaw    string
	signingService string
	isAgent        bool
	streaming      bool
}

func parseBedrockRoute(r *http.Request, agentService string) (bedrockRoute, error) {
	escaped := r.URL.EscapedPath()
	if !strings.HasPrefix(escaped, "/bedrock/") {
		return bedrockRoute{}, fmt.Errorf("unsupported bedrock path")
	}
	rel := strings.TrimPrefix(escaped, "/bedrock")

	// Model runtime routes:
	//   /model/{modelId}/converse
	//   /model/{modelId}/converse-stream
	//   /model/{modelId}/invoke
	//   /model/{modelId}/invoke-with-response-stream
	if strings.HasPrefix(rel, "/model/") {
		rest := strings.TrimPrefix(rel, "/model/")
		for _, spec := range []struct {
			suffix    string
			action    string
			streaming bool
		}{
			{"/converse", "converse", false},
			{"/converse-stream", "converse-stream", true},
			{"/invoke", "invoke", false},
			{"/invoke-with-response-stream", "invoke-with-response-stream", true},
		} {
			if strings.HasSuffix(rest, spec.suffix) {
				rawModel := strings.TrimSuffix(rest, spec.suffix)
				if rawModel == "" {
					return bedrockRoute{}, fmt.Errorf("modelId is required")
				}
				modelID, err := url.PathUnescape(rawModel)
				if err != nil || !isValidPathSegment(modelID) || strings.Contains(modelID, "..") {
					return bedrockRoute{}, fmt.Errorf("invalid modelId")
				}
				return bedrockRoute{
					modelID:        modelID,
					action:         spec.action,
					upstreamPath:   "/model/" + modelID + spec.suffix,
					upstreamRaw:    "/model/" + url.PathEscape(modelID) + spec.suffix,
					signingService: bedrockSigningService,
					streaming:      spec.streaming,
				}, nil
			}
		}
		return bedrockRoute{}, fmt.Errorf("unsupported bedrock model action")
	}

	// Agent runtime route:
	//   /agents/{agentId}/agentAliases/{aliasId}/sessions/{sessionId}/text
	if strings.HasPrefix(rel, "/agents/") {
		parts := strings.Split(strings.TrimPrefix(rel, "/"), "/")
		if len(parts) == 7 &&
			parts[0] == "agents" &&
			parts[2] == "agentAliases" &&
			parts[4] == "sessions" &&
			parts[6] == "text" {
			agentID, err1 := url.PathUnescape(parts[1])
			aliasID, err2 := url.PathUnescape(parts[3])
			sessionID, err3 := url.PathUnescape(parts[5])
			if err1 != nil || err2 != nil || err3 != nil ||
				!isValidIdentifier(agentID) || !isValidIdentifier(aliasID) || !isValidIdentifier(sessionID) {
				return bedrockRoute{}, fmt.Errorf("invalid bedrock agent route parameters")
			}
			subPath := fmt.Sprintf("/agents/%s/agentAliases/%s/sessions/%s/text", agentID, aliasID, sessionID)
			rawPath := fmt.Sprintf("/agents/%s/agentAliases/%s/sessions/%s/text",
				url.PathEscape(agentID), url.PathEscape(aliasID), url.PathEscape(sessionID))
			return bedrockRoute{
				modelID:        "bedrock-agent/" + agentID,
				action:         "invoke-agent",
				upstreamPath:   subPath,
				upstreamRaw:    rawPath,
				signingService: agentService,
				isAgent:        true,
				streaming:      true,
			}, nil
		}
	}

	return bedrockRoute{}, fmt.Errorf("unsupported bedrock passthrough route")
}

func (h *BedrockHandler) resolveCredentials(ctx context.Context) (aws.Credentials, error) {
	h.credsMu.Lock()
	provider := h.creds
	if provider == nil {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(h.region))
		if err != nil {
			h.credsMu.Unlock()
			return aws.Credentials{}, fmt.Errorf("load default AWS config: %w", err)
		}
		provider = awsCfg.Credentials
		h.creds = provider
	}
	h.credsMu.Unlock()

	creds, err := provider.Retrieve(ctx)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("retrieve AWS credentials: %w", err)
	}
	return creds, nil
}

// ServeHTTP handles native AWS Bedrock SDK passthrough requests.
func (h *BedrockHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed; Bedrock passthrough requires POST")
		return
	}

	route, err := parseBedrockRoute(r, h.agentSigningService)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", "route_not_found", err.Error())
		return
	}

	body, err := readBoundedBody(r.Body, h.maxBodyBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "Request body exceeds maximum allowed size")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "read_body_failed", "Failed to read request body")
		return
	}

	baseURL := h.runtimeBaseURL
	if route.isAgent {
		baseURL = h.agentBaseURL
	}
	targetURL := joinBaseURLPath(baseURL, route.upstreamPath, route.upstreamRaw, r.URL.RawQuery)
	if _, err := safenet.ValidateHTTPURL(targetURL.String(), h.allowPrivate); err != nil {
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_blocked", "Upstream Bedrock URL blocked by SSRF policy")
		return
	}

	// #nosec G704 -- targetURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL.String(), bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "request_build_failed", "Failed to construct upstream Bedrock request")
		return
	}
	outReq.URL.Path = targetURL.Path
	outReq.URL.RawPath = targetURL.RawPath
	outReq.Host = targetURL.Host
	outReq.ContentLength = int64(len(body))
	copyForwardRequestHeaders(outReq.Header, r.Header)
	if outReq.Header.Get("Content-Type") == "" {
		outReq.Header.Set("Content-Type", "application/json")
	}

	sum := sha256.Sum256(body)
	payloadHash := hex.EncodeToString(sum[:])
	outReq.Header.Set("X-Amz-Content-Sha256", payloadHash)

	creds, err := h.resolveCredentials(r.Context())
	if err != nil {
		h.logger.Warn("bedrock credentials resolution failed", zap.Error(err))
		writeJSONError(w, http.StatusBadGateway, "server_error", "credentials_error", "Failed to resolve AWS credentials for Bedrock passthrough")
		return
	}
	if err := h.signer.SignHTTP(r.Context(), creds, outReq, payloadHash, route.signingService, h.region, time.Now().UTC()); err != nil {
		h.logger.Warn("bedrock SigV4 signing failed", zap.Error(err))
		writeJSONError(w, http.StatusInternalServerError, "server_error", "signing_failed", "Failed to sign upstream Bedrock request")
		return
	}

	// #nosec G704 -- targetURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(outReq)
	if err != nil {
		h.logger.Warn("bedrock upstream request failed", zap.String("model", route.modelID), zap.Error(err))
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_error", "Failed to reach AWS Bedrock upstream")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isEventStream := resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		(route.streaming || strings.Contains(contentType, bedrockEventStreamMediaType))

	if isEventStream {
		h.handleStreamingResponse(w, r, resp, route, start)
		return
	}
	h.handleJSONResponse(w, r, resp, route, start)
}

type bedrockExtractedUsage struct {
	inputTokens      int
	outputTokens     int
	cachedReadTokens int
	cacheWriteTokens int
}

func (u *bedrockExtractedUsage) merge(other bedrockExtractedUsage) {
	if other.inputTokens > 0 {
		u.inputTokens = other.inputTokens
	}
	if other.outputTokens > 0 {
		u.outputTokens = other.outputTokens
	}
	if other.cachedReadTokens > 0 {
		u.cachedReadTokens = other.cachedReadTokens
	}
	if other.cacheWriteTokens > 0 {
		u.cacheWriteTokens = other.cacheWriteTokens
	}
}

func (h *BedrockHandler) computeBedrockCost(modelID string, u bedrockExtractedUsage) float64 {
	if u.inputTokens <= 0 && u.outputTokens <= 0 && u.cachedReadTokens <= 0 && u.cacheWriteTokens <= 0 {
		return 0
	}
	if u.cachedReadTokens > 0 || u.cacheWriteTokens > 0 {
		return cost.RoundUSD(cost.CalculateDetailedCostWithCache(
			"bedrock", modelID,
			u.inputTokens, u.cachedReadTokens, u.cacheWriteTokens,
			u.outputTokens, 0,
		))
	}
	return cost.RoundUSD(cost.CalculateCost(modelID, u.inputTokens, u.outputTokens))
}

func (h *BedrockHandler) emitUsage(ctx context.Context, r *http.Request, route bedrockRoute, u bedrockExtractedUsage, costUSD float64, statusCode int, streaming bool, start time.Time) {
	if h.usageCallback == nil {
		return
	}
	h.usageCallback(ctx, UsageEvent{
		Provider:            "bedrock",
		Model:               route.modelID,
		Action:              route.action,
		InputTokens:         u.inputTokens,
		OutputTokens:        u.outputTokens,
		CachedInputTokens:   u.cachedReadTokens,
		CacheCreationTokens: u.cacheWriteTokens,
		CostUSD:             costUSD,
		StatusCode:          statusCode,
		Streaming:           streaming,
		Latency:             time.Since(start),
		RequestPath:         r.URL.Path,
	})
}

func (h *BedrockHandler) handleJSONResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, route bedrockRoute, start time.Time) {
	respBody, err := readBoundedBody(resp.Body, defaultMaxResponseBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_read_failed", "Failed to read AWS Bedrock response")
		return
	}

	var usage bedrockExtractedUsage
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		usage = extractBedrockJSONUsage(respBody, resp.Header)
	}
	costUSD := h.computeBedrockCost(route.modelID, usage)

	copyForwardResponseHeaders(w.Header(), resp.Header, false)
	w.Header().Set("X-Ogem-Provider", "bedrock")
	w.Header().Set("X-Ogem-Model", route.modelID)
	w.Header().Set("X-Ogem-Cost-USD", formatCostUSD(costUSD))
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)

	h.emitUsage(r.Context(), r, route, usage, costUSD, resp.StatusCode, false, start)
}

func (h *BedrockHandler) handleStreamingResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, route bedrockRoute, start time.Time) {
	copyForwardResponseHeaders(w.Header(), resp.Header, true)
	w.Header().Set("X-Ogem-Provider", "bedrock")
	w.Header().Set("X-Ogem-Model", route.modelID)
	w.Header().Add("Trailer", "X-Ogem-Cost-USD")
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)

	pr, pw := io.Pipe()
	var usage bedrockExtractedUsage
	var decodeWG sync.WaitGroup
	decodeWG.Add(1)
	go func() {
		defer decodeWG.Done()
		defer func() {
			_, _ = io.Copy(io.Discard, pr)
			_ = pr.Close()
		}()
		usage = decodeBedrockEventStreamUsage(pr, route.action)
	}()

	buf := make([]byte, streamReadBufferBytes)
	pipeOpen := true
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if _, writeErr := w.Write(chunk); writeErr != nil {
				break
			}
			if canFlush {
				flusher.Flush()
			}
			if pipeOpen {
				if _, pipeErr := pw.Write(chunk); pipeErr != nil {
					pipeOpen = false
				}
			}
		}
		if readErr != nil {
			break
		}
	}

	_ = pw.Close()
	decodeWG.Wait()

	// Fallback to response headers if present and stream did not report usage.
	if usage.inputTokens == 0 && usage.outputTokens == 0 {
		usage.merge(extractBedrockHeaderUsage(resp.Header))
	}
	costUSD := h.computeBedrockCost(route.modelID, usage)
	w.Header().Set("X-Ogem-Cost-USD", formatCostUSD(costUSD))
	if canFlush {
		flusher.Flush()
	}

	h.emitUsage(r.Context(), r, route, usage, costUSD, resp.StatusCode, true, start)
}

func decodeBedrockEventStreamUsage(r io.Reader, action string) bedrockExtractedUsage {
	decoder := eventstream.NewDecoder()
	payloadBuf := make([]byte, 0, maxEventStreamDecodeBuf)
	var total bedrockExtractedUsage

	for {
		msg, err := decoder.Decode(r, payloadBuf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			break
		}
		eventType := ""
		if hdr := msg.Headers.Get(":event-type"); hdr != nil {
			eventType = hdr.String()
		}
		messageType := ""
		if hdr := msg.Headers.Get(":message-type"); hdr != nil {
			messageType = hdr.String()
		}
		if messageType != "" && messageType != "event" {
			continue
		}
		if len(msg.Payload) == 0 {
			continue
		}

		switch {
		case action == "converse-stream" || eventType == "metadata":
			if eventType == "metadata" || eventType == "" {
				total.merge(extractBedrockConverseMetadataUsage(msg.Payload))
			}
		case action == "invoke-with-response-stream" || eventType == "chunk":
			total.merge(extractBedrockInvokeStreamChunkUsage(msg.Payload))
		case eventType == "trace":
			total.merge(extractBedrockAgentTraceUsage(msg.Payload))
		default:
			total.merge(extractBedrockJSONUsage(msg.Payload, nil))
		}
	}
	return total
}

func extractBedrockConverseMetadataUsage(payload []byte) bedrockExtractedUsage {
	var env struct {
		Usage *struct {
			InputTokens           int `json:"inputTokens"`
			OutputTokens          int `json:"outputTokens"`
			CacheReadInputTokens  int `json:"cacheReadInputTokens"`
			CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
		} `json:"usage"`
		Metadata *struct {
			Usage *struct {
				InputTokens           int `json:"inputTokens"`
				OutputTokens          int `json:"outputTokens"`
				CacheReadInputTokens  int `json:"cacheReadInputTokens"`
				CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
			} `json:"usage"`
		} `json:"metadata"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return bedrockExtractedUsage{}
	}
	if env.Usage != nil {
		return bedrockExtractedUsage{
			inputTokens:      env.Usage.InputTokens,
			outputTokens:     env.Usage.OutputTokens,
			cachedReadTokens: env.Usage.CacheReadInputTokens,
			cacheWriteTokens: env.Usage.CacheWriteInputTokens,
		}
	}
	if env.Metadata != nil && env.Metadata.Usage != nil {
		return bedrockExtractedUsage{
			inputTokens:      env.Metadata.Usage.InputTokens,
			outputTokens:     env.Metadata.Usage.OutputTokens,
			cachedReadTokens: env.Metadata.Usage.CacheReadInputTokens,
			cacheWriteTokens: env.Metadata.Usage.CacheWriteInputTokens,
		}
	}
	return bedrockExtractedUsage{}
}

func extractBedrockInvokeStreamChunkUsage(payload []byte) bedrockExtractedUsage {
	var wrapper struct {
		Bytes string `json:"bytes"`
	}
	if err := json.Unmarshal(payload, &wrapper); err == nil && wrapper.Bytes != "" {
		decoded, decErr := base64.StdEncoding.DecodeString(wrapper.Bytes)
		if decErr == nil && len(decoded) > 0 {
			return extractBedrockJSONUsage(decoded, nil)
		}
	}
	return extractBedrockJSONUsage(payload, nil)
}

func extractBedrockAgentTraceUsage(payload []byte) bedrockExtractedUsage {
	var traceEnv struct {
		Trace *struct {
			OrchestrationTrace *struct {
				ModelInvocationOutput *struct {
					Metadata *struct {
						Usage *struct {
							InputTokens  int `json:"inputTokens"`
							OutputTokens int `json:"outputTokens"`
						} `json:"usage"`
					} `json:"metadata"`
				} `json:"modelInvocationOutput"`
			} `json:"orchestrationTrace"`
		} `json:"trace"`
	}
	if err := json.Unmarshal(payload, &traceEnv); err != nil {
		return bedrockExtractedUsage{}
	}
	if traceEnv.Trace != nil &&
		traceEnv.Trace.OrchestrationTrace != nil &&
		traceEnv.Trace.OrchestrationTrace.ModelInvocationOutput != nil &&
		traceEnv.Trace.OrchestrationTrace.ModelInvocationOutput.Metadata != nil &&
		traceEnv.Trace.OrchestrationTrace.ModelInvocationOutput.Metadata.Usage != nil {
		u := traceEnv.Trace.OrchestrationTrace.ModelInvocationOutput.Metadata.Usage
		return bedrockExtractedUsage{
			inputTokens:  u.InputTokens,
			outputTokens: u.OutputTokens,
		}
	}
	return bedrockExtractedUsage{}
}

func extractBedrockJSONUsage(body []byte, headers http.Header) bedrockExtractedUsage {
	var parsed struct {
		// Bedrock Converse / Anthropic / OpenAI-like usage object
		Usage *struct {
			InputTokens            int `json:"inputTokens"`
			OutputTokens           int `json:"outputTokens"`
			CacheReadInputTokens   int `json:"cacheReadInputTokens"`
			CacheWriteInputTokens  int `json:"cacheWriteInputTokens"`
			AnthropicInputTokens   int `json:"input_tokens"`
			AnthropicOutputTokens  int `json:"output_tokens"`
			AnthropicCacheRead     int `json:"cache_read_input_tokens"`
			AnthropicCacheCreation int `json:"cache_creation_input_tokens"`
			PromptTokens           int `json:"prompt_tokens"`
			CompletionTokens       int `json:"completion_tokens"`
		} `json:"usage"`
		// Anthropic streaming message_start wrapper
		Message *struct {
			Usage *struct {
				InputTokens         int `json:"input_tokens"`
				OutputTokens        int `json:"output_tokens"`
				CacheReadTokens     int `json:"cache_read_input_tokens"`
				CacheCreationTokens int `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		// Bedrock invocation metrics attached to streaming chunks
		InvocationMetrics *struct {
			InputTokenCount  int `json:"inputTokenCount"`
			OutputTokenCount int `json:"outputTokenCount"`
		} `json:"amazon-bedrock-invocationMetrics"`
		// Amazon Titan non-streaming and streaming fields
		InputTextTokenCount       int `json:"inputTextTokenCount"`
		TotalOutputTextTokenCount int `json:"totalOutputTextTokenCount"`
		Results                   []struct {
			TokenCount int `json:"tokenCount"`
		} `json:"results"`
		// Meta Llama fields
		PromptTokenCount     int `json:"prompt_token_count"`
		GenerationTokenCount int `json:"generation_token_count"`
	}

	var out bedrockExtractedUsage
	if err := json.Unmarshal(body, &parsed); err == nil {
		if parsed.InvocationMetrics != nil {
			out.merge(bedrockExtractedUsage{
				inputTokens:  parsed.InvocationMetrics.InputTokenCount,
				outputTokens: parsed.InvocationMetrics.OutputTokenCount,
			})
		}
		if parsed.Usage != nil {
			u := parsed.Usage
			if u.InputTokens > 0 || u.OutputTokens > 0 {
				out.merge(bedrockExtractedUsage{
					inputTokens:      u.InputTokens,
					outputTokens:     u.OutputTokens,
					cachedReadTokens: u.CacheReadInputTokens,
					cacheWriteTokens: u.CacheWriteInputTokens,
				})
			}
			if u.AnthropicInputTokens > 0 || u.AnthropicOutputTokens > 0 || u.AnthropicCacheRead > 0 || u.AnthropicCacheCreation > 0 {
				out.merge(bedrockExtractedUsage{
					inputTokens:      u.AnthropicInputTokens,
					outputTokens:     u.AnthropicOutputTokens,
					cachedReadTokens: u.AnthropicCacheRead,
					cacheWriteTokens: u.AnthropicCacheCreation,
				})
			}
			if u.PromptTokens > 0 || u.CompletionTokens > 0 {
				out.merge(bedrockExtractedUsage{
					inputTokens:  u.PromptTokens,
					outputTokens: u.CompletionTokens,
				})
			}
		}
		if parsed.Message != nil && parsed.Message.Usage != nil {
			mu := parsed.Message.Usage
			out.merge(bedrockExtractedUsage{
				inputTokens:      mu.InputTokens,
				outputTokens:     mu.OutputTokens,
				cachedReadTokens: mu.CacheReadTokens,
				cacheWriteTokens: mu.CacheCreationTokens,
			})
		}
		if parsed.InputTextTokenCount > 0 || parsed.TotalOutputTextTokenCount > 0 || len(parsed.Results) > 0 {
			outToks := parsed.TotalOutputTextTokenCount
			if outToks == 0 {
				for _, res := range parsed.Results {
					outToks += res.TokenCount
				}
			}
			out.merge(bedrockExtractedUsage{
				inputTokens:  parsed.InputTextTokenCount,
				outputTokens: outToks,
			})
		}
		if parsed.PromptTokenCount > 0 || parsed.GenerationTokenCount > 0 {
			out.merge(bedrockExtractedUsage{
				inputTokens:  parsed.PromptTokenCount,
				outputTokens: parsed.GenerationTokenCount,
			})
		}
	}

	if out.inputTokens == 0 && out.outputTokens == 0 && headers != nil {
		out.merge(extractBedrockHeaderUsage(headers))
	}
	return out
}

func extractBedrockHeaderUsage(headers http.Header) bedrockExtractedUsage {
	if headers == nil {
		return bedrockExtractedUsage{}
	}
	inTok, _ := strconv.Atoi(strings.TrimSpace(headers.Get("X-Amzn-Bedrock-Input-Token-Count")))
	outTok, _ := strconv.Atoi(strings.TrimSpace(headers.Get("X-Amzn-Bedrock-Output-Token-Count")))
	return bedrockExtractedUsage{
		inputTokens:  inTok,
		outputTokens: outTok,
	}
}
