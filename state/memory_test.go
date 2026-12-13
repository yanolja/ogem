package state

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/stretchr/testify/assert"
)

func TestMemoryManager(t *testing.T) {
	t.Run("New memory manager", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		assert.NotNil(t, manager)
		assert.NotNil(t, manager.state)
		assert.NotNil(t, manager.cache)
		assert.NotNil(t, manager.cacheHeap)
		assert.Equal(t, int64(1024), manager.cacheMaxBytes)
		assert.Equal(t, int64(0), manager.cacheUsage)
	})

	t.Run("Allow and Disable", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		interval := 100 * time.Millisecond

		// Initial request should be allowed
		allowed, wait, err := manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)

		// Request within interval should not be allowed
		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.False(t, allowed)
		assert.True(t, wait > 0)

		// Advance clock by interval
		mockClock.Add(interval)

		// Request after interval should be allowed
		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)

		// Disable the model
		disableDuration := 200 * time.Millisecond
		err = manager.Disable(ctx, "openai", "us-east-1", "gpt-6.2-sol", disableDuration)
		assert.NoError(t, err)

		// Request while disabled should not be allowed
		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.False(t, allowed)
		assert.True(t, wait > 0)

		// Advance clock by disable duration
		mockClock.Add(disableDuration)

		// Request after disable period should be allowed
		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)
	})

	t.Run("Cache operations", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		key := "test-key"
		value := []byte("test-value")
		duration := 100 * time.Millisecond

		// Save to cache
		err := manager.SaveCache(ctx, key, value, duration)
		assert.NoError(t, err)

		// Load from cache
		loadedValue, err := manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Equal(t, value, loadedValue)

		// Advance clock past expiration
		mockClock.Add(duration)

		// Load expired cache must return nil, nil and cleanly evict once
		loadedValue, err = manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Nil(t, loadedValue)
		assert.Empty(t, manager.cache)
		assert.Equal(t, int64(0), manager.cacheUsage)

		// Load non-existent key
		loadedValue, err = manager.LoadCache(ctx, "non-existent")
		assert.NoError(t, err)
		assert.Nil(t, loadedValue)
	})

	t.Run("Cache eviction", func(t *testing.T) {
		mockClock := clock.NewMock()
		maxBytes := int64(256)
		manager, cleanup := newMemoryManagerWithClock(maxBytes, mockClock)
		defer cleanup()

		ctx := context.Background()
		duration := 1 * time.Hour

		// Fill cache beyond capacity
		for i := 0; i < 10; i++ {
			key := fmt.Sprintf("key-%d", i)
			value := []byte(fmt.Sprintf("value-%d", i))
			err := manager.SaveCache(ctx, key, value, duration)
			assert.NoError(t, err)
			assert.True(t, manager.cacheUsage <= maxBytes)
		}

		// Verify least frequently used entries were evicted
		totalEntries := len(manager.cache)
		assert.True(t, totalEntries < 10)
		assert.True(t, manager.cacheUsage <= maxBytes)
	})

	t.Run("Cache cleanup", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		shortDuration := 100 * time.Millisecond

		// Add entries with short expiration
		for i := 0; i < 5; i++ {
			key := fmt.Sprintf("key-%d", i)
			value := []byte(fmt.Sprintf("value-%d", i))
			err := manager.SaveCache(ctx, key, value, shortDuration)
			assert.NoError(t, err)
		}

		// Initial count
		initialCount := len(manager.cache)
		assert.Equal(t, 5, initialCount)

		// Advance clock past expiration
		mockClock.Add(shortDuration)

		// Force cleanup
		manager.cleanup()

		// Verify expired entries were removed
		assert.Equal(t, 0, len(manager.cache))
		assert.Equal(t, int64(0), manager.cacheUsage)
	})

	t.Run("Cache read count updates", func(t *testing.T) {
		mockClock := clock.NewMock()
		mockClock.Set(time.Unix(0, 0))
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		key := "test-key"
		value := []byte("test-value")
		duration := time.Hour

		// Save to cache
		err := manager.SaveCache(ctx, key, value, duration)
		assert.NoError(t, err)

		// Initial read count should be 1
		entry := manager.cache[key]
		assert.Equal(t, int64(1), entry.readCount)

		loadedValue, err := manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Equal(t, value, loadedValue)

		mockClock.Add(time.Millisecond)

		loadedValue, err = manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Equal(t, value, loadedValue)

		mockClock.Add(time.Millisecond)

		loadedValue, err = manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Equal(t, value, loadedValue)

		// Initial read count is 1 and plus 3 more reads.
		assert.Equal(t, int64(4), entry.readCount)
		assert.Equal(t, int64(2000000), entry.lastReadAt)
	})

	t.Run("Precise waiting durations", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		interval := 100 * time.Millisecond

		// Initial request
		allowed, _, err := manager.Allow(ctx, "google", "us-central1", "gemini-3.8-flash", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)

		// Request exactly 50ms after
		mockClock.Add(50 * time.Millisecond)
		allowed, wait, err := manager.Allow(ctx, "google", "us-central1", "gemini-3.8-flash", interval)
		assert.NoError(t, err)
		assert.False(t, allowed)
		assert.Equal(t, 50*time.Millisecond, wait)

		// Request exactly at interval boundary
		mockClock.Add(50 * time.Millisecond)
		allowed, wait, err = manager.Allow(ctx, "google", "us-central1", "gemini-3.8-flash", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)
	})

	t.Run("Cleanup timer behavior", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()

		// Add some entries that will expire at different times
		for i := 0; i < 5; i++ {
			// State entries
			err := manager.Disable(ctx, "provider", "region", fmt.Sprintf("model-%d", i), time.Duration(i+1)*time.Minute)
			assert.NoError(t, err)

			// Cache entries
			err = manager.SaveCache(ctx, fmt.Sprintf("key-%d", i), []byte("value"), time.Duration(i+1)*time.Minute)
			assert.NoError(t, err)
		}

		// Verify initial counts
		assert.Equal(t, 5, len(manager.state))
		assert.Equal(t, 5, len(manager.cache))

		// Advance clock just past first minute
		mockClock.Add(61 * time.Second)
		manager.cleanup()

		// Verify first entries expired
		assert.Equal(t, 4, len(manager.state))
		assert.Equal(t, 4, len(manager.cache))

		// Advance clock past all expiration times
		mockClock.Add(5 * time.Minute)
		manager.cleanup()

		// Verify all entries expired
		assert.Equal(t, 0, len(manager.state))
		assert.Equal(t, 0, len(manager.cache))
	})

	t.Run("Cache overwrite behavior", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		ctx := context.Background()
		key := "test-key"
		value1 := []byte("value1")
		value2 := []byte("value2")

		// Save initial value
		err := manager.SaveCache(ctx, key, value1, time.Hour)
		assert.NoError(t, err)
		initialUsage := manager.cacheUsage

		// Override with new value
		err = manager.SaveCache(ctx, key, value2, time.Hour)
		assert.NoError(t, err)

		// Verify new value is present
		loaded, err := manager.LoadCache(ctx, key)
		assert.NoError(t, err)
		assert.Equal(t, value2, loaded)

		// Verify cache size is correct after overwrite
		expectedSize := cacheEntryOverhead + int64(len(key)+len(value2))
		assert.Equal(t, expectedSize, manager.cacheUsage)
		assert.Less(t, manager.cacheUsage, initialUsage+expectedSize)
	})

	t.Run("Cache eviction order", func(t *testing.T) {
		mockClock := clock.NewMock()
		// Enough to hold 3 entries (4 bytes key + 5 bytes value + overhead) but
		// not enough to hold 4 entries.
		maxBytes := int64((cacheEntryOverhead+4+5)*4 - 1)
		manager, cleanup := newMemoryManagerWithClock(maxBytes, mockClock)
		defer cleanup()

		ctx := context.Background()

		// Add entries and access them different numbers of times
		keys := []string{"key1", "key2", "key3"}
		accessCounts := map[string]int{
			"key1": 1,  // Least frequently accessed
			"key2": 5,  // More frequently accessed
			"key3": 10, // Most frequently accessed
		}

		// Save all entries
		for _, key := range keys {
			err := manager.SaveCache(ctx, key, []byte("value"), time.Hour)
			assert.NoError(t, err)

			// Access each entry according to its count
			for i := 0; i < accessCounts[key]; i++ {
				_, err := manager.LoadCache(ctx, key)
				assert.NoError(t, err)
				mockClock.Add(time.Millisecond) // Space out accesses
			}
		}

		// Add a large entry to force eviction
		err := manager.SaveCache(ctx, "key4", []byte("value"), time.Hour)
		assert.NoError(t, err)

		// Verify least frequently accessed entries were evicted first
		_, err = manager.LoadCache(ctx, "key1")
		assert.NoError(t, err)
		assert.Nil(t, manager.cache["key1"]) // Should be evicted

		_, err = manager.LoadCache(ctx, "key3")
		assert.NoError(t, err)
		assert.NotNil(t, manager.cache["key3"]) // Should still exist
	})

	t.Run("Edge cases", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(5*1024*1024, mockClock)
		defer cleanup()

		ctx := context.Background()

		t.Run("Zero duration", func(t *testing.T) {
			err := manager.SaveCache(ctx, "key", []byte("value"), 0)
			assert.NoError(t, err)

			// Should be immediately expired
			mockClock.Add(1 * time.Nanosecond)
			manager.cleanup()
			assert.Empty(t, manager.cache)
		})

		t.Run("Negative duration", func(t *testing.T) {
			err := manager.SaveCache(ctx, "key", []byte("value"), -time.Hour)
			assert.NoError(t, err)

			// Should be immediately expired
			mockClock.Add(1 * time.Nanosecond)
			manager.cleanup()
			assert.Empty(t, manager.cache)
		})

		t.Run("Empty key", func(t *testing.T) {
			err := manager.SaveCache(ctx, "", []byte("value"), time.Hour)
			assert.NoError(t, err)

			loaded, err := manager.LoadCache(ctx, "")
			assert.NoError(t, err)
			assert.NotNil(t, loaded)
		})

		t.Run("Nil value", func(t *testing.T) {
			err := manager.SaveCache(ctx, "key", nil, time.Hour)
			assert.NoError(t, err)

			loaded, err := manager.LoadCache(ctx, "key")
			assert.NoError(t, err)
			assert.Empty(t, loaded)
		})

		t.Run("Very large value", func(t *testing.T) {
			largeValue := bytes.Repeat([]byte("x"), 1024*1024) // 1MB
			err := manager.SaveCache(ctx, "key", largeValue, time.Hour)
			assert.NoError(t, err)

			loaded, err := manager.LoadCache(ctx, "key")
			assert.NoError(t, err)
			assert.Equal(t, largeValue, loaded)
		})
		t.Run("Idempotent stop and Close", func(t *testing.T) {
			mgr, stop := NewMemoryManager(1024)
			assert.NotPanics(t, func() {
				stop()
				stop()
				assert.NoError(t, mgr.Close())
				assert.NoError(t, mgr.Close())
			})
		})
	})

	t.Run("CanAllow non-mutating readiness inspection", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(1024, mockClock)
		defer cleanup()

		// Confirm optional RateLimitPeeker interface satisfaction.
		var peeker RateLimitPeeker = manager
		ctx := context.Background()
		interval := 100 * time.Millisecond

		// Repeated CanAllow calls must NEVER consume quota or mutate state.
		for i := 0; i < 50; i++ {
			ok, err := peeker.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
			assert.NoError(t, err)
			assert.True(t, ok)
		}
		assert.Empty(t, manager.state, "CanAllow must not insert state entries")

		// Actual Allow still succeeds immediately because CanAllow did not burn quota.
		allowed, wait, err := manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)

		// During the interval, CanAllow reports false without altering expiry.
		for i := 0; i < 10; i++ {
			ok, err := peeker.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
			assert.NoError(t, err)
			assert.False(t, ok)
		}

		// Advancing to interval boundary makes CanAllow report true repeatedly without burning quota.
		mockClock.Add(interval)
		for i := 0; i < 10; i++ {
			ok, err := peeker.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
			assert.NoError(t, err)
			assert.True(t, ok)
		}
		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)

		// Disable blocks CanAllow until the disable duration elapses.
		assert.NoError(t, manager.Disable(ctx, "openai", "us-east-1", "gpt-6.2-sol", 500*time.Millisecond))
		ok, err := peeker.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.False(t, ok)

		mockClock.Add(500 * time.Millisecond)
		ok, err = peeker.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, ok)

		// Canceled context fails closed.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		ok, err = peeker.CanAllow(canceledCtx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.ErrorIs(t, err, context.Canceled)
		assert.False(t, ok)

		// Nil receiver is safe.
		var nilMgr *MemoryManager
		ok, err = nilMgr.CanAllow(ctx, "openai", "us-east-1", "gpt-6.2-sol", interval)
		assert.NoError(t, err)
		assert.True(t, ok)

		// Concurrent CanAllow + Allow + Disable must be race-free.
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				model := fmt.Sprintf("model-%d", id%2)
				for i := 0; i < 100; i++ {
					_, err := peeker.CanAllow(ctx, "openai", "us-east-1", model, interval)
					assert.NoError(t, err)
					if i%10 == 0 {
						_, _, err = manager.Allow(ctx, "openai", "us-east-1", model, interval)
						assert.NoError(t, err)
					}
					if i%25 == 0 {
						assert.NoError(t, manager.Disable(ctx, "openai", "us-east-1", model, 10*time.Millisecond))
					}
				}
			}(g)
		}
		wg.Wait()
	})

	t.Run("DeleteCache and Enable immediate unblock", func(t *testing.T) {
		mockClock := clock.NewMock()
		manager, cleanup := newMemoryManagerWithClock(2048, mockClock)
		defer cleanup()

		var deleter CacheDeleter = manager
		var enabler EndpointEnabler = manager
		ctx := context.Background()

		// SaveCache + DeleteCache removes entry and reclaims cacheUsage.
		assert.NoError(t, manager.SaveCache(ctx, "k-del", []byte("payload"), time.Hour))
		val, err := manager.LoadCache(ctx, "k-del")
		assert.NoError(t, err)
		assert.Equal(t, []byte("payload"), val)
		assert.Greater(t, manager.cacheUsage, int64(0))

		assert.NoError(t, deleter.DeleteCache(ctx, "k-del"))
		val, err = manager.LoadCache(ctx, "k-del")
		assert.NoError(t, err)
		assert.Nil(t, val)
		assert.Equal(t, int64(0), manager.cacheUsage)

		// Deleting missing key is an idempotent no-op.
		assert.NoError(t, deleter.DeleteCache(ctx, "missing"))

		// Disable + Enable immediately unblocks Allow and CanAllow.
		assert.NoError(t, manager.Disable(ctx, "openai", "us-east-1", "gpt-5.4", 10*time.Minute))
		allowed, wait, err := manager.Allow(ctx, "openai", "us-east-1", "gpt-5.4", 100*time.Millisecond)
		assert.NoError(t, err)
		assert.False(t, allowed)
		assert.True(t, wait > 0)

		assert.NoError(t, enabler.Enable(ctx, "openai", "us-east-1", "gpt-5.4"))
		canAllow, err := manager.CanAllow(ctx, "openai", "us-east-1", "gpt-5.4", 100*time.Millisecond)
		assert.NoError(t, err)
		assert.True(t, canAllow)

		allowed, wait, err = manager.Allow(ctx, "openai", "us-east-1", "gpt-5.4", 100*time.Millisecond)
		assert.NoError(t, err)
		assert.True(t, allowed)
		assert.Equal(t, time.Duration(0), wait)

		// Canceled contexts fail closed.
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		assert.ErrorIs(t, deleter.DeleteCache(canceledCtx, "k"), context.Canceled)
		assert.ErrorIs(t, enabler.Enable(canceledCtx, "p", "r", "m"), context.Canceled)
	})

	t.Run("Concurrent LoadCache RLock fast-path with SaveCache and DeleteCache", func(t *testing.T) {
		manager, cleanup := NewMemoryManager(4096)
		defer cleanup()

		ctx := context.Background()
		for i := 0; i < 8; i++ {
			assert.NoError(t, manager.SaveCache(ctx, fmt.Sprintf("hot-%d", i), []byte("value"), time.Minute))
		}

		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					key := fmt.Sprintf("hot-%d", (id+i)%12)
					_, err := manager.LoadCache(ctx, key)
					assert.NoError(t, err)
					if i%15 == 0 {
						ttl := time.Minute
						if i%30 == 0 {
							ttl = time.Nanosecond
						}
						assert.NoError(t, manager.SaveCache(ctx, key, []byte("updated"), ttl))
					}
					if i%25 == 0 {
						assert.NoError(t, manager.DeleteCache(ctx, key))
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

func BenchmarkMemoryManager_Allow(b *testing.B) {
	manager, cleanup := NewMemoryManager(1024 * 1024)
	defer cleanup()

	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := manager.Allow(ctx, "vertex", "us-central1", "gemini-3.8-flash", time.Nanosecond); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMemoryManager_Allow_Parallel(b *testing.B) {
	manager, cleanup := NewMemoryManager(1024 * 1024)
	defer cleanup()

	ctx := context.Background()
	regions := []string{"us-central1", "us-east5", "asia-northeast3", "europe-west4", "global"}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		idx := 0
		for pb.Next() {
			reg := regions[idx%len(regions)]
			idx++
			if _, _, err := manager.Allow(ctx, "vertex", reg, "gemini-3.8-flash", time.Nanosecond); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkMemoryManager_CanAllow_Parallel(b *testing.B) {
	manager, cleanup := NewMemoryManager(1024 * 1024)
	defer cleanup()

	ctx := context.Background()
	if _, _, err := manager.Allow(ctx, "vertex", "us-central1", "gemini-3.8-flash", time.Nanosecond); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := manager.CanAllow(ctx, "vertex", "us-central1", "gemini-3.8-flash", time.Nanosecond); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
