package passthrough

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultVertexLocation   = "us-central1"
	defaultVertexPublisher  = "google"
	vertexCloudPlatformAuth = "https://www.googleapis.com/auth/cloud-platform"
	maxVertexSSEScanBytes   = 4 << 20 // 4 MiB max single SSE line
)

// VertexPassthroughConfig configures the native Google Cloud Vertex AI SDK passthrough handler.
type VertexPassthroughConfig struct {
	Enabled              bool               `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Project              string             `yaml:"project,omitempty" json:"project,omitempty"`
	DefaultLocation      string             `yaml:"default_location,omitempty" json:"default_location,omitempty"`
	DefaultPublisher     string             `yaml:"default_publisher,omitempty" json:"default_publisher,omitempty"`
	EndpointOverride     string             `yaml:"endpoint_override,omitempty" json:"endpoint_override,omitempty"`
	TokenSource          oauth2.TokenSource `yaml:"-" json:"-"`
	AllowPrivateNetworks bool               `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration      `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxBodyBytes         int64              `yaml:"max_body_bytes,omitempty" json:"max_body_bytes,omitempty"`
	UsageCallback        UsageCallback      `yaml:"-" json:"-"`
	Logger               *zap.Logger        `yaml:"-" json:"-"`
}

// VertexHandler proxies native Vertex AI REST and SSE endpoints, injecting GCP
// OAuth2 bearer tokens and extracting token usage and USD cost.
type VertexHandler struct {
	project          string
	defaultLocation  string
	defaultPublisher string
	endpointOverride *url.URL
	allowPrivate     bool
	maxBodyBytes     int64
	usageCallback    UsageCallback
	logger           *zap.Logger

	httpClient *http.Client

	tsMu        sync.Mutex
	tokenSource oauth2.TokenSource
}

// NewVertexHandler constructs a validated VertexHandler backed by an
// SSRF-hardened safenet HTTP client.
func NewVertexHandler(cfg VertexPassthroughConfig) (*VertexHandler, error) {
	defaultLoc := strings.TrimSpace(cfg.DefaultLocation)
	if defaultLoc == "" {
		defaultLoc = defaultVertexLocation
	}
	if !isValidIdentifier(defaultLoc) {
		return nil, fmt.Errorf("passthrough/vertex: invalid default location %q", defaultLoc)
	}

	defaultPub := strings.TrimSpace(cfg.DefaultPublisher)
	if defaultPub == "" {
		defaultPub = defaultVertexPublisher
	}
	if !isValidIdentifier(defaultPub) {
		return nil, fmt.Errorf("passthrough/vertex: invalid default publisher %q", defaultPub)
	}

	project := strings.TrimSpace(cfg.Project)
	if project != "" && !isValidIdentifier(project) {
		return nil, fmt.Errorf("passthrough/vertex: invalid project %q", project)
	}

	var overrideURL *url.URL
	if raw := strings.TrimSpace(cfg.EndpointOverride); raw != "" {
		u, err := safenet.ValidateHTTPURL(raw, cfg.AllowPrivateNetworks)
		if err != nil {
			return nil, fmt.Errorf("passthrough/vertex: invalid endpoint override: %w", err)
		}
		overrideURL = u
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultPassthroughTimeout
	}
	maxBody := cfg.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = defaultMaxRequestBodyBytes
	}

	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &VertexHandler{
		project:          project,
		defaultLocation:  defaultLoc,
		defaultPublisher: defaultPub,
		endpointOverride: overrideURL,
		allowPrivate:     cfg.AllowPrivateNetworks,
		maxBodyBytes:     maxBody,
		usageCallback:    cfg.UsageCallback,
		logger:           logger,
		httpClient:       safenet.SafeHTTPClient(timeout, cfg.AllowPrivateNetworks, safenet.WithMaxRedirects(0)),
		tokenSource:      cfg.TokenSource,
	}, nil
}

// RegisterRoutes mounts the Vertex AI passthrough handler on mux under /vertex_ai/.
func (h *VertexHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/vertex_ai/", h)
}

type vertexRoute struct {
	apiVersion string
	project    string
	location   string
	publisher  string
	model      string
	action     string
	streaming  bool
}

var allowedVertexActions = map[string]bool{
	"generateContent":       false,
	"streamGenerateContent": true,
	"predict":               false,
	"rawPredict":            false,
	"streamRawPredict":      true,
	"countTokens":           false,
}

func inferVertexPublisher(model, fallback string) string {
	lower := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(lower, "claude"):
		return "anthropic"
	case strings.HasPrefix(lower, "llama"):
		return "meta"
	case strings.HasPrefix(lower, "mistral") || strings.HasPrefix(lower, "codestral"):
		return "mistralai"
	default:
		if fallback != "" {
			return fallback
		}
		return defaultVertexPublisher
	}
}

func splitModelAction(seg string) (model, action string, streaming bool, err error) {
	idx := strings.LastIndex(seg, ":")
	if idx <= 0 || idx >= len(seg)-1 {
		return "", "", false, fmt.Errorf("missing model:action segment")
	}
	model = seg[:idx]
	action = seg[idx+1:]
	if !isValidPathSegment(model) || strings.Contains(model, "/") || strings.Contains(model, "..") {
		return "", "", false, fmt.Errorf("invalid vertex model name")
	}
	isStream, ok := allowedVertexActions[action]
	if !ok {
		return "", "", false, fmt.Errorf("unsupported vertex action %q", action)
	}
	return model, action, isStream, nil
}

func (h *VertexHandler) parseVertexRoute(r *http.Request) (vertexRoute, error) {
	path := r.URL.Path
	if !strings.HasPrefix(path, "/vertex_ai/") {
		return vertexRoute{}, fmt.Errorf("unsupported vertex path")
	}
	rel := strings.TrimPrefix(path, "/vertex_ai/")
	parts := strings.Split(rel, "/")

	// Shorthand: /vertex_ai/models/{model}:{action}
	if len(parts) == 2 && parts[0] == "models" {
		if h.project == "" {
			return vertexRoute{}, fmt.Errorf("vertex project must be configured for shorthand /vertex_ai/models/ route")
		}
		model, action, streaming, err := splitModelAction(parts[1])
		if err != nil {
			return vertexRoute{}, err
		}
		return vertexRoute{
			apiVersion: "v1",
			project:    h.project,
			location:   h.defaultLocation,
			publisher:  inferVertexPublisher(model, h.defaultPublisher),
			model:      model,
			action:     action,
			streaming:  streaming,
		}, nil
	}

	// Full path: /vertex_ai/{v1|v1beta1}/projects/{project}/locations/{location}/publishers/{publisher}/models/{model}:{action}
	if len(parts) == 9 &&
		(parts[0] == "v1" || parts[0] == "v1beta1") &&
		parts[1] == "projects" &&
		parts[3] == "locations" &&
		parts[5] == "publishers" &&
		parts[7] == "models" {
		project := parts[2]
		location := parts[4]
		publisher := parts[6]
		if !isValidIdentifier(project) || !isValidIdentifier(location) || !isValidIdentifier(publisher) {
			return vertexRoute{}, fmt.Errorf("invalid vertex project, location, or publisher")
		}
		model, action, streaming, err := splitModelAction(parts[8])
		if err != nil {
			return vertexRoute{}, err
		}
		return vertexRoute{
			apiVersion: parts[0],
			project:    project,
			location:   location,
			publisher:  publisher,
			model:      model,
			action:     action,
			streaming:  streaming,
		}, nil
	}

	return vertexRoute{}, fmt.Errorf("unsupported vertex passthrough route")
}

func (h *VertexHandler) buildUpstreamURL(route vertexRoute, rawQuery string) (*url.URL, error) {
	subPath := fmt.Sprintf("/%s/projects/%s/locations/%s/publishers/%s/models/%s:%s",
		route.apiVersion, route.project, route.location, route.publisher, route.model, route.action)

	var base *url.URL
	if h.endpointOverride != nil {
		base = h.endpointOverride
	} else {
		host := fmt.Sprintf("%s-aiplatform.googleapis.com", route.location)
		if strings.EqualFold(route.location, "global") {
			host = "aiplatform.googleapis.com"
		}
		var err error
		base, err = safenet.ValidateHTTPURL("https://"+host, h.allowPrivate)
		if err != nil {
			return nil, err
		}
	}

	target := joinBaseURLPath(base, subPath, "", rawQuery)
	if _, err := safenet.ValidateHTTPURL(target.String(), h.allowPrivate); err != nil {
		return nil, err
	}
	return target, nil
}

func (h *VertexHandler) resolveToken(ctx context.Context) (string, error) {
	h.tsMu.Lock()
	ts := h.tokenSource
	if ts == nil {
		defaultTS, err := google.DefaultTokenSource(ctx, vertexCloudPlatformAuth)
		if err != nil {
			h.tsMu.Unlock()
			return "", fmt.Errorf("initialize GCP ADC token source: %w", err)
		}
		ts = defaultTS
		h.tokenSource = ts
	}
	h.tsMu.Unlock()

	tok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("fetch GCP OAuth2 token: %w", err)
	}
	if strings.TrimSpace(tok.AccessToken) == "" {
		return "", errors.New("GCP OAuth2 token is empty")
	}
	return tok.AccessToken, nil
}

// ServeHTTP handles native Vertex AI SDK passthrough requests.
func (h *VertexHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed; Vertex passthrough requires POST")
		return
	}

	route, err := h.parseVertexRoute(r)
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

	targetURL, err := h.buildUpstreamURL(route, r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_blocked", "Upstream Vertex URL blocked by SSRF policy")
		return
	}

	accessToken, err := h.resolveToken(r.Context())
	if err != nil {
		h.logger.Warn("vertex OAuth token resolution failed", zap.Error(err))
		writeJSONError(w, http.StatusBadGateway, "server_error", "credentials_error", "Failed to obtain GCP credentials for Vertex AI passthrough")
		return
	}

	// #nosec G704 -- targetURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	outReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, targetURL.String(), bytes.NewReader(body))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "server_error", "request_build_failed", "Failed to construct upstream Vertex request")
		return
	}
	outReq.ContentLength = int64(len(body))
	copyForwardRequestHeaders(outReq.Header, r.Header)
	if outReq.Header.Get("Content-Type") == "" {
		outReq.Header.Set("Content-Type", "application/json")
	}
	outReq.Header.Set("Authorization", "Bearer "+accessToken)

	// #nosec G704 -- targetURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(outReq)
	if err != nil {
		h.logger.Warn("vertex upstream request failed", zap.String("model", route.model), zap.Error(err))
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_error", "Failed to reach Vertex AI upstream")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	isStream := resp.StatusCode >= 200 && resp.StatusCode < 300 &&
		(route.streaming || strings.Contains(contentType, "text/event-stream"))

	if isStream {
		h.handleStreamingResponse(w, r, resp, route, contentType, start)
		return
	}
	h.handleJSONResponse(w, r, resp, route, start)
}

type vertexExtractedUsage struct {
	inputTokens     int
	outputTokens    int
	cachedTokens    int
	reasoningTokens int
}

func (u *vertexExtractedUsage) merge(other vertexExtractedUsage) {
	if other.inputTokens > 0 {
		u.inputTokens = other.inputTokens
	}
	if other.outputTokens > 0 {
		u.outputTokens = other.outputTokens
	}
	if other.cachedTokens > 0 {
		u.cachedTokens = other.cachedTokens
	}
	if other.reasoningTokens > 0 {
		u.reasoningTokens = other.reasoningTokens
	}
}

func (h *VertexHandler) computeVertexCost(region, model string, u vertexExtractedUsage) float64 {
	if u.inputTokens <= 0 && u.outputTokens <= 0 && u.cachedTokens <= 0 && u.reasoningTokens <= 0 {
		return 0
	}
	return cost.RoundUSD(cost.CalculateDetailedCostForRegion("vertex", region, model, u.inputTokens, u.cachedTokens, u.outputTokens, u.reasoningTokens))
}

func (h *VertexHandler) emitUsage(ctx context.Context, r *http.Request, route vertexRoute, u vertexExtractedUsage, costUSD float64, statusCode int, streaming bool, start time.Time) {
	if h.usageCallback == nil {
		return
	}
	h.usageCallback(ctx, UsageEvent{
		Provider:          "vertex",
		Model:             route.model,
		Action:            route.action,
		InputTokens:       u.inputTokens,
		OutputTokens:      u.outputTokens,
		CachedInputTokens: u.cachedTokens,
		ReasoningTokens:   u.reasoningTokens,
		CostUSD:           costUSD,
		StatusCode:        statusCode,
		Streaming:         streaming,
		Latency:           time.Since(start),
		RequestPath:       r.URL.Path,
	})
}

func (h *VertexHandler) handleJSONResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, route vertexRoute, start time.Time) {
	respBody, err := readBoundedBody(resp.Body, defaultMaxResponseBytes)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_read_failed", "Failed to read Vertex AI response")
		return
	}

	var usage vertexExtractedUsage
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		usage = extractVertexJSONUsage(respBody)
	}
	costUSD := h.computeVertexCost(route.location, route.model, usage)

	copyForwardResponseHeaders(w.Header(), resp.Header, false)
	w.Header().Set("X-Ogem-Provider", "vertex")
	w.Header().Set("X-Ogem-Region", route.location)
	w.Header().Set("X-Ogem-Model", route.model)
	w.Header().Set("X-Ogem-Cost-USD", formatCostUSD(costUSD))
	w.Header().Set("Content-Length", strconv.Itoa(len(respBody)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)

	h.emitUsage(r.Context(), r, route, usage, costUSD, resp.StatusCode, false, start)
}

func (h *VertexHandler) handleStreamingResponse(w http.ResponseWriter, r *http.Request, resp *http.Response, route vertexRoute, contentType string, start time.Time) {
	copyForwardResponseHeaders(w.Header(), resp.Header, true)
	w.Header().Set("X-Ogem-Provider", "vertex")
	w.Header().Set("X-Ogem-Region", route.location)
	w.Header().Set("X-Ogem-Model", route.model)
	w.Header().Add("Trailer", "X-Ogem-Cost-USD")
	w.WriteHeader(resp.StatusCode)

	flusher, canFlush := w.(http.Flusher)

	pr, pw := io.Pipe()
	var usage vertexExtractedUsage
	var decodeWG sync.WaitGroup
	decodeWG.Add(1)
	go func() {
		defer decodeWG.Done()
		defer func() {
			_, _ = io.Copy(io.Discard, pr)
			_ = pr.Close()
		}()
		if strings.Contains(contentType, "text/event-stream") || r.URL.Query().Get("alt") == "sse" {
			usage = parseVertexSSEUsage(pr)
		} else {
			usage = parseVertexJSONArrayStreamUsage(pr)
		}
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

	costUSD := h.computeVertexCost(route.location, route.model, usage)
	w.Header().Set("X-Ogem-Cost-USD", formatCostUSD(costUSD))
	if canFlush {
		flusher.Flush()
	}

	h.emitUsage(r.Context(), r, route, usage, costUSD, resp.StatusCode, true, start)
}

func parseVertexSSEUsage(r io.Reader) vertexExtractedUsage {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxVertexSSEScanBytes)

	var total vertexExtractedUsage
	var dataBuf bytes.Buffer

	flushEvent := func() {
		if dataBuf.Len() == 0 {
			return
		}
		payload := bytes.TrimSpace(dataBuf.Bytes())
		dataBuf.Reset()
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			return
		}
		total.merge(extractVertexJSONUsage(payload))
	}

	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			flushEvent()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if dataBuf.Len() > 0 {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(val)
		}
	}
	flushEvent()
	return total
}

func parseVertexJSONArrayStreamUsage(r io.Reader) vertexExtractedUsage {
	dec := json.NewDecoder(r)
	var total vertexExtractedUsage

	tok, err := dec.Token()
	if err != nil {
		return total
	}
	if delim, ok := tok.(json.Delim); ok && delim == '[' {
		for dec.More() {
			var raw json.RawMessage
			if decErr := dec.Decode(&raw); decErr != nil {
				break
			}
			total.merge(extractVertexJSONUsage(raw))
		}
		return total
	}

	// Single JSON object or newline-delimited JSON fallback.
	if rawBytes, err := io.ReadAll(io.LimitReader(dec.Buffered(), defaultMaxResponseBytes)); err == nil {
		rest, _ := io.ReadAll(io.LimitReader(r, defaultMaxResponseBytes))
		combined := append(rawBytes, rest...)
		if len(combined) > 0 {
			total.merge(extractVertexJSONUsage(combined))
		}
	}
	return total
}

var (
	vertexUsageMetaNeedle  = []byte(`"usageMetadata"`)
	vertexUsageFieldNeedle = []byte(`"usage"`)
	vertexTotalTokNeedle   = []byte(`"totalTokens"`)
)

func extractVertexJSONUsage(data []byte) vertexExtractedUsage {
	if !bytes.Contains(data, vertexUsageMetaNeedle) &&
		!bytes.Contains(data, vertexUsageFieldNeedle) &&
		!bytes.Contains(data, vertexTotalTokNeedle) {
		return vertexExtractedUsage{}
	}
	var parsed struct {
		UsageMetadata *struct {
			PromptTokenCount        int `json:"promptTokenCount"`
			CandidatesTokenCount    int `json:"candidatesTokenCount"`
			CachedContentTokenCount int `json:"cachedContentTokenCount"`
			ThoughtsTokenCount      int `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
		// Anthropic rawPredict / streamRawPredict usage
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			CacheRead    int `json:"cache_read_input_tokens"`
		} `json:"usage"`
		Message *struct {
			Usage *struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
				CacheRead    int `json:"cache_read_input_tokens"`
			} `json:"usage"`
		} `json:"message"`
		// countTokens response
		TotalTokens int `json:"totalTokens"`
	}

	var out vertexExtractedUsage
	if err := json.Unmarshal(data, &parsed); err != nil {
		return out
	}

	if parsed.UsageMetadata != nil {
		um := parsed.UsageMetadata
		out.merge(vertexExtractedUsage{
			inputTokens:     um.PromptTokenCount,
			outputTokens:    um.CandidatesTokenCount,
			cachedTokens:    um.CachedContentTokenCount,
			reasoningTokens: um.ThoughtsTokenCount,
		})
	}
	if parsed.Usage != nil {
		out.merge(vertexExtractedUsage{
			inputTokens:  parsed.Usage.InputTokens,
			outputTokens: parsed.Usage.OutputTokens,
			cachedTokens: parsed.Usage.CacheRead,
		})
	}
	if parsed.Message != nil && parsed.Message.Usage != nil {
		out.merge(vertexExtractedUsage{
			inputTokens:  parsed.Message.Usage.InputTokens,
			outputTokens: parsed.Message.Usage.OutputTokens,
			cachedTokens: parsed.Message.Usage.CacheRead,
		})
	}
	if out.inputTokens == 0 && parsed.TotalTokens > 0 {
		out.inputTokens = parsed.TotalTokens
	}
	return out
}
