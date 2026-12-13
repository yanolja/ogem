package enterpriseapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultVideosTimeout   = 60 * time.Second
	defaultOpenAIVideoBase = "https://api.openai.com"
	defaultRunwayVideoBase = "https://api.dev.runwayml.com"
	defaultRunwayVersion   = "2024-11-06"
	defaultFalQueueBase    = "https://queue.fal.run"
	defaultVertexVideoLoc  = "us-central1"
	vertexCloudScope       = "https://www.googleapis.com/auth/cloud-platform"
	maxVideoContentBytes   = 256 << 20 // 256 MiB
)

// VideoProviderConfig configures an API-key-backed video generation provider.
type VideoProviderConfig struct {
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey  string `yaml:"api_key,omitempty" json:"-"`
	Version string `yaml:"version,omitempty" json:"version,omitempty"`
}

// VertexVideoConfig configures Google Cloud Vertex AI Veo video generation.
type VertexVideoConfig struct {
	Project     string             `yaml:"project,omitempty" json:"project,omitempty"`
	Location    string             `yaml:"location,omitempty" json:"location,omitempty"`
	BaseURL     string             `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	TokenSource oauth2.TokenSource `yaml:"-" json:"-"`
}

// VideosConfig configures the unified /v1/videos generation handler.
type VideosConfig struct {
	Store                *store.Store        `yaml:"-" json:"-"`
	OpenAI               VideoProviderConfig `yaml:"openai,omitempty" json:"openai,omitempty"`
	Vertex               VertexVideoConfig   `yaml:"vertex,omitempty" json:"vertex,omitempty"`
	Runway               VideoProviderConfig `yaml:"runway,omitempty" json:"runway,omitempty"`
	Fal                  VideoProviderConfig `yaml:"fal,omitempty" json:"fal,omitempty"`
	DefaultProvider      string              `yaml:"default_provider,omitempty" json:"default_provider,omitempty"`
	AllowPrivateNetworks bool                `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration       `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	SpendHook            SpendHook           `yaml:"-" json:"-"`
	TenantExtractor      TenantExtractor     `yaml:"-" json:"-"`
	Logger               *zap.Logger         `yaml:"-" json:"-"`
}

// VideosHandler routes /v1/videos* requests to OpenAI Sora, Vertex AI Veo,
// Runway, and fal queue backends while persisting jobs and enforcing tenant isolation.
type VideosHandler struct {
	store           *store.Store
	openaiCfg       VideoProviderConfig
	vertexCfg       VertexVideoConfig
	runwayCfg       VideoProviderConfig
	falCfg          VideoProviderConfig
	defaultProvider string
	allowPrivate    bool
	httpClient      *http.Client
	spendHook       SpendHook
	tenantExtractor TenantExtractor
	logger          *zap.Logger

	vertexTSMu sync.Mutex
	vertexTS   oauth2.TokenSource
}

// NewVideosHandler validates upstream URLs and constructs a VideosHandler.
func NewVideosHandler(cfg VideosConfig) (*VideosHandler, error) {
	if cfg.Store == nil {
		return nil, errors.New("enterpriseapi: store is required for VideosHandler")
	}

	openaiCfg := cfg.OpenAI
	if strings.TrimSpace(openaiCfg.BaseURL) == "" && strings.TrimSpace(openaiCfg.APIKey) != "" {
		openaiCfg.BaseURL = defaultOpenAIVideoBase
	}
	if strings.TrimSpace(openaiCfg.BaseURL) != "" {
		if _, err := safenet.ValidateHTTPURL(openaiCfg.BaseURL, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("enterpriseapi/videos: invalid openai base_url: %w", err)
		}
		openaiCfg.BaseURL = strings.TrimRight(strings.TrimSpace(openaiCfg.BaseURL), "/")
	}

	vertexCfg := cfg.Vertex
	if strings.TrimSpace(vertexCfg.Location) == "" {
		vertexCfg.Location = defaultVertexVideoLoc
	}
	if strings.TrimSpace(vertexCfg.BaseURL) != "" {
		if _, err := safenet.ValidateHTTPURL(vertexCfg.BaseURL, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("enterpriseapi/videos: invalid vertex base_url: %w", err)
		}
		vertexCfg.BaseURL = strings.TrimRight(strings.TrimSpace(vertexCfg.BaseURL), "/")
	} else if strings.TrimSpace(vertexCfg.Project) != "" {
		vertexCfg.BaseURL = fmt.Sprintf("https://%s-aiplatform.googleapis.com", strings.TrimSpace(vertexCfg.Location))
		if strings.EqualFold(strings.TrimSpace(vertexCfg.Location), "global") {
			vertexCfg.BaseURL = "https://aiplatform.googleapis.com"
		}
	}

	runwayCfg := cfg.Runway
	if strings.TrimSpace(runwayCfg.BaseURL) == "" && strings.TrimSpace(runwayCfg.APIKey) != "" {
		runwayCfg.BaseURL = defaultRunwayVideoBase
	}
	if strings.TrimSpace(runwayCfg.Version) == "" {
		runwayCfg.Version = defaultRunwayVersion
	}
	if strings.TrimSpace(runwayCfg.BaseURL) != "" {
		if _, err := safenet.ValidateHTTPURL(runwayCfg.BaseURL, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("enterpriseapi/videos: invalid runway base_url: %w", err)
		}
		runwayCfg.BaseURL = strings.TrimRight(strings.TrimSpace(runwayCfg.BaseURL), "/")
	}

	falCfg := cfg.Fal
	if strings.TrimSpace(falCfg.BaseURL) == "" && strings.TrimSpace(falCfg.APIKey) != "" {
		falCfg.BaseURL = defaultFalQueueBase
	}
	if strings.TrimSpace(falCfg.BaseURL) != "" {
		if _, err := safenet.ValidateHTTPURL(falCfg.BaseURL, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("enterpriseapi/videos: invalid fal base_url: %w", err)
		}
		falCfg.BaseURL = strings.TrimRight(strings.TrimSpace(falCfg.BaseURL), "/")
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultVideosTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &VideosHandler{
		store:           cfg.Store,
		openaiCfg:       openaiCfg,
		vertexCfg:       vertexCfg,
		runwayCfg:       runwayCfg,
		falCfg:          falCfg,
		defaultProvider: strings.ToLower(strings.TrimSpace(cfg.DefaultProvider)),
		allowPrivate:    cfg.AllowPrivateNetworks,
		httpClient:      safenet.SafeHTTPClient(timeout, cfg.AllowPrivateNetworks),
		spendHook:       cfg.SpendHook,
		tenantExtractor: cfg.TenantExtractor,
		logger:          logger,
		vertexTS:        vertexCfg.TokenSource,
	}, nil
}

// RegisterRoutes mounts /v1/videos and /v1/videos/* routes on mux.
func (h *VideosHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/videos", h)
	mux.Handle("/v1/videos/", h)
}

// ServeHTTP dispatches /v1/videos* requests.
func (h *VideosHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	switch path {
	case "/v1/videos":
		switch r.Method {
		case http.MethodPost:
			h.handleCreateVideo(w, r)
		case http.MethodGet:
			h.handleListVideos(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
		return
	case "/v1/videos/generations":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleCreateVideo(w, r)
		return
	}

	if strings.HasPrefix(path, "/v1/videos/") {
		rel := strings.TrimPrefix(path, "/v1/videos/")
		parts := strings.Split(rel, "/")
		switch len(parts) {
		case 1:
			id := parts[0]
			switch r.Method {
			case http.MethodGet:
				h.handleGetVideo(w, r, id)
			case http.MethodDelete:
				h.handleDeleteVideo(w, r, id)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			}
			return
		case 2:
			if parts[1] == "content" && r.Method == http.MethodGet {
				h.handleVideoContent(w, r, parts[0])
				return
			}
		}
	}

	writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
}

type createVideoRequest struct {
	Provider       string            `json:"provider"`
	Model          string            `json:"model"`
	Prompt         string            `json:"prompt"`
	Seconds        int               `json:"seconds"`
	Duration       int               `json:"duration"`
	Size           string            `json:"size"`
	AspectRatio    string            `json:"aspect_ratio"`
	InputReference string            `json:"input_reference"`
	PromptImage    string            `json:"prompt_image"`
	Metadata       map[string]string `json:"metadata"`
}

func (h *VideosHandler) resolveProvider(explicit, model string) string {
	if p := strings.ToLower(strings.TrimSpace(explicit)); p != "" {
		return p
	}
	lowerModel := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasPrefix(lowerModel, "sora") || strings.HasPrefix(lowerModel, "openai/"):
		return "openai"
	case strings.HasPrefix(lowerModel, "veo") || strings.HasPrefix(lowerModel, "vertex/"):
		return "vertex"
	case strings.HasPrefix(lowerModel, "gen3") || strings.HasPrefix(lowerModel, "gen4") || strings.HasPrefix(lowerModel, "runway"):
		return "runway"
	case strings.HasPrefix(lowerModel, "fal") || strings.HasPrefix(lowerModel, "kling") || strings.HasPrefix(lowerModel, "luma") || strings.HasPrefix(lowerModel, "minimax"):
		return "fal"
	}
	if h.defaultProvider != "" {
		return h.defaultProvider
	}
	switch {
	case h.openaiCfg.BaseURL != "":
		return "openai"
	case h.vertexCfg.BaseURL != "":
		return "vertex"
	case h.runwayCfg.BaseURL != "":
		return "runway"
	case h.falCfg.BaseURL != "":
		return "fal"
	default:
		return "openai"
	}
}

func (h *VideosHandler) resolveVertexToken(ctx context.Context) (string, error) {
	h.vertexTSMu.Lock()
	ts := h.vertexTS
	if ts == nil {
		defaultTS, err := google.DefaultTokenSource(ctx, vertexCloudScope)
		if err != nil {
			h.vertexTSMu.Unlock()
			return "", fmt.Errorf("initialize GCP ADC token source: %w", err)
		}
		ts = defaultTS
		h.vertexTS = ts
	}
	h.vertexTSMu.Unlock()
	tok, err := ts.Token()
	if err != nil {
		return "", fmt.Errorf("fetch GCP token: %w", err)
	}
	return tok.AccessToken, nil
}

func estimateVideoCostUSD(provider, model string, seconds int) float64 {
	if seconds <= 0 {
		seconds = 5
	}
	lower := strings.ToLower(model)
	perSec := 0.10
	switch provider {
	case "openai":
		if strings.Contains(lower, "pro") {
			perSec = 0.30
		} else {
			perSec = 0.10
		}
	case "vertex":
		if strings.Contains(lower, "veo-3") {
			perSec = 0.20
		} else {
			perSec = 0.15
		}
	case "runway":
		perSec = 0.05
	case "fal":
		perSec = 0.05
	}
	return cost.RoundUSD(perSec * float64(seconds))
}

func normalizeVideoStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "completed", "succeeded", "done", "ok":
		return "completed"
	case "failed", "error", "errored":
		return "failed"
	case "cancelled", "canceled":
		return "cancelled"
	case "in_progress", "running", "processing", "in_queue", "pending", "queued", "throttled":
		if strings.EqualFold(raw, "queued") || strings.EqualFold(raw, "in_queue") || strings.EqualFold(raw, "pending") {
			return "queued"
		}
		return "in_progress"
	default:
		if raw == "" {
			return "queued"
		}
		return strings.ToLower(raw)
	}
}

func (h *VideosHandler) handleCreateVideo(w http.ResponseWriter, r *http.Request) {
	var req createVideoRequest
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_prompt", "prompt is required")
		return
	}

	imageRef := strings.TrimSpace(req.InputReference)
	if imageRef == "" {
		imageRef = strings.TrimSpace(req.PromptImage)
	}
	if imageRef != "" && !strings.HasPrefix(strings.ToLower(imageRef), "data:") {
		if _, err := safenet.ValidateHTTPURL(imageRef, h.allowPrivate); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "blocked_url", "input_reference URL blocked by SSRF policy")
			return
		}
	}

	seconds := req.Seconds
	if seconds <= 0 {
		seconds = req.Duration
	}
	if seconds <= 0 {
		seconds = 5
	}

	provider := h.resolveProvider(req.Provider, req.Model)
	model := strings.TrimSpace(req.Model)
	if model == "" {
		switch provider {
		case "openai":
			model = "sora-2"
		case "vertex":
			model = "veo-3.0-generate-preview"
		case "runway":
			model = "gen4_turbo"
		case "fal":
			model = "fal-ai/kling-video/v2/master/text-to-video"
		}
	}

	caller := extractTenant(h.tenantExtractor, r)
	job := &store.VideoJobRecord{
		ID:          generateRandomID("vid"),
		TenantID:    caller.TenantID,
		OrgID:       caller.OrgID,
		TeamID:      caller.TeamID,
		KeyID:       caller.KeyID,
		Provider:    provider,
		Model:       model,
		Prompt:      prompt,
		Status:      "queued",
		Seconds:     seconds,
		Size:        strings.TrimSpace(req.Size),
		ContentType: "video/mp4",
		Metadata:    make(map[string]string),
	}
	for k, v := range req.Metadata {
		job.Metadata[k] = v
	}

	var err error
	switch provider {
	case "openai":
		err = h.submitOpenAIVideo(r.Context(), job, imageRef)
	case "vertex":
		err = h.submitVertexVideo(r.Context(), job, strings.TrimSpace(req.AspectRatio), imageRef)
	case "runway":
		err = h.submitRunwayVideo(r.Context(), job, strings.TrimSpace(req.AspectRatio), imageRef)
	case "fal":
		err = h.submitFalVideo(r.Context(), job, strings.TrimSpace(req.AspectRatio), imageRef)
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_provider", fmt.Sprintf("unsupported video provider %q", provider))
		return
	}
	if err != nil {
		if errors.Is(err, errVideoProviderNotConfigured) {
			writeAPIError(w, http.StatusServiceUnavailable, "server_error", "provider_not_configured", err.Error())
			return
		}
		writeAPIError(w, http.StatusBadGateway, "server_error", "upstream_error", err.Error())
		return
	}

	job.CostUSD = estimateVideoCostUSD(provider, model, seconds)
	if job.Status == "completed" {
		now := time.Now().UTC()
		job.CompletedAt = &now
	}

	if err := h.store.SaveVideoJob(r.Context(), job); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to save video job")
		return
	}

	emitSpend(r.Context(), h.spendHook, SpendEvent{
		Provider:  provider,
		Model:     model,
		Operation: "video_generation",
		CostUSD:   job.CostUSD,
		Tenant:    caller,
		Metadata:  map[string]string{"video_job_id": job.ID},
	})

	writeJSON(w, http.StatusOK, toVideoJobResponse(job))
}

var errVideoProviderNotConfigured = errors.New("video provider is not configured")

func (h *VideosHandler) submitOpenAIVideo(ctx context.Context, job *store.VideoJobRecord, imageRef string) error {
	if h.openaiCfg.BaseURL == "" {
		return fmt.Errorf("%w: openai", errVideoProviderNotConfigured)
	}
	endpoint := h.openaiCfg.BaseURL + "/v1/videos"
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		return fmt.Errorf("openai video URL blocked: %w", err)
	}
	payload := map[string]any{
		"model":   strings.TrimPrefix(job.Model, "openai/"),
		"prompt":  job.Prompt,
		"seconds": job.Seconds,
	}
	if job.Size != "" {
		payload["size"] = job.Size
	}
	if imageRef != "" {
		payload["input_reference"] = imageRef
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.openaiCfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.openaiCfg.APIKey)
	}

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("openai video request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("openai video upstream returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		ID       string `json:"id"`
		Status   string `json:"status"`
		Progress int    `json:"progress"`
		VideoURL string `json:"video_url"`
		URL      string `json:"url"`
		Error    *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode openai video response: %w", err)
	}
	job.UpstreamJobID = parsed.ID
	job.Status = normalizeVideoStatus(parsed.Status)
	job.Progress = parsed.Progress
	if parsed.VideoURL != "" {
		job.VideoURL = parsed.VideoURL
	} else if parsed.URL != "" {
		job.VideoURL = parsed.URL
	}
	if parsed.Error != nil {
		job.ErrorMsg = parsed.Error.Message
	}
	return nil
}

func (h *VideosHandler) submitVertexVideo(ctx context.Context, job *store.VideoJobRecord, aspectRatio, imageRef string) error {
	if h.vertexCfg.BaseURL == "" || strings.TrimSpace(h.vertexCfg.Project) == "" {
		return fmt.Errorf("%w: vertex", errVideoProviderNotConfigured)
	}
	modelName := strings.TrimPrefix(job.Model, "vertex/")
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:predictLongRunning",
		h.vertexCfg.BaseURL, url.PathEscape(h.vertexCfg.Project), url.PathEscape(h.vertexCfg.Location), url.PathEscape(modelName))
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		return fmt.Errorf("vertex video URL blocked: %w", err)
	}

	tok, err := h.resolveVertexToken(ctx)
	if err != nil {
		return err
	}

	instance := map[string]any{"prompt": job.Prompt}
	if imageRef != "" {
		instance["image"] = map[string]any{"gcsUri": imageRef}
	}
	params := map[string]any{
		"durationSeconds": job.Seconds,
		"sampleCount":     1,
	}
	if aspectRatio != "" {
		params["aspectRatio"] = aspectRatio
	}
	payload := map[string]any{
		"instances":  []any{instance},
		"parameters": params,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("vertex veo request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("vertex veo upstream returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Name string `json:"name"`
		Done bool   `json:"done"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode vertex veo response: %w", err)
	}
	job.UpstreamJobID = parsed.Name
	if parsed.Done {
		job.Status = "completed"
		job.Progress = 100
	} else {
		job.Status = "in_progress"
	}
	return nil
}

func (h *VideosHandler) submitRunwayVideo(ctx context.Context, job *store.VideoJobRecord, aspectRatio, imageRef string) error {
	if h.runwayCfg.BaseURL == "" {
		return fmt.Errorf("%w: runway", errVideoProviderNotConfigured)
	}
	path := "/v1/text_to_video"
	payload := map[string]any{
		"model":      strings.TrimPrefix(job.Model, "runway/"),
		"promptText": job.Prompt,
		"duration":   job.Seconds,
	}
	if imageRef != "" {
		path = "/v1/image_to_video"
		payload["promptImage"] = imageRef
	}
	if aspectRatio != "" {
		payload["ratio"] = aspectRatio
	} else if job.Size != "" {
		payload["ratio"] = strings.ReplaceAll(job.Size, "x", ":")
	}

	endpoint := h.runwayCfg.BaseURL + path
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		return fmt.Errorf("runway video URL blocked: %w", err)
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Runway-Version", h.runwayCfg.Version)
	if h.runwayCfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.runwayCfg.APIKey)
	}

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("runway video request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("runway upstream returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		ID     string   `json:"id"`
		Status string   `json:"status"`
		Output []string `json:"output"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode runway response: %w", err)
	}
	job.UpstreamJobID = parsed.ID
	job.Status = normalizeVideoStatus(parsed.Status)
	if len(parsed.Output) > 0 {
		job.VideoURL = parsed.Output[0]
	}
	return nil
}

func (h *VideosHandler) submitFalVideo(ctx context.Context, job *store.VideoJobRecord, aspectRatio, imageRef string) error {
	if h.falCfg.BaseURL == "" {
		return fmt.Errorf("%w: fal", errVideoProviderNotConfigured)
	}
	modelPath := strings.TrimLeft(strings.TrimPrefix(job.Model, "fal/"), "/")
	if modelPath == "" || strings.Contains(modelPath, "..") || strings.ContainsAny(modelPath, "?#\r\n") {
		return fmt.Errorf("invalid fal model path %q", job.Model)
	}
	endpoint := h.falCfg.BaseURL + "/" + modelPath
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		return fmt.Errorf("fal video URL blocked: %w", err)
	}

	payload := map[string]any{
		"prompt":   job.Prompt,
		"duration": job.Seconds,
	}
	if aspectRatio != "" {
		payload["aspect_ratio"] = aspectRatio
	}
	if imageRef != "" {
		payload["image_url"] = imageRef
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.falCfg.APIKey != "" {
		req.Header.Set("Authorization", "Key "+h.falCfg.APIKey)
	}

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("fal video request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("fal upstream returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		RequestID   string `json:"request_id"`
		Status      string `json:"status"`
		StatusURL   string `json:"status_url"`
		ResponseURL string `json:"response_url"`
		Video       *struct {
			URL         string `json:"url"`
			ContentType string `json:"content_type"`
		} `json:"video"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return fmt.Errorf("decode fal response: %w", err)
	}
	job.UpstreamJobID = parsed.RequestID
	job.Status = normalizeVideoStatus(parsed.Status)
	if parsed.StatusURL != "" {
		job.Metadata["fal_status_url"] = parsed.StatusURL
	}
	if parsed.ResponseURL != "" {
		job.Metadata["fal_response_url"] = parsed.ResponseURL
	}
	if parsed.Video != nil && parsed.Video.URL != "" {
		job.VideoURL = parsed.Video.URL
		if parsed.Video.ContentType != "" {
			job.ContentType = parsed.Video.ContentType
		}
		if job.Status == "queued" {
			job.Status = "completed"
			job.Progress = 100
		}
	}
	return nil
}

func (h *VideosHandler) getOwnedVideoJob(ctx context.Context, id string, caller TenantInfo) (*store.VideoJobRecord, int, error) {
	job, err := h.store.GetVideoJob(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("video job not found")
		}
		return nil, http.StatusInternalServerError, err
	}
	if !tenantCanAccess(job.TenantID, job.OrgID, caller) {
		return nil, http.StatusNotFound, errors.New("video job not found")
	}
	return job, http.StatusOK, nil
}

func (h *VideosHandler) handleListVideos(w http.ResponseWriter, r *http.Request) {
	caller := extractTenant(h.tenantExtractor, r)
	limit := parseLimitQuery(r, 50, 200)
	jobs, err := h.store.ListVideoJobs(r.Context(), caller.TenantID, limit)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list video jobs")
		return
	}
	data := make([]map[string]any, 0, len(jobs))
	for _, job := range jobs {
		if !tenantCanAccess(job.TenantID, job.OrgID, caller) {
			continue
		}
		data = append(data, toVideoJobResponse(job))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":   "list",
		"data":     data,
		"has_more": false,
	})
}

func (h *VideosHandler) handleGetVideo(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	job, status, err := h.getOwnedVideoJob(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	if job.Status != "completed" && job.Status != "failed" && job.Status != "cancelled" && job.UpstreamJobID != "" {
		if pollErr := h.pollUpstreamStatus(r.Context(), job); pollErr != nil {
			h.logger.Warn("video status poll failed", zap.String("job_id", job.ID), zap.String("provider", job.Provider), zap.Error(pollErr))
		} else {
			if job.Status == "completed" && job.CompletedAt == nil {
				now := time.Now().UTC()
				job.CompletedAt = &now
				job.Progress = 100
			}
			_ = h.store.SaveVideoJob(r.Context(), job)
		}
	}

	writeJSON(w, http.StatusOK, toVideoJobResponse(job))
}

func (h *VideosHandler) pollUpstreamStatus(ctx context.Context, job *store.VideoJobRecord) error {
	switch job.Provider {
	case "openai":
		if h.openaiCfg.BaseURL == "" {
			return nil
		}
		endpoint := h.openaiCfg.BaseURL + "/v1/videos/" + url.PathEscape(job.UpstreamJobID)
		if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
			return err
		}
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		if h.openaiCfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+h.openaiCfg.APIKey)
		}
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		resp, err := h.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("openai poll status %d", resp.StatusCode)
		}
		var parsed struct {
			Status   string `json:"status"`
			Progress int    `json:"progress"`
			VideoURL string `json:"video_url"`
			URL      string `json:"url"`
			Error    *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return err
		}
		job.Status = normalizeVideoStatus(parsed.Status)
		if parsed.Progress > 0 {
			job.Progress = parsed.Progress
		}
		if parsed.VideoURL != "" {
			job.VideoURL = parsed.VideoURL
		} else if parsed.URL != "" {
			job.VideoURL = parsed.URL
		}
		if parsed.Error != nil {
			job.ErrorMsg = parsed.Error.Message
		}
		return nil

	case "vertex":
		if h.vertexCfg.BaseURL == "" || h.vertexCfg.Project == "" {
			return nil
		}
		modelName := strings.TrimPrefix(job.Model, "vertex/")
		endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:fetchPredictOperation",
			h.vertexCfg.BaseURL, url.PathEscape(h.vertexCfg.Project), url.PathEscape(h.vertexCfg.Location), url.PathEscape(modelName))
		if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
			return err
		}
		tok, err := h.resolveVertexToken(ctx)
		if err != nil {
			return err
		}
		reqBody, err := json.Marshal(map[string]string{"operationName": job.UpstreamJobID})
		if err != nil {
			return err
		}
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		resp, err := h.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("vertex fetchPredictOperation status %d", resp.StatusCode)
		}
		var parsed struct {
			Done  bool `json:"done"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
			Response *struct {
				Videos []struct {
					GCSUri             string `json:"gcsUri"`
					URI                string `json:"uri"`
					MimeType           string `json:"mimeType"`
					BytesBase64Encoded string `json:"bytesBase64Encoded"`
				} `json:"videos"`
			} `json:"response"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return err
		}
		if parsed.Error != nil && parsed.Error.Message != "" {
			job.Status = "failed"
			job.ErrorMsg = parsed.Error.Message
			return nil
		}
		if parsed.Done {
			job.Status = "completed"
			job.Progress = 100
			if parsed.Response != nil && len(parsed.Response.Videos) > 0 {
				v := parsed.Response.Videos[0]
				if v.MimeType != "" {
					job.ContentType = v.MimeType
				}
				switch {
				case v.URI != "":
					job.VideoURL = v.URI
				case v.GCSUri != "":
					job.VideoURL = v.GCSUri
				case v.BytesBase64Encoded != "":
					mt := job.ContentType
					if mt == "" {
						mt = "video/mp4"
					}
					job.VideoURL = "data:" + mt + ";base64," + v.BytesBase64Encoded
				}
			}
		}
		return nil

	case "runway":
		if h.runwayCfg.BaseURL == "" {
			return nil
		}
		endpoint := h.runwayCfg.BaseURL + "/v1/tasks/" + url.PathEscape(job.UpstreamJobID)
		if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
			return err
		}
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Runway-Version", h.runwayCfg.Version)
		if h.runwayCfg.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+h.runwayCfg.APIKey)
		}
		// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		resp, err := h.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("runway poll status %d", resp.StatusCode)
		}
		var parsed struct {
			Status   string   `json:"status"`
			Progress float64  `json:"progress"`
			Output   []string `json:"output"`
			Failure  string   `json:"failure"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return err
		}
		job.Status = normalizeVideoStatus(parsed.Status)
		if parsed.Progress > 0 {
			if parsed.Progress <= 1.0 {
				job.Progress = int(parsed.Progress * 100)
			} else {
				job.Progress = int(parsed.Progress)
			}
		}
		if len(parsed.Output) > 0 {
			job.VideoURL = parsed.Output[0]
		}
		if parsed.Failure != "" {
			job.ErrorMsg = parsed.Failure
		}
		return nil

	case "fal":
		if h.falCfg.BaseURL == "" {
			return nil
		}
		statusURL := job.Metadata["fal_status_url"]
		if statusURL == "" {
			modelPath := strings.TrimLeft(strings.TrimPrefix(job.Model, "fal/"), "/")
			statusURL = fmt.Sprintf("%s/%s/requests/%s/status", h.falCfg.BaseURL, modelPath, url.PathEscape(job.UpstreamJobID))
		}
		if _, err := safenet.ValidateHTTPURL(statusURL, h.allowPrivate); err != nil {
			return err
		}
		// #nosec G704 -- statusURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, statusURL, nil)
		if err != nil {
			return err
		}
		if h.falCfg.APIKey != "" {
			req.Header.Set("Authorization", "Key "+h.falCfg.APIKey)
		}
		// #nosec G704 -- statusURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
		resp, err := h.httpClient.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
		if err != nil {
			return err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("fal poll status %d", resp.StatusCode)
		}
		var stParsed struct {
			Status      string `json:"status"`
			ResponseURL string `json:"response_url"`
		}
		if err := json.Unmarshal(body, &stParsed); err != nil {
			return err
		}
		job.Status = normalizeVideoStatus(stParsed.Status)
		if job.Status == "completed" {
			respURL := stParsed.ResponseURL
			if respURL == "" {
				respURL = job.Metadata["fal_response_url"]
			}
			if respURL == "" {
				modelPath := strings.TrimLeft(strings.TrimPrefix(job.Model, "fal/"), "/")
				respURL = fmt.Sprintf("%s/%s/requests/%s", h.falCfg.BaseURL, modelPath, url.PathEscape(job.UpstreamJobID))
			}
			if _, vErr := safenet.ValidateHTTPURL(respURL, h.allowPrivate); vErr == nil {
				// #nosec G704 -- respURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
				resReq, rErr := http.NewRequestWithContext(ctx, http.MethodGet, respURL, nil)
				if rErr == nil {
					if h.falCfg.APIKey != "" {
						resReq.Header.Set("Authorization", "Key "+h.falCfg.APIKey)
					}
					// #nosec G704 -- respURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
					if resResp, doErr := h.httpClient.Do(resReq); doErr == nil {
						defer func() { _ = resResp.Body.Close() }()
						if resBody, readErr := readBoundedRespBody(resResp.Body, defaultMaxHTTPRespBytes); readErr == nil && resResp.StatusCode >= 200 && resResp.StatusCode < 300 {
							var resParsed struct {
								Video *struct {
									URL         string `json:"url"`
									ContentType string `json:"content_type"`
								} `json:"video"`
							}
							if json.Unmarshal(resBody, &resParsed) == nil && resParsed.Video != nil {
								job.VideoURL = resParsed.Video.URL
								if resParsed.Video.ContentType != "" {
									job.ContentType = resParsed.Video.ContentType
								}
							}
						}
					}
				}
			}
		}
		return nil
	}
	return nil
}

func (h *VideosHandler) handleDeleteVideo(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	job, status, err := h.getOwnedVideoJob(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	// Best-effort upstream cancellation/deletion for providers that support it.
	if job.UpstreamJobID != "" {
		switch job.Provider {
		case "openai":
			if h.openaiCfg.BaseURL != "" {
				endpoint := h.openaiCfg.BaseURL + "/v1/videos/" + url.PathEscape(job.UpstreamJobID)
				if _, vErr := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); vErr == nil {
					if req, rErr := http.NewRequestWithContext(r.Context(), http.MethodDelete, endpoint, nil); rErr == nil {
						if h.openaiCfg.APIKey != "" {
							req.Header.Set("Authorization", "Bearer "+h.openaiCfg.APIKey)
						}
						// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
						if resp, doErr := h.httpClient.Do(req); doErr == nil {
							_ = resp.Body.Close()
						}
					}
				}
			}
		case "runway":
			if h.runwayCfg.BaseURL != "" {
				endpoint := h.runwayCfg.BaseURL + "/v1/tasks/" + url.PathEscape(job.UpstreamJobID)
				if _, vErr := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); vErr == nil {
					if req, rErr := http.NewRequestWithContext(r.Context(), http.MethodDelete, endpoint, nil); rErr == nil {
						req.Header.Set("X-Runway-Version", h.runwayCfg.Version)
						if h.runwayCfg.APIKey != "" {
							req.Header.Set("Authorization", "Bearer "+h.runwayCfg.APIKey)
						}
						// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
						if resp, doErr := h.httpClient.Do(req); doErr == nil {
							_ = resp.Body.Close()
						}
					}
				}
			}
		}
	}

	if err := h.store.DeleteVideoJob(r.Context(), id); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to delete video job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "video.deleted",
		"deleted": true,
	})
}

func (h *VideosHandler) handleVideoContent(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	job, status, err := h.getOwnedVideoJob(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	if job.VideoURL == "" && job.Status != "completed" && job.UpstreamJobID != "" {
		_ = h.pollUpstreamStatus(r.Context(), job)
		_ = h.store.SaveVideoJob(r.Context(), job)
	}

	// Handle inline data URI (e.g. Vertex Veo bytesBase64Encoded).
	if strings.HasPrefix(job.VideoURL, "data:") {
		comma := strings.Index(job.VideoURL, ",")
		if comma <= 0 {
			writeAPIError(w, http.StatusBadGateway, "server_error", "invalid_video_data", "Malformed inline video data")
			return
		}
		meta := job.VideoURL[len("data:"):comma]
		mt := job.ContentType
		if semi := strings.Index(meta, ";"); semi > 0 {
			mt = meta[:semi]
		}
		if mt == "" {
			mt = "video/mp4"
		}
		raw, decErr := base64.StdEncoding.DecodeString(job.VideoURL[comma+1:])
		if decErr != nil {
			writeAPIError(w, http.StatusBadGateway, "server_error", "decode_failed", "Failed to decode inline video content")
			return
		}
		w.Header().Set("Content-Type", mt)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}

	downloadURL := job.VideoURL
	var authHeader string
	if downloadURL == "" && job.Provider == "openai" && h.openaiCfg.BaseURL != "" && job.UpstreamJobID != "" {
		downloadURL = h.openaiCfg.BaseURL + "/v1/videos/" + url.PathEscape(job.UpstreamJobID) + "/content"
		if h.openaiCfg.APIKey != "" {
			authHeader = "Bearer " + h.openaiCfg.APIKey
		}
	}
	if downloadURL == "" {
		writeAPIError(w, http.StatusConflict, "invalid_request_error", "video_not_ready", "Video content is not yet available")
		return
	}

	if _, err := safenet.ValidateHTTPURL(downloadURL, h.allowPrivate); err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "blocked_url", "Video content URL blocked by SSRF policy")
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, downloadURL, nil)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "request_build_failed", "Failed to build video content request")
		return
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}

	// #nosec G704 -- downloadURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "download_failed", "Failed to download video content")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeAPIError(w, http.StatusBadGateway, "server_error", "upstream_error", fmt.Sprintf("Upstream video content returned %d", resp.StatusCode))
		return
	}

	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = job.ContentType
	}
	if ct == "" {
		ct = "video/mp4"
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, maxVideoContentBytes))
}

func toVideoJobResponse(job *store.VideoJobRecord) map[string]any {
	res := map[string]any{
		"id":         job.ID,
		"object":     "video",
		"provider":   job.Provider,
		"model":      job.Model,
		"prompt":     job.Prompt,
		"status":     job.Status,
		"progress":   job.Progress,
		"seconds":    job.Seconds,
		"cost_usd":   job.CostUSD,
		"created_at": job.CreatedAt.Unix(),
		"updated_at": job.UpdatedAt.Unix(),
	}
	if job.Size != "" {
		res["size"] = job.Size
	}
	if job.VideoURL != "" && !strings.HasPrefix(job.VideoURL, "data:") {
		res["video_url"] = job.VideoURL
	}
	if job.UpstreamJobID != "" {
		res["upstream_job_id"] = job.UpstreamJobID
	}
	if job.ErrorMsg != "" {
		res["error"] = map[string]string{"message": job.ErrorMsg}
	}
	if len(job.Metadata) > 0 {
		res["metadata"] = job.Metadata
	}
	if job.CompletedAt != nil {
		res["completed_at"] = job.CompletedAt.Unix()
	}
	return res
}
