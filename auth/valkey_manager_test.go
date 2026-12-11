package auth

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/yanolja/ogem/state"
)

func TestValkeyKeyManager_MultiReplicaRevocationAndDeleteIsolation(t *testing.T) {
	ctx := context.Background()
	sharedStore, stop := state.NewMemoryManager(8 * 1024 * 1024)
	defer stop()

	replicaA, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithKeyPrefix("ogem:test:vk"))
	require.NoError(t, err)
	replicaB, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithKeyPrefix("ogem:test:vk"))
	require.NoError(t, err)

	// Replica A creates K1 and K2.
	k1, err := replicaA.CreateKey(ctx, &KeyRequest{
		Name:   "tenant-k1",
		Models: []string{"gpt-6.2-sol"},
	})
	require.NoError(t, err)
	k2, err := replicaA.CreateKey(ctx, &KeyRequest{
		Name:   "tenant-k2",
		Models: []string{"gpt-6.2-sol"},
	})
	require.NoError(t, err)

	// Replica B sees both keys immediately.
	got1, err := replicaB.ValidateKey(ctx, k1.Key, "gpt-6.2-sol")
	require.NoError(t, err)
	assert.Equal(t, k1.ID, got1.ID)
	got2, err := replicaB.ValidateKey(ctx, k2.Key, "gpt-6.2-sol")
	require.NoError(t, err)
	assert.Equal(t, k2.ID, got2.ID)

	// Replica A revokes K1 (is_active = false).
	revoked, err := replicaA.UpdateKey(ctx, k1.ID, map[string]interface{}{"is_active": false})
	require.NoError(t, err)
	assert.False(t, revoked.IsActive)

	// Replica B immediately rejects K1.
	_, err = replicaB.ValidateKey(ctx, k1.Key, "gpt-6.2-sol")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inactive")

	_, _, err = replicaB.ReserveUsage(ctx, k1.Key, "gpt-6.2-sol", 10, 0.001)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inactive")

	// Replica B updates usage on K2 (both UpdateUsage and ReserveUsage/SettleUsage).
	require.NoError(t, replicaB.UpdateUsage(ctx, k2.Key, 150, 0.25))
	_, res2, err := replicaB.ReserveUsage(ctx, k2.Key, "gpt-6.2-sol", 50, 0.05)
	require.NoError(t, err)
	require.NoError(t, replicaB.SettleUsage(ctx, res2, 60, 0.06))

	// Usage updates on K2 MUST NEVER restore K1.
	_, err = replicaB.ValidateKey(ctx, k1.Key, "gpt-6.2-sol")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inactive")

	got1After, err := replicaB.GetKey(ctx, k1.ID)
	require.NoError(t, err)
	assert.False(t, got1After.IsActive)

	// K2 usage accumulated cleanly and is visible from Replica A.
	got2FromA, err := replicaA.GetKey(ctx, k2.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(210), got2FromA.UsageStats.TotalTokens)
	assert.Equal(t, int64(2), got2FromA.UsageStats.TotalRequests)
	assert.InDelta(t, 0.31, got2FromA.UsageStats.TotalCost, 1e-9)

	// Replica A deletes K1 (tombstones both id and hash records).
	require.NoError(t, replicaA.DeleteKey(ctx, k1.ID))

	// Replica B immediately rejects K1 on every lookup path.
	_, err = replicaB.GetKey(ctx, k1.ID)
	assert.Error(t, err)
	_, err = replicaB.GetKeyByValue(ctx, k1.Key)
	assert.Error(t, err)
	_, err = replicaB.ValidateKey(ctx, k1.Key, "gpt-6.2-sol")
	assert.Error(t, err)

	// Updating usage on K2 still NEVER restores deleted K1.
	require.NoError(t, replicaB.UpdateUsage(ctx, k2.Key, 40, 0.04))
	_, err = replicaB.GetKey(ctx, k1.ID)
	assert.Error(t, err)
	_, err = replicaB.GetKeyByValue(ctx, k1.Key)
	assert.Error(t, err)

	// ListKeys on Replica B returns ONLY K2.
	listed, err := replicaB.ListKeys(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, k2.ID, listed[0].ID)
	assert.Equal(t, int64(250), listed[0].UsageStats.TotalTokens)
}

func TestValkeyKeyManager_RotateResetAndBudgetRolloverAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	sharedStore, stop := state.NewMemoryManager(8 * 1024 * 1024)
	defer stop()

	replicaA, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithKeyTTL(time.Hour))
	require.NoError(t, err)
	replicaB, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithKeyTTL(time.Hour))
	require.NoError(t, err)

	budget := 1.0
	vk, err := replicaA.CreateKey(ctx, &KeyRequest{
		Name:           "rotating-tenant",
		Models:         []string{"claude-sonnet-5-5"},
		Budget:         &budget,
		BudgetDuration: time.Hour,
	})
	require.NoError(t, err)
	oldSecret := vk.Key

	// Rotate on Replica A with zero grace; Replica B must reject old secret and accept new secret immediately.
	rotated, err := replicaA.RotateKey(ctx, vk.ID, 0)
	require.NoError(t, err)
	assert.NotEqual(t, oldSecret, rotated.Key)

	_, err = replicaB.GetKeyByValue(ctx, oldSecret)
	assert.Error(t, err)
	gotNew, err := replicaB.GetKeyByValue(ctx, rotated.Key)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, gotNew.ID)

	// BlockKey on Replica A immediately blocks Replica B; UnblockKey restores access.
	require.NoError(t, replicaA.BlockKey(ctx, vk.ID, "rate abuse"))
	_, err = replicaB.ValidateKey(ctx, rotated.Key, "claude-sonnet-5-5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "rate abuse")
	require.NoError(t, replicaA.UnblockKey(ctx, vk.ID))

	// Rotate with grace period keeps previous secret valid across replicas during grace window.
	rotatedGrace, err := replicaA.RotateKey(ctx, vk.ID, 5*time.Minute)
	require.NoError(t, err)
	_, err = replicaB.ValidateKey(ctx, rotated.Key, "claude-sonnet-5-5")
	require.NoError(t, err)
	_, err = replicaB.ValidateKey(ctx, rotatedGrace.Key, "claude-sonnet-5-5")
	require.NoError(t, err)
	rotated = rotatedGrace

	// Exhaust budget on Replica B.
	require.NoError(t, replicaB.UpdateUsage(ctx, rotated.Key, 1000, 1.25))
	_, err = replicaA.ValidateKey(ctx, rotated.Key, "claude-sonnet-5-5")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "budget limit exceeded")

	// Move BudgetResetAt to past via UpdateKey and verify automatic rollover on Replica B.
	past := time.Now().Add(-5 * time.Minute)
	_, err = replicaA.UpdateKey(ctx, vk.ID, map[string]interface{}{"budget_reset_at": &past})
	require.NoError(t, err)

	rolled, err := replicaB.ValidateKey(ctx, rotated.Key, "claude-sonnet-5-5")
	require.NoError(t, err)
	assert.Equal(t, int64(0), rolled.UsageStats.TotalTokens)
	assert.Equal(t, int64(0), rolled.UsageStats.TotalRequests)
	assert.Equal(t, 0.0, rolled.UsageStats.TotalCost)

	// Explicit ResetBudget on Replica A clears spend visible on Replica B.
	require.NoError(t, replicaB.UpdateUsage(ctx, rotated.Key, 200, 0.5))
	require.NoError(t, replicaA.ResetBudget(ctx, vk.ID))

	gotAfterReset, err := replicaB.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(0), gotAfterReset.UsageStats.TotalTokens)
	assert.Equal(t, 0.0, gotAfterReset.UsageStats.TotalCost)
}

func TestQuotaReservation_ConcurrentAdmissionAndSettlement(t *testing.T) {
	managers := []struct {
		name  string
		build func(t *testing.T) (Manager, QuotaReserver)
	}{
		{
			name: "MemoryManager",
			build: func(t *testing.T) (Manager, QuotaReserver) {
				m := NewMemoryManager()
				return m, m
			},
		},
		{
			name: "ValkeyKeyManager",
			build: func(t *testing.T) (Manager, QuotaReserver) {
				st, stop := state.NewMemoryManager(8 * 1024 * 1024)
				t.Cleanup(stop)
				m, err := NewValkeyKeyManager(st, slog.Default())
				require.NoError(t, err)
				return m, m
			},
		},
	}

	for _, impl := range managers {
		t.Run(impl.name+"/MaxRequests=1 allows only 1 of 10 concurrent goroutines", func(t *testing.T) {
			ctx := context.Background()
			mgr, reserver := impl.build(t)

			maxReq := int64(1)
			vk, err := mgr.CreateKey(ctx, &KeyRequest{
				Name:        "one-shot-req",
				Models:      []string{"gpt-6.2-sol"},
				MaxRequests: &maxReq,
			})
			require.NoError(t, err)

			const contenders = 10
			var (
				allowedCount atomic.Int64
				rejected     atomic.Int64
				mu           sync.Mutex
				winner       QuotaReservation
				wg           sync.WaitGroup
			)
			start := make(chan struct{})
			for i := 0; i < contenders; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, res, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
					if err == nil {
						allowedCount.Add(1)
						mu.Lock()
						winner = res
						mu.Unlock()
					} else {
						rejected.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			assert.Equal(t, int64(1), allowedCount.Load())
			assert.Equal(t, int64(contenders-1), rejected.Load())

			// Releasing the reservation (e.g. dispatch error) frees the slot again.
			reserver.ReleaseReservation(ctx, winner)

			_, res2, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
			require.NoError(t, err)
			require.NoError(t, reserver.SettleUsage(ctx, res2, 42, 0.0042))
			// Duplicate settle must be an idempotent no-op.
			require.NoError(t, reserver.SettleUsage(ctx, res2, 42, 0.0042))

			// After settlement, completed requests == 1 so subsequent attempts fail.
			_, _, err = reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "request limit exceeded")

			finalKey, err := mgr.GetKey(ctx, vk.ID)
			require.NoError(t, err)
			assert.Equal(t, int64(1), finalKey.UsageStats.TotalRequests)
			assert.Equal(t, int64(42), finalKey.UsageStats.TotalTokens)
			assert.InDelta(t, 0.0042, finalKey.UsageStats.TotalCost, 1e-9)
		})

		t.Run(impl.name+"/MaxBudget=0.01 allows only 1 of 10 concurrent goroutines", func(t *testing.T) {
			ctx := context.Background()
			mgr, reserver := impl.build(t)

			budget := 0.01
			vk, err := mgr.CreateKey(ctx, &KeyRequest{
				Name:   "penny-budget",
				Models: []string{"gpt-6.2-sol"},
				Budget: &budget,
			})
			require.NoError(t, err)

			const contenders = 10
			var (
				allowedCount atomic.Int64
				rejected     atomic.Int64
				mu           sync.Mutex
				winner       QuotaReservation
				wg           sync.WaitGroup
			)
			start := make(chan struct{})
			for i := 0; i < contenders; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, res, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 100, 0.01)
					if err == nil {
						allowedCount.Add(1)
						mu.Lock()
						winner = res
						mu.Unlock()
					} else {
						rejected.Add(1)
					}
				}()
			}
			close(start)
			wg.Wait()

			assert.Equal(t, int64(1), allowedCount.Load())
			assert.Equal(t, int64(contenders-1), rejected.Load())

			// Settle at lower actual cost ($0.004) frees remaining $0.006 budget.
			require.NoError(t, reserver.SettleUsage(ctx, winner, 40, 0.004))

			// $0.007 exceeds remaining $0.006 -> rejected.
			_, _, err = reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 50, 0.007)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "budget limit exceeded")

			// $0.005 fits remaining $0.006 -> allowed.
			_, res2, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 50, 0.005)
			require.NoError(t, err)
			require.NoError(t, reserver.SettleUsage(ctx, res2, 50, 0.005))

			finalKey, err := mgr.GetKey(ctx, vk.ID)
			require.NoError(t, err)
			assert.InDelta(t, 0.009, finalKey.UsageStats.TotalCost, 1e-9)
		})

		t.Run(impl.name+"/MaxTokens enforces reserved tokens atomically", func(t *testing.T) {
			ctx := context.Background()
			mgr, reserver := impl.build(t)

			maxTok := int64(100)
			vk, err := mgr.CreateKey(ctx, &KeyRequest{
				Name:      "token-budget",
				Models:    []string{"gpt-6.2-sol"},
				MaxTokens: &maxTok,
			})
			require.NoError(t, err)

			_, res1, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 70, 0)
			require.NoError(t, err)
			_, _, err = reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 40, 0)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "token limit exceeded")

			reserver.ReleaseReservation(ctx, res1)
			_, res2, err := reserver.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 40, 0)
			require.NoError(t, err)
			require.NoError(t, reserver.SettleUsage(ctx, res2, 40, 0))
		})
	}
}

func TestValkeyKeyManager_CrossReplicaReservationVisibilityAndFailClosed(t *testing.T) {
	_, err := NewValkeyKeyManager(nil, slog.Default())
	require.Error(t, err)

	ctx := context.Background()
	sharedStore, stop := state.NewMemoryManager(8 * 1024 * 1024)
	defer stop()

	replicaA, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithReservationLease(50*time.Millisecond))
	require.NoError(t, err)
	replicaB, err := NewValkeyKeyManager(sharedStore, slog.Default(), WithReservationLease(50*time.Millisecond))
	require.NoError(t, err)

	_, err = replicaA.CreateKey(ctx, nil)
	require.Error(t, err)

	maxReq := int64(1)
	vk, err := replicaA.CreateKey(ctx, &KeyRequest{
		Name:        "ha-quota",
		MaxRequests: &maxReq,
	})
	require.NoError(t, err)

	// Replica A reserves the sole request slot.
	_, resA, err := replicaA.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
	require.NoError(t, err)

	// Replica B sees the shared reservation and rejects immediately.
	_, _, err = replicaB.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "request limit exceeded")

	// After Replica A releases, Replica B can reserve immediately.
	replicaA.ReleaseReservation(ctx, resA)
	_, resB, err := replicaB.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
	require.NoError(t, err)

	// Wait past reservation lease expiry to verify stale leases auto-prune without deadlocking quota.
	time.Sleep(70 * time.Millisecond)
	_, resC, err := replicaA.ReserveUsage(ctx, vk.Key, "gpt-6.2-sol", 10, 0.001)
	require.NoError(t, err)
	replicaA.ReleaseReservation(ctx, resC)

	// Original holder can still settle via localReservations tracking.
	require.NoError(t, replicaB.SettleUsage(ctx, resB, 25, 0.002))
	got, err := replicaA.GetKey(ctx, vk.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(25), got.UsageStats.TotalTokens)
	assert.Equal(t, int64(1), got.UsageStats.TotalRequests)
}
