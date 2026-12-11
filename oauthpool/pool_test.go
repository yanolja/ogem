package oauthpool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolDisabledIsInert(t *testing.T) {
	storeDir := filepath.Join(t.TempDir(), "should-not-be-created")
	cfg := DefaultConfig()
	cfg.StoreDir = storeDir

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool(disabled) failed: %v", err)
	}
	if pool.Enabled() {
		t.Fatal("expected pool.Enabled() == false")
	}
	if _, err := os.Stat(storeDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled pool must not create StoreDir on disk, stat err=%v", err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("Start on disabled pool should be no-op, got %v", err)
	}
	if _, err := pool.SelectAccount(context.Background(), ProviderClaude, "claude-sonnet-4-6"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("expected ErrDisabled, got %v", err)
	}
	if got := pool.ListAccounts(); len(got) != 0 {
		t.Fatalf("expected 0 accounts on disabled pool, got %d", len(got))
	}
	if st := pool.Status(); st.Enabled {
		t.Fatalf("expected Status().Enabled == false, got %+v", st)
	}
	if err := pool.Close(); err != nil {
		t.Fatalf("Close on disabled pool failed: %v", err)
	}
}

func TestPoolMinHeapAutoRefreshOrderingAndBackoffUnderRace(t *testing.T) {
	var (
		mu              sync.Mutex
		refreshOrder    []string
		transientFails  = map[string]int{"acct-sooner": 1}
		refreshComplete = make(chan string, 10)
	)

	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.FormValue("refresh_token")

		mu.Lock()
		var acctID string
		switch rt {
		case "rt-sooner-v1":
			acctID = "acct-sooner"
		case "rt-later-v1":
			acctID = "acct-later"
		default:
			acctID = "unknown-" + rt
		}
		if transientFails[acctID] > 0 {
			transientFails[acctID]--
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporarily_unavailable"})
			return
		}
		refreshOrder = append(refreshOrder, acctID)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fresh-access-" + acctID,
			"refresh_token": "rt-" + acctID + "-v2",
			"expires_in":    3600,
		})
		refreshComplete <- acctID
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "pool-heap-test-key"
	cfg.RefreshAhead = 100 * time.Millisecond
	cfg.MinRefreshBackoff = 40 * time.Millisecond
	cfg.MaxRefreshBackoff = 120 * time.Millisecond
	cfg.Providers[ProviderClaude] = ProviderOAuthConfig{
		ClientID: "test-claude",
		TokenURL: mockOAuth.URL + "/token",
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatalf("Pool.Start failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	now := time.Now().UTC()
	// Add acct-later FIRST, then acct-sooner SECOND — min-heap must still wake on acct-sooner first!
	// #nosec G101 -- synthetic test account fixture
	if _, err := pool.AddAccount(&Account{
		ID:           "acct-later",
		Provider:     ProviderClaude,
		AccessToken:  "old-later",
		RefreshToken: "rt-later-v1",
		ExpiresAt:    now.Add(260 * time.Millisecond),
		Enabled:      true,
		Status:       StatusActive,
	}); err != nil {
		t.Fatalf("AddAccount(later) failed: %v", err)
	}
	// #nosec G101 -- synthetic test account fixture
	if _, err := pool.AddAccount(&Account{
		ID:           "acct-sooner",
		Provider:     ProviderClaude,
		AccessToken:  "old-sooner",
		RefreshToken: "rt-sooner-v1",
		ExpiresAt:    now.Add(140 * time.Millisecond),
		Enabled:      true,
		Status:       StatusActive,
	}); err != nil {
		t.Fatalf("AddAccount(sooner) failed: %v", err)
	}

	got := make(map[string]bool)
	deadline := time.After(4 * time.Second)
	for len(got) < 2 {
		select {
		case id := <-refreshComplete:
			got[id] = true
		case <-deadline:
			t.Fatalf("timed out waiting for min-heap proactive refreshes; completed=%v", got)
		}
	}

	mu.Lock()
	orderCopy := append([]string(nil), refreshOrder...)
	mu.Unlock()
	if len(orderCopy) < 2 || orderCopy[0] != "acct-sooner" {
		t.Fatalf("expected acct-sooner (after transient 503 backoff recovery) before acct-later, got order %v", orderCopy)
	}

	// Confirm rotated tokens were persisted atomically into encrypted store.
	sooner, err := pool.GetAccount("acct-sooner")
	if err != nil {
		t.Fatalf("GetAccount failed: %v", err)
	}
	if sooner.AccessToken != "fresh-access-acct-sooner" || sooner.RefreshToken != "rt-acct-sooner-v2" {
		t.Fatalf("expected refreshed tokens on acct-sooner, got %+v", sooner)
	}
}

func TestPoolRefreshSingleflightDeduplicationUnderRace(t *testing.T) {
	var upstreamCalls atomic.Int32
	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := upstreamCalls.Add(1)
		// Hold briefly so all 20 goroutines pile onto the in-flight refresh.
		time.Sleep(60 * time.Millisecond)
		_ = r.ParseForm()
		if r.FormValue("refresh_token") != "single-use-rt-1" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "refresh token reused"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("rotated-access-%d", n),
			"refresh_token": fmt.Sprintf("single-use-rt-%d", n+1),
			"expires_in":    3600,
		})
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "dedup-test-key"
	cfg.RefreshAhead = 10 * time.Minute
	cfg.Providers[ProviderCodex] = ProviderOAuthConfig{
		ClientID: "codex-client",
		TokenURL: mockOAuth.URL + "/token",
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	// Expires in 2 minutes -> inside RefreshAhead (10m) so SelectAccount triggers on-demand refresh.
	// #nosec G101 -- synthetic test account fixture
	if _, err := pool.AddAccount(&Account{
		ID:           "codex-1",
		Provider:     ProviderCodex,
		AccessToken:  "old-access",
		RefreshToken: "single-use-rt-1",
		ExpiresAt:    time.Now().Add(2 * time.Minute),
		Enabled:      true,
		Status:       StatusActive,
	}); err != nil {
		t.Fatalf("AddAccount failed: %v", err)
	}

	const concurrency = 20
	var wg sync.WaitGroup
	errs := make(chan error, concurrency)
	tokens := make(chan string, concurrency)

	for i := range concurrency {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var (
				acct *Account
				err  error
			)
			if idx%2 == 0 {
				acct, err = pool.RefreshAccount(context.Background(), "codex-1")
			} else {
				acct, err = pool.SelectAccount(context.Background(), ProviderCodex, "gpt-5")
			}
			if err != nil {
				errs <- err
				return
			}
			tokens <- acct.AccessToken
		}(i)
	}
	wg.Wait()
	close(errs)
	close(tokens)

	for err := range errs {
		t.Fatalf("concurrent refresh/select returned error: %v", err)
	}
	if calls := upstreamCalls.Load(); calls != 1 {
		t.Fatalf("expected EXACTLY 1 upstream refresh call for single-use token, got %d", calls)
	}
	for tok := range tokens {
		if tok != "rotated-access-1" {
			t.Fatalf("expected all callers to receive rotated-access-1, got %q", tok)
		}
	}
}

func TestPoolSelectionStrategiesAndModelScopedCooldowns(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	// 1. fill_first + model-scoped cooldowns
	cfgFill := DefaultConfig()
	cfgFill.Enabled = true
	cfgFill.StoreDir = t.TempDir()
	cfgFill.EncryptionKey = "fill-first-key"
	cfgFill.SelectionStrategy = StrategyFillFirst

	poolFill, err := NewPool(cfgFill, WithClock(clock))
	if err != nil {
		t.Fatalf("NewPool(fill_first) failed: %v", err)
	}
	defer func() { _ = poolFill.Close() }()

	for _, a := range []*Account{
		{ID: "acct-b", Provider: ProviderClaude, AccessToken: "tok-b", ExpiresAt: now.Add(time.Hour), Priority: 2, Enabled: true, Status: StatusActive},
		{ID: "acct-a", Provider: ProviderClaude, AccessToken: "tok-a", ExpiresAt: now.Add(time.Hour), Priority: 1, Enabled: true, Status: StatusActive},
	} {
		if _, err := poolFill.AddAccount(a); err != nil {
			t.Fatalf("AddAccount failed: %v", err)
		}
	}

	// fill_first always selects priority 1 (acct-a) while healthy.
	for i := range 3 {
		sel, err := poolFill.SelectAccount(context.Background(), ProviderClaude, "claude-sonnet-4-6")
		if err != nil {
			t.Fatalf("SelectAccount #%d failed: %v", i, err)
		}
		if sel.ID != "acct-a" {
			t.Fatalf("fill_first expected acct-a, got %s", sel.ID)
		}
	}

	// Apply model-scoped cooldown on acct-a for claude-sonnet-4-6 ONLY.
	poolFill.MarkCooldown("acct-a", "claude-sonnet-4-6", 5*time.Minute, "429 rate limited")

	// Requests for claude-sonnet-4-6 spill over to acct-b.
	selSonnet, err := poolFill.SelectAccount(context.Background(), ProviderClaude, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("SelectAccount(sonnet) failed: %v", err)
	}
	if selSonnet.ID != "acct-b" {
		t.Fatalf("expected failover to acct-b on cooled-down model, got %s", selSonnet.ID)
	}

	// Requests for a DIFFERENT model (claude-haiku-4-5) MUST STILL select acct-a!
	selHaiku, err := poolFill.SelectAccount(context.Background(), ProviderClaude, "claude-haiku-4-5")
	if err != nil {
		t.Fatalf("SelectAccount(haiku) failed: %v", err)
	}
	if selHaiku.ID != "acct-a" {
		t.Fatalf("model-scoped cooldown must not block other models; expected acct-a, got %s", selHaiku.ID)
	}

	// Advance clock past cooldown -> acct-a becomes eligible for claude-sonnet-4-6 again!
	advance(6 * time.Minute)
	selAfter, err := poolFill.SelectAccount(context.Background(), ProviderClaude, "claude-sonnet-4-6")
	if err != nil {
		t.Fatalf("SelectAccount after cooldown expiry failed: %v", err)
	}
	if selAfter.ID != "acct-a" {
		t.Fatalf("expected acct-a restored after cooldown expired, got %s", selAfter.ID)
	}

	// 2. round_robin
	cfgRR := DefaultConfig()
	cfgRR.Enabled = true
	cfgRR.StoreDir = t.TempDir()
	cfgRR.EncryptionKey = "rr-key"
	cfgRR.SelectionStrategy = StrategyRoundRobin

	poolRR, err := NewPool(cfgRR, WithClock(clock))
	if err != nil {
		t.Fatalf("NewPool(round_robin) failed: %v", err)
	}
	defer func() { _ = poolRR.Close() }()

	for _, a := range []*Account{
		{ID: "rr-1", Provider: ProviderGemini, AccessToken: "tok-1", ExpiresAt: now.Add(time.Hour), Priority: 1, Weight: 1, Enabled: true, Status: StatusActive},
		{ID: "rr-2", Provider: ProviderGemini, AccessToken: "tok-2", ExpiresAt: now.Add(time.Hour), Priority: 1, Weight: 1, Enabled: true, Status: StatusActive},
		{ID: "rr-3", Provider: ProviderGemini, AccessToken: "tok-3", ExpiresAt: now.Add(time.Hour), Priority: 1, Weight: 1, Enabled: true, Status: StatusActive},
	} {
		if _, err := poolRR.AddAccount(a); err != nil {
			t.Fatalf("AddAccount(RR) failed: %v", err)
		}
	}

	expectedSeq := []string{"rr-1", "rr-2", "rr-3", "rr-1", "rr-2", "rr-3"}
	for i, want := range expectedSeq {
		sel, err := poolRR.SelectAccount(context.Background(), ProviderGemini, "gemini-2.5-pro")
		if err != nil {
			t.Fatalf("SelectAccount(RR #%d) failed: %v", i, err)
		}
		if sel.ID != want {
			t.Fatalf("round_robin step %d: got %s want %s", i, sel.ID, want)
		}
	}
}

func TestPoolMarkAccountErrorTriggersImmediateRefreshBeforeFailover(t *testing.T) {
	mockOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("refresh_token") == "revoked-rt" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// #nosec G101 -- synthetic OAuth test response fixture
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "immediately-refreshed-token",
			"refresh_token": "rotated-rt-2",
			"expires_in":    3600,
		})
	}))
	defer mockOAuth.Close()

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = t.TempDir()
	cfg.EncryptionKey = "err-refresh-key"
	cfg.Providers[ProviderCodex] = ProviderOAuthConfig{
		ClientID: "codex-client",
		TokenURL: mockOAuth.URL + "/token",
	}

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	_, _ = pool.AddAccount(&Account{
		ID:           "good-refresh",
		Provider:     ProviderCodex,
		AccessToken:  "stale-tok",
		RefreshToken: "valid-rt-1",
		ExpiresAt:    time.Now().Add(time.Hour),
		Enabled:      true,
		Status:       StatusActive,
	})
	_, _ = pool.AddAccount(&Account{
		ID:           "bad-refresh",
		Provider:     ProviderCodex,
		AccessToken:  "stale-tok-2",
		RefreshToken: "revoked-rt",
		ExpiresAt:    time.Now().Add(time.Hour),
		Enabled:      true,
		Status:       StatusActive,
	})

	// 401 on refreshable account triggers immediate refresh and signals retrySameAccount=true!
	fresh, retrySame := pool.MarkAccountError(context.Background(), "good-refresh", http.StatusUnauthorized, errors.New("401"))
	if !retrySame || fresh == nil || fresh.AccessToken != "immediately-refreshed-token" {
		t.Fatalf("expected immediate refresh retry on 401, got retrySame=%v fresh=%+v", retrySame, fresh)
	}

	// 401 on revoked account fails refresh -> marks StatusError and signals failover (retrySame=false)!
	fresh2, retrySame2 := pool.MarkAccountError(context.Background(), "bad-refresh", http.StatusUnauthorized, errors.New("401"))
	if retrySame2 || fresh2 != nil {
		t.Fatalf("expected failover on revoked refresh token, got retrySame=%v fresh=%+v", retrySame2, fresh2)
	}
	pub, err := pool.GetPublicAccount("bad-refresh")
	if err != nil {
		t.Fatalf("GetPublicAccount failed: %v", err)
	}
	if pub.Status != StatusError {
		t.Fatalf("expected StatusError for revoked account, got %s", pub.Status)
	}
}

func TestPoolStartupRecoversJournal(t *testing.T) {
	dir := t.TempDir()
	key := "startup-journal-key"

	// Prepare an interrupted refresh directly in the store prior to Pool startup.
	store, err := NewStore(dir, key)
	if err != nil {
		t.Fatalf("NewStore failed: %v", err)
	}
	// #nosec G101 -- synthetic test account fixture
	if err := store.Upsert(&Account{
		ID:           "crashed-acct",
		Provider:     ProviderClaude,
		AccessToken:  "last-good-access",
		RefreshToken: "last-good-refresh",
		ExpiresAt:    time.Now().Add(time.Hour),
		Enabled:      true,
		Status:       StatusActive,
	}); err != nil {
		t.Fatalf("Upsert failed: %v", err)
	}
	if err := store.BeginRefresh("crashed-acct", ProviderClaude, "last-good-refresh"); err != nil {
		t.Fatalf("BeginRefresh failed: %v", err)
	}

	cfg := DefaultConfig()
	cfg.Enabled = true
	cfg.StoreDir = dir
	cfg.EncryptionKey = key

	pool, err := NewPool(cfg)
	if err != nil {
		t.Fatalf("NewPool startup recovery failed: %v", err)
	}
	defer func() { _ = pool.Close() }()

	events := pool.RecoveryEvents()
	if len(events) != 1 || events[0].Action != RecoveryInterruptedPreserved || events[0].AccountID != "crashed-acct" {
		t.Fatalf("unexpected recovery events: %+v", events)
	}
	acct, err := pool.GetAccount("crashed-acct")
	if err != nil {
		t.Fatalf("GetAccount failed: %v", err)
	}
	if acct.RefreshToken != "last-good-refresh" || acct.AccessToken != "last-good-access" {
		t.Fatalf("expected last known good token intact after Pool startup recovery, got %+v", acct)
	}
}
