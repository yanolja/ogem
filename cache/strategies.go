package cache

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"time"

	json "github.com/goccy/go-json"

	"github.com/yanolja/ogem/openai"
)

const (
	maxDecompressedEntryBytes int64 = 32 << 20 // 32 MiB gzip bomb protection
	minGzipPoolLevel                = gzip.HuffmanOnly
	maxGzipPoolLevel                = gzip.BestCompression
)

var (
	gzipWriterPools [maxGzipPoolLevel - minGzipPoolLevel + 1]sync.Pool
	gzipReaderPool  sync.Pool
)

// lookupExact performs exact cache matching
func (cm *CacheManager) lookupExact(req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	return cm.lookupExactCtx(context.Background(), req, tenantID)
}

func (cm *CacheManager) lookupExactCtx(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	var hexBuf [sha256.Size * 2]byte
	if !cm.computeCacheKeyHex(&hexBuf, req, tenantID, true) {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyExact,
			Source:   cm.exactDefaultSource(),
		}, nil
	}
	return cm.lookupExactByKeyHex(ctx, &hexBuf, tenantID)
}

func (cm *CacheManager) lookupExactChatCtx(ctx context.Context, req *openai.ChatCompletionRequest, policyVersion, tenantID string) (*CacheLookupResult, error) {
	var hexBuf [sha256.Size * 2]byte
	if !cm.computeChatCacheKeyHex(&hexBuf, req, policyVersion, tenantID, true) {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyExact,
			Source:   cm.exactDefaultSource(),
		}, nil
	}
	return cm.lookupExactByKeyHex(ctx, &hexBuf, tenantID)
}

func (cm *CacheManager) exactDefaultSource() string {
	switch cm.backend {
	case BackendRedis:
		return "redis"
	case BackendMultiTier:
		return "l1"
	default:
		return "memory"
	}
}

func (cm *CacheManager) lookupExactByKeyHex(ctx context.Context, hexBuf *[sha256.Size * 2]byte, tenantID string) (*CacheLookupResult, error) {
	// BackendRedis reads directly from Valkey without keeping an unbounded L1 copy.
	if cm.backend == BackendRedis {
		key := string(hexBuf[:])
		entry, found, err := cm.loadEntryRedis(ctx, tenantID, key)
		if err != nil {
			return nil, err
		}
		if !found {
			return &CacheLookupResult{
				Found:    false,
				Strategy: StrategyExact,
				Source:   "redis",
			}, nil
		}
		materialized, err := cm.materializeEntry(entry)
		if err != nil {
			return nil, err
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategyExact,
			Similarity: 1.0,
			Source:     "redis",
		}, nil
	}

	// BackendMemory and BackendMultiTier check L1 memory first using zero-alloc string(hexBuf[:]) map lookup.
	cm.mutex.RLock()
	entry, exists := cm.memoryCache[string(hexBuf[:])]
	valid := exists && entry.TenantID == tenantID && !time.Now().After(entry.ExpiresAt)
	cm.mutex.RUnlock()

	if valid {
		materialized, err := cm.updateAccessAndMaterialize(entry)
		if err != nil {
			return nil, err
		}
		source := "memory"
		if cm.backend == BackendMultiTier {
			source = "l1"
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategyExact,
			Similarity: 1.0,
			Source:     source,
		}, nil
	}

	// For BackendMultiTier, fall through to L2 Valkey and promote hit into L1.
	if cm.backend == BackendMultiTier {
		key := string(hexBuf[:])
		l2Entry, found, err := cm.loadEntryRedis(ctx, tenantID, key)
		if err != nil {
			return nil, err
		}
		if found {
			cm.promoteToL1(l2Entry)
			materialized, err := cm.materializeEntry(l2Entry)
			if err != nil {
				return nil, err
			}
			return &CacheLookupResult{
				Found:      true,
				Entry:      materialized,
				Strategy:   StrategyExact,
				Similarity: 1.0,
				Source:     "l2",
			}, nil
		}
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyExact,
			Source:   "l2",
		}, nil
	}

	return &CacheLookupResult{
		Found:    false,
		Strategy: StrategyExact,
		Source:   "memory",
	}, nil
}

// lookupSemantic performs semantic similarity-based cache matching using
// bucketed pre-normalized unit vectors, cached L2 norms, and bounded candidate caps.
func (cm *CacheManager) lookupSemantic(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	// Generate embedding for the request (reusing cached embedding vector when enabled).
	reqEmbedding, err := cm.generateEmbeddingWithTenant(ctx, req, tenantID)
	if err != nil {
		if cm.logger != nil {
			cm.logger.Warnw("Failed to generate embedding for semantic lookup", "error", err)
		}
		// Fall back to exact matching
		return cm.lookupExactCtx(ctx, req, tenantID)
	}

	cfg := cm.getConfig()
	if cfg == nil || cfg.SemanticConfig == nil {
		return cm.lookupExactCtx(ctx, req, tenantID)
	}

	unitReq, reqNorm := normalizeEmbedding(reqEmbedding)
	if reqNorm <= 0 {
		return cm.lookupExactCtx(ctx, req, tenantID)
	}

	threshold := cfg.SemanticConfig.SimilarityThreshold
	algorithm := cfg.SemanticConfig.SimilarityAlgorithm

	// Pure Redis backend: query bounded Valkey semantic hash directly.
	if cm.backend == BackendRedis {
		bestEntry, bestSim, err := cm.lookupSemanticRedis(ctx, req, tenantID, unitReq, reqNorm, threshold, algorithm)
		if err != nil {
			return nil, err
		}
		if bestEntry == nil {
			return &CacheLookupResult{
				Found:    false,
				Strategy: StrategySemantic,
				Source:   "redis",
			}, nil
		}
		materialized, err := cm.materializeEntry(bestEntry)
		if err != nil {
			return nil, err
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategySemantic,
			Similarity: bestSim,
			Source:     "redis",
		}, nil
	}

	// Memory and MultiTier L1: evaluate bucketed pre-normalized vectors with bounded candidate cap.
	bestMatch, bestSimilarity := cm.lookupSemanticMemory(req, tenantID, unitReq, reqNorm, threshold, algorithm)
	if bestMatch != nil {
		cm.updateEntryAccess(bestMatch)
		materialized, err := cm.materializeEntry(bestMatch)
		if err != nil {
			return nil, err
		}
		source := "memory"
		if cm.backend == BackendMultiTier {
			source = "l1"
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategySemantic,
			Similarity: bestSimilarity,
			Source:     source,
		}, nil
	}

	// MultiTier L2 fallback with read-through promotion into L1.
	if cm.backend == BackendMultiTier {
		l2Entry, l2Sim, err := cm.lookupSemanticRedis(ctx, req, tenantID, unitReq, reqNorm, threshold, algorithm)
		if err != nil {
			return nil, err
		}
		if l2Entry != nil {
			cm.promoteToL1(l2Entry)
			materialized, err := cm.materializeEntry(l2Entry)
			if err != nil {
				return nil, err
			}
			return &CacheLookupResult{
				Found:      true,
				Entry:      materialized,
				Strategy:   StrategySemantic,
				Similarity: l2Sim,
				Source:     "l2",
			}, nil
		}
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategySemantic,
			Source:   "l2",
		}, nil
	}

	return &CacheLookupResult{
		Found:    false,
		Strategy: StrategySemantic,
		Source:   "memory",
	}, nil
}

func (cm *CacheManager) lookupSemanticMemory(
	req *CacheRequest,
	tenantID string,
	unitReq []float32,
	reqNorm float64,
	threshold float64,
	algorithm string,
) (*CacheEntry, float64) {
	maxCand := cm.semanticMaxCandidates()
	bk := semanticBucketKey{
		TenantID:      tenantID,
		Model:         req.Model,
		PolicyVersion: req.PolicyVersion,
	}

	cm.mutex.RLock()
	defer cm.mutex.RUnlock()

	var (
		bestMatch      *CacheEntry
		bestSimilarity float64
		evaluated      int
	)
	now := time.Now()

	if bucket, ok := cm.semanticIndex[bk]; ok && len(bucket.entries) > 0 {
		// Evaluate newest candidates first up to bounded maxCand using O(1) linked-list traversal.
		for elem := bucket.order.back(); elem != nil && evaluated < maxCand; elem = elem.Prev() {
			k, _ := elem.Value.(string)
			vec, exists := bucket.entries[k]
			if !exists || now.After(vec.ExpiresAt) {
				continue
			}
			entry, inMem := cm.memoryCache[k]
			if !inMem || entry == nil || entry.TenantID != tenantID || now.After(entry.ExpiresAt) {
				continue
			}
			if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
				continue
			}
			evaluated++
			sim := computeNormalizedSimilarity(unitReq, reqNorm, vec.UnitVec, vec.Norm, algorithm)
			if sim >= threshold && sim > bestSimilarity {
				bestSimilarity = sim
				bestMatch = entry
			}
		}
		return bestMatch, bestSimilarity
	}

	// Fallback scan (bounded by maxCand) for entries inserted directly into memoryCache without Store().
	for _, entry := range cm.memoryCache {
		if evaluated >= maxCand {
			break
		}
		if entry == nil || entry.TenantID != tenantID || now.After(entry.ExpiresAt) || len(entry.Embedding) == 0 {
			continue
		}
		if entry.Request == nil || entry.Request.Model != req.Model || entry.Request.PolicyVersion != req.PolicyVersion {
			continue
		}
		unitEntry, entryNorm := normalizeEmbedding(entry.Embedding)
		if entryNorm <= 0 {
			continue
		}
		evaluated++
		sim := computeNormalizedSimilarity(unitReq, reqNorm, unitEntry, entryNorm, algorithm)
		if sim >= threshold && sim > bestSimilarity {
			bestSimilarity = sim
			bestMatch = entry
		}
	}

	return bestMatch, bestSimilarity
}

// lookupToken performs token-based fuzzy cache matching
func (cm *CacheManager) lookupToken(req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	return cm.lookupTokenCtx(context.Background(), req, tenantID)
}

func (cm *CacheManager) lookupTokenCtx(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	cfg := cm.getConfig()
	if cfg == nil || cfg.TokenConfig == nil {
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyToken,
			Source:   "memory",
		}, nil
	}
	tokenCfg := cfg.TokenConfig

	if cm.backend == BackendRedis {
		bestEntry, bestSim, err := cm.lookupTokenRedis(ctx, req, tenantID, tokenCfg)
		if err != nil {
			return nil, err
		}
		if bestEntry == nil {
			return &CacheLookupResult{
				Found:    false,
				Strategy: StrategyToken,
				Source:   "redis",
			}, nil
		}
		materialized, err := cm.materializeEntry(bestEntry)
		if err != nil {
			return nil, err
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategyToken,
			Similarity: bestSim,
			Source:     "redis",
		}, nil
	}

	// Extract normalized tokens and unique token set from the request once before scanning.
	reqTokens := cm.extractTokensLocked(req, tokenCfg)
	reqSet := buildTokenSet(reqTokens)

	cm.mutex.RLock()
	var bestMatch *CacheEntry
	var bestSimilarity float64
	threshold := tokenCfg.TokenSimilarityThreshold
	now := time.Now()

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

		// Reuse precomputed tokens stored at insert time; fall back only for directly injected entries.
		entryTokens := entry.Tokens
		entrySet := entry.tokenSet
		if len(entryTokens) == 0 {
			entryTokens = cm.extractTokensLocked(entry.Request, tokenCfg)
		}

		minReq := threshold
		if bestSimilarity > minReq {
			minReq = bestSimilarity
		}

		// Calculate token similarity with length-ratio early-exit and bounded 1D edit distance.
		similarity := cm.calculateTokenSimilarityFast(reqTokens, reqSet, entryTokens, entrySet, tokenCfg, minReq)

		if similarity >= threshold && similarity > bestSimilarity {
			bestSimilarity = similarity
			bestMatch = entry
		}
	}
	cm.mutex.RUnlock()

	if bestMatch != nil {
		cm.updateEntryAccess(bestMatch)
		materialized, err := cm.materializeEntry(bestMatch)
		if err != nil {
			return nil, err
		}
		source := "memory"
		if cm.backend == BackendMultiTier {
			source = "l1"
		}
		return &CacheLookupResult{
			Found:      true,
			Entry:      materialized,
			Strategy:   StrategyToken,
			Similarity: bestSimilarity,
			Source:     source,
		}, nil
	}

	if cm.backend == BackendMultiTier {
		l2Entry, l2Sim, err := cm.lookupTokenRedis(ctx, req, tenantID, tokenCfg)
		if err != nil {
			return nil, err
		}
		if l2Entry != nil {
			cm.promoteToL1(l2Entry)
			materialized, err := cm.materializeEntry(l2Entry)
			if err != nil {
				return nil, err
			}
			return &CacheLookupResult{
				Found:      true,
				Entry:      materialized,
				Strategy:   StrategyToken,
				Similarity: l2Sim,
				Source:     "l2",
			}, nil
		}
		return &CacheLookupResult{
			Found:    false,
			Strategy: StrategyToken,
			Source:   "l2",
		}, nil
	}

	return &CacheLookupResult{
		Found:    false,
		Strategy: StrategyToken,
		Source:   "memory",
	}, nil
}

// lookupHybrid combines multiple caching strategies
func (cm *CacheManager) lookupHybrid(ctx context.Context, req *CacheRequest, tenantID string) (*CacheLookupResult, error) {
	// Try exact match first (fastest)
	if result, err := cm.lookupExactCtx(ctx, req, tenantID); err == nil && result.Found {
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
		if result, err := cm.lookupTokenCtx(ctx, req, tenantID); err == nil && result.Found {
			result.Strategy = StrategyHybrid
			return result, nil
		}
	}

	source := "memory"
	switch cm.backend {
	case BackendRedis:
		source = "redis"
	case BackendMultiTier:
		source = "l2"
	}
	return &CacheLookupResult{
		Found:    false,
		Strategy: StrategyHybrid,
		Source:   source,
	}, nil
}

// generateEmbedding creates an embedding for semantic caching using the configured Embedder.
// When no Embedder is configured, it fails explicitly so semantic lookups fall back safely to exact matching.
func (cm *CacheManager) generateEmbedding(ctx context.Context, req *CacheRequest) ([]float32, error) {
	return cm.generateEmbeddingWithTenant(ctx, req, "")
}

func (cm *CacheManager) generateEmbeddingWithTenant(ctx context.Context, req *CacheRequest, tenantID string) ([]float32, error) {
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

	if cfg.SemanticConfig.CacheEmbeddings {
		if cachedVec, found, err := cm.GetEmbeddingVector(ctx, tenantID, model, text); err == nil && found && len(cachedVec) > 0 {
			return cachedVec, nil
		}
	}

	embedding, err := embedder.Embed(ctx, model, text)
	if err != nil {
		return nil, fmt.Errorf("failed to compute semantic embedding: %w", err)
	}
	if len(embedding) == 0 {
		return nil, fmt.Errorf("embedder returned empty embedding")
	}

	if cfg.SemanticConfig.CacheEmbeddings {
		_ = cm.SetEmbeddingVector(ctx, tenantID, model, text, embedding, 0)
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

func buildTokenSet(tokens []string) map[string]struct{} {
	if len(tokens) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		s[token] = struct{}{}
	}
	return s
}

func (cm *CacheManager) calculateTokenSimilarityWithConfig(tokensA, tokensB []string, tokenCfg *TokenConfig) float64 {
	return cm.calculateTokenSimilarityFast(tokensA, nil, tokensB, nil, tokenCfg, 0)
}

func (cm *CacheManager) calculateTokenSimilarityFast(
	tokensA []string,
	setA map[string]struct{},
	tokensB []string,
	setB map[string]struct{},
	tokenCfg *TokenConfig,
	minRequired float64,
) float64 {
	if len(tokensA) == 0 && len(tokensB) == 0 {
		return 1.0
	}
	if len(tokensA) == 0 || len(tokensB) == 0 {
		return 0.0
	}

	if setA == nil {
		setA = buildTokenSet(tokensA)
	}
	if setB == nil {
		setB = buildTokenSet(tokensB)
	}

	lenA := len(setA)
	lenB := len(setB)
	if lenA == 0 || lenB == 0 {
		return 0.0
	}

	fuzzyEnabled := tokenCfg != nil && tokenCfg.EnableFuzzyMatching

	// Early-exit when set length disparity makes reaching minRequired impossible:
	// Jaccard <= min(lenA, lenB)/max(lenA, lenB) = 1 - |lenA-lenB|/max(lenA, lenB).
	if minRequired > 0 {
		effThreshold := minRequired
		if fuzzyEnabled {
			effThreshold -= 0.1
		}
		if effThreshold > 0 {
			diff := lenA - lenB
			if diff < 0 {
				diff = -diff
			}
			maxLen := max(lenA, lenB)
			if float64(diff)/float64(maxLen) > 1.0-effThreshold+1e-12 {
				return 0.0
			}
		}
	}

	// Calculate Jaccard similarity by iterating the smaller set.
	small, large := setA, setB
	if lenB < lenA {
		small, large = setB, setA
	}
	intersection := 0
	for token := range small {
		if _, ok := large[token]; ok {
			intersection++
		}
	}

	union := lenA + lenB - intersection
	if union == 0 {
		return 0.0
	}

	jaccard := float64(intersection) / float64(union)

	// Apply fuzzy matching if enabled and the max possible bonus (+0.1) could matter.
	if fuzzyEnabled && jaccard < 1.0 {
		if minRequired <= 0 || jaccard+0.1 >= minRequired-1e-12 {
			fuzzyBonus := cm.calculateFuzzyMatchBonusWithDistance(tokensA, tokensB, tokenCfg.MaxTokenDistance)
			jaccard = math.Min(1.0, jaccard+fuzzyBonus*0.1) // Small bonus for fuzzy matches
		}
	}

	return jaccard
}

func (cm *CacheManager) calculateFuzzyMatchBonusWithDistance(tokensA, tokensB []string, maxDistance int) float64 {
	if maxDistance <= 0 {
		return 0.0
	}
	var fuzzyMatches int

	for _, tokenA := range tokensA {
		for _, tokenB := range tokensB {
			if tokenA != tokenB && editDistanceWithin(tokenA, tokenB, maxDistance) {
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

// editDistance calculates the exact Levenshtein distance between two strings
// using an O(min(len(a), len(b))) two-row 1D DP algorithm (zero heap allocation
// for tokens up to 63 bytes).
func (cm *CacheManager) editDistance(a, b string) int {
	if len(a) == 0 {
		return len(b)
	}
	if len(b) == 0 {
		return len(a)
	}
	if a == b {
		return 0
	}
	// Ensure b is the shorter string to minimize row width.
	if len(a) < len(b) {
		a, b = b, a
	}

	cols := len(b) + 1
	var stackBuf [128]int
	var prev, curr []int
	if cols <= 64 {
		prev = stackBuf[:cols]
		curr = stackBuf[cols : 2*cols]
	} else {
		buf := make([]int, 2*cols)
		prev = buf[:cols]
		curr = buf[cols:]
	}

	for j := 0; j < cols; j++ {
		prev[j] = j
	}

	for i := 1; i <= len(a); i++ {
		curr[0] = i
		ai := a[i-1]
		for j := 1; j < cols; j++ {
			cost := 0
			if ai != b[j-1] {
				cost = 1
			}
			deletion := prev[j] + 1
			insertion := curr[j-1] + 1
			substitution := prev[j-1] + cost
			curr[j] = min(deletion, min(insertion, substitution))
		}
		prev, curr = curr, prev
	}

	return prev[len(b)]
}

// editDistanceWithin reports whether the Levenshtein distance between a and b is <= maxDist
// using a two-row 1D DP algorithm with length-difference and per-row early exits.
func editDistanceWithin(a, b string, maxDist int) bool {
	if maxDist < 0 {
		return false
	}
	if a == b {
		return true
	}
	diff := len(a) - len(b)
	if diff < 0 {
		diff = -diff
	}
	if diff > maxDist {
		return false
	}
	if len(a) == 0 || len(b) == 0 {
		return diff <= maxDist
	}
	if len(a) < len(b) {
		a, b = b, a
	}

	cols := len(b) + 1
	var stackBuf [128]int
	var prev, curr []int
	if cols <= 64 {
		prev = stackBuf[:cols]
		curr = stackBuf[cols : 2*cols]
	} else {
		buf := make([]int, 2*cols)
		prev = buf[:cols]
		curr = buf[cols:]
	}

	for j := 0; j < cols; j++ {
		prev[j] = j
	}

	for i := 1; i <= len(a); i++ {
		curr[0] = i
		rowMin := i
		ai := a[i-1]
		for j := 1; j < cols; j++ {
			cost := 0
			if ai != b[j-1] {
				cost = 1
			}
			v := min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
			curr[j] = v
			if v < rowMin {
				rowMin = v
			}
		}
		if rowMin > maxDist {
			return false
		}
		prev, curr = curr, prev
	}

	return prev[len(b)] <= maxDist
}

// updateEntryAccess updates access tracking for a cache entry in O(1).
func (cm *CacheManager) updateEntryAccess(entry *CacheEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	now := time.Now()

	// Update entry access info
	entry.AccessCount++
	entry.LastAccess = now

	// Update LRU order in O(1) only if present in L1/memory cache.
	if _, inMem := cm.memoryCache[entry.Key]; inMem {
		if cm.accessOrder == nil {
			cm.accessOrder = newLRUIndex()
		}
		cm.accessOrder.touch(entry.Key)
	}
}

// storeEntry stores a cache entry in the configured backend.
func (cm *CacheManager) storeEntry(entry *CacheEntry) error {
	return cm.storeEntryCtx(context.Background(), entry)
}

func (cm *CacheManager) storeEntryCtx(ctx context.Context, entry *CacheEntry) error {
	switch cm.backend {
	case BackendRedis:
		return cm.storeEntryRedis(ctx, entry)
	case BackendMultiTier:
		// Write-through to L2 Valkey first, then populate L1 memory with L1 TTL cap.
		if err := cm.storeEntryRedis(ctx, entry); err != nil {
			return err
		}
		l1Entry := *entry
		if rem := time.Until(entry.ExpiresAt); rem > 0 {
			if l1TTL := cm.l1TTL(rem); l1TTL > 0 && l1TTL < rem {
				l1Entry.ExpiresAt = time.Now().Add(l1TTL)
			}
		}
		cm.storeEntryMemory(&l1Entry)
		return nil
	default:
		cm.storeEntryMemory(entry)
		return nil
	}
}

func (cm *CacheManager) storeEntryMemory(entry *CacheEntry) {
	cm.mutex.Lock()
	defer cm.mutex.Unlock()

	if cm.accessOrder == nil {
		cm.accessOrder = newLRUIndex()
	}

	// Ensure precomputed token slice & set are populated when token matching is active.
	if len(entry.Tokens) > 0 && entry.tokenSet == nil {
		entry.tokenSet = buildTokenSet(entry.Tokens)
	} else if len(entry.Tokens) == 0 && entry.Request != nil && cm.config != nil && cm.config.TokenConfig != nil &&
		(cm.strategy == StrategyToken || cm.strategy == StrategyHybrid || cm.strategy == StrategyAdaptive) {
		entry.Tokens = cm.extractTokensLocked(entry.Request, cm.config.TokenConfig)
		entry.tokenSet = buildTokenSet(entry.Tokens)
	}

	if prev, exists := cm.memoryCache[entry.Key]; exists {
		cm.removeSemanticEntryLocked(prev)
	} else {
		maxEntries := cm.l1MaxEntriesLocked()
		if maxEntries > 0 && int64(len(cm.memoryCache)) >= maxEntries {
			// Evict oldest entry in O(1)
			if oldestKey, ok := cm.accessOrder.popOldest(); ok {
				if evicted, exists := cm.memoryCache[oldestKey]; exists {
					cm.removeSemanticEntryLocked(evicted)
				}
				delete(cm.memoryCache, oldestKey)
			}
		}
	}

	// Store in memory cache and index normalized semantic vector if present.
	cm.memoryCache[entry.Key] = entry
	cm.accessOrder.touch(entry.Key)
	cm.indexSemanticEntryLocked(entry)
}

// compressEntry gzip-compresses a cache entry's serialized response using a pooled gzip.Writer.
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
	if level == 0 || level < minGzipPoolLevel || level > maxGzipPoolLevel {
		level = gzip.DefaultCompression
	}
	poolIdx := level - minGzipPoolLevel

	var buf bytes.Buffer
	var gw *gzip.Writer
	if pooled := gzipWriterPools[poolIdx].Get(); pooled != nil {
		gw = pooled.(*gzip.Writer)
		gw.Reset(&buf)
	} else {
		gw, err = gzip.NewWriterLevel(&buf, level)
		if err != nil {
			return fmt.Errorf("failed to create gzip writer: %w", err)
		}
	}

	if _, err := gw.Write(responseData); err != nil {
		_ = gw.Close()
		gw.Reset(io.Discard)
		gzipWriterPools[poolIdx].Put(gw)
		return fmt.Errorf("failed to write gzip payload: %w", err)
	}
	if err := gw.Close(); err != nil {
		gw.Reset(io.Discard)
		gzipWriterPools[poolIdx].Put(gw)
		return fmt.Errorf("failed to finalize gzip payload: %w", err)
	}
	gw.Reset(io.Discard)
	gzipWriterPools[poolIdx].Put(gw)

	entry.OriginalSize = int64(len(responseData))
	entry.CompressedSize = int64(buf.Len())
	entry.CompressedData = buf.Bytes()
	entry.Compressed = true
	entry.Response = nil

	return nil
}

// decompressEntry inflates a gzip-compressed cache entry using a pooled gzip.Reader
// with a strict 32 MiB cap to guard against gzip bombs.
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

	br := bytes.NewReader(entry.CompressedData)
	var (
		gr  *gzip.Reader
		err error
	)
	if pooled := gzipReaderPool.Get(); pooled != nil {
		gr = pooled.(*gzip.Reader)
		if err = gr.Reset(br); err != nil {
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
	} else {
		gr, err = gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
	}

	// Read up to maxDecompressedEntryBytes+1 so oversized payloads are rejected explicitly.
	data, readErr := io.ReadAll(io.LimitReader(gr, maxDecompressedEntryBytes+1))
	closeErr := gr.Close()
	if readErr == nil && int64(len(data)) <= maxDecompressedEntryBytes && closeErr == nil {
		gzipReaderPool.Put(gr)
	}
	if readErr != nil {
		return nil, fmt.Errorf("failed to decompress cache entry: %w", readErr)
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

// updateAccessAndMaterialize atomically updates access tracking and copies entry
// under a single lock acquisition before optional gzip decompression.
func (cm *CacheManager) updateAccessAndMaterialize(entry *CacheEntry) (*CacheEntry, error) {
	if entry == nil {
		return nil, fmt.Errorf("cache entry is nil")
	}

	now := time.Now()
	cm.mutex.Lock()
	entry.AccessCount++
	entry.LastAccess = now
	if _, inMem := cm.memoryCache[entry.Key]; inMem {
		if cm.accessOrder == nil {
			cm.accessOrder = newLRUIndex()
		}
		cm.accessOrder.touch(entry.Key)
	}
	entryCopy := *entry
	cm.mutex.Unlock()

	if entryCopy.Compressed && entryCopy.Response == nil {
		resp, err := cm.decompressEntry(&entryCopy)
		if err != nil {
			return nil, err
		}
		entryCopy.Response = resp
	}
	return &entryCopy, nil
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

func (cm *CacheManager) getOrCreateTenantCounters(tenantID string) *tenantAtomicStats {
	if v, ok := cm.tenantCounters.Load(tenantID); ok {
		return v.(*tenantAtomicStats)
	}
	fresh := &tenantAtomicStats{}
	actual, _ := cm.tenantCounters.LoadOrStore(tenantID, fresh)
	return actual.(*tenantAtomicStats)
}

// updateLookupStats updates cache lookup statistics using lock-free atomic counters
// so lookup misses and hits never contend on cm.mutex.Lock().
func (cm *CacheManager) updateLookupStats(result *CacheLookupResult, tenantID string) {
	if result.Found {
		cm.statHits.Add(1)
		switch result.Strategy {
		case StrategyExact:
			cm.statExactHits.Add(1)
		case StrategySemantic:
			cm.statSemanticHits.Add(1)
		case StrategyToken:
			cm.statTokenHits.Add(1)
		}
	} else {
		cm.statMisses.Add(1)
	}

	if result.Latency >= 0 {
		cm.statLatencySumNS.Add(result.Latency.Nanoseconds())
		cm.statLatencyCount.Add(1)
	}

	if cm.perTenantLimits.Load() && tenantID != "" {
		tc := cm.getOrCreateTenantCounters(tenantID)
		if result.Found {
			tc.hits.Add(1)
		} else {
			tc.misses.Add(1)
		}
	}
}

// updateStoreStats updates cache store statistics using lock-free atomic counters.
func (cm *CacheManager) updateStoreStats(entry *CacheEntry) {
	cm.statStores.Add(1)
	if cm.perTenantLimits.Load() && entry != nil && entry.TenantID != "" {
		tc := cm.getOrCreateTenantCounters(entry.TenantID)
		tc.entries.Add(1)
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
