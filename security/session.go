package security

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

const (
	defaultSessionMaxAge       = 24 * time.Hour
	defaultSessionIdleTimeout  = 2 * time.Hour
	defaultSessionTokenBytes   = 32
	minSessionTokenBytes       = 16
	maxSessionTokenBytes       = 128
	defaultMaxConcurrentPerUsr = 0 // 0 means unlimited unless explicitly configured
)

var (
	// ErrSessionNotFound is returned when a session ID does not exist or was revoked.
	ErrSessionNotFound = errors.New("security: session not found")
	// ErrSessionExpired is returned when a session exceeds its idle timeout or absolute max age.
	ErrSessionExpired = errors.New("security: session expired")
	// ErrSessionBindingMismatch is returned when IP or User-Agent validation fails.
	ErrSessionBindingMismatch = errors.New("security: session client binding mismatch")
)

// Session represents an active authenticated user session.
type Session struct {
	ID             string            `json:"id"`
	UserID         string            `json:"user_id"`
	TenantID       string            `json:"tenant_id,omitempty"`
	Role           string            `json:"role,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	LastAccessedAt time.Time         `json:"last_accessed_at"`
	ExpiresAt      time.Time         `json:"expires_at"`
	IPAddress      string            `json:"ip_address,omitempty"`
	UserAgent      string            `json:"user_agent,omitempty"`
	Metadata       map[string]string `json:"metadata,omitempty"`
}

func cloneSession(src *Session) *Session {
	if src == nil {
		return nil
	}
	cp := *src
	if src.Metadata != nil {
		cp.Metadata = make(map[string]string, len(src.Metadata))
		for k, v := range src.Metadata {
			cp.Metadata[k] = v
		}
	}
	return &cp
}

type storedSession struct {
	session Session
	seq     uint64
}

// SessionManager enforces concurrent session limits, idle timeouts, absolute max ages,
// and revocation in a concurrency-safe in-memory store.
type SessionManager struct {
	mu           sync.Mutex
	config       *SessionConfig
	idleTimeout  time.Duration
	maxAge       time.Duration
	maxPerUser   int
	tokenBytes   int
	validateIP   bool
	validateUA   bool
	nowFn        func() time.Time
	seq          uint64
	sessions     map[string]*storedSession
	userSessions map[string]map[string]struct{}
}

// NewSessionManager creates a SessionManager configured from cfg.
func NewSessionManager(cfg *SessionConfig) *SessionManager {
	return NewSessionManagerWithClock(cfg, time.Now)
}

// NewSessionManagerWithClock creates a SessionManager with an injectable clock for deterministic testing.
func NewSessionManagerWithClock(cfg *SessionConfig, nowFn func() time.Time) *SessionManager {
	if nowFn == nil {
		nowFn = time.Now
	}
	idleTimeout, maxAge := resolveSessionLifetimes(cfg)
	maxPerUser := defaultMaxConcurrentPerUsr
	tokenBytes := defaultSessionTokenBytes
	validateIP := false
	validateUA := false
	if cfg != nil {
		if cfg.MaxConcurrentSessions > 0 {
			maxPerUser = cfg.MaxConcurrentSessions
		}
		if cfg.TokenConfig != nil {
			if cfg.TokenConfig.Length > 0 {
				tokenBytes = cfg.TokenConfig.Length
			}
			validateIP = cfg.TokenConfig.ValidateIP
			validateUA = cfg.TokenConfig.ValidateUserAgent
		}
	}
	if tokenBytes < minSessionTokenBytes {
		tokenBytes = minSessionTokenBytes
	}
	if tokenBytes > maxSessionTokenBytes {
		tokenBytes = maxSessionTokenBytes
	}

	return &SessionManager{
		config:       cfg,
		idleTimeout:  idleTimeout,
		maxAge:       maxAge,
		maxPerUser:   maxPerUser,
		tokenBytes:   tokenBytes,
		validateIP:   validateIP,
		validateUA:   validateUA,
		nowFn:        nowFn,
		sessions:     make(map[string]*storedSession),
		userSessions: make(map[string]map[string]struct{}),
	}
}

func resolveSessionLifetimes(cfg *SessionConfig) (idleTimeout, maxAge time.Duration) {
	if cfg == nil {
		return defaultSessionIdleTimeout, defaultSessionMaxAge
	}
	switch {
	case cfg.MaxAge > 0 && cfg.InactivityTimeout > 0:
		return cfg.InactivityTimeout, cfg.MaxAge
	case cfg.MaxAge > 0 && cfg.Timeout > 0:
		return cfg.Timeout, cfg.MaxAge
	case cfg.MaxAge > 0:
		return 0, cfg.MaxAge
	case cfg.InactivityTimeout > 0 && cfg.Timeout > 0:
		return cfg.InactivityTimeout, cfg.Timeout
	case cfg.InactivityTimeout > 0:
		return cfg.InactivityTimeout, 0
	case cfg.Timeout > 0:
		return cfg.Timeout, cfg.Timeout
	default:
		return defaultSessionIdleTimeout, defaultSessionMaxAge
	}
}

// CreateSession issues a new cryptographically random session for userID.
// When MaxConcurrentSessions is set and already reached, the oldest active session
// for userID is evicted cleanly.
func (m *SessionManager) CreateSession(userID, tenantID, role, ip, ua string, meta map[string]string) (*Session, error) {
	if m == nil {
		return nil, errors.New("security: session manager is not initialized")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, errors.New("security: userID is required to create a session")
	}

	sessionID, err := generateSessionID(m.tokenBytes)
	if err != nil {
		return nil, err
	}

	now := m.nowFn().UTC()
	var expiresAt time.Time
	switch {
	case m.maxAge > 0:
		expiresAt = now.Add(m.maxAge)
	case m.idleTimeout > 0:
		expiresAt = now.Add(m.idleTimeout)
	}

	var metaCopy map[string]string
	if len(meta) > 0 {
		metaCopy = make(map[string]string, len(meta))
		for k, v := range meta {
			metaCopy[k] = v
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Prune already-expired sessions for this user before checking concurrent limits.
	m.pruneUserExpiredLocked(userID, now)

	if m.maxPerUser > 0 {
		for len(m.userSessions[userID]) >= m.maxPerUser {
			m.evictOldestUserSessionLocked(userID)
		}
	}

	m.seq++
	entry := &storedSession{
		session: Session{
			ID:             sessionID,
			UserID:         userID,
			TenantID:       strings.TrimSpace(tenantID),
			Role:           strings.TrimSpace(role),
			CreatedAt:      now,
			LastAccessedAt: now,
			ExpiresAt:      expiresAt,
			IPAddress:      strings.TrimSpace(ip),
			UserAgent:      ua,
			Metadata:       metaCopy,
		},
		seq: m.seq,
	}

	m.sessions[sessionID] = entry
	userSet := m.userSessions[userID]
	if userSet == nil {
		userSet = make(map[string]struct{})
		m.userSessions[userID] = userSet
	}
	userSet[sessionID] = struct{}{}

	return cloneSession(&entry.session), nil
}

// ValidateSession verifies session existence, idle timeout, and absolute max age.
// On success it atomically updates LastAccessedAt and returns a snapshot of the Session.
func (m *SessionManager) ValidateSession(sessionID string) (*Session, error) {
	return m.validateSessionInternal(sessionID, "", "", false)
}

// ValidateSessionWithClient performs ValidateSession and additionally checks IP and User-Agent
// binding when enabled in SessionTokenConfig.
func (m *SessionManager) ValidateSessionWithClient(sessionID, ip, ua string) (*Session, error) {
	return m.validateSessionInternal(sessionID, ip, ua, true)
}

func (m *SessionManager) validateSessionInternal(sessionID, ip, ua string, checkClient bool) (*Session, error) {
	if m == nil {
		return nil, errors.New("security: session manager is not initialized")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return nil, ErrSessionNotFound
	}

	now := m.nowFn().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}

	if m.isExpiredLocked(&entry.session, now) {
		m.deleteSessionLocked(sessionID, entry.session.UserID)
		return nil, ErrSessionExpired
	}

	if checkClient {
		if m.validateIP && entry.session.IPAddress != "" && strings.TrimSpace(ip) != entry.session.IPAddress {
			return nil, fmt.Errorf("%w: IP address changed", ErrSessionBindingMismatch)
		}
		if m.validateUA && entry.session.UserAgent != "" && ua != entry.session.UserAgent {
			return nil, fmt.Errorf("%w: user agent changed", ErrSessionBindingMismatch)
		}
	}

	entry.session.LastAccessedAt = now
	if m.maxAge == 0 && m.idleTimeout > 0 {
		entry.session.ExpiresAt = now.Add(m.idleTimeout)
	}

	return cloneSession(&entry.session), nil
}

// RevokeSession removes sessionID if present and returns true if a session was revoked.
func (m *SessionManager) RevokeSession(sessionID string) bool {
	if m == nil {
		return false
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return false
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.sessions[sessionID]
	if !ok {
		return false
	}
	m.deleteSessionLocked(sessionID, entry.session.UserID)
	return true
}

// RevokeUserSessions revokes all active sessions belonging to userID and returns the count removed.
func (m *SessionManager) RevokeUserSessions(userID string) int {
	if m == nil {
		return 0
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	userSet := m.userSessions[userID]
	count := len(userSet)
	for sid := range userSet {
		delete(m.sessions, sid)
	}
	delete(m.userSessions, userID)
	return count
}

// ActiveSessionCount returns the number of currently non-expired sessions for userID.
func (m *SessionManager) ActiveSessionCount(userID string) int {
	if m == nil {
		return 0
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0
	}

	now := m.nowFn().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	m.pruneUserExpiredLocked(userID, now)
	return len(m.userSessions[userID])
}

// CleanupExpired purges all expired sessions across all users and returns the number removed.
func (m *SessionManager) CleanupExpired() int {
	if m == nil {
		return 0
	}

	now := m.nowFn().UTC()

	m.mu.Lock()
	defer m.mu.Unlock()

	removed := 0
	for sid, entry := range m.sessions {
		if m.isExpiredLocked(&entry.session, now) {
			m.deleteSessionLocked(sid, entry.session.UserID)
			removed++
		}
	}
	return removed
}

// Close releases session state idempotently.
func (m *SessionManager) Close() error {
	return nil
}

func (m *SessionManager) isExpiredLocked(sess *Session, now time.Time) bool {
	if m.maxAge > 0 && now.Sub(sess.CreatedAt) > m.maxAge {
		return true
	}
	if !sess.ExpiresAt.IsZero() && now.After(sess.ExpiresAt) {
		return true
	}
	if m.idleTimeout > 0 && now.Sub(sess.LastAccessedAt) > m.idleTimeout {
		return true
	}
	return false
}

func (m *SessionManager) pruneUserExpiredLocked(userID string, now time.Time) {
	userSet := m.userSessions[userID]
	if len(userSet) == 0 {
		return
	}
	for sid := range userSet {
		entry, ok := m.sessions[sid]
		if !ok || m.isExpiredLocked(&entry.session, now) {
			m.deleteSessionLocked(sid, userID)
		}
	}
}

func (m *SessionManager) evictOldestUserSessionLocked(userID string) {
	userSet := m.userSessions[userID]
	if len(userSet) == 0 {
		return
	}
	var (
		oldestID    string
		oldestEntry *storedSession
	)
	for sid := range userSet {
		entry, ok := m.sessions[sid]
		if !ok {
			delete(userSet, sid)
			continue
		}
		if oldestEntry == nil ||
			entry.session.CreatedAt.Before(oldestEntry.session.CreatedAt) ||
			(entry.session.CreatedAt.Equal(oldestEntry.session.CreatedAt) && entry.seq < oldestEntry.seq) {
			oldestID = sid
			oldestEntry = entry
		}
	}
	if oldestID != "" {
		m.deleteSessionLocked(oldestID, userID)
	}
}

func (m *SessionManager) deleteSessionLocked(sessionID, userID string) {
	delete(m.sessions, sessionID)
	if userSet, ok := m.userSessions[userID]; ok {
		delete(userSet, sessionID)
		if len(userSet) == 0 {
			delete(m.userSessions, userID)
		}
	}
}

func generateSessionID(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("security: generate session token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
