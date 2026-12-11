package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// UpsertTenant inserts or updates a serialized tenant JSON payload in the tenants table.
func (s *Store) UpsertTenant(ctx context.Context, id string, payload []byte) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return errors.New("store: tenant id is required")
	}
	if len(payload) == 0 {
		return errors.New("store: tenant payload is required")
	}
	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	storedPayload, err := s.encryptJSONField(string(payload))
	if err != nil {
		return fmt.Errorf("store: encrypt tenant %q payload: %w", id, err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`INSERT INTO tenants (id, payload, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			payload = excluded.payload,
			updated_at = excluded.updated_at`)

	if _, err := s.db.ExecContext(ctx, query, id, storedPayload, s.formatTime(now)); err != nil {
		return fmt.Errorf("store: upsert tenant %q: %w", id, err)
	}
	return nil
}

// GetTenant retrieves a serialized tenant JSON payload by ID.
func (s *Store) GetTenant(ctx context.Context, id string) ([]byte, error) {
	ctx = normalizeContext(ctx)
	var raw string
	err := s.reader().QueryRowContext(ctx, s.rebind("SELECT payload FROM tenants WHERE id = ?"), id).Scan(&raw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: get tenant %q: %w", id, err)
	}
	decrypted, err := s.decryptJSONField(raw)
	if err != nil {
		return nil, fmt.Errorf("store: decrypt tenant %q payload: %w", id, err)
	}
	return []byte(decrypted), nil
}

// ListTenants returns all persisted tenant JSON payloads keyed by tenant ID.
func (s *Store) ListTenants(ctx context.Context) (map[string][]byte, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, "SELECT id, payload FROM tenants ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("store: list tenants: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string][]byte)
	for rows.Next() {
		var id, raw string
		if scanErr := rows.Scan(&id, &raw); scanErr != nil {
			return nil, fmt.Errorf("store: scan tenant: %w", scanErr)
		}
		decrypted, decErr := s.decryptJSONField(raw)
		if decErr != nil {
			return nil, fmt.Errorf("store: decrypt tenant %q payload: %w", id, decErr)
		}
		out[id] = []byte(decrypted)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate tenants: %w", err)
	}
	return out, nil
}

// DeleteTenant removes a persisted tenant record by ID.
func (s *Store) DeleteTenant(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM tenants WHERE id = ?"), id)
	if err != nil {
		return fmt.Errorf("store: delete tenant %q: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete tenant rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}
