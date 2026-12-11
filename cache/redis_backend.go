package cache

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"math"
	"strings"
	"time"

	json "github.com/goccy/go-json"
	"github.com/valkey-io/valkey-go"
)

const (
	defaultRedisKeyPrefix        = "ogem:cache:"
	defaultSemanticMaxCandidates = 1024
	defaultTokenScanLimit        = 256
	defaultScanBatchCount        = int64(256)
	maxScanIterations            = 64
)

// ValkeyClient abstracts the minimal Valkey/Redis command set required by the
// Redis and MultiTier cache backends. Production callers use NewValkeyClient
// or WrapValkeyClient (backed by github.com/valkey-io/valkey-go); tests may
// inject an in-memory or mock implementation.
type ValkeyClient interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Del(ctx context.Context, keys ...string) error
	HSet(ctx context.Context, key, field string, value []byte) error
	HDel(ctx context.Context, key string, fields ...string) error
	HScan(ctx context.Context, key string, cursor uint64, match string, count int64) (map[string][]byte, uint64, error)
	Expire(ctx context.Context, key string, ttl time.Duration) error
	Scan(ctx context.Context, cursor uint64, match string, count int64) ([]string, uint64, error)
	Close()
}

// valkeyGoClient adapts github.com/valkey-io/valkey-go's valkey.Client to ValkeyClient.
type valkeyGoClient struct {
	client valkey.Client
}

// WrapValkeyClient wraps an existing valkey.Client into a ValkeyClient.
func WrapValkeyClient(client valkey.Client) ValkeyClient {
	if client == nil {
		return nil
	}
	return &valkeyGoClient{client: client}
}

// NewValkeyClient constructs a real Valkey/Redis client from RedisConfig using valkey-go.
func NewValkeyClient(cfg *RedisConfig) (ValkeyClient, error) {
	if cfg == nil {
		return nil, fmt.Errorf("redis configuration is required")
	}
	addr := strings.TrimSpace(cfg.Address)
	if addr == "" {
		return nil, fmt.Errorf("redis address is required")
	}

	var opt valkey.ClientOption
	if strings.HasPrefix(addr, "redis://") || strings.HasPrefix(addr, "rediss://") ||
		strings.HasPrefix(addr, "valkey://") || strings.HasPrefix(addr, "valkeys://") {
		parsed, err := valkey.ParseURL(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid redis URL: %w", err)
		}
		opt = parsed
	} else {
		opt = valkey.ClientOption{
			InitAddress:       []string{addr},
			ForceSingleClient: true,
		}
	}

	if cfg.Password != "" {
		opt.Password = cfg.Password
	}
	if cfg.Database != 0 {
		opt.SelectDB = cfg.Database
	}
	if cfg.DialTimeout > 0 {
		opt.Dialer.Timeout = cfg.DialTimeout
	}
	if cfg.WriteTimeout > 0 {
		opt.ConnWriteTimeout = cfg.WriteTimeout
	}
	if cfg.ReadTimeout > 0 && (opt.ConnWriteTimeout == 0 || cfg.ReadTimeout < opt.ConnWriteTimeout) {
		opt.ConnWriteTimeout = cfg.ReadTimeout
	}
	if cfg.PoolSize > 0 {
		opt.BlockingPoolSize = cfg.PoolSize
	}
	if cfg.TLS && opt.TLSConfig == nil {
		opt.TLSConfig = &tls.Config{
			MinVersion: tls.VersionTLS12,
		}
	}

	client, err := valkey.NewClient(opt)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to valkey/redis at %q: %w", addr, err)
	}
	return &valkeyGoClient{client: client}, nil
}

func (c *valkeyGoClient) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := c.client.Do(ctx, c.client.B().Get().Key(key).Build())
	if err := res.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	data, err := res.AsBytes()
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (c *valkeyGoClient) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	val := valkey.BinaryString(value)
	var cmd valkey.Completed
	if ttl > 0 {
		if ttl >= time.Second && ttl%time.Second == 0 {
			cmd = c.client.B().Set().Key(key).Value(val).Ex(ttl).Build()
		} else {
			ms := ttl.Milliseconds()
			if ms < 1 {
				ms = 1
			}
			cmd = c.client.B().Set().Key(key).Value(val).PxMilliseconds(ms).Build()
		}
	} else {
		cmd = c.client.B().Set().Key(key).Value(val).Build()
	}
	return c.client.Do(ctx, cmd).Error()
}

func (c *valkeyGoClient) Del(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.client.Do(ctx, c.client.B().Del().Key(keys...).Build()).Error()
}

func (c *valkeyGoClient) HSet(ctx context.Context, key, field string, value []byte) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return c.client.Do(
		ctx,
		c.client.B().Hset().Key(key).FieldValue().FieldValue(field, valkey.BinaryString(value)).Build(),
	).Error()
}

func (c *valkeyGoClient) HDel(ctx context.Context, key string, fields ...string) error {
	if len(fields) == 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return c.client.Do(ctx, c.client.B().Hdel().Key(key).Field(fields...).Build()).Error()
}

func (c *valkeyGoClient) HScan(ctx context.Context, key string, cursor uint64, match string, count int64) (map[string][]byte, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cmd valkey.Completed
	switch {
	case match != "" && count > 0:
		cmd = c.client.B().Hscan().Key(key).Cursor(cursor).Match(match).Count(count).Build()
	case match != "":
		cmd = c.client.B().Hscan().Key(key).Cursor(cursor).Match(match).Build()
	case count > 0:
		cmd = c.client.B().Hscan().Key(key).Cursor(cursor).Count(count).Build()
	default:
		cmd = c.client.B().Hscan().Key(key).Cursor(cursor).Build()
	}

	res := c.client.Do(ctx, cmd)
	if err := res.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	entry, err := res.AsScanEntry()
	if err != nil {
		return nil, 0, err
	}
	out := make(map[string][]byte, len(entry.Elements)/2)
	for i := 0; i+1 < len(entry.Elements); i += 2 {
		out[entry.Elements[i]] = []byte(entry.Elements[i+1])
	}
	return out, entry.Cursor, nil
}

func (c *valkeyGoClient) Expire(ctx context.Context, key string, ttl time.Duration) error {
	if ttl <= 0 {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	secs := int64(math.Ceil(ttl.Seconds()))
	if secs < 1 {
		secs = 1
	}
	return c.client.Do(ctx, c.client.B().Expire().Key(key).Seconds(secs).Build()).Error()
}

func (c *valkeyGoClient) Scan(ctx context.Context, cursor uint64, match string, count int64) ([]string, uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var cmd valkey.Completed
	switch {
	case match != "" && count > 0:
		cmd = c.client.B().Scan().Cursor(cursor).Match(match).Count(count).Build()
	case match != "":
		cmd = c.client.B().Scan().Cursor(cursor).Match(match).Build()
	case count > 0:
		cmd = c.client.B().Scan().Cursor(cursor).Count(count).Build()
	default:
		cmd = c.client.B().Scan().Cursor(cursor).Build()
	}

	res := c.client.Do(ctx, cmd)
	if err := res.Error(); err != nil {
		if valkey.IsValkeyNil(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	entry, err := res.AsScanEntry()
	if err != nil {
		return nil, 0, err
	}
	return entry.Elements, entry.Cursor, nil
}

func (c *valkeyGoClient) Close() {
	if c != nil && c.client != nil {
		c.client.Close()
	}
}

// redisCacheEnvelope preserves CompressedData (which is json:"-" on CacheEntry
// for API responses) across Redis/Valkey JSON serialization round-trips.
type redisCacheEnvelope struct {
	Entry          CacheEntry `json:"entry"`
	CompressedData []byte     `json:"compressed_data,omitempty"`
}

func marshalRedisEntry(entry *CacheEntry) ([]byte, error) {
	if entry == nil {
		return nil, fmt.Errorf("cache entry is nil")
	}
	env := redisCacheEnvelope{
		Entry:          *entry,
		CompressedData: entry.CompressedData,
	}
	return json.Marshal(env)
}

func unmarshalRedisEntry(raw []byte) (*CacheEntry, error) {
	var env redisCacheEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	entry := env.Entry
	if len(env.CompressedData) > 0 {
		entry.CompressedData = env.CompressedData
	}
	return &entry, nil
}

// semanticBucketKey partitions semantic vectors by tenant, model, and policy version
// so semantic lookups never waste work scanning unrelated models or tenants.
type semanticBucketKey struct {
	TenantID      string
	Model         string
	PolicyVersion string
}

// semanticVectorEntry stores a pre-normalized float32 unit vector and its cached L2 norm
// so similarity calculations reduce to a single float32 dot product.
type semanticVectorEntry struct {
	Key       string    `json:"k"`
	TenantID  string    `json:"t,omitempty"`
	Model     string    `json:"m"`
	Policy    string    `json:"p,omitempty"`
	UnitVec   []float32 `json:"v"`
	Norm      float64   `json:"n"`
	ExpiresAt time.Time `json:"e"`
}

// semanticBucket maintains a bounded FIFO/LRU ring of pre-normalized vectors
// for a single (tenant, model, policy) partition with O(1) upsert and removal.
type semanticBucket struct {
	entries map[string]*semanticVectorEntry
	order   *lruIndex
}

func (b *semanticBucket) upsert(vec *semanticVectorEntry, maxCandidates int) {
	if b.entries == nil {
		b.entries = make(map[string]*semanticVectorEntry)
	}
	if b.order == nil {
		b.order = newLRUIndex()
	}
	if _, exists := b.entries[vec.Key]; !exists && maxCandidates > 0 && len(b.entries) >= maxCandidates {
		for len(b.entries) >= maxCandidates {
			oldest, ok := b.order.popOldest()
			if !ok {
				break
			}
			delete(b.entries, oldest)
		}
	}
	b.entries[vec.Key] = vec
	b.order.touch(vec.Key)
}

func (b *semanticBucket) remove(key string) {
	if _, exists := b.entries[key]; !exists {
		return
	}
	delete(b.entries, key)
	b.order.remove(key)
}

// normalizeEmbedding returns a pre-normalized unit vector and its L2 norm.
// Non-finite or zero-norm vectors return (nil, 0).
func normalizeEmbedding(vec []float32) ([]float32, float64) {
	if len(vec) == 0 {
		return nil, 0
	}
	var sumSq float64
	for _, v := range vec {
		fv := float64(v)
		if math.IsNaN(fv) || math.IsInf(fv, 0) {
			return nil, 0
		}
		sumSq += fv * fv
	}
	if sumSq <= 0 {
		return nil, 0
	}
	norm := math.Sqrt(sumSq)
	invNorm := float32(1.0 / norm)
	unit := make([]float32, len(vec))
	for i, v := range vec {
		unit[i] = v * invNorm
	}
	return unit, norm
}

// dotProductFloat32 computes the inner product of two equal-length float32 slices.
func dotProductFloat32(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

// computeNormalizedSimilarity computes similarity between two pre-normalized vectors
// using their cached norms and configured algorithm ("cosine", "dot_product", "euclidean").
func computeNormalizedSimilarity(unitA []float32, normA float64, unitB []float32, normB float64, algorithm string) float64 {
	if len(unitA) == 0 || len(unitA) != len(unitB) || normA <= 0 || normB <= 0 {
		return 0
	}
	unitDot := dotProductFloat32(unitA, unitB)
	if unitDot > 1.0 {
		unitDot = 1.0
	} else if unitDot < -1.0 {
		unitDot = -1.0
	}

	switch strings.ToLower(strings.TrimSpace(algorithm)) {
	case "dot_product":
		return unitDot * normA * normB
	case "euclidean":
		distSq := normA*normA + normB*normB - 2.0*normA*normB*unitDot
		if distSq < 0 {
			distSq = 0
		}
		return 1.0 / (1.0 + math.Sqrt(distSq))
	default: // "cosine"
		return unitDot
	}
}

func (cm *CacheManager) redisKeyPrefix() string {
	cfg := cm.getConfig()
	if cfg != nil && cfg.RedisConfig != nil {
		if p := strings.TrimSpace(cfg.RedisConfig.KeyPrefix); p != "" {
			if !strings.HasSuffix(p, ":") {
				p += ":"
			}
			return p
		}
	}
	return defaultRedisKeyPrefix
}

func tenantKeyNamespace(tenantID string) string {
	if tenantID == "" {
		return "_default"
	}
	sum := sha256.Sum256([]byte(tenantID))
	return hex.EncodeToString(sum[:8])
}

func (cm *CacheManager) redisEntryKey(tenantID, key string) string {
	return cm.redisKeyPrefix() + "entry:" + tenantKeyNamespace(tenantID) + ":" + key
}

func (cm *CacheManager) redisSemanticIndexKey(tenantID, model, policyVersion string) string {
	scope := sha256.Sum256([]byte(model + "\x00" + policyVersion))
	return cm.redisKeyPrefix() + "sem:" + tenantKeyNamespace(tenantID) + ":" + hex.EncodeToString(scope[:8])
}

func (cm *CacheManager) redisStreamKey(tenantID, key string) string {
	return cm.redisKeyPrefix() + "stream:" + tenantKeyNamespace(tenantID) + ":" + key
}

func (cm *CacheManager) redisEmbeddingKey(tenantID, key string) string {
	return cm.redisKeyPrefix() + "emb:" + tenantKeyNamespace(tenantID) + ":" + key
}

func (cm *CacheManager) redisVectorKey(tenantID, key string) string {
	return cm.redisKeyPrefix() + "vec:" + tenantKeyNamespace(tenantID) + ":" + key
}

func (cm *CacheManager) semanticMaxCandidates() int {
	cfg := cm.getConfig()
	if cfg != nil && cfg.SemanticConfig != nil && cfg.SemanticConfig.MaxCandidates > 0 {
		return cfg.SemanticConfig.MaxCandidates
	}
	return defaultSemanticMaxCandidates
}

func (cm *CacheManager) l1MaxEntriesLocked() int64 {
	cfg := cm.config
	if cfg == nil {
		return 0
	}
	if cm.backend == BackendMultiTier && cfg.MultiTierConfig != nil && cfg.MultiTierConfig.L1Config != nil && cfg.MultiTierConfig.L1Config.MaxEntries > 0 {
		return cfg.MultiTierConfig.L1Config.MaxEntries
	}
	return cfg.MaxEntries
}

func (cm *CacheManager) l1TTL(entryTTL time.Duration) time.Duration {
	cfg := cm.getConfig()
	if cm.backend == BackendMultiTier && cfg != nil && cfg.MultiTierConfig != nil && cfg.MultiTierConfig.L1Config != nil && cfg.MultiTierConfig.L1Config.TTL > 0 {
		if entryTTL <= 0 || cfg.MultiTierConfig.L1Config.TTL < entryTTL {
			return cfg.MultiTierConfig.L1Config.TTL
		}
	}
	return entryTTL
}

func (cm *CacheManager) getValkeyClient() ValkeyClient {
	cm.mutex.RLock()
	vc := cm.valkeyClient
	cm.mutex.RUnlock()
	return vc
}

// SetValkeyClient attaches a ValkeyClient to the CacheManager (caller retains lifecycle ownership).
func (cm *CacheManager) SetValkeyClient(client ValkeyClient) {
	if cm == nil {
		return
	}
	cm.mutex.Lock()
	cm.valkeyClient = client
	cm.ownsValkey = false
	cm.mutex.Unlock()
}

func (cm *CacheManager) storeEntryRedis(ctx context.Context, entry *CacheEntry) error {
	vc := cm.getValkeyClient()
	if vc == nil {
		return fmt.Errorf("valkey client is not initialized")
	}
	ttl := time.Until(entry.ExpiresAt)
	if ttl <= 0 {
		ttl = time.Second
	}

	raw, err := marshalRedisEntry(entry)
	if err != nil {
		return fmt.Errorf("failed to serialize cache entry: %w", err)
	}
	rKey := cm.redisEntryKey(entry.TenantID, entry.Key)
	if err := vc.Set(ctx, rKey, raw, ttl); err != nil {
		return fmt.Errorf("failed to store cache entry in valkey: %w", err)
	}

	if len(entry.Embedding) > 0 && entry.Request != nil {
		if unitVec, norm := normalizeEmbedding(entry.Embedding); norm > 0 {
			if err := cm.indexSemanticVectorRedis(ctx, vc, &semanticVectorEntry{
				Key:       entry.Key,
				TenantID:  entry.TenantID,
				Model:     entry.Request.Model,
				Policy:    entry.Request.PolicyVersion,
				UnitVec:   unitVec,
				Norm:      norm,
				ExpiresAt: entry.ExpiresAt,
			}, ttl); err != nil && cm.logger != nil {
				cm.logger.Warnw("Failed to index semantic vector in valkey", "error", err, "key", entry.Key)
			}
		}
	}

	return nil
}

func (cm *CacheManager) indexSemanticVectorRedis(ctx context.Context, vc ValkeyClient, vec *semanticVectorEntry, ttl time.Duration) error {
	idxKey := cm.redisSemanticIndexKey(vec.TenantID, vec.Model, vec.Policy)
	raw, err := json.Marshal(vec)
	if err != nil {
		return err
	}
	if err := vc.HSet(ctx, idxKey, vec.Key, raw); err != nil {
		return err
	}
	// Extend index hash TTL to at least the newest entry's TTL so idle buckets expire automatically.
	if err := vc.Expire(ctx, idxKey, ttl); err != nil && cm.logger != nil {
		cm.logger.Debugw("Failed to set TTL on semantic index key", "error", err, "index_key", idxKey)
	}

	// Opportunistically bound index growth by pruning expired or excess fields when above cap.
	maxCand := cm.semanticMaxCandidates()
	fields, _, err := vc.HScan(ctx, idxKey, 0, "*", int64(maxCand+64))
	if err == nil && len(fields) > maxCand {
		now := time.Now()
		var toDelete []string
		type liveField struct {
			field     string
			expiresAt time.Time
		}
		live := make([]liveField, 0, len(fields))
		for f, val := range fields {
			var parsed semanticVectorEntry
			if err := json.Unmarshal(val, &parsed); err != nil || now.After(parsed.ExpiresAt) {
				toDelete = append(toDelete, f)
				continue
			}
			if f == vec.Key {
				continue
			}
			live = append(live, liveField{field: f, expiresAt: parsed.ExpiresAt})
		}
		// If still over maxCand after dropping expired entries, evict earliest-expiring fields.
		excess := (len(live) + 1) - maxCand
		for excess > 0 && len(live) > 0 {
			oldestIdx := 0
			for i := 1; i < len(live); i++ {
				if live[i].expiresAt.Before(live[oldestIdx].expiresAt) {
					oldestIdx = i
				}
			}
			toDelete = append(toDelete, live[oldestIdx].field)
			live[oldestIdx] = live[len(live)-1]
			live = live[:len(live)-1]
			excess--
		}
		if len(toDelete) > 0 {
			_ = vc.HDel(ctx, idxKey, toDelete...)
		}
	}
	return nil
}

func (cm *CacheManager) loadEntryRedis(ctx context.Context, tenantID, key string) (*CacheEntry, bool, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, false, fmt.Errorf("valkey client is not initialized")
	}
	rKey := cm.redisEntryKey(tenantID, key)
	raw, found, err := vc.Get(ctx, rKey)
	if err != nil {
		return nil, false, err
	}
	if !found || len(raw) == 0 {
		return nil, false, nil
	}
	entry, err := unmarshalRedisEntry(raw)
	if err != nil {
		return nil, false, fmt.Errorf("failed to decode cache entry from valkey: %w", err)
	}
	if entry.TenantID != tenantID || time.Now().After(entry.ExpiresAt) {
		return nil, false, nil
	}
	return entry, true, nil
}

func (cm *CacheManager) lookupSemanticRedis(ctx context.Context, req *CacheRequest, tenantID string, unitReq []float32, reqNorm float64, threshold float64, algorithm string) (*CacheEntry, float64, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, 0, fmt.Errorf("valkey client is not initialized")
	}
	idxKey := cm.redisSemanticIndexKey(tenantID, req.Model, req.PolicyVersion)
	maxCand := cm.semanticMaxCandidates()

	var (
		cursor         uint64
		scanned        int
		bestKey        string
		bestSimilarity float64
		staleFields    []string
	)
	now := time.Now()

	for iter := 0; iter < maxScanIterations && scanned < maxCand; iter++ {
		remaining := int64(maxCand - scanned)
		batch := defaultScanBatchCount
		if remaining < batch {
			batch = remaining
		}
		fields, nextCursor, err := vc.HScan(ctx, idxKey, cursor, "*", batch)
		if err != nil {
			return nil, 0, err
		}
		for field, raw := range fields {
			if scanned >= maxCand {
				break
			}
			scanned++
			var cand semanticVectorEntry
			if err := json.Unmarshal(raw, &cand); err != nil {
				staleFields = append(staleFields, field)
				continue
			}
			if cand.TenantID != tenantID || cand.Model != req.Model || cand.Policy != req.PolicyVersion {
				continue
			}
			if now.After(cand.ExpiresAt) {
				staleFields = append(staleFields, field)
				continue
			}
			sim := computeNormalizedSimilarity(unitReq, reqNorm, cand.UnitVec, cand.Norm, algorithm)
			if sim >= threshold && sim > bestSimilarity {
				bestSimilarity = sim
				bestKey = cand.Key
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}

	if len(staleFields) > 0 {
		_ = vc.HDel(ctx, idxKey, staleFields...)
	}
	if bestKey == "" {
		return nil, 0, nil
	}

	entry, found, err := cm.loadEntryRedis(ctx, tenantID, bestKey)
	if err != nil {
		return nil, 0, err
	}
	if !found {
		_ = vc.HDel(ctx, idxKey, bestKey)
		return nil, 0, nil
	}
	if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
		return nil, 0, nil
	}
	return entry, bestSimilarity, nil
}

func (cm *CacheManager) lookupTokenRedis(ctx context.Context, req *CacheRequest, tenantID string, tokenCfg *TokenConfig) (*CacheEntry, float64, error) {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil, 0, fmt.Errorf("valkey client is not initialized")
	}
	pattern := cm.redisKeyPrefix() + "entry:" + tenantKeyNamespace(tenantID) + ":*"
	reqTokens := cm.extractTokensLocked(req, tokenCfg)
	reqSet := buildTokenSet(reqTokens)
	threshold := tokenCfg.TokenSimilarityThreshold

	var (
		cursor         uint64
		scanned        int
		bestEntry      *CacheEntry
		bestSimilarity float64
	)
	now := time.Now()

	for iter := 0; iter < maxScanIterations && scanned < defaultTokenScanLimit; iter++ {
		keys, nextCursor, err := vc.Scan(ctx, cursor, pattern, defaultScanBatchCount)
		if err != nil {
			return nil, 0, err
		}
		for _, rKey := range keys {
			if scanned >= defaultTokenScanLimit {
				break
			}
			scanned++
			raw, found, err := vc.Get(ctx, rKey)
			if err != nil || !found || len(raw) == 0 {
				continue
			}
			entry, err := unmarshalRedisEntry(raw)
			if err != nil {
				continue
			}
			if entry.TenantID != tenantID || now.After(entry.ExpiresAt) {
				continue
			}
			if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
				continue
			}
			entryTokens := entry.Tokens
			if len(entryTokens) == 0 {
				entryTokens = cm.extractTokensLocked(entry.Request, tokenCfg)
			}
			minReq := threshold
			if bestSimilarity > minReq {
				minReq = bestSimilarity
			}
			sim := cm.calculateTokenSimilarityFast(reqTokens, reqSet, entryTokens, nil, tokenCfg, minReq)
			if sim >= threshold && sim > bestSimilarity {
				bestSimilarity = sim
				bestEntry = entry
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}

	return bestEntry, bestSimilarity, nil
}

func (cm *CacheManager) deleteRedisPattern(ctx context.Context, pattern string) error {
	vc := cm.getValkeyClient()
	if vc == nil {
		return nil
	}
	var cursor uint64
	for iter := 0; iter < maxScanIterations; iter++ {
		keys, nextCursor, err := vc.Scan(ctx, cursor, pattern, defaultScanBatchCount)
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			if err := vc.Del(ctx, keys...); err != nil {
				return err
			}
		}
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
	return nil
}

// indexSemanticEntryLocked inserts or updates entry's normalized vector in the
// in-memory bucketed semantic index. Caller must hold cm.mutex.Lock().
func (cm *CacheManager) indexSemanticEntryLocked(entry *CacheEntry) {
	if entry == nil || len(entry.Embedding) == 0 || entry.Request == nil {
		return
	}
	unitVec, norm := normalizeEmbedding(entry.Embedding)
	if norm <= 0 {
		return
	}
	if cm.semanticIndex == nil {
		cm.semanticIndex = make(map[semanticBucketKey]*semanticBucket)
	}
	bk := semanticBucketKey{
		TenantID:      entry.TenantID,
		Model:         entry.Request.Model,
		PolicyVersion: entry.Request.PolicyVersion,
	}
	bucket, exists := cm.semanticIndex[bk]
	if !exists {
		bucket = &semanticBucket{entries: make(map[string]*semanticVectorEntry)}
		cm.semanticIndex[bk] = bucket
	}
	maxCand := defaultSemanticMaxCandidates
	if cm.config != nil && cm.config.SemanticConfig != nil && cm.config.SemanticConfig.MaxCandidates > 0 {
		maxCand = cm.config.SemanticConfig.MaxCandidates
	}
	bucket.upsert(&semanticVectorEntry{
		Key:       entry.Key,
		TenantID:  entry.TenantID,
		Model:     entry.Request.Model,
		Policy:    entry.Request.PolicyVersion,
		UnitVec:   unitVec,
		Norm:      norm,
		ExpiresAt: entry.ExpiresAt,
	}, maxCand)
}

// removeSemanticEntryLocked deletes entry from the in-memory semantic index.
// Caller must hold cm.mutex.Lock().
func (cm *CacheManager) removeSemanticEntryLocked(entry *CacheEntry) {
	if entry == nil || entry.Request == nil || cm.semanticIndex == nil {
		return
	}
	bk := semanticBucketKey{
		TenantID:      entry.TenantID,
		Model:         entry.Request.Model,
		PolicyVersion: entry.Request.PolicyVersion,
	}
	bucket, exists := cm.semanticIndex[bk]
	if !exists {
		return
	}
	bucket.remove(entry.Key)
	if len(bucket.entries) == 0 {
		delete(cm.semanticIndex, bk)
	}
}

// promoteToL1 stores an entry fetched from L2 (Valkey) into the L1 in-memory cache
// with L1 TTL clamping and L1 capacity enforcement.
func (cm *CacheManager) promoteToL1(entry *CacheEntry) {
	if entry == nil {
		return
	}
	promoted := *entry
	now := time.Now()
	remaining := time.Until(entry.ExpiresAt)
	if remaining <= 0 {
		return
	}
	l1TTL := cm.l1TTL(remaining)
	if l1TTL > 0 && l1TTL < remaining {
		promoted.ExpiresAt = now.Add(l1TTL)
	}
	promoted.LastAccess = now
	promoted.AccessCount++
	cm.storeEntryMemory(&promoted)
}
