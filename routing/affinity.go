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

	"github.com/yanolja/ogem/state"
)

const (
	defaultSessionAffinityTTL = 30 * time.Minute
	affinityKeyPrefix         = "ogem:affinity:"

	headerSessionID     = "X-Session-ID"
	headerOgemSessionID = "X-Ogem-Session-ID"
)

// SessionAffinityConfig configures sticky session routing to maximize upstream
// prompt/prefix cache hit rates across multi-turn conversations.
type SessionAffinityConfig struct {
	Enabled        bool          `yaml:"enabled" json:"enabled"`
	TTL            time.Duration `yaml:"ttl,omitempty" json:"ttl,omitempty"`
	Header         string        `yaml:"header,omitempty" json:"header,omitempty"`
	FallbackToUser bool          `yaml:"fallback_to_user,omitempty" json:"fallback_to_user,omitempty"`
	Models         []string      `yaml:"models,omitempty" json:"models,omitempty"`
}

func normalizeSessionAffinityConfig(cfg *SessionAffinityConfig) SessionAffinityConfig {
	if cfg == nil {
		return SessionAffinityConfig{TTL: defaultSessionAffinityTTL}
	}
	out := *cfg
	if out.TTL <= 0 {
		out.TTL = defaultSessionAffinityTTL
	}
	out.Header = strings.TrimSpace(out.Header)
	out.Models = normalizeAffinityModels(cfg.Models)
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
//  4. metadata["session_id"] (string)
//  5. user (only when cfg != nil && cfg.FallbackToUser)
func ExtractSessionID(headers http.Header, metadata map[string]any, user string, cfg *SessionAffinityConfig) string {
	if headers != nil {
		if cfg != nil {
			if customHeader := strings.TrimSpace(cfg.Header); customHeader != "" {
				if v := strings.TrimSpace(headers.Get(customHeader)); v != "" {
					return v
				}
			}
		}
		if v := strings.TrimSpace(headers.Get(headerSessionID)); v != "" {
			return v
		}
		if v := strings.TrimSpace(headers.Get(headerOgemSessionID)); v != "" {
			return v
		}
	}

	if metadata != nil {
		if raw, ok := metadata["session_id"]; ok {
			if s, isStr := raw.(string); isStr {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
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

// SessionAffinityRouter routes requests deterministically to the same healthy
// endpoint for a given (sessionID, model) pair using Rendezvous (HRW) hashing
// with optional cross-pod sticky bindings via state.Manager.
type SessionAffinityRouter struct {
	mu           sync.RWMutex
	config       SessionAffinityConfig
	stateManager state.Manager
	logger       *zap.SugaredLogger
}

// NewSessionAffinityRouter creates a new SessionAffinityRouter.
func NewSessionAffinityRouter(cfg *SessionAffinityConfig, sm state.Manager, logger *zap.SugaredLogger) *SessionAffinityRouter {
	if logger == nil {
		logger = zap.NewNop().Sugar()
	}
	return &SessionAffinityRouter{
		config:       normalizeSessionAffinityConfig(cfg),
		stateManager: sm,
		logger:       logger,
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
// endpoints are provided.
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

	var cacheKey string
	var pinnedKey string
	if sm != nil {
		cacheKey = affinityCacheKey(model, sessionID)
		loadCtx := ctx
		if loadCtx == nil {
			loadCtx = context.Background()
		}
		raw, err := sm.LoadCache(loadCtx, cacheKey)
		if err != nil {
			s.logger.Debugw("Session affinity cache read failed, falling back to HRW", "error", err)
		} else if len(raw) > 0 {
			pinnedKey = strings.TrimSpace(string(raw))
			if ep := findEndpointByKey(endpoints, pinnedKey); ep != nil {
				return ep, true
			}
		}
	}

	selected := SelectHRW(endpoints, sessionID)
	if selected == nil {
		return nil, false
	}

	if sm != nil {
		selectedKey := endpointStatusKey(selected)
		if selectedKey != "" && selectedKey != pinnedKey {
			saveCtx := ctx
			if saveCtx == nil {
				saveCtx = context.Background()
			}
			if err := sm.SaveCache(saveCtx, cacheKey, []byte(selectedKey), cfg.TTL); err != nil {
				s.logger.Debugw("Session affinity cache write failed", "endpoint", selectedKey, "error", err)
			}
		}
	}

	return selected, true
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
