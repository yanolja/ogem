package tenancy

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/store"
)

func TestTenantManager_SQLPersistenceRestartRoundTrip(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tenants.db")
	logger := zap.NewNop().Sugar()

	cfg := DefaultTenantConfig()
	cfg.StorageType = "database"
	cfg.DatabaseURL = dbPath

	tm1, err := NewTenantManager(cfg, nil, nil, logger)
	require.NoError(t, err)

	require.NoError(t, tm1.CreateTenant(ctx, &Tenant{
		ID:          "tenant-sql-1",
		Name:        "Acme Inc",
		DisplayName: "Acme",
		Type:        TenantTypeEnterprise,
		Status:      TenantStatusActive,
		Metadata:    map[string]string{"plan": "pro"},
	}))
	require.NoError(t, tm1.RecordInferenceUsage(ctx, "tenant-sql-1", "gpt-5.4", 420, 0.75))
	require.NoError(t, tm1.RecordUsage(ctx, "tenant-sql-1", &UsageRecord{Type: "token", Count: 80}))

	// Update and patch metadata.
	got1, err := tm1.GetTenant(ctx, "tenant-sql-1")
	require.NoError(t, err)
	got1.Description = "Persisted enterprise tenant"
	require.NoError(t, tm1.UpdateTenant(ctx, got1))
	_, err = tm1.PatchTenantMetadata(ctx, "tenant-sql-1", map[string]string{"region": "us-east"})
	require.NoError(t, err)

	// Create a second tenant and soft-delete it.
	require.NoError(t, tm1.CreateTenant(ctx, &Tenant{
		ID:     "tenant-sql-2",
		Name:   "To Delete",
		Type:   TenantTypeTeam,
		Status: TenantStatusActive,
	}))
	require.NoError(t, tm1.DeleteTenant(ctx, "tenant-sql-2"))
	tm1.Stop()

	// Restart TenantManager against the exact same SQLite DB and verify full reload.
	tm2, err := NewTenantManager(cfg, nil, nil, logger)
	require.NoError(t, err)
	defer tm2.Stop()

	reloaded1, err := tm2.GetTenant(ctx, "tenant-sql-1")
	require.NoError(t, err)
	assert.Equal(t, "Acme Inc", reloaded1.Name)
	assert.Equal(t, "Persisted enterprise tenant", reloaded1.Description)
	assert.Equal(t, "us-east", reloaded1.Metadata["region"])

	usage, err := tm2.GetUsageMetrics(ctx, "tenant-sql-1")
	require.NoError(t, err)
	assert.Equal(t, int64(1), usage.RequestsThisMonth)
	assert.Equal(t, int64(500), usage.TokensThisMonth)
	assert.InDelta(t, 0.75, usage.CostThisMonth, 1e-9)

	reloaded2, err := tm2.GetTenant(ctx, "tenant-sql-2")
	require.NoError(t, err)
	assert.Equal(t, TenantStatusDeleted, reloaded2.Status)
	assert.NotNil(t, reloaded2.DeletedAt)
}

func TestTenantManager_SharedStoreInjectionAndFileFallback(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop().Sugar()

	// 1. Shared *store.Store injection: Stop() must NOT close the shared store.
	sharedStore, err := store.Open(store.Config{Driver: "sqlite", DSN: ":memory:"})
	require.NoError(t, err)
	defer func() { _ = sharedStore.Close() }()

	sqlPersist, err := NewSQLTenantPersistence(sharedStore)
	require.NoError(t, err)

	tmA, err := NewTenantManagerWithPersistence(DefaultTenantConfig(), sqlPersist, nil, nil, logger)
	require.NoError(t, err)
	require.NoError(t, tmA.CreateTenant(ctx, &Tenant{ID: "shared-1", Name: "Shared Org", Type: TenantTypeTeam}))
	tmA.Stop()

	// Shared store is still open and readable by a fresh TenantManager.
	require.NoError(t, sharedStore.Ping(ctx))
	sqlPersist2, err := NewSQLTenantPersistence(sharedStore)
	require.NoError(t, err)
	tmB, err := NewTenantManagerWithPersistence(DefaultTenantConfig(), sqlPersist2, nil, nil, logger)
	require.NoError(t, err)
	defer tmB.Stop()

	got, err := tmB.GetTenant(ctx, "shared-1")
	require.NoError(t, err)
	assert.Equal(t, "Shared Org", got.Name)

	// 2. Optional JSON file fallback when DatabaseURL is empty and FilePath is set.
	filePath := filepath.Join(t.TempDir(), "tenants.json")
	fileCfg := DefaultTenantConfig()
	fileCfg.StorageType = "database"
	fileCfg.DatabaseURL = ""
	fileCfg.FilePath = filePath

	tmFile1, err := NewTenantManager(fileCfg, nil, nil, logger)
	require.NoError(t, err)
	require.NoError(t, tmFile1.CreateTenant(ctx, &Tenant{ID: "file-1", Name: "File Org", Type: TenantTypePersonal}))
	require.NoError(t, tmFile1.RecordInferenceUsage(ctx, "file-1", "gpt-5.4", 123, 0.12))
	tmFile1.Stop()

	tmFile2, err := NewTenantManager(fileCfg, nil, nil, logger)
	require.NoError(t, err)
	defer tmFile2.Stop()

	reloaded, err := tmFile2.GetTenant(ctx, "file-1")
	require.NoError(t, err)
	assert.Equal(t, "File Org", reloaded.Name)
	usage, err := tmFile2.GetUsageMetrics(ctx, "file-1")
	require.NoError(t, err)
	assert.Equal(t, int64(123), usage.TokensThisDay)
}
