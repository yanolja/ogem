package auth

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/oauth2"
)

type failingKeyStore struct {
	loadKeys []*VirtualKey
	loadErr  error
	saveErr  error
	saves    int
}

func (f *failingKeyStore) Load(ctx context.Context) ([]*VirtualKey, error) {
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.loadKeys, nil
}

func (f *failingKeyStore) Save(ctx context.Context, keys []*VirtualKey) error {
	f.saves++
	return f.saveErr
}

type failingCacheStore struct {
	data    map[string][]byte
	loadErr error
	saveErr error
}

func (f *failingCacheStore) SaveCache(ctx context.Context, key string, value []byte, duration time.Duration) error {
	if f.saveErr != nil {
		return f.saveErr
	}
	if f.data == nil {
		f.data = make(map[string][]byte)
	}
	f.data[key] = append([]byte(nil), value...)
	return nil
}

func (f *failingCacheStore) LoadCache(ctx context.Context, key string) ([]byte, error) {
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.data[key], nil
}

type mockVirtualKeyManager struct {
	validateKey *VirtualKey
	validateErr error
	usageCalls  int
	lastKeyID   string
	lastTokens  int64
	lastReqs    int64
	lastCost    float64
	usageErr    error
}

func (m *mockVirtualKeyManager) CreateKey(ctx context.Context, req *KeyRequest) (*KeyResponse, error) {
	return nil, nil
}
func (m *mockVirtualKeyManager) ListKeys(ctx context.Context) ([]*VirtualKey, error) { return nil, nil }
func (m *mockVirtualKeyManager) DeleteKey(ctx context.Context, keyID string) error   { return nil }
func (m *mockVirtualKeyManager) GetKey(ctx context.Context, keyID string) (*VirtualKey, error) {
	return nil, nil
}
func (m *mockVirtualKeyManager) UpdateKey(ctx context.Context, keyID string, updates map[string]interface{}) (*VirtualKey, error) {
	return nil, nil
}
func (m *mockVirtualKeyManager) ValidateKey(ctx context.Context, key string) (*VirtualKey, error) {
	if m.validateErr != nil {
		return nil, m.validateErr
	}
	return m.validateKey, nil
}
func (m *mockVirtualKeyManager) UpdateUsage(ctx context.Context, keyID string, tokens int64, requests int64, cost float64) error {
	m.usageCalls++
	m.lastKeyID = keyID
	m.lastTokens = tokens
	m.lastReqs = requests
	m.lastCost = cost
	return m.usageErr
}

type failingAuthResponseWriter struct {
	header http.Header
	status int
}

func (f *failingAuthResponseWriter) Header() http.Header {
	if f.header == nil {
		f.header = make(http.Header)
	}
	return f.header
}

func (f *failingAuthResponseWriter) WriteHeader(code int) {
	f.status = code
}

func (f *failingAuthResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("broken writer")
}

func TestMemoryManager_ComprehensiveBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("NewPersistentMemoryManager load error and skips invalid records", func(t *testing.T) {
		_, err := NewPersistentMemoryManager(&failingKeyStore{loadErr: errors.New("disk error")}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to load virtual keys")

		store := &failingKeyStore{
			loadKeys: []*VirtualKey{
				nil,
				{ID: "", Key: "ogem-missing-id"},
				{ID: "key_no_secret", Key: ""},
				{ID: "key_valid", Key: "ogem-valid-secret", Name: "Loaded", IsActive: true, UsageStats: nil},
			},
		}
		mgr, err := NewPersistentMemoryManager(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)

		got, err := mgr.GetKey(ctx, "key_valid")
		require.NoError(t, err)
		require.NotNil(t, got.UsageStats)
		assert.Equal(t, "Loaded", got.Name)
	})

	t.Run("CreateKey validation, full fields, and rollback on save failure", func(t *testing.T) {
		mgr := NewMemoryManager()
		_, err := mgr.CreateKey(ctx, nil)
		require.Error(t, err)

		maxTok := int64(500)
		maxReq := int64(10)
		budget := 25.0
		exp := time.Now().Add(time.Hour)
		created, err := mgr.CreateKey(ctx, &KeyRequest{
			Name:           "Full Key",
			Description:    "All fields",
			Models:         []string{"gpt-6.2-sol"},
			MaxTokens:      &maxTok,
			MaxRequests:    &maxReq,
			Budget:         &budget,
			BudgetDuration: time.Hour,
			Metadata:       map[string]string{"env": "prod"},
			ExpiresAt:      &exp,
		})
		require.NoError(t, err)
		assert.Equal(t, int64(500), *created.MaxTokens)
		assert.Equal(t, int64(10), *created.MaxRequests)
		assert.Equal(t, "prod", created.Metadata["env"])
		require.NotNil(t, created.ExpiresAt)
		require.NotNil(t, created.BudgetResetAt)

		// Persistent rollback on Save failure
		store := &failingKeyStore{saveErr: errors.New("save failed")}
		pMgr, err := NewPersistentMemoryManager(store, nil)
		require.NoError(t, err)

		_, err = pMgr.CreateKey(ctx, &KeyRequest{Name: "Will Rollback"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to persist virtual key")
		keys, err := pMgr.ListKeys(ctx)
		require.NoError(t, err)
		assert.Empty(t, keys)
	})

	t.Run("GetKey, GetKeyByValue, UpdateKey, DeleteKey, ResetBudget, RotateKey error and rollback paths", func(t *testing.T) {
		store := &failingKeyStore{}
		mgr, err := NewPersistentMemoryManager(store, slog.New(slog.NewTextHandler(io.Discard, nil)))
		require.NoError(t, err)

		// Missing keys
		_, err = mgr.GetKey(ctx, "missing")
		require.Error(t, err)
		_, err = mgr.GetKeyByValue(ctx, "missing-val")
		require.Error(t, err)
		_, err = mgr.UpdateKey(ctx, "missing", map[string]interface{}{"name": "x"})
		require.Error(t, err)
		err = mgr.DeleteKey(ctx, "missing")
		require.Error(t, err)
		err = mgr.UpdateUsage(ctx, "missing", 10, 0.1)
		require.Error(t, err)
		_, err = mgr.ResetBudget(ctx, "missing")
		require.Error(t, err)
		_, err = mgr.RotateKey(ctx, "missing")
		require.Error(t, err)

		// Create a real key
		k, err := mgr.CreateKey(ctx, &KeyRequest{
			Name:           "Initial",
			BudgetDuration: time.Hour,
		})
		require.NoError(t, err)

		// Stale keyMap entry pointing to deleted key ID
		mgr.mutex.Lock()
		mgr.keyMap["stale-secret"] = "nonexistent-id"
		mgr.mutex.Unlock()
		_, err = mgr.GetKeyByValue(ctx, "stale-secret")
		require.Error(t, err)
		_, err = mgr.ValidateKey(ctx, "stale-secret", "gpt-6.2-sol")
		require.Error(t, err)
		err = mgr.UpdateUsage(ctx, "stale-secret", 1, 0.01)
		require.Error(t, err)

		// Now force store.Save to fail and verify rollback on UpdateKey, DeleteKey, ResetBudget, RotateKey, UpdateUsage
		store.saveErr = errors.New("store unavailable")

		_, err = mgr.UpdateKey(ctx, k.ID, map[string]interface{}{"name": "ShouldRollback"})
		require.Error(t, err)
		got, err := mgr.GetKey(ctx, k.ID)
		require.NoError(t, err)
		assert.Equal(t, "Initial", got.Name)

		err = mgr.DeleteKey(ctx, k.ID)
		require.Error(t, err)
		_, err = mgr.GetKeyByValue(ctx, k.Key)
		require.NoError(t, err)

		err = mgr.UpdateUsage(ctx, k.Key, 50, 0.5)
		require.Error(t, err)

		_, err = mgr.ResetBudget(ctx, k.ID)
		require.Error(t, err)

		_, err = mgr.RotateKey(ctx, k.ID)
		require.Error(t, err)
		got, err = mgr.GetKeyByValue(ctx, k.Key)
		require.NoError(t, err)
		assert.Equal(t, k.ID, got.ID)

		// Allow Save to succeed again and verify RotateKey & ResetBudget with UsageStats == nil
		store.saveErr = nil
		mgr.mutex.Lock()
		mgr.keys[k.ID].UsageStats = nil
		mgr.mutex.Unlock()

		resetKey, err := mgr.ResetBudget(ctx, k.ID)
		require.NoError(t, err)
		require.NotNil(t, resetKey.UsageStats)
		assert.Equal(t, int64(0), resetKey.UsageStats.TotalTokens)

		rotated, err := mgr.RotateKey(ctx, k.ID)
		require.NoError(t, err)
		assert.NotEqual(t, k.Key, rotated.Key)
		_, err = mgr.GetKeyByValue(ctx, k.Key)
		require.Error(t, err)
		got, err = mgr.GetKeyByValue(ctx, rotated.Key)
		require.NoError(t, err)
		assert.Equal(t, k.ID, got.ID)
	})

	t.Run("applyKeyUpdatesLocked covers all field branches including nil clears", func(t *testing.T) {
		mgr := NewMemoryManager()
		k, err := mgr.CreateKey(ctx, &KeyRequest{Name: "Start"})
		require.NoError(t, err)

		maxTok := int64(1000)
		maxReq := int64(50)
		budget := 42.5
		resetAt := time.Now().Add(2 * time.Hour)
		expAt := time.Now().Add(24 * time.Hour)
		durVal := 30 * time.Minute

		updated, err := mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"name":            "Updated Name",
			"description":     "Updated Desc",
			"models":          []string{"gpt-6.2-sol", "claude-*"},
			"max_tokens":      &maxTok,
			"max_requests":    &maxReq,
			"budget":          &budget,
			"budget_reset_at": &resetAt,
			"budget_duration": durVal,
			"metadata":        map[string]string{"tier": "enterprise"},
			"expires_at":      &expAt,
			"is_active":       false,
		})
		require.NoError(t, err)
		assert.Equal(t, "Updated Name", updated.Name)
		assert.Equal(t, "Updated Desc", updated.Description)
		assert.Equal(t, []string{"gpt-6.2-sol", "claude-*"}, updated.Models)
		assert.Equal(t, int64(1000), *updated.MaxTokens)
		assert.Equal(t, int64(50), *updated.MaxRequests)
		assert.InDelta(t, 42.5, *updated.Budget, 1e-9)
		assert.Equal(t, durVal, updated.BudgetDuration)
		assert.Equal(t, "enterprise", updated.Metadata["tier"])
		assert.False(t, updated.IsActive)

		// Clear all pointer/slice/map fields and zero duration
		cleared, err := mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"models":          ([]string)(nil),
			"max_tokens":      (*int64)(nil),
			"max_requests":    (*int64)(nil),
			"budget":          (*float64)(nil),
			"budget_reset_at": (*time.Time)(nil),
			"budget_duration": time.Duration(0),
			"metadata":        (map[string]string)(nil),
			"expires_at":      (*time.Time)(nil),
			"is_active":       true,
		})
		require.NoError(t, err)
		assert.Nil(t, cleared.Models)
		assert.Nil(t, cleared.MaxTokens)
		assert.Nil(t, cleared.MaxRequests)
		assert.Nil(t, cleared.Budget)
		assert.Nil(t, cleared.BudgetResetAt)
		assert.Equal(t, time.Duration(0), cleared.BudgetDuration)
		assert.Nil(t, cleared.Metadata)
		assert.Nil(t, cleared.ExpiresAt)
		assert.True(t, cleared.IsActive)

		// Set positive time.Duration when BudgetResetAt is nil -> auto-initializes BudgetResetAt
		withDur, err := mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"budget_duration": time.Hour,
		})
		require.NoError(t, err)
		require.NotNil(t, withDur.BudgetResetAt)

		// Clear via *time.Duration nil pointer
		clearedPtr, err := mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"budget_duration": (*time.Duration)(nil),
		})
		require.NoError(t, err)
		assert.Equal(t, time.Duration(0), clearedPtr.BudgetDuration)
		assert.Nil(t, clearedPtr.BudgetResetAt)

		// Set via positive *time.Duration when BudgetResetAt is nil
		posPtr := 2 * time.Hour
		withDurPtr, err := mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"budget_duration": &posPtr,
		})
		require.NoError(t, err)
		assert.Equal(t, 2*time.Hour, withDurPtr.BudgetDuration)
		require.NotNil(t, withDurPtr.BudgetResetAt)
	})

	t.Run("ValidateKey limits, rollover with nil UsageStats, failed persist log, and UpdateUsage rollover", func(t *testing.T) {
		store := &failingKeyStore{}
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		mgr, err := NewPersistentMemoryManager(store, logger)
		require.NoError(t, err)

		maxReq := int64(1)
		budget := 1.0
		k, err := mgr.CreateKey(ctx, &KeyRequest{
			Name:           "Limits Key",
			MaxRequests:    &maxReq,
			Budget:         &budget,
			BudgetDuration: time.Minute,
		})
		require.NoError(t, err)

		// Inactive key fails validation
		_, err = mgr.UpdateKey(ctx, k.ID, map[string]interface{}{"is_active": false})
		require.NoError(t, err)
		_, err = mgr.ValidateKey(ctx, k.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inactive")

		// Expired key fails validation
		past := time.Now().Add(-time.Hour)
		_, err = mgr.UpdateKey(ctx, k.ID, map[string]interface{}{
			"is_active":  true,
			"expires_at": &past,
		})
		require.NoError(t, err)
		_, err = mgr.ValidateKey(ctx, k.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "expired")

		// Clear expiry, exceed request limit
		_, err = mgr.UpdateKey(ctx, k.ID, map[string]interface{}{"expires_at": (*time.Time)(nil)})
		require.NoError(t, err)
		require.NoError(t, mgr.UpdateUsage(ctx, k.Key, 10, 0.1))
		_, err = mgr.ValidateKey(ctx, k.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "request limit exceeded")

		// Raise request limit, exceed budget limit
		highReq := int64(100)
		_, err = mgr.UpdateKey(ctx, k.ID, map[string]interface{}{"max_requests": &highReq})
		require.NoError(t, err)
		require.NoError(t, mgr.UpdateUsage(ctx, k.Key, 10, 2.0))
		_, err = mgr.ValidateKey(ctx, k.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "budget limit exceeded")

		// Force budget rollover with UsageStats == nil, inactive key, and failing store.Save -> logs warning and returns validation error
		expiredWindow := time.Now().Add(-2 * time.Minute)
		mgr.mutex.Lock()
		mgr.keys[k.ID].UsageStats = nil
		mgr.keys[k.ID].BudgetResetAt = &expiredWindow
		mgr.keys[k.ID].IsActive = false
		mgr.mutex.Unlock()
		store.saveErr = errors.New("save rollover failed")

		_, err = mgr.ValidateKey(ctx, k.Key, "gpt-6.2-sol")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "inactive")

		// UpdateUsage when UsageStats == nil and budget window expired
		store.saveErr = nil
		mgr.mutex.Lock()
		mgr.keys[k.ID].UsageStats = nil
		mgr.keys[k.ID].BudgetResetAt = &expiredWindow
		mgr.keys[k.ID].IsActive = true
		mgr.mutex.Unlock()
		require.NoError(t, mgr.UpdateUsage(ctx, k.Key, 25, 0.25))
		after, err := mgr.GetKey(ctx, k.ID)
		require.NoError(t, err)
		assert.Equal(t, int64(25), after.UsageStats.TotalTokens)
		assert.Equal(t, int64(1), after.UsageStats.TotalRequests)
	})
}

func TestGateAndAuthContext_UncoveredPaths(t *testing.T) {
	t.Run("cloneVirtualKey nil and GetAuthContextFromRequest nil", func(t *testing.T) {
		assert.Nil(t, cloneVirtualKey(nil))
		assert.Nil(t, GetAuthContextFromRequest(nil))
	})

	t.Run("GuardFunc nil, DenyAllGuard, Enforce, Protect", func(t *testing.T) {
		var nilFunc GuardFunc
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		assert.Equal(t, DecisionForbidden, nilFunc.Authorize(req))
		assert.Equal(t, DecisionForbidden, DenyAllGuard().Authorize(req))

		wNil := httptest.NewRecorder()
		assert.False(t, Enforce(nil, wNil, req))
		assert.Equal(t, http.StatusForbidden, wNil.Code)

		allow := GuardFunc(func(*http.Request) Decision { return DecisionAllow })
		wAllow := httptest.NewRecorder()
		assert.True(t, Enforce(allow, wAllow, req))

		called := false
		h := Protect(allow, func(w http.ResponseWriter, r *http.Request) {
			called = true
			w.WriteHeader(http.StatusOK)
		})
		wOK := httptest.NewRecorder()
		h(wOK, req)
		assert.True(t, called)
		assert.Equal(t, http.StatusOK, wOK.Code)
	})

	t.Run("Identity edge cases and nil context", func(t *testing.T) {
		assert.Equal(t, RoleAnonymous, VirtualKeyIdentity(nil).Role())
		assert.Equal(t, RoleAnonymous, VirtualKeyIdentity(&VirtualKey{}).Role())

		anon := AnonymousIdentity()
		vk, ok := anon.VirtualKey()
		assert.False(t, ok)
		assert.Nil(t, vk)
		assert.Equal(t, "", anon.KeyID())

		var nilCtx context.Context
		assert.Equal(t, RoleAnonymous, IdentityFromContext(nilCtx).Role())
	})

	t.Run("Gate MasterGuard, Middleware, RequireMaster, and Authenticate edge cases", func(t *testing.T) {
		var nilGate *Gate
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		assert.Equal(t, DecisionForbidden, nilGate.MasterGuard().Authorize(req))
		_, dec := nilGate.Authenticate(req)
		assert.Equal(t, DecisionUnauthorized, dec)

		gate := NewGate(GateConfig{
			APIKey:    NewSecret("api-secret"),
			MasterKey: NewSecret("master-secret"),
		})

		// Whitespace-only x-api-key rejected
		reqWS := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		reqWS.Header.Set("x-api-key", "   ")
		_, dec = gate.Authenticate(reqWS)
		assert.Equal(t, DecisionUnauthorized, dec)

		// Middleware rejects unauthenticated and passes Identity when authenticated
		mw := gate.Middleware(func(w http.ResponseWriter, r *http.Request) {
			id := IdentityFromContext(r.Context())
			assert.True(t, id.IsMaster())
			w.WriteHeader(http.StatusAccepted)
		})
		wUnauth := httptest.NewRecorder()
		mw(wUnauth, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
		assert.Equal(t, http.StatusUnauthorized, wUnauth.Code)

		reqAuth := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		reqAuth.Header.Set("Authorization", "Bearer api-secret")
		wAuth := httptest.NewRecorder()
		mw(wAuth, reqAuth)
		assert.Equal(t, http.StatusAccepted, wAuth.Code)

		// RequireMaster
		rm := gate.RequireMaster(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})
		wForb := httptest.NewRecorder()
		reqWrong := httptest.NewRequest(http.MethodPost, "/admin", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong")
		rm(wForb, reqWrong)
		assert.Equal(t, http.StatusForbidden, wForb.Code)

		wMaster := httptest.NewRecorder()
		reqMaster := httptest.NewRequest(http.MethodPost, "/admin", nil)
		reqMaster.Header.Set("Authorization", "Bearer master-secret")
		rm(wMaster, reqMaster)
		assert.Equal(t, http.StatusNoContent, wMaster.Code)
	})
}

func TestStore_ErrorBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("marshalKeySnapshot and unmarshalKeySnapshot edge cases", func(t *testing.T) {
		nan := math.NaN()
		_, err := marshalKeySnapshot([]*VirtualKey{{ID: "k1", Key: "v1", Budget: &nan}})
		require.Error(t, err)

		res, err := unmarshalKeySnapshot(nil)
		require.NoError(t, err)
		assert.Nil(t, res)

		_, err = unmarshalKeySnapshot([]byte(`not-json`))
		require.Error(t, err)

		_, err = unmarshalKeySnapshot([]byte(`{"version":99,"keys":[]}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported")

		// Skips nil/empty entries and initializes nil UsageStats
		parsed, err := unmarshalKeySnapshot([]byte(`{"version":1,"keys":[null,{"id":"","key":"x"},{"id":"k1","key":""},{"id":"k2","key":"v2"}]}`))
		require.NoError(t, err)
		require.Len(t, parsed, 1)
		assert.Equal(t, "k2", parsed[0].ID)
		require.NotNil(t, parsed[0].UsageStats)
	})

	t.Run("NewFileKeyStore and FileKeyStore Load/Save error branches", func(t *testing.T) {
		_, err := NewFileKeyStore("")
		require.Error(t, err)
		_, err = NewFileKeyStore(".")
		require.Error(t, err)
		_, err = NewFileKeyStore("/")
		require.Error(t, err)

		tmpDir := t.TempDir()
		blockerFile := filepath.Join(tmpDir, "not-a-dir")
		require.NoError(t, os.WriteFile(blockerFile, []byte("x"), 0o600))
		_, err = NewFileKeyStore(filepath.Join(blockerFile, "keys.json"))
		require.Error(t, err)

		storePath := filepath.Join(tmpDir, "sub", "keys.json")
		store, err := NewFileKeyStore(storePath)
		require.NoError(t, err)

		// Canceled context on Load and Save
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = store.Load(canceledCtx)
		require.ErrorIs(t, err, context.Canceled)
		err = store.Save(canceledCtx, nil)
		require.ErrorIs(t, err, context.Canceled)

		// Marshal error in Save
		nan := math.NaN()
		err = store.Save(ctx, []*VirtualKey{{ID: "k1", Key: "v1", Budget: &nan}})
		require.Error(t, err)

		// Target path is a non-empty directory -> ReadFile error on Load and Rename error on Save
		dirAsFile := filepath.Join(tmpDir, "dir-as-file")
		require.NoError(t, os.MkdirAll(filepath.Join(dirAsFile, "nested"), 0o700))
		dirStore, err := NewFileKeyStore(dirAsFile)
		require.NoError(t, err)
		_, err = dirStore.Load(ctx)
		require.Error(t, err)
		err = dirStore.Save(ctx, []*VirtualKey{{ID: "k1", Key: "v1"}})
		require.Error(t, err)

		// Missing directory -> OpenRoot error on Load
		missingDirStore := &FileKeyStore{
			dir:  filepath.Join(tmpDir, "does-not-exist"),
			name: "keys.json",
			path: filepath.Join(tmpDir, "does-not-exist", "keys.json"),
		}
		_, err = missingDirStore.Load(ctx)
		require.Error(t, err)

		// Save where dir is blocked by a regular file -> MkdirAll error
		blockedSaveStore := &FileKeyStore{
			dir:  blockerFile,
			name: "keys.json",
			path: filepath.Join(blockerFile, "keys.json"),
		}
		err = blockedSaveStore.Save(ctx, []*VirtualKey{{ID: "k1", Key: "v1"}})
		require.Error(t, err)
	})

	t.Run("StateKeyStore validation, nil ctx, and backing errors", func(t *testing.T) {
		_, err := NewStateKeyStore(nil, "", 0)
		require.Error(t, err)

		cache := &failingCacheStore{}
		sks, err := NewStateKeyStore(cache, "", 0)
		require.NoError(t, err)
		assert.Equal(t, defaultStateKeyName, sks.storageKey)
		assert.Equal(t, defaultStateKeyTTL, sks.ttl)

		var nilCtx context.Context
		require.NoError(t, sks.Save(nilCtx, []*VirtualKey{{ID: "k1", Key: "v1"}}))
		loaded, err := sks.Load(nilCtx)
		require.NoError(t, err)
		require.Len(t, loaded, 1)

		nan := math.NaN()
		err = sks.Save(ctx, []*VirtualKey{{ID: "k1", Key: "v1", Budget: &nan}})
		require.Error(t, err)

		cache.loadErr = errors.New("valkey down")
		_, err = sks.Load(ctx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to load virtual keys")

		cache.saveErr = errors.New("valkey write error")
		err = sks.Save(ctx, []*VirtualKey{{ID: "k1", Key: "v1"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to save virtual keys")
	})
}

func TestEnhancedAuthManager_UncoveredBranches(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("NewUnifiedAuthManager fails with invalid OAuth2 config", func(t *testing.T) {
		_, err := NewUnifiedAuthManager(&EnhancedAuthConfig{
			OAuth2: map[string]*OAuth2Config{
				"bad": {Provider: "unsupported"},
			},
		}, nil, logger)
		require.Error(t, err)
	})

	t.Run("AuthenticateRequest header errors, virtual key auth, permissions, roles, middleware, and TrackVirtualKeyUsage", func(t *testing.T) {
		vkm := &mockVirtualKeyManager{
			validateKey: &VirtualKey{ID: "vk-42", Key: "ogem-vk-42", Name: "Worker"},
		}
		cfg := DefaultEnhancedAuthConfig()
		cfg.MasterAPIKey = "master-key-1"
		cfg.JWT.SigningKey = []byte("secret-signing-key-32-bytes-long!")
		cfg.DefaultRoles = []string{"member"}
		cfg.DefaultPermissions = []string{"chat:*", "models:read"}

		uam, err := NewUnifiedAuthManager(cfg, vkm, logger)
		require.NoError(t, err)

		// Missing Authorization
		_, err = uam.AuthenticateRequest(httptest.NewRequest(http.MethodGet, "/", nil))
		require.Error(t, err)

		// Malformed Authorization
		reqBadFmt := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBadFmt.Header.Set("Authorization", "SingleToken")
		_, err = uam.AuthenticateRequest(reqBadFmt)
		require.Error(t, err)

		// Basic auth rejected
		reqBasic := httptest.NewRequest(http.MethodGet, "/", nil)
		reqBasic.Header.Set("Authorization", "Basic dXNlcjpwYXNz")
		_, err = uam.AuthenticateRequest(reqBasic)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "basic authentication")

		// Unknown scheme rejected
		reqDigest := httptest.NewRequest(http.MethodGet, "/", nil)
		reqDigest.Header.Set("Authorization", "Digest abc")
		_, err = uam.AuthenticateRequest(reqDigest)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported authentication scheme")

		// Virtual key bearer auth succeeds
		reqVK := httptest.NewRequest(http.MethodGet, "/", nil)
		reqVK.Header.Set("Authorization", "Bearer ogem-vk-42")
		authCtx, err := uam.AuthenticateRequest(reqVK)
		require.NoError(t, err)
		assert.Equal(t, "virtual:vk-42", authCtx.UserID)

		// ValidatePermission branches
		assert.False(t, uam.ValidatePermission(nil, "chat:create"))
		assert.False(t, uam.ValidatePermission(&AuthContext{}, "chat:create"))
		assert.True(t, uam.ValidatePermission(authCtx, "chat:create"))   // prefix wildcard chat:*
		assert.True(t, uam.ValidatePermission(authCtx, "models:read"))   // exact match
		assert.False(t, uam.ValidatePermission(authCtx, "image:create")) // denied
		assert.True(t, uam.ValidatePermission(&AuthContext{Claims: map[string]interface{}{"permissions": []string{"*"}}}, "anything"))
		assert.True(t, uam.ValidatePermission(&AuthContext{Claims: map[string]interface{}{"roles": []string{"admin"}}}, "anything"))

		// ValidateRole branches
		assert.False(t, uam.ValidateRole(nil, "member"))
		assert.False(t, uam.ValidateRole(&AuthContext{}, "member"))
		assert.True(t, uam.ValidateRole(authCtx, "member"))
		assert.False(t, uam.ValidateRole(authCtx, "admin"))

		// GetAuthContextFromContext with nil context
		var nilCtx context.Context
		_, err = GetAuthContextFromContext(nilCtx)
		require.Error(t, err)

		// RequirePermission & RequireRole without auth context -> 401
		permMW := uam.RequirePermission("chat:create")(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		w401 := httptest.NewRecorder()
		permMW(w401, httptest.NewRequest(http.MethodGet, "/", nil))
		assert.Equal(t, http.StatusUnauthorized, w401.Code)

		roleMW := uam.RequireRole("member")(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		w401Role := httptest.NewRecorder()
		roleMW(w401Role, httptest.NewRequest(http.MethodGet, "/", nil))
		assert.Equal(t, http.StatusUnauthorized, w401Role.Code)

		// TrackVirtualKeyUsage:
		// 1) no auth context -> nil
		require.NoError(t, uam.TrackVirtualKeyUsage(context.Background(), 10, 1, 0.01))
		assert.Equal(t, 0, vkm.usageCalls)

		// 2) non-virtual method (master) -> nil
		masterCtx := WithAuthContext(context.Background(), &AuthContext{
			UserID: "master",
			Claims: map[string]interface{}{"method": string(AuthMethodMaster)},
		})
		require.NoError(t, uam.TrackVirtualKeyUsage(masterCtx, 10, 1, 0.01))
		assert.Equal(t, 0, vkm.usageCalls)

		// 3) virtual method missing virtual_key claim -> nil
		missingVKCtx := WithAuthContext(context.Background(), &AuthContext{
			UserID: "virtual:x",
			Claims: map[string]interface{}{"method": string(AuthMethodVirtual)},
		})
		require.NoError(t, uam.TrackVirtualKeyUsage(missingVKCtx, 10, 1, 0.01))
		assert.Equal(t, 0, vkm.usageCalls)

		// 4) virtual key present -> updates usage
		vkCtx := WithAuthContext(context.Background(), authCtx)
		require.NoError(t, uam.TrackVirtualKeyUsage(vkCtx, 123, 2, 0.45))
		assert.Equal(t, 1, vkm.usageCalls)
		assert.Equal(t, "vk-42", vkm.lastKeyID)
		assert.Equal(t, int64(123), vkm.lastTokens)
		assert.Equal(t, int64(2), vkm.lastReqs)
		assert.InDelta(t, 0.45, vkm.lastCost, 1e-9)

		// 5) virtual key manager nil -> error
		uamNoVKM, err := NewUnifiedAuthManager(cfg, nil, logger)
		require.NoError(t, err)
		err = uamNoVKM.TrackVirtualKeyUsage(vkCtx, 10, 1, 0.01)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not available")
	})

	t.Run("UnifiedAuthManager HandleOAuth2Callback error branches", func(t *testing.T) {
		// Exchange fails
		localBase := "http://127.0.0.1:1"
		uamNoJWT, err := NewUnifiedAuthManager(&EnhancedAuthConfig{
			OAuth2: map[string]*OAuth2Config{
				"generic": {
					Provider: "generic",
					ClientID: "cid",
					AuthURL:  localBase + "/auth",
					TokenURL: localBase + "/token",
				},
			},
		}, nil, logger)
		require.NoError(t, err)
		_, _, _, err = uamNoJWT.HandleOAuth2Callback("unknown", "code")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to exchange code")

		// Exchange succeeds, UserInfo fails (401), then UserInfo succeeds, JWT generation fails because jwtManager == nil
		failUserInfo := true
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "token_type": "Bearer"})
			case "/userinfo":
				if failUserInfo {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"id": "u1", "email": "u1@example.com", "login": "u1"})
			}
		}))
		defer srv.Close()

		uamOAuthOnly, err := NewUnifiedAuthManager(&EnhancedAuthConfig{
			OAuth2: map[string]*OAuth2Config{
				"custom": {
					Provider:    "generic",
					ClientID:    "cid",
					AuthURL:     srv.URL + "/auth",
					TokenURL:    srv.URL + "/token",
					UserInfoURL: srv.URL + "/userinfo",
				},
			},
		}, nil, logger)
		require.NoError(t, err)

		_, _, _, err = uamOAuthOnly.HandleOAuth2Callback("custom", "code1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get user info")

		failUserInfo = false
		_, _, _, err = uamOAuthOnly.HandleOAuth2Callback("custom", "code1")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to generate JWT tokens")
	})
}

func TestJWTAndOAuth2_AdditionalErrorBranches(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("JWTManager nil, unsupported alg, signing error, audience/issuer errors, and HTTP handler edges", func(t *testing.T) {
		var nilMgr *JWTManager
		_, _, err := nilMgr.GenerateToken("u", "e", "n", nil, nil, "", "")
		require.Error(t, err)
		_, err = nilMgr.ValidateToken("tok")
		require.Error(t, err)

		var nilCtx context.Context
		_, err = GetClaimsFromContext(nilCtx)
		require.Error(t, err)

		// Unsupported algorithm
		badAlg := NewJWTManager(&JWTConfig{Algorithm: "ES256", SigningKey: []byte("k")}, logger)
		_, _, err = badAlg.GenerateToken("u", "e", "n", nil, nil, "", "")
		require.Error(t, err)

		// Valid token generated by HS256, validated with unsupported alg manager
		hs := NewJWTManager(&JWTConfig{
			Algorithm:         "HS256",
			SigningKey:        []byte("hs256-secret-key-for-testing-12345"),
			TokenExpiration:   time.Hour,
			RefreshExpiration: 2 * time.Hour,
			Issuer:            "iss-a",
			Audience:          "aud-a",
		}, logger)
		acc, ref, err := hs.GenerateToken("u1", "u1@example.com", "user1", []string{"user"}, []string{"chat:create"}, "t1", "org1")
		require.NoError(t, err)
		_, err = badAlg.ValidateToken(acc)
		require.Error(t, err)

		// Wrong issuer & wrong audience
		wrongIss := NewJWTManager(&JWTConfig{
			Algorithm:  "HS256",
			SigningKey: []byte("hs256-secret-key-for-testing-12345"),
			Issuer:     "iss-b",
			Audience:   "aud-a",
		}, logger)
		_, err = wrongIss.ValidateToken(acc)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid issuer")

		wrongAud := NewJWTManager(&JWTConfig{
			Algorithm:  "HS256",
			SigningKey: []byte("hs256-secret-key-for-testing-12345"),
			Issuer:     "iss-a",
			Audience:   "aud-b",
		}, logger)
		_, err = wrongAud.ValidateToken(acc)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid audience")

		// Invalid signing key type for HS256 causes SignedString failure
		badSignKey := NewJWTManager(&JWTConfig{
			Algorithm:         "HS256",
			SigningKey:        12345, // invalid for HMAC
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
			CredentialVerifier: func(ctx context.Context, username, password string) (*AuthenticatedUser, error) {
				return &AuthenticatedUser{UserID: "u1", Username: username}, nil
			},
		}, logger)
		_, _, err = badSignKey.GenerateToken("u1", "e", "u", nil, nil, "", "")
		require.Error(t, err)

		// HandleLogin: method not allowed, nil body, oversized body, GenerateToken failure, encode failure
		w405 := httptest.NewRecorder()
		hs.HandleLogin(w405, httptest.NewRequest(http.MethodGet, "/auth/jwt/login", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, w405.Code)

		reqNilBody := httptest.NewRequest(http.MethodPost, "/auth/jwt/login", nil)
		reqNilBody.Body = nil
		wNilBody := httptest.NewRecorder()
		hs.HandleLogin(wNilBody, reqNilBody)
		assert.Equal(t, http.StatusBadRequest, wNilBody.Code)

		bigBody := `{"username":"` + strings.Repeat("a", int(maxAuthBodyBytes)+64) + `","password":"p"}`
		wBig := httptest.NewRecorder()
		hs.HandleLogin(wBig, httptest.NewRequest(http.MethodPost, "/auth/jwt/login", strings.NewReader(bigBody)))
		assert.Equal(t, http.StatusRequestEntityTooLarge, wBig.Code)

		wSignErr := httptest.NewRecorder()
		badSignKey.HandleLogin(wSignErr, httptest.NewRequest(http.MethodPost, "/auth/jwt/login", strings.NewReader(`{"username":"alice","password":"pw"}`)))
		assert.Equal(t, http.StatusInternalServerError, wSignErr.Code)

		// Login response write error logged cleanly
		hsWithVerifier := NewJWTManager(&JWTConfig{
			Algorithm:         "HS256",
			SigningKey:        []byte("hs256-secret-key-for-testing-12345"),
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
			Issuer:            "iss-a",
			Audience:          "aud-a",
			CredentialVerifier: func(ctx context.Context, username, password string) (*AuthenticatedUser, error) {
				return &AuthenticatedUser{UserID: "u1", Username: username}, nil
			},
		}, logger)
		fwLogin := &failingAuthResponseWriter{}
		hsWithVerifier.HandleLogin(fwLogin, httptest.NewRequest(http.MethodPost, "/auth/jwt/login", strings.NewReader(`{"username":"alice","password":"pw"}`)))

		// HandleRefresh: method not allowed, nil manager, nil body, oversized body, bad JSON, subject fallback, RS256 valid verify + bad signing key, encode error
		wRef405 := httptest.NewRecorder()
		hs.HandleRefresh(wRef405, httptest.NewRequest(http.MethodGet, "/auth/jwt/refresh", nil))
		assert.Equal(t, http.StatusMethodNotAllowed, wRef405.Code)

		wRef501 := httptest.NewRecorder()
		nilMgr.HandleRefresh(wRef501, httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", strings.NewReader(`{}`)))
		assert.Equal(t, http.StatusNotImplemented, wRef501.Code)

		reqRefNil := httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", nil)
		reqRefNil.Body = nil
		wRefNil := httptest.NewRecorder()
		hs.HandleRefresh(wRefNil, reqRefNil)
		assert.Equal(t, http.StatusBadRequest, wRefNil.Code)

		wRefBig := httptest.NewRecorder()
		hs.HandleRefresh(wRefBig, httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", strings.NewReader(bigBody)))
		assert.Equal(t, http.StatusRequestEntityTooLarge, wRefBig.Code)

		wRefBadJSON := httptest.NewRecorder()
		hs.HandleRefresh(wRefBadJSON, httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", strings.NewReader(`{bad`)))
		assert.Equal(t, http.StatusBadRequest, wRefBadJSON.Code)

		// Token with empty UserID and non-empty Subject hits subject fallback
		subOnlyTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, &JWTClaims{
			RegisteredClaims: jwt.RegisteredClaims{
				Issuer:    "iss-a",
				Subject:   "sub-99",
				Audience:  []string{"aud-a"},
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
				IssuedAt:  jwt.NewNumericDate(time.Now()),
			},
		}).SignedString([]byte("hs256-secret-key-for-testing-12345"))
		require.NoError(t, err)

		fwRef := &failingAuthResponseWriter{}
		hs.HandleRefresh(fwRef, httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", strings.NewReader(`{"refresh_token":"`+subOnlyTok+`"}`)))

		// RS256 manager with valid VerificationKey and invalid SigningKey -> ValidateToken passes, GenerateToken fails!
		privKey, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		rsGood := NewJWTManager(&JWTConfig{
			Algorithm:         "RS256",
			SigningKey:        privKey,
			VerificationKey:   &privKey.PublicKey,
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
			Issuer:            "iss-rs",
			Audience:          "aud-rs",
		}, logger)
		_, rsRef, err := rsGood.GenerateToken("u1", "e", "n", nil, nil, "", "")
		require.NoError(t, err)

		rsBrokenSign := NewJWTManager(&JWTConfig{
			Algorithm:         "RS256",
			SigningKey:        "not-an-rsa-key",
			VerificationKey:   &privKey.PublicKey,
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
			Issuer:            "iss-rs",
			Audience:          "aud-rs",
		}, logger)
		_, err = rsBrokenSign.RefreshToken(rsRef, []string{"user"}, nil, "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to generate new access token")

		wRef500 := httptest.NewRecorder()
		rsBrokenSign.HandleRefresh(wRef500, httptest.NewRequest(http.MethodPost, "/auth/jwt/refresh", strings.NewReader(`{"refresh_token":"`+rsRef+`"}`)))
		assert.Equal(t, http.StatusInternalServerError, wRef500.Code)

		// Unused ref check
		assert.NotEmpty(t, ref)
	})

	t.Run("readBoundedPEMFile edge cases", func(t *testing.T) {
		_, err := readBoundedPEMFile("")
		require.Error(t, err)
		_, err = readBoundedPEMFile("bad\x00path.pem")
		require.Error(t, err)
		_, err = readBoundedPEMFile("../secret.pem")
		require.Error(t, err)
		_, err = readBoundedPEMFile(".")
		require.Error(t, err)

		dir := t.TempDir()
		subDir := filepath.Join(dir, "subdir")
		require.NoError(t, os.MkdirAll(subDir, 0o700))
		_, err = readBoundedPEMFile(subDir)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "regular file")

		oversized := filepath.Join(dir, "huge.pem")
		require.NoError(t, os.WriteFile(oversized, bytes.Repeat([]byte("A"), int(maxPEMKeyFileBytes)+16), 0o600))
		_, err = readBoundedPEMFile(oversized)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds maximum allowed size")
	})

	t.Run("OAuth2Manager additional branches", func(t *testing.T) {
		var nilOAuth *OAuth2Manager
		assert.NotPanics(t, func() { nilOAuth.SetRoleResolver(nil) })

		// resolveUserRoles with nil roleResolver and nil jwtManager returns defaults
		localBase := "http://127.0.0.1"
		mgrNoJWT, err := NewOAuth2Manager(map[string]*OAuth2Config{
			"generic": {
				Provider: "generic",
				ClientID: "cid",
				AuthURL:  localBase + "/auth",
				TokenURL: localBase + "/token",
			},
		}, nil, logger)
		require.NoError(t, err)
		roles, perms, err := mgrNoJWT.resolveUserRoles(context.Background(), "generic:1")
		require.NoError(t, err)
		assert.Equal(t, []string{"user"}, roles)
		assert.NotEmpty(t, perms)

		// Generic without user_info_url fails GetUserInfo
		_, err = mgrNoJWT.GetUserInfo("generic", &oauth2.Token{AccessToken: "tok"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "user info URL not configured")

		// Local server for github/microsoft username fallback, bad JSON, and callback failure branches
		var userInfoMode int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/token":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "token_type": "Bearer"})
			case "/userinfo":
				switch userInfoMode {
				case 0:
					_ = json.NewEncoder(w).Encode(map[string]any{"id": "1", "name": "Octocat", "email": "octo@example.com"})
				case 1:
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`not-json`))
				}
			}
		}))
		defer srv.Close()

		badSignJWT := NewJWTManager(&JWTConfig{
			Algorithm:         "HS256",
			SigningKey:        12345, // fails GenerateToken
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
		}, logger)
		mgr, err := NewOAuth2Manager(map[string]*OAuth2Config{
			"github": {
				Provider:    "generic",
				ClientID:    "cid",
				AuthURL:     srv.URL + "/auth",
				TokenURL:    srv.URL + "/token",
				UserInfoURL: srv.URL + "/userinfo",
			},
			"microsoft": {
				Provider:    "generic",
				ClientID:    "cid",
				AuthURL:     srv.URL + "/auth",
				TokenURL:    srv.URL + "/token",
				UserInfoURL: srv.URL + "/userinfo",
			},
		}, badSignJWT, logger)
		require.NoError(t, err)

		// GitHub fallback: Username == "" -> Name
		ghInfo, err := mgr.GetUserInfo("github", &oauth2.Token{AccessToken: "tok"})
		require.NoError(t, err)
		assert.Equal(t, "Octocat", ghInfo.Username)

		// Microsoft fallback: Username == "" -> Email
		msInfo, err := mgr.GetUserInfo("microsoft", &oauth2.Token{AccessToken: "tok"})
		require.NoError(t, err)
		assert.Equal(t, "octo@example.com", msInfo.Username)

		// Invalid JSON from userinfo
		userInfoMode = 1
		_, err = mgr.GetUserInfo("github", &oauth2.Token{AccessToken: "tok"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to decode user info")

		// HandleOAuth2Login missing provider and invalid provider
		wLogin1 := httptest.NewRecorder()
		mgr.HandleOAuth2Login(wLogin1, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login", nil))
		assert.Equal(t, http.StatusBadRequest, wLogin1.Code)

		wLogin2 := httptest.NewRecorder()
		mgr.HandleOAuth2Login(wLogin2, httptest.NewRequest(http.MethodGet, "/auth/oauth2/login?provider=nope", nil))
		assert.Equal(t, http.StatusBadRequest, wLogin2.Code)

		// HandleOAuth2Callback: missing provider, GenerateToken error, and encode error
		wCb1 := httptest.NewRecorder()
		mgr.HandleOAuth2Callback(wCb1, httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback", nil))
		assert.Equal(t, http.StatusBadRequest, wCb1.Code)

		userInfoMode = 0
		reqCbFail := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=github&state=st1&code=c1", nil)
		reqCbFail.AddCookie(&http.Cookie{
			Name:     "oauth_state",
			Value:    "st1",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
		wCb500 := httptest.NewRecorder()
		mgr.HandleOAuth2Callback(wCb500, reqCbFail)
		assert.Equal(t, http.StatusInternalServerError, wCb500.Code)

		// Valid JWT manager with failing writer hits encode error branch
		mgr.jwtManager = NewJWTManager(&JWTConfig{
			Algorithm:         "HS256",
			SigningKey:        []byte("hs256-secret-key-for-testing-12345"),
			TokenExpiration:   time.Hour,
			RefreshExpiration: time.Hour,
			Issuer:            "iss",
			Audience:          "aud",
		}, logger)
		reqCbOK := httptest.NewRequest(http.MethodGet, "/auth/oauth2/callback?provider=github&state=st2&code=c2", nil)
		reqCbOK.AddCookie(&http.Cookie{
			Name:     "oauth_state",
			Value:    "st2",
			HttpOnly: true,
			Secure:   true,
			SameSite: http.SameSiteLaxMode,
		})
		fwCb := &failingAuthResponseWriter{}
		mgr.HandleOAuth2Callback(fwCb, reqCbOK)

		// Closed server -> transport error in GetUserInfo
		srv.Close()
		_, err = mgr.GetUserInfo("github", &oauth2.Token{AccessToken: "tok"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to fetch user info")
	})
}
