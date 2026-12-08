package auth

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/yanolja/ogem/state"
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
	rotated, err := reloaded.RotateKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.NotEqual(t, vk.Key, rotated.Key)

	// ResetBudget persists zeroed usage across restart.
	reset, err := reloaded.ResetBudget(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), reset.UsageStats.TotalTokens)
	assert.Equal(t, 0.0, reset.UsageStats.TotalCost)

	reloaded3, err := NewPersistentMemoryManager(store2, slog.Default())
	require.NoError(t, err)
	_, err = reloaded3.GetKeyByValue(ctx, vk.Key)
	assert.Error(t, err)
	gotRotated, err := reloaded3.GetKeyByValue(ctx, rotated.Key)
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

func TestPersistentMemoryManager_StateKeyStore(t *testing.T) {
	ctx := context.Background()
	stateMgr, stop := state.NewMemoryManager(4 * 1024 * 1024)
	defer stop()

	keyStore, err := NewStateKeyStore(stateMgr, "ogem:test:keys", time.Hour)
	require.NoError(t, err)

	mgr1, err := NewPersistentMemoryManager(keyStore, slog.Default())
	require.NoError(t, err)

	budget := 5.0
	vk, err := mgr1.CreateKey(ctx, &KeyRequest{
		Name:   "ha-replica-tenant",
		Budget: &budget,
	})
	require.NoError(t, err)
	require.NoError(t, mgr1.UpdateUsage(ctx, vk.Key, 123, 0.12))

	// A second replica sharing the same state.Manager loads the persisted key and spend.
	mgr2, err := NewPersistentMemoryManager(keyStore, slog.Default())
	require.NoError(t, err)

	got, err := mgr2.GetKeyByValue(ctx, vk.Key)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, got.ID)
	assert.Equal(t, int64(123), got.UsageStats.TotalTokens)
	assert.InDelta(t, 0.12, got.UsageStats.TotalCost, 1e-9)
}

func TestNewPersistentMemoryManager_NilStoreFailsClosed(t *testing.T) {
	_, err := NewPersistentMemoryManager(nil, slog.Default())
	assert.Error(t, err)

	_, err = NewStateKeyStore(nil, "", 0)
	assert.Error(t, err)

	_, err = NewFileKeyStore("")
	assert.Error(t, err)
}

func TestUnifiedAuthManager_ConstantTimeMasterKey(t *testing.T) {
	cfg := &EnhancedAuthConfig{
		MasterAPIKey: "top-secret-master-key",
	}
	mgr, err := NewUnifiedAuthManager(cfg, nil, zap.NewNop().Sugar())
	require.NoError(t, err)

	reqOK := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqOK.Header.Set("Authorization", "Bearer top-secret-master-key")
	authCtx, err := mgr.AuthenticateRequest(reqOK)
	require.NoError(t, err)
	assert.Equal(t, "master", authCtx.UserID)

	reqBad := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqBad.Header.Set("Authorization", "Bearer wrong-master-key")
	_, err = mgr.AuthenticateRequest(reqBad)
	assert.Error(t, err)
}

func TestOAuth2Manager_EmptyStateRejected(t *testing.T) {
	mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
		"github": {
			Provider:     "github",
			ClientID:     "client-id",
			ClientSecret: "client-secret",
			RedirectURL:  "https://example.com/cb",
		},
	}, nil, zap.NewNop().Sugar())
	require.NoError(t, err)

	token, err := mgr.GenerateStateToken()
	require.NoError(t, err)
	assert.NotEmpty(t, token)

	// Empty state in both query and cookie must be rejected.
	req := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=github&state=", nil)
	req.AddCookie(&http.Cookie{
		Name:     "oauth_state",
		Value:    "",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	})
	rec := httptest.NewRecorder()
	mgr.HandleOAuth2Callback(rec, req)
	assert.Equal(t, http.StatusBadRequest, rec.Code)
}
