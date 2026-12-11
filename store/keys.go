package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const virtualKeySelectColumns = `id, key_hash, key_prefix, key_enc_or_raw, name, description,
	org_id, team_id, user_id, models, max_tokens, max_requests, max_rpm, max_tpm,
	budget_usd, budget_duration, budget_reset_at, soft_budget_pct,
	total_tokens, total_requests, total_cost, last_used, expires_at,
	is_active, blocked, blocked_reason, rotated_from, grace_until, metadata,
	created_at, updated_at`

// InsertVirtualKey inserts a new virtual key row.
func (s *Store) InsertVirtualKey(ctx context.Context, rec *VirtualKeyRecord) error {
	if rec == nil {
		return errors.New("store: virtual key record must not be nil")
	}
	if rec.ID == "" || rec.KeyHash == "" {
		return errors.New("store: virtual key id and key_hash are required")
	}
	ctx = normalizeContext(ctx)
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now

	modelsJSON, err := marshalStringSlice(rec.Models)
	if err != nil {
		return fmt.Errorf("store: marshal virtual key models: %w", err)
	}
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal virtual key metadata: %w", err)
	}
	storedKeyEnc, err := s.encryptField(rec.KeyEncOrRaw)
	if err != nil {
		return fmt.Errorf("store: encrypt virtual key secret: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt virtual key metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`INSERT INTO virtual_keys (
		id, key_hash, key_prefix, key_enc_or_raw, name, description,
		org_id, team_id, user_id, models, max_tokens, max_requests, max_rpm, max_tpm,
		budget_usd, budget_duration, budget_reset_at, soft_budget_pct,
		total_tokens, total_requests, total_cost, last_used, expires_at,
		is_active, blocked, blocked_reason, rotated_from, grace_until, metadata,
		created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)

	_, err = s.db.ExecContext(ctx, query,
		rec.ID,
		rec.KeyHash,
		rec.KeyPrefix,
		storedKeyEnc,
		rec.Name,
		rec.Description,
		nullableString(rec.OrgID),
		nullableString(rec.TeamID),
		nullableString(rec.UserID),
		modelsJSON,
		nullableInt64(rec.MaxTokens),
		nullableInt64(rec.MaxRequests),
		nullableInt64(rec.MaxRPM),
		nullableInt64(rec.MaxTPM),
		nullableFloat64(rec.BudgetUSD),
		int64(rec.BudgetDuration),
		s.formatOptionalTime(rec.BudgetResetAt),
		rec.SoftBudgetPct,
		rec.TotalTokens,
		rec.TotalRequests,
		rec.TotalCost,
		s.formatOptionalTime(rec.LastUsed),
		s.formatOptionalTime(rec.ExpiresAt),
		rec.IsActive,
		rec.Blocked,
		rec.BlockedReason,
		rec.RotatedFrom,
		s.formatOptionalTime(rec.GraceUntil),
		storedMeta,
		s.formatTime(rec.CreatedAt),
		s.formatTime(rec.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert virtual key: %w", err)
	}
	return nil
}

func (s *Store) scanVirtualKey(row rowScanner) (*VirtualKeyRecord, error) {
	var (
		rec       VirtualKeyRecord
		orgID     sql.NullString
		teamID    sql.NullString
		userID    sql.NullString
		modelsRaw string
		maxTok    sql.NullInt64
		maxReq    sql.NullInt64
		maxRPM    sql.NullInt64
		maxTPM    sql.NullInt64
		budget    sql.NullFloat64
		durNs     int64
		resetAt   dbTime
		lastUsed  dbTime
		expiresAt dbTime
		graceAt   dbTime
		metaRaw   string
		createdAt dbTime
		updatedAt dbTime
	)

	err := row.Scan(
		&rec.ID,
		&rec.KeyHash,
		&rec.KeyPrefix,
		&rec.KeyEncOrRaw,
		&rec.Name,
		&rec.Description,
		&orgID,
		&teamID,
		&userID,
		&modelsRaw,
		&maxTok,
		&maxReq,
		&maxRPM,
		&maxTPM,
		&budget,
		&durNs,
		&resetAt,
		&rec.SoftBudgetPct,
		&rec.TotalTokens,
		&rec.TotalRequests,
		&rec.TotalCost,
		&lastUsed,
		&expiresAt,
		&rec.IsActive,
		&rec.Blocked,
		&rec.BlockedReason,
		&rec.RotatedFrom,
		&graceAt,
		&metaRaw,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan virtual key: %w", err)
	}

	rec.OrgID = orgID.String
	rec.TeamID = teamID.String
	rec.UserID = userID.String
	if maxTok.Valid {
		v := maxTok.Int64
		rec.MaxTokens = &v
	}
	if maxReq.Valid {
		v := maxReq.Int64
		rec.MaxRequests = &v
	}
	if maxRPM.Valid {
		v := maxRPM.Int64
		rec.MaxRPM = &v
	}
	if maxTPM.Valid {
		v := maxTPM.Int64
		rec.MaxTPM = &v
	}
	if budget.Valid {
		v := budget.Float64
		rec.BudgetUSD = &v
	}
	rec.BudgetDuration = time.Duration(durNs)
	rec.BudgetResetAt = resetAt.Ptr()
	rec.LastUsed = lastUsed.Ptr()
	rec.ExpiresAt = expiresAt.Ptr()
	rec.GraceUntil = graceAt.Ptr()
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()

	if rec.KeyEncOrRaw, err = s.decryptField(rec.KeyEncOrRaw); err != nil {
		return nil, fmt.Errorf("store: decrypt virtual key secret: %w", err)
	}
	if rec.Models, err = unmarshalStringSlice(modelsRaw); err != nil {
		return nil, fmt.Errorf("store: decode virtual key models: %w", err)
	}
	decryptedMeta, err := s.decryptJSONField(metaRaw)
	if err != nil {
		return nil, fmt.Errorf("store: decrypt virtual key metadata: %w", err)
	}
	if rec.Metadata, err = unmarshalStringMap(decryptedMeta); err != nil {
		return nil, fmt.Errorf("store: decode virtual key metadata: %w", err)
	}
	return &rec, nil
}

// GetVirtualKeyByID fetches a virtual key by its ID.
func (s *Store) GetVirtualKeyByID(ctx context.Context, id string) (*VirtualKeyRecord, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind("SELECT " + virtualKeySelectColumns + " FROM virtual_keys WHERE id = ?")
	return s.scanVirtualKey(s.reader().QueryRowContext(ctx, query, id))
}

// GetVirtualKeyByHash fetches a virtual key matching either the primary key_hash
// or an active grace-period rotated_from hash whose grace_until is strictly after `now`.
func (s *Store) GetVirtualKeyByHash(ctx context.Context, keyHash string, now time.Time) (*VirtualKeyRecord, error) {
	ctx = normalizeContext(ctx)
	if now.IsZero() {
		now = time.Now().UTC()
	}
	query := s.rebind("SELECT " + virtualKeySelectColumns + " FROM virtual_keys WHERE key_hash = ?")
	rec, err := s.scanVirtualKey(s.reader().QueryRowContext(ctx, query, keyHash))
	if err == nil {
		return rec, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}

	// Check rotation grace window.
	graceQuery := s.rebind("SELECT " + virtualKeySelectColumns + " FROM virtual_keys WHERE rotated_from = ? AND grace_until IS NOT NULL AND grace_until > ?")
	return s.scanVirtualKey(s.reader().QueryRowContext(ctx, graceQuery, keyHash, s.formatTime(now)))
}

// ListVirtualKeys returns virtual keys matching filter.
func (s *Store) ListVirtualKeys(ctx context.Context, filter VirtualKeyFilter) ([]*VirtualKeyRecord, error) {
	ctx = normalizeContext(ctx)

	var (
		clauses []string
		args    []any
	)
	if filter.OrgID != "" {
		clauses = append(clauses, "org_id = ?")
		args = append(args, filter.OrgID)
	}
	if filter.TeamID != "" {
		clauses = append(clauses, "team_id = ?")
		args = append(args, filter.TeamID)
	}
	if filter.UserID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, filter.UserID)
	}
	if filter.ActiveOnly {
		clauses = append(clauses, "is_active = ? AND blocked = ?")
		args = append(args, true, false)
	}

	var b strings.Builder
	b.WriteString("SELECT ")
	b.WriteString(virtualKeySelectColumns)
	b.WriteString(" FROM virtual_keys")
	if len(clauses) > 0 {
		b.WriteString(" WHERE ")
		b.WriteString(strings.Join(clauses, " AND "))
	}
	b.WriteString(" ORDER BY created_at DESC, id ASC")
	args = appendPagination(&b, args, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(b.String()), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list virtual keys: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*VirtualKeyRecord
	for rows.Next() {
		rec, scanErr := s.scanVirtualKey(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate virtual keys: %w", err)
	}
	return items, nil
}

// UpdateVirtualKey updates mutable metadata, quotas, ownership, and status columns of a virtual key.
func (s *Store) UpdateVirtualKey(ctx context.Context, rec *VirtualKeyRecord) error {
	if rec == nil || rec.ID == "" {
		return errors.New("store: virtual key record with ID is required")
	}
	ctx = normalizeContext(ctx)
	rec.UpdatedAt = time.Now().UTC()

	modelsJSON, err := marshalStringSlice(rec.Models)
	if err != nil {
		return fmt.Errorf("store: marshal virtual key models: %w", err)
	}
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal virtual key metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt virtual key metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE virtual_keys SET
		name = ?, description = ?, org_id = ?, team_id = ?, user_id = ?,
		models = ?, max_tokens = ?, max_requests = ?, max_rpm = ?, max_tpm = ?,
		budget_usd = ?, budget_duration = ?, budget_reset_at = ?, soft_budget_pct = ?,
		expires_at = ?, is_active = ?, blocked = ?, blocked_reason = ?,
		metadata = ?, updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query,
		rec.Name,
		rec.Description,
		nullableString(rec.OrgID),
		nullableString(rec.TeamID),
		nullableString(rec.UserID),
		modelsJSON,
		nullableInt64(rec.MaxTokens),
		nullableInt64(rec.MaxRequests),
		nullableInt64(rec.MaxRPM),
		nullableInt64(rec.MaxTPM),
		nullableFloat64(rec.BudgetUSD),
		int64(rec.BudgetDuration),
		s.formatOptionalTime(rec.BudgetResetAt),
		rec.SoftBudgetPct,
		s.formatOptionalTime(rec.ExpiresAt),
		rec.IsActive,
		rec.Blocked,
		rec.BlockedReason,
		storedMeta,
		s.formatTime(rec.UpdatedAt),
		rec.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update virtual key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update virtual key rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteVirtualKey removes a virtual key by ID.
func (s *Store) DeleteVirtualKey(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM virtual_keys WHERE id = ?"), id)
	if err != nil {
		return fmt.Errorf("store: delete virtual key: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete virtual key rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// AddVirtualKeyUsage atomically increments a virtual key's usage counters.
func (s *Store) AddVirtualKeyUsage(ctx context.Context, id string, tokens, requests int64, costUSD float64, usedAt time.Time) error {
	ctx = normalizeContext(ctx)
	if tokens < 0 {
		tokens = 0
	}
	if requests < 0 {
		requests = 0
	}
	costUSD = sanitizeCost(costUSD)
	if usedAt.IsZero() {
		usedAt = time.Now().UTC()
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE virtual_keys SET
		total_tokens = total_tokens + ?,
		total_requests = total_requests + ?,
		total_cost = total_cost + ?,
		last_used = ?,
		updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query, tokens, requests, costUSD, s.formatTime(usedAt), s.formatTime(usedAt), id)
	if err != nil {
		return fmt.Errorf("store: add virtual key usage: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: add virtual key usage rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// ResetVirtualKeyBudget zeroes a virtual key's accumulated usage and updates budget_reset_at.
func (s *Store) ResetVirtualKeyBudget(ctx context.Context, id string, nextResetAt *time.Time) (*VirtualKeyRecord, error) {
	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE virtual_keys SET
		total_tokens = 0, total_requests = 0, total_cost = 0,
		budget_reset_at = ?, updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query, s.formatOptionalTime(nextResetAt), s.formatTime(now), id)
	if err != nil {
		return nil, fmt.Errorf("store: reset virtual key budget: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: reset virtual key budget rows affected: %w", err)
	}
	if affected == 0 {
		return nil, ErrNotFound
	}
	return s.GetVirtualKeyByID(ctx, id)
}

// BlockVirtualKey sets or clears the blocked state and reason on a virtual key.
func (s *Store) BlockVirtualKey(ctx context.Context, id string, blocked bool, reason string) error {
	ctx = normalizeContext(ctx)
	now := time.Now().UTC()
	if !blocked {
		reason = ""
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind("UPDATE virtual_keys SET blocked = ?, blocked_reason = ?, updated_at = ? WHERE id = ?")
	res, err := s.db.ExecContext(ctx, query, blocked, reason, s.formatTime(now), id)
	if err != nil {
		return fmt.Errorf("store: update virtual key block state: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update virtual key block state rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// RotateVirtualKey atomically replaces the active secret hash on key `id`, optionally keeping
// the previous secret hash valid in `rotated_from` until `graceUntil`.
func (s *Store) RotateVirtualKey(ctx context.Context, id, newKeyHash, newKeyPrefix, newKeyRaw string, graceUntil *time.Time) (*VirtualKeyRecord, error) {
	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin rotate key tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var oldHash string
	err = tx.QueryRowContext(ctx, s.rebind("SELECT key_hash FROM virtual_keys WHERE id = ?"), id).Scan(&oldHash)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: load key hash for rotation: %w", err)
	}

	rotatedFrom := ""
	var graceParam any
	if graceUntil != nil && !graceUntil.IsZero() {
		rotatedFrom = oldHash
		graceParam = s.formatTime(*graceUntil)
	}

	storedNewKey, err := s.encryptField(newKeyRaw)
	if err != nil {
		return nil, fmt.Errorf("store: encrypt rotated virtual key secret: %w", err)
	}

	updateSQL := s.rebind(`UPDATE virtual_keys SET
		key_hash = ?, key_prefix = ?, key_enc_or_raw = ?,
		rotated_from = ?, grace_until = ?, updated_at = ?
		WHERE id = ?`)
	if _, err := tx.ExecContext(ctx, updateSQL,
		newKeyHash, newKeyPrefix, storedNewKey,
		rotatedFrom, graceParam, s.formatTime(now),
		id,
	); err != nil {
		if isUniqueConstraintErr(err) {
			return nil, fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return nil, fmt.Errorf("store: rotate virtual key: %w", err)
	}

	rec, err := s.scanVirtualKey(tx.QueryRowContext(ctx, s.rebind("SELECT "+virtualKeySelectColumns+" FROM virtual_keys WHERE id = ?"), id))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: commit rotate key tx: %w", err)
	}
	return rec, nil
}
