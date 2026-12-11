package provider

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCredentialConfig_MatchesModelAndMasking(t *testing.T) {
	//nolint:gosec // G101: synthetic test key verifying MaskCredentialKey
	cfg := CredentialConfig{
		ID:             "acct-1",
		APIKey:         "sk-ant-api03-supersecretvalue9999",
		Prefix:         "pro/",
		ExcludedModels: []string{"*opus*", "claude-3-*"},
	}

	// Prefix required and stripped on match.
	routed, ok := cfg.MatchesModel("pro/claude-sonnet-4-6")
	assert.True(t, ok)
	assert.Equal(t, "claude-sonnet-4-6", routed)

	// Missing prefix rejected.
	_, ok = cfg.MatchesModel("claude-sonnet-4-6")
	assert.False(t, ok)

	// Excluded glob matches stripped or original model name.
	_, ok = cfg.MatchesModel("pro/claude-opus-4-6")
	assert.False(t, ok)
	_, ok = cfg.MatchesModel("pro/claude-3-5-sonnet")
	assert.False(t, ok)

	// MaskCredentialKey never exposes full secret.
	assert.Equal(t, "sk-a...9999", MaskCredentialKey(cfg.APIKey))
	assert.Equal(t, "****", MaskCredentialKey("short"))
	assert.Equal(t, "", MaskCredentialKey(""))
}

func TestCredentialPool_FillFirstAndModelScopedCooldown(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	disabled := false

	pool, err := NewCredentialPool([]CredentialConfig{
		//nolint:gosec // G101: synthetic test credentials for pool selection tests
		{
			ID:       "backup",
			APIKey:   "sk-backup-11112222",
			Priority: 20,
			ProxyURL: "http://proxy-a.local:8080",
		},
		{
			ID:       "primary-1",
			APIKey:   "sk-primary-11112222",
			Priority: 10,
			ProxyURL: "socks5h://user:secretpass@proxy-b.local:1080",
		},
		{
			ID:       "primary-2",
			APIKey:   "sk-primary-33334444",
			Priority: 10, // same priority as primary-1, higher index -> second
		},
		{
			ID:       "disabled-acct",
			APIKey:   "sk-disabled-99999999",
			Priority: 1,
			Enabled:  &disabled,
		},
	}, CredentialStrategyFillFirst)
	require.NoError(t, err)
	pool.now = func() time.Time { return now }

	// Sticks to primary-1 repeatedly (skipping disabled-acct).
	for i := 0; i < 4; i++ {
		entry, err := pool.Select("claude-opus-4-6")
		require.NoError(t, err)
		assert.Equal(t, "primary-1", entry.Config.ID)
		assert.Equal(t, "claude-opus-4-6", entry.RoutedModel)
		assert.NotNil(t, entry.HTTPClient)
		assert.NotNil(t, entry.StreamHTTPClient)
	}

	// Verify per-credential HTTP clients have distinct isolated transports!
	c1, ok1 := pool.HTTPClient("primary-1")
	c2, ok2 := pool.HTTPClient("backup")
	require.True(t, ok1)
	require.True(t, ok2)
	assert.NotSame(t, c1.Transport, c2.Transport, "each credential must own an isolated transport/pool")

	// Model-scoped cooldown on primary-1 for claude-opus-4-6:
	// - claude-opus-4-6 shifts to primary-2
	// - claude-sonnet-4-6 STILL stays on primary-1!
	pool.RecordModelCooldown("primary-1", "claude-opus-4-6", 30*time.Second, "429")

	opusEntry, err := pool.Select("claude-opus-4-6")
	require.NoError(t, err)
	assert.Equal(t, "primary-2", opusEntry.Config.ID)

	sonnetEntry, err := pool.Select("claude-sonnet-4-6")
	require.NoError(t, err)
	assert.Equal(t, "primary-1", sonnetEntry.Config.ID)

	// Account-level cooldown on primary-1 affects ALL models on primary-1.
	pool.RecordAccountCooldown("primary-1", 45*time.Second, "401")
	sonnetAfterAcct, err := pool.Select("claude-sonnet-4-6")
	require.NoError(t, err)
	assert.Equal(t, "primary-2", sonnetAfterAcct.Config.ID)

	// Cool down remaining accounts -> ErrAllCredentialsCooledDown.
	pool.RecordAccountCooldown("primary-2", 45*time.Second, "429")
	pool.RecordAccountCooldown("backup", 45*time.Second, "429")
	_, err = pool.Select("claude-opus-4-6")
	assert.ErrorIs(t, err, ErrAllCredentialsCooledDown)
	assert.ErrorIs(t, err, ErrNoAvailableCredential)

	// Snapshot masks API keys AND redacts proxy passwords!
	snaps := pool.Snapshot()
	require.Len(t, snaps, 4)
	assert.Equal(t, "sk-p...2222", snaps[1].MaskedAPIKey)
	assert.NotContains(t, snaps[1].MaskedAPIKey, "primary")
	assert.NotContains(t, snaps[1].ProxyURL, "secretpass")
	assert.True(t, snaps[1].AccountCooledDown)
	assert.Contains(t, snaps[1].ModelCooldowns, "claude-opus-4-6")

	// Advance clock past cooldowns -> primary-1 is available again.
	now = now.Add(60 * time.Second)
	recovered, err := pool.Select("claude-opus-4-6")
	require.NoError(t, err)
	assert.Equal(t, "primary-1", recovered.Config.ID)

	pool.CloseIdleConnections()
}

func TestCredentialPool_WeightedAndRoundRobin(t *testing.T) {
	pool, err := NewCredentialPool([]CredentialConfig{
		{ID: "heavy", APIKey: "sk-heavy-11111111", Weight: 3},
		{ID: "light", APIKey: "sk-light-22222222", Weight: 1},
	}, CredentialStrategyWeighted)
	require.NoError(t, err)

	counts := map[string]int{}
	for i := 0; i < 40; i++ {
		e, err := pool.Select("gpt-5.4")
		require.NoError(t, err)
		counts[e.Config.ID]++
	}
	assert.Equal(t, 30, counts["heavy"])
	assert.Equal(t, 10, counts["light"])

	// Round-robin alternates evenly.
	rrCounts := map[string]int{}
	for i := 0; i < 20; i++ {
		e, err := pool.SelectWithStrategy("gpt-5.4", CredentialStrategyRoundRobin)
		require.NoError(t, err)
		rrCounts[e.Config.ID]++
	}
	assert.Equal(t, 10, rrCounts["heavy"])
	assert.Equal(t, 10, rrCounts["light"])
}

func TestCredentialPool_ValidationAndConcurrentRace(t *testing.T) {
	// Invalid proxy URL rejected at construction.
	_, err := NewCredentialPool([]CredentialConfig{
		{ID: "bad-proxy", APIKey: "sk-test-12345678", ProxyURL: "ftp://invalid:21"},
	}, CredentialStrategyFillFirst)
	assert.ErrorIs(t, err, ErrInvalidProxyURL)

	// Duplicate IDs rejected.
	_, err = NewCredentialPool([]CredentialConfig{
		{ID: "dup", APIKey: "sk-1"},
		{ID: "dup", APIKey: "sk-2"},
	}, CredentialStrategyFillFirst)
	assert.Error(t, err)

	// Concurrent stress test under -race.
	pool, err := NewCredentialPool([]CredentialConfig{
		{ID: "c1", APIKey: "sk-1111111111", Weight: 2, Priority: 1},
		{ID: "c2", APIKey: "sk-2222222222", Weight: 1, Priority: 2},
	}, CredentialStrategyWeighted)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if e, selErr := pool.Select("gpt-5.4"); selErr == nil {
					assert.IsType(t, &http.Client{}, e.HTTPClient)
					if i%7 == 0 {
						pool.RecordModelCooldown(e.Config.ID, "gpt-5.4", time.Millisecond, "429")
					} else {
						pool.RecordSuccess(e.Config.ID, "gpt-5.4")
					}
				}
				_ = pool.Snapshot()
			}
		}(g)
	}
	wg.Wait()
}
