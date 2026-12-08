package cache

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/yanolja/ogem/openai"
)

const maxDecompressedEntryBytes int64 = 32 << 20 // 32 MiB gzip bomb protection

// lookupExact performs exact cache matching
func (cm *CacheManager) lookupExact(req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	key := cm.generateCacheKey(req, tenantID)
	if key == "" {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyExact,
			Source:   "memory",
		}, nil
	}

	cm.mutex.RLock()
	entry, exists := cm.memoryCache[key]
	valid := exists && entry.TenantID == tenantID && !time.Now().After(entry.ExpiresAt)
	cm.mutex.RUnlock()

	if !valid {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyExact,
			Source:   "memory",
		}, nil
	}

	// Update access tracking
	cm.updateEntryAccess(entry)

	materialized, err := cm.materializeEntry(entry)
	if err != nil {
		return nil, err
	}

	return &CacheLookupResult{
		Found:      true,
		Entry:      materialized,
		Strategy:   StrategyExact,
		Similarity: 1.0,
		Source:     "memory",
	}, nil
}

// lookupSemantic performs semantic similarity-based cache matching
func (cm *CacheManager) lookupSemantic(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	// Generate embedding for the request
	reqEmbedding, err := cm.generateEmbedding(ctx, req)
	if err != nil {
		if cm.logger != nil {
			cm.logger.Warnw("Failed to generate embedding for semantic lookup", "error", err)
		}
		// Fall back to exact matching
		return cm.lookupExact(req, tenantID)
	}

	cm.mutex.RLock()
	if cm.config == nil || cm.config.SemanticConfig == nil {
		cm.mutex.RUnlock()
		return cm.lookupExact(req, tenantID)
	}

	var bestMatch *CacheEntry
	var bestSimilarity float64
	threshold := cm.config.SemanticConfig.SimilarityThreshold
	now := time.Now()

	// Search through cached entries for semantic matches
	for _, entry := range cm.memoryCache {
		// Enforce tenant isolation unconditionally regardless of PerTenantLimits.
		if entry.TenantID != tenantID {
			continue
		}

		// Skip expired entries
		if now.After(entry.ExpiresAt) {
			continue
		}

		// Skip entries without embeddings
		if len(entry.Embedding) == 0 {
			continue
		}

		// Skip entries with different models or policy versions
		if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
			continue
		}

		// Calculate semantic similarity
		similarity := cm.calculateCosineSimilarity(reqEmbedding, entry.Embedding)

		if similarity >= threshold && similarity > bestSimilarity {
			bestSimilarity = similarity
			bestMatch = entry
		}
	}
	cm.mutex.RUnlock()

	if bestMatch == nil {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategySemantic,
			Source:   "memory",
		}, nil
	}

	// Update access tracking
	cm.updateEntryAccess(bestMatch)

	materialized, err := cm.materializeEntry(bestMatch)
	if err != nil {
		return nil, err
	}

	return &CacheLookupResult{
		Found:      true,
		Entry:      materialized,
		Strategy:   StrategySemantic,
		Similarity: bestSimilarity,
		Source:     "memory",
	}, nil
}

// lookupToken performs token-based fuzzy cache matching
func (cm *CacheManager) lookupToken(req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	cm.mutex.RLock()
	if cm.config == nil || cm.config.TokenConfig == nil {
		cm.mutex.RUnlock()
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyToken,
			Source:   "memory",
		}, nil
	}

	var bestMatch *CacheEntry
	var bestSimilarity float64
	threshold := cm.config.TokenConfig.TokenSimilarityThreshold
	now := time.Now()

	// Extract normalized tokens from the request
	reqTokens := cm.extractTokensLocked(req, cm.config.TokenConfig)

	for _, entry := range cm.memoryCache {
		// Enforce tenant isolation unconditionally regardless of PerTenantLimits.
		if entry.TenantID != tenantID {
			continue
		}

		// Skip expired entries
		if now.After(entry.ExpiresAt) {
			continue
		}

		// Skip entries with different models or policy versions
		if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
			continue
		}

		// Extract tokens from cached entry
		entryTokens := cm.extractTokensLocked(entry.Request, cm.config.TokenConfig)

		// Calculate token similarity
		similarity := cm.calculateTokenSimilarityWithConfig(reqTokens, entryTokens, cm.config.TokenConfig)

		if similarity >= threshold && similarity > bestSimilarity {
			bestSimilarity = similarity
			bestMatch = entry
		}
	}
	cm.mutex.RUnlock()

	if bestMatch == nil {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyToken,
			Source:   "memory",
		}, nil
	}

	// Update access tracking
	cm.updateEntryAccess(bestMatch)

	materialized, err := cm.materializeEntry(bestMatch)
	if err != nil {
		return nil, err
	}

	return &CacheLookupResult{
		Found:      true,
		Entry:      materialized,
		Strategy:   StrategyToken,
		Similarity: bestSimilarity,
		Source:     "memory",
	}, nil
}

// lookupHybrid combines multiple caching strategies
func (cm *CacheManager) lookupHybrid(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	// Try exact match first (fastest)
	if result, err := cm.lookupExact(req, tenantID); err == nil && result.Found {
		result.Strategy = StrategyHybrid
		return result, nil
	}

	cfg := cm.getConfig()

	// Try semantic matching if configured and an embedder is registered
	if cfg != nil && cfg.SemanticConfig != nil && cm.getEmbedder() != nil {
		if result, err := cm.lookupSemantic(ctx, req, tenantID); err == nil && result.Found {
			result.Strategy = StrategyHybrid
			return result, nil
		}
	}

	// Try token-based matching as fallback
	if cfg != nil && cfg.TokenConfig != nil {
		if result, err := cm.lookupToken(req, tenantID); err == nil && result.Found {
			result.Strategy = StrategyHybrid
			return result, nil
		}
	}

	return &CacheLookupResult{
		Found:    false,
		Strategy: StrategyHybrid,
		Source:   "memory",
	}, nil
}

// generateEmbedding creates an embedding for semantic caching using the configured Embedder.
// When no Embedder is configured, it fails explicitly so semantic lookups fall back safely to exact matching.
func (cm *CacheManager) generateEmbedding(ctx context.Context, req *CacheRequest) ([]float32, error) {
	cfg := cm.getConfig()
	if cfg == nil || cfg.SemanticConfig == nil {
		return nil, fmt.Errorf("semantic config not available")
	}

	embedder := cm.getEmbedder()
	if embedder == nil {
		return nil, fmt.Errorf("semantic cache embedder not configured")
	}

	// Extract text content from messages
	var textContent strings.Builder
	for _, message := range req.Messages {
		if message.Content != nil {
			if message.Content.String != nil {
				textContent.WriteString(*message.Content.String)
				textContent.WriteString(" ")
			} else if message.Content.Parts != nil {
				for _, part := range message.Content.Parts {
					if part.HasText() {
						textContent.WriteString(part.GetText())
						textContent.WriteString(" ")
					}
				}
			}
		}
	}

	text := strings.TrimSpace(textContent.String())
	if text == "" {
		return nil, fmt.Errorf("no text content found for embedding")
	}

	model := cfg.SemanticConfig.EmbeddingModel
	if model == "" {
		model = req.Model
	}

	embedding, err := embedder.Embed(ctx, model, text)
	if err != nil {
		return nil, fmt.Errorf("failed to compute semantic embedding: %w", err)
	}
	if len(embedding) == 0 {
		return nil, fmt.Errorf("embedder returned empty embedding")
	}

	return embedding, nil
}

// calculateCosineSimilarity computes cosine similarity between two embeddings
func (cm *CacheManager) calculateCosineSimilarity(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0.0
	}

	var dotProduct, normA, normB float64

	for i := range a {
		dotProduct += float64(a[i] * b[i])
		normA += float64(a[i] * a[i])
		normB += float64(b[i] * b[i])
	}

	if normA == 0 || normB == 0 {
		return 0.0
	}

	return dotProduct / (math.Sqrt(normA) * math.Sqrt(normB))
}

// extractTokens extracts and normalizes tokens from a cache request
func (cm *CacheManager) extractTokens(req *CacheRequest) []string {
	cfg := cm.getConfig()
	var tokenCfg *TokenConfig
	if cfg != nil {
		tokenCfg = cfg.TokenConfig
	}
	return cm.extractTokensLocked(req, tokenCfg)
}

func (cm *CacheManager) extractTokensLocked(req *CacheRequest, tokenCfg *TokenConfig) []string {
	var tokens []string
	if req == nil {
		return tokens
	}

	// Extract tokens from all messages
	for _, message := range req.Messages {
		if message.Content != nil {
			var text string
			if message.Content.String != nil {
				text = *message.Content.String
			} else if message.Content.Parts != nil {
				var parts []string
				for _, part := range message.Content.Parts {
					if part.HasText() {
						parts = append(parts, part.GetText())
					}
				}
				text = strings.Join(parts, " ")
			}

			if text != "" {
				messageTokens := cm.tokenizeTextWithConfig(text, tokenCfg)
				tokens = append(tokens, messageTokens...)
			}
		}
	}

	return tokens
}

func (cm *CacheManager) tokenizeTextWithConfig(text string, tokenCfg *TokenConfig) []string {
	// Basic tokenization (split on whitespace and common punctuation)
	tokens := strings.FieldsFunc(text, func(c rune) bool {
		return c == ' ' || c == '\t' || c == '\n' || c == '\r'
	})

	var normalizedTokens []string
	for _, token := range tokens {
		normalized := token

		// Apply normalization based on config
		if tokenCfg != nil && tokenCfg.IgnoreCase {
			normalized = strings.ToLower(normalized)
		}

		if tokenCfg != nil && tokenCfg.RemovePunctuation {
			// Remove common punctuation
			normalized = strings.Trim(normalized, ".,!?;:\"'()[]{}+-=")
		}

		if normalized != "" {
			normalizedTokens = append(normalizedTokens, normalized)
		}
	}

	return normalizedTokens
}

// calculateTokenSimilarity computes similarity between token sets
func (cm *CacheManager) calculateTokenSimilarity(tokensA, tokensB []string) float64 {
	cfg := cm.getConfig()
	var tokenCfg *TokenConfig
	if cfg != nil {
		tokenCfg = cfg.TokenConfig
	}
	return cm.calculateTokenSimilarityWithConfig(tokensA, tokensB, tokenCfg)
}

func (cm *CacheManager) calculateTokenSimilarityWithConfig(tokensA, tokensB []string, tokenCfg *TokenConfig) float64 {
	if len(tokensA) == 0 && len(tokensB) == 0 {
		return 1.0
	}
	if len(tokensA) == 0 || len(tokensB) == 0 {
		return 0.0
	}

	// Create token frequency maps
	setA := make(map[string]bool)
	setB := make(map[string]bool)

	for _, token := range tokensA {
		setA[token] = true
	}
	for _, token := range tokensB {
		setB[token] = true
	}

	// Calculate Jaccard similarity
	intersection := 0
	for token := range setA {
		if setB[token] {
			intersection++
		}
	}

	union := len(setA) + len(setB) - intersection

	if union == 0 {
		return 0.0
	}

	jaccard := float64(intersection) / float64(union)

	// Apply fuzzy matching if enabled
	if tokenCfg != nil && tokenCfg.EnableFuzzyMatching {
		fuzzyBonus := cm.calculateFuzzyMatchBonusWithDistance(tokensA, tokensB, tokenCfg.MaxTokenDistance)
		jaccard = math.Min(1.0, jaccard+fuzzyBonus*0.1) // Small bonus for fuzzy matches
	}

	return jaccard
}

func (cm *CacheManager) calculateFuzzyMatchBonusWithDistance(tokensA, tokensB []string, maxDistance int) float64 {
	var fuzzyMatches int

	for _, tokenA := range tokensA {
		for _, tokenB := range tokensB {
			if tokenA != tokenB && cm.editDistance(tokenA, tokenB) <= maxDistance {
				fuzzyMatches++
				break // Count each token A at most once
			}
		}
	}

	// Normalize by the smaller token set size
	minLength := min(len(tokensA), len(tokensB))
	if minLength == 0 {
		return 0.0
	}

	return float64(fuzzyMatches) / float64(minLength)
}

// editDistance calculates the Levenshtein distance between two strings
func (cm *CacheManager) editDistance(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}

	// Create a matrix to store distances
	rows := len(a) + 1
	cols := len(b) + 1
	matrix := make([][]int, rows)
	for i := range matrix {
		matrix[i] = make([]int, cols)
	}

	// Initialize first row and column
	for i := 0; i <= len(a); i++ {
		matrix[i][0] = i
	}
	for j := 0; j <= len(b); j++ {
		matrix[0][j] = j
	}

	// Fill the matrix
	for i := 1; i <= len(a); i++ {
		for j := 1; j <= len(b); j++ {
			cost := 0
			if a[i-1] != b[j-1] {
				cost = 1
			}

			deletion := matrix[i-1][j] + 1
			insertion := matrix[i][j-1] + 1
			substitution := matrix[i-1][j-1] + cost

			matrix[i][j] = min(deletion, min(insertion, substitution))
		}
	}

	return matrix[len(a)][len(b)]
}

// updateEntryAccess updates access tracking for a cache entry
func (cm *CacheManager) updateEntryAccess(entry *CacheEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	now := time.Now()

	// Update entry access info
	entry.AccessCount++
	entry.LastAccess = now

	// Update LRU order
	// Remove from current position
	cm.removeFromAccessOrder(entry.Key)

	// Add to end (most recently used)
	cm.accessOrder = append(cm.accessOrder, entry.Key)
}

// storeEntry stores a cache entry in the backend
func (cm *CacheManager) storeEntry(entry *CacheEntry) error {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if _, exists := cm.memoryCache[entry.Key]; exists {
		cm.removeFromAccessOrder(entry.Key)
	} else if cm.config != nil && cm.config.MaxEntries > 0 && int64(len(cm.memoryCache)) >= cm.config.MaxEntries {
		// Evict oldest entry
		if len(cm.accessOrder) > 0 {
			oldestKey := cm.accessOrder[0]
			delete(cm.memoryCache, oldestKey)
			cm.accessOrder = cm.accessOrder[1:]
		}
	}

	// Store in memory cache
	cm.memoryCache[entry.Key] = entry
	cm.accessOrder = append(cm.accessOrder, entry.Key)

	return nil
}

// compressEntry gzip-compresses a cache entry's serialized response when compression is enabled.
func (cm *CacheManager) compressEntry(entry *CacheEntry) error {
	if entry == nil || entry.Response == nil {
		return nil
	}
	cfg := cm.getConfig()
	if cfg == nil || !cfg.CompressionEnabled {
		return nil
	}

	responseData, err := json.Marshal(entry.Response)
	if err != nil {
		return fmt.Errorf("failed to marshal cache response for compression: %w", err)
	}

	level := cfg.CompressionLevel
	if level == 0 || level < gzip.HuffmanOnly || level > gzip.BestCompression {
		level = gzip.DefaultCompression
	}

	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		return fmt.Errorf("failed to create gzip writer: %w", err)
	}
	if _, err := gw.Write(responseData); err != nil {
		_ = gw.Close()
		return fmt.Errorf("failed to write gzip payload: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("failed to finalize gzip payload: %w", err)
	}

	entry.OriginalSize = int64(len(responseData))
	entry.CompressedSize = int64(buf.Len())
	entry.CompressedData = buf.Bytes()
	entry.Compressed = true
	entry.Response = nil

	return nil
}

// decompressEntry inflates a gzip-compressed cache entry with a strict 32 MiB cap
// to guard against gzip bombs.
func (cm *CacheManager) decompressEntry(entry *CacheEntry) (*openai.ChatCompletionResponse, error) {
	if entry == nil {
		return nil, fmt.Errorf("cache entry is nil")
	}
	if !entry.Compressed {
		return entry.Response, nil
	}
	if len(entry.CompressedData) == 0 {
		if entry.Response != nil {
			return entry.Response, nil
		}
		return nil, fmt.Errorf("compressed cache entry has no data")
	}

	gr, err := gzip.NewReader(bytes.NewReader(entry.CompressedData))
	if err != nil {
		return nil, fmt.Errorf("failed to create gzip reader: %w", err)
	}
	defer func() { _ = gr.Close() }()

	// Read up to maxDecompressedEntryBytes+1 so oversized payloads are rejected explicitly.
	data, err := io.ReadAll(io.LimitReader(gr, maxDecompressedEntryBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to decompress cache entry: %w", err)
	}
	if int64(len(data)) > maxDecompressedEntryBytes {
		return nil, fmt.Errorf("decompressed cache entry exceeds maximum allowed size (%d bytes)", maxDecompressedEntryBytes)
	}

	var resp openai.ChatCompletionResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal decompressed cache response: %w", err)
	}
	return &resp, nil
}

// materializeEntry returns a race-free shallow copy of entry with its Response
// populated (decompressing gzip bytes when needed).
func (cm *CacheManager) materializeEntry(entry *CacheEntry) (*CacheEntry, error) {
	if entry == nil {
		return nil, fmt.Errorf("cache entry is nil")
	}

	cm.mutex.RLock()
	entryCopy := *entry
	cm.mutex.RUnlock()

	if entryCopy.Compressed && entryCopy.Response == nil {
		resp, err := cm.decompressEntry(&entryCopy)
		if err != nil {
			return nil, err
		}
		entryCopy.Response = resp
	}
	return &entryCopy, nil
}

// updateLookupStats updates cache lookup statistics
func (cm *CacheManager) updateLookupStats(result *CacheLookupResult, tenantID string) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if result.Found {
		cm.stats.Hits++

		// Update strategy-specific stats
		switch result.Strategy {
		case StrategyExact:
			cm.stats.ExactHits++
		case StrategySemantic:
			cm.stats.SemanticHits++
		case StrategyToken:
			cm.stats.TokenHits++
		}
	} else {
		cm.stats.Misses++
	}

	total := cm.stats.Hits + cm.stats.Misses
	cm.stats.HitRate = safeRatio(cm.stats.Hits, total)
	if total > 0 && result.Latency >= 0 {
		// Incremental moving average guarded against zero divisor.
		cm.stats.AverageLatency += (result.Latency - cm.stats.AverageLatency) / time.Duration(total)
	}

	// Update tenant-specific stats
	if cm.config != nil && cm.config.PerTenantLimits && tenantID != "" {
		tenantStats, exists := cm.stats.TenantStats[tenantID]
		if !exists {
			tenantStats = &TenantCacheStats{}
			cm.stats.TenantStats[tenantID] = tenantStats
		}

		if result.Found {
			tenantStats.Hits++
		} else {
			tenantStats.Misses++
		}

		tenantStats.HitRate = safeRatio(tenantStats.Hits, tenantStats.Hits+tenantStats.Misses)
	}

	// Update total entries count
	cm.stats.TotalEntries = int64(len(cm.memoryCache))
}

// updateStoreStats updates cache store statistics
func (cm *CacheManager) updateStoreStats(entry *CacheEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	cm.stats.Stores++
	cm.stats.TotalEntries = int64(len(cm.memoryCache))

	// Update tenant-specific stats
	if cm.config != nil && cm.config.PerTenantLimits && entry.TenantID != "" {
		tenantStats, exists := cm.stats.TenantStats[entry.TenantID]
		if !exists {
			tenantStats = &TenantCacheStats{}
			cm.stats.TenantStats[entry.TenantID] = tenantStats
		}

		tenantStats.Entries++
	}
}

// updateAdaptiveLearning updates adaptive caching learning data
func (cm *CacheManager) updateAdaptiveLearning(result *CacheLookupResult, req *CacheRequest, tenantID string) {
	if cm.adaptiveState == nil {
		return
	}
	cfg := cm.getConfig()

	cm.adaptiveState.mutex.Lock()
	defer cm.adaptiveState.mutex.Unlock()

	cm.adaptiveState.SampleCount++

	// Update pattern detection
	if cfg != nil && cfg.AdaptiveConfig != nil && cfg.AdaptiveConfig.EnablePatternDetection && cm.adaptiveState.PatternDetection != nil {
		cm.adaptiveState.PatternDetection.CommonModels[req.Model]++

		hour := time.Now().Hour()
		cm.adaptiveState.PatternDetection.TimePatterns[hour]++

		if tenantID != "" {
			cm.adaptiveState.PatternDetection.UserPatterns[tenantID]++
		}

		// Track query characteristics
		queryLength := cm.estimateQueryLength(req)
		cm.adaptiveState.PatternDetection.QueryLength = append(cm.adaptiveState.PatternDetection.QueryLength, queryLength)

		// Keep only recent samples (limit memory usage)
		if len(cm.adaptiveState.PatternDetection.QueryLength) > 1000 {
			cm.adaptiveState.PatternDetection.QueryLength = cm.adaptiveState.PatternDetection.QueryLength[500:]
		}
	}
}

// performAdaptiveTuning performs adaptive strategy tuning
func (cm *CacheManager) performAdaptiveTuning() {
	cfg := cm.getConfig()
	if cm.adaptiveState == nil || cfg == nil || cfg.AdaptiveConfig == nil {
		return
	}
	adaptiveCfg := cfg.AdaptiveConfig

	cm.adaptiveState.mutex.Lock()
	defer cm.adaptiveState.mutex.Unlock()

	now := time.Now()
	if now.Sub(cm.adaptiveState.LastEvaluation) < adaptiveCfg.LearningWindow {
		return
	}

	if cm.adaptiveState.SampleCount < adaptiveCfg.MinSamples {
		return
	}

	// Calculate current hit rate
	stats := cm.GetStats()
	currentHitRate := stats.HitRate

	// Determine if strategy should change
	var newStrategy CacheStrategy
	var reason string

	if currentHitRate < adaptiveCfg.LowHitThreshold {
		// Hit rate is low, try a different strategy
		switch cm.adaptiveState.CurrentStrategy {
		case StrategyExact:
			newStrategy = StrategySemantic
			reason = "low hit rate with exact matching"
		case StrategySemantic:
			newStrategy = StrategyToken
			reason = "low hit rate with semantic matching"
		case StrategyToken:
			newStrategy = StrategyHybrid
			reason = "low hit rate with token matching"
		default:
			newStrategy = StrategyExact
			reason = "reset to exact matching"
		}
	} else if currentHitRate > adaptiveCfg.HighHitThreshold {
		// Hit rate is high, we can try more aggressive caching
		if cm.adaptiveState.CurrentStrategy == StrategyExact {
			newStrategy = StrategyHybrid
			reason = "high hit rate, enabling hybrid caching"
		}
	}

	// Apply strategy change if needed
	if newStrategy != "" && newStrategy != cm.adaptiveState.CurrentStrategy {
		cm.logger.Infow("Adaptive caching strategy change",
			"from", cm.adaptiveState.CurrentStrategy,
			"to", newStrategy,
			"reason", reason,
			"hit_rate", currentHitRate)

		cm.adaptiveState.StrategyHistory = append(cm.adaptiveState.StrategyHistory, StrategyChange{
			Timestamp:    now,
			FromStrategy: cm.adaptiveState.CurrentStrategy,
			ToStrategy:   newStrategy,
			Reason:       reason,
			HitRate:      currentHitRate,
			Metrics: map[string]interface{}{
				"total_hits":   stats.Hits,
				"total_misses": stats.Misses,
				"sample_count": cm.adaptiveState.SampleCount,
			},
		})

		cm.adaptiveState.CurrentStrategy = newStrategy
	}

	cm.adaptiveState.LastEvaluation = now
	cm.adaptiveState.SampleCount = 0
}

// estimateQueryLength estimates the length/complexity of a query
func (cm *CacheManager) estimateQueryLength(req *CacheRequest) int {
	totalLength := 0
	for _, message := range req.Messages {
		if message.Content != nil {
			if message.Content.String != nil {
				totalLength += len(*message.Content.String)
			} else if message.Content.Parts != nil {
				for _, part := range message.Content.Parts {
					if part.Content.TextContent != nil {
						totalLength += len(part.Content.TextContent.Text)
					}
				}
			}
		}
	}
	return totalLength
}
