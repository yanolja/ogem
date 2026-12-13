package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/auth"
	"github.com/yanolja/ogem/guardrails"
	"github.com/yanolja/ogem/store"
	"github.com/yanolja/ogem/utils/safenet"
)

const maxErrorMessageLen = 256

// GatewayConfig configures an A2A Protocol Proxy & Registry Gateway.
type GatewayConfig struct {
	Store          *store.Store
	BaseURL        string
	Logger         *zap.SugaredLogger
	PreGuardrails  *guardrails.Pipeline
	PostGuardrails *guardrails.Pipeline
	MeteringHook   MeteringHook
}

// Gateway manages the A2A agent registry, RBAC enforcement, emergency kill-switch,
// identity forwarding, pre/post guardrails, metering, and multi-runtime protocol bridges.
type Gateway struct {
	mu             sync.RWMutex
	store          *store.Store
	baseURL        string
	logger         *zap.SugaredLogger
	agents         map[string]*Agent // keyed by agent.ID
	byName         map[string]string // lowercase agent.Name -> agent.ID
	preGuardrails  *guardrails.Pipeline
	postGuardrails *guardrails.Pipeline
	meteringHook   MeteringHook
}

// NewGateway creates an A2A Protocol Proxy & Registry Gateway.
func NewGateway(cfg GatewayConfig) *Gateway {
	logger := cfg.Logger
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &Gateway{
		store:          cfg.Store,
		baseURL:        strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		logger:         logger,
		agents:         make(map[string]*Agent),
		byName:         make(map[string]string),
		preGuardrails:  cfg.PreGuardrails,
		postGuardrails: cfg.PostGuardrails,
		meteringHook:   cfg.MeteringHook,
	}
}

// SetStore attaches or replaces the backing SQL persistence store.
func (g *Gateway) SetStore(st *store.Store) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.store = st
	g.mu.Unlock()
}

// SetBaseURL sets the public base URL advertised in AgentCard documents.
func (g *Gateway) SetBaseURL(raw string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.baseURL = strings.TrimRight(strings.TrimSpace(raw), "/")
	g.mu.Unlock()
}

// SetGuardrails configures pre-call and post-call guardrails pipelines applied to A2A message text.
func (g *Gateway) SetGuardrails(pre, post *guardrails.Pipeline) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.preGuardrails = pre
	g.postGuardrails = post
	g.mu.Unlock()
}

// SetMeteringHook configures the invocation metering callback for cost and latency logging.
func (g *Gateway) SetMeteringHook(hook MeteringHook) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.meteringHook = hook
	g.mu.Unlock()
}

// LoadFromStore loads all persisted A2A agents from the configured *store.Store into memory.
func (g *Gateway) LoadFromStore(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	st := g.store
	g.mu.RUnlock()
	if st == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	records, err := st.ListA2AAgents(ctx)
	if err != nil {
		return fmt.Errorf("a2a: load agents from store: %w", err)
	}

	loaded := make(map[string]*Agent, len(records))
	byName := make(map[string]string, len(records))
	for _, rec := range records {
		if rec == nil {
			continue
		}
		ag, err := agentFromStoreRecord(rec)
		if err != nil {
			return err
		}
		loaded[ag.ID] = ag
		byName[strings.ToLower(ag.Name)] = ag.ID
	}

	g.mu.Lock()
	g.agents = loaded
	g.byName = byName
	g.mu.Unlock()
	return nil
}

// RegisterAgent validates, persists (when Store is configured), and registers a new A2A agent.
func (g *Gateway) RegisterAgent(ctx context.Context, input *Agent) (*Agent, error) {
	if g == nil {
		return nil, fmt.Errorf("%w: gateway is nil", ErrInvalidAgentConfig)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	ag, err := normalizeAndValidateAgent(input, true)
	if err != nil {
		return nil, err
	}

	g.mu.Lock()
	if _, dupID := g.agents[ag.ID]; dupID {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: id %q", ErrAgentAlreadyExists, ag.ID)
	}
	nameKey := strings.ToLower(ag.Name)
	if _, dupName := g.byName[nameKey]; dupName {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: name %q", ErrAgentAlreadyExists, ag.Name)
	}
	st := g.store
	g.mu.Unlock()

	if st != nil {
		rec, err := agentToStoreRecord(ag)
		if err != nil {
			return nil, err
		}
		if err := st.UpsertA2AAgent(ctx, rec); err != nil {
			return nil, fmt.Errorf("a2a: persist agent: %w", err)
		}
	}

	g.mu.Lock()
	// Re-check uniqueness in case of concurrent registration.
	if _, dupID := g.agents[ag.ID]; dupID {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: id %q", ErrAgentAlreadyExists, ag.ID)
	}
	if _, dupName := g.byName[nameKey]; dupName {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: name %q", ErrAgentAlreadyExists, ag.Name)
	}
	g.agents[ag.ID] = ag.Clone()
	g.byName[nameKey] = ag.ID
	g.mu.Unlock()

	return ag.Clone(), nil
}

// UpdateAgent validates and updates an existing registered agent by ID or name.
func (g *Gateway) UpdateAgent(ctx context.Context, idOrName string, input *Agent) (*Agent, error) {
	if g == nil || input == nil {
		return nil, ErrInvalidAgentConfig
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.RLock()
	existing, ok := g.lookupAgentLocked(idOrName)
	st := g.store
	g.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrAgentNotFound, idOrName)
	}

	merged := input.Clone()
	merged.ID = existing.ID
	merged.CreatedAt = existing.CreatedAt
	if strings.TrimSpace(merged.Name) == "" {
		merged.Name = existing.Name
	}
	if strings.TrimSpace(merged.Adapter) == "" {
		merged.Adapter = existing.Adapter
	}
	if strings.TrimSpace(merged.EndpointURL) == "" {
		merged.EndpointURL = existing.EndpointURL
	}

	updated, err := normalizeAndValidateAgent(merged, false)
	if err != nil {
		return nil, err
	}
	updated.UpdatedAt = time.Now().UTC()

	oldNameKey := strings.ToLower(existing.Name)
	newNameKey := strings.ToLower(updated.Name)

	g.mu.RLock()
	if newNameKey != oldNameKey {
		if conflictID, exists := g.byName[newNameKey]; exists && conflictID != existing.ID {
			g.mu.RUnlock()
			return nil, fmt.Errorf("%w: name %q", ErrAgentAlreadyExists, updated.Name)
		}
	}
	g.mu.RUnlock()

	if st != nil {
		rec, err := agentToStoreRecord(updated)
		if err != nil {
			return nil, err
		}
		if err := st.UpsertA2AAgent(ctx, rec); err != nil {
			return nil, fmt.Errorf("a2a: update agent in store: %w", err)
		}
	}

	g.mu.Lock()
	delete(g.byName, oldNameKey)
	g.agents[updated.ID] = updated.Clone()
	g.byName[newNameKey] = updated.ID
	g.mu.Unlock()

	return updated.Clone(), nil
}

// DeleteAgent removes an agent from the registry and backing store by ID or name.
func (g *Gateway) DeleteAgent(ctx context.Context, idOrName string) error {
	if g == nil {
		return ErrAgentNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.Lock()
	existing, ok := g.lookupAgentLocked(idOrName)
	if !ok {
		g.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrAgentNotFound, idOrName)
	}
	st := g.store
	g.mu.Unlock()

	if st != nil {
		if err := st.DeleteA2AAgent(ctx, existing.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("a2a: delete agent from store: %w", err)
		}
	}

	g.mu.Lock()
	delete(g.agents, existing.ID)
	delete(g.byName, strings.ToLower(existing.Name))
	g.mu.Unlock()
	return nil
}

// GetAgent looks up a registered agent by ID or name and returns a deep copy.
func (g *Gateway) GetAgent(idOrName string) (*Agent, bool) {
	if g == nil {
		return nil, false
	}
	g.mu.RLock()
	ag, ok := g.lookupAgentLocked(idOrName)
	if !ok {
		g.mu.RUnlock()
		return nil, false
	}
	cloned := ag.Clone()
	g.mu.RUnlock()
	return cloned, true
}

// ListAgents returns a deterministically sorted list of all registered agents.
func (g *Gateway) ListAgents() []*Agent {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	out := make([]*Agent, 0, len(g.agents))
	for _, ag := range g.agents {
		out = append(out, ag.Clone())
	}
	g.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// KillAgent immediately activates the emergency kill-switch for idOrName.
// All subsequent invocations fail immediately with HTTP 423 Locked (agent_killed).
func (g *Gateway) KillAgent(ctx context.Context, idOrName, reason string) error {
	return g.setAgentKilled(ctx, idOrName, true, strings.TrimSpace(reason))
}

// ResumeAgent clears the emergency kill-switch for idOrName.
func (g *Gateway) ResumeAgent(ctx context.Context, idOrName string) error {
	return g.setAgentKilled(ctx, idOrName, false, "")
}

func (g *Gateway) setAgentKilled(ctx context.Context, idOrName string, killed bool, reason string) error {
	if g == nil {
		return ErrAgentNotFound
	}
	if ctx == nil {
		ctx = context.Background()
	}

	g.mu.RLock()
	existing, ok := g.lookupAgentLocked(idOrName)
	st := g.store
	g.mu.RUnlock()
	if !ok {
		return fmt.Errorf("%w: %q", ErrAgentNotFound, idOrName)
	}

	if st != nil {
		if err := st.SetA2AAgentKilled(ctx, existing.ID, killed, reason); err != nil {
			return fmt.Errorf("a2a: update agent kill state: %w", err)
		}
	}

	g.mu.Lock()
	if live, exists := g.agents[existing.ID]; exists {
		live.Killed = killed
		live.KilledReason = reason
		live.UpdatedAt = time.Now().UTC()
	}
	g.mu.Unlock()
	return nil
}

func (g *Gateway) lookupAgentLocked(idOrName string) (*Agent, bool) {
	trimmed := strings.TrimSpace(idOrName)
	if trimmed == "" {
		return nil, false
	}
	if ag, ok := g.agents[trimmed]; ok {
		return ag, true
	}
	if id, ok := g.byName[strings.ToLower(trimmed)]; ok {
		if ag, found := g.agents[id]; found {
			return ag, true
		}
	}
	return nil, false
}

// AuthorizeAgent evaluates RBAC allowlists (AllowedOrgs, AllowedTeams, AllowedKeys) fail-closed.
// Master identities are always permitted. When any allowlist is non-empty, anonymous callers are
// denied and virtual key callers must match every non-empty allowlist.
func (g *Gateway) AuthorizeAgent(ctx context.Context, agent *Agent) error {
	if agent == nil {
		return ErrAgentNotFound
	}
	id := auth.IdentityFromContext(ctx)
	if id.IsMaster() {
		return nil
	}

	hasOrgs := len(agent.AllowedOrgs) > 0
	hasTeams := len(agent.AllowedTeams) > 0
	hasKeys := len(agent.AllowedKeys) > 0
	if !hasOrgs && !hasTeams && !hasKeys {
		return nil
	}

	if id.Role() != auth.RoleVirtualKey {
		return ErrAgentForbidden
	}
	vk, ok := id.VirtualKeyReadOnly()
	if !ok || vk == nil {
		return ErrAgentForbidden
	}

	orgID := strings.TrimSpace(vk.OrgID)
	if orgID == "" && vk.Metadata != nil {
		orgID = strings.TrimSpace(vk.Metadata[auth.MetaExternalOrg])
	}
	teamID := strings.TrimSpace(vk.TeamID)
	keyID := strings.TrimSpace(vk.ID)

	if hasOrgs && !containsExact(agent.AllowedOrgs, orgID) {
		return ErrAgentForbidden
	}
	if hasTeams && !containsExact(agent.AllowedTeams, teamID) {
		return ErrAgentForbidden
	}
	if hasKeys && !containsExact(agent.AllowedKeys, keyID) {
		return ErrAgentForbidden
	}
	return nil
}

type callerIdentityInfo struct {
	userID string
	orgID  string
	teamID string
	keyID  string
}

func extractCallerIdentity(ctx context.Context) (http.Header, callerIdentityInfo) {
	var info callerIdentityInfo
	id := auth.IdentityFromContext(ctx)
	switch id.Role() {
	case auth.RoleMaster:
		info.userID = "master"
		info.keyID = "master"
	case auth.RoleVirtualKey:
		if vk, ok := id.VirtualKeyReadOnly(); ok && vk != nil {
			info.keyID = strings.TrimSpace(vk.ID)
			info.userID = strings.TrimSpace(vk.UserID)
			info.orgID = strings.TrimSpace(vk.OrgID)
			info.teamID = strings.TrimSpace(vk.TeamID)
			if vk.Metadata != nil {
				if info.userID == "" {
					info.userID = strings.TrimSpace(vk.Metadata[auth.MetaExternalUser])
				}
				if info.orgID == "" {
					info.orgID = strings.TrimSpace(vk.Metadata[auth.MetaExternalOrg])
				}
			}
		}
	}

	if authCtx, err := auth.GetAuthContextFromContext(ctx); err == nil && authCtx != nil {
		if info.userID == "" {
			info.userID = strings.TrimSpace(authCtx.UserID)
		}
		if info.keyID == "" {
			info.keyID = strings.TrimSpace(authCtx.KeyID)
		}
		if info.orgID == "" {
			info.orgID = strings.TrimSpace(authCtx.TenantID)
		}
	}

	hdrs := make(http.Header)
	if info.userID != "" && !strings.ContainsAny(info.userID, "\r\n") {
		hdrs.Set(HeaderA2AUserID, info.userID)
	}
	if info.orgID != "" && !strings.ContainsAny(info.orgID, "\r\n") {
		hdrs.Set(HeaderA2AOrgID, info.orgID)
	}
	if info.teamID != "" && !strings.ContainsAny(info.teamID, "\r\n") {
		hdrs.Set(HeaderA2ATeamID, info.teamID)
	}
	if info.keyID != "" && !strings.ContainsAny(info.keyID, "\r\n") {
		hdrs.Set(HeaderA2AKeyID, info.keyID)
	}
	return hdrs, info
}

func (g *Gateway) emitMetering(ctx context.Context, ev InvocationEvent) {
	if g == nil {
		return
	}
	g.mu.RLock()
	hook := g.meteringHook
	g.mu.RUnlock()
	if hook == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	hook(ctx, ev)
}

func (g *Gateway) evaluatePreGuardrails(ctx context.Context, agent *Agent, info callerIdentityInfo, params *SendMessageParams) error {
	g.mu.RLock()
	pre := g.preGuardrails
	g.mu.RUnlock()
	if pre == nil || params == nil {
		return nil
	}

	tenantID := info.orgID
	if tenantID == "" {
		tenantID = info.keyID
	}
	meta := map[string]string{
		"a2a_phase":  "pre_a2a_call",
		"agent_id":   agent.ID,
		"agent_name": agent.Name,
		"adapter":    agent.Adapter,
	}

	for i := range params.Message.Parts {
		if params.Message.Parts[i].Text == "" {
			continue
		}
		res, err := pre.Evaluate(ctx, guardrails.EvaluationInput{
			Phase:    guardrails.PhasePreCall,
			Model:    agent.Name,
			TenantID: tenantID,
			Content:  params.Message.Parts[i].Text,
			Metadata: meta,
		})
		if err != nil || res.Action == guardrails.ActionBlock {
			reason := res.Reason
			if reason == "" && err != nil {
				reason = err.Error()
			}
			return fmt.Errorf("%w: %s", ErrGuardrailBlocked, sanitizeErrorMessage(reason))
		}
		if res.Action == guardrails.ActionMask {
			params.Message.Parts[i].Text = res.ModifiedContent
		}
	}
	return nil
}

func (g *Gateway) evaluatePostGuardrailsOnTask(ctx context.Context, agent *Agent, info callerIdentityInfo, task *Task) error {
	if task == nil {
		return nil
	}
	g.mu.RLock()
	post := g.postGuardrails
	g.mu.RUnlock()
	if post == nil {
		return nil
	}

	tenantID := info.orgID
	if tenantID == "" {
		tenantID = info.keyID
	}
	meta := map[string]string{
		"a2a_phase":  "post_a2a_call",
		"agent_id":   agent.ID,
		"agent_name": agent.Name,
		"adapter":    agent.Adapter,
	}

	evalParts := func(parts []Part) error {
		for i := range parts {
			if parts[i].Text == "" {
				continue
			}
			res, err := post.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePostCall,
				Model:    agent.Name,
				TenantID: tenantID,
				Content:  parts[i].Text,
				Metadata: meta,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" && err != nil {
					reason = err.Error()
				}
				return fmt.Errorf("%w: %s", ErrGuardrailBlocked, sanitizeErrorMessage(reason))
			}
			if res.Action == guardrails.ActionMask {
				parts[i].Text = res.ModifiedContent
			}
		}
		return nil
	}

	if task.Status.Message != nil {
		if err := evalParts(task.Status.Message.Parts); err != nil {
			return err
		}
	}
	for i := range task.Artifacts {
		if err := evalParts(task.Artifacts[i].Parts); err != nil {
			return err
		}
	}
	for i := range task.History {
		if err := evalParts(task.History[i].Parts); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) evaluatePostGuardrailsOnStreamEvent(ctx context.Context, agent *Agent, info callerIdentityInfo, eventJSON []byte) ([]byte, error) {
	g.mu.RLock()
	post := g.postGuardrails
	g.mu.RUnlock()
	if post == nil || len(bytes.TrimSpace(eventJSON)) == 0 {
		return eventJSON, nil
	}

	var raw map[string]any
	if err := json.Unmarshal(eventJSON, &raw); err != nil {
		return eventJSON, nil
	}

	tenantID := info.orgID
	if tenantID == "" {
		tenantID = info.keyID
	}
	meta := map[string]string{
		"a2a_phase":  "post_a2a_call",
		"agent_id":   agent.ID,
		"agent_name": agent.Name,
		"adapter":    agent.Adapter,
	}

	modified := false
	evalPartList := func(parts []any) error {
		for _, item := range parts {
			pMap, ok := item.(map[string]any)
			if !ok {
				continue
			}
			txt, ok := pMap["text"].(string)
			if !ok || txt == "" {
				continue
			}
			res, err := post.Evaluate(ctx, guardrails.EvaluationInput{
				Phase:    guardrails.PhasePostCall,
				Model:    agent.Name,
				TenantID: tenantID,
				Content:  txt,
				Metadata: meta,
			})
			if err != nil || res.Action == guardrails.ActionBlock {
				reason := res.Reason
				if reason == "" && err != nil {
					reason = err.Error()
				}
				return fmt.Errorf("%w: %s", ErrGuardrailBlocked, sanitizeErrorMessage(reason))
			}
			if res.Action == guardrails.ActionMask {
				pMap["text"] = res.ModifiedContent
				modified = true
			}
		}
		return nil
	}

	if status, ok := raw["status"].(map[string]any); ok {
		if msg, ok := status["message"].(map[string]any); ok {
			if parts, ok := msg["parts"].([]any); ok {
				if err := evalPartList(parts); err != nil {
					return nil, err
				}
			}
		}
	}
	if artifact, ok := raw["artifact"].(map[string]any); ok {
		if parts, ok := artifact["parts"].([]any); ok {
			if err := evalPartList(parts); err != nil {
				return nil, err
			}
		}
	}
	if artifacts, ok := raw["artifacts"].([]any); ok {
		for _, aItem := range artifacts {
			if art, ok := aItem.(map[string]any); ok {
				if parts, ok := art["parts"].([]any); ok {
					if err := evalPartList(parts); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	if !modified {
		return eventJSON, nil
	}
	return json.Marshal(raw)
}

func (g *Gateway) effectiveBaseURL(r *http.Request) string {
	g.mu.RLock()
	base := g.baseURL
	g.mu.RUnlock()
	if base != "" {
		return base
	}
	if r != nil && r.Host != "" {
		scheme := "https"
		if r.TLS == nil {
			if fwd := strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")); fwd != "" {
				scheme = strings.ToLower(strings.Split(fwd, ",")[0])
			} else {
				scheme = "http"
			}
		}
		return scheme + "://" + r.Host
	}
	return "http://localhost"
}

func (g *Gateway) buildAgentCard(agent *Agent, baseURL string) AgentCard {
	card := AgentCard{
		Name:               agent.Name,
		Description:        agent.Description,
		URL:                baseURL + "/a2a/" + url.PathEscape(agent.ID),
		Version:            "1.0.0",
		ProtocolVersion:    A2AProtocolVersion,
		Capabilities:       AgentCapabilities{Streaming: true},
		DefaultInputModes:  []string{"text/plain", "application/json"},
		DefaultOutputModes: []string{"text/plain", "application/json"},
	}
	if agent.Card != nil {
		if strings.TrimSpace(agent.Card.Name) != "" {
			card.Name = agent.Card.Name
		}
		if strings.TrimSpace(agent.Card.Description) != "" {
			card.Description = agent.Card.Description
		}
		if strings.TrimSpace(agent.Card.Version) != "" {
			card.Version = agent.Card.Version
		}
		if strings.TrimSpace(agent.Card.ProtocolVersion) != "" {
			card.ProtocolVersion = agent.Card.ProtocolVersion
		}
		if strings.TrimSpace(agent.Card.DocumentationURL) != "" {
			card.DocumentationURL = agent.Card.DocumentationURL
		}
		if agent.Card.Provider != nil {
			p := *agent.Card.Provider
			card.Provider = &p
		}
		card.Capabilities = agent.Card.Capabilities
		if len(agent.Card.DefaultInputModes) > 0 {
			card.DefaultInputModes = append([]string(nil), agent.Card.DefaultInputModes...)
		}
		if len(agent.Card.DefaultOutputModes) > 0 {
			card.DefaultOutputModes = append([]string(nil), agent.Card.DefaultOutputModes...)
		}
		if len(agent.Card.Skills) > 0 {
			card.Skills = append([]AgentSkill(nil), agent.Card.Skills...)
		}
		card.SecuritySchemes = agent.Card.SecuritySchemes
	}
	return card
}

// =============================================================================
// HTTP Handlers
// =============================================================================

// HandleCatalogAgentCard serves GET /.well-known/agent.json and /.well-known/agent-card.json
// exposing a gateway-level AgentCard aggregating all enabled, non-killed, caller-authorized agents.
func (g *Gateway) HandleCatalogAgentCard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method must be GET")
		return
	}

	baseURL := g.effectiveBaseURL(r)
	agents := g.ListAgents()
	skills := make([]AgentSkill, 0, len(agents))

	for _, ag := range agents {
		if !ag.Enabled || ag.Killed {
			continue
		}
		if err := g.AuthorizeAgent(r.Context(), ag); err != nil {
			continue
		}
		skills = append(skills, AgentSkill{
			ID:          ag.ID,
			Name:        ag.Name,
			Description: ag.Description,
			Tags:        []string{ag.Adapter},
		})
	}

	card := AgentCard{
		Name:               "ogem-a2a-gateway",
		Description:        "Enterprise A2A Agent-to-Agent Protocol Proxy and Registry",
		URL:                baseURL + "/a2a",
		Version:            "1.0.0",
		ProtocolVersion:    A2AProtocolVersion,
		Capabilities:       AgentCapabilities{Streaming: true},
		DefaultInputModes:  []string{"text/plain", "application/json"},
		DefaultOutputModes: []string{"text/plain", "application/json"},
		Skills:             skills,
	}
	writeJSON(w, http.StatusOK, card)
}

// HandleAgentCard serves GET /a2a/{id}/.well-known/agent.json and /.well-known/agent-card.json.
func (g *Gateway) HandleAgentCard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method must be GET")
		return
	}

	agentID := extractA2AAgentIDFromPath(r.URL.Path)
	if agentID == "" {
		writeAPIError(w, http.StatusBadRequest, "invalid_request", "agent id is required")
		return
	}

	ag, ok := g.GetAgent(agentID)
	if !ok {
		writeAPIError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	if err := g.AuthorizeAgent(r.Context(), ag); err != nil {
		writeAPIError(w, http.StatusForbidden, "forbidden", "agent access denied")
		return
	}
	if ag.Killed {
		writeAgentKilledError(w, nil, ag)
		return
	}
	if !ag.Enabled {
		writeAPIError(w, http.StatusForbidden, "agent_disabled", "agent is disabled")
		return
	}

	writeJSON(w, http.StatusOK, g.buildAgentCard(ag, g.effectiveBaseURL(r)))
}

// HandleRPC serves POST /a2a/{id}, POST /a2a/{id}/message/send, and POST /a2a/{id}/message/stream.
func (g *Gateway) HandleRPC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONRPCError(w, http.StatusMethodNotAllowed, nil, ErrCodeInvalidRequest, "method must be POST")
		return
	}

	agentID, subAction := parseA2ARPCPath(r.URL.Path)
	if agentID == "" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeInvalidRequest, "agent id is required")
		return
	}

	start := time.Now()
	fwdHeaders, callerInfo := extractCallerIdentity(r.Context())

	ag, ok := g.GetAgent(agentID)
	if !ok {
		writeJSONRPCError(w, http.StatusNotFound, nil, ErrCodeTaskNotFound, "agent not found")
		return
	}

	// 1. RBAC enforcement before exposing kill/enabled state.
	if err := g.AuthorizeAgent(r.Context(), ag); err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    subAction,
			Duration:  time.Since(start),
			Denied:    true,
			Error:     "agent access forbidden",
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeJSONRPCError(w, http.StatusForbidden, nil, ErrCodeForbidden, "agent access denied")
		return
	}

	// 2. Emergency kill-switch immediately returns HTTP 423 Locked with agent_killed.
	if ag.Killed {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    subAction,
			Duration:  time.Since(start),
			Killed:    true,
			Error:     "agent_killed",
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeAgentKilledError(w, nil, ag)
		return
	}

	if !ag.Enabled {
		writeJSONRPCError(w, http.StatusForbidden, nil, ErrCodeForbidden, "agent is disabled")
		return
	}

	body, err := readBoundedBody(r.Body, MaxRequestBodyBytes)
	if err != nil {
		writeJSONRPCError(w, http.StatusRequestEntityTooLarge, nil, ErrCodeParseError, "failed to read request body")
		return
	}

	var rpcReq JSONRPCRequest
	if err := json.Unmarshal(body, &rpcReq); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, ErrCodeParseError, "malformed JSON request")
		return
	}

	// Allow direct REST convenience calls to /a2a/{id}/message/send and /a2a/{id}/message/stream
	// with either a JSON-RPC envelope or a direct SendMessageParams JSON body.
	if rpcReq.JSONRPC == "" && (subAction == "message/send" || subAction == "message/stream") {
		rpcReq = JSONRPCRequest{
			JSONRPC: JSONRPCVersion,
			ID:      json.RawMessage(`"1"`),
			Method:  subAction,
			Params:  body,
		}
	}

	if rpcReq.JSONRPC != JSONRPCVersion {
		writeJSONRPCError(w, http.StatusBadRequest, rpcReq.ID, ErrCodeInvalidRequest, "invalid JSON-RPC 2.0 request")
		return
	}

	method := strings.TrimSpace(rpcReq.Method)
	if method == "" && subAction != "" {
		method = subAction
	}

	bridge, err := BridgeForAdapter(ag.Adapter)
	if err != nil {
		writeJSONRPCError(w, http.StatusInternalServerError, rpcReq.ID, ErrCodeInternalError, sanitizeErrorMessage(err.Error()))
		return
	}

	switch method {
	case "message/send", "tasks/send":
		g.handleSendMessage(w, r, ag, bridge, rpcReq, fwdHeaders, callerInfo, start)
	case "message/stream", "tasks/sendSubscribe":
		g.handleStreamMessage(w, r, ag, bridge, rpcReq, fwdHeaders, callerInfo, start)
	case "tasks/get":
		g.handleTaskOp(w, r, ag, bridge, rpcReq, fwdHeaders, callerInfo, start, false)
	case "tasks/cancel":
		g.handleTaskOp(w, r, ag, bridge, rpcReq, fwdHeaders, callerInfo, start, true)
	default:
		writeJSONRPCError(w, http.StatusOK, rpcReq.ID, ErrCodeMethodNotFound, "method not found")
	}
}

func (g *Gateway) handleSendMessage(
	w http.ResponseWriter,
	r *http.Request,
	ag *Agent,
	bridge Bridge,
	rpcReq JSONRPCRequest,
	fwdHeaders http.Header,
	callerInfo callerIdentityInfo,
	start time.Time,
) {
	var params SendMessageParams
	if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, rpcReq.ID, ErrCodeInvalidParams, "invalid message/send params")
		return
	}

	if err := g.evaluatePreGuardrails(r.Context(), ag, callerInfo, &params); err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Duration:  time.Since(start),
			Blocked:   true,
			Error:     sanitizeErrorMessage(err.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeJSONRPCError(w, http.StatusForbidden, rpcReq.ID, ErrCodeForbidden, sanitizeErrorMessage(err.Error()))
		return
	}

	task, err := bridge.SendMessage(r.Context(), ag, params, fwdHeaders)
	if err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Duration:  time.Since(start),
			Error:     sanitizeErrorMessage(err.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeUpstreamRPCError(w, rpcReq.ID, err)
		return
	}

	if err := g.evaluatePostGuardrailsOnTask(r.Context(), ag, callerInfo, task); err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Duration:  time.Since(start),
			Blocked:   true,
			Error:     sanitizeErrorMessage(err.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeJSONRPCError(w, http.StatusForbidden, rpcReq.ID, ErrCodeForbidden, sanitizeErrorMessage(err.Error()))
		return
	}

	g.emitMetering(r.Context(), InvocationEvent{
		AgentID:   ag.ID,
		AgentName: ag.Name,
		Adapter:   ag.Adapter,
		Method:    rpcReq.Method,
		Duration:  time.Since(start),
		Success:   true,
		CostUSD:   ag.AdapterConfig.CostPerCallUSD,
		UserID:    callerInfo.userID,
		OrgID:     callerInfo.orgID,
		TeamID:    callerInfo.teamID,
		KeyID:     callerInfo.keyID,
	})
	writeJSONRPCResult(w, rpcReq.ID, task)
}

func (g *Gateway) handleStreamMessage(
	w http.ResponseWriter,
	r *http.Request,
	ag *Agent,
	bridge Bridge,
	rpcReq JSONRPCRequest,
	fwdHeaders http.Header,
	callerInfo callerIdentityInfo,
	start time.Time,
) {
	var params SendMessageParams
	if err := json.Unmarshal(rpcReq.Params, &params); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, rpcReq.ID, ErrCodeInvalidParams, "invalid message/stream params")
		return
	}

	if err := g.evaluatePreGuardrails(r.Context(), ag, callerInfo, &params); err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Streaming: true,
			Duration:  time.Since(start),
			Blocked:   true,
			Error:     sanitizeErrorMessage(err.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeJSONRPCError(w, http.StatusForbidden, rpcReq.ID, ErrCodeForbidden, sanitizeErrorMessage(err.Error()))
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	flusher, hasFlusher := w.(http.Flusher)
	reqID := normalizeJSONRPCID(rpcReq.ID)

	var blockedByPost bool
	streamErr := bridge.StreamMessage(r.Context(), ag, params, fwdHeaders, func(eventJSON []byte) error {
		checked, guardErr := g.evaluatePostGuardrailsOnStreamEvent(r.Context(), ag, callerInfo, eventJSON)
		if guardErr != nil {
			blockedByPost = true
			errFrame, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      reqID,
				Error:   &JSONRPCError{Code: ErrCodeForbidden, Message: sanitizeErrorMessage(guardErr.Error())},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", errFrame)
			if hasFlusher {
				flusher.Flush()
			}
			return guardErr
		}

		frame, err := json.Marshal(JSONRPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      reqID,
			Result:  json.RawMessage(checked),
		})
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", frame); err != nil {
			return err
		}
		if hasFlusher {
			flusher.Flush()
		}
		return nil
	})

	if streamErr != nil {
		if !blockedByPost {
			errFrame, _ := json.Marshal(JSONRPCResponse{
				JSONRPC: JSONRPCVersion,
				ID:      reqID,
				Error:   &JSONRPCError{Code: ErrCodeServerError, Message: sanitizeErrorMessage(streamErr.Error())},
			})
			_, _ = fmt.Fprintf(w, "data: %s\n\n", errFrame)
			if hasFlusher {
				flusher.Flush()
			}
		}
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Streaming: true,
			Duration:  time.Since(start),
			Blocked:   blockedByPost,
			Error:     sanitizeErrorMessage(streamErr.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		return
	}

	g.emitMetering(r.Context(), InvocationEvent{
		AgentID:   ag.ID,
		AgentName: ag.Name,
		Adapter:   ag.Adapter,
		Method:    rpcReq.Method,
		Streaming: true,
		Duration:  time.Since(start),
		Success:   true,
		CostUSD:   ag.AdapterConfig.CostPerCallUSD,
		UserID:    callerInfo.userID,
		OrgID:     callerInfo.orgID,
		TeamID:    callerInfo.teamID,
		KeyID:     callerInfo.keyID,
	})
}

func (g *Gateway) handleTaskOp(
	w http.ResponseWriter,
	r *http.Request,
	ag *Agent,
	bridge Bridge,
	rpcReq JSONRPCRequest,
	fwdHeaders http.Header,
	callerInfo callerIdentityInfo,
	start time.Time,
	cancel bool,
) {
	var params TaskIDParams
	if err := json.Unmarshal(rpcReq.Params, &params); err != nil || strings.TrimSpace(params.ID) == "" {
		writeJSONRPCError(w, http.StatusBadRequest, rpcReq.ID, ErrCodeInvalidParams, "task id is required")
		return
	}

	var task *Task
	var err error
	if cancel {
		task, err = bridge.CancelTask(r.Context(), ag, params, fwdHeaders)
	} else {
		task, err = bridge.GetTask(r.Context(), ag, params, fwdHeaders)
	}
	if err != nil {
		g.emitMetering(r.Context(), InvocationEvent{
			AgentID:   ag.ID,
			AgentName: ag.Name,
			Adapter:   ag.Adapter,
			Method:    rpcReq.Method,
			Duration:  time.Since(start),
			Error:     sanitizeErrorMessage(err.Error()),
			UserID:    callerInfo.userID,
			OrgID:     callerInfo.orgID,
			TeamID:    callerInfo.teamID,
			KeyID:     callerInfo.keyID,
		})
		writeUpstreamRPCError(w, rpcReq.ID, err)
		return
	}

	g.emitMetering(r.Context(), InvocationEvent{
		AgentID:   ag.ID,
		AgentName: ag.Name,
		Adapter:   ag.Adapter,
		Method:    rpcReq.Method,
		Duration:  time.Since(start),
		Success:   true,
		UserID:    callerInfo.userID,
		OrgID:     callerInfo.orgID,
		TeamID:    callerInfo.teamID,
		KeyID:     callerInfo.keyID,
	})
	writeJSONRPCResult(w, rpcReq.ID, task)
}

// HandleAgentsCRUD serves administrative agent registry management endpoints:
//   - GET /v1/agents
//   - POST /v1/agents
//   - GET /v1/agents/{id}
//   - PUT /v1/agents/{id}
//   - DELETE /v1/agents/{id}
//   - POST /v1/agents/{id}/kill
//   - POST /v1/agents/{id}/resume
func (g *Gateway) HandleAgentsCRUD(w http.ResponseWriter, r *http.Request) {
	id, action := parseAgentsCRUDPath(r.URL.Path)

	switch {
	case id == "" && r.Method == http.MethodGet:
		agents := g.ListAgents()
		sanitized := make([]*Agent, 0, len(agents))
		for _, ag := range agents {
			sanitized = append(sanitized, ag.Sanitized())
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"data":   sanitized,
		})

	case id == "" && r.Method == http.MethodPost:
		body, err := readBoundedBody(r.Body, MaxRequestBodyBytes)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
			return
		}
		var input Agent
		if err := json.Unmarshal(body, &input); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "malformed agent JSON")
			return
		}
		// Default Enabled to true if omitted in JSON payload.
		var rawMap map[string]any
		if err := json.Unmarshal(body, &rawMap); err == nil {
			if _, hasEnabled := rawMap["enabled"]; !hasEnabled {
				input.Enabled = true
			}
		}
		created, err := g.RegisterAgent(r.Context(), &input)
		if err != nil {
			writeCRUDError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, created.Sanitized())

	case id != "" && action == "" && r.Method == http.MethodGet:
		ag, ok := g.GetAgent(id)
		if !ok {
			writeAPIError(w, http.StatusNotFound, "not_found", "agent not found")
			return
		}
		writeJSON(w, http.StatusOK, ag.Sanitized())

	case id != "" && action == "" && r.Method == http.MethodPut:
		body, err := readBoundedBody(r.Body, MaxRequestBodyBytes)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
			return
		}
		var input Agent
		if err := json.Unmarshal(body, &input); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_request", "malformed agent JSON")
			return
		}
		updated, err := g.UpdateAgent(r.Context(), id, &input)
		if err != nil {
			writeCRUDError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, updated.Sanitized())

	case id != "" && action == "" && r.Method == http.MethodDelete:
		if err := g.DeleteAgent(r.Context(), id); err != nil {
			writeCRUDError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      id,
			"deleted": true,
		})

	case id != "" && action == "kill" && r.Method == http.MethodPost:
		var reqBody struct {
			Reason string `json:"reason"`
		}
		if r.Body != nil {
			if body, err := readBoundedBody(r.Body, maxOAuthCRUDControlBytes); err == nil && len(bytes.TrimSpace(body)) > 0 {
				_ = json.Unmarshal(body, &reqBody)
			}
		}
		if err := g.KillAgent(r.Context(), id, reqBody.Reason); err != nil {
			writeCRUDError(w, err)
			return
		}
		ag, _ := g.GetAgent(id)
		writeJSON(w, http.StatusOK, ag.Sanitized())

	case id != "" && action == "resume" && r.Method == http.MethodPost:
		if err := g.ResumeAgent(r.Context(), id); err != nil {
			writeCRUDError(w, err)
			return
		}
		ag, _ := g.GetAgent(id)
		writeJSON(w, http.StatusOK, ag.Sanitized())

	default:
		writeAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "unsupported route or method")
	}
}

const maxOAuthCRUDControlBytes int64 = 64 << 10

// =============================================================================
// Validation, persistence conversion, and HTTP routing helpers
// =============================================================================

func normalizeAndValidateAgent(input *Agent, generateNewID bool) (*Agent, error) {
	if input == nil {
		return nil, fmt.Errorf("%w: agent is nil", ErrInvalidAgentConfig)
	}
	ag := input.Clone()
	ag.Name = strings.TrimSpace(ag.Name)
	if ag.Name == "" {
		return nil, fmt.Errorf("%w: agent name is required", ErrInvalidAgentConfig)
	}
	if len(ag.Name) > 128 || strings.ContainsAny(ag.Name, "\r\n/") {
		return nil, fmt.Errorf("%w: invalid agent name", ErrInvalidAgentConfig)
	}

	ag.Adapter = strings.ToLower(strings.TrimSpace(ag.Adapter))
	if ag.Adapter == "" {
		ag.Adapter = AdapterA2A
	}
	if !IsSupportedAdapter(ag.Adapter) {
		return nil, fmt.Errorf("%w: %q", ErrUnsupportedAdapter, ag.Adapter)
	}

	ag.EndpointURL = strings.TrimSpace(ag.EndpointURL)
	if ag.EndpointURL != "" {
		if _, err := safenet.ValidateHTTPURL(ag.EndpointURL, ag.AdapterConfig.AllowPrivateNetworks); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrBlockedURL, err)
		}
	} else {
		// Only vertex_agent and bedrock_agentcore can derive default cloud endpoints without EndpointURL.
		switch ag.Adapter {
		case AdapterVertexAgent:
			if strings.TrimSpace(ag.AdapterConfig.ProjectID) == "" ||
				strings.TrimSpace(ag.AdapterConfig.Location) == "" ||
				strings.TrimSpace(ag.AdapterConfig.ReasoningEngine) == "" {
				return nil, fmt.Errorf("%w: vertex_agent requires endpoint_url or project_id/location/reasoning_engine_id", ErrInvalidAgentConfig)
			}
		case AdapterBedrockAgentCore:
			if strings.TrimSpace(ag.AdapterConfig.AgentRuntimeARN) == "" {
				return nil, fmt.Errorf("%w: bedrock_agentcore requires endpoint_url or agent_runtime_arn", ErrInvalidAgentConfig)
			}
		default:
			return nil, fmt.Errorf("%w: endpoint_url is required for adapter %q", ErrInvalidAgentConfig, ag.Adapter)
		}
	}

	if generateNewID && strings.TrimSpace(ag.ID) == "" {
		ag.ID = generateRuntimeID("agent")
	}
	ag.ID = strings.TrimSpace(ag.ID)
	if ag.ID == "" {
		ag.ID = generateRuntimeID("agent")
	}

	now := time.Now().UTC()
	if ag.CreatedAt.IsZero() {
		ag.CreatedAt = now
	}
	if ag.UpdatedAt.IsZero() {
		ag.UpdatedAt = now
	}
	return ag, nil
}

func agentToStoreRecord(ag *Agent) (*store.A2AAgentRecord, error) {
	// #nosec G117 -- store.UpsertA2AAgent encrypts ConfigJSON at rest before SQL persistence
	cfgBytes, err := json.Marshal(ag.AdapterConfig)
	if err != nil {
		return nil, fmt.Errorf("a2a: marshal adapter config: %w", err)
	}
	cardJSON := "{}"
	if ag.Card != nil {
		cardBytes, err := json.Marshal(ag.Card)
		if err != nil {
			return nil, fmt.Errorf("a2a: marshal agent card: %w", err)
		}
		cardJSON = string(cardBytes)
	}
	return &store.A2AAgentRecord{
		ID:           ag.ID,
		Name:         ag.Name,
		Description:  ag.Description,
		Adapter:      ag.Adapter,
		EndpointURL:  ag.EndpointURL,
		ConfigJSON:   string(cfgBytes),
		CardJSON:     cardJSON,
		AllowedOrgs:  append([]string(nil), ag.AllowedOrgs...),
		AllowedTeams: append([]string(nil), ag.AllowedTeams...),
		AllowedKeys:  append([]string(nil), ag.AllowedKeys...),
		Killed:       ag.Killed,
		KilledReason: ag.KilledReason,
		Enabled:      ag.Enabled,
		CreatedAt:    ag.CreatedAt,
		UpdatedAt:    ag.UpdatedAt,
	}, nil
}

func agentFromStoreRecord(rec *store.A2AAgentRecord) (*Agent, error) {
	var cfg AdapterConfig
	if raw := strings.TrimSpace(rec.ConfigJSON); raw != "" && raw != "{}" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, fmt.Errorf("a2a: decode config_json for %q: %w", rec.Name, err)
		}
	}
	var card *AgentCard
	if raw := strings.TrimSpace(rec.CardJSON); raw != "" && raw != "{}" && raw != "null" {
		var parsed AgentCard
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			return nil, fmt.Errorf("a2a: decode card_json for %q: %w", rec.Name, err)
		}
		card = &parsed
	}
	return &Agent{
		ID:            rec.ID,
		Name:          rec.Name,
		Description:   rec.Description,
		Adapter:       rec.Adapter,
		EndpointURL:   rec.EndpointURL,
		AdapterConfig: cfg,
		Card:          card,
		AllowedOrgs:   append([]string(nil), rec.AllowedOrgs...),
		AllowedTeams:  append([]string(nil), rec.AllowedTeams...),
		AllowedKeys:   append([]string(nil), rec.AllowedKeys...),
		Killed:        rec.Killed,
		KilledReason:  rec.KilledReason,
		Enabled:       rec.Enabled,
		CreatedAt:     rec.CreatedAt,
		UpdatedAt:     rec.UpdatedAt,
	}, nil
}

func extractA2AAgentIDFromPath(path string) string {
	trimmed := strings.Trim(path, "/")
	parts := strings.Split(trimmed, "/")
	// Expected: a2a/{id}/.well-known/agent.json or a2a/{id}/.well-known/agent-card.json
	if len(parts) >= 2 && parts[0] == "a2a" {
		decoded, err := url.PathUnescape(parts[1])
		if err == nil {
			return strings.TrimSpace(decoded)
		}
		return strings.TrimSpace(parts[1])
	}
	return ""
}

func parseA2ARPCPath(path string) (agentID, subAction string) {
	trimmed := strings.Trim(path, "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) < 2 || parts[0] != "a2a" {
		return "", ""
	}
	id, err := url.PathUnescape(parts[1])
	if err != nil {
		id = parts[1]
	}
	id = strings.TrimSpace(id)
	if len(parts) == 4 && parts[2] == "message" {
		if parts[3] == "send" {
			return id, "message/send"
		}
		if parts[3] == "stream" {
			return id, "message/stream"
		}
	}
	return id, ""
}

func parseAgentsCRUDPath(path string) (id, action string) {
	trimmed := strings.Trim(path, "/")
	// Strip optional leading "v1/agents" or "agents".
	var rest string
	switch {
	case trimmed == "v1/agents" || trimmed == "agents":
		return "", ""
	case strings.HasPrefix(trimmed, "v1/agents/"):
		rest = strings.TrimPrefix(trimmed, "v1/agents/")
	case strings.HasPrefix(trimmed, "agents/"):
		rest = strings.TrimPrefix(trimmed, "agents/")
	default:
		return "", ""
	}
	parts := strings.Split(rest, "/")
	decoded, err := url.PathUnescape(parts[0])
	if err != nil {
		decoded = parts[0]
	}
	id = strings.TrimSpace(decoded)
	if len(parts) >= 2 {
		action = strings.ToLower(strings.TrimSpace(parts[1]))
	}
	return id, action
}

func containsExact(list []string, target string) bool {
	if target == "" {
		return false
	}
	for _, item := range list {
		if strings.TrimSpace(item) == target {
			return true
		}
	}
	return false
}

func writeAgentKilledError(w http.ResponseWriter, id json.RawMessage, ag *Agent) {
	msg := "agent is killed"
	if ag != nil && ag.KilledReason != "" {
		msg = "agent is killed: " + sanitizeErrorMessage(ag.KilledReason)
	}
	agentID := ""
	reason := ""
	if ag != nil {
		agentID = ag.ID
		reason = ag.KilledReason
	}
	writeJSON(w, http.StatusLocked, map[string]any{
		"jsonrpc": JSONRPCVersion,
		"id":      normalizeJSONRPCID(id),
		"error": map[string]any{
			"code":     ErrCodeAgentKilled,
			"type":     "agent_killed",
			"message":  msg,
			"agent_id": agentID,
			"reason":   reason,
			"data": map[string]any{
				"code":     "agent_killed",
				"agent_id": agentID,
				"reason":   reason,
			},
		},
	})
}

func writeUpstreamRPCError(w http.ResponseWriter, id json.RawMessage, err error) {
	var rpcErr *JSONRPCError
	if errors.As(err, &rpcErr) {
		writeJSONRPCError(w, http.StatusOK, id, rpcErr.Code, sanitizeErrorMessage(rpcErr.Message))
		return
	}
	if errors.Is(err, ErrBlockedURL) {
		writeJSONRPCError(w, http.StatusForbidden, id, ErrCodeForbidden, "upstream agent URL blocked by SSRF policy")
		return
	}
	writeJSONRPCError(w, http.StatusBadGateway, id, ErrCodeServerError, sanitizeErrorMessage(err.Error()))
}

func writeCRUDError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrAgentNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", sanitizeErrorMessage(err.Error()))
	case errors.Is(err, ErrAgentAlreadyExists):
		writeAPIError(w, http.StatusConflict, "already_exists", sanitizeErrorMessage(err.Error()))
	case errors.Is(err, ErrBlockedURL):
		writeAPIError(w, http.StatusBadRequest, "blocked_url", sanitizeErrorMessage(err.Error()))
	case errors.Is(err, ErrInvalidAgentConfig), errors.Is(err, ErrUnsupportedAdapter):
		writeAPIError(w, http.StatusBadRequest, "invalid_request", sanitizeErrorMessage(err.Error()))
	default:
		writeAPIError(w, http.StatusInternalServerError, "internal_error", sanitizeErrorMessage(err.Error()))
	}
}

func writeJSONRPCResult(w http.ResponseWriter, id json.RawMessage, result any) {
	writeJSON(w, http.StatusOK, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Result:  result,
	})
}

func writeJSONRPCError(w http.ResponseWriter, statusCode int, id json.RawMessage, code int, message string) {
	writeJSON(w, statusCode, JSONRPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      normalizeJSONRPCID(id),
		Error: &JSONRPCError{
			Code:    code,
			Message: message,
		},
	})
}

func writeAPIError(w http.ResponseWriter, statusCode int, errType, message string) {
	writeJSON(w, statusCode, map[string]any{
		"error": map[string]string{
			"type":    errType,
			"message": message,
		},
	})
}

func writeJSON(w http.ResponseWriter, statusCode int, payload any) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"type":"internal_error","message":"serialization failed"}}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(statusCode)
	_, _ = w.Write(append(encoded, '\n'))
}

func normalizeJSONRPCID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	cp := make(json.RawMessage, len(id))
	copy(cp, id)
	return cp
}

var errSanitizer = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func sanitizeErrorMessage(msg string) string {
	cleaned := strings.TrimSpace(errSanitizer.Replace(msg))
	if cleaned == "" {
		return "upstream agent error"
	}
	if len(cleaned) > maxErrorMessageLen {
		return cleaned[:maxErrorMessageLen] + "..."
	}
	return cleaned
}
