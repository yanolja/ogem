package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/store"
)

const (
	// HeaderMCPToolset selects a named toolset for a request, further restricting
	// exposed and callable tools beyond policy allowlists.
	HeaderMCPToolset = "X-MCP-Toolset"

	// VirtualToolSearchName is the built-in virtual tool registered when EnableToolSearch is true.
	VirtualToolSearchName = "ogem_search_tools"

	defaultToolSearchLimit = 10
	maxToolSearchLimit     = 50

	bm25K1 = 1.5
	bm25B  = 0.75
)

type toolsetContextKey struct{}

// WithToolset binds a named toolset (or comma-separated toolset names) to ctx.
func WithToolset(ctx context.Context, toolset string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, toolsetContextKey{}, strings.TrimSpace(toolset))
}

// ToolsetFromContext retrieves the named toolset bound to ctx, or empty string if unset.
func ToolsetFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if ts, ok := ctx.Value(toolsetContextKey{}).(string); ok {
		return strings.TrimSpace(ts)
	}
	return ""
}

// EnterpriseConfig bundles optional enterprise MCP gateway extensions.
type EnterpriseConfig struct {
	Toolsets         map[string][]string  `yaml:"toolsets,omitempty" json:"toolsets,omitempty"`
	ToolCosts        map[string]float64   `yaml:"tool_costs,omitempty" json:"tool_costs,omitempty"`
	MeteringHook     ToolMeteringHook     `yaml:"-" json:"-"`
	PreGuardrails    *guardrails.Pipeline `yaml:"-" json:"-"`
	PostGuardrails   *guardrails.Pipeline `yaml:"-" json:"-"`
	EnableToolSearch bool                 `yaml:"enable_tool_search,omitempty" json:"enable_tool_search,omitempty"`
}

// ToolInvocationEvent captures cost, latency, and outcome metadata emitted for every tools/call.
type ToolInvocationEvent struct {
	ToolName  string        `json:"tool_name"`
	Server    string        `json:"server"`
	Duration  time.Duration `json:"duration"`
	Success   bool          `json:"success"`
	CostUSD   float64       `json:"cost_usd"`
	Denied    bool          `json:"denied,omitempty"`
	Blocked   bool          `json:"blocked,omitempty"`
	Error     string        `json:"error,omitempty"`
	CallerID  string        `json:"caller_id,omitempty"`
	Timestamp time.Time     `json:"timestamp"`
}

// ToolMeteringHook receives a ToolInvocationEvent for every tools/call processed by Gateway.
type ToolMeteringHook func(ctx context.Context, event ToolInvocationEvent)

// ServerStatus reports runtime metadata for a configured upstream MCP server.
type ServerStatus struct {
	Name                 string        `json:"name"`
	Transport            string        `json:"transport"`
	URL                  string        `json:"url,omitempty"`
	Command              string        `json:"command,omitempty"`
	Enabled              bool          `json:"enabled"`
	Connected            bool          `json:"connected"`
	Timeout              time.Duration `json:"timeout,omitempty"`
	AllowPrivateNetworks bool          `json:"allow_private_networks,omitempty"`
	AuthMode             string        `json:"auth_mode,omitempty"`
}

// ToolSearchMatch represents a single ranked match returned by ogem_search_tools.
type ToolSearchMatch struct {
	Name        string          `json:"name"`
	Title       string          `json:"title,omitempty"`
	Server      string          `json:"server"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
	Score       float64         `json:"score"`
}

// ToolSearchResult is the JSON payload returned by ogem_search_tools.
type ToolSearchResult struct {
	Query        string            `json:"query"`
	TotalMatches int               `json:"total_matches"`
	Tools        []ToolSearchMatch `json:"tools"`
}

// ConfigureEnterprise atomically applies all enterprise MCP extensions to Gateway.
func (g *Gateway) ConfigureEnterprise(cfg EnterpriseConfig) {
	if g == nil {
		return
	}
	g.SetToolsets(cfg.Toolsets)
	g.SetToolCosts(cfg.ToolCosts)
	g.SetMeteringHook(cfg.MeteringHook)
	g.SetGuardrails(cfg.PreGuardrails, cfg.PostGuardrails)
	g.SetEnableToolSearch(cfg.EnableToolSearch)
}

// SetToolsets configures named toolsets mapping toolset name -> permitted tool patterns.
// Patterns follow the same exact and prefix-glob syntax as ToolPolicy ("*", "github.*", "github.search_code").
func (g *Gateway) SetToolsets(toolsets map[string][]string) {
	if g == nil {
		return
	}
	var cloned map[string][]string
	if len(toolsets) > 0 {
		cloned = make(map[string][]string, len(toolsets))
		for k, patterns := range toolsets {
			name := strings.TrimSpace(k)
			if name == "" {
				continue
			}
			cp := make([]string, len(patterns))
			copy(cp, patterns)
			cloned[name] = cp
		}
	}
	g.enterpriseMu.Lock()
	g.toolsets = cloned
	g.enterpriseMu.Unlock()
}

// GetToolsets returns a deep copy of the configured named toolsets.
func (g *Gateway) GetToolsets() map[string][]string {
	if g == nil {
		return nil
	}
	g.enterpriseMu.RLock()
	defer g.enterpriseMu.RUnlock()
	if len(g.toolsets) == 0 {
		return nil
	}
	out := make(map[string][]string, len(g.toolsets))
	for k, patterns := range g.toolsets {
		cp := make([]string, len(patterns))
		copy(cp, patterns)
		out[k] = cp
	}
	return out
}

// SetToolCosts configures per-tool USD pricing keyed by namespaced tool name ("github.create_issue"),
// server wildcard ("github.*"), or global fallback ("*").
func (g *Gateway) SetToolCosts(costs map[string]float64) {
	if g == nil {
		return
	}
	var cloned map[string]float64
	if len(costs) > 0 {
		cloned = make(map[string]float64, len(costs))
		for k, v := range costs {
			key := strings.TrimSpace(k)
			if key == "" || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			cloned[key] = v
		}
	}
	g.enterpriseMu.Lock()
	g.toolCosts = cloned
	g.enterpriseMu.Unlock()
}

// ResolveToolCost returns the configured USD cost for namespacedTool using exact,
// server-wildcard ("<server>.*"), or global ("*") precedence.
func (g *Gateway) ResolveToolCost(namespacedTool string) float64 {
	if g == nil {
		return 0
	}
	g.enterpriseMu.RLock()
	defer g.enterpriseMu.RUnlock()
	if len(g.toolCosts) == 0 {
		return 0
	}
	if cost, ok := g.toolCosts[namespacedTool]; ok {
		return cost
	}
	if server, _, ok := SplitNamespacedTool(namespacedTool); ok {
		if cost, ok := g.toolCosts[server+".*"]; ok {
			return cost
		}
	}
	if cost, ok := g.toolCosts["*"]; ok {
		return cost
	}
	return 0
}

// SetMeteringHook registers a callback invoked on every tools/call invocation.
func (g *Gateway) SetMeteringHook(hook ToolMeteringHook) {
	if g == nil {
		return
	}
	g.enterpriseMu.Lock()
	g.meteringHook = hook
	g.enterpriseMu.Unlock()
}

// SetGuardrails attaches pre_mcp_call and post_mcp_call guardrails.Pipeline evaluators.
func (g *Gateway) SetGuardrails(pre, post *guardrails.Pipeline) {
	if g == nil {
		return
	}
	g.enterpriseMu.Lock()
	g.preGuardrails = pre
	g.postGuardrails = post
	g.enterpriseMu.Unlock()
}

// SetEnableToolSearch enables or disables the built-in BM25/trigram virtual tool ogem_search_tools.
func (g *Gateway) SetEnableToolSearch(enabled bool) {
	if g == nil {
		return
	}
	g.enterpriseMu.Lock()
	g.enableToolSearch = enabled
	g.enterpriseMu.Unlock()
}

func (g *Gateway) isToolSearchEnabled() bool {
	if g == nil {
		return false
	}
	g.enterpriseMu.RLock()
	enabled := g.enableToolSearch
	g.enterpriseMu.RUnlock()
	return enabled
}

func (g *Gateway) isToolAllowedByToolset(ctx context.Context, namespacedTool string) bool {
	requested := ToolsetFromContext(ctx)
	if requested == "" {
		return true
	}

	g.enterpriseMu.RLock()
	toolsets := g.toolsets
	g.enterpriseMu.RUnlock()

	// Fail closed when a toolset is requested but not defined.
	if len(toolsets) == 0 {
		return false
	}

	if patterns, ok := toolsets[requested]; ok {
		return MatchToolPattern(patterns, namespacedTool)
	}

	if !strings.Contains(requested, ",") {
		return false
	}

	parts := strings.Split(requested, ",")
	matchedAny := false
	validParts := 0
	for _, raw := range parts {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		patterns, ok := toolsets[name]
		if !ok {
			// Unknown toolset in list fails closed.
			return false
		}
		validParts++
		if MatchToolPattern(patterns, namespacedTool) {
			matchedAny = true
		}
	}
	return validParts > 0 && matchedAny
}

func (g *Gateway) emitMetering(ctx context.Context, event ToolInvocationEvent) {
	if g == nil {
		return
	}
	g.enterpriseMu.RLock()
	hook := g.meteringHook
	g.enterpriseMu.RUnlock()
	if hook == nil {
		return
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = g.now().UTC()
	}
	if event.CallerID == "" {
		event.CallerID = callerSessionKey(ctx)
	}
	hook(ctx, event)
}

func (g *Gateway) evaluatePreToolGuardrails(
	ctx context.Context,
	serverName, namespacedTool string,
	args json.RawMessage,
) (json.RawMessage, error) {
	g.enterpriseMu.RLock()
	pre := g.preGuardrails
	g.enterpriseMu.RUnlock()
	if pre == nil {
		return args, nil
	}

	meta := map[string]string{
		"mcp_phase":  "pre_mcp_call",
		"mcp_tool":   namespacedTool,
		"mcp_server": serverName,
	}
	return evaluateJSONPayloadWithGuardrails(ctx, pre, guardrails.PhasePreCall, namespacedTool, callerSessionKey(ctx), meta, args)
}

func (g *Gateway) evaluatePostToolGuardrails(
	ctx context.Context,
	serverName, namespacedTool string,
	res *ToolCallResult,
) (*ToolCallResult, error) {
	if res == nil {
		return nil, nil
	}
	g.enterpriseMu.RLock()
	post := g.postGuardrails
	g.enterpriseMu.RUnlock()
	if post == nil {
		return res, nil
	}

	meta := map[string]string{
		"mcp_phase":  "post_mcp_call",
		"mcp_tool":   namespacedTool,
		"mcp_server": serverName,
	}
	tenantID := callerSessionKey(ctx)

	cloned := &ToolCallResult{
		Content:           make([]ContentItem, len(res.Content)),
		StructuredContent: cloneRawMessage(res.StructuredContent),
		IsError:           res.IsError,
	}
	copy(cloned.Content, res.Content)

	for i := range cloned.Content {
		if cloned.Content[i].Text == "" {
			continue
		}
		evalRes, err := post.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    guardrails.PhasePostCall,
			Model:    namespacedTool,
			TenantID: tenantID,
			Content:  cloned.Content[i].Text,
			Metadata: meta,
		})
		if err != nil || evalRes.Action == guardrails.ActionBlock {
			reason := evalRes.Reason
			if reason == "" && err != nil {
				reason = err.Error()
			}
			return nil, fmt.Errorf("%w: %s", ErrGuardrailBlocked, sanitizeErrorMessage(reason))
		}
		if evalRes.Action == guardrails.ActionMask {
			cloned.Content[i].Text = evalRes.ModifiedContent
		}
	}

	if len(bytes.TrimSpace(cloned.StructuredContent)) > 0 {
		updated, err := evaluateJSONPayloadWithGuardrails(
			ctx, post, guardrails.PhasePostCall, namespacedTool, tenantID, meta, cloned.StructuredContent,
		)
		if err != nil {
			return nil, err
		}
		cloned.StructuredContent = updated
	}

	return cloned, nil
}

func evaluateJSONPayloadWithGuardrails(
	ctx context.Context,
	pipeline *guardrails.Pipeline,
	phase guardrails.Phase,
	model, tenantID string,
	meta map[string]string,
	raw json.RawMessage,
) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = json.RawMessage("{}")
	}

	var decoded any
	if err := json.Unmarshal(trimmed, &decoded); err != nil {
		// Fall back to evaluating raw string if payload is not valid JSON.
		evalRes, evalErr := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    phase,
			Model:    model,
			TenantID: tenantID,
			Content:  string(trimmed),
			Metadata: meta,
		})
		if evalErr != nil || evalRes.Action == guardrails.ActionBlock {
			return nil, guardrailBlockErr(evalRes, evalErr)
		}
		if evalRes.Action == guardrails.ActionMask && json.Valid([]byte(evalRes.ModifiedContent)) {
			return json.RawMessage(evalRes.ModifiedContent), nil
		}
		return raw, nil
	}

	evaluatedStrings := 0
	modified := false

	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch typed := v.(type) {
		case string:
			evaluatedStrings++
			evalRes, err := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    phase,
				Model:    model,
				TenantID: tenantID,
				Content:  typed,
				Metadata: meta,
			})
			if err != nil || evalRes.Action == guardrails.ActionBlock {
				return nil, guardrailBlockErr(evalRes, err)
			}
			if evalRes.Action == guardrails.ActionMask {
				modified = true
				return evalRes.ModifiedContent, nil
			}
			return typed, nil
		case []any:
			out := make([]any, len(typed))
			for i, elem := range typed {
				next, err := walk(elem)
				if err != nil {
					return nil, err
				}
				out[i] = next
			}
			return out, nil
		case map[string]any:
			out := make(map[string]any, len(typed))
			keys := make([]string, 0, len(typed))
			for k := range typed {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				next, err := walk(typed[k])
				if err != nil {
					return nil, err
				}
				out[k] = next
			}
			return out, nil
		default:
			return v, nil
		}
	}

	updatedVal, err := walk(decoded)
	if err != nil {
		return nil, err
	}

	if evaluatedStrings == 0 {
		evalRes, evalErr := pipeline.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    phase,
			Model:    model,
			TenantID: tenantID,
			Content:  string(trimmed),
			Metadata: meta,
		})
		if evalErr != nil || evalRes.Action == guardrails.ActionBlock {
			return nil, guardrailBlockErr(evalRes, evalErr)
		}
		if evalRes.Action == guardrails.ActionMask && json.Valid([]byte(evalRes.ModifiedContent)) {
			return json.RawMessage(evalRes.ModifiedContent), nil
		}
		return raw, nil
	}

	if !modified {
		return raw, nil
	}

	encoded, err := json.Marshal(updatedVal)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal guardrail-redacted JSON: %w", err)
	}
	return encoded, nil
}

func guardrailBlockErr(res guardrails.EvaluationResult, err error) error {
	reason := res.Reason
	if reason == "" && err != nil {
		reason = err.Error()
	}
	if reason == "" {
		reason = "blocked by policy"
	}
	return fmt.Errorf("%w: %s", ErrGuardrailBlocked, sanitizeErrorMessage(reason))
}

func virtualToolSearchDefinition() ToolDefinition {
	return ToolDefinition{
		Name:        VirtualToolSearchName,
		Title:       "Search Authorized MCP Tools",
		Description: "Search and rank authorized MCP tools across all connected servers by keyword, description, and schema parameters.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Search query describing the desired tool or capability."},"limit":{"type":"integer","description":"Maximum number of tools to return (default 10, max 50).","minimum":1,"maximum":50}},"required":["query"]}`),
		Server:      "ogem",
	}
}

type toolSearchArgs struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

func (g *Gateway) executeVirtualToolSearch(ctx context.Context, args json.RawMessage) (*ToolCallResult, error) {
	var params toolSearchArgs
	trimmed := bytes.TrimSpace(args)
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &params); err != nil {
			return nil, fmt.Errorf("%w: invalid ogem_search_tools arguments", ErrToolNotFound)
		}
	}

	limit := params.Limit
	if limit <= 0 {
		limit = defaultToolSearchLimit
	}
	if limit > maxToolSearchLimit {
		limit = maxToolSearchLimit
	}

	upstreamTools, err := g.listUpstreamTools(ctx)
	if err != nil {
		return nil, err
	}

	matches := RankToolsBM25(upstreamTools, params.Query, limit)
	payload := ToolSearchResult{
		Query:        params.Query,
		TotalMatches: len(matches),
		Tools:        matches,
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to encode tool search results: %w", err)
	}

	return &ToolCallResult{
		Content: []ContentItem{
			{
				Type: "text",
				Text: string(encoded),
			},
		},
		StructuredContent: encoded,
	}, nil
}

// RankToolsBM25 ranks tools against query using Robertson-Sparck Jones BM25 over
// weighted tool names, schema property names/descriptions, and tool descriptions,
// combined with character trigram Dice similarity and token prefix matching.
func RankToolsBM25(tools []ToolDefinition, query string, limit int) []ToolSearchMatch {
	if len(tools) == 0 {
		return []ToolSearchMatch{}
	}
	if limit <= 0 {
		limit = defaultToolSearchLimit
	}
	if limit > maxToolSearchLimit {
		limit = maxToolSearchLimit
	}

	queryTrimmed := strings.TrimSpace(query)
	if queryTrimmed == "" {
		sorted := make([]ToolDefinition, len(tools))
		copy(sorted, tools)
		sort.Slice(sorted, func(i, j int) bool {
			return sorted[i].Name < sorted[j].Name
		})
		if len(sorted) > limit {
			sorted = sorted[:limit]
		}
		out := make([]ToolSearchMatch, 0, len(sorted))
		for _, t := range sorted {
			out = append(out, ToolSearchMatch{
				Name:        t.Name,
				Title:       t.Title,
				Server:      t.Server,
				Description: t.Description,
				InputSchema: cloneRawMessage(t.InputSchema),
				Score:       0,
			})
		}
		return out
	}

	queryTokens := tokenizeSearchText(queryTrimmed)
	queryTrigrams := buildTrigramSet(strings.ToLower(queryTrimmed))

	type indexedTool struct {
		tool      ToolDefinition
		tf        map[string]float64
		docLen    float64
		allTokens []string
		trigrams  map[string]struct{}
	}

	docs := make([]indexedTool, len(tools))
	df := make(map[string]int)
	totalLen := 0.0

	for i, t := range tools {
		tf := make(map[string]float64)
		seenInDoc := make(map[string]struct{})
		allToks := make([]string, 0, 16)

		addTokens := func(tokens []string, weight float64) {
			for _, tok := range tokens {
				tf[tok] += weight
				if _, ok := seenInDoc[tok]; !ok {
					seenInDoc[tok] = struct{}{}
					df[tok]++
					allToks = append(allToks, tok)
				}
			}
		}

		nameTokens := tokenizeSearchText(t.Name + " " + t.Title)
		descTokens := tokenizeSearchText(t.Description)
		propText := extractSchemaPropertyText(t.InputSchema)
		propTokens := tokenizeSearchText(propText)

		addTokens(nameTokens, 3.0)
		addTokens(propTokens, 2.0)
		addTokens(descTokens, 1.5)

		docLen := 0.0
		for _, w := range tf {
			docLen += w
		}
		if docLen == 0 {
			docLen = 1
		}
		totalLen += docLen

		combinedText := strings.ToLower(strings.TrimSpace(t.Name + " " + t.Title + " " + t.Description + " " + propText))
		docs[i] = indexedTool{
			tool:      t,
			tf:        tf,
			docLen:    docLen,
			allTokens: allToks,
			trigrams:  buildTrigramSet(combinedText),
		}
	}

	numDocs := float64(len(docs))
	avgDocLen := totalLen / numDocs
	if avgDocLen <= 0 {
		avgDocLen = 1
	}

	uniqueQueryTokens := make([]string, 0, len(queryTokens))
	seenQ := make(map[string]struct{}, len(queryTokens))
	for _, qt := range queryTokens {
		if _, ok := seenQ[qt]; !ok {
			seenQ[qt] = struct{}{}
			uniqueQueryTokens = append(uniqueQueryTokens, qt)
		}
	}

	matches := make([]ToolSearchMatch, 0, len(docs))
	for _, doc := range docs {
		bm25Score := 0.0
		prefixBonus := 0.0

		for _, qt := range uniqueQueryTokens {
			if freq := doc.tf[qt]; freq > 0 {
				docFreq := float64(df[qt])
				idf := math.Log((numDocs-docFreq+0.5)/(docFreq+0.5) + 1.0)
				denom := freq + bm25K1*(1.0-bm25B+bm25B*(doc.docLen/avgDocLen))
				bm25Score += idf * ((freq * (bm25K1 + 1.0)) / denom)
			} else if len(qt) >= 3 {
				// Partial prefix/substring token match bonus for stems (e.g. "repo" -> "repository").
				for _, dt := range doc.allTokens {
					if strings.HasPrefix(dt, qt) || strings.Contains(dt, qt) {
						prefixBonus += 0.35
						break
					}
				}
			}
		}

		trigramSim := trigramDiceSimilarity(queryTrigrams, doc.trigrams)
		score := bm25Score + prefixBonus + 2.0*trigramSim

		// Require meaningful textual or trigram signal to avoid returning unrelated noise.
		if bm25Score == 0 && prefixBonus == 0 && trigramSim < 0.08 {
			continue
		}

		matches = append(matches, ToolSearchMatch{
			Name:        doc.tool.Name,
			Title:       doc.tool.Title,
			Server:      doc.tool.Server,
			Description: doc.tool.Description,
			InputSchema: cloneRawMessage(doc.tool.InputSchema),
			Score:       math.Round(score*10000) / 10000,
		})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		return matches[i].Name < matches[j].Name
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func tokenizeSearchText(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	// Split on non-alphanumeric separators AND camelCase boundaries.
	var tokens []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tok := strings.ToLower(buf.String())
		buf.Reset()
		if len(tok) > 0 {
			tokens = append(tokens, tok)
		}
	}

	var prev rune
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			prev = 0
			continue
		}
		if unicode.IsUpper(r) && prev != 0 && unicode.IsLower(prev) {
			flush()
		}
		buf.WriteRune(unicode.ToLower(r))
		prev = r
	}
	flush()
	return tokens
}

func extractSchemaPropertyText(schema json.RawMessage) string {
	if len(bytes.TrimSpace(schema)) == 0 {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal(schema, &root); err != nil {
		return ""
	}
	var parts []string
	var walk func(obj map[string]any, depth int)
	walk = func(obj map[string]any, depth int) {
		if depth > 6 || obj == nil {
			return
		}
		if props, ok := obj["properties"].(map[string]any); ok {
			keys := make([]string, 0, len(props))
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				parts = append(parts, k)
				if sub, ok := props[k].(map[string]any); ok {
					if desc, ok := sub["description"].(string); ok && desc != "" {
						parts = append(parts, desc)
					}
					walk(sub, depth+1)
				}
			}
		}
		if items, ok := obj["items"].(map[string]any); ok {
			walk(items, depth+1)
		}
	}
	walk(root, 0)
	return strings.Join(parts, " ")
}

func buildTrigramSet(s string) map[string]struct{} {
	runes := []rune(strings.TrimSpace(s))
	if len(runes) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	if len(runes) < 3 {
		out[string(runes)] = struct{}{}
		return out
	}
	for i := 0; i <= len(runes)-3; i++ {
		tri := string(runes[i : i+3])
		if strings.TrimSpace(tri) != "" {
			out[tri] = struct{}{}
		}
	}
	return out
}

func trigramDiceSimilarity(a, b map[string]struct{}) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	overlap := 0
	for k := range a {
		if _, ok := b[k]; ok {
			overlap++
		}
	}
	if overlap == 0 {
		return 0
	}
	return (2.0 * float64(overlap)) / float64(len(a)+len(b))
}

// AddServer dynamically registers (or replaces) an upstream MCP server at runtime
// in a thread-safe manner without restarting the gateway.
func (g *Gateway) AddServer(ctx context.Context, cfg ServerConfig) error {
	if g == nil {
		return ErrGatewayClosed
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if err := ValidateServerName(cfg.Name); err != nil {
		return err
	}

	var newClient UpstreamClient
	var err error
	if cfg.Enabled {
		newClient, err = newUpstreamClient(cfg)
		if err != nil {
			return err
		}
	} else {
		// Validate disabled server config so invalid URLs/transports are rejected early.
		if err := validateServerConfigFields(cfg); err != nil {
			return err
		}
	}

	cfgCopy := cloneServerConfig(cfg)

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		if newClient != nil {
			_ = newClient.Close()
		}
		return ErrGatewayClosed
	}
	if g.clients == nil {
		g.clients = make(map[string]UpstreamClient)
	}
	if g.serverConfigs == nil {
		g.serverConfigs = make(map[string]ServerConfig)
	}

	oldClient := g.clients[cfg.Name]
	_, hadConfig := g.serverConfigs[cfg.Name]

	if cfg.Enabled {
		g.clients[cfg.Name] = newClient
	} else {
		delete(g.clients, cfg.Name)
	}
	g.serverConfigs[cfg.Name] = cfgCopy
	if !hadConfig && oldClient == nil {
		g.serverOrder = append(g.serverOrder, cfg.Name)
	}
	g.mu.Unlock()

	if oldClient != nil {
		_ = oldClient.Close()
	}
	return nil
}

// RemoveServer dynamically unregisters an upstream MCP server, purges its cached
// resource ownership entries, and closes its underlying client cleanly.
func (g *Gateway) RemoveServer(name string) error {
	if g == nil {
		return ErrGatewayClosed
	}
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("%w: server name is required", ErrServerNotFound)
	}

	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return ErrGatewayClosed
	}
	oldClient, hasClient := g.clients[trimmed]
	_, hasConfig := g.serverConfigs[trimmed]
	if !hasClient && !hasConfig {
		g.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrServerNotFound, trimmed)
	}
	delete(g.clients, trimmed)
	delete(g.serverConfigs, trimmed)
	filteredOrder := make([]string, 0, len(g.serverOrder))
	for _, n := range g.serverOrder {
		if n != trimmed {
			filteredOrder = append(filteredOrder, n)
		}
	}
	g.serverOrder = filteredOrder
	g.mu.Unlock()

	g.purgeServerResources(trimmed)

	if oldClient != nil {
		return oldClient.Close()
	}
	return nil
}

// ListServers returns a deterministic snapshot of all configured upstream MCP servers.
func (g *Gateway) ListServers() []ServerStatus {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()

	statuses := make([]ServerStatus, 0, len(g.serverOrder))
	for _, name := range g.serverOrder {
		cfg, hasCfg := g.serverConfigs[name]
		_, connected := g.clients[name]
		transport := strings.ToLower(strings.TrimSpace(cfg.Transport))
		if transport == "" {
			transport = TransportHTTP
		}
		authMode := ""
		if cfg.Auth != nil {
			authMode = strings.ToLower(strings.TrimSpace(cfg.Auth.Mode))
		}
		status := ServerStatus{
			Name:                 name,
			Transport:            transport,
			URL:                  cfg.URL,
			Command:              cfg.Command,
			Enabled:              cfg.Enabled || (!hasCfg && connected),
			Connected:            connected,
			Timeout:              cfg.Timeout,
			AllowPrivateNetworks: cfg.AllowPrivateNetworks,
			AuthMode:             authMode,
		}
		statuses = append(statuses, status)
	}
	return statuses
}

// LoadFromStore loads persisted dynamic MCP server records from st and synchronizes
// them into the running Gateway.
func (g *Gateway) LoadFromStore(ctx context.Context, st *store.Store) error {
	if g == nil {
		return ErrGatewayClosed
	}
	if st == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	records, err := st.ListMCPServers(ctx)
	if err != nil {
		return fmt.Errorf("mcp: load servers from store: %w", err)
	}

	var errs []error
	for _, rec := range records {
		if rec == nil {
			continue
		}
		var cfg ServerConfig
		if strings.TrimSpace(rec.ConfigJSON) != "" {
			if unmarshalErr := json.Unmarshal([]byte(rec.ConfigJSON), &cfg); unmarshalErr != nil {
				errs = append(errs, fmt.Errorf("mcp server %q: invalid config_json: %w", rec.Name, unmarshalErr))
				continue
			}
		}
		if strings.TrimSpace(cfg.Name) == "" {
			cfg.Name = rec.Name
		}
		cfg.Enabled = rec.Enabled
		if addErr := g.AddServer(ctx, cfg); addErr != nil {
			errs = append(errs, fmt.Errorf("mcp server %q: %w", cfg.Name, addErr))
		}
	}
	return errors.Join(errs...)
}

func (g *Gateway) purgeServerResources(serverName string) {
	g.resourceMu.Lock()
	defer g.resourceMu.Unlock()
	for uri, owner := range g.resourceRegistry {
		if owner == serverName {
			delete(g.resourceRegistry, uri)
		}
	}
	if len(g.templateRegistry) > 0 {
		kept := make([]resourceTemplateEntry, 0, len(g.templateRegistry))
		for _, entry := range g.templateRegistry {
			if entry.server != serverName {
				kept = append(kept, entry)
			}
		}
		g.templateRegistry = kept
	}
}

func validateServerConfigFields(cfg ServerConfig) error {
	switch strings.ToLower(strings.TrimSpace(cfg.Transport)) {
	case "", TransportHTTP, "streamable-http":
		_, err := ValidateServerURL(cfg.URL, cfg.AllowPrivateNetworks)
		return err
	case TransportStdio:
		if strings.TrimSpace(cfg.Command) == "" {
			return fmt.Errorf("%w: stdio transport requires command", ErrInvalidServerConfig)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported transport %q", ErrInvalidServerConfig, cfg.Transport)
	}
}

func cloneServerConfig(cfg ServerConfig) ServerConfig {
	out := cfg
	if len(cfg.Args) > 0 {
		out.Args = append([]string(nil), cfg.Args...)
	}
	if len(cfg.Env) > 0 {
		out.Env = append([]string(nil), cfg.Env...)
	}
	if len(cfg.Headers) > 0 {
		out.Headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			out.Headers[k] = v
		}
	}
	if cfg.Auth != nil {
		authCopy := *cfg.Auth
		if len(cfg.Auth.Headers) > 0 {
			authCopy.Headers = make(map[string]string, len(cfg.Auth.Headers))
			for k, v := range cfg.Auth.Headers {
				authCopy.Headers[k] = v
			}
		}
		if len(cfg.Auth.Scopes) > 0 {
			authCopy.Scopes = append([]string(nil), cfg.Auth.Scopes...)
		}
		out.Auth = &authCopy
	}
	return out
}

func enrichRequestContext(r *http.Request) context.Context {
	ctx := r.Context()
	if len(r.Header) > 0 {
		ctx = WithCallerHeaders(ctx, r.Header)
		if ts := strings.TrimSpace(r.Header.Get(HeaderMCPToolset)); ts != "" {
			ctx = WithToolset(ctx, ts)
		}
	}
	return ctx
}
