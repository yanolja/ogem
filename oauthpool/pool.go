package oauthpool

import (
	"container/heap"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const wildcardModel = "*"

// refreshItem is an element in the proactive auto-refresh min-heap ordered by nextRefreshAt.
type refreshItem struct {
	accountID     string
	nextRefreshAt time.Time
	index         int
}

type refreshHeap []*refreshItem

func (h refreshHeap) Len() int { return len(h) }

func (h refreshHeap) Less(i, j int) bool {
	return h[i].nextRefreshAt.Before(h[j].nextRefreshAt)
}

func (h refreshHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *refreshHeap) Push(x any) {
	item := x.(*refreshItem)
	item.index = len(*h)
	*h = append(*h, item)
}

func (h *refreshHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	old[n-1] = nil
	item.index = -1
	*h = old[:n-1]
	return item
}

type refreshFlight struct {
	done    chan struct{}
	account *Account
	err     error
}

// PoolOption configures optional dependencies on Pool.
type PoolOption func(*Pool)

// WithLogger attaches a zap SugaredLogger to the pool.
func WithLogger(logger *zap.SugaredLogger) PoolOption {
	return func(p *Pool) {
		p.logger = logger
	}
}

// WithClock overrides the pool clock (intended for deterministic tests).
func WithClock(nowFn func() time.Time) PoolOption {
	return func(p *Pool) {
		if nowFn != nil {
			p.nowFunc = nowFn
		}
	}
}

// Pool manages multi-account consumer subscription OAuth credentials, encrypted
// disk persistence, crash-safe token refresh, min-heap proactive auto-refresh,
// selection strategies, and model-scoped cooldowns.
type Pool struct {
	cfg    Config
	store  *Store
	flows  *FlowManager
	logger *zap.SugaredLogger

	mu                sync.Mutex
	accounts          map[string]*Account
	cooldowns         map[string]map[string]CooldownInfo // accountID -> normalized model -> cooldown
	rrCursor          map[ProviderType]uint64
	heap              refreshHeap
	heapIndex         map[string]*refreshItem
	refreshFailures   map[string]int
	inflightRefreshes map[string]*refreshFlight
	recoveryEvents    []JournalRecoveryEvent
	nowFunc           func() time.Time

	wakeCh    chan struct{}
	stopCh    chan struct{}
	runCtx    context.Context
	runCancel context.CancelFunc
	started   bool
	closed    bool
	wg        sync.WaitGroup
}

// NewPool constructs a Pool from cfg. When cfg.Enabled is false, NewPool returns
// an inert disabled pool without touching the filesystem or starting goroutines.
func NewPool(cfg Config, opts ...PoolOption) (*Pool, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	norm := cfg.Normalized()
	runCtx, runCancel := context.WithCancel(context.Background())

	p := &Pool{
		cfg:               norm,
		accounts:          make(map[string]*Account),
		cooldowns:         make(map[string]map[string]CooldownInfo),
		rrCursor:          make(map[ProviderType]uint64),
		heapIndex:         make(map[string]*refreshItem),
		refreshFailures:   make(map[string]int),
		inflightRefreshes: make(map[string]*refreshFlight),
		nowFunc:           time.Now,
		wakeCh:            make(chan struct{}, 1),
		stopCh:            make(chan struct{}),
		runCtx:            runCtx,
		runCancel:         runCancel,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}

	if !norm.Enabled {
		return p, nil
	}

	store, err := NewStore(norm.StoreDir, norm.ResolveEncryptionKey())
	if err != nil {
		runCancel()
		return nil, err
	}
	p.store = store

	events, err := store.RecoverJournal()
	if err != nil {
		runCancel()
		return nil, fmt.Errorf("oauthpool: recover refresh journal: %w", err)
	}
	p.recoveryEvents = events
	if p.logger != nil {
		for _, ev := range events {
			p.logger.Warnw("Recovered interrupted OAuth refresh journal entry",
				"account_id", ev.AccountID,
				"provider", ev.Provider,
				"action", ev.Action,
				"detail", ev.Detail,
			)
		}
	}

	loaded, err := store.LoadAll()
	if err != nil {
		runCancel()
		return nil, fmt.Errorf("oauthpool: load accounts: %w", err)
	}

	p.flows = NewFlowManager(norm)
	p.flows.nowFunc = p.nowFunc
	p.flows.SetOnAccountReady(func(acct *Account) error {
		_, addErr := p.AddAccount(acct)
		return addErr
	})

	heap.Init(&p.heap)
	for _, acct := range loaded {
		if acct == nil || acct.ID == "" {
			continue
		}
		if acct.Weight <= 0 {
			acct.Weight = 1
		}
		p.accounts[acct.ID] = acct
		p.scheduleAccountLocked(acct, nil)
	}

	return p, nil
}

// Enabled reports whether the opt-in OAuth pool is enabled.
func (p *Pool) Enabled() bool {
	if p == nil {
		return false
	}
	return p.cfg.Enabled
}

// Config returns a copy of the normalized pool configuration.
func (p *Pool) Config() Config {
	if p == nil {
		return DefaultConfig()
	}
	return p.cfg
}

// Store returns the underlying encrypted token store (nil when disabled).
func (p *Pool) Store() *Store {
	if p == nil {
		return nil
	}
	return p.store
}

// Flows returns the underlying OAuth flow manager (nil when disabled).
func (p *Pool) Flows() *FlowManager {
	if p == nil {
		return nil
	}
	return p.flows
}

// RecoveryEvents returns any refresh journal recovery events recorded during startup.
func (p *Pool) RecoveryEvents() []JournalRecoveryEvent {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.recoveryEvents)
}

// Start launches the single min-heap proactive auto-refresh background goroutine.
// Calling Start on a disabled pool or calling Start multiple times is a safe no-op.
func (p *Pool) Start(ctx context.Context) error {
	if p == nil || !p.cfg.Enabled {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return fmt.Errorf("oauthpool: pool is closed")
	}
	if p.started {
		p.mu.Unlock()
		return nil
	}
	p.started = true
	loopCtx, loopCancel := context.WithCancel(ctx)
	prevCancel := p.runCancel
	p.runCtx = loopCtx
	p.runCancel = func() {
		loopCancel()
		prevCancel()
	}
	p.wg.Add(1)
	p.mu.Unlock()

	go p.refreshLoop(loopCtx)
	return nil
}

// Close stops the background refresh goroutine, waits for it to exit cleanly,
// and closes any open loopback listeners or idle HTTP connections.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	cancel := p.runCancel
	close(p.stopCh)
	flows := p.flows
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
	if flows != nil {
		return flows.Close()
	}
	return nil
}

// Shutdown is an alias for Close matching ogem lifecycle conventions.
func (p *Pool) Shutdown() error {
	return p.Close()
}

func (p *Pool) now() time.Time {
	if p.nowFunc != nil {
		return p.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (p *Pool) poolContext() context.Context {
	p.mu.Lock()
	ctx := p.runCtx
	p.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (p *Pool) signalWake() {
	select {
	case p.wakeCh <- struct{}{}:
	default:
	}
}

func (p *Pool) refreshLoop(ctx context.Context) {
	defer p.wg.Done()

	var timer *time.Timer
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		}
	}
	defer stopTimer()

	for {
		p.mu.Lock()
		if len(p.heap) == 0 {
			p.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-p.stopCh:
				return
			case <-p.wakeCh:
				continue
			}
		}

		top := p.heap[0]
		wait := top.nextRefreshAt.Sub(p.now())
		if wait <= 0 {
			popped := heap.Pop(&p.heap).(*refreshItem)
			delete(p.heapIndex, popped.accountID)
			accountID := popped.accountID
			p.mu.Unlock()

			if _, err := p.RefreshAccount(ctx, accountID); err != nil && p.logger != nil && ctx.Err() == nil {
				p.logger.Warnw("Proactive OAuth token refresh failed",
					"account_id", accountID,
					"error", err,
				)
			}
			continue
		}
		p.mu.Unlock()

		stopTimer()
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			timer.Reset(wait)
		}

		select {
		case <-ctx.Done():
			return
		case <-p.stopCh:
			return
		case <-p.wakeCh:
			continue
		case <-timer.C:
			continue
		}
	}
}

func (p *Pool) scheduleAccountLocked(acct *Account, overrideAt *time.Time) {
	if acct == nil {
		return
	}
	if !acct.Enabled || !acct.CanRefresh() {
		p.removeFromHeapLocked(acct.ID)
		return
	}

	var nextAt time.Time
	if overrideAt != nil {
		nextAt = overrideAt.UTC()
	} else {
		exp := acct.EffectiveExpiresAt()
		if exp.IsZero() {
			p.removeFromHeapLocked(acct.ID)
			return
		}
		nextAt = exp.Add(-p.cfg.RefreshAhead)
	}

	if existing, ok := p.heapIndex[acct.ID]; ok {
		existing.nextRefreshAt = nextAt
		heap.Fix(&p.heap, existing.index)
	} else {
		item := &refreshItem{
			accountID:     acct.ID,
			nextRefreshAt: nextAt,
		}
		heap.Push(&p.heap, item)
		p.heapIndex[acct.ID] = item
	}
	p.signalWake()
}

func (p *Pool) removeFromHeapLocked(accountID string) {
	if item, ok := p.heapIndex[accountID]; ok {
		heap.Remove(&p.heap, item.index)
		delete(p.heapIndex, accountID)
		p.signalWake()
	}
}

// AddAccount validates, persists, and schedules an account in the pool.
func (p *Pool) AddAccount(acct *Account) (*Account, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	if acct == nil {
		return nil, fmt.Errorf("oauthpool: account is required")
	}
	if !acct.Provider.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidProvider, acct.Provider)
	}
	if strings.TrimSpace(acct.ProxyURL) != "" {
		if err := validateProxyURL(acct.ProxyURL); err != nil {
			return nil, fmt.Errorf("oauthpool: invalid proxy_url: %w", err)
		}
	}

	cp := acct.Clone()
	now := p.now()
	if strings.TrimSpace(cp.ID) == "" {
		cp.ID = fmt.Sprintf("%s-%s", cp.Provider, strings.ReplaceAll(uuid.New().String(), "-", "")[:12])
	}
	if cp.Weight <= 0 {
		cp.Weight = 1
	}
	if cp.Status == "" {
		if cp.Enabled {
			cp.Status = StatusActive
		} else {
			cp.Status = StatusDisabled
		}
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = now
	}
	cp.UpdatedAt = now

	if err := p.store.Upsert(cp); err != nil {
		return nil, err
	}

	p.mu.Lock()
	p.accounts[cp.ID] = cp.Clone()
	p.refreshFailures[cp.ID] = 0
	p.scheduleAccountLocked(cp, nil)
	p.mu.Unlock()

	return cp.Clone(), nil
}

// ImportAccount creates and persists an account from imported token material.
func (p *Pool) ImportAccount(req ImportAccountRequest) (*PublicAccount, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	prov, err := ParseProviderType(string(req.Provider))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.AccessToken) == "" &&
		strings.TrimSpace(req.RefreshToken) == "" &&
		strings.TrimSpace(req.CopilotToken) == "" {
		return nil, fmt.Errorf("oauthpool: at least one of access_token, refresh_token, or copilot_token is required")
	}

	now := p.now()
	var expiresAt time.Time
	if req.ExpiresAt != nil {
		expiresAt = req.ExpiresAt.UTC()
	} else if req.ExpiresIn > 0 {
		expiresAt = now.Add(time.Duration(req.ExpiresIn) * time.Second)
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	status := StatusActive
	if !enabled {
		status = StatusDisabled
	}

	email := strings.TrimSpace(req.Email)
	if email == "" && req.IDToken != "" {
		email = ExtractEmailFromJWT(req.IDToken)
	}

	acct := &Account{
		ID:           strings.TrimSpace(req.ID),
		Provider:     prov,
		Email:        email,
		Label:        strings.TrimSpace(req.Label),
		AccessToken:  strings.TrimSpace(req.AccessToken),
		RefreshToken: strings.TrimSpace(req.RefreshToken),
		IDToken:      strings.TrimSpace(req.IDToken),
		CopilotToken: strings.TrimSpace(req.CopilotToken),
		ExpiresAt:    expiresAt,
		Scopes:       slices.Clone(req.Scopes),
		ProxyURL:     strings.TrimSpace(req.ProxyURL),
		Priority:     req.Priority,
		Weight:       req.Weight,
		Enabled:      enabled,
		Status:       status,
		Metadata:     maps.Clone(req.Metadata),
	}
	if prov == ProviderCopilot && acct.CopilotToken != "" && !expiresAt.IsZero() {
		acct.CopilotExpiresAt = expiresAt
	}

	saved, err := p.AddAccount(acct)
	if err != nil {
		return nil, err
	}
	pub := saved.ToPublic(nil)
	return &pub, nil
}

// GetAccount returns a clone of the full Account (internal use only; never serialize directly to HTTP).
func (p *Pool) GetAccount(accountID string) (*Account, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	acct, ok := p.accounts[accountID]
	if !ok {
		return nil, ErrAccountNotFound
	}
	return acct.Clone(), nil
}

// GetPublicAccount returns a secret-free PublicAccount view for accountID.
func (p *Pool) GetPublicAccount(accountID string) (*PublicAccount, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	acct, ok := p.accounts[accountID]
	if !ok {
		return nil, ErrAccountNotFound
	}
	cds := p.activeCooldownsLocked(accountID, p.now())
	pub := acct.ToPublic(cds)
	return &pub, nil
}

// ListAccounts returns secret-free PublicAccount projections, optionally filtered by provider.
func (p *Pool) ListAccounts(providers ...ProviderType) []PublicAccount {
	if !p.Enabled() {
		return []PublicAccount{}
	}
	filter := make(map[ProviderType]struct{}, len(providers))
	for _, prov := range providers {
		filter[prov] = struct{}{}
	}

	p.mu.Lock()
	now := p.now()
	out := make([]PublicAccount, 0, len(p.accounts))
	for _, acct := range p.accounts {
		if len(filter) > 0 {
			if _, ok := filter[acct.Provider]; !ok {
				continue
			}
		}
		cds := p.activeCooldownsLocked(acct.ID, now)
		out = append(out, acct.ToPublic(cds))
	}
	p.mu.Unlock()

	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// UpdateAccount applies mutable metadata updates (enable/disable, priority, weight, label, proxy_url)
// and persists the change atomically to the encrypted store.
func (p *Pool) UpdateAccount(accountID string, patch AccountPatch) (*PublicAccount, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	if patch.ProxyURL != nil && strings.TrimSpace(*patch.ProxyURL) != "" {
		if err := validateProxyURL(*patch.ProxyURL); err != nil {
			return nil, fmt.Errorf("oauthpool: invalid proxy_url: %w", err)
		}
	}

	p.mu.Lock()
	acct, ok := p.accounts[accountID]
	if !ok {
		p.mu.Unlock()
		return nil, ErrAccountNotFound
	}
	updated := acct.Clone()
	if patch.Enabled != nil {
		updated.Enabled = *patch.Enabled
		if updated.Enabled {
			if updated.Status == StatusDisabled {
				updated.Status = StatusActive
			}
		} else {
			updated.Status = StatusDisabled
		}
	}
	if patch.Priority != nil {
		updated.Priority = *patch.Priority
	}
	if patch.Weight != nil && *patch.Weight > 0 {
		updated.Weight = *patch.Weight
	}
	if patch.Label != nil {
		updated.Label = strings.TrimSpace(*patch.Label)
	}
	if patch.ProxyURL != nil {
		updated.ProxyURL = strings.TrimSpace(*patch.ProxyURL)
	}
	updated.UpdatedAt = p.now()
	p.mu.Unlock()

	if err := p.store.Upsert(updated); err != nil {
		return nil, err
	}

	p.mu.Lock()
	if _, stillExists := p.accounts[accountID]; !stillExists {
		p.mu.Unlock()
		return nil, ErrAccountNotFound
	}
	p.accounts[accountID] = updated.Clone()
	p.scheduleAccountLocked(updated, nil)
	cds := p.activeCooldownsLocked(accountID, p.now())
	pub := updated.ToPublic(cds)
	p.mu.Unlock()

	return &pub, nil
}

// DeleteAccount removes accountID from memory, the refresh heap, cooldowns, and encrypted disk storage.
func (p *Pool) DeleteAccount(accountID string) error {
	if !p.Enabled() {
		return ErrDisabled
	}
	p.mu.Lock()
	if _, ok := p.accounts[accountID]; !ok {
		p.mu.Unlock()
		return ErrAccountNotFound
	}
	delete(p.accounts, accountID)
	delete(p.cooldowns, accountID)
	delete(p.refreshFailures, accountID)
	p.removeFromHeapLocked(accountID)
	p.mu.Unlock()

	if err := p.store.Delete(accountID); err != nil && !errors.Is(err, ErrAccountNotFound) {
		return err
	}
	_ = p.store.AbortRefresh(accountID)
	return nil
}

// StartLogin initiates a PKCE S256 login flow through the pool's FlowManager.
func (p *Pool) StartLogin(ctx context.Context, prov ProviderType, opts AuthStartOptions) (*AuthSession, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	return p.flows.StartAuth(ctx, prov, opts)
}

// CompleteLogin completes a PKCE S256 login flow and persists the resulting account into the pool.
func (p *Pool) CompleteLogin(ctx context.Context, sessionID string, codeOrURL string, state string) (*PublicAccount, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	acct, err := p.flows.CompleteAuth(ctx, sessionID, codeOrURL, state)
	if err != nil {
		return nil, err
	}
	saved, err := p.AddAccount(acct)
	if err != nil {
		return nil, err
	}
	pub := saved.ToPublic(nil)
	return &pub, nil
}

// StartDeviceLogin initiates a Device Code login flow (Copilot / Codex).
func (p *Pool) StartDeviceLogin(ctx context.Context, prov ProviderType, opts ...AuthStartOptions) (*DeviceAuthSession, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	return p.flows.StartDeviceAuth(ctx, prov, opts...)
}

// PollDeviceLogin polls a Device Code session once and persists the resulting account upon completion.
func (p *Pool) PollDeviceLogin(ctx context.Context, sessionID string) (*PublicAccount, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	acct, err := p.flows.PollDeviceAuth(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	saved, err := p.AddAccount(acct)
	if err != nil {
		return nil, err
	}
	pub := saved.ToPublic(nil)
	return &pub, nil
}

// RefreshAccount refreshes accountID's OAuth credentials using per-account
// singleflight deduplication and crash-safe refresh journaling so concurrent
// inference calls and the min-heap scheduler never double-refresh a single-use
// rotating refresh token.
func (p *Pool) RefreshAccount(ctx context.Context, accountID string) (*Account, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	if flight, inFlight := p.inflightRefreshes[accountID]; inFlight {
		p.mu.Unlock()
		select {
		case <-flight.done:
			return flight.account.Clone(), flight.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return nil, err
	}

	acct, ok := p.accounts[accountID]
	if !ok {
		p.mu.Unlock()
		return nil, ErrAccountNotFound
	}
	acctCopy := acct.Clone()
	flight := &refreshFlight{done: make(chan struct{})}
	p.inflightRefreshes[accountID] = flight
	p.mu.Unlock()

	refreshed, refreshErr := p.executeRefresh(acctCopy)

	p.mu.Lock()
	delete(p.inflightRefreshes, accountID)
	flight.account = refreshed.Clone()
	flight.err = refreshErr
	close(flight.done)
	p.mu.Unlock()

	if refreshErr != nil {
		return nil, refreshErr
	}
	return refreshed.Clone(), nil
}

func (p *Pool) executeRefresh(acctCopy *Account) (*Account, error) {
	// Detach from any single caller HTTP cancellation so an in-flight single-use
	// refresh token exchange is never abandoned mid-response; bound by pool lifecycle + 30s timeout.
	refreshCtx, cancel := context.WithTimeout(p.poolContext(), 30*time.Second)
	defer cancel()

	if err := p.store.BeginRefresh(acctCopy.ID, acctCopy.Provider, acctCopy.RefreshToken); err != nil {
		return nil, fmt.Errorf("oauthpool: begin refresh journal: %w", err)
	}

	refreshed, err := p.flows.RefreshAccount(refreshCtx, acctCopy)
	if err != nil {
		_ = p.store.AbortRefresh(acctCopy.ID)
		p.recordRefreshFailure(acctCopy.ID, err)
		return nil, err
	}

	// Merge fresh tokens with any mutable metadata changed while refresh was in flight.
	p.mu.Lock()
	current, exists := p.accounts[acctCopy.ID]
	if !exists {
		p.mu.Unlock()
		_ = p.store.AbortRefresh(acctCopy.ID)
		return nil, ErrAccountNotFound
	}
	merged := refreshed.Clone()
	merged.Enabled = current.Enabled
	merged.Priority = current.Priority
	merged.Weight = current.Weight
	merged.Label = current.Label
	merged.ProxyURL = current.ProxyURL
	if !merged.Enabled {
		merged.Status = StatusDisabled
	}
	p.mu.Unlock()

	if err := p.store.CommitRefresh(merged); err != nil {
		return nil, fmt.Errorf("oauthpool: commit refreshed token: %w", err)
	}

	p.mu.Lock()
	if _, stillExists := p.accounts[acctCopy.ID]; stillExists {
		p.accounts[acctCopy.ID] = merged.Clone()
		p.refreshFailures[acctCopy.ID] = 0
		p.scheduleAccountLocked(merged, nil)
	}
	p.mu.Unlock()

	return merged, nil
}

func (p *Pool) recordRefreshFailure(accountID string, refreshErr error) {
	var oauthErr *OAuthError
	isPermanent := errors.As(refreshErr, &oauthErr) && oauthErr.IsPermanent()

	p.mu.Lock()
	acct, exists := p.accounts[accountID]
	if !exists {
		p.mu.Unlock()
		return
	}
	now := p.now()
	acct.LastError = truncateMessage(refreshErr.Error(), 256)
	acct.UpdatedAt = now

	if isPermanent {
		acct.Status = StatusError
		p.removeFromHeapLocked(accountID)
	} else {
		p.refreshFailures[accountID]++
		failures := p.refreshFailures[accountID]
		backoff := computeJitteredBackoff(p.cfg.MinRefreshBackoff, p.cfg.MaxRefreshBackoff, failures)
		nextAt := now.Add(backoff)
		if exp := acct.EffectiveExpiresAt(); !exp.IsZero() && !now.Before(exp) {
			acct.Status = StatusExpired
		}
		p.scheduleAccountLocked(acct, &nextAt)
	}
	snapshot := acct.Clone()
	p.mu.Unlock()

	_ = p.store.Upsert(snapshot)
}

// SelectAccount chooses the next active account for provider and model according
// to the configured selection strategy ("fill_first" or "round_robin"), skipping
// accounts in model-scoped cooldown or in excludeIDs. If the chosen account is
// expired or within RefreshAhead, it triggers an on-demand deduplicated refresh.
func (p *Pool) SelectAccount(ctx context.Context, prov ProviderType, model string, excludeIDs ...string) (*Account, error) {
	if !p.Enabled() {
		return nil, ErrDisabled
	}
	if !prov.IsValid() {
		return nil, fmt.Errorf("%w: %q", ErrInvalidProvider, prov)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	excluded := make(map[string]struct{}, len(excludeIDs)+4)
	for _, id := range excludeIDs {
		if id != "" {
			excluded[id] = struct{}{}
		}
	}

	normModel := normalizeModelKey(model)
	var lastRefreshErr error

	for {
		chosen := p.pickEligibleAccount(prov, normModel, excluded)
		if chosen == nil {
			if lastRefreshErr != nil {
				return nil, fmt.Errorf("%w: %w", ErrNoAvailableAccount, lastRefreshErr)
			}
			return nil, fmt.Errorf("%w for provider %s", ErrNoAvailableAccount, prov)
		}

		now := p.now()
		exp := chosen.EffectiveExpiresAt()
		needsToken := chosen.EffectiveToken() == ""
		isExpired := !exp.IsZero() && !now.Before(exp)
		withinRefreshAhead := !exp.IsZero() && !now.Add(p.cfg.RefreshAhead).Before(exp)

		if (needsToken || isExpired || withinRefreshAhead) && chosen.CanRefresh() {
			refreshed, err := p.RefreshAccount(ctx, chosen.ID)
			if err == nil && refreshed != nil && refreshed.EffectiveToken() != "" {
				return refreshed, nil
			}
			if err != nil {
				lastRefreshErr = err
			}
			// If the existing token has not expired yet, continue serving while refresh backs off.
			if !needsToken && !isExpired {
				return chosen, nil
			}
			excluded[chosen.ID] = struct{}{}
			continue
		}

		if needsToken || isExpired {
			p.markAccountExpired(chosen.ID, "access token expired and cannot be refreshed")
			excluded[chosen.ID] = struct{}{}
			continue
		}

		return chosen, nil
	}
}

func (p *Pool) pickEligibleAccount(prov ProviderType, normModel string, excluded map[string]struct{}) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	eligible := make([]*Account, 0, len(p.accounts))
	for _, acct := range p.accounts {
		if acct.Provider != prov || !acct.Enabled {
			continue
		}
		if _, skip := excluded[acct.ID]; skip {
			continue
		}
		if acct.Status == StatusDisabled || acct.Status == StatusError {
			continue
		}
		if acct.Status == StatusExpired && !acct.CanRefresh() {
			continue
		}
		if acct.EffectiveToken() == "" && !acct.CanRefresh() {
			continue
		}
		if p.isModelCooledDownLocked(acct.ID, normModel, now) {
			continue
		}
		eligible = append(eligible, acct)
	}
	if len(eligible) == 0 {
		return nil
	}

	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Priority != eligible[j].Priority {
			return eligible[i].Priority < eligible[j].Priority
		}
		return eligible[i].ID < eligible[j].ID
	})

	if p.cfg.SelectionStrategy == StrategyRoundRobin {
		totalWeight := uint64(0)
		for _, a := range eligible {
			w := a.Weight
			if w <= 0 {
				w = 1
			}
			totalWeight += uint64(w)
		}
		cursor := p.rrCursor[prov]
		p.rrCursor[prov] = cursor + 1
		slot := cursor % totalWeight
		var acc uint64
		for _, a := range eligible {
			w := a.Weight
			if w <= 0 {
				w = 1
			}
			acc += uint64(w)
			if slot < acc {
				return a.Clone()
			}
		}
	}

	// Default: fill_first (Priority asc -> ID asc).
	return eligible[0].Clone()
}

func (p *Pool) markAccountExpired(accountID string, reason string) {
	p.mu.Lock()
	acct, ok := p.accounts[accountID]
	if !ok {
		p.mu.Unlock()
		return
	}
	acct.Status = StatusExpired
	acct.LastError = truncateMessage(reason, 256)
	acct.UpdatedAt = p.now()
	snapshot := acct.Clone()
	p.removeFromHeapLocked(accountID)
	p.mu.Unlock()

	_ = p.store.Upsert(snapshot)
}

// MarkCooldown places accountID into a model-scoped cooldown for duration (or
// CooldownDefault when duration <= 0). Passing an empty model or "*" applies an
// account-wide cooldown across all models.
func (p *Pool) MarkCooldown(accountID string, model string, duration time.Duration, reason string) {
	if !p.Enabled() {
		return
	}
	if duration <= 0 {
		duration = p.cfg.CooldownDefault
	}
	modelKey := normalizeModelKey(model)
	if modelKey == "" {
		modelKey = wildcardModel
	}

	p.mu.Lock()
	if _, ok := p.accounts[accountID]; !ok {
		p.mu.Unlock()
		return
	}
	if p.cooldowns[accountID] == nil {
		p.cooldowns[accountID] = make(map[string]CooldownInfo)
	}
	now := p.now()
	p.cooldowns[accountID][modelKey] = CooldownInfo{
		Model:  modelKey,
		Until:  now.Add(duration),
		Reason: truncateMessage(reason, 256),
	}
	p.mu.Unlock()
}

// ClearCooldown removes a model-scoped cooldown (or all cooldowns when model is empty).
func (p *Pool) ClearCooldown(accountID string, model string) {
	if !p.Enabled() {
		return
	}
	modelKey := normalizeModelKey(model)
	p.mu.Lock()
	if modelKey == "" {
		delete(p.cooldowns, accountID)
	} else if m := p.cooldowns[accountID]; m != nil {
		delete(m, modelKey)
		if len(m) == 0 {
			delete(p.cooldowns, accountID)
		}
	}
	p.mu.Unlock()
}

// IsCoolingDown reports whether accountID is currently in cooldown for model.
func (p *Pool) IsCoolingDown(accountID string, model string) bool {
	if !p.Enabled() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.isModelCooledDownLocked(accountID, normalizeModelKey(model), p.now())
}

func (p *Pool) isModelCooledDownLocked(accountID string, normModel string, now time.Time) bool {
	modelMap := p.cooldowns[accountID]
	if len(modelMap) == 0 {
		return false
	}
	if cd, ok := modelMap[wildcardModel]; ok {
		if now.Before(cd.Until) {
			return true
		}
		delete(modelMap, wildcardModel)
	}
	if normModel != "" {
		if cd, ok := modelMap[normModel]; ok {
			if now.Before(cd.Until) {
				return true
			}
			delete(modelMap, normModel)
		}
	}
	if len(modelMap) == 0 {
		delete(p.cooldowns, accountID)
	}
	return false
}

func (p *Pool) activeCooldownsLocked(accountID string, now time.Time) []CooldownInfo {
	modelMap := p.cooldowns[accountID]
	if len(modelMap) == 0 {
		return nil
	}
	var active []CooldownInfo
	for key, cd := range modelMap {
		if now.Before(cd.Until) {
			active = append(active, cd)
		} else {
			delete(modelMap, key)
		}
	}
	if len(modelMap) == 0 {
		delete(p.cooldowns, accountID)
	}
	sort.Slice(active, func(i, j int) bool {
		return active[i].Model < active[j].Model
	})
	return active
}

// MarkAccountError records an upstream error against accountID.
// For HTTP 401/403, it triggers an immediate refresh attempt before failing over;
// when refresh succeeds, it returns (refreshedAccount, true) so the caller can
// retry once with the fresh token before failing over to another account.
func (p *Pool) MarkAccountError(
	ctx context.Context,
	accountID string,
	statusCode int,
	upstreamErr error,
) (refreshed *Account, retrySameAccount bool) {
	if !p.Enabled() {
		return nil, false
	}
	errMsg := "upstream error"
	if upstreamErr != nil {
		errMsg = truncateMessage(upstreamErr.Error(), 256)
	}

	if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
		p.mu.Lock()
		acct, ok := p.accounts[accountID]
		canRefresh := ok && acct.CanRefresh()
		p.mu.Unlock()

		if !ok {
			return nil, false
		}
		if canRefresh {
			fresh, err := p.RefreshAccount(ctx, accountID)
			if err == nil && fresh != nil && fresh.EffectiveToken() != "" {
				return fresh, true
			}
			if err != nil {
				errMsg = truncateMessage(fmt.Sprintf("%s (refresh failed: %v)", errMsg, err), 256)
			}
		}

		p.mu.Lock()
		if cur, exists := p.accounts[accountID]; exists {
			if statusCode == http.StatusUnauthorized && !canRefresh {
				cur.Status = StatusExpired
				p.removeFromHeapLocked(accountID)
			} else {
				cur.Status = StatusError
			}
			cur.LastError = errMsg
			cur.UpdatedAt = p.now()
			snapshot := cur.Clone()
			p.mu.Unlock()
			_ = p.store.Upsert(snapshot)
			return nil, false
		}
		p.mu.Unlock()
		return nil, false
	}

	if statusCode == http.StatusTooManyRequests || statusCode == 529 {
		p.MarkCooldown(accountID, wildcardModel, p.cfg.CooldownDefault, errMsg)
		return nil, false
	}

	p.mu.Lock()
	if cur, exists := p.accounts[accountID]; exists {
		cur.LastError = errMsg
		cur.UpdatedAt = p.now()
		snapshot := cur.Clone()
		p.mu.Unlock()
		_ = p.store.Upsert(snapshot)
		return nil, false
	}
	p.mu.Unlock()
	return nil, false
}

// MarkAccountFatalError marks accountID as StatusError and removes it from
// active selection until manually refreshed or re-authenticated.
func (p *Pool) MarkAccountFatalError(accountID string, reason string) {
	if !p.Enabled() {
		return
	}
	p.mu.Lock()
	cur, exists := p.accounts[accountID]
	if !exists {
		p.mu.Unlock()
		return
	}
	cur.Status = StatusError
	cur.LastError = truncateMessage(reason, 256)
	cur.UpdatedAt = p.now()
	p.removeFromHeapLocked(accountID)
	snapshot := cur.Clone()
	p.mu.Unlock()

	_ = p.store.Upsert(snapshot)
}

// Status returns a secret-free operational snapshot of the pool and per-provider health.
func (p *Pool) Status() PoolStatus {
	providers := make(map[ProviderType]ProviderHealth, len(AllProviders()))
	for _, prov := range AllProviders() {
		providers[prov] = ProviderHealth{
			Provider:     prov,
			EndpointName: prov.EndpointName(),
		}
	}

	if p == nil || !p.cfg.Enabled {
		cfg := DefaultConfig()
		if p != nil {
			cfg = p.cfg
		}
		return PoolStatus{
			Enabled:           false,
			SelectionStrategy: cfg.SelectionStrategy,
			RefreshAhead:      cfg.RefreshAhead.String(),
			CooldownDefault:   cfg.CooldownDefault.String(),
			Providers:         providers,
		}
	}

	status := PoolStatus{
		Enabled:           true,
		SelectionStrategy: p.cfg.SelectionStrategy,
		RefreshAhead:      p.cfg.RefreshAhead.String(),
		CooldownDefault:   p.cfg.CooldownDefault.String(),
		Providers:         providers,
	}

	p.mu.Lock()
	now := p.now()
	for _, acct := range p.accounts {
		cds := p.activeCooldownsLocked(acct.ID, now)
		pub := acct.ToPublic(cds)
		ph := status.Providers[pub.Provider]
		ph.Provider = pub.Provider
		ph.EndpointName = pub.Provider.EndpointName()
		ph.Total++
		status.TotalAccounts++

		switch pub.Status {
		case StatusActive:
			ph.Active++
			status.ActiveAccounts++
		case StatusCoolingDown:
			ph.CoolingDown++
			status.CoolingDownAccounts++
		case StatusExpired:
			ph.Expired++
			status.ExpiredAccounts++
		case StatusDisabled:
			ph.Disabled++
			status.DisabledAccounts++
		case StatusError:
			ph.Error++
			status.ErrorAccounts++
		}
		status.Providers[pub.Provider] = ph
	}
	p.mu.Unlock()

	return status
}

func normalizeModelKey(model string) string {
	return strings.ToLower(strings.TrimSpace(model))
}

func computeJitteredBackoff(minBackoff, maxBackoff time.Duration, attempt int) time.Duration {
	if minBackoff <= 0 {
		minBackoff = DefaultMinRefreshBackoff
	}
	if maxBackoff < minBackoff {
		maxBackoff = minBackoff
	}
	if attempt < 1 {
		attempt = 1
	}
	delay := minBackoff
	for i := 1; i < attempt && delay < maxBackoff; i++ {
		if delay > maxBackoff/2 {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}

	jitterRange := delay / 4
	if jitterRange <= 0 {
		return delay
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(jitterRange)))
	if err != nil {
		return delay
	}
	return min(delay+time.Duration(n.Int64()), maxBackoff)
}
