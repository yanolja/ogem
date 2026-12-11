package auth

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/store"
)

func openTestSQLKeyManager(t *testing.T, clock func() time.Time) (*SQLKeyManager, *store.Store) {
	t.Helper()
	st, err := store.Open(store.Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	var opts []SQLKeyManagerOption
	if clock != nil {
		opts = append(opts, WithSQLKeyClock(clock))
	}
	mgr, err := NewSQLKeyManager(st, nil, opts...)
	require.NoError(t, err)
	return mgr, st
}

func TestSQLKeyManager_CRUDUpdateBlockRotateAndBudgetReset(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}

	mgr, st := openTestSQLKeyManager(t, nowFn)
	ctx := context.Background()

	// Seed org/team/user to test FK-backed ownership fields.
	org := &store.Organization{ID: "org_1", Name: "Org 1", Slug: "org-1"}
	require.NoError(t, st.CreateOrganization(ctx, org))
	team := &store.Team{ID: "team_1", OrgID: org.ID, Name: "Team 1"}
	require.NoError(t, st.CreateTeam(ctx, team))
	usr := &store.User{ID: "usr_1", OrgID: org.ID, TeamID: team.ID, Email: "dev@org1.test", Name: "Dev"}
	require.NoError(t, st.CreateUser(ctx, usr))

	maxTokens := int64(1000)
	maxReqs := int64(5)
	budget := 10.0
	vk, err := mgr.CreateKey(ctx, &KeyRequest{
		Name:           "Primary Key",
		Description:    "Prod inference key",
		OrgID:          org.ID,
		TeamID:         team.ID,
		UserID:         usr.ID,
		Models:         []string{"gpt-*", "claude-sonnet-5-5"},
		MaxTokens:      &maxTokens,
		MaxRequests:    &maxReqs,
		Budget:         &budget,
		BudgetDuration: time.Hour,
		SoftBudgetPct:  80,
		Metadata:       map[string]string{"env": "prod"},
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(vk.Key, "ogem-"))
	assert.Equal(t, FormatKeyPrefix(vk.Key), vk.KeyPrefix)
	assert.Equal(t, org.ID, vk.OrgID)
	assert.Equal(t, team.ID, vk.TeamID)
	assert.Equal(t, usr.ID, vk.UserID)

	// Validate allowed and disallowed models.
	_, err = mgr.ValidateKey(ctx, vk.Key, "gpt-5.4")
	require.NoError(t, err)
	_, err = mgr.ValidateKey(ctx, vk.Key, "gemini-4-carbon")
	require.Error(t, err)

	// UpdateKey updates models, org/team/user, budget, metadata, expires_at, is_active.
	newBudget := 25.0
	exp := now.Add(48 * time.Hour)
	updated, err := mgr.UpdateKey(ctx, vk.ID, map[string]interface{}{
		"name":            "Renamed Key",
		"models":          []string{"*"},
		"budget":          &newBudget,
		"budget_duration": 2 * time.Hour,
		"expires_at":      &exp,
		"metadata":        map[string]string{"env": "staging"},
	})
	require.NoError(t, err)
	assert.Equal(t, "Renamed Key", updated.Name)
	require.NotNil(t, updated.Budget)
	assert.InDelta(t, 25.0, *updated.Budget, 1e-9)
	assert.Equal(t, "staging", updated.Metadata["env"])

	_, err = mgr.ValidateKey(ctx, vk.Key, "gemini-4-carbon")
	require.NoError(t, err)

	// BlockKey & UnblockKey.
	require.NoError(t, mgr.BlockKey(ctx, vk.ID, "suspicious activity"))
	_, err = mgr.ValidateKey(ctx, vk.Key, "gpt-5.4")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "suspicious activity")

	require.NoError(t, mgr.UnblockKey(ctx, vk.ID))
	_, err = mgr.ValidateKey(ctx, vk.Key, "gpt-5.4")
	require.NoError(t, err)

	// RotateKey with grace period keeps old secret valid until grace expires.
	oldSecret := vk.Key
	rotated, err := mgr.RotateKey(ctx, vk.ID, 15*time.Minute)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, rotated.ID)
	assert.NotEqual(t, oldSecret, rotated.Key)
	assert.True(t, strings.HasPrefix(rotated.Key, "ogem-"))

	// Both new and old secrets validate during grace period.
	_, err = mgr.ValidateKey(ctx, rotated.Key, "gpt-5.4")
	require.NoError(t, err)
	_, err = mgr.ValidateKey(ctx, oldSecret, "gpt-5.4")
	require.NoError(t, err)

	// Usage charged via old secret accumulates on the same key ID.
	require.NoError(t, mgr.UpdateUsage(ctx, oldSecret, 250, 1.50))
	got, err := mgr.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(250), got.UsageStats.TotalTokens)
	assert.InDelta(t, 1.50, got.UsageStats.TotalCost, 1e-9)

	// Advance clock past grace period -> old secret fails, new secret still works.
	mu.Lock()
	now = now.Add(20 * time.Minute)
	mu.Unlock()
	_, err = mgr.ValidateKey(ctx, oldSecret, "gpt-5.4")
	require.Error(t, err)
	_, err = mgr.ValidateKey(ctx, rotated.Key, "gpt-5.4")
	require.NoError(t, err)

	// ResetBudget zeroes accumulated usage.
	require.NoError(t, mgr.ResetBudget(ctx, vk.ID))
	afterReset, err := mgr.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), afterReset.UsageStats.TotalTokens)
	assert.Equal(t, int64(0), afterReset.UsageStats.TotalRequests)
	assert.Equal(t, 0.0, afterReset.UsageStats.TotalCost)

	// RotateKey with zero grace period immediately invalidates old secret.
	prevSecret := rotated.Key
	rotated2, err := mgr.RotateKey(ctx, vk.ID, 0)
	require.NoError(t, err)
	_, err = mgr.ValidateKey(ctx, prevSecret, "gpt-5.4")
	require.Error(t, err)
	_, err = mgr.ValidateKey(ctx, rotated2.Key, "gpt-5.4")
	require.NoError(t, err)

	// ListKeys & DeleteKey.
	keys, err := mgr.ListKeys(ctx)
	require.NoError(t, err)
	assert.Len(t, keys, 1)

	require.NoError(t, mgr.DeleteKey(ctx, vk.ID))
	_, err = mgr.GetKey(ctx, vk.ID)
	require.Error(t, err)
}

func TestSQLKeyManager_ConcurrentQuotaReservation(t *testing.T) {
	mgr, _ := openTestSQLKeyManager(t, nil)
	ctx := context.Background()

	budget := 1.00
	vk, err := mgr.CreateKey(ctx, &KeyRequest{
		Name:   "Budgeted Key",
		Budget: &budget,
	})
	require.NoError(t, err)

	// Launch 10 concurrent callers each trying to reserve $0.40 on a $1.00 budget.
	// Strictly at most 2 reservations may succeed concurrently ($0.80 <= $1.00; 3rd would be $1.20 > $1.00).
	const callers = 10
	var (
		wg        sync.WaitGroup
		succeeded atomic.Int32
		resCh     = make(chan QuotaReservation, callers)
	)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, res, rErr := mgr.ReserveUsage(ctx, vk.Key, "gpt-5.4", 100, 0.40)
			if rErr == nil {
				succeeded.Add(1)
				resCh <- res
			}
		}()
	}
	wg.Wait()
	close(resCh)

	assert.Equal(t, int32(2), succeeded.Load())

	var reservations []QuotaReservation
	for r := range resCh {
		reservations = append(reservations, r)
	}
	require.Len(t, reservations, 2)

	// Settle first for actual $0.35, release second without charging.
	require.NoError(t, mgr.SettleUsage(ctx, reservations[0], 120, 0.35))
	mgr.ReleaseReservation(ctx, reservations[1])

	// Duplicate SettleUsage must be an idempotent no-op.
	require.NoError(t, mgr.SettleUsage(ctx, reservations[0], 999, 99.0))

	got, err := mgr.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), got.UsageStats.TotalRequests)
	assert.Equal(t, int64(120), got.UsageStats.TotalTokens)
	assert.InDelta(t, 0.35, got.UsageStats.TotalCost, 1e-9)

	// Remaining budget is $0.65, so a $0.60 reservation now succeeds.
	_, res3, err := mgr.ReserveUsage(ctx, vk.Key, "gpt-5.4", 50, 0.60)
	require.NoError(t, err)
	mgr.ReleaseReservation(ctx, res3)
}
