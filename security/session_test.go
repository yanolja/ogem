package security

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestSessionManager_LifecycleLimitsTimeoutsAndRevocation(t *testing.T) {
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	sm := NewSessionManagerWithClock(&SessionConfig{
		Enabled:               true,
		Timeout:               15 * time.Minute, // idle timeout
		MaxAge:                1 * time.Hour,    // absolute max age
		MaxConcurrentSessions: 2,
		TokenConfig: &SessionTokenConfig{
			Length:            32,
			ValidateIP:        true,
			ValidateUserAgent: true,
		},
	}, nowFn)
	defer func() { _ = sm.Close() }()

	// 1. Create 2 sessions for alice; 3rd session evicts oldest cleanly.
	s1, err := sm.CreateSession("alice", "tenant-1", "org_admin", "10.0.0.1", "Browser/1", map[string]string{"mfa": "true"})
	require.NoError(t, err)
	assert.NotEmpty(t, s1.ID)
	assert.Equal(t, "alice", s1.UserID)
	assert.Equal(t, "tenant-1", s1.TenantID)
	assert.Equal(t, "org_admin", s1.Role)
	assert.Equal(t, now.Add(time.Hour), s1.ExpiresAt)
	assert.Equal(t, 1, sm.ActiveSessionCount("alice"))

	advance(1 * time.Minute)
	s2, err := sm.CreateSession("alice", "tenant-1", "org_admin", "10.0.0.2", "Browser/2", nil)
	require.NoError(t, err)
	assert.Equal(t, 2, sm.ActiveSessionCount("alice"))

	advance(1 * time.Minute)
	s3, err := sm.CreateSession("alice", "tenant-1", "org_admin", "10.0.0.3", "Browser/3", nil)
	require.NoError(t, err)
	assert.Equal(t, 2, sm.ActiveSessionCount("alice"))

	// s1 was evicted; s2 and s3 remain valid.
	_, err = sm.ValidateSession(s1.ID)
	assert.ErrorIs(t, err, ErrSessionNotFound)

	got2, err := sm.ValidateSession(s2.ID)
	require.NoError(t, err)
	assert.Equal(t, now, got2.LastAccessedAt)

	// Client binding check catches IP / User-Agent mismatch.
	_, err = sm.ValidateSessionWithClient(s3.ID, "10.0.0.99", "Browser/3")
	assert.ErrorIs(t, err, ErrSessionBindingMismatch)
	_, err = sm.ValidateSessionWithClient(s3.ID, "10.0.0.3", "OtherUA")
	assert.ErrorIs(t, err, ErrSessionBindingMismatch)
	_, err = sm.ValidateSessionWithClient(s3.ID, "10.0.0.3", "Browser/3")
	require.NoError(t, err)

	// 2. Idle timeout: touch s2 every 10m so it stays alive while s3 goes idle > 15m.
	advance(10 * time.Minute)
	_, err = sm.ValidateSession(s2.ID)
	require.NoError(t, err)

	advance(6 * time.Minute) // s3 idle = 16m > 15m; s2 idle = 6m <= 15m
	_, err = sm.ValidateSession(s3.ID)
	assert.ErrorIs(t, err, ErrSessionExpired)

	_, err = sm.ValidateSession(s2.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, sm.ActiveSessionCount("alice"))

	// 3. Absolute MaxAge: even if kept active every 10m, s2 expires once age > 1h.
	for i := 0; i < 4; i++ {
		advance(10 * time.Minute)
		_, _ = sm.ValidateSession(s2.ID)
	}
	advance(10 * time.Minute) // total age of s2 now > 1h
	_, err = sm.ValidateSession(s2.ID)
	assert.ErrorIs(t, err, ErrSessionExpired)
	assert.Equal(t, 0, sm.ActiveSessionCount("alice"))

	// 4. RevokeSession & RevokeUserSessions & CleanupExpired.
	b1, err := sm.CreateSession("bob", "tenant-2", "viewer", "", "", nil)
	require.NoError(t, err)
	b2, err := sm.CreateSession("bob", "tenant-2", "viewer", "", "", nil)
	require.NoError(t, err)
	c1, err := sm.CreateSession("carol", "tenant-2", "viewer", "", "", nil)
	require.NoError(t, err)

	assert.True(t, sm.RevokeSession(b1.ID))
	assert.False(t, sm.RevokeSession(b1.ID))
	assert.Equal(t, 1, sm.ActiveSessionCount("bob"))

	revokedCount := sm.RevokeUserSessions("bob")
	assert.Equal(t, 1, revokedCount)
	assert.Equal(t, 0, sm.ActiveSessionCount("bob"))
	_, err = sm.ValidateSession(b2.ID)
	assert.ErrorIs(t, err, ErrSessionNotFound)

	// Advance past idle timeout -> CleanupExpired reaps carol's session.
	advance(20 * time.Minute)
	cleaned := sm.CleanupExpired()
	assert.Equal(t, 1, cleaned)
	_, err = sm.ValidateSession(c1.ID)
	assert.ErrorIs(t, err, ErrSessionNotFound)
}

func TestSessionManager_ConcurrencyAndSecurityManagerWiring(t *testing.T) {
	mgr, err := NewSecurityManager(&SecurityConfig{
		Enabled: true,
		SessionManagement: &SessionConfig{
			Enabled:               true,
			Timeout:               24 * time.Hour,
			InactivityTimeout:     30 * time.Minute,
			MaxConcurrentSessions: 5,
		},
	}, zap.NewNop().Sugar())
	require.NoError(t, err)
	defer func() { _ = mgr.Close() }()

	sm := mgr.SessionManager()
	require.NotNil(t, sm)

	const workers = 16
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sess, cErr := sm.CreateSession("concurrent-user", "t1", "viewer", "127.0.0.1", "agent", nil)
			if cErr != nil {
				return
			}
			_, _ = sm.ValidateSession(sess.ID)
			_ = sm.ActiveSessionCount("concurrent-user")
		}()
	}
	wg.Wait()

	assert.LessOrEqual(t, sm.ActiveSessionCount("concurrent-user"), 5)
	assert.GreaterOrEqual(t, sm.ActiveSessionCount("concurrent-user"), 1)
}
