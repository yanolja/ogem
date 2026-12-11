package cache

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/yanolja/ogem/openai"
)

// CachedStreamEntry holds an ordered list of SSE chunks cached for streaming replay.
type CachedStreamEntry struct {
	Key       string                                 `json:"key"`
	TenantID  string                                 `json:"tenant_id,omitempty"`
	Model     string                                 `json:"model"`
	Chunks    []*openai.ChatCompletionStreamResponse `json:"chunks"`
	CreatedAt time.Time                              `json:"created_at"`
	ExpiresAt time.Time                              `json:"expires_at"`
}

func cloneStreamChunks(chunks []*openai.ChatCompletionStreamResponse) ([]*openai.ChatCompletionStreamResponse, error) {
	if len(chunks) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(chunks)
	if err != nil {
		return nil, fmt.Errorf("failed to clone stream chunks: %w", err)
	}
	var cloned []*openai.ChatCompletionStreamResponse
	if err := json.Unmarshal(raw, &cloned); err != nil {
		return nil, fmt.Errorf("failed to decode cloned stream chunks: %w", err)
	}
	return cloned, nil
}

// SetStream caches an ordered sequence of SSE stream chunks for a chat completion
// request under a tenant-scoped canonical cache key with TTL.
func (cm *CacheManager) SetStream(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
	chunks []*openai.ChatCompletionStreamResponse,
	tenantID string,
	ttl time.Duration,
) error {
	if cm == nil {
		return nil
	}
	cfg := cm.getConfig()
	if cfg == nil || !cfg.Enabled {
		return nil
	}
	if request == nil {
		return fmt.Errorf("stream cache request is required")
	}
	if len(chunks) == 0 {
		return fmt.Errorf("stream cache chunks must not be empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cacheReq := cm.convertToCacheRequest(request)
	key := cm.generateCacheKey(cacheReq, tenantID)
	if key == "" {
		return nil
	}

	if ttl <= 0 {
		ttl = cm.calculateTTL(cacheReq, tenantID)
	}
	if cfg.MaxTTL > 0 && ttl > cfg.MaxTTL {
		ttl = cfg.MaxTTL
	}

	cloned, err := cloneStreamChunks(chunks)
	if err != nil {
		return err
	}

	now := time.Now()
	entry := &CachedStreamEntry{
		Key:       key,
		TenantID:  tenantID,
		Model:     request.Model,
		Chunks:    cloned,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	switch cm.backend {
	case BackendRedis:
		return cm.storeStreamRedis(ctx, entry, ttl)
	case BackendMultiTier:
		if err := cm.storeStreamRedis(ctx, entry, ttl); err != nil {
			return err
		}
		l1Entry := *entry
		if l1TTL := cm.l1TTL(ttl); l1TTL > 0 && l1TTL < ttl {
			l1Entry.ExpiresAt = now.Add(l1TTL)
		}
		cm.storeStreamMemory(&l1Entry)
		return nil
	default:
		cm.storeStreamMemory(entry)
		return nil
	}
}

// GetStream retrieves cached ordered SSE stream chunks for a chat completion
// request scoped strictly to tenantID. For BackendMultiTier, an L2 hit is
// automatically promoted into L1.
func (cm *CacheManager) GetStream(
	ctx context.Context,
	request *openai.ChatCompletionRequest,
	tenantID string,
) ([]*openai.ChatCompletionStreamResponse, bool, error) {
	if cm == nil {
		return nil, false, nil
	}
	cfg := cm.getConfig()
	if cfg == nil || !cfg.Enabled || request == nil {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	cacheReq := cm.convertToCacheRequest(request)
	key := cm.generateCacheKey(cacheReq, tenantID)
	if key == "" {
		return nil, false, nil
	}

	switch cm.backend {
	case BackendRedis:
		entry, found, err := cm.loadStreamRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		return entry.Chunks, true, nil
	case BackendMultiTier:
		if chunks, ok, err := cm.loadStreamMemory(tenantID, key); err != nil || ok {
			return chunks, ok, err
		}
		entry, found, err := cm.loadStreamRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		l1Entry := *entry
		if rem := time.Until(entry.ExpiresAt); rem > 0 {
			if l1TTL := cm.l1TTL(rem); l1TTL > 0 && l1TTL < rem {
				l1Entry.ExpiresAt = time.Now().Add(l1TTL)
			}
			cm.storeStreamMemory(&l1Entry)
		}
		cloned, err := cloneStreamChunks(entry.Chunks)
		if err != nil {
			return nil, false, err
		}
		return cloned, true, nil
	default:
		return cm.loadStreamMemory(tenantID, key)
	}
}

// ReplayStream emits cached SSE chunks in order onto a channel pair compatible
// with provider.AiEndpoint.GenerateChatCompletionStream. Optional chunkDelay
// inserts pacing between emitted chunks while honoring ctx cancellation.
func ReplayStream(
	ctx context.Context,
	chunks []*openai.ChatCompletionStreamResponse,
	chunkDelay time.Duration,
) (<-chan *openai.ChatCompletionStreamResponse, <-chan error) {
	if ctx == nil {
		ctx = context.Background()
	}
	respCh := make(chan *openai.ChatCompletionStreamResponse, len(chunks))
	errCh := make(chan error, 1)

	go func() {
		defer close(respCh)
		defer close(errCh)

		for i, chunk := range chunks {
			if chunk == nil {
				continue
			}
			if chunkDelay > 0 && i > 0 {
				timer := time.NewTimer(chunkDelay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}

			select {
			case respCh <- chunk:
			case <-ctx.Done():
				return
			}
		}
	}()

	return respCh, errCh
}

func (cm *CacheManager) storeStreamMemory(entry *CachedStreamEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if cm.streamCache == nil {
		cm.streamCache = make(map[string]*CachedStreamEntry)
	}
	if _, exists := cm.streamCache[entry.Key]; exists {
		cm.removeFromOrderLocked(&cm.streamOrder, entry.Key)
	} else {
		maxEntries := cm.l1MaxEntriesLocked()
		if maxEntries > 0 && int64(len(cm.streamCache)) >= maxEntries && len(cm.streamOrder) > 0 {
			oldest := cm.streamOrder[0]
			cm.streamOrder = cm.streamOrder[1:]
			delete(cm.streamCache, oldest)
		}
	}
	cm.streamCache[entry.Key] = entry
	cm.streamOrder = append(cm.streamOrder, entry.Key)
}

func (cm *CacheManager) loadStreamMemory(tenantID, key string) ([]*openai.ChatCompletionStreamResponse, bool, error) {
	cm.mutex.Lock()
	entry, exists := cm.streamCache[key]
	if !exists || entry == nil || entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		if exists && entry != nil && time.Now().After(entry.ExpiresAt) {
			delete(cm.streamCache, key)
			cm.removeFromOrderLocked(&cm.streamOrder, key)
		}
		cm.mutex.Unlock()
		return nil, false, nil
	}
	cm.removeFromOrderLocked(&cm.streamOrder, key)
	cm.streamOrder = append(cm.streamOrder, key)
	chunks := entry.Chunks
	cm.mutex.Unlock()

	cloned, err := cloneStreamChunks(chunks)
	if err != nil {
		return nil, false, err
	}
	return cloned, true, nil
}

func (cm *CacheManager) storeStreamRedis(ctx context.Context, entry *CachedStreamEntry, ttl time.Duration) error {
	vc := cm.getValkeyClient()
	if vc == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal stream cache entry: %w", err)
	}
	return vc.Set(ctx, cm.redisStreamKey(entry.TenantID, entry.Key), raw, ttl)
}

func (cm *CacheManager) loadStreamRedis(ctx context.Context, tenantID, key string) (*CachedStreamEntry, bool, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, false, fmt.Errorf("valkey client is not initialized")
	}
	raw, found, err := vc.Get(ctx, cm.redisStreamKey(tenantID, key))
	if err != nil || !found || len(raw) == 0 {
		return nil, false, err
	}
	var entry CachedStreamEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false, fmt.Errorf("failed to decode stream cache entry: %w", err)
	}
	if entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		return nil, false, nil
	}
	return &entry, true, nil
}

func (cm *CacheManager) removeFromOrderLocked(order *[]string, key string) {
	s := *order
	for i, k := range s {
		if k == key {
			*order = append(s[:i], s[i+1:]...)
			return
		}
	}
}
