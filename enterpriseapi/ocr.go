package enterpriseapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultOCRTimeout        = 90 * time.Second
	defaultMistralOCRBaseURL = "https://api.mistral.ai"
	defaultOCRVisionModel    = "gpt-4o"
	mistralOCRCostPerPageUSD = 0.001
)

// OCRConfig configures the /v1/ocr handler with native Mistral OCR routing and
// universal vision-LLM fallback via ChatFunc.
type OCRConfig struct {
	MistralBaseURL       string          `yaml:"mistral_base_url,omitempty" json:"mistral_base_url,omitempty"`
	MistralAPIKey        string          `yaml:"mistral_api_key,omitempty" json:"-"`
	Chat                 ChatFunc        `yaml:"-" json:"-"`
	DefaultVisionModel   string          `yaml:"default_vision_model,omitempty" json:"default_vision_model,omitempty"`
	AllowPrivateNetworks bool            `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration   `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	SpendHook            SpendHook       `yaml:"-" json:"-"`
	TenantExtractor      TenantExtractor `yaml:"-" json:"-"`
	Logger               *zap.Logger     `yaml:"-" json:"-"`
}

// OCRHandler handles Mistral-compatible POST /v1/ocr requests.
type OCRHandler struct {
	mistralBaseURL     string
	mistralAPIKey      string
	chat               ChatFunc
	defaultVisionModel string
	allowPrivate       bool
	httpClient         *http.Client
	spendHook          SpendHook
	tenantExtractor    TenantExtractor
	logger             *zap.Logger
}

// NewOCRHandler constructs a validated OCRHandler.
func NewOCRHandler(cfg OCRConfig) (*OCRHandler, error) {
	mistralBase := strings.TrimSpace(cfg.MistralBaseURL)
	mistralKey := strings.TrimSpace(cfg.MistralAPIKey)
	if mistralBase == "" && mistralKey != "" {
		mistralBase = defaultMistralOCRBaseURL
	}
	if mistralBase != "" {
		if _, err := safenet.ValidateHTTPURL(mistralBase, cfg.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("enterpriseapi/ocr: invalid mistral base_url: %w", err)
		}
		mistralBase = strings.TrimRight(mistralBase, "/")
	}

	visionModel := strings.TrimSpace(cfg.DefaultVisionModel)
	if visionModel == "" {
		visionModel = defaultOCRVisionModel
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultOCRTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &OCRHandler{
		mistralBaseURL:     mistralBase,
		mistralAPIKey:      mistralKey,
		chat:               cfg.Chat,
		defaultVisionModel: visionModel,
		allowPrivate:       cfg.AllowPrivateNetworks,
		httpClient:         safenet.SafeHTTPClient(timeout, cfg.AllowPrivateNetworks),
		spendHook:          cfg.SpendHook,
		tenantExtractor:    cfg.TenantExtractor,
		logger:             logger,
	}, nil
}

// RegisterRoutes mounts POST /v1/ocr on mux.
func (h *OCRHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/ocr", h)
}

// OCRDocument represents the Mistral-compatible document input descriptor.
type OCRDocument struct {
	Type        string `json:"type"`
	DocumentURL string `json:"document_url,omitempty"`
	ImageURL    string `json:"image_url,omitempty"`
	Base64      string `json:"base64,omitempty"`
	Data        string `json:"data,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	URL         string `json:"url,omitempty"`
}

// OCRRequest represents a Mistral-compatible POST /v1/ocr request payload.
type OCRRequest struct {
	Model              string      `json:"model"`
	Document           OCRDocument `json:"document"`
	Pages              []int       `json:"pages,omitempty"`
	IncludeImageBase64 bool        `json:"include_image_base64,omitempty"`
}

// OCRPage represents a single extracted page in markdown format.
type OCRPage struct {
	Index      int            `json:"index"`
	Markdown   string         `json:"markdown"`
	Images     []any          `json:"images,omitempty"`
	Dimensions map[string]any `json:"dimensions,omitempty"`
}

// OCRUsageInfo describes pages and tokens processed during OCR.
type OCRUsageInfo struct {
	PagesProcessed   int `json:"pages_processed"`
	DocSizeBytes     int `json:"doc_size_bytes,omitempty"`
	PromptTokens     int `json:"prompt_tokens,omitempty"`
	CompletionTokens int `json:"completion_tokens,omitempty"`
}

// OCRResponse represents the structured OCR output.
type OCRResponse struct {
	Model     string       `json:"model"`
	Pages     []OCRPage    `json:"pages"`
	UsageInfo OCRUsageInfo `json:"usage_info"`
}

// ServeHTTP executes POST /v1/ocr via native Mistral OCR or universal vision-LLM fallback.
func (h *OCRHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	var req OCRRequest
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	docType := strings.ToLower(strings.TrimSpace(req.Document.Type))
	if docType == "" {
		switch {
		case strings.TrimSpace(req.Document.DocumentURL) != "":
			docType = "document_url"
		case strings.TrimSpace(req.Document.ImageURL) != "":
			docType = "image_url"
		case strings.TrimSpace(req.Document.Base64) != "" || strings.TrimSpace(req.Document.Data) != "":
			docType = "base64"
		}
		req.Document.Type = docType
	}

	sourceURL, base64Data, mimeType, err := h.validateAndNormalizeDocument(req.Document)
	if err != nil {
		if errors.Is(err, safenet.ErrBlockedURL) || errors.Is(err, safenet.ErrBlockedIP) {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "blocked_url", "Document URL blocked by SSRF policy")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_document", err.Error())
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	model := strings.TrimSpace(req.Model)

	if strings.HasPrefix(strings.ToLower(model), "mistral-ocr") && h.mistralBaseURL != "" && h.mistralAPIKey != "" {
		h.handleMistralOCR(w, r, req, caller)
		return
	}

	h.handleVisionFallbackOCR(w, r, req, model, sourceURL, base64Data, mimeType, caller)
}

func (h *OCRHandler) validateAndNormalizeDocument(doc OCRDocument) (sourceURL, base64Data, mimeType string, err error) {
	docType := strings.ToLower(strings.TrimSpace(doc.Type))
	mimeType = strings.TrimSpace(doc.MimeType)
	if mimeType == "" {
		mimeType = "image/png"
	}

	switch docType {
	case "document_url":
		raw := strings.TrimSpace(doc.DocumentURL)
		if raw == "" {
			raw = strings.TrimSpace(doc.URL)
		}
		if raw == "" {
			return "", "", "", errors.New("document.document_url is required")
		}
		if !strings.HasPrefix(strings.ToLower(raw), "data:") {
			if _, vErr := safenet.ValidateHTTPURL(raw, h.allowPrivate); vErr != nil {
				return "", "", "", vErr
			}
		}
		return raw, "", mimeType, nil

	case "image_url":
		raw := strings.TrimSpace(doc.ImageURL)
		if raw == "" {
			raw = strings.TrimSpace(doc.URL)
		}
		if raw == "" {
			return "", "", "", errors.New("document.image_url is required")
		}
		if !strings.HasPrefix(strings.ToLower(raw), "data:") {
			if _, vErr := safenet.ValidateHTTPURL(raw, h.allowPrivate); vErr != nil {
				return "", "", "", vErr
			}
		}
		return raw, "", mimeType, nil

	case "base64":
		b64 := strings.TrimSpace(doc.Base64)
		if b64 == "" {
			b64 = strings.TrimSpace(doc.Data)
		}
		if b64 == "" {
			return "", "", "", errors.New("document.base64 is required")
		}
		return "", b64, mimeType, nil

	default:
		return "", "", "", fmt.Errorf("unsupported document.type %q (expected document_url, image_url, or base64)", doc.Type)
	}
}

func (h *OCRHandler) handleMistralOCR(w http.ResponseWriter, r *http.Request, req OCRRequest, caller TenantInfo) {
	endpoint := h.mistralBaseURL + "/v1/ocr"
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "blocked_url", "Mistral OCR endpoint blocked by SSRF policy")
		return
	}

	// Build Mistral-compatible document payload.
	mistralDoc := map[string]any{"type": req.Document.Type}
	switch strings.ToLower(req.Document.Type) {
	case "document_url":
		u := strings.TrimSpace(req.Document.DocumentURL)
		if u == "" {
			u = strings.TrimSpace(req.Document.URL)
		}
		mistralDoc["document_url"] = u
	case "image_url":
		u := strings.TrimSpace(req.Document.ImageURL)
		if u == "" {
			u = strings.TrimSpace(req.Document.URL)
		}
		mistralDoc["image_url"] = u
	case "base64":
		b64 := strings.TrimSpace(req.Document.Base64)
		if b64 == "" {
			b64 = strings.TrimSpace(req.Document.Data)
		}
		mt := strings.TrimSpace(req.Document.MimeType)
		if mt == "" {
			mt = "image/png"
		}
		mistralDoc["type"] = "image_url"
		mistralDoc["image_url"] = fmt.Sprintf("data:%s;base64,%s", mt, b64)
	}

	payload := map[string]any{
		"model":                req.Model,
		"document":             mistralDoc,
		"include_image_base64": req.IncludeImageBase64,
	}
	if len(req.Pages) > 0 {
		payload["pages"] = req.Pages
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "marshal_failed", "Failed to build Mistral OCR request")
		return
	}

	upReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "request_build_failed", "Failed to create Mistral OCR request")
		return
	}
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Authorization", "Bearer "+h.mistralAPIKey)

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(upReq)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "upstream_error", fmt.Sprintf("Mistral OCR request failed: %v", err))
		return
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "read_failed", "Failed to read Mistral OCR response")
		return
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		writeAPIError(w, http.StatusBadGateway, "server_error", "upstream_error", fmt.Sprintf("Mistral OCR returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody))))
		return
	}

	var parsed OCRResponse
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "decode_failed", "Failed to decode Mistral OCR response")
		return
	}
	if parsed.Model == "" {
		parsed.Model = req.Model
	}
	pagesCount := parsed.UsageInfo.PagesProcessed
	if pagesCount <= 0 {
		pagesCount = max(1, len(parsed.Pages))
		parsed.UsageInfo.PagesProcessed = pagesCount
	}

	costUSD := cost.RoundUSD(float64(pagesCount) * mistralOCRCostPerPageUSD)
	emitSpend(r.Context(), h.spendHook, SpendEvent{
		Provider:  "mistral",
		Model:     parsed.Model,
		Operation: "ocr",
		CostUSD:   costUSD,
		Tenant:    caller,
		Metadata:  map[string]string{"pages": fmt.Sprintf("%d", pagesCount)},
	})

	writeJSON(w, http.StatusOK, parsed)
}

func (h *OCRHandler) handleVisionFallbackOCR(
	w http.ResponseWriter,
	r *http.Request,
	req OCRRequest,
	model, sourceURL, base64Data, mimeType string,
	caller TenantInfo,
) {
	if h.chat == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "server_error", "ocr_not_configured", "Neither Mistral OCR nor ChatFunc vision fallback is configured")
		return
	}

	if model == "" || strings.HasPrefix(strings.ToLower(model), "mistral-ocr") {
		model = h.defaultVisionModel
	}

	var imgPart openai.Part
	if base64Data != "" {
		dataURL := base64Data
		if !strings.HasPrefix(strings.ToLower(dataURL), "data:") {
			dataURL = fmt.Sprintf("data:%s;base64,%s", mimeType, base64Data)
		}
		imgPart = openai.Part{
			Type:     "image_url",
			ImageURL: &openai.ImageURL{URL: dataURL, Detail: "high"},
		}
	} else {
		imgPart = openai.Part{
			Type:     "image_url",
			ImageURL: &openai.ImageURL{URL: sourceURL, Detail: "high"},
		}
	}

	instruction := "Extract all text, tables, headings, and layout structure from this document verbatim as clean GitHub-flavored Markdown. Output ONLY the extracted Markdown content without extra commentary."
	if len(req.Pages) > 0 {
		instruction += fmt.Sprintf(" Focus on requested page indices: %v. Separate multiple pages with a line containing exactly '--- PAGE BREAK ---'.", req.Pages)
	}
	instrCopy := instruction

	chatReq := &openai.ChatCompletionRequest{
		Model: model,
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					Parts: []openai.Part{
						{Type: "text", Text: &instrCopy},
						imgPart,
					},
				},
			},
		},
	}

	chatResp, err := h.chat(r.Context(), chatReq)
	if err != nil {
		writeAPIError(w, http.StatusBadGateway, "server_error", "vision_ocr_failed", fmt.Sprintf("Vision OCR fallback failed: %v", err))
		return
	}

	extracted := strings.TrimSpace(extractChatMessageText(chatResp))
	sections := splitOCRPages(extracted)
	pages := make([]OCRPage, 0, len(sections))
	for i, md := range sections {
		pageIdx := i
		if i < len(req.Pages) {
			pageIdx = req.Pages[i]
		}
		pages = append(pages, OCRPage{
			Index:    pageIdx,
			Markdown: md,
		})
	}

	usedModel := chatResp.Model
	if usedModel == "" {
		usedModel = model
	}

	costUSD := cost.RoundUSD(cost.CalculateChatCost(usedModel, chatResp.Usage))
	emitSpend(r.Context(), h.spendHook, SpendEvent{
		Provider:     "ocr_vision",
		Model:        usedModel,
		Operation:    "ocr",
		InputTokens:  int(chatResp.Usage.PromptTokens),
		OutputTokens: int(chatResp.Usage.CompletionTokens),
		CostUSD:      costUSD,
		Tenant:       caller,
	})

	writeJSON(w, http.StatusOK, OCRResponse{
		Model: usedModel,
		Pages: pages,
		UsageInfo: OCRUsageInfo{
			PagesProcessed:   len(pages),
			PromptTokens:     int(chatResp.Usage.PromptTokens),
			CompletionTokens: int(chatResp.Usage.CompletionTokens),
		},
	})
}

func splitOCRPages(markdown string) []string {
	if markdown == "" {
		return []string{""}
	}
	parts := strings.Split(markdown, "--- PAGE BREAK ---")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return []string{markdown}
	}
	return out
}
