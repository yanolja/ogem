package cache

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go"
	valkeymock "github.com/valkey-io/valkey-go/mock"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/openai"
)

// fakeValkeyClient is a thread-safe in-memory ValkeyClient simulating GET/SET/DEL,
// HSET/HDEL/HSCAN/EXPIRE, SCAN glob matching, and TTL expiration for tests.
type fakeValkeyClient struct {
	mu      sync.RWMutex
	kv      map[string]fakeKVItem
	hashes  map[string]fakeHashItem
	closed  atomic.Bool
	getHits atomic.Int64
	setHits atomic.Int64
}

type fakeKVItem struct {
	val       []byte
	expiresAt time.Time
}

type fakeHashItem struct {
	fields    map[string][]byte
	expiresAt time.Time
}

func newFakeValkeyClient() *fakeValkeyClient {
	return &fakeValkeyClient{
		kv:     make(map[string]fakeKVItem),
		hashes: make(map[string]fakeHashItem),
	}
}

func (f *fakeValkeyClient) Get(_ context.Context, key string) ([]byte, bool, error) {
	f.getHits.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	item, ok := f.kv[key]
	if !ok {
		return nil, false, nil
	}
	if !item.expiresAt.IsZero() && time.Now().After(item.expiresAt) {
		delete(f.kv, key)
		return nil, false, nil
	}
	cp := make([]byte, len(item.val))
	copy(cp, item.val)
	return cp, true, nil
}

func (f *fakeValkeyClient) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	f.setHits.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]byte, len(value))
	copy(cp, value)
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	f.kv[key] = fakeKVItem{val: cp, expiresAt: exp}
	return nil
}

func (f *fakeValkeyClient) Del(_ context.Context, keys ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range keys {
		delete(f.kv, k)
		delete(f.hashes, k)
	}
	return nil
}

func (f *fakeValkeyClient) HSet(_ context.Context, key, field string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hashes[key]
	if !ok || (!h.expiresAt.IsZero() && time.Now().After(h.expiresAt)) {
		h = fakeHashItem{fields: make(map[string][]byte)}
	}
	cp := make([]byte, len(value))
	copy(cp, value)
	h.fields[field] = cp
	f.hashes[key] = h
	return nil
}

func (f *fakeValkeyClient) HDel(_ context.Context, key string, fields ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hashes[key]
	if !ok {
		return nil
	}
	for _, fld := range fields {
		delete(h.fields, fld)
	}
	f.hashes[key] = h
	return nil
}

func (f *fakeValkeyClient) HScan(_ context.Context, key string, cursor uint64, match string, count int64) (map[string][]byte, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	h, ok := f.hashes[key]
	if !ok {
		return nil, 0, nil
	}
	if !h.expiresAt.IsZero() && time.Now().After(h.expiresAt) {
		delete(f.hashes, key)
		return nil, 0, nil
	}
	if cursor != 0 {
		return nil, 0, nil
	}
	out := make(map[string][]byte, len(h.fields))
	for fld, val := range h.fields {
		if match != "" && match != "*" {
			matched, _ := filepath.Match(match, fld)
			if !matched {
				continue
			}
		}
		cp := make([]byte, len(val))
		copy(cp, val)
		out[fld] = cp
		if count > 0 && int64(len(out)) >= count {
			break
		}
	}
	return out, 0, nil
}

func (f *fakeValkeyClient) Expire(_ context.Context, key string, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	exp := time.Now().Add(ttl)
	if item, ok := f.kv[key]; ok {
		item.expiresAt = exp
		f.kv[key] = item
	}
	if h, ok := f.hashes[key]; ok {
		h.expiresAt = exp
		f.hashes[key] = h
	}
	return nil
}

func (f *fakeValkeyClient) Scan(_ context.Context, cursor uint64, match string, count int64) ([]string, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if cursor != 0 {
		return nil, 0, nil
	}
	now := time.Now()
	var keys []string
	matchKey := func(k string) bool {
		if match == "" || match == "*" {
			return true
		}
		if strings.HasSuffix(match, "*") && strings.Count(match, "*") == 1 {
			return strings.HasPrefix(k, strings.TrimSuffix(match, "*"))
		}
		ok, _ := filepath.Match(match, k)
		return ok
	}
	for k, item := range f.kv {
		if !item.expiresAt.IsZero() && now.After(item.expiresAt) {
			delete(f.kv, k)
			continue
		}
		if matchKey(k) {
			keys = append(keys, k)
		}
	}
	for k, h := range f.hashes {
		if !h.expiresAt.IsZero() && now.After(h.expiresAt) {
			delete(f.hashes, k)
			continue
		}
		if matchKey(k) {
			keys = append(keys, k)
		}
	}
	if count > 0 && int64(len(keys)) > count {
		keys = keys[:count]
	}
	return keys, 0, nil
}

func (f *fakeValkeyClient) Close() {
	f.closed.Store(true)
}

type countingEmbedder struct {
	inner Embedder
	calls atomic.Int64
}

func (c *countingEmbedder) Embed(ctx context.Context, model string, text string) ([]float32, error) {
	c.calls.Add(1)
	return c.inner.Embed(ctx, model, text)
}

func TestInitializeBackend_RequiresRedisConfig(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()

	for _, backend := range []CacheBackend{BackendRedis, BackendMultiTier} {
		t.Run(string(backend)+"_missing_config", func(t *testing.T) {
			mgr, err := NewCacheManager(&CacheConfig{
				Enabled:  true,
				Strategy: StrategyExact,
				Backend:  backend,
			}, nil, logger)
			assert.Error(t, err)
			assert.Nil(t, mgr)
		})
	}
}

func TestValkeyGoClient_WireCommands(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockClient := valkeymock.NewClient(ctrl)
	vc := WrapValkeyClient(mockClient)
	require.NotNil(t, vc)
	ctx := context.Background()

	// SET with whole-second TTL -> EX
	mockClient.EXPECT().Do(ctx, valkeymock.Match("SET", "k1", "v1", "EX", "60")).
		Return(valkeymock.Result(valkeymock.ValkeyString("OK")))
	require.NoError(t, vc.Set(ctx, "k1", []byte("v1"), 60*time.Second))

	// SET with sub-second TTL -> PX
	mockClient.EXPECT().Do(ctx, valkeymock.Match("SET", "k2", "v2", "PX", "250")).
		Return(valkeymock.Result(valkeymock.ValkeyString("OK")))
	require.NoError(t, vc.Set(ctx, "k2", []byte("v2"), 250*time.Millisecond))

	// GET hit
	mockClient.EXPECT().Do(ctx, valkeymock.Match("GET", "k1")).
		Return(valkeymock.Result(valkeymock.ValkeyString("v1")))
	val, found, err := vc.Get(ctx, "k1")
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, []byte("v1"), val)

	// GET miss (valkey.Nil)
	mockClient.EXPECT().Do(ctx, valkeymock.Match("GET", "missing")).
		Return(valkeymock.ErrorResult(valkey.Nil))
	val, found, err = vc.Get(ctx, "missing")
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, val)

	// HSET / EXPIRE / HSCAN / HDEL / SCAN / DEL
	mockClient.EXPECT().Do(ctx, valkeymock.Match("HSET", "h1", "f1", "payload")).
		Return(valkeymock.Result(valkeymock.ValkeyInt64(1)))
	require.NoError(t, vc.HSet(ctx, "h1", "f1", []byte("payload")))

	mockClient.EXPECT().Do(ctx, valkeymock.Match("EXPIRE", "h1", "30")).
		Return(valkeymock.Result(valkeymock.ValkeyInt64(1)))
	require.NoError(t, vc.Expire(ctx, "h1", 30*time.Second))

	mockClient.EXPECT().Do(ctx, valkeymock.Match("HSCAN", "h1", "0", "MATCH", "*", "COUNT", "10")).
		Return(valkeymock.Result(valkeymock.ValkeyArray(
			valkeymock.ValkeyString("0"),
			valkeymock.ValkeyArray(valkeymock.ValkeyString("f1"), valkeymock.ValkeyString("payload")),
		)))
	fields, cursor, err := vc.HScan(ctx, "h1", 0, "*", 10)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), cursor)
	assert.Equal(t, map[string][]byte{"f1": []byte("payload")}, fields)

	mockClient.EXPECT().Do(ctx, valkeymock.Match("HDEL", "h1", "f1")).
		Return(valkeymock.Result(valkeymock.ValkeyInt64(1)))
	require.NoError(t, vc.HDel(ctx, "h1", "f1"))

	mockClient.EXPECT().Do(ctx, valkeymock.Match("SCAN", "0", "MATCH", "ogem:cache:*", "COUNT", "50")).
		Return(valkeymock.Result(valkeymock.ValkeyArray(
			valkeymock.ValkeyString("0"),
			valkeymock.ValkeyArray(valkeymock.ValkeyString("ogem:cache:k1")),
		)))
	keys, nextCur, err := vc.Scan(ctx, 0, "ogem:cache:*", 50)
	require.NoError(t, err)
	assert.Equal(t, uint64(0), nextCur)
	assert.Equal(t, []string{"ogem:cache:k1"}, keys)

	mockClient.EXPECT().Do(ctx, valkeymock.Match("DEL", "k1", "k2")).
		Return(valkeymock.Result(valkeymock.ValkeyInt64(2)))
	require.NoError(t, vc.Del(ctx, "k1", "k2"))
}

func TestBackendRedis_ExactCompressionTTLTenantIsolationAndClear(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	fake := newFakeValkeyClient()

	mgr, err := NewCacheManagerWithValkey(&CacheConfig{
		Enabled:            true,
		Strategy:           StrategyExact,
		Backend:            BackendRedis,
		DefaultTTL:         time.Minute,
		MaxEntries:         100,
		CompressionEnabled: true,
		CompressionLevel:   6,
		EnableMetrics:      false,
	}, fake, nil, logger)
	require.NoError(t, err)
	defer mgr.Stop()

	ctx := context.Background()
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("Explain Go memory model")}},
		},
	}
	resp := &openai.ChatCompletionResponse{
		Id:    "redis-resp-1",
		Model: "gpt-6.2-sol",
		Choices: []openai.Choice{
			{
				Index: 0,
				Message: openai.Message{
					Role:    "assistant",
					Content: &openai.MessageContent{String: stringPtr("Happens-before governs visibility across goroutines.")},
				},
				FinishReason: "stop",
			},
		},
	}

	require.NoError(t, mgr.Store(ctx, req, resp, "tenant-a"))
	// Pure Redis backend should NOT retain unbounded L1 memory entries.
	assert.Empty(t, mgr.memoryCache)

	// Hit from Redis with compressed response cleanly decompressed.
	res, err := mgr.Lookup(ctx, req, "tenant-a")
	require.NoError(t, err)
	assert.True(t, res.Found)
	assert.Equal(t, "redis", res.Source)
	require.NotNil(t, res.Entry)
	require.NotNil(t, res.Entry.Response)
	assert.Equal(t, "redis-resp-1", res.Entry.Response.Id)
	assert.Equal(t, "Happens-before governs visibility across goroutines.", *res.Entry.Response.Choices[0].Message.Content.String)

	// Tenant isolation.
	missOther, err := mgr.Lookup(ctx, req, "tenant-b")
	require.NoError(t, err)
	assert.False(t, missOther.Found)

	// Store for tenant-b, then ClearTenant("tenant-a") leaves tenant-b intact.
	require.NoError(t, mgr.Store(ctx, req, &openai.ChatCompletionResponse{Id: "redis-resp-b"}, "tenant-b"))
	require.NoError(t, mgr.ClearTenant("tenant-a"))

	missA, err := mgr.Lookup(ctx, req, "tenant-a")
	require.NoError(t, err)
	assert.False(t, missA.Found)

	hitB, err := mgr.Lookup(ctx, req, "tenant-b")
	require.NoError(t, err)
	assert.True(t, hitB.Found)
	assert.Equal(t, "redis-resp-b", hitB.Entry.Response.Id)

	// Clear removes everything.
	require.NoError(t, mgr.Clear())
	missB, err := mgr.Lookup(ctx, req, "tenant-b")
	require.NoError(t, err)
	assert.False(t, missB.Found)

	// Short TTL expires cleanly.
	require.NoError(t, mgr.Set(ctx, req, resp, "tenant-a", 15*time.Millisecond))
	time.Sleep(30 * time.Millisecond)
	expired, err := mgr.Lookup(ctx, req, "tenant-a")
	require.NoError(t, err)
	assert.False(t, expired.Found)
}

func TestBackendRedis_SemanticBoundedIndex(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	fake := newFakeValkeyClient()

	mgr, err := NewCacheManagerWithValkey(&CacheConfig{
		Enabled:       true,
		Strategy:      StrategySemantic,
		Backend:       BackendRedis,
		DefaultTTL:    time.Minute,
		EnableMetrics: false,
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.85,
			EmbeddingModel:      "text-embedding-3-small",
			SimilarityAlgorithm: "cosine",
			CacheEmbeddings:     true,
			MaxCandidates:       4,
		},
	}, fake, nil, logger)
	require.NoError(t, err)
	defer mgr.Stop()

	emb := &countingEmbedder{
		inner: &testEmbedder{
			vectors: map[string][]float32{
				"What is Kubernetes?":  {3.0, 4.0, 0.0}, // non-unit norm = 5
				"Explain Kubernetes":   {6.1, 7.9, 0.0}, // nearly parallel -> cosine > 0.999
				"Bake sourdough bread": {0.0, 0.0, 2.0}, // orthogonal -> 0.0
				"Another query 1":      {0.0, 1.0, 1.0},
				"Another query 2":      {0.0, 1.0, 2.0},
				"Another query 3":      {0.0, 1.0, 3.0},
				"Another query 4":      {0.0, 1.0, 4.0},
			},
		},
	}
	mgr.SetEmbedder(emb)

	ctx := context.Background()
	makeReq := func(text string) *openai.ChatCompletionRequest {
		return &openai.ChatCompletionRequest{
			Model: "claude-sonnet-4-6",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: stringPtr(text)}},
			},
		}
	}

	require.NoError(t, mgr.Store(ctx, makeReq("What is Kubernetes?"), &openai.ChatCompletionResponse{Id: "k8s-resp"}, "t1"))

	// Semantic hit via Valkey HSCAN + pre-normalized unit vector dot product.
	hit, err := mgr.Lookup(ctx, makeReq("Explain Kubernetes"), "t1")
	require.NoError(t, err)
	assert.True(t, hit.Found)
	assert.Equal(t, "redis", hit.Source)
	assert.Equal(t, StrategySemantic, hit.Strategy)
	assert.Greater(t, hit.Similarity, 0.99)
	assert.Equal(t, "k8s-resp", hit.Entry.Response.Id)

	// Repeating the same query reuses cached embedding vector (no extra Embedder call).
	callsBefore := emb.calls.Load()
	hit2, err := mgr.Lookup(ctx, makeReq("Explain Kubernetes"), "t1")
	require.NoError(t, err)
	assert.True(t, hit2.Found)
	assert.Equal(t, callsBefore, emb.calls.Load(), "CacheEmbeddings must avoid redundant embedder calls")

	// Dissimilar query misses.
	miss, err := mgr.Lookup(ctx, makeReq("Bake sourdough bread"), "t1")
	require.NoError(t, err)
	assert.False(t, miss.Found)

	// Cross-tenant isolation.
	crossTenant, err := mgr.Lookup(ctx, makeReq("Explain Kubernetes"), "t2")
	require.NoError(t, err)
	assert.False(t, crossTenant.Found)

	// Bounded candidate cap prunes excess semantic index fields cleanly.
	for i, q := range []string{"Another query 1", "Another query 2", "Another query 3", "Another query 4"} {
		require.NoError(t, mgr.Set(ctx, makeReq(q), &openai.ChatCompletionResponse{Id: q}, "t1", time.Duration(i+2)*time.Minute))
	}
	idxKey := mgr.redisSemanticIndexKey("t1", "claude-sonnet-4-6", "")
	fields, _, err := fake.HScan(ctx, idxKey, 0, "*", 100)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(fields), 4, "semantic index hash must stay bounded by MaxCandidates")
}

func TestBackendMultiTier_WriteThroughAndReadThroughPromotion(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	fake := newFakeValkeyClient()

	cfg := &CacheConfig{
		Enabled:       true,
		Strategy:      StrategyHybrid,
		Backend:       BackendMultiTier,
		DefaultTTL:    time.Minute,
		MaxEntries:    100,
		EnableMetrics: false,
		MultiTierConfig: &MultiTierConfig{
			L1Config: &TierConfig{
				Backend:    BackendMemory,
				MaxEntries: 2,
				TTL:        30 * time.Second,
			},
			L2Config: &TierConfig{
				Backend: BackendRedis,
				TTL:     time.Minute,
			},
		},
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.9,
			EmbeddingModel:      "text-embedding-3-small",
			SimilarityAlgorithm: "cosine",
			MaxCandidates:       16,
		},
	}

	// Pod A writes entries through L1 and L2.
	podA, err := NewCacheManagerWithValkey(cfg, fake, nil, logger)
	require.NoError(t, err)
	defer podA.Stop()

	// Pod B shares L2 Valkey with an initially cold L1.
	podB, err := NewCacheManagerWithValkey(cfg, fake, nil, logger)
	require.NoError(t, err)
	defer podB.Stop()

	emb := &testEmbedder{
		vectors: map[string][]float32{
			"hello world":    {1.0, 0.0, 0.0},
			"hi there world": {0.98, 0.199, 0.0}, // cos = 0.98
		},
	}
	podA.SetEmbedder(emb)
	podB.SetEmbedder(emb)

	ctx := context.Background()
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("hello world")}},
		},
	}
	require.NoError(t, podA.Store(ctx, req, &openai.ChatCompletionResponse{Id: "mt-1"}, "t1"))

	// Pod A hits L1 directly.
	hitA, err := podA.Lookup(ctx, req, "t1")
	require.NoError(t, err)
	assert.True(t, hitA.Found)
	assert.Equal(t, "l1", hitA.Source)

	// Pod B initially misses L1, hits L2, and promotes into L1.
	hitB1, err := podB.Lookup(ctx, req, "t1")
	require.NoError(t, err)
	assert.True(t, hitB1.Found)
	assert.Equal(t, "l2", hitB1.Source)
	assert.Equal(t, "mt-1", hitB1.Entry.Response.Id)

	// Second lookup on Pod B now hits L1!
	hitB2, err := podB.Lookup(ctx, req, "t1")
	require.NoError(t, err)
	assert.True(t, hitB2.Found)
	assert.Equal(t, "l1", hitB2.Source)

	// Semantic lookup on Pod B hits L1 promoted semantic index too.
	semReq := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("hi there world")}},
		},
	}
	hitSem, err := podB.Lookup(ctx, semReq, "t1")
	require.NoError(t, err)
	assert.True(t, hitSem.Found)
	assert.Equal(t, "l1", hitSem.Source)
	assert.Equal(t, "mt-1", hitSem.Entry.Response.Id)
}

func TestStreamReplayCache_AllBackendsAndReplayHelper(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	ctx := context.Background()

	req := &openai.ChatCompletionRequest{
		Model: "claude-opus-4-6",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("Stream a haiku")}},
		},
	}
	finish := "stop"
	chunks := []*openai.ChatCompletionStreamResponse{
		{
			Id:      "chunk-1",
			Object:  "chat.completion.chunk",
			Model:   "claude-opus-4-6",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: stringPtr("Autumn ")}}},
		},
		{
			Id:      "chunk-2",
			Object:  "chat.completion.chunk",
			Model:   "claude-opus-4-6",
			Choices: []openai.ChoiceDelta{{Index: 0, Delta: openai.MessageDelta{Content: stringPtr("moonlight")}, FinishReason: &finish}},
		},
	}

	for _, backend := range []CacheBackend{BackendMemory, BackendRedis, BackendMultiTier} {
		t.Run(string(backend), func(t *testing.T) {
			fake := newFakeValkeyClient()
			mgr, err := NewCacheManagerWithValkey(&CacheConfig{
				Enabled:       true,
				Strategy:      StrategyExact,
				Backend:       backend,
				DefaultTTL:    time.Minute,
				MaxEntries:    10,
				EnableMetrics: false,
			}, fake, nil, logger)
			require.NoError(t, err)
			defer mgr.Stop()

			require.NoError(t, mgr.SetStream(ctx, req, chunks, "tenant-stream", time.Minute))

			// Tenant isolation
			_, foundOther, err := mgr.GetStream(ctx, req, "other-tenant")
			require.NoError(t, err)
			assert.False(t, foundOther)

			// Hit in exact order
			got, found, err := mgr.GetStream(ctx, req, "tenant-stream")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, got, 2)
			assert.Equal(t, "Autumn ", *got[0].Choices[0].Delta.Content)
			assert.Equal(t, "moonlight", *got[1].Choices[0].Delta.Content)
			require.NotNil(t, got[1].Choices[0].FinishReason)
			assert.Equal(t, "stop", *got[1].Choices[0].FinishReason)

			// ReplayStream emits chunks in order and closes channels cleanly
			respCh, errCh := ReplayStream(ctx, got, time.Millisecond)
			var replayed []*openai.ChatCompletionStreamResponse
			for ch := range respCh {
				replayed = append(replayed, ch)
			}
			for rErr := range errCh {
				require.NoError(t, rErr)
			}
			require.Len(t, replayed, 2)
			assert.Equal(t, "chunk-1", replayed[0].Id)
			assert.Equal(t, "chunk-2", replayed[1].Id)

			// ReplayStream respects context cancellation
			cancelCtx, cancel := context.WithCancel(ctx)
			cancel()
			cRespCh, _ := ReplayStream(cancelCtx, got, 50*time.Millisecond)
			for range cRespCh {
			}
		})
	}
}

func TestEmbeddingsCache_AllBackendsAndKeyIsolation(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	ctx := context.Background()

	dim256 := int32(256)
	dim512 := int32(512)
	req1 := &openai.EmbeddingRequest{
		Model:      "text-embedding-3-small",
		Input:      []string{"hello", "world"},
		Dimensions: &dim256,
	}
	reqDiffDims := &openai.EmbeddingRequest{
		Model:      "text-embedding-3-small",
		Input:      []string{"hello", "world"},
		Dimensions: &dim512,
	}
	resp1 := &openai.EmbeddingResponse{
		Object: "list",
		Model:  "text-embedding-3-small",
		Data: []openai.EmbeddingObject{
			{Object: "embedding", Index: 0, Embedding: []float32{0.1, 0.2, 0.3}},
			{Object: "embedding", Index: 1, Embedding: []float32{0.4, 0.5, 0.6}},
		},
		Usage: openai.EmbeddingUsage{PromptTokens: 2, TotalTokens: 2},
	}

	for _, backend := range []CacheBackend{BackendMemory, BackendRedis, BackendMultiTier} {
		t.Run(string(backend), func(t *testing.T) {
			fake := newFakeValkeyClient()
			mgr, err := NewCacheManagerWithValkey(&CacheConfig{
				Enabled:       true,
				Strategy:      StrategyExact,
				Backend:       backend,
				DefaultTTL:    time.Minute,
				MaxEntries:    10,
				EnableMetrics: false,
			}, fake, nil, logger)
			require.NoError(t, err)
			defer mgr.Stop()

			require.NoError(t, mgr.SetEmbedding(ctx, req1, resp1, "tenant-emb", time.Minute))

			got, found, err := mgr.GetEmbedding(ctx, req1, "tenant-emb")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, got.Data, 2)
			assert.Equal(t, []float32{0.1, 0.2, 0.3}, got.Data[0].Embedding)

			// Mutating caller's returned slice must not corrupt cached copy.
			got.Data[0].Embedding[0] = 999.0
			gotAgain, found, err := mgr.GetEmbedding(ctx, req1, "tenant-emb")
			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, float32(0.1), gotAgain.Data[0].Embedding[0])

			// Different dimensions or tenant misses.
			_, foundDiffDims, err := mgr.GetEmbedding(ctx, reqDiffDims, "tenant-emb")
			require.NoError(t, err)
			assert.False(t, foundDiffDims)

			_, foundOtherTenant, err := mgr.GetEmbedding(ctx, req1, "tenant-other")
			require.NoError(t, err)
			assert.False(t, foundOtherTenant)
		})
	}
}

func TestNormalizedSimilarityAlgorithms(t *testing.T) {
	uA, nA := normalizeEmbedding([]float32{3, 4})
	uB, nB := normalizeEmbedding([]float32{6, 8})
	uOrtho, nOrtho := normalizeEmbedding([]float32{-4, 3})

	assert.InDelta(t, 5.0, nA, 1e-6)
	assert.InDelta(t, 10.0, nB, 1e-6)
	assert.InDelta(t, 1.0, computeNormalizedSimilarity(uA, nA, uB, nB, "cosine"), 1e-6)
	assert.InDelta(t, 0.0, computeNormalizedSimilarity(uA, nA, uOrtho, nOrtho, "cosine"), 1e-6)
	assert.InDelta(t, 50.0, computeNormalizedSimilarity(uA, nA, uB, nB, "dot_product"), 1e-4)
	// ||(3,4) - (6,8)|| = 5 -> 1 / (1 + 5) = 1/6
	assert.InDelta(t, 1.0/6.0, computeNormalizedSimilarity(uA, nA, uB, nB, "euclidean"), 1e-5)
}

func TestMultiTierCache_ConcurrentStress(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	fake := newFakeValkeyClient()
	mgr, err := NewCacheManagerWithValkey(&CacheConfig{
		Enabled:       true,
		Strategy:      StrategyHybrid,
		Backend:       BackendMultiTier,
		DefaultTTL:    time.Minute,
		MaxEntries:    32,
		EnableMetrics: false,
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.9,
			EmbeddingModel:      "text-embedding-3-small",
			CacheEmbeddings:     true,
			MaxCandidates:       16,
		},
		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.9,
			MaxTokenDistance:         2,
		},
	}, fake, nil, logger)
	require.NoError(t, err)
	defer mgr.Stop()

	mgr.SetEmbedder(&testEmbedder{})
	ctx := context.Background()

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			tenant := "t-concurrent"
			for i := 0; i < 20; i++ {
				req := &openai.ChatCompletionRequest{
					Model: "gpt-6.2-sol",
					Messages: []openai.Message{
						{Role: "user", Content: &openai.MessageContent{String: stringPtr("prompt")}},
					},
				}
				_ = mgr.Store(ctx, req, &openai.ChatCompletionResponse{Id: "r"}, tenant)
				_, _ = mgr.Lookup(ctx, req, tenant)

				_ = mgr.SetStream(ctx, req, []*openai.ChatCompletionStreamResponse{{Id: "c1"}}, tenant, time.Minute)
				_, _, _ = mgr.GetStream(ctx, req, tenant)

				embReq := &openai.EmbeddingRequest{Model: "text-embedding-3-small", Input: []string{"emb"}}
				_ = mgr.SetEmbedding(ctx, embReq, &openai.EmbeddingResponse{Model: "text-embedding-3-small"}, tenant, time.Minute)
				_, _, _ = mgr.GetEmbedding(ctx, embReq, tenant)
			}
		}(g)
	}
	wg.Wait()
}
