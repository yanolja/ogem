package tenancy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/yanolja/ogem/store"
)

// TenantSnapshot bundles a tenant definition with its persisted usage metrics.
type TenantSnapshot struct {
	Tenant *Tenant       `json:"tenant"`
	Usage  *UsageMetrics `json:"usage,omitempty"`
}

// TenantPersistence defines the pluggable persistence backend for TenantManager.
type TenantPersistence interface {
	SaveTenant(ctx context.Context, tenant *Tenant, usage *UsageMetrics) error
	DeleteTenant(ctx context.Context, tenantID string) error
	LoadAll(ctx context.Context) ([]*TenantSnapshot, error)
	Close() error
}

// SQLTenantPersistence persists tenants and their usage metrics in the SQL `tenants` table
// via *store.Store.
type SQLTenantPersistence struct {
	store     *store.Store
	ownsStore bool
}

// NewSQLTenantPersistence creates a TenantPersistence backed by a shared *store.Store.
// Calling Close on the returned instance does NOT close the shared store.
func NewSQLTenantPersistence(st *store.Store) (*SQLTenantPersistence, error) {
	if st == nil {
		return nil, errors.New("tenancy: sql store must not be nil")
	}
	return &SQLTenantPersistence{store: st, ownsStore: false}, nil
}

func newOwnedSQLTenantPersistence(driver, dsn string) (*SQLTenantPersistence, error) {
	st, err := store.Open(store.Config{
		Driver: driver,
		DSN:    dsn,
	})
	if err != nil {
		return nil, fmt.Errorf("tenancy: open sql store: %w", err)
	}
	return &SQLTenantPersistence{store: st, ownsStore: true}, nil
}

// SaveTenant upserts tenant and its usage snapshot into the SQL tenants table.
func (p *SQLTenantPersistence) SaveTenant(ctx context.Context, tenant *Tenant, usage *UsageMetrics) error {
	if tenant == nil || strings.TrimSpace(tenant.ID) == "" {
		return errors.New("tenancy: tenant with non-empty ID is required")
	}
	snap := TenantSnapshot{
		Tenant: cloneTenant(tenant),
	}
	if usage != nil {
		u := *usage
		snap.Usage = &u
	}
	payload, err := json.Marshal(&snap)
	if err != nil {
		return fmt.Errorf("tenancy: marshal tenant snapshot: %w", err)
	}
	return p.store.UpsertTenant(ctx, tenant.ID, payload)
}

// DeleteTenant removes a tenant row from the SQL tenants table.
func (p *SQLTenantPersistence) DeleteTenant(ctx context.Context, tenantID string) error {
	err := p.store.DeleteTenant(ctx, tenantID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// LoadAll reads every persisted tenant snapshot from the SQL tenants table.
func (p *SQLTenantPersistence) LoadAll(ctx context.Context) ([]*TenantSnapshot, error) {
	rawMap, err := p.store.ListTenants(ctx)
	if err != nil {
		return nil, fmt.Errorf("tenancy: list persisted tenants: %w", err)
	}
	snapshots := make([]*TenantSnapshot, 0, len(rawMap))
	for id, raw := range rawMap {
		var snap TenantSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return nil, fmt.Errorf("tenancy: decode persisted tenant %q: %w", id, err)
		}
		// Backwards-compatible fallback in case raw JSON is a bare *Tenant object.
		if snap.Tenant == nil {
			var bare Tenant
			if err := json.Unmarshal(raw, &bare); err == nil && bare.ID != "" {
				snap.Tenant = &bare
			}
		}
		if snap.Tenant == nil || snap.Tenant.ID == "" {
			continue
		}
		snapshots = append(snapshots, &snap)
	}
	sort.Slice(snapshots, func(i, j int) bool {
		return snapshots[i].Tenant.ID < snapshots[j].Tenant.ID
	})
	return snapshots, nil
}

// Close closes the underlying *store.Store only if owned by this persistence instance.
func (p *SQLTenantPersistence) Close() error {
	if p == nil || !p.ownsStore || p.store == nil {
		return nil
	}
	return p.store.Close()
}

type fileTenantPayload struct {
	Version int               `json:"version"`
	Tenants []*TenantSnapshot `json:"tenants"`
}

// FileTenantPersistence persists tenants atomically to a local JSON file with 0600 permissions.
type FileTenantPersistence struct {
	dir     string
	name    string
	path    string
	mu      sync.Mutex
	records map[string]*TenantSnapshot
}

// NewFileTenantPersistence creates an atomic JSON file persistence backend at path.
func NewFileTenantPersistence(path string) (*FileTenantPersistence, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil, errors.New("tenancy: file persistence path must not be empty")
	}
	cleanPath := filepath.Clean(trimmed)
	dir := filepath.Dir(cleanPath)
	name := filepath.Base(cleanPath)
	if name == "." || name == string(filepath.Separator) || name == "" {
		return nil, fmt.Errorf("tenancy: invalid file persistence path %q", path)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("tenancy: create file persistence directory: %w", err)
	}
	return &FileTenantPersistence{
		dir:     dir,
		name:    name,
		path:    cleanPath,
		records: make(map[string]*TenantSnapshot),
	}, nil
}

// LoadAll reads all persisted tenant snapshots from disk (empty slice if file does not exist yet).
func (p *FileTenantPersistence) LoadAll(ctx context.Context) ([]*TenantSnapshot, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	root, err := os.OpenRoot(p.dir)
	if err != nil {
		return nil, fmt.Errorf("tenancy: open persistence dir: %w", err)
	}
	defer func() { _ = root.Close() }()

	data, err := root.ReadFile(p.name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("tenancy: read persistence file: %w", err)
	}
	if len(data) == 0 {
		return nil, nil
	}

	var payload fileTenantPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, fmt.Errorf("tenancy: unmarshal persistence file: %w", err)
	}

	p.records = make(map[string]*TenantSnapshot, len(payload.Tenants))
	out := make([]*TenantSnapshot, 0, len(payload.Tenants))
	for _, snap := range payload.Tenants {
		if snap == nil || snap.Tenant == nil || snap.Tenant.ID == "" {
			continue
		}
		cp := &TenantSnapshot{Tenant: cloneTenant(snap.Tenant)}
		if snap.Usage != nil {
			u := *snap.Usage
			cp.Usage = &u
		}
		p.records[cp.Tenant.ID] = cp
		out = append(out, &TenantSnapshot{
			Tenant: cloneTenant(cp.Tenant),
			Usage:  cloneUsage(cp.Usage),
		})
	}
	return out, nil
}

// SaveTenant updates the in-memory map and atomically writes the JSON file.
func (p *FileTenantPersistence) SaveTenant(ctx context.Context, tenant *Tenant, usage *UsageMetrics) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if tenant == nil || strings.TrimSpace(tenant.ID) == "" {
		return errors.New("tenancy: tenant with non-empty ID is required")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	prev := p.records[tenant.ID]
	p.records[tenant.ID] = &TenantSnapshot{
		Tenant: cloneTenant(tenant),
		Usage:  cloneUsage(usage),
	}
	if err := p.flushLocked(); err != nil {
		if prev == nil {
			delete(p.records, tenant.ID)
		} else {
			p.records[tenant.ID] = prev
		}
		return err
	}
	return nil
}

// DeleteTenant deletes a tenant from the persisted JSON file.
func (p *FileTenantPersistence) DeleteTenant(ctx context.Context, tenantID string) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	prev, exists := p.records[tenantID]
	if !exists {
		return nil
	}
	delete(p.records, tenantID)
	if err := p.flushLocked(); err != nil {
		p.records[tenantID] = prev
		return err
	}
	return nil
}

func (p *FileTenantPersistence) flushLocked() error {
	list := make([]*TenantSnapshot, 0, len(p.records))
	for _, snap := range p.records {
		list = append(list, snap)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Tenant.ID < list[j].Tenant.ID
	})

	data, err := json.MarshalIndent(fileTenantPayload{
		Version: 1,
		Tenants: list,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("tenancy: marshal file payload: %w", err)
	}

	if err := os.MkdirAll(p.dir, 0o750); err != nil {
		return fmt.Errorf("tenancy: ensure persistence dir: %w", err)
	}

	tmp, err := os.CreateTemp(p.dir, ".ogem-tenants-*.tmp")
	if err != nil {
		return fmt.Errorf("tenancy: create temp file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("tenancy: chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("tenancy: write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("tenancy: sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("tenancy: close temp file: %w", err)
	}
	if err := os.Rename(tmpPath, p.path); err != nil {
		return fmt.Errorf("tenancy: atomic rename persistence file: %w", err)
	}
	cleanup = false
	return nil
}

// Close is a no-op for FileTenantPersistence.
func (p *FileTenantPersistence) Close() error {
	return nil
}

func cloneUsage(u *UsageMetrics) *UsageMetrics {
	if u == nil {
		return nil
	}
	cp := *u
	return &cp
}
