package routing

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/yanolja/ogem/openai"
	"github.com/yanolja/ogem/state"
)

const (
	defaultSessionAffinityTTL = 30 * time.Minute
	affinityKeyPrefix         = "ogem:affinity:"
	subagentKeyPrefix         = "ogem:affinity:subagent:"
	maxLocalAffinityEntries   = 16384
	maxSubagentDepth          = 8

	canonicalHeaderSessionID          = "X-Session-Id"
	canonicalHeaderOgemSessionID      = "X-Ogem-Session-Id"
	canonicalHeaderClaudeSessionID    = "X-Claude-Session-Id"
	canonicalHeaderAnthropicSessionID = "Anthropic-Session-Id"
)

// AffinityRebindPolicy controls when a sticky session binding is allowed to move
// to a different endpoint upon upstream failure.
type AffinityRebindPolicy string

const (
	// RebindNever keeps bindings strictly pinned and refuses automatic rebinding.
	RebindNever AffinityRebindPolicy = "never"
	// RebindQuota rebinds only on rate-limit, quota exhaustion, or overload errors.
	RebindQuota AffinityRebindPolicy = "quota"
	// RebindError (default) rebinds on any endpoint-health failure while preserving
	// stickiness across request-scoped errors (invalid params, context window, policy).
	RebindError AffinityRebindPolicy = "error"
)

func normalizeRebindPolicy(p AffinityRebindPolicy) AffinityRebindPolicy {
	switch AffinityRebindPolicy(strings.ToLower(strings.TrimSpace(string(p)))) {
	case RebindNever:
		return RebindNever
	case RebindQuota:
		return RebindQuota
	case RebindError, "":
		return RebindError
	default:
		return RebindError
	}
}

// SessionAffinityConfig configures sticky session routing to maximize upstream
// prompt/prefix cache hit rates across multi-turn conversations and coding agents.
type SessionAffinityConfig struct {
	Enabled          bool                 `yaml:"enabled" json:"enabled"`
	TTL              time.Duration        `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	Header           string               `yaml:"header,omitempty" json:"header,omitempty"`
	FallbackToUser   bool                 `yaml:"fallback_to_user,omitempty" json:"fallback_to_user,omitempty"`
	Models           []string             `yaml:"models,omitempty" json:"models,omitempty"`
	RebindOn         AffinityRebindPolicy `yaml:"rebind_on,omitempty" json:"rebind_on,omitempty"`
	EnablePrefixHash bool                 `yaml:"enable_prefix_hash,omitempty" json:"enable_prefix_hash,omitempty"`
}

func normalizeSessionAffinityConfig(cfg *SessionAffinityConfig) SessionAffinityConfig {
	if cfg == nil {
		return SessionAffinityConfig{
			TTL:      defaultSessionAffinityTTL,
			RebindOn: RebindError,
		}
	}
	out := *cfg
	if out.TTL <= 0 {
		out.TTL = defaultSessionAffinityTTL
	}
	out.Header = strings.TrimSpace(out.Header)
	out.Models = normalizeAffinityModels(cfg.Models)
	out.RebindOn = normalizeRebindPolicy(cfg.RebindOn)
	return out
}

func normalizeAffinityModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	var out []string
	for _, m := range models {
		norm := collapseStars(strings.ToLower(strings.TrimSpace(m)))
		if norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

type sessionIDContextKey struct{}

// WithSessionID attaches a session identifier to ctx for sticky routing.
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(sessionID)
	if trimmed == "" {
		return ctx
	}
	return context.WithValue(ctx, sessionIDContextKey{}, trimmed)
}

// SessionIDFromContext extracts the session identifier stored in ctx, if any.
func SessionIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(sessionIDContextKey{}).(string)
	return id
}

// ExtractSessionID extracts a session identifier from request headers, request
// metadata, and optionally the user field. Raw session IDs are never logged.
//
// Lookup order:
//  1. cfg.Header (if configured)
//  2. X-Session-ID header
//  3. X-Ogem-Session-ID header
//  4. X-Claude-Session-ID header
//  5. Anthropic-Session-ID header
//  6. metadata["session_id"] or metadata["prompt_cache_key"] (string)
//  7. user (only when cfg != nil && cfg.FallbackToUser)
func ExtractSessionID(headers http.Header, metadata map[string]any, user string, cfg *SessionAffinityConfig) string {
	if len(headers) > 0 {
		if cfg != nil {
			if customHeader := strings.TrimSpace(cfg.Header); customHeader != "" {
				if v := strings.TrimSpace(headers.Get(customHeader)); v != "" {
					return v
				}
			}
		}
		for _, hdr := range [...]string{
			canonicalHeaderSessionID,
			canonicalHeaderOgemSessionID,
			canonicalHeaderClaudeSessionID,
			canonicalHeaderAnthropicSessionID,
		} {
			if vals := headers[hdr]; len(vals) > 0 {
				if v := strings.TrimSpace(vals[0]); v != "" {
					return v
				}
			}
		}
	}

	if metadata != nil {
		for _, key := range []string{"session_id", "prompt_cache_key"} {
			if raw, ok := metadata[key]; ok {
				if s, isStr := raw.(string); isStr {
					if trimmed := strings.TrimSpace(s); trimmed != "" {
						return trimmed
					}
				}
			}
		}
	}

	if cfg != nil && cfg.FallbackToUser {
		if trimmed := strings.TrimSpace(user); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

// ExtractAffinityKey resolves the highest-priority sticky affinity key for a
// chat completion request across headers, OpenAI prompt_cache_key, Claude/Anthropic
// session headers, metadata, user fallback, and compaction-resilient message prefix hashing.
func ExtractAffinityKey(
	headers http.Header,
	req *openai.ChatCompletionRequest,
	metadata map[string]any,
	cfg *SessionAffinityConfig,
) string {
	var user string
	if req != nil && req.User != nil {
		user = *req.User
	}

	// 1. Explicit headers (custom, X-Session-ID, X-Ogem-Session-ID, X-Claude-Session-ID, Anthropic-Session-ID).
	if len(headers) > 0 {
		if cfg != nil {
			if customHeader := strings.TrimSpace(cfg.Header); customHeader != "" {
				if v := strings.TrimSpace(headers.Get(customHeader)); v != "" {
					return v
				}
			}
		}
		for _, hdr := range [...]string{
			canonicalHeaderSessionID,
			canonicalHeaderOgemSessionID,
			canonicalHeaderClaudeSessionID,
			canonicalHeaderAnthropicSessionID,
		} {
			if vals := headers[hdr]; len(vals) > 0 {
				if v := strings.TrimSpace(vals[0]); v != "" {
					return v
				}
			}
		}
	}

	// 2. OpenAI Responses/Chat prompt_cache_key.
	if req != nil && req.PromptCacheKey != nil {
		if pck := strings.TrimSpace(*req.PromptCacheKey); pck != "" {
			return "pck:" + pck
		}
	}

	// 3. Metadata session_id or prompt_cache_key.
	if metadata != nil {
		if raw, ok := metadata["prompt_cache_key"]; ok {
			if s, isStr := raw.(string); isStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return "pck:" + trimmed
				}
			}
		}
		if raw, ok := metadata["session_id"]; ok {
			if s, isStr := raw.(string); isStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}

	// 4. Optional user fallback.
	if cfg != nil && cfg.FallbackToUser {
		if trimmed := strings.TrimSpace(user); trimmed != "" {
			return trimmed
		}
	}

	// 5. Compaction-resilient message prefix hash.
	if req != nil && len(req.Messages) > 0 {
		if hash := ComputeMessagePrefixHash(req.Messages); hash != "" {
			return hash
		}
	}

	return ""
}

// ComputeMessagePrefixHash returns a deterministic, compaction-resilient affinity
// key derived from the stable leading prefix of messages (leading system/developer
// instructions if present, otherwise the initial message anchor). Because coding-agent
// conversation compaction preserves system prompts / initial anchors while summarizing
// middle turns, this key stays stable across compaction events.
func ComputeMessagePrefixHash(messages []openai.Message) string {
	candidates := ComputeMessagePrefixCandidates(messages)
	if len(candidates) == 0 {
		return ""
	}
	// The last candidate is the shortest stable anchor (leading system/developer block or msg 0).
	return candidates[len(candidates)-1]
}

// ComputeMessagePrefixCandidates computes hashed affinity keys for progressively
// shorter leading message prefixes, ordered from longest prefix to shortest stable
// anchor (e.g., first 4 messages -> first 2 messages -> leading system/developer
// messages -> first message). Callers can look up from longest to shortest so normal
// turns match their longest common prefix while compacted conversations still match
// their stable system/anchor prefix.
func ComputeMessagePrefixCandidates(messages []openai.Message) []string {
	if len(messages) == 0 {
		return nil
	}

	var prefixLengths []int

	// Count leading system / developer messages (the most compaction-resistant anchor).
	leadingSystem := 0
	for i := range messages {
		role := strings.ToLower(strings.TrimSpace(messages[i].Role))
		if role == "system" || role == "developer" {
			leadingSystem++
		} else {
			break
		}
	}

	for _, n := range []int{4, 2} {
		if len(messages) >= n {
			prefixLengths = append(prefixLengths, n)
		}
	}
	if leadingSystem > 0 {
		prefixLengths = append(prefixLengths, leadingSystem)
	}
	prefixLengths = append(prefixLengths, 1)

	seenLen := make(map[int]struct{}, len(prefixLengths))
	seenHash := make(map[string]struct{}, len(prefixLengths))
	out := make([]string, 0, len(prefixLengths))
	for _, n := range prefixLengths {
		if n <= 0 || n > len(messages) {
			continue
		}
		if _, dup := seenLen[n]; dup {
			continue
		}
		seenLen[n] = struct{}{}
		h := hashMessageSlicePrefix(messages[:n])
		if h == "" {
			continue
		}
		if _, dup := seenHash[h]; dup {
			continue
		}
		seenHash[h] = struct{}{}
		out = append(out, "lcp:"+h)
	}
	return out
}

func hashMessageSlicePrefix(msgs []openai.Message) string {
	h := sha256.New()
	wrote := false
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		text := extractMessagePrefixText(m)
		if role == "" && text == "" {
			continue
		}
		wrote = true
		_, _ = h.Write([]byte(role))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(text))
		_, _ = h.Write([]byte{0x1e})
	}
	if !wrote {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func extractMessagePrefixText(m openai.Message) string {
	if m.Content == nil {
		return ""
	}
	if m.Content.String != nil {
		return strings.TrimSpace(*m.Content.String)
	}
	if len(m.Content.Parts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, part := range m.Content.Parts {
		if part.HasText() {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(strings.TrimSpace(part.GetText()))
		}
	}
	return b.String()
}

type localStickyBinding struct {
	endpointKey string
	expiresAt   time.Time
}

// SessionAffinityRouter routes requests deterministically to the same healthy
// endpoint for a given (sessionID, model) pair using Rendezvous (HRW) hashing
// with optional cross-pod sticky bindings via state.Manager, RebindOn policies,
// longest-common-prefix (LCP) message matching, and subagent parent pinning.
type SessionAffinityRouter struct {
	mu              sync.RWMutex
	config          SessionAffinityConfig
	stateManager    state.Manager
	logger          *zap.SugaredLogger
	localBindings   map[string]localStickyBinding
	subagentParents map[string]string
	subagentOrder   []string
}

// NewSessionAffinityRouter creates a new SessionAffinityRouter.
func NewSessionAffinityRouter(cfg *SessionAffinityConfig, sm state.Manager, logger *zap.SugaredLogger) *SessionAffinityRouter {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &SessionAffinityRouter{
		config:          normalizeSessionAffinityConfig(cfg),
		stateManager:    sm,
		logger:          logger,
		localBindings:   make(map[string]localStickyBinding),
		subagentParents: make(map[string]string),
	}
}

// SetStateManager updates the optional cross-pod state manager safely.
func (s *SessionAffinityRouter) SetStateManager(sm state.Manager) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.stateManager = sm
	s.mu.Unlock()
}

// Config returns a defensive copy of the normalized SessionAffinityConfig.
func (s *SessionAffinityRouter) Config() SessionAffinityConfig {
	if s == nil {
		return SessionAffinityConfig{}
	}
	s.mu.RLock()
	cp := s.config
	cp.Models = slices.Clone(s.config.Models)
	s.mu.RUnlock()
	return cp
}

// EnabledForModel reports whether sticky routing is enabled and applicable for model.
func (s *SessionAffinityRouter) EnabledForModel(model string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	enabled := s.config.Enabled
	patterns := s.config.Models
	s.mu.RUnlock()
	return enabled && matchesAffinityModel(model, patterns)
}

// PinSubagent associates childKey with parentKey so subagent requests inherit
// their parent coding-agent's pinned endpoint and HRW routing key.
func (s *SessionAffinityRouter) PinSubagent(parentKey, childKey string) {
	if s == nil {
		return
	}
	parent := strings.TrimSpace(parentKey)
	child := strings.TrimSpace(childKey)
	if parent == "" || child == "" || parent == child {
		return
	}

	s.mu.Lock()
	if s.subagentParents == nil {
		s.subagentParents = make(map[string]string)
	}
	// Resolve root parent to prevent chains and detect cycles.
	root := s.resolveAffinityKeyLocked(parent)
	if root == child {
		s.mu.Unlock()
		return
	}
	if _, exists := s.subagentParents[child]; !exists {
		if len(s.subagentParents) >= maxLocalAffinityEntries && len(s.subagentOrder) > 0 {
			oldest := s.subagentOrder[0]
			s.subagentOrder = s.subagentOrder[1:]
			delete(s.subagentParents, oldest)
		}
		s.subagentOrder = append(s.subagentOrder, child)
	}
	s.subagentParents[child] = root
	sm := s.stateManager
	ttl := s.config.TTL
	s.mu.Unlock()

	if sm != nil {
		_ = sm.SaveCache(context.Background(), subagentCacheKey(child), []byte(root), ttl)
	}
}

// UnpinSubagent removes a previously registered subagent-to-parent pin.
func (s *SessionAffinityRouter) UnpinSubagent(childKey string) {
	if s == nil {
		return
	}
	child := strings.TrimSpace(childKey)
	if child == "" {
		return
	}
	s.mu.Lock()
	delete(s.subagentParents, child)
	for i, k := range s.subagentOrder {
		if k == child {
			s.subagentOrder = append(s.subagentOrder[:i], s.subagentOrder[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
}

// ResolveAffinityKey resolves subagent inheritance chains to the root parent
// affinity key (bounded to maxSubagentDepth hops for cycle safety).
func (s *SessionAffinityRouter) ResolveAffinityKey(ctx context.Context, key string) string {
	trimmed := strings.TrimSpace(key)
	if s == nil || trimmed == "" {
		return trimmed
	}

	s.mu.RLock()
	resolved := s.resolveAffinityKeyLocked(trimmed)
	sm := s.stateManager
	s.mu.RUnlock()

	if resolved != trimmed || sm == nil {
		return resolved
	}

	// Check cross-pod state manager if not present locally.
	if ctx == nil {
		ctx = context.Background()
	}
	if raw, err := sm.LoadCache(ctx, subagentCacheKey(trimmed)); err == nil && len(raw) > 0 {
		if parent := strings.TrimSpace(string(raw)); parent != "" && parent != trimmed {
			s.mu.Lock()
			if s.subagentParents == nil {
				s.subagentParents = make(map[string]string)
			}
			if _, exists := s.subagentParents[trimmed]; !exists {
				if len(s.subagentParents) >= maxLocalAffinityEntries && len(s.subagentOrder) > 0 {
					oldest := s.subagentOrder[0]
					s.subagentOrder = s.subagentOrder[1:]
					delete(s.subagentParents, oldest)
				}
				s.subagentOrder = append(s.subagentOrder, trimmed)
			}
			s.subagentParents[trimmed] = parent
			resolved = s.resolveAffinityKeyLocked(trimmed)
			s.mu.Unlock()
			return resolved
		}
	}
	return trimmed
}

func (s *SessionAffinityRouter) resolveAffinityKeyLocked(key string) string {
	cur := key
	for depth := 0; depth < maxSubagentDepth; depth++ {
		next, ok := s.subagentParents[cur]
		if !ok || next == "" || next == cur {
			break
		}
		cur = next
	}
	return cur
}

// ShouldRebind reports whether the configured RebindOn policy permits moving a
// sticky session away from a failing endpoint for errClass.
func (s *SessionAffinityRouter) ShouldRebind(errClass ErrorClass) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	policy := s.config.RebindOn
	s.mu.RUnlock()

	switch policy {
	case RebindNever:
		return false
	case RebindQuota:
		return errClass == ErrorClassQuota || errClass == ErrorClassRateLimit || errClass == ErrorClassOverload
	default: // RebindError
		return ShouldTripHealth(errClass)
	}
}

// Rebind moves a sticky binding away from failedEndpointKey onto the next HRW
// candidate when permitted by RebindOn for errClass. Returns (nil, false) when
// rebinding is disallowed or no alternate endpoint exists.
func (s *SessionAffinityRouter) Rebind(
	ctx context.Context,
	endpoints []*EndpointStatus,
	model string,
	sessionID string,
	failedEndpointKey string,
	errClass ErrorClass,
) (*EndpointStatus, bool) {
	if s == nil || len(endpoints) == 0 || !s.ShouldRebind(errClass) {
		return nil, false
	}
	resolvedID := s.ResolveAffinityKey(ctx, sessionID)
	if resolvedID == "" {
		return nil, false
	}

	s.mu.RLock()
	cfg := s.config
	sm := s.stateManager
	s.mu.RUnlock()

	if !cfg.Enabled || !matchesAffinityModel(model, cfg.Models) {
		return nil, false
	}

	candidates := make([]*EndpointStatus, 0, len(endpoints))
	for _, ep := range endpoints {
		if endpointStatusKey(ep) != failedEndpointKey {
			candidates = append(candidates, ep)
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}

	next := SelectHRW(candidates, resolvedID)
	if next == nil {
		return nil, false
	}
	nextKey := endpointStatusKey(next)
	cacheKey := affinityCacheKey(model, resolvedID)
	s.saveBinding(ctx, sm, cacheKey, nextKey, cfg.TTL)
	return next, true
}

func matchesAffinityModel(model string, normalizedPatterns []string) bool {
	if len(normalizedPatterns) == 0 {
		return true
	}
	lowerModel := strings.ToLower(strings.TrimSpace(model))
	if lowerModel == "" {
		return false
	}
	for _, pat := range normalizedPatterns {
		if matchGlobFold(pat, lowerModel) {
			return true
		}
	}
	return false
}

// Select chooses a sticky endpoint from the healthy candidate endpoints for
// (model, sessionID). Returns (nil, false) when session affinity is disabled,
// sessionID is empty, model is outside the configured allowlist, or no valid
// endpoints are provided. Subagent keys automatically inherit their parent's pin.
func (s *SessionAffinityRouter) Select(
	ctx context.Context,
	endpoints []*EndpointStatus,
	model string,
	sessionID string,
) (*EndpointStatus, bool) {
	if s == nil || len(endpoints) == 0 {
		return nil, false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, false
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}

	s.mu.RLock()
	cfg := s.config
	sm := s.stateManager
	s.mu.RUnlock()

	if !cfg.Enabled || !matchesAffinityModel(model, cfg.Models) {
		return nil, false
	}

	effectiveID := s.ResolveAffinityKey(ctx, sessionID)
	cacheKey := affinityCacheKey(model, effectiveID)

	pinnedKey := s.loadBinding(ctx, sm, cacheKey)
	if pinnedKey != "" {
		if ep := findEndpointByKey(endpoints, pinnedKey); ep != nil {
			return ep, true
		}
		if cfg.RebindOn == RebindNever {
			return nil, false
		}
	}

	selected := SelectHRW(endpoints, effectiveID)
	if selected == nil {
		return nil, false
	}

	selectedKey := endpointStatusKey(selected)
	if selectedKey != "" && selectedKey != pinnedKey {
		s.saveBinding(ctx, sm, cacheKey, selectedKey, cfg.TTL)
	}

	return selected, true
}

// SelectByMessages chooses a sticky endpoint using longest-common-prefix (LCP)
// message-prefix matching. It probes prefix hashes from longest to shortest so
// multi-turn conversations match their longest prefix while compacted conversations
// still hit the warm endpoint bound to their stable system/anchor prefix.
func (s *SessionAffinityRouter) SelectByMessages(
	ctx context.Context,
	endpoints []*EndpointStatus,
	model string,
	messages []openai.Message,
) (*EndpointStatus, bool) {
	if s == nil || len(endpoints) == 0 || len(messages) == 0 {
		return nil, false
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}

	s.mu.RLock()
	cfg := s.config
	sm := s.stateManager
	s.mu.RUnlock()

	if !cfg.Enabled || !matchesAffinityModel(model, cfg.Models) {
		return nil, false
	}

	prefixKeys := ComputeMessagePrefixCandidates(messages)
	if len(prefixKeys) == 0 {
		return nil, false
	}

	// Probe from longest prefix down to shortest stable anchor.
	for _, pk := range prefixKeys {
		cacheKey := affinityCacheKey(model, pk)
		if pinnedKey := s.loadBinding(ctx, sm, cacheKey); pinnedKey != "" {
			if ep := findEndpointByKey(endpoints, pinnedKey); ep != nil {
				// Refresh/propagate binding to all prefix levels so future lookups hit immediately.
				for _, propKey := range prefixKeys {
					s.saveBinding(ctx, sm, affinityCacheKey(model, propKey), pinnedKey, cfg.TTL)
				}
				return ep, true
			}
			if cfg.RebindOn == RebindNever {
				return nil, false
			}
		}
	}

	// Cold conversation: compute HRW deterministically from the shortest stable anchor
	// (last element) so even independent pods without Redis agree across compaction!
	anchor := prefixKeys[len(prefixKeys)-1]
	selected := SelectHRW(endpoints, anchor)
	if selected == nil {
		return nil, false
	}
	selectedKey := endpointStatusKey(selected)
	if selectedKey != "" {
		for _, pk := range prefixKeys {
			s.saveBinding(ctx, sm, affinityCacheKey(model, pk), selectedKey, cfg.TTL)
		}
	}
	return selected, true
}

func (s *SessionAffinityRouter) loadBinding(ctx context.Context, sm state.Manager, cacheKey string) string {
	// Prefer shared cross-pod state when a state.Manager is configured.
	if sm != nil {
		loadCtx := ctx
		if loadCtx == nil {
			loadCtx = context.Background()
		}
		raw, err := sm.LoadCache(loadCtx, cacheKey)
		if err != nil {
			s.logger.Debugw("Session affinity cache read failed, falling back to HRW", "error", err)
		} else if len(raw) > 0 {
			return strings.TrimSpace(string(raw))
		}
	}

	s.mu.RLock()
	b, ok := s.localBindings[cacheKey]
	s.mu.RUnlock()
	if ok && time.Now().Before(b.expiresAt) {
		return b.endpointKey
	}
	return ""
}

func (s *SessionAffinityRouter) saveBinding(ctx context.Context, sm state.Manager, cacheKey, endpointKey string, ttl time.Duration) {
	if endpointKey == "" {
		return
	}
	if ttl <= 0 {
		ttl = defaultSessionAffinityTTL
	}

	s.mu.Lock()
	if s.localBindings == nil {
		s.localBindings = make(map[string]localStickyBinding)
	}
	if len(s.localBindings) >= maxLocalAffinityEntries {
		// Evict expired bindings first; if still full, drop a bounded batch.
		now := time.Now()
		for k, v := range s.localBindings {
			if now.After(v.expiresAt) {
				delete(s.localBindings, k)
			}
		}
		if len(s.localBindings) >= maxLocalAffinityEntries {
			dropped := 0
			for k := range s.localBindings {
				delete(s.localBindings, k)
				dropped++
				if dropped >= 256 {
					break
				}
			}
		}
	}
	s.localBindings[cacheKey] = localStickyBinding{
		endpointKey: endpointKey,
		expiresAt:   time.Now().Add(ttl),
	}
	s.mu.Unlock()

	if sm != nil {
		saveCtx := ctx
		if saveCtx == nil {
			saveCtx = context.Background()
		}
		if err := sm.SaveCache(saveCtx, cacheKey, []byte(endpointKey), ttl); err != nil {
			s.logger.Debugw("Session affinity cache write failed", "endpoint", endpointKey, "error", err)
		}
	}
}

// SelectHRW deterministically selects the candidate endpoint with the Highest
// Random Weight for sessionID using sha256(sessionID + "\x00" + provider + "/" + region).
// Selection is completely independent of the input slice order.
func SelectHRW(endpoints []*EndpointStatus, sessionID string) *EndpointStatus {
	var best *EndpointStatus
	var bestHash [sha256.Size]byte
	var bestKey string

	for _, ep := range endpoints {
		key := endpointStatusKey(ep)
		if key == "" {
			continue
		}
		h := hrwDigest(sessionID, key)
		if best == nil {
			best = ep
			bestHash = h
			bestKey = key
			continue
		}
		cmp := bytes.Compare(h[:], bestHash[:])
		if cmp > 0 || (cmp == 0 && key < bestKey) {
			best = ep
			bestHash = h
			bestKey = key
		}
	}
	return best
}

func hrwDigest(sessionID, endpointKey string) [sha256.Size]byte {
	buf := make([]byte, 0, len(sessionID)+1+len(endpointKey))
	buf = append(buf, sessionID...)
	buf = append(buf, 0)
	buf = append(buf, endpointKey...)
	return sha256.Sum256(buf)
}

func affinityCacheKey(model, sessionID string) string {
	normModel := strings.ToLower(strings.TrimSpace(model))
	buf := make([]byte, 0, len(normModel)+1+len(sessionID))
	buf = append(buf, normModel...)
	buf = append(buf, 0)
	buf = append(buf, sessionID...)
	sum := sha256.Sum256(buf)
	return affinityKeyPrefix + hex.EncodeToString(sum[:])
}

func subagentCacheKey(childKey string) string {
	sum := sha256.Sum256([]byte(childKey))
	return subagentKeyPrefix + hex.EncodeToString(sum[:])
}

func endpointStatusKey(ep *EndpointStatus) string {
	if ep == nil || ep.Endpoint == nil {
		return ""
	}
	return ep.Endpoint.Provider() + "/" + ep.Endpoint.Region()
}

func findEndpointByKey(endpoints []*EndpointStatus, key string) *EndpointStatus {
	if key == "" {
		return nil
	}
	for _, ep := range endpoints {
		if endpointStatusKey(ep) == key {
			return ep
		}
	}
	return nil
}

// SelectWithSessionAffinity selects a sticky healthy endpoint for (model, sessionID)
// using the router's SessionAffinityConfig and optional cross-pod state manager.
// Open circuit breakers are filtered out first so unhealthy pinned endpoints
// automatically fail over via HRW to the next highest-weight healthy endpoint.
func (r *Router) SelectWithSessionAffinity(
	ctx context.Context,
	endpoints []*EndpointStatus,
	model string,
	sessionID string,
) (*EndpointStatus, bool) {
	if r == nil || len(endpoints) == 0 {
		return nil, false
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	cfg := r.loadConfig()
	if cfg.SessionAffinity == nil || !cfg.SessionAffinity.Enabled {
		return nil, false
	}

	available := r.filterAvailableEndpointsWithConfig(endpoints, cfg)
	if len(available) == 0 {
		available = endpoints
	}
	return r.selectWithSessionAffinityCandidates(ctx, available, model, sessionID, cfg)
}

// AffinityRouter returns the router's active SessionAffinityRouter (if configured).
func (r *Router) AffinityRouter() *SessionAffinityRouter {
	if r == nil {
		return nil
	}
	r.mutex.RLock()
	aff := r.affinityRouter
	r.mutex.RUnlock()
	return aff
}

func (r *Router) selectWithSessionAffinityCandidates(
	ctx context.Context,
	available []*EndpointStatus,
	model string,
	sessionID string,
	cfg *RoutingConfig,
) (*EndpointStatus, bool) {
	if cfg.SessionAffinity == nil || !cfg.SessionAffinity.Enabled {
		return nil, false
	}
	if strings.TrimSpace(sessionID) == "" {
		return nil, false
	}

	r.mutex.RLock()
	affinity := r.affinityRouter
	sm := r.stateManager
	r.mutex.RUnlock()

	if affinity == nil {
		affinity = NewSessionAffinityRouter(cfg.SessionAffinity, sm, r.logger)
	}
	return affinity.Select(ctx, available, model, sessionID)
}
