package cache

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/yanolja/ogem/openai"
)

// testEmbedder is a deterministic in-memory Embedder used exclusively in unit tests.
type testEmbedder struct {
	vectors map[string][]float32
	err     error
}

func (e *testEmbedder) Embed(_ context.Context, _ string, text string) ([]float32, error) {
	if e.err != nil {
		return nil, e.err
	}
	if vec, ok := e.vectors[text]; ok {
		return vec, nil
	}
	// Deterministic fallback vector for arbitrary test inputs.
	vec := make([]float32, 8)
	for i, r := range text {
		vec[i%len(vec)] += float32((int(r)%13)+1) / 13.0
	}
	var norm float64
	for _, v := range vec {
		norm += float64(v * v)
	}
	norm = math.Sqrt(norm)
	if norm > 0 {
		for i := range vec {
			vec[i] = float32(float64(vec[i]) / norm)
		}
	}
	return vec, nil
}

func TestCacheManager_LookupExact(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:       true,
		Strategy:      StrategyExact,
		Backend:       BackendMemory,
		DefaultTTL:    time.Hour,
		MaxEntries:    100,
		EnableMetrics: false,
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	// Create test request
	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello, world!"),
				},
			},
		},
		Settings: map[string]interface{}{
			"temperature": 0.7,
		},
	}

	// Test lookup when cache is empty
	result, err := manager.lookupExact(cacheReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyExact, result.Strategy)
	assert.Equal(t, "memory", result.Source)

	// Store an entry
	response := &openai.ChatCompletionResponse{
		Id:      "chatcmpl-123",
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   "gemini-3.8-flash",
	}

	err = manager.Store(ctx, &openai.ChatCompletionRequest{
		Model:       cacheReq.Model,
		Messages:    cacheReq.Messages,
		Temperature: float32Ptr(0.7),
	}, response, tenantID)
	require.NoError(t, err)

	// Test lookup with exact match
	result, err = manager.lookupExact(cacheReq, tenantID)
	assert.NoError(t, err)
	assert.True(t, result.Found)
	assert.Equal(t, StrategyExact, result.Strategy)
	assert.Equal(t, 1.0, result.Similarity)
	assert.Equal(t, "memory", result.Source)
	assert.Equal(t, response.Id, result.Entry.Response.Id)

	// Test lookup with different tenant - should not find
	result, err = manager.lookupExact(cacheReq, "different-tenant")
	assert.NoError(t, err)
	assert.False(t, result.Found)

	// Test lookup with slightly different request - should not find
	differentReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello, universe!"),
				},
			},
		},
		Settings: map[string]interface{}{
			"temperature": 0.7,
		},
	}

	result, err = manager.lookupExact(differentReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
}

func TestCacheManager_LookupExact_ExpiredEntry(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:       true,
		Strategy:      StrategyExact,
		Backend:       BackendMemory,
		DefaultTTL:    10 * time.Millisecond, // Very short TTL
		MaxEntries:    100,
		EnableMetrics: false,
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test message"),
				},
			},
		},
	}

	// Store an entry
	response := &openai.ChatCompletionResponse{Id: "test-response"}
	err = manager.Store(ctx, &openai.ChatCompletionRequest{
		Model:    cacheReq.Model,
		Messages: cacheReq.Messages,
	}, response, tenantID)
	require.NoError(t, err)

	// Wait for expiration
	time.Sleep(20 * time.Millisecond)

	// Test lookup with expired entry - should not find
	result, err := manager.lookupExact(cacheReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
}

func TestCacheManager_LookupSemantic(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:         true,
		Strategy:        StrategySemantic,
		Backend:         BackendMemory,
		DefaultTTL:      time.Hour,
		MaxEntries:      100,
		PerTenantLimits: true,
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.8,
			EmbeddingProvider:   "openai",
			EmbeddingModel:      "text-embedding-3-small",
			SimilarityAlgorithm: "cosine",
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	manager.SetEmbedder(&testEmbedder{
		vectors: map[string][]float32{
			"What is artificial intelligence?": {0.9, 0.43589, 0.0},
			"What is AI?":                      {0.92, 0.39192, 0.0}, // cosine similarity > 0.99
			"Unrelated cooking recipe":         {0.0, 0.0, 1.0},      // orthogonal -> 0.0
		},
	})

	ctx := context.Background()
	tenantID := "test-tenant"

	// Create test requests with similar content
	cacheReq1 := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("What is artificial intelligence?"),
				},
			},
		},
	}

	cacheReq2 := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("What is AI?"),
				},
			},
		},
	}

	// Test lookup when cache is empty
	result, err := manager.lookupSemantic(ctx, cacheReq1, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategySemantic, result.Strategy)

	// Store an entry with embedding
	response := &openai.ChatCompletionResponse{
		Id: "semantic-response",
	}

	err = manager.Store(ctx, &openai.ChatCompletionRequest{
		Model:    cacheReq1.Model,
		Messages: cacheReq1.Messages,
	}, response, tenantID)
	require.NoError(t, err)

	// Test semantic lookup with similar content -> deterministic semantic hit!
	result, err = manager.lookupSemantic(ctx, cacheReq2, tenantID)
	assert.NoError(t, err)
	require.NotNil(t, result)
	assert.True(t, result.Found)
	assert.Equal(t, StrategySemantic, result.Strategy)
	assert.GreaterOrEqual(t, result.Similarity, 0.8)
	require.NotNil(t, result.Entry)
	require.NotNil(t, result.Entry.Response)
	assert.Equal(t, "semantic-response", result.Entry.Response.Id)

	// Test semantic lookup with dissimilar content -> miss
	unrelatedReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Unrelated cooking recipe"),
				},
			},
		},
	}
	result, err = manager.lookupSemantic(ctx, unrelatedReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)

	// Test with different model - should not find
	differentModelReq := &CacheRequest{
		Model: "claude-sonnet-5-5",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("What is artificial intelligence?"),
				},
			},
		},
	}

	result, err = manager.lookupSemantic(ctx, differentModelReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)

	// Test tenant isolation
	result, err = manager.lookupSemantic(ctx, cacheReq2, "different-tenant")
	assert.NoError(t, err)
	assert.False(t, result.Found)
}

func TestCacheManager_LookupSemantic_NoEmbedderFallsBackToExact(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:    true,
		Strategy:   StrategySemantic,
		Backend:    BackendMemory,
		DefaultTTL: time.Hour,
		MaxEntries: 100,
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.9,
			EmbeddingModel:      "text-embedding-3-small",
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Exact fallback prompt"),
				},
			},
		},
	}
	resp := &openai.ChatCompletionResponse{Id: "exact-fallback-resp"}
	require.NoError(t, manager.Store(ctx, req, resp, tenantID))

	// Without an embedder, Lookup cleanly falls back to StrategyExact and finds exact hits.
	result, err := manager.Lookup(ctx, req, tenantID)
	require.NoError(t, err)
	assert.True(t, result.Found)
	assert.Equal(t, StrategyExact, result.Strategy)
	require.NotNil(t, result.Entry)
	assert.Equal(t, "exact-fallback-resp", result.Entry.Response.Id)

	// Non-exact prompts do NOT falsely match via simulated embeddings.
	differentReq := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Different prompt"),
				},
			},
		},
	}
	result, err = manager.Lookup(ctx, differentReq, tenantID)
	require.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyExact, result.Strategy)
}

func TestCacheManager_LookupSemantic_EmbeddingError(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:        true,
		Strategy:       StrategySemantic,
		Backend:        BackendMemory,
		DefaultTTL:     time.Hour,
		MaxEntries:     100,
		SemanticConfig: nil, // No semantic config to trigger error
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test message"),
				},
			},
		},
	}

	// Should fall back to exact matching
	result, err := manager.lookupSemantic(ctx, cacheReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyExact, result.Strategy) // Falls back to exact
}

func TestCacheManager_LookupToken(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:         true,
		Strategy:        StrategyToken,
		Backend:         BackendMemory,
		DefaultTTL:      time.Hour,
		MaxEntries:      100,
		PerTenantLimits: true,
		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.8,
			MaxTokenDistance:         3,
			EnableFuzzyMatching:      true,
			NormalizeTokens:          true,
			IgnoreCase:               true,
			RemovePunctuation:        false,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	tenantID := "test-tenant"

	// Create test requests with similar tokens
	cacheReq1 := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello world how are you"),
				},
			},
		},
	}

	cacheReq2 := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello world how are you today"),
				},
			},
		},
	}

	// Test lookup when cache is empty
	result, err := manager.lookupToken(cacheReq1, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyToken, result.Strategy)

	// Store an entry
	response := &openai.ChatCompletionResponse{
		Id: "token-response",
	}

	err = manager.Store(context.Background(), &openai.ChatCompletionRequest{
		Model:    cacheReq1.Model,
		Messages: cacheReq1.Messages,
	}, response, tenantID)
	require.NoError(t, err)

	// Test token-based lookup with similar content
	result, err = manager.lookupToken(cacheReq2, tenantID)
	assert.NoError(t, err)
	// With high similarity threshold and similar tokens, should find a match
	if result.Found {
		assert.Greater(t, result.Similarity, 0.0)
		assert.Equal(t, StrategyToken, result.Strategy)
	}

	// Test with different model - should not find
	differentModelReq := &CacheRequest{
		Model:    "claude-sonnet-5-5",
		Messages: cacheReq1.Messages,
	}

	result, err = manager.lookupToken(differentModelReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)

	// Test tenant isolation
	result, err = manager.lookupToken(cacheReq2, "different-tenant")
	assert.NoError(t, err)
	assert.False(t, result.Found)
}

func TestCacheManager_LookupHybrid(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:    true,
		Strategy:   StrategyHybrid,
		Backend:    BackendMemory,
		DefaultTTL: time.Hour,
		MaxEntries: 100,
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.9,
		},
		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.8,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test hybrid caching"),
				},
			},
		},
	}

	// Test lookup when cache is empty
	result, err := manager.lookupHybrid(ctx, cacheReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyHybrid, result.Strategy)

	// Store an entry
	response := &openai.ChatCompletionResponse{
		Id: "hybrid-response",
	}

	err = manager.Store(ctx, &openai.ChatCompletionRequest{
		Model:    cacheReq.Model,
		Messages: cacheReq.Messages,
	}, response, tenantID)
	require.NoError(t, err)

	// Test exact match (should find via exact matching first)
	result, err = manager.lookupHybrid(ctx, cacheReq, tenantID)
	assert.NoError(t, err)
	assert.True(t, result.Found)
	assert.Equal(t, StrategyHybrid, result.Strategy)
	assert.Equal(t, 1.0, result.Similarity) // Exact match

	// Test with similar content (would use semantic/token fallback)
	similarReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test hybrid caching system"),
				},
			},
		},
	}

	result, err = manager.lookupHybrid(ctx, similarReq, tenantID)
	assert.NoError(t, err)
	// May or may not find depending on similarity thresholds
	if result.Found {
		assert.Equal(t, StrategyHybrid, result.Strategy)
	}
}

func TestCacheManager_LookupHybrid_NoSemanticConfig(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:        true,
		Strategy:       StrategyHybrid,
		Backend:        BackendMemory,
		DefaultTTL:     time.Hour,
		MaxEntries:     100,
		SemanticConfig: nil, // No semantic config
		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.8,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()
	tenantID := "test-tenant"

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test message"),
				},
			},
		},
	}

	// Should skip semantic and try token matching
	result, err := manager.lookupHybrid(ctx, cacheReq, tenantID)
	assert.NoError(t, err)
	assert.False(t, result.Found)
	assert.Equal(t, StrategyHybrid, result.Strategy)
}

func TestCacheManager_GenerateEmbedding(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		SemanticConfig: &SemanticConfig{
			SimilarityThreshold: 0.9,
			EmbeddingProvider:   "openai",
			EmbeddingModel:      "text-embedding-3-small",
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	ctx := context.Background()

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello, world!"),
				},
			},
		},
	}

	// Without embedder configured, generateEmbedding fails explicitly.
	embedding, err := manager.generateEmbedding(ctx, cacheReq)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "semantic cache embedder not configured")
	assert.Nil(t, embedding)

	// Configure deterministic test embedder.
	manager.SetEmbedder(&testEmbedder{
		vectors: map[string][]float32{
			"Hello, world!": {0.6, 0.8, 0.0},
		},
	})

	embedding, err = manager.generateEmbedding(ctx, cacheReq)
	assert.NoError(t, err)
	assert.Equal(t, []float32{0.6, 0.8, 0.0}, embedding)

	// Embedder returning error propagates cleanly.
	manager.SetEmbedder(&testEmbedder{err: errors.New("upstream unavailable")})
	embedding, err = manager.generateEmbedding(ctx, cacheReq)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "upstream unavailable")
	assert.Nil(t, embedding)

	// Embedder returning empty slice is rejected.
	manager.SetEmbedder(&testEmbedder{
		vectors: map[string][]float32{
			"Hello, world!": {},
		},
	})
	embedding, err = manager.generateEmbedding(ctx, cacheReq)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty embedding")
	assert.Nil(t, embedding)

	// Test with empty content
	manager.SetEmbedder(&testEmbedder{})
	emptyReq := &CacheRequest{
		Model:    "gemini-3.8-flash",
		Messages: []openai.Message{},
	}

	embedding, err = manager.generateEmbedding(ctx, emptyReq)
	assert.Error(t, err)
	assert.Nil(t, embedding)

	// Test with no semantic config
	manager.config.SemanticConfig = nil
	embedding, err = manager.generateEmbedding(ctx, cacheReq)
	assert.Error(t, err)
	assert.Nil(t, embedding)
}

func TestCacheManager_SetEmbedder_NilReceiverSafe(t *testing.T) {
	var nilMgr *CacheManager
	assert.NotPanics(t, func() {
		nilMgr.SetEmbedder(&testEmbedder{})
	})
}

func TestCacheManager_CalculateCosineSimilarity(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestCacheManager(t, logger)
	defer manager.Stop()

	// Test identical vectors
	vec1 := []float32{1.0, 0.0, 0.0}
	vec2 := []float32{1.0, 0.0, 0.0}
	similarity := manager.calculateCosineSimilarity(vec1, vec2)
	assert.InDelta(t, 1.0, similarity, 0.001)

	// Test orthogonal vectors
	vec3 := []float32{0.0, 1.0, 0.0}
	similarity = manager.calculateCosineSimilarity(vec1, vec3)
	assert.InDelta(t, 0.0, similarity, 0.001)

	// Test opposite vectors
	vec4 := []float32{-1.0, 0.0, 0.0}
	similarity = manager.calculateCosineSimilarity(vec1, vec4)
	assert.InDelta(t, -1.0, similarity, 0.001)

	// Test different length vectors
	vec5 := []float32{1.0, 0.0}
	similarity = manager.calculateCosineSimilarity(vec1, vec5)
	assert.Equal(t, 0.0, similarity)

	// Test zero vectors
	vec6 := []float32{0.0, 0.0, 0.0}
	similarity = manager.calculateCosineSimilarity(vec1, vec6)
	assert.Equal(t, 0.0, similarity)
}

func TestCacheManager_ExtractTokens(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		TokenConfig: &TokenConfig{
			NormalizeTokens:   true,
			IgnoreCase:        true,
			RemovePunctuation: false,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	// Test with string content
	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello World! How are you?"),
				},
			},
		},
	}

	tokens := manager.extractTokens(cacheReq)
	expected := []string{"hello", "world!", "how", "are", "you?"}
	assert.Equal(t, expected, tokens)

	// Test with punctuation removal
	manager.config.TokenConfig.RemovePunctuation = true
	tokens = manager.extractTokens(cacheReq)
	expected = []string{"hello", "world", "how", "are", "you"}
	assert.Equal(t, expected, tokens)

	// Test with case sensitivity
	manager.config.TokenConfig.IgnoreCase = false
	cacheReq.Messages[0].Content.String = stringPtr("Hello WORLD")
	tokens = manager.extractTokens(cacheReq)
	expected = []string{"Hello", "WORLD"}
	assert.Equal(t, expected, tokens)

	// Test with empty content
	cacheReq.Messages = []openai.Message{}
	tokens = manager.extractTokens(cacheReq)
	assert.Empty(t, tokens)
}

func TestCacheManager_CalculateTokenSimilarity(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		TokenConfig: &TokenConfig{
			EnableFuzzyMatching: false,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	// Test identical token sets
	tokens1 := []string{"hello", "world"}
	tokens2 := []string{"hello", "world"}
	similarity := manager.calculateTokenSimilarity(tokens1, tokens2)
	assert.Equal(t, 1.0, similarity)

	// Test completely different token sets
	tokens3 := []string{"foo", "bar"}
	similarity = manager.calculateTokenSimilarity(tokens1, tokens3)
	assert.Equal(t, 0.0, similarity)

	// Test partial overlap
	tokens4 := []string{"hello", "universe"}
	similarity = manager.calculateTokenSimilarity(tokens1, tokens4)
	assert.InDelta(t, 0.333, similarity, 0.001)

	// Test empty token sets
	tokens5 := []string{}
	tokens6 := []string{}
	similarity = manager.calculateTokenSimilarity(tokens5, tokens6)
	assert.Equal(t, 1.0, similarity)

	// Test one empty set
	similarity = manager.calculateTokenSimilarity(tokens1, tokens5)
	assert.Equal(t, 0.0, similarity)

	// Test with fuzzy matching enabled
	manager.config.TokenConfig.EnableFuzzyMatching = true
	manager.config.TokenConfig.MaxTokenDistance = 2
	tokens7 := []string{"helo", "world"} // "helo" is close to "hello"
	similarity = manager.calculateTokenSimilarity(tokens1, tokens7)
	assert.InDelta(t, 0.383, similarity, 0.01)
}

func TestCacheManager_EditDistance(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestCacheManager(t, logger)
	defer manager.Stop()

	// Test identical strings
	distance := manager.editDistance("hello", "hello")
	assert.Equal(t, 0, distance)

	// Test one character difference
	distance = manager.editDistance("hello", "helo")
	assert.Equal(t, 1, distance)

	// Test insertion
	distance = manager.editDistance("hello", "helllo")
	assert.Equal(t, 1, distance)

	// Test deletion
	distance = manager.editDistance("hello", "hllo")
	assert.Equal(t, 1, distance)

	// Test substitution
	distance = manager.editDistance("hello", "hallo")
	assert.Equal(t, 1, distance)

	// Test completely different strings
	distance = manager.editDistance("hello", "world")
	assert.Equal(t, 4, distance)

	// Test empty strings
	distance = manager.editDistance("", "")
	assert.Equal(t, 0, distance)

	// Test one empty string
	distance = manager.editDistance("hello", "")
	assert.Equal(t, 5, distance)

	distance = manager.editDistance("", "world")
	assert.Equal(t, 5, distance)
}

func TestCacheManager_UpdateEntryAccess(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestCacheManager(t, logger)
	defer manager.Stop()

	// Create test entry
	entry := &CacheEntry{
		Key:         "test-key",
		AccessCount: 0,
		LastAccess:  time.Now().Add(-time.Hour),
	}

	// Store entry in cache
	manager.memoryCache[entry.Key] = entry
	manager.accessOrder.touch(entry.Key)

	originalTime := entry.LastAccess
	originalCount := entry.AccessCount

	// Update access
	manager.updateEntryAccess(entry)

	// Verify access count and time updated
	assert.Equal(t, originalCount+1, entry.AccessCount)
	assert.True(t, entry.LastAccess.After(originalTime))

	// Verify entry moved to end of access order (most recently used)
	require.NotNil(t, manager.accessOrder.back())
	assert.Equal(t, entry.Key, manager.accessOrder.back().Value)
}

func TestCacheManager_StoreEntry(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:       true,
		Strategy:      StrategyExact,
		Backend:       BackendMemory,
		DefaultTTL:    time.Hour,
		MaxEntries:    2, // Small limit for testing
		EnableMetrics: false,
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	// Store first entry
	entry1 := &CacheEntry{
		Key:       "key1",
		Response:  &openai.ChatCompletionResponse{Id: "response1"},
		ExpiresAt: time.Now().Add(time.Hour),
	}

	err = manager.storeEntry(entry1)
	assert.NoError(t, err)
	assert.Equal(t, 1, len(manager.memoryCache))
	assert.Contains(t, manager.memoryCache, "key1")

	// Store second entry
	entry2 := &CacheEntry{
		Key:       "key2",
		Response:  &openai.ChatCompletionResponse{Id: "response2"},
		ExpiresAt: time.Now().Add(time.Hour),
	}

	err = manager.storeEntry(entry2)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(manager.memoryCache))

	// Store third entry (should evict first entry due to MaxEntries limit)
	entry3 := &CacheEntry{
		Key:       "key3",
		Response:  &openai.ChatCompletionResponse{Id: "response3"},
		ExpiresAt: time.Now().Add(time.Hour),
	}

	err = manager.storeEntry(entry3)
	assert.NoError(t, err)
	assert.Equal(t, 2, len(manager.memoryCache))       // Still at limit
	assert.NotContains(t, manager.memoryCache, "key1") // First entry evicted
	assert.Contains(t, manager.memoryCache, "key2")
	assert.Contains(t, manager.memoryCache, "key3")
}

func TestCacheManager_CompressAndDecompressEntry(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Enabled:            true,
		Strategy:           StrategyExact,
		Backend:            BackendMemory,
		DefaultTTL:         time.Hour,
		MaxEntries:         100,
		CompressionEnabled: true,
		CompressionLevel:   6,
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	longText := strings.Repeat("This is a repeatable completion response payload for gzip compression testing. ", 40)
	entry := &CacheEntry{
		Key: "test-key",
		Response: &openai.ChatCompletionResponse{
			Id:     "test-response",
			Object: "chat.completion",
			Model:  "gemini-3.8-flash",
			Choices: []openai.Choice{
				{
					Index: 0,
					Message: openai.Message{
						Role: "assistant",
						Content: &openai.MessageContent{
							String: stringPtr(longText),
						},
					},
					FinishReason: "stop",
				},
			},
		},
	}

	err = manager.compressEntry(entry)
	require.NoError(t, err)
	assert.True(t, entry.Compressed)
	assert.Greater(t, entry.OriginalSize, int64(0))
	assert.Greater(t, entry.CompressedSize, int64(0))
	assert.Less(t, entry.CompressedSize, entry.OriginalSize)
	assert.NotEmpty(t, entry.CompressedData)
	assert.Nil(t, entry.Response)

	// Decompress and verify exact round-trip fidelity.
	decompressed, err := manager.decompressEntry(entry)
	require.NoError(t, err)
	require.NotNil(t, decompressed)
	assert.Equal(t, "test-response", decompressed.Id)
	require.Len(t, decompressed.Choices, 1)
	assert.Equal(t, longText, *decompressed.Choices[0].Message.Content.String)

	// End-to-end Store + Lookup with compression enabled returns decompressed response.
	ctx := context.Background()
	req := &openai.ChatCompletionRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{Role: "user", Content: &openai.MessageContent{String: stringPtr("compress me")}},
		},
	}
	origResp := &openai.ChatCompletionResponse{
		Id:    "compressed-roundtrip",
		Model: "gpt-6.2-sol",
		Choices: []openai.Choice{
			{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr(longText)}}},
		},
	}
	require.NoError(t, manager.Store(ctx, req, origResp, "tenant-a"))
	res, err := manager.Lookup(ctx, req, "tenant-a")
	require.NoError(t, err)
	assert.True(t, res.Found)
	require.NotNil(t, res.Entry)
	require.NotNil(t, res.Entry.Response)
	assert.Equal(t, "compressed-roundtrip", res.Entry.Response.Id)
	assert.Equal(t, longText, *res.Entry.Response.Choices[0].Message.Content.String)

	// Guard against gzip bombs exceeding maxDecompressedEntryBytes (32 MiB).
	var bombBuf bytes.Buffer
	gw := gzip.NewWriter(&bombBuf)
	zeros := make([]byte, 1<<20) // 1 MiB chunk of zeros compresses to ~1 KiB
	for i := 0; i < 33; i++ {
		_, writeErr := gw.Write(zeros)
		require.NoError(t, writeErr)
	}
	require.NoError(t, gw.Close())

	bombEntry := &CacheEntry{
		Key:            "bomb-key",
		Compressed:     true,
		CompressedData: bombBuf.Bytes(),
	}
	_, err = manager.decompressEntry(bombEntry)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds maximum allowed size")

	// Reject corrupt gzip bytes.
	corruptEntry := &CacheEntry{
		Key:            "corrupt-key",
		Compressed:     true,
		CompressedData: []byte("not-a-gzip-stream"),
	}
	_, err = manager.decompressEntry(corruptEntry)
	require.Error(t, err)

	// Reject nil / empty compressed entry.
	_, err = manager.decompressEntry(nil)
	require.Error(t, err)
	_, err = manager.decompressEntry(&CacheEntry{Compressed: true})
	require.Error(t, err)

	// Test with compression disabled
	manager.config.CompressionEnabled = false
	entry2 := &CacheEntry{
		Key: "test-key-2",
		Response: &openai.ChatCompletionResponse{
			Id: "test-response-2",
		},
	}

	err = manager.compressEntry(entry2)
	assert.NoError(t, err)
	assert.False(t, entry2.Compressed)
	assert.Equal(t, int64(0), entry2.OriginalSize)

	plainResp, err := manager.decompressEntry(entry2)
	require.NoError(t, err)
	assert.Equal(t, "test-response-2", plainResp.Id)
}

func TestCacheManager_UpdateLookupStats(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		PerTenantLimits: true,
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	tenantID := "test-tenant"

	// Test hit
	result := &CacheLookupResult{
		Found:    true,
		Strategy: StrategyExact,
	}

	manager.updateLookupStats(result, tenantID)

	stats := manager.GetStats()
	assert.Equal(t, int64(1), stats.Hits)
	assert.Equal(t, int64(0), stats.Misses)
	assert.Equal(t, int64(1), stats.ExactHits)
	assert.Contains(t, stats.TenantStats, tenantID)
	assert.Equal(t, int64(1), stats.TenantStats[tenantID].Hits)

	// Test miss
	result = &CacheLookupResult{
		Found:    false,
		Strategy: StrategyToken,
	}

	manager.updateLookupStats(result, tenantID)

	stats = manager.GetStats()
	assert.Equal(t, int64(1), stats.Hits)
	assert.Equal(t, int64(1), stats.Misses)
	assert.Equal(t, int64(1), stats.TenantStats[tenantID].Misses)
	assert.Equal(t, 0.5, stats.TenantStats[tenantID].HitRate)

	// Test semantic hit
	result = &CacheLookupResult{
		Found:    true,
		Strategy: StrategySemantic,
	}

	manager.updateLookupStats(result, tenantID)

	stats = manager.GetStats()
	assert.Equal(t, int64(2), stats.Hits)
	assert.Equal(t, int64(1), stats.SemanticHits)
}

func TestCacheManager_UpdateAdaptiveLearning(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	config := &CacheConfig{
		Strategy: StrategyAdaptive,
		AdaptiveConfig: &AdaptiveConfig{
			EnablePatternDetection: true,
			TuningInterval:         30 * time.Minute,
		},
	}

	manager, err := NewCacheManager(config, nil, logger)
	require.NoError(t, err)
	defer manager.Stop()

	result := &CacheLookupResult{
		Found:    true,
		Strategy: StrategyExact,
	}

	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Test message"),
				},
			},
		},
	}

	tenantID := "test-tenant"

	originalSampleCount := manager.adaptiveState.SampleCount

	manager.updateAdaptiveLearning(result, cacheReq, tenantID)

	// Verify sample count increased
	assert.Equal(t, originalSampleCount+1, manager.adaptiveState.SampleCount)

	// Verify pattern detection updated
	assert.Equal(t, int64(1), manager.adaptiveState.PatternDetection.CommonModels["gpt-6.2-sol"])
	assert.Equal(t, int64(1), manager.adaptiveState.PatternDetection.UserPatterns[tenantID])
	assert.Greater(t, len(manager.adaptiveState.PatternDetection.QueryLength), 0)

	// Test with pattern detection disabled
	manager.config.AdaptiveConfig.EnablePatternDetection = false
	originalSampleCount = manager.adaptiveState.SampleCount

	manager.updateAdaptiveLearning(result, cacheReq, tenantID)

	// Should still increment sample count
	assert.Equal(t, originalSampleCount+1, manager.adaptiveState.SampleCount)
}

func TestCacheManager_EstimateQueryLength(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestCacheManager(t, logger)
	defer manager.Stop()

	// Test with string content
	cacheReq := &CacheRequest{
		Model: "gpt-6.2-sol",
		Messages: []openai.Message{
			{
				Role: "user",
				Content: &openai.MessageContent{
					String: stringPtr("Hello, world!"),
				},
			},
		},
	}

	length := manager.estimateQueryLength(cacheReq)
	assert.Equal(t, 13, length) // "Hello, world!" is 13 characters

	// Test with multiple messages
	cacheReq.Messages = append(cacheReq.Messages, openai.Message{
		Role: "assistant",
		Content: &openai.MessageContent{
			String: stringPtr("Hi there!"),
		},
	})

	length = manager.estimateQueryLength(cacheReq)
	assert.Equal(t, 22, length) // 13 + 9 characters

	// Test with empty content
	cacheReq.Messages = []openai.Message{}
	length = manager.estimateQueryLength(cacheReq)
	assert.Equal(t, 0, length)
}

func TestCacheManager_EditDistanceWithinEquivalenceAndLongStrings(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	manager := createTestCacheManager(t, logger)
	defer manager.Stop()

	longA := strings.Repeat("abcdefghij", 8) // 80 bytes (> 64-byte stack buffer)
	longB := longA[:40] + "XYZ" + longA[43:] // distance 3
	longC := longA + "1234567"               // distance 7

	pairs := [][2]string{
		{"", ""},
		{"hello", ""},
		{"", "world"},
		{"hello", "hello"},
		{"hello", "helo"},
		{"kitten", "sitting"},
		{"flaw", "lawn"},
		{longA, longA},
		{longA, longB},
		{longA, longC},
	}

	for _, p := range pairs {
		exact := manager.editDistance(p[0], p[1])
		for maxDist := -1; maxDist <= exact+2; maxDist++ {
			want := maxDist >= 0 && exact <= maxDist
			got := editDistanceWithin(p[0], p[1], maxDist)
			assert.Equal(t, want, got, "pair=(%q,%q) exact=%d maxDist=%d", p[0], p[1], exact, maxDist)
		}
	}
}

func TestCacheManager_PrecomputedTokensAndConcurrentPooledGzipAndLRU(t *testing.T) {
	logger := zaptest.NewLogger(t).Sugar()
	cfg := &CacheConfig{
		Enabled:            true,
		Strategy:           StrategyToken,
		Backend:            BackendMemory,
		DefaultTTL:         time.Hour,
		MaxEntries:         3,
		CompressionEnabled: true,
		CompressionLevel:   gzip.DefaultCompression,
		PerTenantLimits:    true,
		TokenConfig: &TokenConfig{
			TokenSimilarityThreshold: 0.75,
			MaxTokenDistance:         2,
			EnableFuzzyMatching:      true,
			NormalizeTokens:          true,
			IgnoreCase:               true,
			RemovePunctuation:        true,
		},
	}

	mgr, err := NewCacheManager(cfg, nil, logger)
	require.NoError(t, err)
	defer mgr.Stop()

	ctx := context.Background()
	makeReq := func(text string) *openai.ChatCompletionRequest {
		return &openai.ChatCompletionRequest{
			Model: "gpt-5.4",
			Messages: []openai.Message{
				{Role: "user", Content: &openai.MessageContent{String: stringPtr(text)}},
			},
		}
	}
	makeResp := func(id string) *openai.ChatCompletionResponse {
		return &openai.ChatCompletionResponse{
			Id: id,
			Choices: []openai.Choice{
				{Message: openai.Message{Role: "assistant", Content: &openai.MessageContent{String: stringPtr(strings.Repeat("payload-"+id+" ", 40))}}},
			},
		}
	}

	// Store 3 entries -> verify Tokens precomputed on insert.
	require.NoError(t, mgr.Store(ctx, makeReq("alpha beta gamma delta"), makeResp("r1"), "t1"))
	require.NoError(t, mgr.Store(ctx, makeReq("one two three four"), makeResp("r2"), "t1"))
	require.NoError(t, mgr.Store(ctx, makeReq("red green blue yellow"), makeResp("r3"), "t1"))

	mgr.mutex.RLock()
	for _, entry := range mgr.memoryCache {
		assert.NotEmpty(t, entry.Tokens, "Tokens must be precomputed at insert time")
		assert.NotEmpty(t, entry.tokenSet, "tokenSet must be precomputed at insert time")
		assert.True(t, entry.Compressed)
	}
	mgr.mutex.RUnlock()

	// Access entry 1 ("alpha beta gamma delta") so it becomes MRU; entry 2 becomes LRU.
	res, err := mgr.Lookup(ctx, makeReq("alpha beta gamma delta!"), "t1")
	require.NoError(t, err)
	require.True(t, res.Found)
	assert.Equal(t, "r1", res.Entry.Response.Id)

	// Storing a 4th entry must evict entry 2 ("one two three four"), keeping entry 1 & 3 & 4!
	require.NoError(t, mgr.Store(ctx, makeReq("cat dog bird fish"), makeResp("r4"), "t1"))
	resEvicted, err := mgr.Lookup(ctx, makeReq("one two three four"), "t1")
	require.NoError(t, err)
	assert.False(t, resEvicted.Found, "least-recently-used entry 2 must have been evicted in O(1)")

	resKept, err := mgr.Lookup(ctx, makeReq("alpha beta gamma delta"), "t1")
	require.NoError(t, err)
	assert.True(t, resKept.Found, "recently accessed entry 1 must survive eviction")

	// Concurrent pooled gzip compression/decompression + lock-free atomic stats race check.
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				req := makeReq(fmt.Sprintf("concurrent prompt %d %d alpha beta", id, i%3))
				_ = mgr.Store(ctx, req, makeResp(fmt.Sprintf("c-%d-%d", id, i)), fmt.Sprintf("tenant-%d", id%2))
				_, _ = mgr.Lookup(ctx, req, fmt.Sprintf("tenant-%d", id%2))
				_, _ = mgr.Lookup(ctx, makeReq("completely unrelated miss query xyz"), fmt.Sprintf("tenant-%d", id%2))
			}
		}(g)
	}
	wg.Wait()

	stats := mgr.GetStats()
	assert.Greater(t, stats.Hits, int64(0))
	assert.Greater(t, stats.Misses, int64(0))
	assert.Greater(t, stats.Stores, int64(0))
}

// Helper functions are defined in cache_test.go
