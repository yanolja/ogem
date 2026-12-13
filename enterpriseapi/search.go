package enterpriseapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/utils/safenet"
)

const (
	defaultSearchTimeout       = 30 * time.Second
	defaultSearchMaxResults    = 10
	maxSearchResultsLimit      = 50
	defaultPerplexitySearchURL = "https://api.perplexity.ai/search"
	defaultTavilySearchURL     = "https://api.tavily.com/search"
	defaultExaSearchURL        = "https://api.exa.ai/search"
	defaultBraveSearchURL      = "https://api.search.brave.com/res/v1/web/search"
	defaultGeminiSearchBaseURL = "https://generativelanguage.googleapis.com"
	defaultGeminiSearchModel   = "gemini-2.5-flash"
	defaultSearchCostPerReqUSD = 0.005
)

// SearchBackendConfig configures a single web search provider backend.
type SearchBackendConfig struct {
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	APIKey  string `yaml:"api_key,omitempty" json:"-"`
	Model   string `yaml:"model,omitempty" json:"model,omitempty"`
}

// SearchConfig configures the unified POST /v1/search handler.
type SearchConfig struct {
	DefaultProvider      string              `yaml:"default_provider,omitempty" json:"default_provider,omitempty"`
	Perplexity           SearchBackendConfig `yaml:"perplexity,omitempty" json:"perplexity,omitempty"`
	Tavily               SearchBackendConfig `yaml:"tavily,omitempty" json:"tavily,omitempty"`
	Exa                  SearchBackendConfig `yaml:"exa,omitempty" json:"exa,omitempty"`
	Brave                SearchBackendConfig `yaml:"brave,omitempty" json:"brave,omitempty"`
	Gemini               SearchBackendConfig `yaml:"gemini,omitempty" json:"gemini,omitempty"`
	AllowPrivateNetworks bool                `yaml:"allow_private_networks,omitempty" json:"allow_private_networks,omitempty"`
	Timeout              time.Duration       `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	SpendHook            SpendHook           `yaml:"-" json:"-"`
	TenantExtractor      TenantExtractor     `yaml:"-" json:"-"`
	Logger               *zap.Logger         `yaml:"-" json:"-"`
}

// SearchHandler serves unified POST /v1/search across Perplexity, Tavily, Exa,
// Brave, and Gemini Google Search grounding backends.
type SearchHandler struct {
	defaultProvider string
	perplexity      SearchBackendConfig
	tavily          SearchBackendConfig
	exa             SearchBackendConfig
	brave           SearchBackendConfig
	gemini          SearchBackendConfig
	allowPrivate    bool
	httpClient      *http.Client
	spendHook       SpendHook
	tenantExtractor TenantExtractor
	logger          *zap.Logger
}

// SearchResult is a normalized search hit returned by POST /v1/search.
type SearchResult struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Snippet       string  `json:"snippet"`
	Score         float64 `json:"score,omitempty"`
	PublishedDate string  `json:"published_date,omitempty"`
}

// SearchResponse is the normalized envelope returned by POST /v1/search.
type SearchResponse struct {
	Object   string         `json:"object"`
	Query    string         `json:"query"`
	Provider string         `json:"provider"`
	Results  []SearchResult `json:"results"`
}

// NewSearchHandler validates backend endpoints and constructs a SearchHandler.
func NewSearchHandler(cfg SearchConfig) (*SearchHandler, error) {
	normalize := func(in SearchBackendConfig, defaultURL, name string) (SearchBackendConfig, error) {
		out := in
		out.BaseURL = strings.TrimSpace(out.BaseURL)
		out.APIKey = strings.TrimSpace(out.APIKey)
		out.Model = strings.TrimSpace(out.Model)
		if out.BaseURL == "" && out.APIKey != "" {
			out.BaseURL = defaultURL
		}
		if out.BaseURL != "" {
			if _, err := safenet.ValidateHTTPURL(out.BaseURL, cfg.AllowPrivateNetworks); err != nil {
				return SearchBackendConfig{}, fmt.Errorf("enterpriseapi/search: invalid %s base_url: %w", name, err)
			}
			out.BaseURL = strings.TrimRight(out.BaseURL, "/")
		}
		return out, nil
	}

	perplexity, err := normalize(cfg.Perplexity, defaultPerplexitySearchURL, "perplexity")
	if err != nil {
		return nil, err
	}
	tavily, err := normalize(cfg.Tavily, defaultTavilySearchURL, "tavily")
	if err != nil {
		return nil, err
	}
	exa, err := normalize(cfg.Exa, defaultExaSearchURL, "exa")
	if err != nil {
		return nil, err
	}
	brave, err := normalize(cfg.Brave, defaultBraveSearchURL, "brave")
	if err != nil {
		return nil, err
	}
	gemini, err := normalize(cfg.Gemini, defaultGeminiSearchBaseURL, "gemini")
	if err != nil {
		return nil, err
	}
	if gemini.Model == "" {
		gemini.Model = defaultGeminiSearchModel
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultSearchTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	return &SearchHandler{
		defaultProvider: strings.ToLower(strings.TrimSpace(cfg.DefaultProvider)),
		perplexity:      perplexity,
		tavily:          tavily,
		exa:             exa,
		brave:           brave,
		gemini:          gemini,
		allowPrivate:    cfg.AllowPrivateNetworks,
		httpClient:      safenet.SafeHTTPClient(timeout, cfg.AllowPrivateNetworks),
		spendHook:       cfg.SpendHook,
		tenantExtractor: cfg.TenantExtractor,
		logger:          logger,
	}, nil
}

// RegisterRoutes mounts POST /v1/search on mux.
func (h *SearchHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/search", h)
}

type searchRequest struct {
	Query              string   `json:"query"`
	Provider           string   `json:"provider"`
	MaxResults         int      `json:"max_results"`
	SearchDomainFilter []string `json:"search_domain_filter"`
}

func (h *SearchHandler) resolveProvider(explicit string) string {
	if p := strings.ToLower(strings.TrimSpace(explicit)); p != "" {
		return p
	}
	if h.defaultProvider != "" {
		return h.defaultProvider
	}
	switch {
	case h.perplexity.BaseURL != "":
		return "perplexity"
	case h.tavily.BaseURL != "":
		return "tavily"
	case h.exa.BaseURL != "":
		return "exa"
	case h.brave.BaseURL != "":
		return "brave"
	case h.gemini.BaseURL != "":
		return "gemini"
	default:
		return "perplexity"
	}
}

func splitDomainFilters(filters []string) (includeDomains, excludeDomains []string) {
	for _, raw := range filters {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		if strings.HasPrefix(d, "-") {
			if clean := normalizeDomain(strings.TrimPrefix(d, "-")); clean != "" {
				excludeDomains = append(excludeDomains, clean)
			}
		} else {
			if clean := normalizeDomain(d); clean != "" {
				includeDomains = append(includeDomains, clean)
			}
		}
	}
	return includeDomains, excludeDomains
}

func normalizeDomain(raw string) string {
	s := strings.TrimSpace(strings.ToLower(raw))
	s = strings.TrimPrefix(s, "https://")
	s = strings.TrimPrefix(s, "http://")
	if idx := strings.Index(s, "/"); idx >= 0 {
		s = s[:idx]
	}
	s = strings.TrimPrefix(s, "www.")
	return strings.Trim(s, ".")
}

func filterSearchResultsByDomain(results []SearchResult, includeDomains, excludeDomains []string, maxResults int) []SearchResult {
	if len(includeDomains) == 0 && len(excludeDomains) == 0 {
		if len(results) > maxResults {
			return results[:maxResults]
		}
		return results
	}

	matchesDomain := func(host, domain string) bool {
		return host == domain || strings.HasSuffix(host, "."+domain)
	}

	out := make([]SearchResult, 0, min(len(results), maxResults))
	for _, res := range results {
		u, err := url.Parse(res.URL)
		host := ""
		if err == nil {
			host = strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
		}
		excluded := false
		for _, ex := range excludeDomains {
			if host != "" && matchesDomain(host, ex) {
				excluded = true
				break
			}
		}
		if excluded {
			continue
		}
		if len(includeDomains) > 0 {
			included := false
			for _, inc := range includeDomains {
				if host != "" && matchesDomain(host, inc) {
					included = true
					break
				}
			}
			if !included {
				continue
			}
		}
		out = append(out, res)
		if len(out) >= maxResults {
			break
		}
	}
	return out
}

// ServeHTTP executes unified web search across the requested or default backend.
func (h *SearchHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	var req searchRequest
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_query", "query is required")
		return
	}

	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = defaultSearchMaxResults
	}
	if maxResults > maxSearchResultsLimit {
		maxResults = maxSearchResultsLimit
	}

	includeDomains, excludeDomains := splitDomainFilters(req.SearchDomainFilter)
	provider := h.resolveProvider(req.Provider)

	var (
		results []SearchResult
		err     error
	)
	switch provider {
	case "perplexity":
		results, err = h.searchPerplexity(r.Context(), query, maxResults, req.SearchDomainFilter)
	case "tavily":
		results, err = h.searchTavily(r.Context(), query, maxResults, includeDomains, excludeDomains)
	case "exa":
		results, err = h.searchExa(r.Context(), query, maxResults, includeDomains, excludeDomains)
	case "brave":
		results, err = h.searchBrave(r.Context(), query, maxResults, includeDomains, excludeDomains)
	case "gemini":
		results, err = h.searchGemini(r.Context(), query, maxResults)
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "unsupported_provider", fmt.Sprintf("unsupported search provider %q", provider))
		return
	}
	if err != nil {
		if errors.Is(err, errSearchProviderNotConfigured) {
			writeAPIError(w, http.StatusServiceUnavailable, "server_error", "provider_not_configured", err.Error())
			return
		}
		writeAPIError(w, http.StatusBadGateway, "server_error", "search_failed", err.Error())
		return
	}

	results = filterSearchResultsByDomain(results, includeDomains, excludeDomains, maxResults)
	if results == nil {
		results = []SearchResult{}
	}

	caller := extractTenant(h.tenantExtractor, r)
	emitSpend(r.Context(), h.spendHook, SpendEvent{
		Provider:  provider,
		Model:     provider + "-search",
		Operation: "search",
		CostUSD:   cost.RoundUSD(defaultSearchCostPerReqUSD),
		Tenant:    caller,
		Metadata:  map[string]string{"result_count": strconv.Itoa(len(results))},
	})

	writeJSON(w, http.StatusOK, SearchResponse{
		Object:   "list",
		Query:    query,
		Provider: provider,
		Results:  results,
	})
}

var errSearchProviderNotConfigured = errors.New("search provider is not configured")

func (h *SearchHandler) searchPerplexity(ctx context.Context, query string, maxResults int, domainFilter []string) ([]SearchResult, error) {
	if h.perplexity.BaseURL == "" {
		return nil, fmt.Errorf("%w: perplexity", errSearchProviderNotConfigured)
	}
	if _, err := safenet.ValidateHTTPURL(h.perplexity.BaseURL, h.allowPrivate); err != nil {
		return nil, err
	}
	payload := map[string]any{
		"query":       query,
		"max_results": maxResults,
	}
	if len(domainFilter) > 0 {
		payload["search_domain_filter"] = domainFilter
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.perplexity.BaseURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.perplexity.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.perplexity.APIKey)
	}

	// #nosec G704 -- BaseURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("perplexity search failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("perplexity returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Results []struct {
			Title       string  `json:"title"`
			URL         string  `json:"url"`
			Snippet     string  `json:"snippet"`
			Date        string  `json:"date"`
			LastUpdated string  `json:"last_updated"`
			Score       float64 `json:"score"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode perplexity response: %w", err)
	}
	out := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		pubDate := r.Date
		if pubDate == "" {
			pubDate = r.LastUpdated
		}
		out = append(out, SearchResult{
			Title:         r.Title,
			URL:           r.URL,
			Snippet:       r.Snippet,
			Score:         r.Score,
			PublishedDate: pubDate,
		})
	}
	return out, nil
}

func (h *SearchHandler) searchTavily(ctx context.Context, query string, maxResults int, includeDomains, excludeDomains []string) ([]SearchResult, error) {
	if h.tavily.BaseURL == "" {
		return nil, fmt.Errorf("%w: tavily", errSearchProviderNotConfigured)
	}
	if _, err := safenet.ValidateHTTPURL(h.tavily.BaseURL, h.allowPrivate); err != nil {
		return nil, err
	}
	payload := map[string]any{
		"query":       query,
		"max_results": maxResults,
	}
	if h.tavily.APIKey != "" {
		payload["api_key"] = h.tavily.APIKey
	}
	if len(includeDomains) > 0 {
		payload["include_domains"] = includeDomains
	}
	if len(excludeDomains) > 0 {
		payload["exclude_domains"] = excludeDomains
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.tavily.BaseURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.tavily.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+h.tavily.APIKey)
	}

	// #nosec G704 -- BaseURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tavily search failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("tavily returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Content       string  `json:"content"`
			Score         float64 `json:"score"`
			PublishedDate string  `json:"published_date"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode tavily response: %w", err)
	}
	out := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		out = append(out, SearchResult{
			Title:         r.Title,
			URL:           r.URL,
			Snippet:       r.Content,
			Score:         r.Score,
			PublishedDate: r.PublishedDate,
		})
	}
	return out, nil
}

func (h *SearchHandler) searchExa(ctx context.Context, query string, maxResults int, includeDomains, excludeDomains []string) ([]SearchResult, error) {
	if h.exa.BaseURL == "" {
		return nil, fmt.Errorf("%w: exa", errSearchProviderNotConfigured)
	}
	if _, err := safenet.ValidateHTTPURL(h.exa.BaseURL, h.allowPrivate); err != nil {
		return nil, err
	}
	payload := map[string]any{
		"query":      query,
		"numResults": maxResults,
		"contents": map[string]any{
			"text": map[string]any{"maxCharacters": 1000},
		},
	}
	if len(includeDomains) > 0 {
		payload["includeDomains"] = includeDomains
	}
	if len(excludeDomains) > 0 {
		payload["excludeDomains"] = excludeDomains
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.exa.BaseURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.exa.APIKey != "" {
		req.Header.Set("x-api-key", h.exa.APIKey)
	}

	// #nosec G704 -- BaseURL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("exa search failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("exa returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Results []struct {
			Title         string  `json:"title"`
			URL           string  `json:"url"`
			Text          string  `json:"text"`
			Snippet       string  `json:"snippet"`
			Score         float64 `json:"score"`
			PublishedDate string  `json:"publishedDate"`
		} `json:"results"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode exa response: %w", err)
	}
	out := make([]SearchResult, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		snippet := r.Text
		if snippet == "" {
			snippet = r.Snippet
		}
		out = append(out, SearchResult{
			Title:         r.Title,
			URL:           r.URL,
			Snippet:       snippet,
			Score:         r.Score,
			PublishedDate: r.PublishedDate,
		})
	}
	return out, nil
}

func (h *SearchHandler) searchBrave(ctx context.Context, query string, maxResults int, includeDomains, excludeDomains []string) ([]SearchResult, error) {
	if h.brave.BaseURL == "" {
		return nil, fmt.Errorf("%w: brave", errSearchProviderNotConfigured)
	}
	u, err := safenet.ValidateHTTPURL(h.brave.BaseURL, h.allowPrivate)
	if err != nil {
		return nil, err
	}

	effectiveQuery := query
	if len(includeDomains) == 1 {
		effectiveQuery += " site:" + includeDomains[0]
	}
	for _, ex := range excludeDomains {
		effectiveQuery += " -site:" + ex
	}

	q := u.Query()
	q.Set("q", effectiveQuery)
	q.Set("count", strconv.Itoa(min(maxResults, 20)))
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if h.brave.APIKey != "" {
		req.Header.Set("X-Subscription-Token", h.brave.APIKey)
	}

	// #nosec G704 -- URL validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("brave search failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("brave returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Web *struct {
			Results []struct {
				Title       string `json:"title"`
				URL         string `json:"url"`
				Description string `json:"description"`
				PageAge     string `json:"page_age"`
				Age         string `json:"age"`
			} `json:"results"`
		} `json:"web"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode brave response: %w", err)
	}
	if parsed.Web == nil {
		return nil, nil
	}
	out := make([]SearchResult, 0, len(parsed.Web.Results))
	for i, r := range parsed.Web.Results {
		pubDate := r.PageAge
		if pubDate == "" {
			pubDate = r.Age
		}
		score := 1.0 / float64(i+1)
		out = append(out, SearchResult{
			Title:         r.Title,
			URL:           r.URL,
			Snippet:       r.Description,
			Score:         score,
			PublishedDate: pubDate,
		})
	}
	return out, nil
}

func (h *SearchHandler) searchGemini(ctx context.Context, query string, maxResults int) ([]SearchResult, error) {
	if h.gemini.BaseURL == "" {
		return nil, fmt.Errorf("%w: gemini", errSearchProviderNotConfigured)
	}
	endpoint := h.gemini.BaseURL
	if !strings.Contains(endpoint, ":generateContent") {
		endpoint = fmt.Sprintf("%s/v1beta/models/%s:generateContent", endpoint, url.PathEscape(h.gemini.Model))
	}
	if _, err := safenet.ValidateHTTPURL(endpoint, h.allowPrivate); err != nil {
		return nil, err
	}

	payload := map[string]any{
		"contents": []map[string]any{
			{
				"role":  "user",
				"parts": []map[string]string{{"text": query}},
			},
		},
		"tools": []map[string]any{
			{"google_search": map[string]any{}},
		},
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if h.gemini.APIKey != "" {
		req.Header.Set("x-goog-api-key", h.gemini.APIKey)
	}

	// #nosec G704 -- endpoint validated via safenet.ValidateHTTPURL and executed over safenet.SafeHTTPClient
	resp, err := h.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gemini search grounding failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := readBoundedRespBody(resp.Body, defaultMaxHTTPRespBytes)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gemini returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}

	var parsed struct {
		Candidates []struct {
			Content *struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
			GroundingMetadata *struct {
				GroundingChunks []struct {
					Web *struct {
						URI   string `json:"uri"`
						Title string `json:"title"`
					} `json:"web"`
				} `json:"groundingChunks"`
				GroundingSupports []struct {
					Segment *struct {
						Text string `json:"text"`
					} `json:"segment"`
					GroundingChunkIndices []int     `json:"groundingChunkIndices"`
					ConfidenceScores      []float64 `json:"confidenceScores"`
				} `json:"groundingSupports"`
			} `json:"groundingMetadata"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("decode gemini grounding response: %w", err)
	}
	if len(parsed.Candidates) == 0 {
		return nil, nil
	}

	cand := parsed.Candidates[0]
	var summaryText strings.Builder
	if cand.Content != nil {
		for _, p := range cand.Content.Parts {
			if p.Text != "" {
				if summaryText.Len() > 0 {
					summaryText.WriteByte('\n')
				}
				summaryText.WriteString(p.Text)
			}
		}
	}

	if cand.GroundingMetadata == nil || len(cand.GroundingMetadata.GroundingChunks) == 0 {
		if summaryText.Len() > 0 {
			return []SearchResult{{
				Title:   query,
				Snippet: summaryText.String(),
				Score:   1.0,
			}}, nil
		}
		return nil, nil
	}

	snippetsByChunk := make(map[int][]string)
	scoresByChunk := make(map[int]float64)
	for _, sup := range cand.GroundingMetadata.GroundingSupports {
		segText := ""
		if sup.Segment != nil {
			segText = strings.TrimSpace(sup.Segment.Text)
		}
		for i, chunkIdx := range sup.GroundingChunkIndices {
			if segText != "" {
				snippetsByChunk[chunkIdx] = append(snippetsByChunk[chunkIdx], segText)
			}
			if i < len(sup.ConfidenceScores) && sup.ConfidenceScores[i] > scoresByChunk[chunkIdx] {
				scoresByChunk[chunkIdx] = sup.ConfidenceScores[i]
			}
		}
	}

	out := make([]SearchResult, 0, min(len(cand.GroundingMetadata.GroundingChunks), maxResults))
	for idx, ch := range cand.GroundingMetadata.GroundingChunks {
		if ch.Web == nil || ch.Web.URI == "" {
			continue
		}
		snippet := strings.Join(snippetsByChunk[idx], " ")
		if snippet == "" {
			snippet = summaryText.String()
		}
		score := scoresByChunk[idx]
		if score == 0 {
			score = 1.0 / float64(idx+1)
		}
		out = append(out, SearchResult{
			Title:   ch.Web.Title,
			URL:     ch.Web.URI,
			Snippet: snippet,
			Score:   score,
		})
		if len(out) >= maxResults {
			break
		}
	}
	return out, nil
}
