package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/yanolja/ogem/openai"
)

// CachedEmbeddingEntry stores a cached /v1/embeddings response keyed by tenant, model, and input hash.
type CachedEmbeddingEntry struct {
	Key       string                    `json:"key"`
	TenantID  string                    `json:"tenant_id,omitempty"`
	Model     string                    `json:"model"`
	Response  *openai.EmbeddingResponse `json:"response"`
	CreatedAt time.Time                 `json:"created_at"`
	ExpiresAt time.Time                 `json:"expires_at"`
}

// CachedVectorEntry stores a single dense float32 vector keyed by tenant, model, and input hash.
type CachedVectorEntry struct {
	Key       string    `json:"key"`
	TenantID  string    `json:"tenant_id,omitempty"`
	Model     string    `json:"model"`
	Vector    []float32 `json:"vector"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type canonicalEmbeddingPayload struct {
	TenantID       string   `json:"tenant_id,omitempty"`
	PolicyVersion  string   `json:"policy_version,omitempty"`
	Model          string   `json:"model"`
	Input          []string `json:"input,omitempty"`
	InputTokens    [][]int  `json:"input_tokens,omitempty"`
	EncodingFormat *string  `json:"encoding_format,omitempty"`
	Dimensions     *int32   `json:"dimensions,omitempty"`
}

func (cm *CacheManager) generateEmbeddingCacheKey(req *openai.EmbeddingRequest, tenantID string) string {
	if req == nil || req.Model == "" || !req.HasInput() {
		return ""
	}
	payload := canonicalEmbeddingPayload{
		TenantID:       tenantID,
		PolicyVersion:  cm.getPolicyVersion(),
		Model:          req.Model,
		Input:          req.Input,
		InputTokens:    req.InputTokens,
		EncodingFormat: req.EncodingFormat,
		Dimensions:     req.Dimensions,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func generateVectorCacheKey(tenantID, model, input string) string {
	if model == "" || input == "" {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(tenantID))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(model))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(input))
	return hex.EncodeToString(h.Sum(nil))
}

func cloneEmbeddingResponse(resp *openai.EmbeddingResponse) *openai.EmbeddingResponse {
	if resp == nil {
		return nil
	}
	cp := *resp
	if len(resp.Data) > 0 {
		cp.Data = make([]openai.EmbeddingObject, len(resp.Data))
		for i, item := range resp.Data {
			itemCopy := item
			if len(item.Embedding) > 0 {
				vec := make([]float32, len(item.Embedding))
				copy(vec, item.Embedding)
				itemCopy.Embedding = vec
			}
			cp.Data[i] = itemCopy
		}
	}
	return &cp
}

func cloneFloat32Slice(v []float32) []float32 {
	if len(v) == 0 {
		return nil
	}
	cp := make([]float32, len(v))
	copy(cp, v)
	return cp
}

// SetEmbedding caches an OpenAI EmbeddingResponse keyed by tenant + model + input hash.
func (cm *CacheManager) SetEmbedding(
	ctx context.Context,
	request *openai.EmbeddingRequest,
	response *openai.EmbeddingResponse,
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
		return fmt.Errorf("embedding cache request is required")
	}
	if response == nil {
		return fmt.Errorf("embedding cache response is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	key := cm.generateEmbeddingCacheKey(request, tenantID)
	if key == "" {
		return nil
	}

	if ttl <= 0 {
		ttl = cm.calculateTTL(&CacheRequest{Model: request.Model}, tenantID)
	}
	if cfg.MaxTTL > 0 && ttl > cfg.MaxTTL {
		ttl = cfg.MaxTTL
	}

	now := time.Now()
	entry := &CachedEmbeddingEntry{
		Key:       key,
		TenantID:  tenantID,
		Model:     request.Model,
		Response:  cloneEmbeddingResponse(response),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	switch cm.backend {
	case BackendRedis:
		return cm.storeEmbeddingRedis(ctx, entry, ttl)
	case BackendMultiTier:
		if err := cm.storeEmbeddingRedis(ctx, entry, ttl); err != nil {
			return err
		}
		l1Entry := *entry
		if l1TTL := cm.l1TTL(ttl); l1TTL > 0 && l1TTL < ttl {
			l1Entry.ExpiresAt = now.Add(l1TTL)
		}
		cm.storeEmbeddingMemory(&l1Entry)
		return nil
	default:
		cm.storeEmbeddingMemory(entry)
		return nil
	}
}

// GetEmbedding retrieves a cached OpenAI EmbeddingResponse keyed by tenant + model + input hash.
func (cm *CacheManager) GetEmbedding(
	ctx context.Context,
	request *openai.EmbeddingRequest,
	tenantID string,
) (*openai.EmbeddingResponse, bool, error) {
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

	key := cm.generateEmbeddingCacheKey(request, tenantID)
	if key == "" {
		return nil, false, nil
	}

	switch cm.backend {
	case BackendRedis:
		entry, found, err := cm.loadEmbeddingRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		return cloneEmbeddingResponse(entry.Response), true, nil
	case BackendMultiTier:
		if resp, ok := cm.loadEmbeddingMemory(tenantID, key); ok {
			return resp, true, nil
		}
		entry, found, err := cm.loadEmbeddingRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		l1Entry := *entry
		if rem := time.Until(entry.ExpiresAt); rem > 0 {
			if l1TTL := cm.l1TTL(rem); l1TTL > 0 && l1TTL < rem {
				l1Entry.ExpiresAt = time.Now().Add(l1TTL)
			}
			cm.storeEmbeddingMemory(&l1Entry)
		}
		return cloneEmbeddingResponse(entry.Response), true, nil
	default:
		resp, ok := cm.loadEmbeddingMemory(tenantID, key)
		return resp, ok, nil
	}
}

// SetEmbeddingVector caches a dense float32 vector keyed by tenant + model + input hash.
// It is also used internally by semantic caching when SemanticConfig.CacheEmbeddings is enabled.
func (cm *CacheManager) SetEmbeddingVector(
	ctx context.Context,
	tenantID string,
	model string,
	input string,
	vector []float32,
	ttl time.Duration,
) error {
	if cm == nil {
		return nil
	}
	cfg := cm.getConfig()
	if cfg == nil || !cfg.Enabled || len(vector) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	key := generateVectorCacheKey(tenantID, model, input)
	if key == "" {
		return nil
	}

	if ttl <= 0 {
		ttl = cm.calculateTTL(&CacheRequest{Model: model}, tenantID)
	}
	if cfg.MaxTTL > 0 && ttl > cfg.MaxTTL {
		ttl = cfg.MaxTTL
	}

	now := time.Now()
	entry := &CachedVectorEntry{
		Key:       key,
		TenantID:  tenantID,
		Model:     model,
		Vector:    cloneFloat32Slice(vector),
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	switch cm.backend {
	case BackendRedis:
		return cm.storeVectorRedis(ctx, entry, ttl)
	case BackendMultiTier:
		if err := cm.storeVectorRedis(ctx, entry, ttl); err != nil {
			return err
		}
		l1Entry := *entry
		if l1TTL := cm.l1TTL(ttl); l1TTL > 0 && l1TTL < ttl {
			l1Entry.ExpiresAt = now.Add(l1TTL)
		}
		cm.storeVectorMemory(&l1Entry)
		return nil
	default:
		cm.storeVectorMemory(entry)
		return nil
	}
}

// GetEmbeddingVector retrieves a cached dense float32 vector keyed by tenant + model + input hash.
func (cm *CacheManager) GetEmbeddingVector(
	ctx context.Context,
	tenantID string,
	model string,
	input string,
) ([]float32, bool, error) {
	if cm == nil {
		return nil, false, nil
	}
	cfg := cm.getConfig()
	if cfg == nil || !cfg.Enabled {
		return nil, false, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	key := generateVectorCacheKey(tenantID, model, input)
	if key == "" {
		return nil, false, nil
	}

	switch cm.backend {
	case BackendRedis:
		entry, found, err := cm.loadVectorRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		return cloneFloat32Slice(entry.Vector), true, nil
	case BackendMultiTier:
		if vec, ok := cm.loadVectorMemory(tenantID, key); ok {
			return vec, true, nil
		}
		entry, found, err := cm.loadVectorRedis(ctx, tenantID, key)
		if err != nil || !found {
			return nil, false, err
		}
		l1Entry := *entry
		if rem := time.Until(entry.ExpiresAt); rem > 0 {
			if l1TTL := cm.l1TTL(rem); l1TTL > 0 && l1TTL < rem {
				l1Entry.ExpiresAt = time.Now().Add(l1TTL)
			}
			cm.storeVectorMemory(&l1Entry)
		}
		return cloneFloat32Slice(entry.Vector), true, nil
	default:
		vec, ok := cm.loadVectorMemory(tenantID, key)
		return vec, ok, nil
	}
}

func (cm *CacheManager) storeEmbeddingMemory(entry *CachedEmbeddingEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if cm.embeddingCache == nil {
		cm.embeddingCache = make(map[string]*CachedEmbeddingEntry)
	}
	if _, exists := cm.embeddingCache[entry.Key]; exists {
		cm.removeFromOrderLocked(&cm.embeddingOrder, entry.Key)
	} else {
		maxEntries := cm.l1MaxEntriesLocked()
		if maxEntries > 0 && int64(len(cm.embeddingCache)) >= maxEntries && len(cm.embeddingOrder) > 0 {
			oldest := cm.embeddingOrder[0]
			cm.embeddingOrder = cm.embeddingOrder[1:]
			delete(cm.embeddingCache, oldest)
		}
	}
	cm.embeddingCache[entry.Key] = entry
	cm.embeddingOrder = append(cm.embeddingOrder, entry.Key)
}

func (cm *CacheManager) loadEmbeddingMemory(tenantID, key string) (*openai.EmbeddingResponse, bool) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	entry, exists := cm.embeddingCache[key]
	if !exists || entry == nil || entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		if exists && entry != nil && time.Now().After(entry.ExpiresAt) {
			delete(cm.embeddingCache, key)
			cm.removeFromOrderLocked(&cm.embeddingOrder, key)
		}
		return nil, false
	}
	cm.removeFromOrderLocked(&cm.embeddingOrder, key)
	cm.embeddingOrder = append(cm.embeddingOrder, key)
	return cloneEmbeddingResponse(entry.Response), true
}

func (cm *CacheManager) storeEmbeddingRedis(ctx context.Context, entry *CachedEmbeddingEntry, ttl time.Duration) error {
	vc := cm.getValkeyClient()
	if vc == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal embedding cache entry: %w", err)
	}
	return vc.Set(ctx, cm.redisEmbeddingKey(entry.TenantID, entry.Key), raw, ttl)
}

func (cm *CacheManager) loadEmbeddingRedis(ctx context.Context, tenantID, key string) (*CachedEmbeddingEntry, bool, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, false, fmt.Errorf("valkey client is not initialized")
	}
	raw, found, err := vc.Get(ctx, cm.redisEmbeddingKey(tenantID, key))
	if err != nil || !found || len(raw) == 0 {
		return nil, false, err
	}
	var entry CachedEmbeddingEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false, fmt.Errorf("failed to decode embedding cache entry: %w", err)
	}
	if entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		return nil, false, nil
	}
	return &entry, true, nil
}

func (cm *CacheManager) storeVectorMemory(entry *CachedVectorEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if cm.vectorCache == nil {
		cm.vectorCache = make(map[string]*CachedVectorEntry)
	}
	if _, exists := cm.vectorCache[entry.Key]; exists {
		cm.removeFromOrderLocked(&cm.vectorOrder, entry.Key)
	} else {
		maxEntries := cm.l1MaxEntriesLocked()
		if maxEntries > 0 && int64(len(cm.vectorCache)) >= maxEntries && len(cm.vectorOrder) > 0 {
			oldest := cm.vectorOrder[0]
			cm.vectorOrder = cm.vectorOrder[1:]
			delete(cm.vectorCache, oldest)
		}
	}
	cm.vectorCache[entry.Key] = entry
	cm.vectorOrder = append(cm.vectorOrder, entry.Key)
}

func (cm *CacheManager) loadVectorMemory(tenantID, key string) ([]float32, bool) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	entry, exists := cm.vectorCache[key]
	if !exists || entry == nil || entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		if exists && entry != nil && time.Now().After(entry.ExpiresAt) {
			delete(cm.vectorCache, key)
			cm.removeFromOrderLocked(&cm.vectorOrder, key)
		}
		return nil, false
	}
	cm.removeFromOrderLocked(&cm.vectorOrder, key)
	cm.vectorOrder = append(cm.vectorOrder, key)
	return cloneFloat32Slice(entry.Vector), true
}

func (cm *CacheManager) storeVectorRedis(ctx context.Context, entry *CachedVectorEntry, ttl time.Duration) error {
	vc := cm.getValkeyClient()
	if vc == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("failed to marshal vector cache entry: %w", err)
	}
	return vc.Set(ctx, cm.redisVectorKey(entry.TenantID, entry.Key), raw, ttl)
}

func (cm *CacheManager) loadVectorRedis(ctx context.Context, tenantID, key string) (*CachedVectorEntry, bool, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, false, fmt.Errorf("valkey client is not initialized")
	}
	raw, found, err := vc.Get(ctx, cm.redisVectorKey(tenantID, key))
	if err != nil || !found || len(raw) == 0 {
		return nil, false, err
	}
	var entry CachedVectorEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, false, fmt.Errorf("failed to decode vector cache entry: %w", err)
	}
	if entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		return nil, false, nil
	}
	return &entry, true, nil
}
