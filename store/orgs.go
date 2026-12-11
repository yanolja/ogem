package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// CreateOrganization inserts a new organization record.
func (s *Store) CreateOrganization(ctx context.Context, org *Organization) error {
	if org == nil {
		return errors.New("store: organization must not be nil")
	}
	if strings.TrimSpace(org.Name) == "" {
		return errors.New("store: organization name is required")
	}
	if strings.TrimSpace(org.Slug) == "" {
		return errors.New("store: organization slug is required")
	}

	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	if org.ID == "" {
		id, err := generateID("org")
		if err != nil {
			return err
		}
		org.ID = id
	}
	if org.Status == "" {
		org.Status = "active"
	}
	if org.CreatedAt.IsZero() {
		org.CreatedAt = now
	}
	org.UpdatedAt = now
	if org.BudgetResetAt == nil && org.BudgetDuration != "" {
		if next, ok := NextBudgetReset(now, org.BudgetDuration); ok {
			org.BudgetResetAt = &next
		}
	}

	modelsJSON, err := marshalStringSlice(org.AllowedModels)
	if err != nil {
		return fmt.Errorf("store: marshal organization allowed_models: %w", err)
	}
	metaJSON, err := marshalStringMap(org.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal organization metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt organization metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`INSERT INTO organizations (
		id, name, slug, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, allowed_models, metadata, status, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)

	_, err = s.db.ExecContext(ctx, query,
		org.ID,
		org.Name,
		org.Slug,
		org.Description,
		nullableFloat64(org.BudgetUSD),
		org.BudgetDuration,
		s.formatOptionalTime(org.BudgetResetAt),
		org.SoftBudgetPct,
		org.SpentUSD,
		modelsJSON,
		storedMeta,
		org.Status,
		s.formatTime(org.CreatedAt),
		s.formatTime(org.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert organization: %w", err)
	}
	return nil
}

// GetOrganization fetches an organization by ID.
func (s *Store) GetOrganization(ctx context.Context, id string) (*Organization, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, name, slug, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, allowed_models, metadata, status, created_at, updated_at
		FROM organizations WHERE id = ?`)
	return s.scanOrganization(s.reader().QueryRowContext(ctx, query, id))
}

// GetOrganizationBySlug fetches an organization by unique slug.
func (s *Store) GetOrganizationBySlug(ctx context.Context, slug string) (*Organization, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, name, slug, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, allowed_models, metadata, status, created_at, updated_at
		FROM organizations WHERE slug = ?`)
	return s.scanOrganization(s.reader().QueryRowContext(ctx, query, slug))
}

type rowScanner interface {
	Scan(dest ...any) error
}

func (s *Store) scanOrganization(row rowScanner) (*Organization, error) {
	var (
		org       Organization
		budget    sql.NullFloat64
		resetAt   dbTime
		modelsRaw string
		metaRaw   string
		createdAt dbTime
		updatedAt dbTime
	)
	err := row.Scan(
		&org.ID,
		&org.Name,
		&org.Slug,
		&org.Description,
		&budget,
		&org.BudgetDuration,
		&resetAt,
		&org.SoftBudgetPct,
		&org.SpentUSD,
		&modelsRaw,
		&metaRaw,
		&org.Status,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan organization: %w", err)
	}
	if budget.Valid {
		v := budget.Float64
		org.BudgetUSD = &v
	}
	org.BudgetResetAt = resetAt.Ptr()
	org.CreatedAt = createdAt.Time()
	org.UpdatedAt = updatedAt.Time()

	if org.AllowedModels, err = unmarshalStringSlice(modelsRaw); err != nil {
		return nil, fmt.Errorf("store: decode organization allowed_models: %w", err)
	}
	decryptedMeta, err := s.decryptJSONField(metaRaw)
	if err != nil {
		return nil, fmt.Errorf("store: decrypt organization metadata: %w", err)
	}
	if org.Metadata, err = unmarshalStringMap(decryptedMeta); err != nil {
		return nil, fmt.Errorf("store: decode organization metadata: %w", err)
	}
	return &org, nil
}

// ListOrganizations returns organizations matching filter along with the total matching count.
func (s *Store) ListOrganizations(ctx context.Context, filter OrgFilter) ([]*Organization, int64, error) {
	ctx = normalizeContext(ctx)

	var (
		clauses []string
		args    []any
	)
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.Query != "" {
		like := "%" + strings.ToLower(strings.TrimSpace(filter.Query)) + "%"
		clauses = append(clauses, "(LOWER(name) LIKE ? OR LOWER(slug) LIKE ?)")
		args = append(args, like, like)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var countBuilder strings.Builder
	countBuilder.WriteString("SELECT COUNT(*) FROM organizations")
	countBuilder.WriteString(whereSQL)
	var total int64
	if err := s.reader().QueryRowContext(ctx, s.rebind(countBuilder.String()), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count organizations: %w", err)
	}

	var listBuilder strings.Builder
	listBuilder.WriteString(`SELECT id, name, slug, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, allowed_models, metadata, status, created_at, updated_at
		FROM organizations`)
	listBuilder.WriteString(whereSQL)
	listBuilder.WriteString(" ORDER BY created_at DESC, id ASC")

	listArgs := append([]any(nil), args...)
	listArgs = appendPagination(&listBuilder, listArgs, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(listBuilder.String()), listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list organizations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*Organization
	for rows.Next() {
		org, scanErr := s.scanOrganization(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, org)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate organizations: %w", err)
	}
	return items, total, nil
}

// UpdateOrganization updates an existing organization record.
func (s *Store) UpdateOrganization(ctx context.Context, org *Organization) error {
	if org == nil || org.ID == "" {
		return errors.New("store: organization with ID is required")
	}
	ctx = normalizeContext(ctx)
	org.UpdatedAt = time.Now().UTC()

	modelsJSON, err := marshalStringSlice(org.AllowedModels)
	if err != nil {
		return fmt.Errorf("store: marshal organization allowed_models: %w", err)
	}
	metaJSON, err := marshalStringMap(org.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal organization metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt organization metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE organizations SET
		name = ?, slug = ?, description = ?, budget_usd = ?, budget_duration = ?,
		budget_reset_at = ?, soft_budget_pct = ?, spent_usd = ?, allowed_models = ?,
		metadata = ?, status = ?, updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query,
		org.Name,
		org.Slug,
		org.Description,
		nullableFloat64(org.BudgetUSD),
		org.BudgetDuration,
		s.formatOptionalTime(org.BudgetResetAt),
		org.SoftBudgetPct,
		org.SpentUSD,
		modelsJSON,
		storedMeta,
		org.Status,
		s.formatTime(org.UpdatedAt),
		org.ID,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: update organization: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update organization rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteOrganization deletes an organization by ID.
func (s *Store) DeleteOrganization(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM organizations WHERE id = ?"), id)
	if err != nil {
		return fmt.Errorf("store: delete organization: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete organization rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// IncrementOrgSpend atomically adds deltaUSD to an organization's spent_usd and returns the updated record.
func (s *Store) IncrementOrgSpend(ctx context.Context, orgID string, deltaUSD float64) (*Organization, error) {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE organizations SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), orgID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: increment organization spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: increment organization spend rows affected: %w", err)
	}
	if affected == 0 {
		return nil, ErrNotFound
	}
	return s.GetOrganization(ctx, orgID)
}

// AddOrgSpend atomically adds deltaUSD to an organization's spent_usd without reading the row back.
func (s *Store) AddOrgSpend(ctx context.Context, orgID string, deltaUSD float64) error {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE organizations SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), orgID,
	)
	if err != nil {
		return fmt.Errorf("store: add organization spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: add organization spend rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateTeam inserts a new team record.
func (s *Store) CreateTeam(ctx context.Context, team *Team) error {
	if team == nil {
		return errors.New("store: team must not be nil")
	}
	if strings.TrimSpace(team.Name) == "" {
		return errors.New("store: team name is required")
	}

	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	if team.ID == "" {
		id, err := generateID("team")
		if err != nil {
			return err
		}
		team.ID = id
	}
	if team.Status == "" {
		team.Status = "active"
	}
	if team.CreatedAt.IsZero() {
		team.CreatedAt = now
	}
	team.UpdatedAt = now
	if team.BudgetResetAt == nil && team.BudgetDuration != "" {
		if next, ok := NextBudgetReset(now, team.BudgetDuration); ok {
			team.BudgetResetAt = &next
		}
	}

	modelsJSON, err := marshalStringSlice(team.AllowedModels)
	if err != nil {
		return fmt.Errorf("store: marshal team allowed_models: %w", err)
	}
	metaJSON, err := marshalStringMap(team.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal team metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt team metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`INSERT INTO teams (
		id, org_id, name, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, max_rpm, max_tpm, allowed_models, metadata, status,
		created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)

	_, err = s.db.ExecContext(ctx, query,
		team.ID,
		nullableString(team.OrgID),
		team.Name,
		team.Description,
		nullableFloat64(team.BudgetUSD),
		team.BudgetDuration,
		s.formatOptionalTime(team.BudgetResetAt),
		team.SoftBudgetPct,
		team.SpentUSD,
		nullableInt64(team.MaxRPM),
		nullableInt64(team.MaxTPM),
		modelsJSON,
		storedMeta,
		team.Status,
		s.formatTime(team.CreatedAt),
		s.formatTime(team.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert team: %w", err)
	}
	return nil
}

// GetTeam fetches a team by ID.
func (s *Store) GetTeam(ctx context.Context, id string) (*Team, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, org_id, name, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, max_rpm, max_tpm, allowed_models, metadata, status, created_at, updated_at
		FROM teams WHERE id = ?`)
	return s.scanTeam(s.reader().QueryRowContext(ctx, query, id))
}

func (s *Store) scanTeam(row rowScanner) (*Team, error) {
	var (
		team      Team
		orgID     sql.NullString
		budget    sql.NullFloat64
		resetAt   dbTime
		maxRPM    sql.NullInt64
		maxTPM    sql.NullInt64
		modelsRaw string
		metaRaw   string
		createdAt dbTime
		updatedAt dbTime
	)
	err := row.Scan(
		&team.ID,
		&orgID,
		&team.Name,
		&team.Description,
		&budget,
		&team.BudgetDuration,
		&resetAt,
		&team.SoftBudgetPct,
		&team.SpentUSD,
		&maxRPM,
		&maxTPM,
		&modelsRaw,
		&metaRaw,
		&team.Status,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan team: %w", err)
	}
	team.OrgID = orgID.String
	if budget.Valid {
		v := budget.Float64
		team.BudgetUSD = &v
	}
	team.BudgetResetAt = resetAt.Ptr()
	if maxRPM.Valid {
		v := maxRPM.Int64
		team.MaxRPM = &v
	}
	if maxTPM.Valid {
		v := maxTPM.Int64
		team.MaxTPM = &v
	}
	team.CreatedAt = createdAt.Time()
	team.UpdatedAt = updatedAt.Time()

	if team.AllowedModels, err = unmarshalStringSlice(modelsRaw); err != nil {
		return nil, fmt.Errorf("store: decode team allowed_models: %w", err)
	}
	decryptedMeta, err := s.decryptJSONField(metaRaw)
	if err != nil {
		return nil, fmt.Errorf("store: decrypt team metadata: %w", err)
	}
	if team.Metadata, err = unmarshalStringMap(decryptedMeta); err != nil {
		return nil, fmt.Errorf("store: decode team metadata: %w", err)
	}
	return &team, nil
}

// ListTeams returns teams matching filter along with the total matching count.
func (s *Store) ListTeams(ctx context.Context, filter TeamFilter) ([]*Team, int64, error) {
	ctx = normalizeContext(ctx)

	var (
		clauses []string
		args    []any
	)
	if filter.OrgID != "" {
		clauses = append(clauses, "org_id = ?")
		args = append(args, filter.OrgID)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.Query != "" {
		like := "%" + strings.ToLower(strings.TrimSpace(filter.Query)) + "%"
		clauses = append(clauses, "LOWER(name) LIKE ?")
		args = append(args, like)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var countBuilder strings.Builder
	countBuilder.WriteString("SELECT COUNT(*) FROM teams")
	countBuilder.WriteString(whereSQL)
	var total int64
	if err := s.reader().QueryRowContext(ctx, s.rebind(countBuilder.String()), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count teams: %w", err)
	}

	var listBuilder strings.Builder
	listBuilder.WriteString(`SELECT id, org_id, name, description, budget_usd, budget_duration, budget_reset_at,
		soft_budget_pct, spent_usd, max_rpm, max_tpm, allowed_models, metadata, status, created_at, updated_at
		FROM teams`)
	listBuilder.WriteString(whereSQL)
	listBuilder.WriteString(" ORDER BY created_at DESC, id ASC")

	listArgs := append([]any(nil), args...)
	listArgs = appendPagination(&listBuilder, listArgs, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(listBuilder.String()), listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list teams: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*Team
	for rows.Next() {
		team, scanErr := s.scanTeam(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, team)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate teams: %w", err)
	}
	return items, total, nil
}

// UpdateTeam updates an existing team record.
func (s *Store) UpdateTeam(ctx context.Context, team *Team) error {
	if team == nil || team.ID == "" {
		return errors.New("store: team with ID is required")
	}
	ctx = normalizeContext(ctx)
	team.UpdatedAt = time.Now().UTC()

	modelsJSON, err := marshalStringSlice(team.AllowedModels)
	if err != nil {
		return fmt.Errorf("store: marshal team allowed_models: %w", err)
	}
	metaJSON, err := marshalStringMap(team.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal team metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt team metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE teams SET
		org_id = ?, name = ?, description = ?, budget_usd = ?, budget_duration = ?,
		budget_reset_at = ?, soft_budget_pct = ?, spent_usd = ?, max_rpm = ?, max_tpm = ?,
		allowed_models = ?, metadata = ?, status = ?, updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query,
		nullableString(team.OrgID),
		team.Name,
		team.Description,
		nullableFloat64(team.BudgetUSD),
		team.BudgetDuration,
		s.formatOptionalTime(team.BudgetResetAt),
		team.SoftBudgetPct,
		team.SpentUSD,
		nullableInt64(team.MaxRPM),
		nullableInt64(team.MaxTPM),
		modelsJSON,
		storedMeta,
		team.Status,
		s.formatTime(team.UpdatedAt),
		team.ID,
	)
	if err != nil {
		return fmt.Errorf("store: update team: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update team rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteTeam deletes a team by ID.
func (s *Store) DeleteTeam(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM teams WHERE id = ?"), id)
	if err != nil {
		return fmt.Errorf("store: delete team: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete team rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// IncrementTeamSpend atomically adds deltaUSD to a team's spent_usd and returns the updated record.
func (s *Store) IncrementTeamSpend(ctx context.Context, teamID string, deltaUSD float64) (*Team, error) {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE teams SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), teamID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: increment team spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: increment team spend rows affected: %w", err)
	}
	if affected == 0 {
		return nil, ErrNotFound
	}
	return s.GetTeam(ctx, teamID)
}

// AddTeamSpend atomically adds deltaUSD to a team's spent_usd without reading the row back.
func (s *Store) AddTeamSpend(ctx context.Context, teamID string, deltaUSD float64) error {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE teams SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), teamID,
	)
	if err != nil {
		return fmt.Errorf("store: add team spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: add team spend rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateUser inserts a new user record.
func (s *Store) CreateUser(ctx context.Context, user *User) error {
	if user == nil {
		return errors.New("store: user must not be nil")
	}
	if strings.TrimSpace(user.Email) == "" {
		return errors.New("store: user email is required")
	}

	ctx = normalizeContext(ctx)
	now := time.Now().UTC()

	if user.ID == "" {
		id, err := generateID("usr")
		if err != nil {
			return err
		}
		user.ID = id
	}
	if user.Role == "" {
		user.Role = "viewer"
	}
	if user.Status == "" {
		user.Status = "active"
	}
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	user.UpdatedAt = now
	if user.BudgetResetAt == nil && user.BudgetDuration != "" {
		if next, ok := NextBudgetReset(now, user.BudgetDuration); ok {
			user.BudgetResetAt = &next
		}
	}

	metaJSON, err := marshalStringMap(user.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal user metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt user metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`INSERT INTO users (
		id, org_id, team_id, email, name, role, sso_sub, budget_usd, budget_duration,
		budget_reset_at, spent_usd, status, metadata, created_at, updated_at
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)

	_, err = s.db.ExecContext(ctx, query,
		user.ID,
		nullableString(user.OrgID),
		nullableString(user.TeamID),
		strings.ToLower(strings.TrimSpace(user.Email)),
		user.Name,
		user.Role,
		user.SSOSub,
		nullableFloat64(user.BudgetUSD),
		user.BudgetDuration,
		s.formatOptionalTime(user.BudgetResetAt),
		user.SpentUSD,
		user.Status,
		storedMeta,
		s.formatTime(user.CreatedAt),
		s.formatTime(user.UpdatedAt),
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert user: %w", err)
	}
	return nil
}

// GetUser fetches a user by ID.
func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, org_id, team_id, email, name, role, sso_sub, budget_usd, budget_duration,
		budget_reset_at, spent_usd, status, metadata, created_at, updated_at
		FROM users WHERE id = ?`)
	return s.scanUser(s.reader().QueryRowContext(ctx, query, id))
}

// GetUserByEmail fetches a user by email (case-insensitive).
func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, org_id, team_id, email, name, role, sso_sub, budget_usd, budget_duration,
		budget_reset_at, spent_usd, status, metadata, created_at, updated_at
		FROM users WHERE email = ?`)
	return s.scanUser(s.reader().QueryRowContext(ctx, query, strings.ToLower(strings.TrimSpace(email))))
}

// GetUserBySSOSub fetches a user by OIDC/SSO subject identifier.
func (s *Store) GetUserBySSOSub(ctx context.Context, ssoSub string) (*User, error) {
	ctx = normalizeContext(ctx)
	query := s.rebind(`SELECT id, org_id, team_id, email, name, role, sso_sub, budget_usd, budget_duration,
		budget_reset_at, spent_usd, status, metadata, created_at, updated_at
		FROM users WHERE sso_sub = ?`)
	return s.scanUser(s.reader().QueryRowContext(ctx, query, strings.TrimSpace(ssoSub)))
}

func (s *Store) scanUser(row rowScanner) (*User, error) {
	var (
		user      User
		orgID     sql.NullString
		teamID    sql.NullString
		budget    sql.NullFloat64
		resetAt   dbTime
		metaRaw   string
		createdAt dbTime
		updatedAt dbTime
	)
	err := row.Scan(
		&user.ID,
		&orgID,
		&teamID,
		&user.Email,
		&user.Name,
		&user.Role,
		&user.SSOSub,
		&budget,
		&user.BudgetDuration,
		&resetAt,
		&user.SpentUSD,
		&user.Status,
		&metaRaw,
		&createdAt,
		&updatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan user: %w", err)
	}
	user.OrgID = orgID.String
	user.TeamID = teamID.String
	if budget.Valid {
		v := budget.Float64
		user.BudgetUSD = &v
	}
	user.BudgetResetAt = resetAt.Ptr()
	user.CreatedAt = createdAt.Time()
	user.UpdatedAt = updatedAt.Time()

	decryptedMeta, err := s.decryptJSONField(metaRaw)
	if err != nil {
		return nil, fmt.Errorf("store: decrypt user metadata: %w", err)
	}
	if user.Metadata, err = unmarshalStringMap(decryptedMeta); err != nil {
		return nil, fmt.Errorf("store: decode user metadata: %w", err)
	}
	return &user, nil
}

// ListUsers returns users matching filter along with the total matching count.
func (s *Store) ListUsers(ctx context.Context, filter UserFilter) ([]*User, int64, error) {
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
	if filter.Role != "" {
		clauses = append(clauses, "role = ?")
		args = append(args, filter.Role)
	}
	if filter.Status != "" {
		clauses = append(clauses, "status = ?")
		args = append(args, filter.Status)
	}
	if filter.Query != "" {
		like := "%" + strings.ToLower(strings.TrimSpace(filter.Query)) + "%"
		clauses = append(clauses, "(LOWER(email) LIKE ? OR LOWER(name) LIKE ?)")
		args = append(args, like, like)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var countBuilder strings.Builder
	countBuilder.WriteString("SELECT COUNT(*) FROM users")
	countBuilder.WriteString(whereSQL)
	var total int64
	if err := s.reader().QueryRowContext(ctx, s.rebind(countBuilder.String()), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count users: %w", err)
	}

	var listBuilder strings.Builder
	listBuilder.WriteString(`SELECT id, org_id, team_id, email, name, role, sso_sub, budget_usd, budget_duration,
		budget_reset_at, spent_usd, status, metadata, created_at, updated_at
		FROM users`)
	listBuilder.WriteString(whereSQL)
	listBuilder.WriteString(" ORDER BY created_at DESC, id ASC")

	listArgs := append([]any(nil), args...)
	listArgs = appendPagination(&listBuilder, listArgs, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(listBuilder.String()), listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: list users: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*User
	for rows.Next() {
		user, scanErr := s.scanUser(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, user)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate users: %w", err)
	}
	return items, total, nil
}

// UpdateUser updates an existing user record.
func (s *Store) UpdateUser(ctx context.Context, user *User) error {
	if user == nil || user.ID == "" {
		return errors.New("store: user with ID is required")
	}
	ctx = normalizeContext(ctx)
	user.UpdatedAt = time.Now().UTC()

	metaJSON, err := marshalStringMap(user.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal user metadata: %w", err)
	}
	storedMeta, err := s.encryptJSONField(metaJSON)
	if err != nil {
		return fmt.Errorf("store: encrypt user metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(`UPDATE users SET
		org_id = ?, team_id = ?, email = ?, name = ?, role = ?, sso_sub = ?,
		budget_usd = ?, budget_duration = ?, budget_reset_at = ?, spent_usd = ?,
		status = ?, metadata = ?, updated_at = ?
		WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, query,
		nullableString(user.OrgID),
		nullableString(user.TeamID),
		strings.ToLower(strings.TrimSpace(user.Email)),
		user.Name,
		user.Role,
		user.SSOSub,
		nullableFloat64(user.BudgetUSD),
		user.BudgetDuration,
		s.formatOptionalTime(user.BudgetResetAt),
		user.SpentUSD,
		user.Status,
		storedMeta,
		s.formatTime(user.UpdatedAt),
		user.ID,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: update user: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: update user rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteUser deletes a user by ID.
func (s *Store) DeleteUser(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx, s.rebind("DELETE FROM users WHERE id = ?"), id)
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete user rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// IncrementUserSpend atomically adds deltaUSD to a user's spent_usd and returns the updated record.
func (s *Store) IncrementUserSpend(ctx context.Context, userID string, deltaUSD float64) (*User, error) {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE users SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), userID,
	)
	if err != nil {
		return nil, fmt.Errorf("store: increment user spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("store: increment user spend rows affected: %w", err)
	}
	if affected == 0 {
		return nil, ErrNotFound
	}
	return s.GetUser(ctx, userID)
}

// AddUserSpend atomically adds deltaUSD to a user's spent_usd without reading the row back.
func (s *Store) AddUserSpend(ctx context.Context, userID string, deltaUSD float64) error {
	ctx = normalizeContext(ctx)
	deltaUSD = sanitizeCost(deltaUSD)
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()

	res, err := s.db.ExecContext(ctx,
		s.rebind("UPDATE users SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?"),
		deltaUSD, s.formatTime(now), userID,
	)
	if err != nil {
		return fmt.Errorf("store: add user spend: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: add user spend rows affected: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// CheckAndResetBudgets scans organizations, teams, users, and virtual keys whose budget_reset_at
// has elapsed at or before `now`, zeroes their accumulated spend/usage, and advances budget_reset_at
// according to their configured budget_duration. Returns the total number of reset entities.
func (s *Store) CheckAndResetBudgets(ctx context.Context, now time.Time) (int64, error) {
	ctx = normalizeContext(ctx)
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	unlock := s.lockWrite()
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("store: begin budget reset tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var totalReset int64
	nowParam := s.formatTime(now)

	// Reset string-duration budget tables: organizations, teams, users.
	type budgetEntity struct {
		id       string
		duration string
		resetAt  time.Time
	}

	tableQueries := []struct {
		selectSQL string
		updateSQL string
	}{
		{
			selectSQL: "SELECT id, budget_duration, budget_reset_at FROM organizations WHERE budget_duration <> '' AND budget_reset_at IS NOT NULL AND budget_reset_at <= ?",
			updateSQL: "UPDATE organizations SET spent_usd = 0, budget_reset_at = ?, updated_at = ? WHERE id = ?",
		},
		{
			selectSQL: "SELECT id, budget_duration, budget_reset_at FROM teams WHERE budget_duration <> '' AND budget_reset_at IS NOT NULL AND budget_reset_at <= ?",
			updateSQL: "UPDATE teams SET spent_usd = 0, budget_reset_at = ?, updated_at = ? WHERE id = ?",
		},
		{
			selectSQL: "SELECT id, budget_duration, budget_reset_at FROM users WHERE budget_duration <> '' AND budget_reset_at IS NOT NULL AND budget_reset_at <= ?",
			updateSQL: "UPDATE users SET spent_usd = 0, budget_reset_at = ?, updated_at = ? WHERE id = ?",
		},
	}

	for _, tq := range tableQueries {
		rows, qErr := tx.QueryContext(ctx, s.rebind(tq.selectSQL), nowParam)
		if qErr != nil {
			return 0, fmt.Errorf("store: query expired budgets: %w", qErr)
		}
		var due []budgetEntity
		for rows.Next() {
			var (
				id  string
				dur string
				rt  dbTime
			)
			if scanErr := rows.Scan(&id, &dur, &rt); scanErr != nil {
				_ = rows.Close()
				return 0, fmt.Errorf("store: scan expired budget: %w", scanErr)
			}
			due = append(due, budgetEntity{id: id, duration: dur, resetAt: rt.Time()})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("store: iterate expired budgets: %w", err)
		}
		_ = rows.Close()

		for _, item := range due {
			nextReset, ok := advanceResetPast(item.resetAt, now, item.duration)
			if !ok {
				continue
			}
			if _, execErr := tx.ExecContext(ctx, s.rebind(tq.updateSQL), s.formatTime(nextReset), nowParam, item.id); execErr != nil {
				return 0, fmt.Errorf("store: reset entity budget %s: %w", item.id, execErr)
			}
			totalReset++
		}
	}

	// Reset duration-nanosecond budget windows on virtual_keys.
	vkRows, err := tx.QueryContext(ctx,
		s.rebind("SELECT id, budget_duration, budget_reset_at FROM virtual_keys WHERE budget_duration > 0 AND budget_reset_at IS NOT NULL AND budget_reset_at <= ?"),
		nowParam,
	)
	if err != nil {
		return 0, fmt.Errorf("store: query expired key budgets: %w", err)
	}
	type dueKey struct {
		id      string
		dur     time.Duration
		resetAt time.Time
	}
	var dueKeys []dueKey
	for vkRows.Next() {
		var (
			id    string
			durNs int64
			rt    dbTime
		)
		if scanErr := vkRows.Scan(&id, &durNs, &rt); scanErr != nil {
			_ = vkRows.Close()
			return 0, fmt.Errorf("store: scan expired key budget: %w", scanErr)
		}
		dueKeys = append(dueKeys, dueKey{id: id, dur: time.Duration(durNs), resetAt: rt.Time()})
	}
	if err := vkRows.Err(); err != nil {
		_ = vkRows.Close()
		return 0, fmt.Errorf("store: iterate expired key budgets: %w", err)
	}
	_ = vkRows.Close()

	updateKeySQL := s.rebind(`UPDATE virtual_keys SET
		total_tokens = 0, total_requests = 0, total_cost = 0,
		budget_reset_at = ?, updated_at = ?
		WHERE id = ?`)
	for _, k := range dueKeys {
		nextReset := k.resetAt
		if nextReset.IsZero() {
			nextReset = now
		}
		for !nextReset.After(now) {
			nextReset = nextReset.Add(k.dur)
		}
		if _, execErr := tx.ExecContext(ctx, updateKeySQL, s.formatTime(nextReset), nowParam, k.id); execErr != nil {
			return 0, fmt.Errorf("store: reset virtual key budget %s: %w", k.id, execErr)
		}
		totalReset++
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: commit budget reset tx: %w", err)
	}
	return totalReset, nil
}

func appendPagination(b *strings.Builder, args []any, limit, offset int) []any {
	if limit <= 0 && offset > 0 {
		limit = 1000
	}
	if limit > 0 {
		b.WriteString(" LIMIT ?")
		args = append(args, limit)
	}
	if offset > 0 {
		b.WriteString(" OFFSET ?")
		args = append(args, offset)
	}
	return args
}

func sanitizeCost(v float64) float64 {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}
