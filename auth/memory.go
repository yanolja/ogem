package auth

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

type MemoryManager struct {
	keys      map[string]*VirtualKey
	keyMap    map[string]string
	mutex     sync.RWMutex
	persistMu sync.Mutex
	store     KeyPersistence
	logger    *slog.Logger
}

func NewMemoryManager() *MemoryManager {
	return &MemoryManager{
		keys:   make(map[string]*VirtualKey),
		keyMap: make(map[string]string),
	}
}

// NewPersistentMemoryManager creates a MemoryManager backed by store and preloads
// existing virtual keys from store. Fails closed if store is nil or loading fails.
func NewPersistentMemoryManager(store KeyPersistence, logger *slog.Logger) (*MemoryManager, error) {
	if store == nil {
		return nil, fmt.Errorf("key persistence store must not be nil")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	loaded, err := store.Load(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to load virtual keys: %w", err)
	}

	m := &MemoryManager{
		keys:   make(map[string]*VirtualKey, len(loaded)),
		keyMap: make(map[string]string, len(loaded)),
		store:  store,
		logger: logger,
	}

	for _, k := range loaded {
		if k == nil || k.ID == "" || k.Key == "" {
			continue
		}
		cloned := cloneVirtualKey(k)
		if cloned.UsageStats == nil {
			cloned.UsageStats = &UsageStats{}
		}
		m.keys[cloned.ID] = cloned
		m.keyMap[cloned.Key] = cloned.ID
	}

	return m, nil
}

func (m *MemoryManager) snapshotLocked() []*VirtualKey {
	snapshot := make([]*VirtualKey, 0, len(m.keys))
	for _, key := range m.keys {
		snapshot = append(snapshot, cloneVirtualKey(key))
	}
	return snapshot
}

func (m *MemoryManager) lockPersist() func() {
	if m.store == nil {
		return func() {}
	}
	m.persistMu.Lock()
	return m.persistMu.Unlock
}

func (m *MemoryManager) CreateKey(ctx context.Context, req *KeyRequest) (*VirtualKey, error) {
	if req == nil {
		return nil, fmt.Errorf("key request must not be nil")
	}

	keyID, err := GenerateKeyID()
	if err != nil {
		return nil, fmt.Errorf("failed to generate key ID: %w", err)
	}

	keyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	now := time.Now()
	key := &VirtualKey{
		ID:             keyID,
		Key:            keyValue,
		Name:           req.Name,
		Description:    req.Description,
		BudgetDuration: req.BudgetDuration,
		CreatedAt:      now,
		IsActive:       true,
		UsageStats: &UsageStats{
			TotalTokens:   0,
			TotalRequests: 0,
			TotalCost:     0,
		},
	}
	if req.Models != nil {
		key.Models = make([]string, len(req.Models))
		copy(key.Models, req.Models)
	}
	if req.MaxTokens != nil {
		v := *req.MaxTokens
		key.MaxTokens = &v
	}
	if req.MaxRequests != nil {
		v := *req.MaxRequests
		key.MaxRequests = &v
	}
	if req.Budget != nil {
		v := *req.Budget
		key.Budget = &v
	}
	if req.BudgetDuration > 0 {
		resetAt := now.Add(req.BudgetDuration)
		key.BudgetResetAt = &resetAt
	}
	if req.Metadata != nil {
		key.Metadata = make(map[string]string, len(req.Metadata))
		for k, v := range req.Metadata {
			key.Metadata[k] = v
		}
	}
	if req.ExpiresAt != nil {
		t := *req.ExpiresAt
		key.ExpiresAt = &t
	}

	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	m.keys[keyID] = key
	m.keyMap[keyValue] = keyID
	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			delete(m.keys, keyID)
			delete(m.keyMap, keyValue)
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key: %w", err)
		}
	}

	return cloned, nil
}

func (m *MemoryManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	key, exists := m.keys[keyID]
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	return cloneVirtualKey(key), nil
}

func (m *MemoryManager) GetKeyByValue(ctx context.Context, keyValue string) (*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	keyID, exists := m.keyMap[keyValue]
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	key, exists := m.keys[keyID]
	if !exists {
		return nil, fmt.Errorf("key not found")
	}

	return cloneVirtualKey(key), nil
}

func (m *MemoryManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) {
	m.mutex.RLock()
	defer m.mutex.RUnlock()

	keys := make([]*VirtualKey, 0, len(m.keys))
	for _, key := range m.keys {
		keys = append(keys, cloneVirtualKey(key))
	}

	return keys, nil
}

func (m *MemoryManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error) {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	previous := cloneVirtualKey(key)
	applyKeyUpdatesLocked(key, updates)

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key update: %w", err)
		}
	}

	return cloned, nil
}

func applyKeyUpdatesLocked(key *VirtualKey, updates map[string]interface{}) {
	if name, ok := updates["name"].(string); ok {
		key.Name = name
	}
	if description, ok := updates["description"].(string); ok {
		key.Description = description
	}
	if models, ok := updates["models"].([]string); ok {
		if models == nil {
			key.Models = nil
		} else {
			copied := make([]string, len(models))
			copy(copied, models)
			key.Models = copied
		}
	}
	if maxTokens, ok := updates["max_tokens"].(*int64); ok {
		if maxTokens == nil {
			key.MaxTokens = nil
		} else {
			v := *maxTokens
			key.MaxTokens = &v
		}
	}
	if maxRequests, ok := updates["max_requests"].(*int64); ok {
		if maxRequests == nil {
			key.MaxRequests = nil
		} else {
			v := *maxRequests
			key.MaxRequests = &v
		}
	}
	if budget, ok := updates["budget"].(*float64); ok {
		if budget == nil {
			key.Budget = nil
		} else {
			v := *budget
			key.Budget = &v
		}
	}
	budgetResetUpdated := false
	if resetAt, ok := updates["budget_reset_at"].(*time.Time); ok {
		budgetResetUpdated = true
		if resetAt == nil {
			key.BudgetResetAt = nil
		} else {
			t := *resetAt
			key.BudgetResetAt = &t
		}
	}
	if duration, ok := updates["budget_duration"].(time.Duration); ok {
		key.BudgetDuration = duration
		if duration <= 0 {
			key.BudgetResetAt = nil
		} else if !budgetResetUpdated && key.BudgetResetAt == nil {
			t := time.Now().Add(duration)
			key.BudgetResetAt = &t
		}
	} else if durationPtr, ok := updates["budget_duration"].(*time.Duration); ok {
		if durationPtr == nil || *durationPtr <= 0 {
			key.BudgetDuration = 0
			key.BudgetResetAt = nil
		} else {
			key.BudgetDuration = *durationPtr
			if !budgetResetUpdated && key.BudgetResetAt == nil {
				t := time.Now().Add(*durationPtr)
				key.BudgetResetAt = &t
			}
		}
	}
	if metadata, ok := updates["metadata"].(map[string]string); ok {
		if metadata == nil {
			key.Metadata = nil
		} else {
			copied := make(map[string]string, len(metadata))
			for k, v := range metadata {
				copied[k] = v
			}
			key.Metadata = copied
		}
	}
	if expiresAt, ok := updates["expires_at"].(*time.Time); ok {
		if expiresAt == nil {
			key.ExpiresAt = nil
		} else {
			t := *expiresAt
			key.ExpiresAt = &t
		}
	}
	if isActive, ok := updates["is_active"].(bool); ok {
		key.IsActive = isActive
	}
}

func (m *MemoryManager) DeleteKey(ctx context.Context, keyID string) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	previous := cloneVirtualKey(key)
	delete(m.keys, keyID)
	delete(m.keyMap, key.Key)
	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.keyMap[previous.Key] = keyID
			m.mutex.Unlock()
			return fmt.Errorf("failed to persist virtual key deletion: %w", err)
		}
	}

	return nil
}

func (m *MemoryManager) ValidateKey(ctx context.Context, keyValue string, modelName string) (*VirtualKey, error) {
	now := time.Now()

	m.mutex.RLock()
	keyID, exists := m.keyMap[keyValue]
	if !exists {
		m.mutex.RUnlock()
		return nil, fmt.Errorf("key not found")
	}
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.RUnlock()
		return nil, fmt.Errorf("key not found")
	}

	needsRollover := needsBudgetRollover(key, now)
	if !needsRollover {
		if err := validateVirtualKeyLocked(key, modelName, now); err != nil {
			m.mutex.RUnlock()
			return nil, err
		}
		cloned := cloneVirtualKey(key)
		m.mutex.RUnlock()
		return cloned, nil
	}
	m.mutex.RUnlock()

	// Slow path: acquire write lock to roll over expired budget window atomically.
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	keyID, exists = m.keyMap[keyValue]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}
	key, exists = m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	var snapshot []*VirtualKey
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
		if m.store != nil {
			snapshot = m.snapshotLocked()
		}
	}

	err := validateVirtualKeyLocked(key, modelName, now)
	var cloned *VirtualKey
	if err == nil {
		cloned = cloneVirtualKey(key)
	}
	m.mutex.Unlock()

	if snapshot != nil {
		if persistErr := m.store.Save(ctx, snapshot); persistErr != nil && m.logger != nil {
			m.logger.Warn("failed to persist virtual key budget rollover", "key_id", keyID, "error", persistErr)
		}
	}

	if err != nil {
		return nil, err
	}
	return cloned, nil
}

func needsBudgetRollover(key *VirtualKey, now time.Time) bool {
	return key.BudgetDuration > 0 && key.BudgetResetAt != nil && !now.Before(*key.BudgetResetAt)
}

func rolloverBudgetWindowLocked(key *VirtualKey, now time.Time) {
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	key.UsageStats.TotalTokens = 0
	key.UsageStats.TotalRequests = 0
	key.UsageStats.TotalCost = 0

	nextReset := *key.BudgetResetAt
	for !nextReset.After(now) {
		nextReset = nextReset.Add(key.BudgetDuration)
	}
	key.BudgetResetAt = &nextReset
}

func validateVirtualKeyLocked(key *VirtualKey, modelName string, now time.Time) error {
	if !key.IsActive {
		return fmt.Errorf("key is inactive")
	}

	if key.ExpiresAt != nil && now.After(*key.ExpiresAt) {
		return fmt.Errorf("key has expired")
	}

	if len(key.Models) > 0 {
		allowed := false
		for _, allowedModel := range key.Models {
			if matchesAllowedModel(allowedModel, modelName) {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("model %s not allowed for this key", modelName)
		}
	}

	if key.UsageStats != nil {
		if key.MaxTokens != nil && key.UsageStats.TotalTokens >= *key.MaxTokens {
			return fmt.Errorf("token limit exceeded")
		}

		if key.MaxRequests != nil && key.UsageStats.TotalRequests >= *key.MaxRequests {
			return fmt.Errorf("request limit exceeded")
		}

		if key.Budget != nil && key.UsageStats.TotalCost >= *key.Budget {
			return fmt.Errorf("budget limit exceeded")
		}
	}

	return nil
}

func (m *MemoryManager) UpdateUsage(ctx context.Context, keyValue string, tokens int64, cost float64) error {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	keyID, exists := m.keyMap[keyValue]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return fmt.Errorf("key not found")
	}

	now := time.Now()
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	if needsBudgetRollover(key, now) {
		rolloverBudgetWindowLocked(key, now)
	}

	key.UsageStats.TotalTokens += tokens
	key.UsageStats.TotalRequests++
	key.UsageStats.TotalCost += cost
	key.UsageStats.LastUsed = &now

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			return fmt.Errorf("failed to persist virtual key usage: %w", err)
		}
	}

	return nil
}

// ResetBudget zeroes accumulated usage counters for keyID and advances BudgetResetAt if configured.
func (m *MemoryManager) ResetBudget(ctx context.Context, keyID string) (*VirtualKey, error) {
	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	previous := cloneVirtualKey(key)
	if key.UsageStats == nil {
		key.UsageStats = &UsageStats{}
	}
	key.UsageStats.TotalTokens = 0
	key.UsageStats.TotalRequests = 0
	key.UsageStats.TotalCost = 0
	if key.BudgetDuration > 0 {
		nextReset := time.Now().Add(key.BudgetDuration)
		key.BudgetResetAt = &nextReset
	}

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			m.keys[keyID] = previous
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key budget reset: %w", err)
		}
	}

	return cloned, nil
}

// RotateKey replaces the secret API key material for keyID with a newly generated key.
func (m *MemoryManager) RotateKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	newKeyValue, err := GenerateAPIKey()
	if err != nil {
		return nil, fmt.Errorf("failed to generate API key: %w", err)
	}

	unlockPersist := m.lockPersist()
	defer unlockPersist()

	m.mutex.Lock()
	key, exists := m.keys[keyID]
	if !exists {
		m.mutex.Unlock()
		return nil, fmt.Errorf("key not found")
	}

	oldKeyValue := key.Key
	delete(m.keyMap, oldKeyValue)
	key.Key = newKeyValue
	m.keyMap[newKeyValue] = keyID

	var snapshot []*VirtualKey
	if m.store != nil {
		snapshot = m.snapshotLocked()
	}
	cloned := cloneVirtualKey(key)
	m.mutex.Unlock()

	if m.store != nil {
		if err := m.store.Save(ctx, snapshot); err != nil {
			m.mutex.Lock()
			delete(m.keyMap, newKeyValue)
			key.Key = oldKeyValue
			m.keyMap[oldKeyValue] = keyID
			m.mutex.Unlock()
			return nil, fmt.Errorf("failed to persist virtual key rotation: %w", err)
		}
	}

	return cloned, nil
}

// matchesAllowedModel checks whether a requested model name matches an allowlist entry.
// Supported rules:
//   - exact match (allowed == requested)
//   - explicit wildcard ("*")
//   - explicit prefix wildcard (strings.HasSuffix(allowed, "*"))
//   - provider/region-prefixed exact or prefix-wildcard match against the final "/" segment
func matchesAllowedModel(allowed, requested string) bool {
	if allowed == "" {
		return false
	}
	if allowed == "*" {
		return true
	}
	if allowed == requested {
		return true
	}
	isPrefixWildcard := strings.HasSuffix(allowed, "*")
	prefix := ""
	if isPrefixWildcard {
		prefix = strings.TrimSuffix(allowed, "*")
		if strings.HasPrefix(requested, prefix) {
			return true
		}
	}
	if idx := strings.LastIndex(requested, "/"); idx >= 0 && idx < len(requested)-1 {
		modelSegment := requested[idx+1:]
		if allowed == modelSegment {
			return true
		}
		if isPrefixWildcard && strings.HasPrefix(modelSegment, prefix) {
			return true
		}
	}
	return false
}
