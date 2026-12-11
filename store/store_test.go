package store

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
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

type testAESGCMFieldCipher struct {
	aead cipher.AEAD
}

func newTestAESGCMFieldCipher(t *testing.T) *testAESGCMFieldCipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := io.ReadFull(rand.Reader, key)
	require.NoError(t, err)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	return &testAESGCMFieldCipher{aead: aead}
}

func (c *testAESGCMFieldCipher) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return encryptedFieldPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

func (c *testAESGCMFieldCipher) Decrypt(ciphertext string) (string, error) {
	if !strings.HasPrefix(ciphertext, encryptedFieldPrefix) {
		return "", errors.New("bad prefix")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(ciphertext, encryptedFieldPrefix))
	if err != nil {
		return "", err
	}
	ns := c.aead.NonceSize()
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func TestStore_AtRestFieldEncryptionAndLegacyPlaintextCompatibility(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. Write legacy plaintext rows BEFORE enabling FieldCipher.
	legacyOrg := &Organization{
		ID:       "org_legacy",
		Name:     "Legacy Org",
		Slug:     "legacy-org",
		Metadata: map[string]string{"legacy_tag": "plain-org"},
	}
	require.NoError(t, st.CreateOrganization(ctx, legacyOrg))
	legacyTeam := &Team{
		ID:       "team_legacy",
		OrgID:    legacyOrg.ID,
		Name:     "Legacy Team",
		Metadata: map[string]string{"legacy_tag": "plain-team"},
	}
	require.NoError(t, st.CreateTeam(ctx, legacyTeam))
	legacyUser := &User{
		ID:       "usr_legacy",
		OrgID:    legacyOrg.ID,
		TeamID:   legacyTeam.ID,
		Email:    "legacy@example.com",
		Name:     "Legacy User",
		Metadata: map[string]string{"legacy_tag": "plain-user"},
	}
	require.NoError(t, st.CreateUser(ctx, legacyUser))
	legacyKey := &VirtualKeyRecord{
		ID:          "key_legacy",
		KeyHash:     "hash_legacy",
		KeyPrefix:   "ogem-legacy",
		KeyEncOrRaw: "ogem-legacy-plaintext-secret",
		Name:        "Legacy Key",
		OrgID:       legacyOrg.ID,
		IsActive:    true,
		Metadata:    map[string]string{"legacy_tag": "plain-key"},
	}
	require.NoError(t, st.InsertVirtualKey(ctx, legacyKey))
	require.NoError(t, st.UpsertTenant(ctx, "tenant_legacy", []byte(`{"id":"tenant_legacy","secret":"plain-tenant"}`)))

	// 2. Enable transparent AES-256-GCM at-rest FieldCipher.
	fc := newTestAESGCMFieldCipher(t)
	st.SetFieldCipher(fc)

	// 3. Verify all legacy plaintext rows still read cleanly after enabling encryption.
	gotLegacyOrg, err := st.GetOrganization(ctx, legacyOrg.ID)
	require.NoError(t, err)
	assert.Equal(t, "plain-org", gotLegacyOrg.Metadata["legacy_tag"])

	gotLegacyTeam, err := st.GetTeam(ctx, legacyTeam.ID)
	require.NoError(t, err)
	assert.Equal(t, "plain-team", gotLegacyTeam.Metadata["legacy_tag"])

	gotLegacyUser, err := st.GetUser(ctx, legacyUser.ID)
	require.NoError(t, err)
	assert.Equal(t, "plain-user", gotLegacyUser.Metadata["legacy_tag"])

	gotLegacyKey, err := st.GetVirtualKeyByID(ctx, legacyKey.ID)
	require.NoError(t, err)
	assert.Equal(t, "ogem-legacy-plaintext-secret", gotLegacyKey.KeyEncOrRaw)
	assert.Equal(t, "plain-key", gotLegacyKey.Metadata["legacy_tag"])

	gotLegacyTenant, err := st.GetTenant(ctx, "tenant_legacy")
	require.NoError(t, err)
	assert.Contains(t, string(gotLegacyTenant), "plain-tenant")

	// 4. Write new rows AFTER enabling FieldCipher and inspect raw SQLite columns.
	encOrg := &Organization{
		ID:       "org_enc",
		Name:     "Encrypted Org",
		Slug:     "enc-org",
		Metadata: map[string]string{"billing_secret": "org-sensitive-value"},
	}
	require.NoError(t, st.CreateOrganization(ctx, encOrg))

	encTeam := &Team{
		ID:       "team_enc",
		OrgID:    encOrg.ID,
		Name:     "Encrypted Team",
		Metadata: map[string]string{"webhook_secret": "team-sensitive-value"},
	}
	require.NoError(t, st.CreateTeam(ctx, encTeam))

	encUser := &User{
		ID:       "usr_enc",
		OrgID:    encOrg.ID,
		TeamID:   encTeam.ID,
		Email:    "enc@example.com",
		Name:     "Encrypted User",
		Metadata: map[string]string{"phone": "user-sensitive-value"},
	}
	require.NoError(t, st.CreateUser(ctx, encUser))

	encKey := &VirtualKeyRecord{
		ID:          "key_enc",
		KeyHash:     "hash_enc_v1",
		KeyPrefix:   "ogem-enc1",
		KeyEncOrRaw: "ogem-super-secret-raw-token-v1",
		Name:        "Encrypted Key",
		OrgID:       encOrg.ID,
		TeamID:      encTeam.ID,
		UserID:      encUser.ID,
		IsActive:    true,
		Metadata:    map[string]string{"owner_note": "key-sensitive-value"},
	}
	require.NoError(t, st.InsertVirtualKey(ctx, encKey))
	require.NoError(t, st.UpsertTenant(ctx, "tenant_enc", []byte(`{"id":"tenant_enc","api_token":"tenant-sensitive-value"}`)))

	// Inspect raw SQLite columns directly to verify ciphertext prefix and absence of plaintext.
	assertRawEncrypted := func(query, id, forbiddenPlaintext string) {
		t.Helper()
		var raw string
		require.NoError(t, st.DB().QueryRowContext(ctx, query, id).Scan(&raw))
		assert.True(t, strings.HasPrefix(raw, "enc:v1:"), "raw column must start with enc:v1:, got %q", raw)
		assert.NotContains(t, raw, forbiddenPlaintext)
	}
	assertRawEncrypted("SELECT metadata FROM organizations WHERE id = ?", encOrg.ID, "org-sensitive-value")
	assertRawEncrypted("SELECT metadata FROM teams WHERE id = ?", encTeam.ID, "team-sensitive-value")
	assertRawEncrypted("SELECT metadata FROM users WHERE id = ?", encUser.ID, "user-sensitive-value")
	assertRawEncrypted("SELECT key_enc_or_raw FROM virtual_keys WHERE id = ?", encKey.ID, "ogem-super-secret-raw-token-v1")
	assertRawEncrypted("SELECT metadata FROM virtual_keys WHERE id = ?", encKey.ID, "key-sensitive-value")
	assertRawEncrypted("SELECT payload FROM tenants WHERE id = ?", "tenant_enc", "tenant-sensitive-value")

	// Rotate virtual key and ensure rotated secret is also encrypted on disk and decrypted on read.
	rotated, err := st.RotateVirtualKey(ctx, encKey.ID, "hash_enc_v2", "ogem-enc2", "ogem-super-secret-raw-token-v2", nil)
	require.NoError(t, err)
	assert.Equal(t, "ogem-super-secret-raw-token-v2", rotated.KeyEncOrRaw)
	assertRawEncrypted("SELECT key_enc_or_raw FROM virtual_keys WHERE id = ?", encKey.ID, "ogem-super-secret-raw-token-v2")

	// Verify reads decrypt every entity transparently.
	gotOrg, err := st.GetOrganization(ctx, encOrg.ID)
	require.NoError(t, err)
	assert.Equal(t, "org-sensitive-value", gotOrg.Metadata["billing_secret"])

	gotTeam, err := st.GetTeam(ctx, encTeam.ID)
	require.NoError(t, err)
	assert.Equal(t, "team-sensitive-value", gotTeam.Metadata["webhook_secret"])

	gotUser, err := st.GetUser(ctx, encUser.ID)
	require.NoError(t, err)
	assert.Equal(t, "user-sensitive-value", gotUser.Metadata["phone"])

	gotKey, err := st.GetVirtualKeyByID(ctx, encKey.ID)
	require.NoError(t, err)
	assert.Equal(t, "ogem-super-secret-raw-token-v2", gotKey.KeyEncOrRaw)
	assert.Equal(t, "key-sensitive-value", gotKey.Metadata["owner_note"])

	gotTenant, err := st.GetTenant(ctx, "tenant_enc")
	require.NoError(t, err)
	assert.Contains(t, string(gotTenant), "tenant-sensitive-value")

	allTenants, err := st.ListTenants(ctx)
	require.NoError(t, err)
	assert.Len(t, allTenants, 2)
	assert.Contains(t, string(allTenants["tenant_enc"]), "tenant-sensitive-value")
	assert.Contains(t, string(allTenants["tenant_legacy"]), "plain-tenant")

	// 5. Removing cipher fails closed when reading encrypted rows (never returns raw ciphertext).
	st.SetFieldCipher(nil)
	_, err = st.GetVirtualKeyByID(ctx, encKey.ID)
	require.Error(t, err)
	_, err = st.GetTenant(ctx, "tenant_enc")
	require.Error(t, err)

	// 6. Verify Postgres JSONB wrapping & unwrapping helper round-trip.
	pgHelper := &Store{dialect: DialectPostgres, cipher: fc}
	pgStored, err := pgHelper.encryptJSONField(`{"k":"v"}`)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(pgStored, `"enc:v1:`))
	assert.True(t, strings.HasSuffix(pgStored, `"`))
	pgPlain, err := pgHelper.decryptJSONField(pgStored)
	require.NoError(t, err)
	assert.Equal(t, `{"k":"v"}`, pgPlain)
}

type testKMSFieldCipher struct {
	aead cipher.AEAD
}

func newTestKMSFieldCipher(t *testing.T) *testKMSFieldCipher {
	t.Helper()
	key := make([]byte, 32)
	_, err := io.ReadFull(rand.Reader, key)
	require.NoError(t, err)
	block, err := aes.NewCipher(key)
	require.NoError(t, err)
	aead, err := cipher.NewGCM(block)
	require.NoError(t, err)
	return &testKMSFieldCipher{aead: aead}
}

func (c *testKMSFieldCipher) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := c.aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return kmsEncryptedFieldPrefix + "wrapped-dek:" + base64.StdEncoding.EncodeToString(sealed), nil
}

func (c *testKMSFieldCipher) Decrypt(ciphertext string) (string, error) {
	if !strings.HasPrefix(ciphertext, kmsEncryptedFieldPrefix) {
		return "", errors.New("bad kms prefix")
	}
	rest := strings.TrimPrefix(ciphertext, kmsEncryptedFieldPrefix)
	_, payloadB64, ok := strings.Cut(rest, ":")
	if !ok {
		return "", errors.New("malformed kms ciphertext")
	}
	raw, err := base64.StdEncoding.DecodeString(payloadB64)
	if err != nil {
		return "", err
	}
	ns := c.aead.NonceSize()
	plain, err := c.aead.Open(nil, raw[:ns], raw[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func TestStore_KMSFieldEncryptionAndFailClosedWithoutCipher(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	kmsCipher := newTestKMSFieldCipher(t)
	st.SetFieldCipher(kmsCipher)

	org := &Organization{
		ID:   "org_kms",
		Name: "KMS Org",
		Slug: "kms-org",
		// #nosec G101 -- synthetic test metadata fixture
		Metadata: map[string]string{"secret_ref": "kms-org-secret"},
	}
	require.NoError(t, st.CreateOrganization(ctx, org))

	vk := &VirtualKeyRecord{
		ID:          "key_kms",
		KeyHash:     "hash_kms_v1",
		KeyPrefix:   "ogem-kms1",
		KeyEncOrRaw: "ogem-kms-protected-raw-key",
		Name:        "KMS Virtual Key",
		OrgID:       org.ID,
		IsActive:    true,
		// #nosec G101 -- synthetic test metadata fixture
		Metadata: map[string]string{"owner_secret": "kms-key-secret"},
	}
	require.NoError(t, st.InsertVirtualKey(ctx, vk))
	require.NoError(t, st.UpsertTenant(ctx, "tenant_kms", []byte(`{"id":"tenant_kms","secret":"kms-tenant-secret"}`)))

	// Raw SQLite columns must start with "kms:v1:" and never contain plaintext.
	for _, check := range []struct {
		query     string
		id        string
		forbidden string
	}{
		{"SELECT metadata FROM organizations WHERE id = ?", org.ID, "kms-org-secret"},
		{"SELECT key_enc_or_raw FROM virtual_keys WHERE id = ?", vk.ID, "ogem-kms-protected-raw-key"},
		{"SELECT metadata FROM virtual_keys WHERE id = ?", vk.ID, "kms-key-secret"},
		{"SELECT payload FROM tenants WHERE id = ?", "tenant_kms", "kms-tenant-secret"},
	} {
		var raw string
		require.NoError(t, st.DB().QueryRowContext(ctx, check.query, check.id).Scan(&raw))
		assert.True(t, strings.HasPrefix(raw, "kms:v1:"), "raw column must start with kms:v1:, got %q", raw)
		assert.NotContains(t, raw, check.forbidden)
	}

	// Transparent decryption on read.
	gotOrg, err := st.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.Equal(t, "kms-org-secret", gotOrg.Metadata["secret_ref"])

	gotKey, err := st.GetVirtualKeyByID(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, "ogem-kms-protected-raw-key", gotKey.KeyEncOrRaw)
	assert.Equal(t, "kms-key-secret", gotKey.Metadata["owner_secret"])

	gotTenant, err := st.GetTenant(ctx, "tenant_kms")
	require.NoError(t, err)
	assert.Contains(t, string(gotTenant), "kms-tenant-secret")

	// Removing FieldCipher must fail closed on "kms:v1:" rows (never return raw ciphertext).
	st.SetFieldCipher(nil)
	_, err = st.GetOrganization(ctx, org.ID)
	require.Error(t, err)
	_, err = st.GetVirtualKeyByID(ctx, vk.ID)
	require.Error(t, err)
	_, err = st.GetTenant(ctx, "tenant_kms")
	require.Error(t, err)

	// Verify Postgres JSONB wrapping & unwrapping with "kms:v1:" prefix.
	pgHelper := &Store{dialect: DialectPostgres, cipher: kmsCipher}
	pgStored, err := pgHelper.encryptJSONField(`{"kms":true}`)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(pgStored, `"kms:v1:`))
	assert.True(t, strings.HasSuffix(pgStored, `"`))
	pgPlain, err := pgHelper.decryptJSONField(pgStored)
	require.NoError(t, err)
	assert.Equal(t, `{"kms":true}`, pgPlain)
}

func TestStore_SQLiteWALReadWritePoolSplitAndConcurrency(t *testing.T) {
	ctx := context.Background()

	// In-memory SQLite shares a single DB handle.
	memStore := openTestStore(t)
	assert.Same(t, memStore.DB(), memStore.ReadDB())

	// File-backed SQLite opens a distinct read-only pool alongside the 1-conn writer.
	dbPath := filepath.Join(t.TempDir(), "wal-pool.db")
	st, err := Open(Config{Driver: "sqlite", DSN: dbPath})
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()

	assert.NotSame(t, st.DB(), st.ReadDB(), "file-backed SQLite must open separate readDB pool")

	// Read pool must refuse write statements (mode=ro / query_only=ON).
	_, writeOnReadErr := st.ReadDB().ExecContext(ctx, "DELETE FROM organizations")
	require.Error(t, writeOnReadErr)

	// Seed org, team, user, key, and tenant.
	org := &Organization{ID: "org_wal", Name: "WAL Org", Slug: "wal-org"}
	require.NoError(t, st.CreateOrganization(ctx, org))
	team := &Team{ID: "team_wal", OrgID: org.ID, Name: "WAL Team"}
	require.NoError(t, st.CreateTeam(ctx, team))
	usr := &User{ID: "usr_wal", OrgID: org.ID, TeamID: team.ID, Email: "wal@example.com", Name: "WAL User"}
	require.NoError(t, st.CreateUser(ctx, usr))
	require.NoError(t, st.InsertVirtualKey(ctx, &VirtualKeyRecord{
		ID:          "key_wal",
		KeyHash:     "hash_wal_1",
		KeyPrefix:   "ogem-wal1",
		KeyEncOrRaw: "ogem-wal-secret",
		Name:        "WAL Key",
		OrgID:       org.ID,
		TeamID:      team.ID,
		UserID:      usr.ID,
		IsActive:    true,
	}))
	require.NoError(t, st.UpsertTenant(ctx, "tenant_wal", []byte(`{"id":"tenant_wal"}`)))

	// Run concurrent writers (spend batches, usage, audit, spend adds) alongside heavy readers under -race.
	var wg sync.WaitGroup
	errCh := make(chan error, 64)

	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				if err := st.AddOrgSpend(ctx, org.ID, 0.01); err != nil {
					errCh <- err
					return
				}
				if err := st.AddTeamSpend(ctx, team.ID, 0.01); err != nil {
					errCh <- err
					return
				}
				if err := st.AddUserSpend(ctx, usr.ID, 0.01); err != nil {
					errCh <- err
					return
				}
				if err := st.InsertSpendLog(ctx, &SpendLog{
					RequestID: fmt.Sprintf("req-%d-%d", worker, i),
					OrgID:     org.ID,
					TeamID:    team.ID,
					UserID:    usr.ID,
					KeyID:     "key_wal",
					Provider:  "openai",
					Model:     "gpt-5.4",
					CostUSD:   0.01,
				}); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}

	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				if _, err := st.GetVirtualKeyByHash(ctx, "hash_wal_1", time.Now().UTC()); err != nil {
					errCh <- err
					return
				}
				if _, err := st.GetOrganization(ctx, org.ID); err != nil {
					errCh <- err
					return
				}
				if _, err := st.GetTeam(ctx, team.ID); err != nil {
					errCh <- err
					return
				}
				if _, err := st.GetUser(ctx, usr.ID); err != nil {
					errCh <- err
					return
				}
				if _, _, err := st.QuerySpendLogs(ctx, SpendFilter{OrgID: org.ID, Limit: 10}); err != nil {
					errCh <- err
					return
				}
				if _, err := st.AggregateSpend(ctx, SpendAggregateFilter{OrgID: org.ID, GroupBy: "model"}); err != nil {
					errCh <- err
					return
				}
				if _, err := st.GetTenant(ctx, "tenant_wal"); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	wg.Wait()
	close(errCh)
	for e := range errCh {
		require.NoError(t, e)
	}

	gotOrg, err := st.GetOrganization(ctx, org.ID)
	require.NoError(t, err)
	assert.InDelta(t, 0.60, gotOrg.SpentUSD, 1e-6)

	gotTeam, err := st.GetTeam(ctx, team.ID)
	require.NoError(t, err)
	assert.InDelta(t, 0.60, gotTeam.SpentUSD, 1e-6)

	gotUser, err := st.GetUser(ctx, usr.ID)
	require.NoError(t, err)
	assert.InDelta(t, 0.60, gotUser.SpentUSD, 1e-6)

	// Missing IDs return ErrNotFound on write-only spend helpers.
	assert.ErrorIs(t, st.AddOrgSpend(ctx, "missing", 1.0), ErrNotFound)
	assert.ErrorIs(t, st.AddTeamSpend(ctx, "missing", 1.0), ErrNotFound)
	assert.ErrorIs(t, st.AddUserSpend(ctx, "missing", 1.0), ErrNotFound)
}

func TestStore_ApplySpendBatch(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "batch.db")
	st, err := Open(Config{Driver: "sqlite", DSN: dbPath})
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()

	// Empty batch is a clean no-op.
	require.NoError(t, st.ApplySpendBatch(ctx, nil, nil, nil, nil))

	org1 := &Organization{ID: "org_b1", Name: "Batch Org 1", Slug: "batch-org-1"}
	org2 := &Organization{ID: "org_b2", Name: "Batch Org 2", Slug: "batch-org-2"}
	require.NoError(t, st.CreateOrganization(ctx, org1))
	require.NoError(t, st.CreateOrganization(ctx, org2))

	team1 := &Team{ID: "team_b1", OrgID: org1.ID, Name: "Batch Team 1"}
	require.NoError(t, st.CreateTeam(ctx, team1))

	user1 := &User{ID: "usr_b1", OrgID: org1.ID, TeamID: team1.ID, Email: "b1@example.com", Name: "Batch User 1"}
	require.NoError(t, st.CreateUser(ctx, user1))

	const nLogs = 100
	logs := make([]*SpendLog, 0, nLogs)
	orgDeltas := map[string]float64{
		org1.ID: 0,
		org2.ID: 0,
		"":      99.0, // ignored empty key
	}
	teamDeltas := map[string]float64{
		team1.ID: 0,
		"zero":   0,
		"neg":    -5.0,
	}
	userDeltas := map[string]float64{
		user1.ID: 0,
	}

	for i := 0; i < nLogs; i++ {
		orgID := org1.ID
		teamID := team1.ID
		userID := user1.ID
		cost := 0.02
		if i%4 == 0 {
			orgID = org2.ID
			teamID = ""
			userID = ""
			cost = 0.05
		}
		logs = append(logs, &SpendLog{
			RequestID:        fmt.Sprintf("batch-req-%03d", i),
			OrgID:            orgID,
			TeamID:           teamID,
			UserID:           userID,
			Provider:         "openai",
			Model:            "gpt-5.4",
			PromptTokens:     100,
			CompletionTokens: 50,
			TotalTokens:      150,
			CostUSD:          cost,
			StatusCode:       200,
			Metadata:         map[string]string{"batch": "1"},
		})
		orgDeltas[orgID] += cost
		if teamID != "" {
			teamDeltas[teamID] += cost
		}
		if userID != "" {
			userDeltas[userID] += cost
		}
	}

	require.NoError(t, st.ApplySpendBatch(ctx, logs, orgDeltas, teamDeltas, userDeltas))

	// Verify all 100 logs persisted with generated IDs.
	queried, total, err := st.QuerySpendLogs(ctx, SpendFilter{Limit: 150})
	require.NoError(t, err)
	assert.Equal(t, int64(nLogs), total)
	assert.Len(t, queried, nLogs)
	for _, l := range logs {
		assert.True(t, strings.HasPrefix(l.ID, "spnd_"))
	}

	// Verify aggregated deltas (25 logs for org2 @ 0.05 = 1.25; 75 logs for org1/team1/user1 @ 0.02 = 1.50).
	gotOrg1, err := st.GetOrganization(ctx, org1.ID)
	require.NoError(t, err)
	assert.InDelta(t, 1.50, gotOrg1.SpentUSD, 1e-6)

	gotOrg2, err := st.GetOrganization(ctx, org2.ID)
	require.NoError(t, err)
	assert.InDelta(t, 1.25, gotOrg2.SpentUSD, 1e-6)

	gotTeam1, err := st.GetTeam(ctx, team1.ID)
	require.NoError(t, err)
	assert.InDelta(t, 1.50, gotTeam1.SpentUSD, 1e-6)

	gotUser1, err := st.GetUser(ctx, user1.ID)
	require.NoError(t, err)
	assert.InDelta(t, 1.50, gotUser1.SpentUSD, 1e-6)

	// Verify spend aggregate matches sum (1.50 + 1.25 = 2.75).
	agg, err := st.AggregateSpend(ctx, SpendAggregateFilter{})
	require.NoError(t, err)
	assert.Equal(t, int64(nLogs), agg.TotalRequests)
	assert.InDelta(t, 2.75, agg.TotalCostUSD, 1e-6)
}
