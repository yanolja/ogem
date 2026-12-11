package store

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, st.Close())
	})
	return st
}

func TestOpenSQLiteFilePragmasAndIdempotentMigrations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nested", "dir", "ogem.db")

	st, err := Open(Config{Driver: "sqlite", DSN: dbPath})
	require.NoError(t, err)
	require.Equal(t, DialectSQLite, st.Dialect())
	require.NoError(t, st.Ping(context.Background()))

	var journalMode string
	require.NoError(t, st.DB().QueryRow("PRAGMA journal_mode").Scan(&journalMode))
	assert.Equal(t, "wal", journalMode)

	var fk int
	require.NoError(t, st.DB().QueryRow("PRAGMA foreign_keys").Scan(&fk))
	assert.Equal(t, 1, fk)

	var busyTimeout int
	require.NoError(t, st.DB().QueryRow("PRAGMA busy_timeout").Scan(&busyTimeout))
	assert.Equal(t, 5000, busyTimeout)

	var syncMode int
	require.NoError(t, st.DB().QueryRow("PRAGMA synchronous").Scan(&syncMode))
	assert.Equal(t, 1, syncMode) // NORMAL = 1

	require.NoError(t, st.Close())

	// Re-open same file to verify migrations are strictly idempotent.
	st2, err := Open(Config{Driver: "sqlite", DSN: dbPath})
	require.NoError(t, err)
	defer func() { _ = st2.Close() }()

	var migrationCount int
	require.NoError(t, st2.DB().QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&migrationCount))
	assert.Equal(t, len(schemaMigrations()), migrationCount)
}

func TestOpenValidation(t *testing.T) {
	_, err := Open(Config{Driver: "mysql", DSN: "foo"})
	require.Error(t, err)

	_, err = Open(Config{Driver: "postgres", DSN: ""})
	require.Error(t, err)
}

func TestRebind(t *testing.T) {
	q := "SELECT * FROM users WHERE email = ? AND note = 'what? ''really?''' AND org_id = ? LIMIT ?"
	assert.Equal(t, q, Rebind(DialectSQLite, q))
	assert.Equal(
		t,
		"SELECT * FROM users WHERE email = $1 AND note = 'what? ''really?''' AND org_id = $2 LIMIT $3",
		Rebind(DialectPostgres, q),
	)
}

func TestOrganizationsTeamsUsersCRUDAndBudgets(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	budget100 := 100.0
	pastReset := time.Now().UTC().Add(-2 * time.Hour)
	org := &Organization{
		Name:           "Acme Corp",
		Slug:           "acme",
		Description:    "Primary org",
		BudgetUSD:      &budget100,
		BudgetDuration: "daily",
		BudgetResetAt:  &pastReset,
		SoftBudgetPct:  80,
		AllowedModels:  []string{"gpt-5.4", "claude-*"},
		Metadata:       map[string]string{"tier": "enterprise"},
	}
	require.NoError(t, st.CreateOrganization(ctx, org))
	assert.NotEmpty(t, org.ID)

	// Duplicate slug rejected.
	err := st.CreateOrganization(ctx, &Organization{Name: "Dup", Slug: "acme"})
	assert.ErrorIs(t, err, ErrAlreadyExists)

	gotOrg, err := st.GetOrganizationBySlug(ctx, "acme")
	require.NoError(t, err)
	assert.Equal(t, org.ID, gotOrg.ID)
	assert.Equal(t, []string{"gpt-5.4", "claude-*"}, gotOrg.AllowedModels)
	assert.Equal(t, "enterprise", gotOrg.Metadata["tier"])

	// Second org for pagination test.
	require.NoError(t, st.CreateOrganization(ctx, &Organization{Name: "Beta LLC", Slug: "beta"}))
	orgs, total, err := st.ListOrganizations(ctx, OrgFilter{Limit: 1, Offset: 0})
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	assert.Len(t, orgs, 1)

	orgsFiltered, totalFiltered, err := st.ListOrganizations(ctx, OrgFilter{Query: "acme"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), totalFiltered)
	require.Len(t, orgsFiltered, 1)

	// Update org + IncrementOrgSpend.
	gotOrg.Description = "Updated org"
	require.NoError(t, st.UpdateOrganization(ctx, gotOrg))
	updatedOrg, err := st.IncrementOrgSpend(ctx, org.ID, 12.50)
	require.NoError(t, err)
	assert.InDelta(t, 12.50, updatedOrg.SpentUSD, 1e-9)
	assert.Equal(t, "Updated org", updatedOrg.Description)

	// Team CRUD + IncrementTeamSpend.
	maxRPM := int64(120)
	maxTPM := int64(100000)
	budget50 := 50.0
	team := &Team{
		OrgID:          org.ID,
		Name:           "Platform Engineering",
		BudgetUSD:      &budget50,
		BudgetDuration: "24h",
		BudgetResetAt:  &pastReset,
		SoftBudgetPct:  75,
		MaxRPM:         &maxRPM,
		MaxTPM:         &maxTPM,
		AllowedModels:  []string{"gpt-5.4"},
		Metadata:       map[string]string{"cost_center": "eng-01"},
	}
	require.NoError(t, st.CreateTeam(ctx, team))
	gotTeam, err := st.GetTeam(ctx, team.ID)
	require.NoError(t, err)
	assert.Equal(t, org.ID, gotTeam.OrgID)
	require.NotNil(t, gotTeam.MaxRPM)
	assert.Equal(t, int64(120), *gotTeam.MaxRPM)

	gotTeam, err = st.IncrementTeamSpend(ctx, team.ID, 7.25)
	require.NoError(t, err)
	assert.InDelta(t, 7.25, gotTeam.SpentUSD, 1e-9)

	teams, teamTotal, err := st.ListTeams(ctx, TeamFilter{OrgID: org.ID, Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, int64(1), teamTotal)
	assert.Len(t, teams, 1)

	// User CRUD + IncrementUserSpend.
	budget25 := 25.0
	usr := &User{
		OrgID:          org.ID,
		TeamID:         team.ID,
		Email:          "Alice@Acme.Example",
		Name:           "Alice",
		Role:           "org_admin",
		SSOSub:         "oidc-sub-alice",
		BudgetUSD:      &budget25,
		BudgetDuration: "weekly",
		BudgetResetAt:  &pastReset,
		Metadata:       map[string]string{"dept": "ai"},
	}
	require.NoError(t, st.CreateUser(ctx, usr))
	gotUsr, err := st.GetUserByEmail(ctx, "alice@acme.example")
	require.NoError(t, err)
	assert.Equal(t, usr.ID, gotUsr.ID)

	gotBySub, err := st.GetUserBySSOSub(ctx, "oidc-sub-alice")
	require.NoError(t, err)
	assert.Equal(t, usr.ID, gotBySub.ID)

	gotUsr, err = st.IncrementUserSpend(ctx, usr.ID, 4.50)
	require.NoError(t, err)
	assert.InDelta(t, 4.50, gotUsr.SpentUSD, 1e-9)

	users, userTotal, err := st.ListUsers(ctx, UserFilter{TeamID: team.ID, Role: "org_admin"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), userTotal)
	assert.Len(t, users, 1)

	// Also insert a virtual key with an expired budget window.
	vk := &VirtualKeyRecord{
		ID:             "key_reset_test",
		KeyHash:        "hash_reset_test",
		KeyPrefix:      "ogem-reset",
		Name:           "Reset Key",
		OrgID:          org.ID,
		TeamID:         team.ID,
		UserID:         usr.ID,
		BudgetUSD:      &budget25,
		BudgetDuration: 2 * time.Hour,
		BudgetResetAt:  &pastReset,
		TotalTokens:    500,
		TotalRequests:  3,
		TotalCost:      9.99,
		IsActive:       true,
	}
	require.NoError(t, st.InsertVirtualKey(ctx, vk))

	// CheckAndResetBudgets should reset all 4 entities (org, team, user, key).
	now := time.Now().UTC()
	resetCount, err := st.CheckAndResetBudgets(ctx, now)
	require.NoError(t, err)
	assert.Equal(t, int64(4), resetCount)

	orgAfter, err := st.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, 0.0, orgAfter.SpentUSD)
	require.NotNil(t, orgAfter.BudgetResetAt)
	assert.True(t, orgAfter.BudgetResetAt.After(now))

	teamAfter, err := st.GetTeam(ctx, team.ID)
	require.NoError(t, err)
	assert.Equal(t, 0.0, teamAfter.SpentUSD)
	require.NotNil(t, teamAfter.BudgetResetAt)
	assert.True(t, teamAfter.BudgetResetAt.After(now))

	usrAfter, err := st.GetUser(ctx, usr.ID)
	require.NoError(t, err)
	assert.Equal(t, 0.0, usrAfter.SpentUSD)
	require.NotNil(t, usrAfter.BudgetResetAt)
	assert.True(t, usrAfter.BudgetResetAt.After(now))

	vkAfter, err := st.GetVirtualKeyByID(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), vkAfter.TotalTokens)
	assert.Equal(t, int64(0), vkAfter.TotalRequests)
	assert.Equal(t, 0.0, vkAfter.TotalCost)
	require.NotNil(t, vkAfter.BudgetResetAt)
	assert.True(t, vkAfter.BudgetResetAt.After(now))

	// Delete user, team, org cleanly.
	require.NoError(t, st.DeleteVirtualKey(ctx, vk.ID))
	require.NoError(t, st.DeleteUser(ctx, usr.ID))
	require.NoError(t, st.DeleteTeam(ctx, team.ID))
	require.NoError(t, st.DeleteOrganization(ctx, org.ID))

	_, err = st.GetOrganization(ctx, org.ID)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestSpendLogsQueryAndAggregations(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	day1 := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, 12, 11, 14, 0, 0, 0, time.UTC)

	logs := []*SpendLog{
		{
			RequestID: "req-1", Timestamp: day1, OrgID: "org-1", TeamID: "team-a", UserID: "u-1",
			KeyID: "key-1", KeyName: "Prod Key", Provider: "openai", Region: "us-east",
			Model: "gpt-5.4", RequestedModel: "gpt-5.4", Endpoint: "/v1/chat/completions",
			StatusCode: 200, LatencyMs: 120, TTFTMs: 30,
			PromptTokens: 100, CompletionTokens: 50, TotalTokens: 150, CachedTokens: 20,
			CostUSD: 0.05, CacheHit: false, Stream: true,
			Metadata: map[string]string{"env": "prod"},
		},
		{
			RequestID: "req-2", Timestamp: day1.Add(time.Hour), OrgID: "org-1", TeamID: "team-a", UserID: "u-1",
			KeyID: "key-1", KeyName: "Prod Key", Provider: "anthropic", Region: "us-west",
			Model: "claude-sonnet-5-5", RequestedModel: "claude-sonnet-5-5", Endpoint: "/v1/messages",
			StatusCode: 200, LatencyMs: 200,
			PromptTokens: 200, CompletionTokens: 100, TotalTokens: 300,
			CostUSD: 0.15, CacheHit: true, Stream: false,
		},
		{
			RequestID: "req-3", Timestamp: day2, OrgID: "org-1", TeamID: "team-b", UserID: "u-2",
			KeyID: "key-2", KeyName: "Dev Key", Provider: "openai", Region: "us-east",
			Model: "gpt-5.4", RequestedModel: "gpt-5.4", Endpoint: "/v1/chat/completions",
			StatusCode: 500, LatencyMs: 400,
			PromptTokens: 50, CompletionTokens: 0, TotalTokens: 50,
			CostUSD: 0.01, CacheHit: false, ErrorMsg: "upstream failure",
		},
	}
	for _, l := range logs {
		require.NoError(t, st.InsertSpendLog(ctx, l))
	}

	// Filtered query with pagination.
	cacheTrue := true
	cachedLogs, cachedTotal, err := st.QuerySpendLogs(ctx, SpendFilter{
		OrgID:    "org-1",
		CacheHit: &cacheTrue,
		Limit:    10,
	})
	require.NoError(t, err)
	assert.Equal(t, int64(1), cachedTotal)
	require.Len(t, cachedLogs, 1)
	assert.Equal(t, "req-2", cachedLogs[0].RequestID)

	page1, total, err := st.QuerySpendLogs(ctx, SpendFilter{OrgID: "org-1", Limit: 2, Offset: 0})
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Len(t, page1, 2)
	assert.Equal(t, "req-3", page1[0].RequestID) // newest first

	// Rollup by day.
	byDay, err := st.AggregateSpend(ctx, SpendAggregateFilter{OrgID: "org-1", GroupBy: "day"})
	require.NoError(t, err)
	assert.Equal(t, int64(3), byDay.TotalRequests)
	assert.Equal(t, int64(1), byDay.ErrorCount)
	assert.Equal(t, int64(1), byDay.CacheHits)
	assert.Equal(t, int64(500), byDay.TotalTokens)
	assert.InDelta(t, 0.21, byDay.TotalCostUSD, 1e-9)
	require.Len(t, byDay.Buckets, 2)
	assert.Equal(t, "2026-12-10", byDay.Buckets[0].GroupKey)
	assert.InDelta(t, 0.20, byDay.Buckets[0].CostUSD, 1e-9)
	assert.Equal(t, "2026-12-11", byDay.Buckets[1].GroupKey)
	assert.InDelta(t, 0.01, byDay.Buckets[1].CostUSD, 1e-9)

	// Rollup by model, provider, team, key.
	for _, groupBy := range []string{"model", "provider", "team", "key", "org", "user"} {
		agg, aggErr := st.AggregateSpend(ctx, SpendAggregateFilter{OrgID: "org-1", GroupBy: groupBy})
		require.NoError(t, aggErr, "groupBy=%s", groupBy)
		assert.NotEmpty(t, agg.Buckets, "groupBy=%s", groupBy)
	}

	// Unsupported group_by fails cleanly.
	_, err = st.AggregateSpend(ctx, SpendAggregateFilter{GroupBy: "invalid_col"})
	require.Error(t, err)
}

func TestAuditLogHashChainConcurrencyAndTamperDetection(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// Concurrent inserts under -race must produce a strictly intact hash chain.
	const workers = 8
	const perWorker = 5
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				err := st.InsertAuditLog(ctx, &AuditLog{
					EventType:    "key.created",
					Category:     "keys",
					Severity:     "info",
					ActorID:      "admin-1",
					ActorEmail:   "admin@example.com",
					ActorRole:    "platform_admin",
					Action:       "create",
					ResourceType: "virtual_key",
					ResourceID:   "key-x",
					OrgID:        "org-1",
					Result:       "success",
					DetailsJSON:  `{"ok":true}`,
				})
				assert.NoError(t, err)
			}
		}(w)
	}
	wg.Wait()

	items, total, err := st.QueryAuditLogs(ctx, AuditFilter{EventType: "key.created", Limit: 10, Offset: 0})
	require.NoError(t, err)
	assert.Equal(t, int64(workers*perWorker), total)
	assert.Len(t, items, 10)

	report, err := st.VerifyAuditChain(ctx)
	require.NoError(t, err)
	assert.True(t, report.Valid)
	assert.Equal(t, int64(workers*perWorker), report.EntriesChecked)
	assert.NotEmpty(t, report.LastHash)

	// Deliberately tamper with row seq=10 directly via SQL.
	_, err = st.DB().ExecContext(ctx, "UPDATE audit_logs SET result = 'tampered' WHERE seq = 10")
	require.NoError(t, err)

	tamperedReport, err := st.VerifyAuditChain(ctx)
	require.NoError(t, err)
	assert.False(t, tamperedReport.Valid)
	assert.Equal(t, int64(10), tamperedReport.FirstBrokenSeq)
	assert.Contains(t, tamperedReport.Reason, "entry_hash mismatch")
}

func TestTenantStorageCRUD(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	require.NoError(t, st.UpsertTenant(ctx, "t-1", []byte(`{"id":"t-1","name":"One"}`)))
	require.NoError(t, st.UpsertTenant(ctx, "t-2", []byte(`{"id":"t-2","name":"Two"}`)))
	require.NoError(t, st.UpsertTenant(ctx, "t-1", []byte(`{"id":"t-1","name":"One Updated"}`)))

	got, err := st.GetTenant(ctx, "t-1")
	require.NoError(t, err)
	assert.Contains(t, string(got), "One Updated")

	all, err := st.ListTenants(ctx)
	require.NoError(t, err)
	assert.Len(t, all, 2)

	require.NoError(t, st.DeleteTenant(ctx, "t-2"))
	_, err = st.GetTenant(ctx, "t-2")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestVirtualKeyGracePeriodRotation(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	now := time.Now().UTC()
	rec := &VirtualKeyRecord{
		ID:          "key_rot_1",
		KeyHash:     "hash_v1",
		KeyPrefix:   "ogem-v1",
		KeyEncOrRaw: "ogem-raw-v1",
		Name:        "Rotating Key",
		IsActive:    true,
	}
	require.NoError(t, st.InsertVirtualKey(ctx, rec))

	graceUntil := now.Add(10 * time.Minute)
	rotated, err := st.RotateVirtualKey(ctx, rec.ID, "hash_v2", "ogem-v2", "ogem-raw-v2", &graceUntil)
	require.NoError(t, err)
	assert.Equal(t, "hash_v2", rotated.KeyHash)
	assert.Equal(t, "hash_v1", rotated.RotatedFrom)

	// New hash resolves immediately.
	gotNew, err := st.GetVirtualKeyByHash(ctx, "hash_v2", now)
	require.NoError(t, err)
	assert.Equal(t, rec.ID, gotNew.ID)

	// Old hash still resolves within grace period.
	gotOld, err := st.GetVirtualKeyByHash(ctx, "hash_v1", now.Add(5*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, rec.ID, gotOld.ID)

	// Old hash fails once grace period expires.
	_, err = st.GetVirtualKeyByHash(ctx, "hash_v1", now.Add(15*time.Minute))
	assert.ErrorIs(t, err, ErrNotFound)
}
