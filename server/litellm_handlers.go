package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/goccy/go-json"

	"github.com/yanolja/ogem"
	"github.com/yanolja/ogem/admin"
	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/files"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/protocol"
	"github.com/yanolja/ogem/provider"
	"github.com/yanolja/ogem/provider/compat"
	"github.com/yanolja/ogem/routing"
	"github.com/yanolja/ogem/security"
)

type anthropicModelInfo struct {
	ID             string `json:"id"`
	Type           string `json:"type"`
	DisplayName    string `json:"display_name"`
	CreatedAt      string `json:"created_at"`
	MaxInputTokens int    `json:"max_input_tokens,omitempty"`
	MaxTokens      int    `json:"max_tokens,omitempty"`
}

type anthropicModelListResponse struct {
	Data    []anthropicModelInfo `json:"data"`
	FirstID *string              `json:"first_id"`
	LastID  *string              `json:"last_id"`
	HasMore bool                 `json:"has_more"`
}

func toAnthropicModelInfo(m openai.ModelObject) anthropicModelInfo {
	created := time.Unix(m.Created, 0).UTC().Format(time.RFC3339)
	return anthropicModelInfo{
		ID:             m.ID,
		Type:           "model",
		DisplayName:    m.ID,
		CreatedAt:      created,
		MaxInputTokens: m.ContextLength,
		MaxTokens:      m.MaxOutputTokens,
	}
}

func isAnthropicModelsRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("anthropic-version")) != ""
}

// HandleListModels implements GET /v1/models (OpenAI, Anthropic when anthropic-version
// header is present, and OpenRouter when arriving via /api/v1/models) with tenant-scoped
// model allowlist filtering.
func (s *ModelProxy) HandleListModels(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	isAnthropic := isAnthropicModelsRequest(httpRequest)
	if isAnthropic {
		setAnthropicRequestIDHeader(httpResponse, httpRequest)
	}
	if httpRequest.Method != http.MethodGet {
		if isAnthropic {
			protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
			return
		}
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	if !isAnthropic && IsOpenRouterPrefix(httpRequest.Context()) {
		s.handleOpenRouterListModels(httpResponse, httpRequest)
		return
	}

	vk, hasVK := auth.IdentityFromContext(httpRequest.Context()).VirtualKeyReadOnly()

	models := s.enumerateConfiguredModels()
	filtered := make([]openai.ModelObject, 0, len(models))
	for _, m := range models {
		if hasVK && !virtualKeyAllowsModel(vk, m.ID, m.OwnedBy) {
			continue
		}
		filtered = append(filtered, m)
	}

	if isAnthropic {
		q := httpRequest.URL.Query()
		limit := 20
		if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 {
				protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "limit must be a positive integer")
				return
			}
			if parsed > 1000 {
				parsed = 1000
			}
			limit = parsed
		}
		afterID := strings.TrimSpace(q.Get("after_id"))
		beforeID := strings.TrimSpace(q.Get("before_id"))

		window := filtered
		if afterID != "" {
			foundIdx := -1
			for i, m := range window {
				if m.ID == afterID {
					foundIdx = i
					break
				}
			}
			if foundIdx >= 0 {
				window = window[foundIdx+1:]
			} else {
				window = nil
			}
		}
		if beforeID != "" {
			foundIdx := -1
			for i, m := range window {
				if m.ID == beforeID {
					foundIdx = i
					break
				}
			}
			if foundIdx >= 0 {
				window = window[:foundIdx]
			} else {
				window = nil
			}
		}

		hasMore := false
		if len(window) > limit {
			if beforeID != "" && afterID == "" {
				window = window[len(window)-limit:]
			} else {
				window = window[:limit]
			}
			hasMore = true
		}

		data := make([]anthropicModelInfo, 0, len(window))
		for _, m := range window {
			data = append(data, toAnthropicModelInfo(m))
		}
		var firstID, lastID *string
		if len(data) > 0 {
			f := data[0].ID
			l := data[len(data)-1].ID
			firstID = &f
			lastID = &l
		}
		if err := writeJSON(httpResponse, anthropicModelListResponse{
			Data:    data,
			FirstID: firstID,
			LastID:  lastID,
			HasMore: hasMore,
		}); err != nil {
			s.logger.Errorw("Failed to encode Anthropic model list response", "error", err)
		}
		return
	}

	if err := writeJSON(httpResponse, openai.ModelListResponse{
		Object: "list",
		Data:   filtered,
	}); err != nil {
		s.logger.Errorw("Failed to encode model list response", "error", err)
	}
}

// HandleGetModel implements GET /v1/models/{id} with tenant-scoped model allowlist
// enforcement and Anthropic format parity when anthropic-version header is set.
func (s *ModelProxy) HandleGetModel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	isAnthropic := isAnthropicModelsRequest(httpRequest)
	if isAnthropic {
		setAnthropicRequestIDHeader(httpResponse, httpRequest)
	}
	if httpRequest.Method != http.MethodGet {
		if isAnthropic {
			protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
			return
		}
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	rawID := strings.TrimPrefix(httpRequest.URL.Path, "/v1/models/")
	if decoded, err := url.PathUnescape(rawID); err == nil {
		rawID = decoded
	}
	modelID := strings.TrimSpace(rawID)
	if modelID == "" {
		if isAnthropic {
			protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "Model ID is required")
			return
		}
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model_id", "Model ID is required")
		return
	}

	modelObj, found := s.findConfiguredModel(modelID)
	if !found {
		if isAnthropic {
			protocol.WriteAnthropicError(httpResponse, http.StatusNotFound, "not_found_error", fmt.Sprintf("Model %q not found", modelID))
			return
		}
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
		return
	}

	if vk, ok := auth.IdentityFromContext(httpRequest.Context()).VirtualKeyReadOnly(); ok {
		if !virtualKeyAllowsModel(vk, modelObj.ID, modelObj.OwnedBy) && !virtualKeyAllowsModel(vk, modelID, modelObj.OwnedBy) {
			if isAnthropic {
				protocol.WriteAnthropicError(httpResponse, http.StatusNotFound, "not_found_error", fmt.Sprintf("Model %q not found", modelID))
				return
			}
			protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "model_not_found", fmt.Sprintf("Model %q not found", modelID))
			return
		}
	}

	if isAnthropic {
		if err := writeJSON(httpResponse, toAnthropicModelInfo(modelObj)); err != nil {
			s.logger.Errorw("Failed to encode Anthropic model object response", "error", err)
		}
		return
	}

	if err := writeJSON(httpResponse, modelObj); err != nil {
		s.logger.Errorw("Failed to encode model object response", "error", err)
	}
}

// ProviderCatalogEntry describes a built-in native, preset, or custom provider
// returned by GET /v1/providers without exposing secrets, custom headers, or internal base URLs.
type ProviderCatalogEntry struct {
	Name         string              `json:"name"`
	Slug         string              `json:"slug"`
	Description  string              `json:"description,omitempty"`
	Type         string              `json:"type"`
	Category     string              `json:"category"`
	Configured   bool                `json:"configured"`
	ZDR          bool                `json:"zdr"`
	Capabilities compat.Capabilities `json:"capabilities"`
}

// ProviderListResponse is the JSON envelope returned by GET /v1/providers.
type ProviderListResponse struct {
	Object      string                 `json:"object"`
	Total       int                    `json:"total"`
	NativeCount int                    `json:"native_count"`
	PresetCount int                    `json:"preset_count"`
	Data        []ProviderCatalogEntry `json:"data"`
}

type nativeProviderDef struct {
	name         string
	description  string
	category     compat.Category
	zdr          bool
	capabilities compat.Capabilities
}

// nativeProviderCatalog enumerates all 17 first-party native providers wired in newEndpoint.
var nativeProviderCatalog = []nativeProviderDef{
	{
		name:         "openai",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true},
	},
	{
		name:         "azure",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true, TextCompletions: true},
	},
	{
		name:         "claude",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true},
	},
	{
		name:         "studio",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	},
	{
		name:         "vertex",
		description:  "Google Vertex AI (Gemini & Claude)",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	},
	{
		name:         "modelgarden",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true},
	},
	{
		name:         "bedrock",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	},
	{
		name:         "cohere",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Rerank: true},
	},
	{
		name:         "groq",
		category:     compat.CategoryInference,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Audio: true},
	},
	{
		name:         "mistral",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Audio: true},
	},
	{
		name:         "xai",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true},
	},
	{
		name:         "openrouter",
		category:     compat.CategoryAggregator,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true},
	},
	{
		name:         "huggingface",
		category:     compat.CategoryInference,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true, Images: true, Audio: true},
	},
	{
		name:         "elevenlabs",
		category:     compat.CategoryInference,
		capabilities: compat.Capabilities{Audio: true},
	},
	{
		name:         "deepgram",
		category:     compat.CategoryInference,
		capabilities: compat.Capabilities{Audio: true},
	},
	{
		name:         "bfl",
		category:     compat.CategoryInference,
		capabilities: compat.Capabilities{Images: true},
	},
	{
		name:         "watsonx",
		category:     compat.CategoryEnterprise,
		capabilities: compat.Capabilities{Chat: true, Stream: true, Embeddings: true},
	},
}

func parseProviderCategoryFilter(raw string) (string, bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return "", true
	}
	switch trimmed {
	case compat.CategoryEnterprise.String(),
		compat.CategoryInference.String(),
		compat.CategoryAggregator.String(),
		compat.CategoryRegional.String(),
		compat.CategoryLocal.String(),
		"native",
		"custom":
		return trimmed, true
	default:
		return "", false
	}
}

func parseProviderConfiguredFilter(raw string) (wantConfigured bool, active bool, ok bool) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return false, false, true
	}
	switch trimmed {
	case "true":
		return true, true, true
	case "false":
		return false, true, true
	default:
		return false, false, false
	}
}

type activeProviderState struct {
	configured bool
	zdr        bool
	accounts   int
}

func (s *ModelProxy) snapshotActiveProviders() map[string]activeProviderState {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	active := make(map[string]activeProviderState, len(s.endpoints))
	for _, ep := range s.endpoints {
		if ep == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(ep.Provider()))
		if name == "" {
			continue
		}
		epZDR := isEndpointZDR(ep)
		acctDelta := 1
		if compatEP, ok := unwrapEndpoint(ep).(*compat.Endpoint); ok {
			if n := len(compatEP.KeyPoolSnapshot()); n > 0 {
				acctDelta = n
			}
		} else if poolEP, ok := unwrapEndpoint(ep).(*provider.CredentialPoolEndpoint); ok {
			if n := len(poolEP.Snapshot()); n > 0 {
				acctDelta = n
			}
		}
		if prev, exists := active[name]; exists {
			prev.zdr = prev.zdr && epZDR
			prev.accounts += acctDelta
			active[name] = prev
		} else {
			active[name] = activeProviderState{
				configured: true,
				zdr:        epZDR,
				accounts:   acctDelta,
			}
		}
	}
	return active
}

// CatalogProviderSummaries returns sorted non-sensitive summaries for all 137
// built-in providers (17 native + 120 OpenAI-compatible presets) annotated with
// optional per-provider account counts (counts > 0 mark Configured = true).
func CatalogProviderSummaries(accountCounts map[string]int) []admin.ProviderSummary {
	presets := compat.AllPresets()
	out := make([]admin.ProviderSummary, 0, len(nativeProviderCatalog)+len(presets))

	for _, def := range nativeProviderCatalog {
		accts := accountCounts[def.name]
		out = append(out, admin.ProviderSummary{
			Name:       def.name,
			Type:       "native",
			Category:   def.category.String(),
			Configured: accts > 0,
			ZDR:        def.zdr,
			Accounts:   accts,
		})
	}
	for _, preset := range presets {
		accts := accountCounts[preset.Name]
		out = append(out, admin.ProviderSummary{
			Name:       preset.Name,
			Type:       "preset",
			Category:   preset.Category.String(),
			Configured: accts > 0,
			ZDR:        preset.ZeroDataRetention,
			Accounts:   accts,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// ProviderSummaries implements admin.ProviderCatalogProvider returning all 137
// built-in providers (17 native + 120 compat presets) with live Configured, ZDR,
// and Accounts counts. Never exposes raw API keys or base URLs.
func (s *ModelProxy) ProviderSummaries() []admin.ProviderSummary {
	active := s.snapshotActiveProviders()
	presets := compat.AllPresets()
	out := make([]admin.ProviderSummary, 0, len(nativeProviderCatalog)+len(presets))

	for _, def := range nativeProviderCatalog {
		st := active[def.name]
		zdr := def.zdr
		if st.configured {
			zdr = st.zdr
		}
		out = append(out, admin.ProviderSummary{
			Name:       def.name,
			Type:       "native",
			Category:   def.category.String(),
			Configured: st.configured,
			ZDR:        zdr,
			Accounts:   st.accounts,
		})
	}
	for _, preset := range presets {
		st := active[preset.Name]
		zdr := preset.ZeroDataRetention
		if st.configured {
			zdr = st.zdr
		}
		out = append(out, admin.ProviderSummary{
			Name:       preset.Name,
			Type:       "preset",
			Category:   preset.Category.String(),
			Configured: st.configured,
			ZDR:        zdr,
			Accounts:   st.accounts,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Name < out[j].Name
	})
	return out
}

// HandleListProviders implements GET /v1/providers returning the sorted catalog
// of all 17 built-in native providers and 120 OpenAI-compatible presets.
// Never exposes API keys, custom headers, or internal base URLs.
func (s *ModelProxy) HandleListProviders(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	q := httpRequest.URL.Query()
	categoryFilter, validCat := parseProviderCategoryFilter(q.Get("category"))
	if !validCat {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_category", "Invalid category filter; expected enterprise, inference, aggregator, regional, or local")
		return
	}
	wantConfigured, filterConfigured, validCfg := parseProviderConfiguredFilter(q.Get("configured"))
	if !validCfg {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_configured_filter", "Invalid configured filter; expected true or false")
		return
	}

	active := s.snapshotActiveProviders()
	presets := compat.AllPresets()
	entries := make([]ProviderCatalogEntry, 0, len(nativeProviderCatalog)+len(presets))
	nativeCount := 0
	presetCount := 0

	appendIfMatched := func(entry ProviderCatalogEntry) {
		if categoryFilter != "" {
			switch categoryFilter {
			case "native":
				if entry.Type != "native" {
					return
				}
			case "custom":
				if entry.Type != "custom" {
					return
				}
			default:
				if entry.Category != categoryFilter {
					return
				}
			}
		}
		if filterConfigured && entry.Configured != wantConfigured {
			return
		}
		entries = append(entries, entry)
		switch entry.Type {
		case "native":
			nativeCount++
		case "preset":
			presetCount++
		}
	}

	known := make(map[string]struct{}, len(nativeProviderCatalog)+len(presets))
	for _, def := range nativeProviderCatalog {
		known[def.name] = struct{}{}
		st := active[def.name]
		zdr := def.zdr
		if st.configured {
			zdr = st.zdr
		}
		appendIfMatched(ProviderCatalogEntry{
			Name:         def.name,
			Slug:         def.name,
			Description:  def.description,
			Type:         "native",
			Category:     def.category.String(),
			Configured:   st.configured,
			ZDR:          zdr,
			Capabilities: def.capabilities,
		})
	}

	for _, preset := range presets {
		known[preset.Name] = struct{}{}
		st := active[preset.Name]
		zdr := preset.ZeroDataRetention
		if st.configured {
			zdr = st.zdr
		}
		appendIfMatched(ProviderCatalogEntry{
			Name:         preset.Name,
			Slug:         preset.Name,
			Type:         "preset",
			Category:     preset.Category.String(),
			Configured:   st.configured,
			ZDR:          zdr,
			Capabilities: preset.Capabilities,
		})
	}

	for name, st := range active {
		if _, exists := known[name]; exists {
			continue
		}
		appendIfMatched(ProviderCatalogEntry{
			Name:         name,
			Slug:         name,
			Type:         "custom",
			Category:     "custom",
			Configured:   st.configured,
			ZDR:          st.zdr,
			Capabilities: compat.Capabilities{Chat: true, Stream: true},
		})
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name < entries[j].Name
	})

	resp := ProviderListResponse{
		Object:      "list",
		Total:       len(entries),
		NativeCount: nativeCount,
		PresetCount: presetCount,
		Data:        entries,
	}
	if err := writeJSON(httpResponse, resp); err != nil && s.logger != nil {
		s.logger.Errorw("Failed to encode provider list response", "error", err)
	}
}

func enrichModelMetadata(obj openai.ModelObject) openai.ModelObject {
	pricing, err := cost.GetModelPricingForProvider(obj.OwnedBy, obj.ID)
	if err != nil {
		return obj
	}
	obj.ContextLength = pricing.ContextWindow
	obj.MaxOutputTokens = pricing.MaxOutputTokens
	if pricing.InputTokenPrice > 0 || pricing.OutputTokenPrice > 0 || pricing.CachedInputTokenCost > 0 {
		obj.Pricing = &openai.ModelPricingInfo{
			Prompt:     pricing.InputTokenPrice,
			Completion: pricing.OutputTokenPrice,
			CachedRead: pricing.CachedInputTokenCost,
		}
	}
	return obj
}

func (s *ModelProxy) activeEndpointRegionsLocked() map[string]struct{} {
	if len(s.endpoints) == 0 {
		return nil
	}
	active := make(map[string]struct{}, len(s.endpoints)*2)
	for _, ep := range s.endpoints {
		if ep == nil {
			continue
		}
		prov := ep.Provider()
		reg := ep.Region()
		active[prov+"\x00"+reg] = struct{}{}
		if baseReg := baseRegionName(reg); baseReg != reg {
			active[prov+"\x00"+baseReg] = struct{}{}
		}
	}
	return active
}

func (s *ModelProxy) enumerateConfiguredModels() []openai.ModelObject {
	s.mutex.RLock()
	created := s.startedAt.Unix()
	if created <= 0 {
		created = time.Now().Unix()
	}
	activeRegions := s.activeEndpointRegionsLocked()

	byID := make(map[string]openai.ModelObject)
	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		if activeRegions != nil {
			if _, ok := activeRegions[providerName+"\x00"+region]; !ok {
				return false
			}
		}
		for _, m := range models {
			if m == nil || strings.TrimSpace(m.Name) == "" {
				continue
			}
			if _, exists := byID[m.Name]; !exists {
				byID[m.Name] = enrichModelMetadata(openai.ModelObject{
					ID:      m.Name,
					Object:  "model",
					Created: created,
					OwnedBy: providerName,
				})
			}
		}
		return false
	})
	s.mutex.RUnlock()

	result := make([]openai.ModelObject, 0, len(byID))
	for _, m := range byID {
		result = append(result, m)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].ID < result[j].ID
	})
	return result
}

func (s *ModelProxy) findConfiguredModel(modelID string) (openai.ModelObject, bool) {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	created := s.startedAt.Unix()
	if created <= 0 {
		created = time.Now().Unix()
	}
	activeRegions := s.activeEndpointRegionsLocked()

	var matched openai.ModelObject
	found := false

	s.endpointStatus.ForEach(func(providerName string, _ ogem.ProviderStatus, region string, _ ogem.RegionStatus, models []*ogem.SupportedModel) bool {
		if activeRegions != nil {
			if _, ok := activeRegions[providerName+"\x00"+region]; !ok {
				return false
			}
		}
		for _, m := range models {
			if m == nil {
				continue
			}
			if m.Name == modelID || providerName+"/"+m.Name == modelID {
				matched = enrichModelMetadata(openai.ModelObject{
					ID:      m.Name,
					Object:  "model",
					Created: created,
					OwnedBy: providerName,
				})
				found = true
				return true
			}
			for _, alias := range m.OtherNames {
				if alias == modelID || providerName+"/"+alias == modelID {
					matched = enrichModelMetadata(openai.ModelObject{
						ID:      alias,
						Object:  "model",
						Created: created,
						OwnedBy: providerName,
					})
					found = true
					return true
				}
			}
		}
		return false
	})

	return matched, found
}

// anthropicStreamSink translates OpenAI stream chunks into native Anthropic SSE frames,
// or forwards raw Anthropic SSE events directly via writeRawAnthropicEventWithBuf when
// backed by a provider.RawAnthropicStreamEndpoint.
// On the typed path it defers message_start until the first chunk arrives so real upstream
// ID and initial usage/cache metrics populate message_start, followed by an Anthropic ping.
type anthropicStreamSink struct {
	w              http.ResponseWriter
	flusher        http.Flusher
	translator     *protocol.AnthropicStreamTranslator
	requestedModel string
	chatReq        *openai.ChatCompletionRequest
	estInputTokens int32
	started        bool
	keepaliveCfg   *protocol.KeepaliveConfig
	kw             *protocol.KeepaliveWriter
}

var anthropicStreamSinkPool = sync.Pool{
	New: func() any {
		return &anthropicStreamSink{}
	},
}

func acquireAnthropicStreamSink(
	w http.ResponseWriter,
	flusher http.Flusher,
	requestedModel string,
	chatReq *openai.ChatCompletionRequest,
	keepaliveCfg *protocol.KeepaliveConfig,
) *anthropicStreamSink {
	sink, _ := anthropicStreamSinkPool.Get().(*anthropicStreamSink)
	if sink == nil {
		sink = &anthropicStreamSink{}
	}
	sink.w = w
	sink.flusher = flusher
	sink.translator = nil
	sink.requestedModel = requestedModel
	sink.chatReq = chatReq
	sink.estInputTokens = 0
	sink.started = false
	sink.keepaliveCfg = keepaliveCfg
	sink.kw = nil
	return sink
}

func releaseAnthropicStreamSink(sink *anthropicStreamSink) {
	if sink == nil {
		return
	}
	sink.Close()
	sink.w = nil
	sink.flusher = nil
	sink.translator = nil
	sink.requestedModel = ""
	sink.chatReq = nil
	sink.estInputTokens = 0
	sink.started = false
	sink.keepaliveCfg = nil
	anthropicStreamSinkPool.Put(sink)
}

func (s *anthropicStreamSink) ensureTranslator() *protocol.AnthropicStreamTranslator {
	if s.translator == nil {
		estInput := s.estInputTokens
		if estInput == 0 && s.chatReq != nil {
			estInput = clampInt32(int64(protocol.EstimateChatTokens(s.chatReq)))
			s.estInputTokens = estInput
		}
		s.translator = protocol.NewAnthropicStreamTranslator("", s.requestedModel, estInput)
	}
	return s.translator
}

func (s *anthropicStreamSink) Close() {
	if s != nil && s.kw != nil {
		_ = s.kw.Close()
		s.kw = nil
	}
}

var anthropicPingFrame = []byte("event: ping\ndata: {\"type\":\"ping\"}\n\n")

func writeCoalescedSSEFrames(w http.ResponseWriter, flusher http.Flusher, kw *protocol.KeepaliveWriter, frames [][]byte) error {
	if len(frames) == 0 {
		return nil
	}
	if len(frames) == 1 {
		f := frames[0]
		if len(f) == 0 {
			return nil
		}
		if kw != nil {
			_, err := kw.WriteFrame(f)
			return err
		}
		// #nosec G705 -- SSE text/event-stream JSON frames served with X-Content-Type-Options: nosniff
		if _, err := w.Write(f); err != nil {
			return err
		}
		flusher.Flush()
		return nil
	}
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	for _, f := range frames {
		if len(f) > 0 {
			buf.Write(f)
		}
	}
	var err error
	if buf.Len() > 0 {
		if kw != nil {
			_, err = kw.WriteFrame(buf.Bytes())
		} else {
			// #nosec G705 -- SSE text/event-stream JSON frames served with X-Content-Type-Options: nosniff
			_, err = w.Write(buf.Bytes())
			if err == nil {
				flusher.Flush()
			}
		}
	}
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *anthropicStreamSink) writeRawBytes(out []byte) error {
	if len(out) == 0 {
		return nil
	}
	if s.kw != nil {
		_, err := s.kw.WriteFrame(out)
		return err
	}
	// #nosec G705 -- SSE text/event-stream JSON frames served with X-Content-Type-Options: nosniff
	_, err := s.w.Write(out)
	if err == nil {
		s.flusher.Flush()
	}
	return err
}

func (s *anthropicStreamSink) writeRawAnthropicEventWithBuf(buf *bytes.Buffer, eventType, data []byte) error {
	buf.Reset()
	need := len(data) + 8
	if len(eventType) > 0 {
		need += len(eventType) + 8
	}
	buf.Grow(need)
	if len(eventType) > 0 {
		buf.WriteString("event: ")
		buf.Write(eventType)
		buf.WriteByte('\n')
	}
	buf.WriteString("data: ")
	buf.Write(data)
	buf.WriteString("\n\n")
	return s.writeRawBytes(buf.Bytes())
}

// WriteRawEvent writes a single raw Anthropic SSE event ("event: <type>\ndata: <data>\n\n")
// using a pooled frame buffer without OpenAI struct transcoding.
func (s *anthropicStreamSink) WriteRawEvent(eventType, data []byte) error {
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, len(eventType)+len(data)+16))
	}
	err := s.writeRawAnthropicEventWithBuf(buf, eventType, data)
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *anthropicStreamSink) WriteStart(meta executionMeta) error {
	clearStreamDeadlines(s.w)
	setSSEHeaders(s.w)
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	s.flusher.Flush()
	if s.keepaliveCfg != nil && s.keepaliveCfg.Interval > 0 {
		s.kw = protocol.NewKeepaliveWriterWithConfig(s.w, s.flusher, *s.keepaliveCfg)
	}
	return nil
}

func (s *anthropicStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	tr := s.ensureTranslator()
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	out := buf.Bytes()[:0]
	if !s.started {
		s.started = true
		if chunk != nil {
			tr.SetInitialMessage(chunk.Id, chunk.Usage)
		}
		out = tr.AppendStartFrames(out)
		if len(out) > 0 {
			out = append(out, anthropicPingFrame...)
		}
	}
	out = tr.AppendChunkFrames(out, chunk)
	err := s.writeRawBytes(out)
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *anthropicStreamSink) WriteFinish() error {
	tr := s.ensureTranslator()
	buf, _ := sseFrameBufPool.Get().(*bytes.Buffer)
	if buf == nil {
		buf = bytes.NewBuffer(make([]byte, 0, 512))
	}
	buf.Reset()
	out := buf.Bytes()[:0]
	if !s.started {
		s.started = true
		out = tr.AppendStartFrames(out)
		if len(out) > 0 {
			out = append(out, anthropicPingFrame...)
		}
	}
	out = tr.AppendFinishFrames(out)
	err := s.writeRawBytes(out)
	if buf.Cap() <= maxPooledSSEBufCap {
		buf.Reset()
		sseFrameBufPool.Put(buf)
	}
	return err
}

func (s *anthropicStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	payload, marshalErr := json.Marshal(protocol.AnthropicErrorEnvelope{
		Type: "error",
		Error: protocol.AnthropicErrorDetail{
			Type:    ce.anthropicType,
			Message: ce.message,
		},
	})
	if marshalErr != nil {
		payload = []byte(`{"type":"error","error":{"type":"api_error","message":"Internal server error"}}`)
	}
	frame := []byte(fmt.Sprintf("event: error\ndata: %s\n\n", payload))
	_ = s.writeRawBytes(frame)
}

// HandleMessages implements the native Anthropic Messages API (POST /v1/messages),
// supporting both synchronous and streaming execution with Anthropic-native JSON errors.
func (s *ModelProxy) HandleMessages(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	reqStart := time.Now()
	setAnthropicRequestIDHeader(httpResponse, httpRequest)
	if httpRequest.Method != http.MethodPost {
		protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, bodyBuf, err := readBoundedBodyPooled(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Anthropic messages request body", "error", err)
		writeAnthropicBodyReadError(httpResponse, err)
		return
	}
	defer releaseBodyReadBuf(bodyBuf)

	bodyBytes = s.applyRequestPayloadRules(bodyBytes, "anthropic", httpRequest.Header)

	var anthReq protocol.AnthropicMessagesRequest
	if err := json.Unmarshal(bodyBytes, &anthReq); err != nil {
		s.logger.Warnw("Invalid Anthropic messages request JSON", "reason", classifyDecodeError(err))
		s.spoolRequestError(httpRequest, bodyBytes, "", "", http.StatusBadRequest, time.Since(reqStart), err.Error())
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
		return
	}

	chatReq, err := protocol.AnthropicToOpenAI(&anthReq)
	if err != nil {
		s.spoolRequestError(httpRequest, bodyBytes, "", anthReq.Model, http.StatusBadRequest, time.Since(reqStart), err.Error())
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}
	chatReq.AnthropicBeta = extractSanitizedCanonicalHeaderValues(httpRequest, canonicalAnthropicBetaHeader, 1024)
	chatReq.AnthropicVersion = sanitizeAppHeaderValue(headerGetCanonical(httpRequest.Header, canonicalAnthropicVersionHeader), 64)

	reqCtx := httpRequest.Context()
	if rawModel := strings.TrimSpace(anthReq.Model); rawModel != "" {
		reqCtx = withRequestedModel(reqCtx, rawModel)
	}
	if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled && routing.SessionIDFromContext(reqCtx) == "" {
		if sid := routing.ExtractSessionID(httpRequest.Header, anthReq.Metadata, "", affCfg); sid != "" {
			reqCtx = routing.WithSessionID(reqCtx, sid)
		}
	}

	if anthReq.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteAnthropicError(httpResponse, http.StatusInternalServerError, "api_error", "Streaming unsupported")
			return
		}
		sink := acquireAnthropicStreamSink(httpResponse, flusher, anthReq.Model, chatReq, s.getKeepaliveConfig())
		defer releaseAnthropicStreamSink(sink)
		committed, streamErr := s.executeChatStream(reqCtx, chatReq, "/v1/messages", sink)
		if streamErr != nil {
			ce := classifyError(streamErr)
			s.spoolRequestError(httpRequest, bodyBytes, "", anthReq.Model, ce.status, time.Since(reqStart), streamErr.Error())
			if !committed {
				handleAnthropicError(httpResponse, streamErr)
			}
		}
		return
	}

	chatResp, meta, err := s.executeChatCompletion(reqCtx, chatReq, "/v1/messages")
	if err != nil {
		ce := classifyError(err)
		s.spoolRequestError(httpRequest, bodyBytes, meta.Provider, anthReq.Model, ce.status, time.Since(reqStart), err.Error())
		handleAnthropicError(httpResponse, err)
		return
	}

	anthResp := protocol.OpenAIToAnthropic(chatResp, anthReq.Model)
	if anthResp != nil && anthResp.ID != "" && anthResp.ID != chatResp.Id {
		s.recordGeneration(reqCtx, anthResp.ID, meta)
	}
	writeAttributionHeaders(httpResponse, meta)
	if err := s.writeJSONWithPayloadRules(httpResponse, httpRequest, anthResp, meta.Model, "anthropic", meta.Provider); err != nil {
		s.logger.Errorw("Failed to encode Anthropic messages response", "error", err)
	}
}

// HandleMessagesCountTokens implements POST /v1/messages/count_tokens with virtual-key
// model allowlist enforcement, model alias resolution, and native AnthropicTokenCounter delegation.
func (s *ModelProxy) HandleMessagesCountTokens(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	setAnthropicRequestIDHeader(httpResponse, httpRequest)
	if httpRequest.Method != http.MethodPost {
		protocol.WriteAnthropicError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Anthropic count_tokens request body", "error", err)
		writeAnthropicBodyReadError(httpResponse, err)
		return
	}

	var req protocol.AnthropicCountTokensRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid Anthropic count_tokens request JSON", "reason", classifyDecodeError(err))
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "Invalid request body")
		return
	}

	rawModel := strings.TrimSpace(req.Model)
	if rawModel == "" {
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", "model is required")
		return
	}
	if err := s.validateVirtualKeyForModel(httpRequest.Context(), rawModel); err != nil {
		handleAnthropicError(httpResponse, err)
		return
	}
	resolvedModel := s.resolveModelAlias(rawModel)
	if resolvedModel != rawModel {
		if err := s.validateVirtualKeyForModel(httpRequest.Context(), resolvedModel); err != nil {
			handleAnthropicError(httpResponse, err)
			return
		}
	}
	if err := s.admitTenantRequest(httpRequest.Context(), resolvedModel, 0, 0); err != nil {
		handleAnthropicError(httpResponse, err)
		return
	}

	// Delegate to native provider.AnthropicTokenCounter when the resolved model routes
	// to an Anthropic-native endpoint; otherwise fall back to local token estimation.
	if prov, reg, modelOrAlias, parseErr := s.resolveModelIdentifier(resolvedModel); parseErr == nil {
		if endpoints, epErr := s.sortedEndpoints(prov, reg, modelOrAlias); epErr == nil {
			for _, ep := range endpoints {
				tc, ok := unwrapEndpoint(ep.endpoint).(provider.AnthropicTokenCounter)
				if !ok {
					continue
				}
				upstreamBody := bodyBytes
				if ep.modelStatus != nil && ep.modelStatus.Name != "" && ep.modelStatus.Name != rawModel {
					upstreamBody = rewriteJSONTopLevelModel(bodyBytes, ep.modelStatus.Name)
				}
				betaHeader := extractSanitizedCanonicalHeaderValues(httpRequest, canonicalAnthropicBetaHeader, 1024)
				execCtx, cancel := s.withRequestTimeout(httpRequest.Context())
				tokens, countErr := tc.CountAnthropicTokens(execCtx, upstreamBody, betaHeader)
				cancel()
				if countErr != nil {
					handleAnthropicError(httpResponse, mapUpstreamStatusError(countErr, InternalServerError{fmt.Errorf("token count failed")}))
					return
				}
				if err := writeJSON(httpResponse, &protocol.AnthropicCountTokensResponse{InputTokens: int(tokens)}); err != nil {
					s.logger.Errorw("Failed to encode native Anthropic count_tokens response", "error", err)
				}
				return
			}
		}
	}

	req.Model = resolvedModel
	resp, err := protocol.AnthropicCountTokens(&req)
	if err != nil {
		protocol.WriteAnthropicError(httpResponse, http.StatusBadRequest, "invalid_request_error", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	if err := writeJSON(httpResponse, resp); err != nil {
		s.logger.Errorw("Failed to encode Anthropic count_tokens response", "error", err)
	}
}

// responsesStreamSink translates OpenAI stream chunks into OpenAI Responses API SSE frames.
type responsesStreamSink struct {
	w            http.ResponseWriter
	flusher      http.Flusher
	translator   *protocol.ResponsesStreamTranslator
	startMeta    executionMeta
	lastUsage    *openai.Usage
	onComplete   func(resp *protocol.ResponsesResponse, meta executionMeta, usage *openai.Usage)
	keepaliveCfg *protocol.KeepaliveConfig
	kw           *protocol.KeepaliveWriter
}

func (s *responsesStreamSink) Close() {
	if s != nil && s.kw != nil {
		_ = s.kw.Close()
		s.kw = nil
	}
}

func (s *responsesStreamSink) writeFrames(frames [][]byte) error {
	return writeCoalescedSSEFrames(s.w, s.flusher, s.kw, frames)
}

func (s *responsesStreamSink) WriteStart(meta executionMeta) error {
	s.startMeta = meta
	clearStreamDeadlines(s.w)
	setSSEHeaders(s.w)
	writeAttributionHeaders(s.w, meta)
	s.w.WriteHeader(http.StatusOK)
	s.flusher.Flush()
	if s.keepaliveCfg != nil && s.keepaliveCfg.Interval > 0 {
		s.kw = protocol.NewKeepaliveWriterWithConfig(s.w, s.flusher, *s.keepaliveCfg)
	}
	return s.writeFrames(s.translator.StartFrames())
}

func (s *responsesStreamSink) WriteChunk(chunk *openai.ChatCompletionStreamResponse) error {
	if chunk != nil && chunk.Usage != nil {
		u := *chunk.Usage
		s.lastUsage = &u
	}
	frames := s.translator.TranslateChunk(chunk)
	if len(frames) == 0 {
		return nil
	}
	return s.writeFrames(frames)
}

func (s *responsesStreamSink) WriteFinish() error {
	frames := s.translator.FinishFrames()
	if err := s.writeFrames(frames); err != nil {
		return err
	}
	if s.onComplete != nil {
		if completed := extractCompletedResponsesPayload(frames); completed != nil {
			s.onComplete(completed, s.startMeta, s.lastUsage)
		}
	}
	return nil
}

func extractCompletedResponsesPayload(frames [][]byte) *protocol.ResponsesResponse {
	for i := len(frames) - 1; i >= 0; i-- {
		for _, line := range strings.Split(string(frames[i]), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var env struct {
				Type     string                      `json:"type"`
				Response *protocol.ResponsesResponse `json:"response"`
			}
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &env); err == nil && env.Response != nil &&
				(env.Type == "response.completed" || env.Type == "response.incomplete") {
				return env.Response
			}
		}
	}
	return nil
}

func assistantMessageFromResponsesResponse(resp *protocol.ResponsesResponse) (openai.Message, bool) {
	if resp == nil {
		return openai.Message{}, false
	}
	msg := openai.Message{Role: "assistant"}
	if resp.OutputText != "" {
		txt := resp.OutputText
		msg.Content = &openai.MessageContent{String: &txt}
	}
	for _, item := range resp.Output {
		if item.Type == "function_call" && item.Name != "" {
			msg.ToolCalls = append(msg.ToolCalls, openai.ToolCall{
				Id:   item.CallID,
				Type: "function",
				Function: &openai.FunctionCall{
					Name:      item.Name,
					Arguments: item.Arguments,
				},
			})
		}
	}
	if msg.Content == nil && len(msg.ToolCalls) == 0 {
		return openai.Message{}, false
	}
	return msg, true
}

func (s *responsesStreamSink) WriteMidStreamError(err error) {
	ce := classifyError(err)
	var frame []byte
	if s.translator != nil {
		frame = s.translator.ErrorFrame(ce.openAICode, ce.message)
	}
	if len(frame) == 0 {
		var codePtr *string
		if ce.openAICode != "" {
			c := ce.openAICode
			codePtr = &c
		}
		payload, marshalErr := json.Marshal(map[string]any{
			"type":            "error",
			"code":            codePtr,
			"message":         ce.message,
			"param":           nil,
			"sequence_number": 0,
		})
		if marshalErr != nil {
			payload = []byte(`{"type":"error","code":"internal_error","message":"Internal server error","param":null,"sequence_number":0}`)
		}
		frame = []byte(fmt.Sprintf("event: error\ndata: %s\n\n", payload))
	}
	_ = s.writeFrames([][]byte{frame})
}

// HandleResponses implements the OpenAI Responses API (POST /v1/responses and
// WebSocket GET /v1/responses when Upgrade: websocket), supporting synchronous,
// streaming, stateful previous_response_id continuation, in-flight cancellation,
// WebSocket relay/bridge, and native provider.ResponsesEndpoint passthrough.
func (s *ModelProxy) HandleResponses(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if protocol.IsWebSocketUpgrade(httpRequest) {
		s.HandleResponsesWS(httpResponse, httpRequest)
		return
	}
	reqStart := time.Now()
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read Responses API request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	bodyBytes = s.applyRequestPayloadRules(bodyBytes, "responses", httpRequest.Header)

	var respReq protocol.ResponsesRequest
	if err := json.Unmarshal(bodyBytes, &respReq); err != nil {
		s.logger.Warnw("Invalid Responses API request JSON", "reason", classifyDecodeError(err))
		s.spoolRequestError(httpRequest, bodyBytes, "", "", http.StatusBadRequest, time.Since(reqStart), err.Error())
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	reqCtx := httpRequest.Context()
	if rawModel := strings.TrimSpace(respReq.Model); rawModel != "" {
		reqCtx = withRequestedModel(reqCtx, rawModel)
	}
	if affCfg := s.sessionAffinityConfig(); affCfg != nil && affCfg.Enabled && routing.SessionIDFromContext(reqCtx) == "" {
		if sid := routing.ExtractSessionID(httpRequest.Header, sessionMetadataFromStringMap(respReq.Metadata), "", affCfg); sid != "" {
			reqCtx = routing.WithSessionID(reqCtx, sid)
		}
	}

	ownerID, isMaster := callerStoreScope(reqCtx)
	shouldStore := respReq.Store == nil || *respReq.Store
	prevID := strings.TrimSpace(respReq.PreviousResponseID)
	rawInputItems := extractRawResponseInputItems(&respReq)

	// Extract ONLY turn input items (excluding top-level Instructions) for durable
	// delta conversation chains.
	turnInputs, turnErr := protocol.ResponsesInputMessages(&respReq)
	if turnErr != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(turnErr.Error(), "Invalid request"))
		return
	}

	// Native provider.ResponsesEndpoint passthrough when OpenAI-hosted tools or
	// background execution are requested and a native endpoint is configured.
	if needsNativeResponsesPassthrough(&respReq) {
		if ep, respEP := s.findNativeResponsesEndpoint(respReq.Model); ep != nil && respEP != nil {
			s.handleNativeResponsesPassthrough(
				reqCtx,
				httpResponse,
				reqStart,
				bodyBytes,
				&respReq,
				ep,
				respEP,
				ownerID,
				shouldStore,
				prevID,
				turnInputs,
				rawInputItems,
			)
			return
		}
	}

	var chatReq *openai.ChatCompletionRequest
	if prevID != "" {
		priorHistory, histErr := s.getResponseStore().GetConversationHistory(prevID, ownerID, isMaster)
		if histErr != nil {
			if errors.Is(histErr, protocol.ErrResponseNotFound) {
				protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Previous response not found")
				return
			}
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_previous_response_id", sanitizePublicErrorMessage(histErr.Error(), "Invalid conversation history"))
			return
		}
		chatReq, err = protocol.ResponsesToChatWithHistory(&respReq, priorHistory)
	} else {
		chatReq, err = protocol.ResponsesToChat(&respReq)
	}
	if err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	respID := generateResponseID()
	execCtx, cancelExec := context.WithCancel(reqCtx)
	defer cancelExec()
	s.registerInflightResponse(respID, ownerID, respReq.Model, cancelExec)
	defer s.unregisterInflightResponse(respID)

	if respReq.Stream {
		flusher, ok := httpResponse.(http.Flusher)
		if !ok {
			protocol.WriteOpenAIError(httpResponse, http.StatusInternalServerError, "server_error", "streaming_unsupported", "Streaming unsupported")
			return
		}
		translator := protocol.NewResponsesStreamTranslator(respID, respReq.Model)
		translator.SetRequest(&respReq)
		sink := &responsesStreamSink{
			w:            httpResponse,
			flusher:      flusher,
			translator:   translator,
			keepaliveCfg: s.getKeepaliveConfig(),
			onComplete: func(completed *protocol.ResponsesResponse, startMeta executionMeta, usage *openai.Usage) {
				if completed == nil {
					return
				}
				if shouldStore {
					turnMsgs := make([]openai.Message, 0, len(turnInputs)+1)
					turnMsgs = append(turnMsgs, turnInputs...)
					if assistantMsg, ok := assistantMessageFromResponsesResponse(completed); ok {
						turnMsgs = append(turnMsgs, assistantMsg)
					}
					s.getResponseStore().SaveResponse(protocol.StoredResponse{
						Response:         completed,
						ParentResponseID: prevID,
						TurnMessages:     turnMsgs,
						RawInputItems:    rawInputItems,
						OwnerID:          ownerID,
						CreatedAt:        time.Now(),
					})
				}
				if completed.ID != "" {
					genMeta := startMeta
					genMeta.ResponseID = completed.ID
					genMeta.Streamed = true
					genMeta.TotalLatency = time.Since(reqStart)
					if usage != nil {
						genMeta.InputTokens = int64(usage.PromptTokens)
						genMeta.OutputTokens = int64(usage.CompletionTokens)
						genMeta.TotalTokens = int64(usage.TotalTokens)
						if genMeta.TotalTokens == 0 {
							genMeta.TotalTokens = genMeta.InputTokens + genMeta.OutputTokens
						}
						if usage.PromptTokensDetails != nil {
							genMeta.CachedTokens = int64(usage.PromptTokensDetails.CachedTokens)
						}
						if usage.CompletionTokensDetails != nil {
							genMeta.ReasoningTokens = int64(usage.CompletionTokensDetails.ReasoningTokens)
						}
						genMeta.CostUSD = cost.CalculateChatCostForProviderRegion(genMeta.Provider, genMeta.Region, genMeta.Model, *usage)
					} else if completed.Usage != nil {
						genMeta.InputTokens = int64(completed.Usage.InputTokens)
						genMeta.OutputTokens = int64(completed.Usage.OutputTokens)
						genMeta.TotalTokens = int64(completed.Usage.TotalTokens)
						genMeta.CostUSD = cost.CalculateChatCostForProviderRegion(genMeta.Provider, genMeta.Region, genMeta.Model, openai.Usage{
							PromptTokens:     completed.Usage.InputTokens,
							CompletionTokens: completed.Usage.OutputTokens,
							TotalTokens:      completed.Usage.TotalTokens,
						})
					}
					s.recordGeneration(httpRequest.Context(), completed.ID, genMeta)
				}
			},
		}
		defer sink.Close()
		committed, streamErr := s.executeChatStream(execCtx, chatReq, "/v1/responses", sink)
		if streamErr != nil {
			ce := classifyError(streamErr)
			s.spoolRequestError(httpRequest, bodyBytes, "", respReq.Model, ce.status, time.Since(reqStart), streamErr.Error())
			if !committed {
				handleError(httpResponse, streamErr)
			}
		}
		return
	}

	chatResp, meta, err := s.executeChatCompletion(execCtx, chatReq, "/v1/responses")
	if err != nil {
		ce := classifyError(err)
		s.spoolRequestError(httpRequest, bodyBytes, meta.Provider, respReq.Model, ce.status, time.Since(reqStart), err.Error())
		handleError(httpResponse, err)
		return
	}

	responsesResp := protocol.ChatToResponses(chatResp, &respReq)
	if shouldStore && responsesResp != nil {
		turnMsgs := make([]openai.Message, 0, len(turnInputs)+1)
		turnMsgs = append(turnMsgs, turnInputs...)
		if len(chatResp.Choices) > 0 {
			turnMsgs = append(turnMsgs, chatResp.Choices[0].Message)
		}
		s.getResponseStore().SaveResponse(protocol.StoredResponse{
			Response:         responsesResp,
			ParentResponseID: prevID,
			TurnMessages:     turnMsgs,
			RawInputItems:    rawInputItems,
			OwnerID:          ownerID,
			CreatedAt:        time.Now(),
		})
	}
	if responsesResp != nil && responsesResp.ID != "" {
		s.recordGeneration(httpRequest.Context(), responsesResp.ID, meta)
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := s.writeJSONWithPayloadRules(httpResponse, httpRequest, responsesResp, meta.Model, "responses", meta.Provider); err != nil {
		s.logger.Errorw("Failed to encode Responses API response", "error", err)
	}
}

// HandleGetResponse implements GET /v1/responses/{id} with strict tenant isolation.
func (s *ModelProxy) HandleGetResponse(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	responseID := strings.TrimSpace(strings.TrimPrefix(httpRequest.URL.Path, "/v1/responses/"))
	if responseID == "" || strings.Contains(responseID, "/") {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	stored, ok := s.getResponseStore().GetResponse(responseID, ownerID, isMaster)
	if !ok || stored == nil || stored.Response == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	if err := writeJSON(httpResponse, stored.Response); err != nil {
		s.logger.Errorw("Failed to encode stored response", "error", err)
	}
}

// HandleDeleteResponse implements DELETE /v1/responses/{id} with strict tenant isolation.
func (s *ModelProxy) HandleDeleteResponse(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodDelete {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	responseID := strings.TrimSpace(strings.TrimPrefix(httpRequest.URL.Path, "/v1/responses/"))
	if responseID == "" || strings.Contains(responseID, "/") {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_response_id", "Response ID is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	if !s.getResponseStore().DeleteResponse(responseID, ownerID, isMaster) {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "response_not_found", "Response not found")
		return
	}

	if err := writeJSON(httpResponse, map[string]any{
		"id":      responseID,
		"object":  "response.deleted",
		"deleted": true,
	}); err != nil {
		s.logger.Errorw("Failed to encode delete response payload", "error", err)
	}
}

// HandleGetGeneration implements GET /v1/generation?id=... (OpenRouter parity)
// returning tenant-scoped provider attribution, token breakdown, latency, and cost.
func (s *ModelProxy) HandleGetGeneration(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	genID := strings.TrimSpace(httpRequest.URL.Query().Get("id"))
	if genID == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_generation_id", "Query parameter 'id' is required")
		return
	}

	ownerID, isMaster := callerStoreScope(httpRequest.Context())
	rec, ok := s.getResponseStore().GetGeneration(genID, ownerID, isMaster)
	if !ok || rec == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "generation_not_found", "Generation record not found")
		return
	}

	if err := writeJSON(httpResponse, protocol.ToOpenRouterGeneration(rec)); err != nil {
		s.logger.Errorw("Failed to encode generation record response", "error", err)
	}
}

type openRouterCreditsData struct {
	TotalCredits float64 `json:"total_credits"`
	TotalUsage   float64 `json:"total_usage"`
	Unlimited    bool    `json:"unlimited,omitempty"`
}

type openRouterCreditsResponse struct {
	Data openRouterCreditsData `json:"data"`
}

// HandleGetCredits implements GET /v1/credits and GET /api/v1/credits (OpenRouter
// drop-in parity), reporting caller virtual-key budget/spend or global spend for
// master/unbounded callers. Never exposes raw keys.
func (s *ModelProxy) HandleGetCredits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		protocol.WriteOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	id := auth.IdentityFromContext(r.Context())
	switch id.Role() {
	case auth.RoleVirtualKey:
		vk, ok := id.VirtualKeyReadOnly()
		if !ok || vk == nil {
			protocol.WriteOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Unauthorized")
			return
		}
		if s.authManager != nil {
			if fresh, err := s.authManager.GetKey(r.Context(), vk.ID); err == nil && fresh != nil {
				vk = fresh
			}
		}
		usage := 0.0
		if vk.UsageStats != nil {
			usage = vk.UsageStats.TotalCost
		}
		data := openRouterCreditsData{
			TotalUsage: usage,
		}
		if vk.Budget != nil {
			data.TotalCredits = *vk.Budget
		} else {
			data.Unlimited = true
		}
		if err := writeJSON(w, openRouterCreditsResponse{Data: data}); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode credits response", "error", err)
		}
		return

	default:
		globalSpend := float64(s.totalCostMicroUSD.Load()) / 1_000_000.0
		resp := openRouterCreditsResponse{
			Data: openRouterCreditsData{
				TotalCredits: 0,
				TotalUsage:   globalSpend,
				Unlimited:    true,
			},
		}
		if err := writeJSON(w, resp); err != nil && s.logger != nil {
			s.logger.Errorw("Failed to encode credits response", "error", err)
		}
	}
}

func (s *ModelProxy) applyLegacyTextPreCallPolicy(
	ctx context.Context,
	model string,
	piiMasker *security.PIIMasker,
	maskPII bool,
	pipeline *guardrails.Pipeline,
	text string,
) (string, error) {
	if text == "" {
		return text, nil
	}
	out := text
	if maskPII && piiMasker != nil {
		if masked, _, err := piiMasker.MaskText(out); err == nil {
			out = masked
		}
	}
	if pipeline != nil && out != "" {
		res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    guardrails.PhasePreCall,
			Model:    model,
			TenantID: cacheTenantPrefix(ctx),
			Content:  out,
		})
		if err != nil || res.Action == guardrails.ActionBlock {
			reason := res.Reason
			if reason == "" {
				reason = "request blocked by guardrail policy"
			}
			return "", GuardrailBlockedError{Status: http.StatusBadRequest, Reason: reason}
		}
		if res.Action == guardrails.ActionMask {
			out = res.ModifiedContent
		}
	}
	return out, nil
}

func (s *ModelProxy) applyLegacyCompletionPreCallPolicy(
	ctx context.Context,
	req *openai.LegacyCompletionRequest,
	piiMasker *security.PIIMasker,
	maskPII bool,
	pipeline *guardrails.Pipeline,
) (string, error) {
	switch v := req.Prompt.(type) {
	case string:
		sanitized, err := s.applyLegacyTextPreCallPolicy(ctx, req.Model, piiMasker, maskPII, pipeline, v)
		if err != nil {
			return "", err
		}
		req.Prompt = sanitized
	case []string:
		sanitized := make([]string, len(v))
		for i, item := range v {
			sItem, err := s.applyLegacyTextPreCallPolicy(ctx, req.Model, piiMasker, maskPII, pipeline, item)
			if err != nil {
				return "", err
			}
			sanitized[i] = sItem
		}
		req.Prompt = sanitized
	case []any:
		sanitized := make([]any, len(v))
		for i, raw := range v {
			str, ok := raw.(string)
			if !ok {
				return "", BadRequestError{fmt.Errorf("unsupported prompt element type")}
			}
			sItem, err := s.applyLegacyTextPreCallPolicy(ctx, req.Model, piiMasker, maskPII, pipeline, str)
			if err != nil {
				return "", err
			}
			sanitized[i] = sItem
		}
		req.Prompt = sanitized
	}

	if req.Suffix != nil && *req.Suffix != "" {
		sanitizedSuffix, err := s.applyLegacyTextPreCallPolicy(ctx, req.Model, piiMasker, maskPII, pipeline, *req.Suffix)
		if err != nil {
			return "", err
		}
		req.Suffix = &sanitizedSuffix
	}

	return req.PromptText()
}

func (s *ModelProxy) applyLegacyCompletionPostCallPolicy(
	ctx context.Context,
	model string,
	piiMasker *security.PIIMasker,
	maskPII bool,
	pipeline *guardrails.Pipeline,
	resp *openai.LegacyCompletionResponse,
) error {
	if resp == nil {
		return nil
	}
	tenantID := cacheTenantPrefix(ctx)
	for i := range resp.Choices {
		text := resp.Choices[i].Text
		if text == "" {
			continue
		}
		if maskPII && piiMasker != nil {
			if masked, _, err := piiMasker.MaskText(text); err == nil {
				text = masked
			}
		}
		if pipeline != nil && text != "" {
			res, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePostCall,
				Model:    model,
				TenantID: tenantID,
				Content:  text,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" {
					reason = "response blocked by guardrail policy"
				}
				return GuardrailBlockedError{Status: http.StatusUnprocessableEntity, Reason: reason}
			}
			if res.Action == guardrails.ActionMask {
				text = res.ModifiedContent
			}
		}
		resp.Choices[i].Text = text
	}
	return nil
}

// HandleCompletions implements the legacy OpenAI Text Completions API (POST /v1/completions).
// Pre-call and post-call PII masking and content guardrails are enforced symmetrically
// across BOTH native TextCompletionEndpoint and chat-adapter branches.
func (s *ModelProxy) HandleCompletions(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read completions request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.LegacyCompletionRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid completions request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}

	if _, err := req.PromptText(); err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_prompt", sanitizePublicErrorMessage(err.Error(), "Prompt is required"))
		return
	}

	// Share unified alias / OpenRouter variant / @preset/<slug> resolution with chat completions.
	probeChat := &openai.ChatCompletionRequest{
		Model:       req.Model,
		Temperature: req.Temperature,
		MaxTokens:   req.MaxTokens,
	}
	resolvedChat, resolvedVariant, resolveErr := s.resolveInboundChatRequestDetailed(probeChat)
	if resolveErr != nil {
		handleError(httpResponse, resolveErr)
		return
	}
	req.Model = resolvedChat.Model
	if req.Temperature == nil {
		req.Temperature = resolvedChat.Temperature
	}
	if req.MaxTokens == nil {
		req.MaxTokens = resolvedChat.MaxTokens
	}
	providerPrefs, prefsErr := parseProviderPreferences(resolvedChat.Provider)
	if prefsErr != nil {
		handleError(httpResponse, prefsErr)
		return
	}
	if resolvedVariant == routing.VariantFree {
		var base routing.ProviderPreferences
		if providerPrefs != nil {
			base = *providerPrefs
		}
		enforced := routing.ApplyVariantToPreferences(routing.VariantFree, base)
		providerPrefs = &enforced
	}
	extraModels := make([]string, 0, len(resolvedChat.Models))
	for _, m := range resolvedChat.Models {
		if trimmed := strings.TrimSpace(m); trimmed != "" {
			extraModels = append(extraModels, s.resolveModelAlias(trimmed))
		}
	}
	var presetSystemMsg *openai.Message
	if len(resolvedChat.Messages) > 0 && strings.EqualFold(resolvedChat.Messages[0].Role, "system") {
		msgCopy := resolvedChat.Messages[0]
		presetSystemMsg = &msgCopy
	}

	piiMasker, maskPII, _ := s.getPIIMasker()
	pipeline := s.getGuardrails()

	promptText, policyErr := s.applyLegacyCompletionPreCallPolicy(httpRequest.Context(), &req, piiMasker, maskPII, pipeline)
	if policyErr != nil {
		handleError(httpResponse, policyErr)
		return
	}

	estTokens := protocol.EstimateTextTokens(promptText)

	if req.Stream != nil && *req.Stream {
		s.handleCompletionsStream(
			httpRequest.Context(),
			httpResponse,
			&req,
			resolvedChat,
			promptText,
			presetSystemMsg,
			extraModels,
			providerPrefs,
			estTokens,
		)
		return
	}

	completionResp, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.LegacyCompletionResponse]{
		EndpointPath:    "/v1/completions",
		RawModel:        req.Model,
		ExtraModels:     extraModels,
		ProviderPrefs:   providerPrefs,
		EstimatedTokens: estTokens,
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.LegacyCompletionResponse], error) {
			if textEP, ok := unwrapEndpoint(ep.endpoint).(provider.TextCompletionEndpoint); ok {
				reqCopy := req
				reqCopy.Model = resolvedModel
				resp, callErr := textEP.GenerateCompletion(callCtx, &reqCopy)
				if callErr != nil {
					return endpointCallResult[*openai.LegacyCompletionResponse]{}, callErr
				}
				if resp == nil {
					return endpointCallResult[*openai.LegacyCompletionResponse]{}, fmt.Errorf("empty text completion response")
				}
				totalTokens := int64(resp.Usage.TotalTokens)
				if totalTokens == 0 {
					totalTokens = int64(resp.Usage.PromptTokens + resp.Usage.CompletionTokens)
				}
				return endpointCallResult[*openai.LegacyCompletionResponse]{
					Value:        resp,
					InputTokens:  int64(resp.Usage.PromptTokens),
					OutputTokens: int64(resp.Usage.CompletionTokens),
					TotalTokens:  totalTokens,
					CostUSD:      cost.CalculateChatCostForProviderRegion(ep.endpoint.Provider(), ep.endpoint.Region(), resolvedModel, resp.Usage),
				}, nil
			}

			// Transparently adapt sanitized prompt to ChatCompletionRequest for chat-only providers.
			promptCopy := promptText
			messages := make([]openai.Message, 0, 2)
			if presetSystemMsg != nil {
				messages = append(messages, *presetSystemMsg)
			}
			messages = append(messages, openai.Message{
				Role: "user",
				Content: &openai.MessageContent{
					String: &promptCopy,
				},
			})
			chatReq := &openai.ChatCompletionRequest{
				Model:            resolvedModel,
				Messages:         messages,
				MaxTokens:        req.MaxTokens,
				Temperature:      req.Temperature,
				TopP:             req.TopP,
				CandidateCount:   req.N,
				StopSequences:    req.Stop,
				PresencePenalty:  req.PresencePenalty,
				FrequencyPenalty: req.FrequencyPenalty,
				Seed:             req.Seed,
				User:             req.User,
				ReasoningEffort:  resolvedChat.ReasoningEffort,
				WebSearchOptions: resolvedChat.WebSearchOptions,
			}

			chatResp, callErr := ep.endpoint.GenerateChatCompletion(callCtx, chatReq)
			if callErr != nil {
				return endpointCallResult[*openai.LegacyCompletionResponse]{}, callErr
			}
			if chatResp == nil {
				return endpointCallResult[*openai.LegacyCompletionResponse]{}, fmt.Errorf("empty chat completion response")
			}

			adapted := chatToLegacyCompletion(chatResp, resolvedModel)
			totalTokens := int64(adapted.Usage.TotalTokens)
			if totalTokens == 0 {
				totalTokens = int64(adapted.Usage.PromptTokens + adapted.Usage.CompletionTokens)
			}
			return endpointCallResult[*openai.LegacyCompletionResponse]{
				Value:        adapted,
				InputTokens:  int64(adapted.Usage.PromptTokens),
				OutputTokens: int64(adapted.Usage.CompletionTokens),
				TotalTokens:  totalTokens,
				CostUSD:      cost.CalculateChatCostForProviderRegion(ep.endpoint.Provider(), ep.endpoint.Region(), resolvedModel, adapted.Usage),
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	// Apply post-call PII masking and PhasePostCall guardrails across BOTH native and adapted completions.
	if postErr := s.applyLegacyCompletionPostCallPolicy(httpRequest.Context(), meta.Model, piiMasker, maskPII, pipeline, completionResp); postErr != nil {
		handleError(httpResponse, postErr)
		return
	}

	if completionResp != nil && completionResp.ID != "" {
		s.recordGeneration(httpRequest.Context(), completionResp.ID, meta)
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, completionResp); err != nil {
		s.logger.Errorw("Failed to encode completions response", "error", err)
	}
}

func chatToLegacyCompletion(chatResp *openai.ChatCompletionResponse, fallbackModel string) *openai.LegacyCompletionResponse {
	id := chatResp.Id
	if id == "" {
		id = fmt.Sprintf("cmpl-%d", time.Now().UnixNano())
	} else if strings.HasPrefix(id, "chatcmpl-") {
		id = "cmpl-" + strings.TrimPrefix(id, "chatcmpl-")
	}
	created := chatResp.Created
	if created == 0 {
		created = time.Now().Unix()
	}
	model := chatResp.Model
	if model == "" {
		model = fallbackModel
	}

	choices := make([]openai.LegacyCompletionChoice, 0, len(chatResp.Choices))
	for _, ch := range chatResp.Choices {
		text := ""
		if ch.Message.Content != nil {
			if ch.Message.Content.String != nil {
				text = *ch.Message.Content.String
			} else {
				var sb strings.Builder
				for _, part := range ch.Message.Content.Parts {
					if part.HasText() {
						sb.WriteString(part.GetText())
					}
				}
				text = sb.String()
			}
		}
		var finishReason *string
		if ch.FinishReason != "" {
			fr := ch.FinishReason
			finishReason = &fr
		}
		choices = append(choices, openai.LegacyCompletionChoice{
			Text:         text,
			Index:        ch.Index,
			Logprobs:     nil,
			FinishReason: finishReason,
		})
	}

	return &openai.LegacyCompletionResponse{
		ID:                id,
		Object:            "text_completion",
		Created:           created,
		Model:             model,
		SystemFingerprint: chatResp.SystemFingerprint,
		Choices:           choices,
		Usage:             chatResp.Usage,
	}
}

// HandleRerank implements POST /v1/rerank routing to providers implementing provider.RerankEndpoint.
func (s *ModelProxy) HandleRerank(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read rerank request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.RerankRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid rerank request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.Model) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_model", "Model is required")
		return
	}
	if strings.TrimSpace(req.Query) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_query", "Query is required")
		return
	}
	if len(req.Documents) == 0 {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "missing_documents", "Documents are required")
		return
	}

	estTokens := protocol.EstimateTextTokens(req.Query)
	for _, doc := range req.Documents {
		estTokens += protocol.EstimateTextTokens(doc.Text)
	}

	rerankResp, meta, err := executeModelOperation(httpRequest.Context(), s, modelExecOptions[*openai.RerankResponse]{
		EndpointPath:    "/v1/rerank",
		RawModel:        req.Model,
		EstimatedTokens: estTokens,
		FilterEndpoint: func(ep *endpointStatus) bool {
			_, ok := unwrapEndpoint(ep.endpoint).(provider.RerankEndpoint)
			return ok
		},
		Invoke: func(callCtx context.Context, ep *endpointStatus, resolvedModel string) (endpointCallResult[*openai.RerankResponse], error) {
			rerankEP, ok := unwrapEndpoint(ep.endpoint).(provider.RerankEndpoint)
			if !ok {
				return endpointCallResult[*openai.RerankResponse]{}, fmt.Errorf("endpoint does not support rerank")
			}
			reqCopy := req
			reqCopy.Model = resolvedModel
			resp, callErr := rerankEP.Rerank(callCtx, &reqCopy)
			if callErr != nil {
				return endpointCallResult[*openai.RerankResponse]{}, callErr
			}
			if resp == nil {
				return endpointCallResult[*openai.RerankResponse]{}, fmt.Errorf("empty rerank response")
			}
			calcCost := cost.CalculateRerankCost(ep.endpoint.Provider(), resolvedModel, 1)
			var totalTokens int64
			if resp.Usage != nil && resp.Usage.TotalTokens > 0 {
				totalTokens = int64(resp.Usage.TotalTokens)
			} else {
				totalTokens = int64(estTokens)
			}
			return endpointCallResult[*openai.RerankResponse]{
				Value:       resp,
				InputTokens: totalTokens,
				TotalTokens: totalTokens,
				CostUSD:     calcCost,
			}, nil
		},
	})
	if err != nil {
		handleError(httpResponse, err)
		return
	}

	writeAttributionHeaders(httpResponse, meta)
	if err := writeJSON(httpResponse, rerankResp); err != nil {
		s.logger.Errorw("Failed to encode rerank response", "error", err)
	}
}

// Batch API handlers (/v1/batches) with tenant isolation via files.Scope + persisted batchOwners.

type batchEndpointHandle struct {
	ep    provider.AiEndpoint
	batch provider.BatchEndpoint
}

func (s *ModelProxy) selectBatchEndpoints() []batchEndpointHandle {
	endpoints := s.snapshotEndpoints()
	batchEPs := make([]batchEndpointHandle, 0, len(endpoints))
	for _, ep := range endpoints {
		if batchEP, ok := unwrapEndpoint(ep).(provider.BatchEndpoint); ok {
			batchEPs = append(batchEPs, batchEndpointHandle{ep: ep, batch: batchEP})
		}
	}
	return batchEPs
}

// HandleBatchesCreate implements POST /v1/batches with tenant-scoped input file validation
// and automatic upstream file staging when supported by the selected endpoint.
func (s *ModelProxy) HandleBatchesCreate(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxEstimateBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read batch create request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	var req openai.CreateBatchRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid batch create request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if strings.TrimSpace(req.InputFileID) == "" || strings.TrimSpace(req.Endpoint) == "" || strings.TrimSpace(req.CompletionWindow) == "" {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", "input_file_id, endpoint, and completion_window are required")
		return
	}

	// Verify input_file_id belongs to caller's scope when fileManager is configured.
	if s.fileManager != nil {
		if _, err := s.retrieveFile(httpRequest.Context(), req.InputFileID); err != nil {
			protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "file_not_found", "Input file not found")
			return
		}
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	target := batchEPs[0]
	upstreamReq := req
	stagedInputID, stageErr := s.stageLocalFileToUpstream(httpRequest.Context(), scope, ownerID, target.ep, req.InputFileID, "batch")
	if stageErr != nil {
		s.logger.Warnw("Failed to stage batch input file to upstream", "error", stageErr)
		handleError(httpResponse, stageErr)
		return
	}
	upstreamReq.InputFileID = stagedInputID

	batch, err := target.batch.CreateBatch(httpRequest.Context(), &upstreamReq)
	if err != nil {
		s.logger.Warnw("Failed to create batch job", "error", err)
		handleError(httpResponse, err)
		return
	}

	if batch != nil {
		s.getBatchOwners().RecordWithOwner(batch.ID, scope, ownerID)
		batch = s.rewriteBatchObjectFiles(httpRequest.Context(), scope, ownerID, target.ep, batch)
	}

	if err := writeJSON(httpResponse, batch); err != nil {
		s.logger.Errorw("Failed to encode batch create response", "error", err)
	}
}

// HandleBatchesList implements GET /v1/batches filtered strictly to caller's tenant scope.
func (s *ModelProxy) HandleBatchesList(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	query := httpRequest.URL.Query()
	var after *string
	var limit *int32
	if afterParam := query.Get("after"); afterParam != "" {
		after = &afterParam
	}
	if limitParam := query.Get("limit"); limitParam != "" {
		var limitInt int32
		if _, err := fmt.Sscanf(limitParam, "%d", &limitInt); err == nil {
			limit = &limitInt
		}
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	target := batchEPs[0]
	listResp, err := target.batch.ListBatches(httpRequest.Context(), after, limit)
	if err != nil {
		s.logger.Warnw("Failed to list batches", "error", err)
		handleError(httpResponse, err)
		return
	}

	filtered := *listResp
	owned := s.getBatchOwners().FilterBatches(listResp.Data, scope)
	rewritten := make([]openai.BatchObject, len(owned))
	for i := range owned {
		if b := s.rewriteBatchObjectFiles(httpRequest.Context(), scope, ownerID, target.ep, &owned[i]); b != nil {
			rewritten[i] = *b
		}
	}
	filtered.Data = rewritten

	if err := writeJSON(httpResponse, &filtered); err != nil {
		s.logger.Errorw("Failed to encode batch list response", "error", err)
	}
}

func extractExactBatchID(path, expectedAction string) (batchID string, status int, code string, msg string) {
	rest := strings.TrimPrefix(path, "/v1/batches/")
	if expectedAction == "" {
		if rest == "" {
			return "", http.StatusBadRequest, "missing_batch_id", "Batch ID required"
		}
		if strings.Contains(rest, "/") {
			return "", http.StatusNotFound, "not_found", "Not found"
		}
		return rest, 0, "", ""
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[1] != expectedAction {
		return "", http.StatusNotFound, "not_found", "Not found"
	}
	if parts[0] == "" {
		return "", http.StatusBadRequest, "missing_batch_id", "Batch ID required"
	}
	return parts[0], 0, "", ""
}

// HandleBatchesGet implements GET /v1/batches/{id} with tenant ownership enforcement.
func (s *ModelProxy) HandleBatchesGet(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	batchID, status, code, msg := extractExactBatchID(httpRequest.URL.Path, "")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	for _, handle := range batchEPs {
		batch, err := handle.batch.GetBatch(httpRequest.Context(), batchID)
		if err == nil {
			batch = s.rewriteBatchObjectFiles(httpRequest.Context(), scope, ownerID, handle.ep, batch)
			if writeErr := writeJSON(httpResponse, batch); writeErr != nil {
				s.logger.Errorw("Failed to encode batch response", "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(httpResponse, RequestTimeoutError{err})
			return
		}
	}

	handleError(httpResponse, NotFoundError{fmt.Errorf("batch not found: %s", batchID)})
}

// HandleBatchesCancel implements POST /v1/batches/{id}/cancel with tenant ownership enforcement.
func (s *ModelProxy) HandleBatchesCancel(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	scope, ownerID := s.fileScopeAndOwner(httpRequest.Context())
	if scope == (files.Scope{}) {
		handleError(httpResponse, files.ErrAccessDenied)
		return
	}

	batchID, status, code, msg := extractExactBatchID(httpRequest.URL.Path, "cancel")
	if status != 0 {
		errType := "invalid_request_error"
		if status == http.StatusNotFound {
			errType = "not_found_error"
		}
		protocol.WriteOpenAIError(httpResponse, status, errType, code, msg)
		return
	}

	if !s.getBatchOwners().CanAccess(batchID, scope) {
		handleError(httpResponse, files.ErrNotFound)
		return
	}

	batchEPs := s.selectBatchEndpoints()
	if len(batchEPs) == 0 {
		handleError(httpResponse, UnavailableError{fmt.Errorf("no endpoint supports batches API")})
		return
	}

	for _, handle := range batchEPs {
		batch, err := handle.batch.CancelBatch(httpRequest.Context(), batchID)
		if err == nil {
			batch = s.rewriteBatchObjectFiles(httpRequest.Context(), scope, ownerID, handle.ep, batch)
			if writeErr := writeJSON(httpResponse, batch); writeErr != nil {
				s.logger.Errorw("Failed to encode batch cancel response", "error", writeErr)
			}
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			handleError(httpResponse, RequestTimeoutError{err})
			return
		}
	}

	handleError(httpResponse, NotFoundError{fmt.Errorf("failed to cancel batch: %s", batchID)})
}

// tokenCountResponseWithWindow augments openai.TokenCountResponse with context window
// and LiteLLM /utils/token_counter metadata.
type tokenCountResponseWithWindow struct {
	*openai.TokenCountResponse
	ContextWindow   int    `json:"context_window,omitempty"`
	RemainingTokens int    `json:"remaining_tokens,omitempty"`
	ExceedsWindow   bool   `json:"exceeds_window,omitempty"`
	RequestModel    string `json:"request_model,omitempty"`
	ModelUsed       string `json:"model_used,omitempty"`
	TokenizerType   string `json:"tokenizer_type,omitempty"`
}

// HandleCountTokens implements POST /v1/tokens/count and POST /utils/token_counter
// with context window metadata and LiteLLM prompt compatibility.
func (s *ModelProxy) HandleCountTokens(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodPost {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if httpRequest.Body != nil {
		defer func() { _ = httpRequest.Body.Close() }()
	}

	bodyBytes, err := readBoundedBody(httpResponse, httpRequest, maxInferenceBodyBytes)
	if err != nil {
		s.logger.Warnw("Failed to read token count request body", "error", err)
		writeBodyReadError(httpResponse, err)
		return
	}

	var req openai.TokenCountRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		s.logger.Warnw("Invalid token count request JSON", "reason", classifyDecodeError(err))
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid request body")
		return
	}

	if req.Text == nil && req.Prompt != "" {
		p := req.Prompt
		req.Text = &p
	}
	requestModel := strings.TrimSpace(req.Model)
	resolvedModel := s.resolveModelAlias(requestModel)
	req.Model = resolvedModel

	res, err := protocol.CountTokens(&req)
	if err != nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusBadRequest, "invalid_request_error", "invalid_request", sanitizePublicErrorMessage(err.Error(), "Invalid request"))
		return
	}

	prov, _, bareModel, parseErr := s.resolveModelIdentifier(res.Model)
	if parseErr != nil {
		bareModel = res.Model
	}
	cw := protocol.EstimateContextWindow(prov, bareModel, int(res.InputTokens))

	out := tokenCountResponseWithWindow{
		TokenCountResponse: res,
		ContextWindow:      cw.ContextWindow,
		RemainingTokens:    cw.RemainingTokens,
		ExceedsWindow:      cw.ExceedsWindow,
		RequestModel:       requestModel,
		ModelUsed:          resolvedModel,
		TokenizerType:      "estimated",
	}

	if err := writeJSON(httpResponse, out); err != nil {
		s.logger.Errorw("Failed to encode token count response", "error", err)
	}
}

// Operational endpoints: /healthz, /readyz, /health, /metrics

// HandleHealthz implements Kubernetes liveness probe (GET /healthz).
func (s *ModelProxy) HandleHealthz(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	_ = writeJSON(httpResponse, map[string]string{"status": "ok"})
}

// HandleReadyz implements Kubernetes readiness probe (GET /readyz).
// Returns 200 ONLY when at least one live constructed endpoint exists AND at least
// one endpoint is currently routable (circuit not Open and not ping-disabled); 503 otherwise.
func (s *ModelProxy) HandleReadyz(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	activeEndpoints := make([]provider.AiEndpoint, len(s.endpoints))
	copy(activeEndpoints, s.endpoints)
	unhealthy := make(map[string]bool, len(s.pingUnhealthy))
	for k, v := range s.pingUnhealthy {
		unhealthy[k] = v
	}
	configuredCount := 0
	s.endpointStatus.ForEach(func(_ string, _ ogem.ProviderStatus, _ string, _ ogem.RegionStatus, _ []*ogem.SupportedModel) bool {
		configuredCount++
		return false
	})
	s.mutex.RUnlock()

	var breakerSnaps map[string]routing.CircuitSnapshot
	if s.circuitBreakers != nil {
		breakerSnaps = s.circuitBreakers.Snapshot()
	}

	now := time.Now()
	routableCount := 0
	for _, ep := range activeEndpoints {
		if ep == nil {
			continue
		}
		pingKey := ep.Provider() + "/" + ep.Region()
		if unhealthy[pingKey] {
			continue
		}
		cbKey := ep.Provider()
		if ep.Region() != "" {
			cbKey = ep.Provider() + ":" + ep.Region()
		}
		if snap, ok := breakerSnaps[cbKey]; ok && snap.State == routing.BreakerOpen {
			if snap.OpenedUntil == nil || now.Before(*snap.OpenedUntil) {
				continue
			}
		}
		routableCount++
	}

	activeCount := len(activeEndpoints)
	if activeCount > 0 && routableCount > 0 {
		_ = writeJSON(httpResponse, map[string]any{
			"status":               "ready",
			"endpoints":            activeCount,
			"routable_endpoints":   routableCount,
			"configured_endpoints": configuredCount,
		})
		return
	}

	httpResponse.Header().Set("Content-Type", "application/json")
	httpResponse.WriteHeader(http.StatusServiceUnavailable)
	_ = json.NewEncoder(httpResponse).Encode(map[string]any{
		"status":               "not_ready",
		"endpoints":            activeCount,
		"routable_endpoints":   routableCount,
		"configured_endpoints": configuredCount,
	})
}

// HandleHealth implements GET /health returning a non-sensitive component health summary.
func (s *ModelProxy) HandleHealth(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	s.mutex.RLock()
	activeEndpoints := len(s.endpoints)
	metricsEnabled := s.monitor != nil
	cacheEnabled := s.cacheManager != nil
	hedgingEnabled := s.hedgeExecutor != nil && s.hedgeExecutor.Policy().Enabled
	startedAt := s.startedAt
	s.mutex.RUnlock()

	uptime := time.Duration(0)
	if !startedAt.IsZero() {
		uptime = time.Since(startedAt).Round(time.Second)
	}

	routingStrategy := ""
	if s.router != nil {
		routingStrategy = string(s.router.HealthSnapshot().Strategy)
	}

	payload := map[string]any{
		"status":           "ok",
		"uptime":           uptime.String(),
		"endpoints":        activeEndpoints,
		"metrics_enabled":  metricsEnabled,
		"cache_enabled":    cacheEnabled,
		"hedging_enabled":  hedgingEnabled,
		"routing_strategy": routingStrategy,
	}
	if s.circuitBreakers != nil {
		payload["circuit_breakers"] = s.circuitBreakers.Snapshot()
	}

	_ = writeJSON(httpResponse, payload)
}

// HandleMetrics implements GET /metrics serving Prometheus exposition metrics.
func (s *ModelProxy) HandleMetrics(httpResponse http.ResponseWriter, httpRequest *http.Request) {
	if httpRequest.Method != http.MethodGet && httpRequest.Method != http.MethodHead {
		protocol.WriteOpenAIError(httpResponse, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.monitor == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "metrics_disabled", "Prometheus metrics are disabled")
		return
	}
	handler := s.monitor.GetPrometheusHandler()
	if handler == nil {
		protocol.WriteOpenAIError(httpResponse, http.StatusNotFound, "not_found_error", "metrics_disabled", "Prometheus metrics handler unavailable")
		return
	}
	handler.ServeHTTP(httpResponse, httpRequest)
}
