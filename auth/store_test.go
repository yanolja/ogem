package auth

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMemoryManager_DeepCopyAndRaceFree(t *testing.T) {
	ctx := context.Background()
	vkm := NewMemoryManager()

	maxTokens := int64(5000)
	maxReqs := int64(100)
	budget := 10.0
	inputModels := []string{"gpt-6.2-sol"}
	inputMeta := map[string]string{"env": "prod"}

	created, err := vkm.CreateKey(ctx, &KeyRequest{
		Name:        "tenant-race",
		Models:      inputModels,
		MaxTokens:   &maxTokens,
		MaxRequests: &maxReqs,
		Budget:      &budget,
		Metadata:    inputMeta,
	})
	require.NoError(t, err)

	// Mutating inputs and returned struct must never affect stored state.
	inputModels[0] = "mutated-input"
	inputMeta["env"] = "mutated"
	maxTokens = 1
	budget = 0.001
	created.Models[0] = "mutated-returned"
	created.Metadata["env"] = "mutated-returned"
	created.UsageStats.TotalTokens = 999999

	fetched, err := vkm.GetKey(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-6.2-sol"}, fetched.Models)
	assert.Equal(t, "prod", fetched.Metadata["env"])
	assert.Equal(t, int64(5000), *fetched.MaxTokens)
	assert.Equal(t, 10.0, *fetched.Budget)
	assert.Equal(t, int64(0), fetched.UsageStats.TotalTokens)

	// Concurrent reads, validations, updates, and usage accounting under -race.
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				k, err := vkm.GetKey(ctx, created.ID)
				if err == nil {
					k.Models = append(k.Models, "local-mutation")
					k.Metadata["worker"] = "mutated"
					k.UsageStats.TotalCost = 999
				}
				_, _ = vkm.GetKeyByValue(ctx, created.Key)
				_, _ = vkm.ListKeys(ctx)
				_, _ = vkm.ValidateKey(ctx, created.Key, "gpt-6.2-sol")
				_ = vkm.UpdateUsage(ctx, created.Key, 1, 0.001)
			}
		}(i)
	}
	wg.Wait()

	finalKey, err := vkm.GetKey(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"gpt-6.2-sol"}, finalKey.Models)
	assert.Equal(t, int64(16*30), finalKey.UsageStats.TotalRequests)
}

func TestMemoryManager_ValidateKey_MaxTokensAndBudgetRollover(t *testing.T) {
	ctx := context.Background()
	vkm := NewMemoryManager()

	t.Run("enforces MaxTokens limit", func(t *testing.T) {
		maxTokens := int64(100)
		vk, err := vkm.CreateKey(ctx, &KeyRequest{
			Name:      "token-capped",
			Models:    []string{"gpt-6.2-sol"},
			MaxTokens: &maxTokens,
		})
		require.NoError(t, err)

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6.2-sol")
		require.NoError(t, err)

		require.NoError(t, vkm.UpdateUsage(ctx, vk.Key, 100, 0.01))

		_, err = vkm.ValidateKey(ctx, vk.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "token limit exceeded")
	})

	t.Run("automatically rolls over expired BudgetDuration window", func(t *testing.T) {
		budget := 1.0
		maxTokens := int64(50)
		vk, err := vkm.CreateKey(ctx, &KeyRequest{
			Name:           "rolling-budget",
			Models:         []string{"claude-sonnet-5-5"},
			Budget:         &budget,
			MaxTokens:      &maxTokens,
			BudgetDuration: time.Hour,
		})
		require.NoError(t, err)
		require.NotNil(t, vk.BudgetResetAt)

		// Exhaust both budget and token limit.
		require.NoError(t, vkm.UpdateUsage(ctx, vk.Key, 60, 1.5))
		_, err = vkm.ValidateKey(ctx, vk.Key, "claude-sonnet-5-5")
		require.Error(t, err)

		// Simulate window expiry by moving BudgetResetAt into the past.
		past := time.Now().Add(-2 * time.Minute)
		_, err = vkm.UpdateKey(ctx, vk.ID, map[string]interface{}{
			"budget_reset_at": &past,
		})
		require.NoError(t, err)

		// ValidateKey must automatically roll over the window and allow access again.
		rolled, err := vkm.ValidateKey(ctx, vk.Key, "claude-sonnet-5-5")
		require.NoError(t, err)
		assert.Equal(t, int64(0), rolled.UsageStats.TotalTokens)
		assert.Equal(t, int64(0), rolled.UsageStats.TotalRequests)
		assert.Equal(t, 0.0, rolled.UsageStats.TotalCost)
		require.NotNil(t, rolled.BudgetResetAt)
		assert.True(t, rolled.BudgetResetAt.After(time.Now()))
	})
}

func TestPersistentMemoryManager_FileKeyStore(t *testing.T) {
	ctx := context.Background()
	storePath := filepath.Join(t.TempDir(), "keys", "virtual-keys.json")

	store, err := NewFileKeyStore(storePath)
	require.NoError(t, err)

	mgr, err := NewPersistentMemoryManager(store, slog.Default())
	require.NoError(t, err)

	budget := 25.0
	maxTokens := int64(10000)
	vk, err := mgr.CreateKey(ctx, &KeyRequest{
		Name:           "durable-tenant",
		Models:         []string{"gpt-6.2-sol", "gemini-3.8-flash"},
		Budget:         &budget,
		MaxTokens:      &maxTokens,
		BudgetDuration: 24 * time.Hour,
		Metadata:       map[string]string{"tier": "enterprise"},
	})
	require.NoError(t, err)

	require.NoError(t, mgr.UpdateUsage(ctx, vk.Key, 250, 0.42))

	// File must exist with 0600 permissions.
	info, err := os.Stat(storePath)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	// Simulate full process restart by creating a new manager from the same file store.
	store2, err := NewFileKeyStore(storePath)
	require.NoError(t, err)
	reloaded, err := NewPersistentMemoryManager(store2, slog.Default())
	require.NoError(t, err)

	got, err := reloaded.GetKeyByValue(ctx, vk.Key)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, got.ID)
	assert.Equal(t, "durable-tenant", got.Name)
	assert.Equal(t, []string{"gpt-6.2-sol", "gemini-3.8-flash"}, got.Models)
	assert.Equal(t, "enterprise", got.Metadata["tier"])
	assert.Equal(t, int64(250), got.UsageStats.TotalTokens)
	assert.Equal(t, int64(1), got.UsageStats.TotalRequests)
	assert.InDelta(t, 0.42, got.UsageStats.TotalCost, 1e-9)

	// RotateKey persists new secret and invalidates old secret across restart.
	rotated, err := reloaded.RotateKey(ctx, vk.ID, 0)
	require.NoError(t, err)
	assert.NotEqual(t, vk.Key, rotated.Key)

	// ResetBudget persists zeroed usage across restart.
	require.NoError(t, reloaded.ResetBudget(ctx, vk.ID))
	reset, err := reloaded.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), reset.UsageStats.TotalTokens)
	assert.Equal(t, 0.0, reset.UsageStats.TotalCost)

	// BlockKey & UnblockKey persist across restart.
	require.NoError(t, reloaded.BlockKey(ctx, vk.ID, "abuse"))
	_, err = reloaded.ValidateKey(ctx, rotated.Key, "gpt-6.2-sol")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "abuse")
	require.NoError(t, reloaded.UnblockKey(ctx, vk.ID))

	// RotateKey with grace period keeps previous secret valid across restart until grace expires.
	rotatedWithGrace, err := reloaded.RotateKey(ctx, vk.ID, 10*time.Minute)
	require.NoError(t, err)
	assert.NotEqual(t, rotated.Key, rotatedWithGrace.Key)

	reloaded3, err := NewPersistentMemoryManager(store2, slog.Default())
	require.NoError(t, err)
	_, err = reloaded3.GetKeyByValue(ctx, vk.Key)
	assert.Error(t, err)
	gotGrace, err := reloaded3.GetKeyByValue(ctx, rotated.Key)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, gotGrace.ID)
	gotRotated, err := reloaded3.GetKeyByValue(ctx, rotatedWithGrace.Key)
	require.NoError(t, err)
	assert.Equal(t, int64(0), gotRotated.UsageStats.TotalTokens)

	// DeleteKey persists deletion across restart.
	require.NoError(t, reloaded3.DeleteKey(ctx, vk.ID))
	reloaded4, err := NewPersistentMemoryManager(store2, slog.Default())
	require.NoError(t, err)
	keys, err := reloaded4.ListKeys(ctx)
	require.NoError(t, err)
	assert.Empty(t, keys)
}

func TestMemoryManager_CreateKeyEnterpriseFields(t *testing.T) {
	ctx := context.Background()
	mgr := NewMemoryManager()
	rpm := int64(120)
	tpm := int64(50000)

	vk, err := mgr.CreateKey(ctx, &KeyRequest{
		Name:          "enterprise-key",
		OrgID:         "org_1",
		TeamID:        "team_2",
		UserID:        "usr_3",
		MaxRPM:        &rpm,
		MaxTPM:        &tpm,
		SoftBudgetPct: 80,
	})
	require.NoError(t, err)
	assert.Equal(t, FormatKeyPrefix(vk.Key), vk.KeyPrefix)
	assert.Equal(t, "org_1", vk.OrgID)
	assert.Equal(t, "team_2", vk.TeamID)
	assert.Equal(t, "usr_3", vk.UserID)
	require.NotNil(t, vk.MaxRPM)
	assert.Equal(t, int64(120), *vk.MaxRPM)
	require.NotNil(t, vk.MaxTPM)
	assert.Equal(t, int64(50000), *vk.MaxTPM)
	assert.InDelta(t, 80.0, vk.SoftBudgetPct, 1e-9)
}

func TestNewPersistentMemoryManager_NilStoreFailsClosed(t *testing.T) {
	_, err := NewPersistentMemoryManager(nil, slog.Default())
	assert.Error(t, err)

	_, err = NewFileKeyStore("")
	assert.Error(t, err)
}
