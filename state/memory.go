package state

import (
	"context"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/benbjohnson/clock"
	"github.com/yanolja/ogem/utils/heap"
)

// New field costs: bool=1 intX=X/8 (e.g., int16=2) string=16 []byte=24 ptr=8
// key (16) + value (24) + expiry (8) + lastReadAt (8) + readCount (8) +
// Map/GC overhead (64) = 128
const (
	cacheEntryOverhead  = 128
	slotDeletedSentinel = math.MinInt64
)

type stateKey struct {
	provider string
	region   string
	model    string
}

type stateSlot struct {
	disabledUntil atomic.Int64
	_             [56]byte // pad to 64-byte cache line to avoid false sharing across endpoints
}

// If any fields are changed, update cacheEntryOverhead.
type cacheEntry struct {
	// Unique identifier for the cache entry. E.g., "openai:us-east-1:gpt-6.2-sol"
	key string

	// Byte representation of the cached value.
	value []byte

	// Expiry time in unix nanoseconds.
	expiry int64

	// Last read time in unix nanoseconds.
	lastReadAt int64

	// Number of times the cache has been read. Starts from 1.
	readCount int64
}

var (
	_ Manager         = (*MemoryManager)(nil)
	_ RateLimitPeeker = (*MemoryManager)(nil)
	_ CacheDeleter    = (*MemoryManager)(nil)
	_ EndpointEnabler = (*MemoryManager)(nil)
)

type MemoryManager struct {
	// Key (provider, region, model) -> atomic disabled_until slot (unix nanoseconds).
	// Hot-path Allow/CanAllow/Disable read stateSnap lock-free via CAS; stateMu serializes
	// only infrequent inserts, Enable deletes, and periodic cleanup sweeps.
	state     map[stateKey]*stateSlot
	stateSnap atomic.Pointer[map[stateKey]*stateSlot]
	stateMu   sync.Mutex

	// Any string key -> cache entry
	cache map[string]*cacheEntry

	// Priority queue for cache entries, ordered by a combination of read count
	// and last read time
	cacheHeap      *heap.MinHeap[*cacheEntry]
	cacheHeapDirty atomic.Bool
	cacheMu        sync.RWMutex

	// Maximum size of the total cache in bytes. If exceeding, the least
	// frequently used and oldest cache will be removed.
	cacheMaxBytes int64

	// Current size of the cache in bytes
	cacheUsage int64

	// Clock interface for time-related operations. Must use this to avoid
	// flakiness in tests.
	clock clock.Clock

	stopOnce sync.Once
	stopChan chan struct{}
}

func NewMemoryManager(cacheMaxBytes int64) (*MemoryManager, func()) {
	return newMemoryManagerWithClock(cacheMaxBytes, clock.New())
}

func newMemoryManagerWithClock(
	cacheMaxBytes int64,
	clk clock.Clock,
) (*MemoryManager, func()) {
	m := &MemoryManager{
		state:         make(map[stateKey]*stateSlot),
		cache:         make(map[string]*cacheEntry),
		cacheMaxBytes: cacheMaxBytes,
		cacheUsage:    0,
		clock:         clk,
		stopChan:      make(chan struct{}),
	}

	// Less frequently used entries, and older entries are at the top.
	m.cacheHeap = newCacheHeap()

	stop := m.startCleanup(5 * time.Minute)
	return m, stop
}

func newCacheHeap() *heap.MinHeap[*cacheEntry] {
	return heap.NewMinHeap(func(a *cacheEntry, b *cacheEntry) bool {
		aCount := atomic.LoadInt64(&a.readCount)
		bCount := atomic.LoadInt64(&b.readCount)
		if aCount != bCount {
			return aCount < bCount
		}
		aRead := atomic.LoadInt64(&a.lastReadAt)
		bRead := atomic.LoadInt64(&b.lastReadAt)
		if aRead != bRead {
			return aRead < bRead
		}
		return a.key < b.key
	})
}

func (m *MemoryManager) rebuildCacheHeapLocked() {
	h := newCacheHeap()
	for _, entry := range m.cache {
		h.Push(entry)
	}
	m.cacheHeap = h
}

func (m *MemoryManager) publishStateSnapLocked() {
	snap := make(map[stateKey]*stateSlot, len(m.state))
	for k, v := range m.state {
		snap[k] = v
	}
	m.stateSnap.Store(&snap)
}

func (m *MemoryManager) Allow(
	ctx context.Context, provider string, region string, model string,
	// Interval between model uses.
	interval time.Duration,
) (bool, time.Duration, error) {
	key := stateKey{provider: provider, region: region, model: model}
	now := m.clock.Now().UnixNano()
	// Unthrottled fast path (interval <= 0): check Disable() cooldowns only, zero CAS writes or slot inserts.
	if interval <= 0 {
		if snap := m.stateSnap.Load(); snap != nil {
			if slot, exists := (*snap)[key]; exists {
				if cur := slot.disabledUntil.Load(); cur != slotDeletedSentinel && cur > now {
					return false, time.Duration(cur - now), nil
				}
			}
		}
		return true, 0, nil
	}

	nextUntil := now + interval.Nanoseconds()
	if nextUntil == slotDeletedSentinel {
		nextUntil++
	}

	// Lock-free fast path for already-registered endpoints (zero allocs, zero mutex contention).
	if snap := m.stateSnap.Load(); snap != nil {
		if slot, exists := (*snap)[key]; exists {
			for {
				cur := slot.disabledUntil.Load()
				if cur == slotDeletedSentinel {
					break
				}
				if cur > now {
					return false, time.Duration(cur - now), nil
				}
				if slot.disabledUntil.CompareAndSwap(cur, nextUntil) {
					return true, 0, nil
				}
			}
		}
	}

	// Cold path: register new endpoint slot under stateMu.
	m.stateMu.Lock()
	if slot, exists := m.state[key]; exists {
		for {
			cur := slot.disabledUntil.Load()
			if cur > now {
				m.stateMu.Unlock()
				return false, time.Duration(cur - now), nil
			}
			if slot.disabledUntil.CompareAndSwap(cur, nextUntil) {
				m.stateMu.Unlock()
				return true, 0, nil
			}
		}
	}
	slot := &stateSlot{}
	slot.disabledUntil.Store(nextUntil)
	m.state[key] = slot
	m.publishStateSnapLocked()
	m.stateMu.Unlock()
	return true, 0, nil
}

// CanAllow reports whether the model in the provider/region is currently
// eligible to be allowed without mutating rate-limit state or consuming quota.
func (m *MemoryManager) CanAllow(
	ctx context.Context, provider string, region string, model string,
	interval time.Duration,
) (bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	if m == nil {
		return true, nil
	}

	key := stateKey{provider: provider, region: region, model: model}
	now := m.clock.Now().UnixNano()

	if snap := m.stateSnap.Load(); snap != nil {
		if slot, exists := (*snap)[key]; exists {
			cur := slot.disabledUntil.Load()
			if cur != slotDeletedSentinel && cur > now {
				return false, nil
			}
		}
	}
	return true, nil
}

func (m *MemoryManager) Disable(
	ctx context.Context, provider string, region string, model string,
	duration time.Duration,
) error {
	key := stateKey{provider: provider, region: region, model: model}
	disabledUntil := m.clock.Now().Add(duration).UnixNano()
	if disabledUntil == slotDeletedSentinel {
		disabledUntil++
	}

	if snap := m.stateSnap.Load(); snap != nil {
		if slot, exists := (*snap)[key]; exists {
			for {
				cur := slot.disabledUntil.Load()
				if cur == slotDeletedSentinel {
					break
				}
				if slot.disabledUntil.CompareAndSwap(cur, disabledUntil) {
					return nil
				}
			}
		}
	}

	m.stateMu.Lock()
	if slot, exists := m.state[key]; exists {
		slot.disabledUntil.Store(disabledUntil)
		m.stateMu.Unlock()
		return nil
	}
	slot := &stateSlot{}
	slot.disabledUntil.Store(disabledUntil)
	m.state[key] = slot
	m.publishStateSnapLocked()
	m.stateMu.Unlock()
	return nil
}

// Enable clears any disabled/cooldown state for provider/region/model immediately.
func (m *MemoryManager) Enable(
	ctx context.Context, provider string, region string, model string,
) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if m == nil {
		return nil
	}
	key := stateKey{provider: provider, region: region, model: model}
	m.stateMu.Lock()
	if slot, exists := m.state[key]; exists {
		slot.disabledUntil.Store(slotDeletedSentinel)
		delete(m.state, key)
		m.publishStateSnapLocked()
	}
	m.stateMu.Unlock()
	return nil
}

func (m *MemoryManager) SaveCache(
	ctx context.Context, key string, value []byte, duration time.Duration,
) error {
	m.cacheMu.Lock()
	defer m.cacheMu.Unlock()

	sizeToAdd := cacheSize(key, value)
	exceeding := m.cacheUsage + sizeToAdd - m.cacheMaxBytes
	if exceeding > 0 {
		if err := m.evictCache(exceeding); err != nil {
			return fmt.Errorf("failed to evict cache: %w", err)
		}
	}

	now := m.clock.Now().UnixNano()
	entry := &cacheEntry{
		key:        key,
		value:      value,
		expiry:     now + duration.Nanoseconds(),
		lastReadAt: now,
		readCount:  1,
	}

	if existing, exists := m.cache[key]; exists {
		m.cacheHeap.Remove(existing)
		m.cacheUsage -= cacheSize(existing.key, existing.value)
	}

	m.cache[key] = entry
	m.cacheHeap.Push(entry)
	m.cacheUsage += sizeToAdd
	return nil
}

func (m *MemoryManager) LoadCache(
	ctx context.Context, key string) ([]byte, error) {
	m.cacheMu.RLock()
	entry, exists := m.cache[key]
	if !exists {
		m.cacheMu.RUnlock()
		return nil, nil
	}

	now := m.clock.Now().UnixNano()
	if entry.expiry > now {
		atomic.AddInt64(&entry.readCount, 1)
		atomic.StoreInt64(&entry.lastReadAt, now)
		if !m.cacheHeapDirty.Load() {
			m.cacheHeapDirty.Store(true)
		}
		val := entry.value
		m.cacheMu.RUnlock()
		return val, nil
	}
	m.cacheMu.RUnlock()

	// Entry expired: upgrade to exclusive lock and re-verify before deleting.
	m.cacheMu.Lock()
	if current, ok := m.cache[key]; ok && current == entry && current.expiry <= now {
		m.deleteCache(current)
	}
	m.cacheMu.Unlock()
	return nil, nil
}

// DeleteCache removes a single cached entry by key if present.
func (m *MemoryManager) DeleteCache(ctx context.Context, key string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if m == nil {
		return nil
	}
	m.cacheMu.Lock()
	if entry, exists := m.cache[key]; exists {
		m.deleteCache(entry)
	}
	m.cacheMu.Unlock()
	return nil
}

func (m *MemoryManager) deleteCache(entry *cacheEntry) {
	delete(m.cache, entry.key)
	m.cacheHeap.Remove(entry)
	m.cacheUsage -= cacheSize(entry.key, entry.value)
}

func (m *MemoryManager) evictCache(sizeInBytes int64) error {
	if m.cacheHeapDirty.Swap(false) {
		m.rebuildCacheHeapLocked()
	}
	bytesFreed := int64(0)
	for bytesFreed < sizeInBytes {
		entry, ok := m.cacheHeap.Pop()
		if !ok {
			return fmt.Errorf("failed to free enough cache space")
		}
		bytesFreed += cacheSize(entry.key, entry.value)
		delete(m.cache, entry.key)
	}
	m.cacheUsage -= bytesFreed
	return nil
}

func cacheSize(key string, value []byte) int64 {
	return cacheEntryOverhead + int64(len(key)+len(value))
}

func (m *MemoryManager) cleanup() {
	now := m.clock.Now().UnixNano()

	m.stateMu.Lock()
	changed := false
	for key, slot := range m.state {
		cur := slot.disabledUntil.Load()
		if cur <= now && slot.disabledUntil.CompareAndSwap(cur, slotDeletedSentinel) {
			delete(m.state, key)
			changed = true
		}
	}
	if changed {
		m.publishStateSnapLocked()
	}
	m.stateMu.Unlock()

	m.cacheMu.Lock()
	var expiredEntries []*cacheEntry
	for _, entry := range m.cache {
		if entry.expiry <= now {
			expiredEntries = append(expiredEntries, entry)
		}
	}
	for _, entry := range expiredEntries {
		m.deleteCache(entry)
	}
	m.cacheMu.Unlock()
}

// Close stops the background cleanup goroutine idempotently.
func (m *MemoryManager) Close() error {
	if m == nil {
		return nil
	}
	m.stopOnce.Do(func() {
		if m.stopChan != nil {
			close(m.stopChan)
		}
	})
	return nil
}

func (m *MemoryManager) startCleanup(interval time.Duration) func() {
	ticker := m.clock.Ticker(interval)
	done := m.stopChan

	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				m.cleanup()
			case <-done:
				return
			}
		}
	}()

	return func() {
		_ = m.Close()
	}
}
