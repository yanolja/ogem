package tenancy

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type countingTenantPersistence struct {
	mu      sync.Mutex
	saves   atomic.Int64
	records map[string]*TenantSnapshot
}

func (c *countingTenantPersistence) SaveTenant(_ context.Context, tenant *Tenant, usage *UsageMetrics) error {
	c.saves.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.records == nil {
		c.records = make(map[string]*TenantSnapshot)
	}
	c.records[tenant.ID] = &TenantSnapshot{
		Tenant: cloneTenant(tenant),
		Usage:  cloneUsage(usage),
	}
	return nil
}

func (c *countingTenantPersistence) DeleteTenant(_ context.Context, tenantID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.records, tenantID)
	return nil
}

func (c *countingTenantPersistence) LoadAll(_ context.Context) ([]*TenantSnapshot, error) {
	return nil, nil
}

func (c *countingTenantPersistence) Close() error {
	return nil
}

func TestTenantManager_AsyncDirtyUsagePersistenceAndStopFlush(t *testing.T) {
	ctx := context.Background()
	logger := zap.NewNop().Sugar()
	backing := &countingTenantPersistence{}

	tm, err := NewTenantManagerWithPersistence(DefaultTenantConfig(), backing, nil, nil, logger)
	require.NoError(t, err)

	// CreateTenant persists immediately (1 save).
	require.NoError(t, tm.CreateTenant(ctx, &Tenant{
		ID:     "async-t1",
		Name:   "Async Tenant",
		Type:   TenantTypeEnterprise,
		Status: TenantStatusActive,
	}))
	assert.Equal(t, int64(1), backing.saves.Load())

	// 50 concurrent RecordInferenceUsage calls must NOT synchronously persist per request.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				assert.NoError(t, tm.RecordInferenceUsage(ctx, "async-t1", "gpt-5.4", 10, 0.01))
				assert.NoError(t, tm.AdmitRequest(ctx, "async-t1", "gpt-5.4", 10, 0.01))
			}
		}()
	}
	wg.Wait()

	// Still well below 51 saves because hot-path usage marks dirty instead of calling SaveTenant per call.
	assert.Less(t, backing.saves.Load(), int64(10))

	// Close()/Stop() flushes dirty tenant usage synchronously before returning.
	require.NoError(t, tm.Close())

	backing.mu.Lock()
	snap := backing.records["async-t1"]
	backing.mu.Unlock()
	require.NotNil(t, snap)
	require.NotNil(t, snap.Usage)
	assert.Equal(t, int64(50), snap.Usage.RequestsThisMonth)
	assert.Equal(t, int64(500), snap.Usage.TokensThisMonth)
	assert.InDelta(t, 0.50, snap.Usage.CostThisMonth, 1e-9)

	// Verify background ticker also flushes dirty usage without calling Stop().
	backing2 := &countingTenantPersistence{}
	tm2, err := NewTenantManagerWithPersistence(DefaultTenantConfig(), backing2, nil, nil, logger)
	require.NoError(t, err)
	defer tm2.Stop()

	require.NoError(t, tm2.CreateTenant(ctx, &Tenant{
		ID:     "async-t2",
		Name:   "Ticker Tenant",
		Type:   TenantTypeTeam,
		Status: TenantStatusActive,
	}))
	require.NoError(t, tm2.RecordInferenceUsage(ctx, "async-t2", "gpt-5.4", 77, 0.07))

	// Wait up to 3.5s for the 2s background flush ticker to persist the dirty tenant.
	require.Eventually(t, func() bool {
		backing2.mu.Lock()
		defer backing2.mu.Unlock()
		s := backing2.records["async-t2"]
		return s != nil && s.Usage != nil && s.Usage.TokensThisMonth == 77
	}, 3500*time.Millisecond, 50*time.Millisecond)
}
