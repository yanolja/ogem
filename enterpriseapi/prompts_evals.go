package enterpriseapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/cost"
	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/store"
)

const (
	defaultEvalModel = "gpt-4o-mini"
)

var promptTemplateVarRe = regexp.MustCompile(`\{\{\s*([a-zA-Z0-9_.-]+)\s*\}\}`)

// ExtractTemplateVariables returns the unique variable names referenced via
// {{variable}} syntax in tmpl, preserving first-seen order.
func ExtractTemplateVariables(tmpl string) []string {
	matches := promptTemplateVarRe.FindAllStringSubmatch(tmpl, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

// RenderPromptTemplate substitutes {{variable}} placeholders in tmpl using vars
// and returns the rendered text along with any unique missing variable names in
// order of appearance.
func RenderPromptTemplate(tmpl string, vars map[string]string) (string, []string) {
	var missing []string
	seenMissing := make(map[string]struct{})

	rendered := promptTemplateVarRe.ReplaceAllStringFunc(tmpl, func(match string) string {
		sub := promptTemplateVarRe.FindStringSubmatch(match)
		if len(sub) < 2 {
			return match
		}
		name := sub[1]
		if vars != nil {
			if val, ok := vars[name]; ok {
				return val
			}
		}
		if _, dup := seenMissing[name]; !dup {
			seenMissing[name] = struct{}{}
			missing = append(missing, name)
		}
		return match
	})

	return rendered, missing
}

// ResolvedPrompt holds a resolved and rendered prompt version ready for injection
// into /v1/chat/completions or /v1/responses requests.
type ResolvedPrompt struct {
	PromptID         string   `json:"prompt_id"`
	Name             string   `json:"name"`
	Version          int      `json:"version"`
	Model            string   `json:"model,omitempty"`
	SystemPrompt     string   `json:"system_prompt,omitempty"`
	Rendered         string   `json:"rendered"`
	MissingVariables []string `json:"missing_variables,omitempty"`
}

// ResolvePrompt loads a versioned prompt from st (using LatestVersion when
// version <= 0) and renders both SystemPrompt and Template with vars.
func ResolvePrompt(ctx context.Context, st *store.Store, promptID string, version int, vars map[string]string) (*ResolvedPrompt, error) {
	if st == nil {
		return nil, errors.New("enterpriseapi: store is nil")
	}
	promptID = strings.TrimSpace(promptID)
	if promptID == "" {
		return nil, errors.New("enterpriseapi: prompt_id is required")
	}
	header, err := st.GetPrompt(ctx, promptID)
	if err != nil {
		return nil, err
	}
	ver, err := st.GetPromptVersion(ctx, promptID, version)
	if err != nil {
		return nil, err
	}

	renderedSys, missingSys := RenderPromptTemplate(ver.SystemPrompt, vars)
	renderedBody, missingBody := RenderPromptTemplate(ver.Template, vars)

	seen := make(map[string]struct{}, len(missingSys)+len(missingBody))
	var missing []string
	for _, name := range append(missingSys, missingBody...) {
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			missing = append(missing, name)
		}
	}

	return &ResolvedPrompt{
		PromptID:         header.ID,
		Name:             header.Name,
		Version:          ver.Version,
		Model:            ver.Model,
		SystemPrompt:     renderedSys,
		Rendered:         renderedBody,
		MissingVariables: missing,
	}, nil
}

// --- Prompts Handler ---

// PromptsConfig configures the versioned prompt management handler.
type PromptsConfig struct {
	Store           *store.Store
	TenantExtractor TenantExtractor
	Logger          *zap.Logger
}

// PromptsHandler serves /v1/prompts* endpoints backed by *store.Store.
type PromptsHandler struct {
	store           *store.Store
	tenantExtractor TenantExtractor
	logger          *zap.Logger
}

// NewPromptsHandler constructs a PromptsHandler.
func NewPromptsHandler(cfg PromptsConfig) (*PromptsHandler, error) {
	if cfg.Store == nil {
		return nil, errors.New("enterpriseapi: store is required for PromptsHandler")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &PromptsHandler{
		store:           cfg.Store,
		tenantExtractor: cfg.TenantExtractor,
		logger:          logger,
	}, nil
}

// RegisterRoutes mounts /v1/prompts and /v1/prompts/* on mux.
func (h *PromptsHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/prompts", h)
	mux.Handle("/v1/prompts/", h)
}

// ServeHTTP dispatches /v1/prompts* requests.
func (h *PromptsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "/v1/prompts" {
		switch r.Method {
		case http.MethodPost:
			h.handleCreatePrompt(w, r)
		case http.MethodGet:
			h.handleListPrompts(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
		return
	}

	if strings.HasPrefix(path, "/v1/prompts/") {
		rel := strings.TrimPrefix(path, "/v1/prompts/")
		parts := strings.Split(rel, "/")
		switch len(parts) {
		case 1:
			id := parts[0]
			switch r.Method {
			case http.MethodGet:
				h.handleGetPrompt(w, r, id)
			case http.MethodPut:
				h.handleUpdatePrompt(w, r, id)
			case http.MethodDelete:
				h.handleDeletePrompt(w, r, id)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			}
			return
		case 2:
			id, sub := parts[0], parts[1]
			switch sub {
			case "versions":
				if r.Method != http.MethodGet {
					writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
					return
				}
				h.handleListPromptVersions(w, r, id)
				return
			case "render":
				if r.Method != http.MethodPost {
					writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
					return
				}
				h.handleRenderPrompt(w, r, id)
				return
			}
		}
	}

	writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
}

func (h *PromptsHandler) getOwnedPrompt(ctx context.Context, id string, caller TenantInfo) (*store.PromptRecord, int, error) {
	rec, err := h.store.GetPrompt(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("prompt not found")
		}
		return nil, http.StatusInternalServerError, err
	}
	if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
		return nil, http.StatusNotFound, errors.New("prompt not found")
	}
	return rec, http.StatusOK, nil
}

func combinePromptVars(sysPrompt, tmpl string, explicit []string) []string {
	if len(explicit) > 0 {
		return explicit
	}
	return ExtractTemplateVariables(sysPrompt + "\n" + tmpl)
}

func (h *PromptsHandler) handleCreatePrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name          string            `json:"name"`
		Description   string            `json:"description"`
		Template      string            `json:"template"`
		SystemPrompt  string            `json:"system_prompt"`
		Model         string            `json:"model"`
		Variables     []string          `json:"variables"`
		Tags          []string          `json:"tags"`
		Metadata      map[string]string `json:"metadata"`
		CommitMessage string            `json:"commit_message"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_name", "name is required")
		return
	}
	if strings.TrimSpace(req.Template) == "" && strings.TrimSpace(req.SystemPrompt) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_template", "template or system_prompt is required")
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	promptRec := &store.PromptRecord{
		Name:        name,
		TenantID:    caller.TenantID,
		OrgID:       caller.OrgID,
		TeamID:      caller.TeamID,
		Description: strings.TrimSpace(req.Description),
		Tags:        req.Tags,
		Metadata:    req.Metadata,
	}
	verRec := &store.PromptVersionRecord{
		Template:      req.Template,
		SystemPrompt:  req.SystemPrompt,
		Model:         strings.TrimSpace(req.Model),
		Variables:     combinePromptVars(req.SystemPrompt, req.Template, req.Variables),
		CommitMessage: strings.TrimSpace(req.CommitMessage),
		CreatedBy:     caller.UserID,
	}

	if err := h.store.CreatePrompt(r.Context(), promptRec, verRec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to create prompt")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object":         "prompt",
		"id":             promptRec.ID,
		"name":           promptRec.Name,
		"description":    promptRec.Description,
		"latest_version": promptRec.LatestVersion,
		"tags":           promptRec.Tags,
		"metadata":       promptRec.Metadata,
		"created_at":     promptRec.CreatedAt.Unix(),
		"updated_at":     promptRec.UpdatedAt.Unix(),
		"version":        verRec,
	})
}

func (h *PromptsHandler) handleListPrompts(w http.ResponseWriter, r *http.Request) {
	caller := extractTenant(h.tenantExtractor, r)
	recs, err := h.store.ListPrompts(r.Context(), caller.TenantID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list prompts")
		return
	}
	data := make([]*store.PromptRecord, 0, len(recs))
	for _, rec := range recs {
		if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
			continue
		}
		data = append(data, rec)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (h *PromptsHandler) handleGetPrompt(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	rec, status, err := h.getOwnedPrompt(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	version := 0
	if rawVer := strings.TrimSpace(r.URL.Query().Get("version")); rawVer != "" {
		v, pErr := strconv.Atoi(rawVer)
		if pErr != nil || v < 0 {
			writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_version", "version must be a positive integer")
			return
		}
		version = v
	}

	verRec, err := h.store.GetPromptVersion(r.Context(), id, version)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "version_not_found", "Prompt version not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to load prompt version")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object":         "prompt",
		"id":             rec.ID,
		"name":           rec.Name,
		"description":    rec.Description,
		"latest_version": rec.LatestVersion,
		"tags":           rec.Tags,
		"metadata":       rec.Metadata,
		"created_at":     rec.CreatedAt.Unix(),
		"updated_at":     rec.UpdatedAt.Unix(),
		"version":        verRec,
	})
}

func (h *PromptsHandler) handleUpdatePrompt(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	header, status, err := h.getOwnedPrompt(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req struct {
		Template      string   `json:"template"`
		SystemPrompt  string   `json:"system_prompt"`
		Model         string   `json:"model"`
		Variables     []string `json:"variables"`
		CommitMessage string   `json:"commit_message"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	if strings.TrimSpace(req.Template) == "" && strings.TrimSpace(req.SystemPrompt) == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_template", "template or system_prompt is required")
		return
	}

	verRec, err := h.store.AddPromptVersion(r.Context(), id, &store.PromptVersionRecord{
		Template:      req.Template,
		SystemPrompt:  req.SystemPrompt,
		Model:         strings.TrimSpace(req.Model),
		Variables:     combinePromptVars(req.SystemPrompt, req.Template, req.Variables),
		CommitMessage: strings.TrimSpace(req.CommitMessage),
		CreatedBy:     caller.UserID,
	})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to create prompt version")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"object":         "prompt",
		"id":             header.ID,
		"name":           header.Name,
		"latest_version": verRec.Version,
		"version":        verRec,
	})
}

func (h *PromptsHandler) handleDeletePrompt(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedPrompt(r.Context(), id, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	if err := h.store.DeletePrompt(r.Context(), id); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to delete prompt")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "prompt.deleted",
		"deleted": true,
	})
}

func (h *PromptsHandler) handleListPromptVersions(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedPrompt(r.Context(), id, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	versions, err := h.store.ListPromptVersions(r.Context(), id)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list prompt versions")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object":    "list",
		"prompt_id": id,
		"data":      versions,
	})
}

func (h *PromptsHandler) handleRenderPrompt(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedPrompt(r.Context(), id, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req struct {
		Version   int               `json:"version"`
		Variables map[string]string `json:"variables"`
		Defaults  map[string]string `json:"defaults"`
		Strict    *bool             `json:"strict"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	mergedVars := make(map[string]string, len(req.Defaults)+len(req.Variables))
	for k, v := range req.Defaults {
		mergedVars[k] = v
	}
	for k, v := range req.Variables {
		mergedVars[k] = v
	}

	resolved, err := ResolvePrompt(r.Context(), h.store, id, req.Version, mergedVars)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Prompt version not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "server_error", "resolve_failed", err.Error())
		return
	}

	strict := true
	if req.Strict != nil {
		strict = *req.Strict
	}
	if strict && len(resolved.MissingVariables) > 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]any{
				"message":           fmt.Sprintf("missing required prompt variables: %s", strings.Join(resolved.MissingVariables, ", ")),
				"type":              "invalid_request_error",
				"code":              "missing_variables",
				"missing_variables": resolved.MissingVariables,
			},
		})
		return
	}

	writeJSON(w, http.StatusOK, resolved)
}

// --- Evals Handler ---

// EvalsConfig configures the OpenAI-compatible /v1/evals handler.
type EvalsConfig struct {
	Store             *store.Store
	Chat              ChatFunc
	DefaultModel      string
	DefaultJudgeModel string
	SpendHook         SpendHook
	TenantExtractor   TenantExtractor
	Logger            *zap.Logger
}

// EvalsHandler serves /v1/evals* endpoints backed by *store.Store with
// deterministic graders and LLM-as-a-Judge grading.
type EvalsHandler struct {
	store             *store.Store
	chat              ChatFunc
	defaultModel      string
	defaultJudgeModel string
	spendHook         SpendHook
	tenantExtractor   TenantExtractor
	logger            *zap.Logger
}

// NewEvalsHandler constructs an EvalsHandler.
func NewEvalsHandler(cfg EvalsConfig) (*EvalsHandler, error) {
	if cfg.Store == nil {
		return nil, errors.New("enterpriseapi: store is required for EvalsHandler")
	}
	defModel := strings.TrimSpace(cfg.DefaultModel)
	if defModel == "" {
		defModel = defaultEvalModel
	}
	judgeModel := strings.TrimSpace(cfg.DefaultJudgeModel)
	if judgeModel == "" {
		judgeModel = defModel
	}
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	return &EvalsHandler{
		store:             cfg.Store,
		chat:              cfg.Chat,
		defaultModel:      defModel,
		defaultJudgeModel: judgeModel,
		spendHook:         cfg.SpendHook,
		tenantExtractor:   cfg.TenantExtractor,
		logger:            logger,
	}, nil
}

// RegisterRoutes mounts /v1/evals and /v1/evals/* on mux.
func (h *EvalsHandler) RegisterRoutes(mux *http.ServeMux) {
	if mux == nil {
		return
	}
	mux.Handle("/v1/evals", h)
	mux.Handle("/v1/evals/", h)
}

// ServeHTTP dispatches /v1/evals* requests.
func (h *EvalsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimRight(r.URL.Path, "/")
	if path == "/v1/evals" {
		switch r.Method {
		case http.MethodPost:
			h.handleCreateEval(w, r)
		case http.MethodGet:
			h.handleListEvals(w, r)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		}
		return
	}

	if strings.HasPrefix(path, "/v1/evals/") {
		rel := strings.TrimPrefix(path, "/v1/evals/")
		parts := strings.Split(rel, "/")
		switch len(parts) {
		case 1:
			id := parts[0]
			switch r.Method {
			case http.MethodGet:
				h.handleGetEval(w, r, id)
			case http.MethodDelete:
				h.handleDeleteEval(w, r, id)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			}
			return
		case 2:
			id, sub := parts[0], parts[1]
			if sub == "runs" {
				switch r.Method {
				case http.MethodPost:
					h.handleCreateEvalRun(w, r, id)
				case http.MethodGet:
					h.handleListEvalRuns(w, r, id)
				default:
					writeAPIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
				}
				return
			}
		case 3:
			id, sub, runID := parts[0], parts[1], parts[2]
			if sub == "runs" && r.Method == http.MethodGet {
				h.handleGetEvalRun(w, r, id, runID)
				return
			}
		}
	}

	writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Endpoint not found")
}

// EvalCriterion defines a single grading rule applied to each eval dataset item.
type EvalCriterion struct {
	Name               string   `json:"name,omitempty"`
	Type               string   `json:"type"`
	Expected           string   `json:"expected,omitempty"`
	Reference          string   `json:"reference,omitempty"`
	Operation          string   `json:"operation,omitempty"`
	Pattern            string   `json:"pattern,omitempty"`
	Regex              string   `json:"regex,omitempty"`
	Keys               []string `json:"keys,omitempty"`
	RequiredKeys       []string `json:"required_keys,omitempty"`
	CaseSensitive      bool     `json:"case_sensitive,omitempty"`
	TrimWhitespace     *bool    `json:"trim_whitespace,omitempty"`
	AllowMarkdownFence bool     `json:"allow_markdown_fence,omitempty"`
	Model              string   `json:"model,omitempty"`
	JudgePrompt        string   `json:"judge_prompt,omitempty"`
	Prompt             string   `json:"prompt,omitempty"`
	PassThreshold      float64  `json:"pass_threshold,omitempty"`
}

// EvalDatasetItem represents one input/expected pair evaluated during an eval run.
type EvalDatasetItem struct {
	ID       string            `json:"id,omitempty"`
	Input    string            `json:"input"`
	Expected string            `json:"expected,omitempty"`
	Output   string            `json:"output,omitempty"`
	Messages []openai.Message  `json:"messages,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
}

// EvalCriterionResult stores the grading outcome for one criterion on one item.
type EvalCriterionResult struct {
	Name   string  `json:"name,omitempty"`
	Type   string  `json:"type"`
	Passed bool    `json:"passed"`
	Score  float64 `json:"score"`
	Reason string  `json:"reason,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// EvalItemResult stores the full execution and grading details for one dataset item.
type EvalItemResult struct {
	Index    int                   `json:"index"`
	ItemID   string                `json:"item_id,omitempty"`
	Input    string                `json:"input"`
	Expected string                `json:"expected,omitempty"`
	Output   string                `json:"output"`
	Passed   bool                  `json:"passed"`
	Errored  bool                  `json:"errored,omitempty"`
	Error    string                `json:"error,omitempty"`
	Grades   []EvalCriterionResult `json:"grades"`
}

// EvalResultCounts summarizes pass/fail/error totals for an eval run.
type EvalResultCounts struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Errored int `json:"errored"`
}

func (h *EvalsHandler) getOwnedEval(ctx context.Context, id string, caller TenantInfo) (*store.EvalRecord, int, error) {
	rec, err := h.store.GetEval(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, http.StatusNotFound, errors.New("eval not found")
		}
		return nil, http.StatusInternalServerError, err
	}
	if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
		return nil, http.StatusNotFound, errors.New("eval not found")
	}
	return rec, http.StatusOK, nil
}

func toEvalResponse(rec *store.EvalRecord) map[string]any {
	var dsCfg any = map[string]any{}
	if strings.TrimSpace(rec.DataSourceConfig) != "" {
		_ = json.Unmarshal([]byte(rec.DataSourceConfig), &dsCfg)
	}
	var criteria any = []any{}
	if strings.TrimSpace(rec.TestingCriteria) != "" {
		_ = json.Unmarshal([]byte(rec.TestingCriteria), &criteria)
	}
	return map[string]any{
		"id":                 rec.ID,
		"object":             "eval",
		"name":               rec.Name,
		"data_source_config": dsCfg,
		"testing_criteria":   criteria,
		"metadata":           rec.Metadata,
		"created_at":         rec.CreatedAt.Unix(),
		"updated_at":         rec.UpdatedAt.Unix(),
	}
}

func toEvalRunResponse(rec *store.EvalRunRecord) map[string]any {
	var counts EvalResultCounts
	if strings.TrimSpace(rec.ResultCounts) != "" {
		_ = json.Unmarshal([]byte(rec.ResultCounts), &counts)
	}
	var results []EvalItemResult
	if strings.TrimSpace(rec.ResultsJSON) != "" {
		_ = json.Unmarshal([]byte(rec.ResultsJSON), &results)
	}
	out := map[string]any{
		"id":            rec.ID,
		"object":        "eval.run",
		"eval_id":       rec.EvalID,
		"name":          rec.Name,
		"status":        rec.Status,
		"model":         rec.Model,
		"result_counts": counts,
		"results":       results,
		"created_at":    rec.CreatedAt.Unix(),
	}
	if rec.ErrorMsg != "" {
		out["error"] = map[string]string{"message": rec.ErrorMsg}
	}
	if rec.CompletedAt != nil {
		out["completed_at"] = rec.CompletedAt.Unix()
	}
	return out
}

func (h *EvalsHandler) handleCreateEval(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name             string            `json:"name"`
		DataSourceConfig json.RawMessage   `json:"data_source_config"`
		TestingCriteria  []EvalCriterion   `json:"testing_criteria"`
		Metadata         map[string]string `json:"metadata"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_name", "name is required")
		return
	}

	dsJSON := "{}"
	if len(req.DataSourceConfig) > 0 && string(req.DataSourceConfig) != "null" {
		dsJSON = string(req.DataSourceConfig)
	}
	critBytes, err := json.Marshal(req.TestingCriteria)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_criteria", "Failed to serialize testing_criteria")
		return
	}

	caller := extractTenant(h.tenantExtractor, r)
	rec := &store.EvalRecord{
		Name:             name,
		TenantID:         caller.TenantID,
		OrgID:            caller.OrgID,
		TeamID:           caller.TeamID,
		DataSourceConfig: dsJSON,
		TestingCriteria:  string(critBytes),
		Metadata:         req.Metadata,
	}
	if err := h.store.CreateEval(r.Context(), rec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to create eval")
		return
	}
	writeJSON(w, http.StatusOK, toEvalResponse(rec))
}

func (h *EvalsHandler) handleListEvals(w http.ResponseWriter, r *http.Request) {
	caller := extractTenant(h.tenantExtractor, r)
	recs, err := h.store.ListEvals(r.Context(), caller.TenantID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list evals")
		return
	}
	data := make([]map[string]any, 0, len(recs))
	for _, rec := range recs {
		if !tenantCanAccess(rec.TenantID, rec.OrgID, caller) {
			continue
		}
		data = append(data, toEvalResponse(rec))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (h *EvalsHandler) handleGetEval(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	rec, status, err := h.getOwnedEval(r.Context(), id, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toEvalResponse(rec))
}

func (h *EvalsHandler) handleDeleteEval(w http.ResponseWriter, r *http.Request, id string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedEval(r.Context(), id, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	if err := h.store.DeleteEval(r.Context(), id); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to delete eval")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      id,
		"object":  "eval.deleted",
		"deleted": true,
	})
}

func (h *EvalsHandler) handleCreateEvalRun(w http.ResponseWriter, r *http.Request, evalID string) {
	caller := extractTenant(h.tenantExtractor, r)
	evalRec, status, err := h.getOwnedEval(r.Context(), evalID, caller)
	if err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}

	var req struct {
		Name            string            `json:"name"`
		Model           string            `json:"model"`
		SystemPrompt    string            `json:"system_prompt"`
		Items           []EvalDatasetItem `json:"items"`
		TestingCriteria []EvalCriterion   `json:"testing_criteria"`
		SkipInference   bool              `json:"skip_inference"`
		DataSource      *struct {
			Type   string `json:"type"`
			Model  string `json:"model"`
			Source *struct {
				Type    string `json:"type"`
				Content []struct {
					Item EvalDatasetItem `json:"item"`
				} `json:"content"`
			} `json:"source"`
		} `json:"data_source"`
	}
	if err := decodeJSONBody(r, &req, defaultMaxJSONBodyBytes); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_body", err.Error())
		return
	}

	// Collect dataset items from request.Items, OpenAI nested data_source, or stored eval data_source_config.
	items := req.Items
	if len(items) == 0 && req.DataSource != nil && req.DataSource.Source != nil {
		for _, entry := range req.DataSource.Source.Content {
			items = append(items, entry.Item)
		}
	}
	if len(items) == 0 && strings.TrimSpace(evalRec.DataSourceConfig) != "" {
		var storedDS struct {
			Items []EvalDatasetItem `json:"items"`
		}
		if json.Unmarshal([]byte(evalRec.DataSourceConfig), &storedDS) == nil {
			items = storedDS.Items
		}
	}
	if len(items) == 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "missing_items", "at least one dataset item is required")
		return
	}

	criteria := req.TestingCriteria
	if len(criteria) == 0 && strings.TrimSpace(evalRec.TestingCriteria) != "" {
		if err := json.Unmarshal([]byte(evalRec.TestingCriteria), &criteria); err != nil {
			writeAPIError(w, http.StatusInternalServerError, "server_error", "invalid_stored_criteria", "Stored testing_criteria is malformed")
			return
		}
	}
	if len(criteria) == 0 {
		criteria = []EvalCriterion{{Type: "exact_match"}}
	}

	model := strings.TrimSpace(req.Model)
	if model == "" && req.DataSource != nil {
		model = strings.TrimSpace(req.DataSource.Model)
	}
	if model == "" {
		model = h.defaultModel
	}

	counts := EvalResultCounts{Total: len(items)}
	itemResults := make([]EvalItemResult, 0, len(items))

	for idx, item := range items {
		res := EvalItemResult{
			Index:    idx,
			ItemID:   item.ID,
			Input:    item.Input,
			Expected: item.Expected,
			Output:   item.Output,
		}

		// Execute model inference unless skip_inference is set (or output pre-populated with nil ChatFunc).
		if !req.SkipInference && (item.Output == "" || h.chat != nil) {
			if h.chat == nil {
				res.Errored = true
				res.Error = "ChatFunc is not configured for eval execution"
				counts.Errored++
				itemResults = append(itemResults, res)
				continue
			}
			msgs := item.Messages
			if len(msgs) == 0 {
				if strings.TrimSpace(req.SystemPrompt) != "" {
					msgs = append(msgs, newTextMessage("system", req.SystemPrompt))
				}
				msgs = append(msgs, newTextMessage("user", item.Input))
			}
			chatResp, chatErr := h.chat(r.Context(), &openai.ChatCompletionRequest{
				Model:    model,
				Messages: msgs,
			})
			if chatErr != nil {
				res.Errored = true
				res.Error = fmt.Sprintf("inference failed: %v", chatErr)
				counts.Errored++
				itemResults = append(itemResults, res)
				continue
			}
			res.Output = extractChatMessageText(chatResp)
			usedModel := chatResp.Model
			if usedModel == "" {
				usedModel = model
			}
			emitSpend(r.Context(), h.spendHook, SpendEvent{
				Provider:     "eval",
				Model:        usedModel,
				Operation:    "eval_inference",
				InputTokens:  int(chatResp.Usage.PromptTokens),
				OutputTokens: int(chatResp.Usage.CompletionTokens),
				CostUSD:      cost.RoundUSD(cost.CalculateChatCost(usedModel, chatResp.Usage)),
				Tenant:       caller,
			})
		}

		allPassed := true
		anyErrored := false
		for _, crit := range criteria {
			grade := h.gradeCriterion(r.Context(), crit, model, item, res.Output, caller)
			res.Grades = append(res.Grades, grade)
			if grade.Error != "" {
				anyErrored = true
				allPassed = false
			} else if !grade.Passed {
				allPassed = false
			}
		}

		if anyErrored {
			res.Errored = true
			counts.Errored++
		} else if allPassed {
			res.Passed = true
			counts.Passed++
		} else {
			counts.Failed++
		}
		itemResults = append(itemResults, res)
	}

	countsBytes, _ := json.Marshal(counts)
	resultsBytes, _ := json.Marshal(itemResults)
	now := time.Now().UTC()

	runStatus := "completed"
	if counts.Errored == counts.Total && counts.Total > 0 {
		runStatus = "failed"
	}

	runRec := &store.EvalRunRecord{
		EvalID:       evalID,
		Name:         strings.TrimSpace(req.Name),
		Status:       runStatus,
		Model:        model,
		ResultCounts: string(countsBytes),
		ResultsJSON:  string(resultsBytes),
		CompletedAt:  &now,
	}
	if err := h.store.SaveEvalRun(r.Context(), runRec); err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to save eval run")
		return
	}

	writeJSON(w, http.StatusOK, toEvalRunResponse(runRec))
}

func (h *EvalsHandler) handleListEvalRuns(w http.ResponseWriter, r *http.Request, evalID string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedEval(r.Context(), evalID, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	runs, err := h.store.ListEvalRuns(r.Context(), evalID)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to list eval runs")
		return
	}
	data := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		data = append(data, toEvalRunResponse(run))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (h *EvalsHandler) handleGetEvalRun(w http.ResponseWriter, r *http.Request, evalID, runID string) {
	caller := extractTenant(h.tenantExtractor, r)
	if _, status, err := h.getOwnedEval(r.Context(), evalID, caller); err != nil {
		writeAPIError(w, status, "invalid_request_error", "not_found", err.Error())
		return
	}
	run, err := h.store.GetEvalRun(r.Context(), evalID, runID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeAPIError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Eval run not found")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "server_error", "store_error", "Failed to load eval run")
		return
	}
	writeJSON(w, http.StatusOK, toEvalRunResponse(run))
}

// --- Graders ---

func (h *EvalsHandler) gradeCriterion(
	ctx context.Context,
	crit EvalCriterion,
	runModel string,
	item EvalDatasetItem,
	output string,
	caller TenantInfo,
) EvalCriterionResult {
	kind := strings.ToLower(strings.TrimSpace(crit.Type))
	expected := crit.Expected
	if expected == "" {
		expected = crit.Reference
	}
	if expected == "" {
		expected = item.Expected
	}

	trimWS := true
	if crit.TrimWhitespace != nil {
		trimWS = *crit.TrimWhitespace
	}

	switch kind {
	case "exact_match":
		got := output
		want := expected
		if trimWS {
			got = strings.TrimSpace(got)
			want = strings.TrimSpace(want)
		}
		var ok bool
		if crit.CaseSensitive {
			ok = got == want
		} else {
			ok = strings.EqualFold(got, want)
		}
		score := 0.0
		reason := "output did not match expected"
		if ok {
			score = 1.0
			reason = "exact match"
		}
		return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: ok, Score: score, Reason: reason}

	case "contains", "string_check":
		op := strings.ToLower(strings.TrimSpace(crit.Operation))
		if op == "" {
			op = "contains"
		}
		got := output
		want := expected
		if trimWS {
			got = strings.TrimSpace(got)
			want = strings.TrimSpace(want)
		}
		var ok bool
		switch op {
		case "eq":
			if crit.CaseSensitive {
				ok = got == want
			} else {
				ok = strings.EqualFold(got, want)
			}
		case "ne":
			if crit.CaseSensitive {
				ok = got != want
			} else {
				ok = !strings.EqualFold(got, want)
			}
		case "like":
			ok = strings.Contains(got, want)
		case "ilike":
			ok = strings.Contains(strings.ToLower(got), strings.ToLower(want))
		default:
			if crit.CaseSensitive {
				ok = strings.Contains(got, want)
			} else {
				ok = strings.Contains(strings.ToLower(got), strings.ToLower(want))
			}
		}
		score := 0.0
		reason := fmt.Sprintf("output failed %s check against %q", op, want)
		if ok {
			score = 1.0
			reason = fmt.Sprintf("output matched %s check", op)
		}
		return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: ok, Score: score, Reason: reason}

	case "regex":
		pattern := crit.Pattern
		if pattern == "" {
			pattern = crit.Regex
		}
		if pattern == "" {
			pattern = expected
		}
		if pattern == "" {
			return EvalCriterionResult{Name: crit.Name, Type: kind, Error: "regex pattern is required"}
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return EvalCriterionResult{Name: crit.Name, Type: kind, Error: fmt.Sprintf("invalid regex: %v", err)}
		}
		ok := re.MatchString(output)
		score := 0.0
		reason := "output did not match regex"
		if ok {
			score = 1.0
			reason = "output matched regex"
		}
		return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: ok, Score: score, Reason: reason}

	case "json_valid":
		candidate := strings.TrimSpace(output)
		if crit.AllowMarkdownFence {
			candidate = stripJSONMarkdownFence(candidate)
		}
		ok := json.Valid([]byte(candidate))
		score := 0.0
		reason := "output is not valid JSON"
		if ok {
			score = 1.0
			reason = "valid JSON"
		}
		return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: ok, Score: score, Reason: reason}

	case "json_keys":
		candidate := strings.TrimSpace(output)
		if crit.AllowMarkdownFence {
			candidate = stripJSONMarkdownFence(candidate)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(candidate), &obj); err != nil {
			return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: false, Score: 0, Reason: "output is not a JSON object"}
		}
		reqKeys := crit.RequiredKeys
		if len(reqKeys) == 0 {
			reqKeys = crit.Keys
		}
		if len(reqKeys) == 0 {
			return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: true, Score: 1.0, Reason: "valid JSON object"}
		}
		var missing []string
		found := 0
		for _, keyPath := range reqKeys {
			if jsonObjectHasKeyPath(obj, keyPath) {
				found++
			} else {
				missing = append(missing, keyPath)
			}
		}
		score := float64(found) / float64(len(reqKeys))
		if len(missing) == 0 {
			return EvalCriterionResult{Name: crit.Name, Type: kind, Passed: true, Score: 1.0, Reason: "all required JSON keys present"}
		}
		return EvalCriterionResult{
			Name:   crit.Name,
			Type:   kind,
			Passed: false,
			Score:  score,
			Reason: fmt.Sprintf("missing JSON keys: %s", strings.Join(missing, ", ")),
		}

	case "llm_judge", "score_model", "label_model":
		return h.gradeLLMJudge(ctx, crit, runModel, item, output, expected, caller)

	default:
		return EvalCriterionResult{
			Name:  crit.Name,
			Type:  kind,
			Error: fmt.Sprintf("unsupported grader type %q", crit.Type),
		}
	}
}

func (h *EvalsHandler) gradeLLMJudge(
	ctx context.Context,
	crit EvalCriterion,
	runModel string,
	item EvalDatasetItem,
	output, expected string,
	caller TenantInfo,
) EvalCriterionResult {
	if h.chat == nil {
		return EvalCriterionResult{Name: crit.Name, Type: crit.Type, Error: "ChatFunc is required for llm_judge grader"}
	}

	judgeModel := strings.TrimSpace(crit.Model)
	if judgeModel == "" {
		judgeModel = h.defaultJudgeModel
	}
	if judgeModel == "" {
		judgeModel = runModel
	}

	tmpl := strings.TrimSpace(crit.JudgePrompt)
	if tmpl == "" {
		tmpl = strings.TrimSpace(crit.Prompt)
	}
	var judgeUserPrompt string
	if tmpl != "" {
		judgeUserPrompt, _ = RenderPromptTemplate(tmpl, map[string]string{
			"input":    item.Input,
			"output":   output,
			"expected": expected,
		})
	} else {
		judgeUserPrompt = fmt.Sprintf(
			"Evaluate whether the model output accurately satisfies the expected answer for the given input.\n\nInput:\n%s\n\nExpected:\n%s\n\nModel Output:\n%s\n\nRespond ONLY with a valid JSON object of the form: {\"passed\": true|false, \"score\": 0.0-1.0, \"reason\": \"brief explanation\"}.",
			item.Input, expected, output,
		)
	}

	judgeResp, err := h.chat(ctx, &openai.ChatCompletionRequest{
		Model: judgeModel,
		Messages: []openai.Message{
			newTextMessage("system", "You are an impartial evaluation grader. Return ONLY valid JSON with boolean field 'passed', numeric field 'score' in [0, 1], and string field 'reason'."),
			newTextMessage("user", judgeUserPrompt),
		},
	})
	if err != nil {
		return EvalCriterionResult{Name: crit.Name, Type: crit.Type, Error: fmt.Sprintf("llm_judge call failed: %v", err)}
	}

	usedModel := judgeResp.Model
	if usedModel == "" {
		usedModel = judgeModel
	}
	emitSpend(ctx, h.spendHook, SpendEvent{
		Provider:     "eval_judge",
		Model:        usedModel,
		Operation:    "eval_llm_judge",
		InputTokens:  int(judgeResp.Usage.PromptTokens),
		OutputTokens: int(judgeResp.Usage.CompletionTokens),
		CostUSD:      cost.RoundUSD(cost.CalculateChatCost(usedModel, judgeResp.Usage)),
		Tenant:       caller,
	})

	raw := stripJSONMarkdownFence(strings.TrimSpace(extractChatMessageText(judgeResp)))
	var parsed struct {
		Passed *bool    `json:"passed"`
		Pass   *bool    `json:"pass"`
		Score  *float64 `json:"score"`
		Reason string   `json:"reason"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return EvalCriterionResult{
			Name:  crit.Name,
			Type:  crit.Type,
			Error: fmt.Sprintf("failed to parse llm_judge JSON response: %v", err),
		}
	}

	score := 0.0
	if parsed.Score != nil {
		score = *parsed.Score
		if score < 0 {
			score = 0
		}
		if score > 1 {
			score = 1
		}
	}

	var passed bool
	switch {
	case parsed.Passed != nil:
		passed = *parsed.Passed
	case parsed.Pass != nil:
		passed = *parsed.Pass
	case crit.PassThreshold > 0:
		passed = score >= crit.PassThreshold
	default:
		passed = score >= 0.5
	}
	if crit.PassThreshold > 0 && parsed.Score != nil && score < crit.PassThreshold {
		passed = false
	}
	if parsed.Score == nil {
		if passed {
			score = 1.0
		} else {
			score = 0.0
		}
	}

	return EvalCriterionResult{
		Name:   crit.Name,
		Type:   crit.Type,
		Passed: passed,
		Score:  score,
		Reason: strings.TrimSpace(parsed.Reason),
	}
}

func stripJSONMarkdownFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "```") {
		return trimmed
	}
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 2 {
		return trimmed
	}
	start := 1
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "```" {
		end--
	}
	return strings.TrimSpace(strings.Join(lines[start:end], "\n"))
}

func jsonObjectHasKeyPath(obj map[string]any, keyPath string) bool {
	parts := strings.Split(keyPath, ".")
	var cur any = obj
	for _, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return false
		}
		next, exists := m[part]
		if !exists {
			return false
		}
		cur = next
	}
	return true
}
