package store

import (
	"context"
	"fmt"
	"time"
)

type migration struct {
	version int
	name    string
	stmts   func(Dialect) []string
}

func schemaMigrations() []migration {
	return []migration{
		{
			version: 1,
			name:    "initial_core_schema",
			stmts:   migrationV1Statements,
		},
	}
}

func timestampColType(d Dialect) string {
	if d == DialectPostgres {
		return "TIMESTAMPTZ"
	}
	return "TEXT"
}

func jsonColType(d Dialect) string {
	if d == DialectPostgres {
		return "JSONB"
	}
	return "TEXT"
}

func migrationV1Statements(d Dialect) []string {
	ts := timestampColType(d)
	js := jsonColType(d)

	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS organizations (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			slug TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			budget_usd DOUBLE PRECISION,
			budget_duration TEXT NOT NULL DEFAULT '',
			budget_reset_at %s,
			soft_budget_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
			allowed_models %s NOT NULL DEFAULT '[]',
			metadata %s NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'active',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, js, js, ts, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS teams (
			id TEXT PRIMARY KEY,
			org_id TEXT REFERENCES organizations(id) ON DELETE SET NULL,
			name TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			budget_usd DOUBLE PRECISION,
			budget_duration TEXT NOT NULL DEFAULT '',
			budget_reset_at %s,
			soft_budget_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
			max_rpm BIGINT,
			max_tpm BIGINT,
			allowed_models %s NOT NULL DEFAULT '[]',
			metadata %s NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'active',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, js, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_teams_org_id ON teams(org_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS users (
			id TEXT PRIMARY KEY,
			org_id TEXT REFERENCES organizations(id) ON DELETE SET NULL,
			team_id TEXT REFERENCES teams(id) ON DELETE SET NULL,
			email TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'viewer',
			sso_sub TEXT NOT NULL DEFAULT '',
			budget_usd DOUBLE PRECISION,
			budget_duration TEXT NOT NULL DEFAULT '',
			budget_reset_at %s,
			spent_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'active',
			metadata %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_users_org_id ON users(org_id)`,
		`CREATE INDEX IF NOT EXISTS idx_users_team_id ON users(team_id)`,
		`CREATE INDEX IF NOT EXISTS idx_users_sso_sub ON users(sso_sub)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS virtual_keys (
			id TEXT PRIMARY KEY,
			key_hash TEXT NOT NULL UNIQUE,
			key_prefix TEXT NOT NULL DEFAULT '',
			key_enc_or_raw TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			org_id TEXT REFERENCES organizations(id) ON DELETE SET NULL,
			team_id TEXT REFERENCES teams(id) ON DELETE SET NULL,
			user_id TEXT REFERENCES users(id) ON DELETE SET NULL,
			models %s NOT NULL DEFAULT '[]',
			max_tokens BIGINT,
			max_requests BIGINT,
			max_rpm BIGINT,
			max_tpm BIGINT,
			budget_usd DOUBLE PRECISION,
			budget_duration BIGINT NOT NULL DEFAULT 0,
			budget_reset_at %s,
			soft_budget_pct DOUBLE PRECISION NOT NULL DEFAULT 0,
			total_tokens BIGINT NOT NULL DEFAULT 0,
			total_requests BIGINT NOT NULL DEFAULT 0,
			total_cost DOUBLE PRECISION NOT NULL DEFAULT 0,
			last_used %s,
			expires_at %s,
			is_active BOOLEAN NOT NULL DEFAULT TRUE,
			blocked BOOLEAN NOT NULL DEFAULT FALSE,
			blocked_reason TEXT NOT NULL DEFAULT '',
			rotated_from TEXT NOT NULL DEFAULT '',
			grace_until %s,
			metadata %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, ts, ts, ts, ts, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_virtual_keys_org_id ON virtual_keys(org_id)`,
		`CREATE INDEX IF NOT EXISTS idx_virtual_keys_team_id ON virtual_keys(team_id)`,
		`CREATE INDEX IF NOT EXISTS idx_virtual_keys_user_id ON virtual_keys(user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_virtual_keys_rotated_from ON virtual_keys(rotated_from)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS tenants (
			id TEXT PRIMARY KEY,
			payload %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS spend_logs (
			id TEXT PRIMARY KEY,
			request_id TEXT NOT NULL DEFAULT '',
			timestamp %s NOT NULL,
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			user_id TEXT NOT NULL DEFAULT '',
			key_id TEXT NOT NULL DEFAULT '',
			key_name TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			region TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			requested_model TEXT NOT NULL DEFAULT '',
			endpoint TEXT NOT NULL DEFAULT '',
			status_code INTEGER NOT NULL DEFAULT 0,
			latency_ms BIGINT NOT NULL DEFAULT 0,
			ttft_ms BIGINT NOT NULL DEFAULT 0,
			prompt_tokens BIGINT NOT NULL DEFAULT 0,
			completion_tokens BIGINT NOT NULL DEFAULT 0,
			total_tokens BIGINT NOT NULL DEFAULT 0,
			cached_tokens BIGINT NOT NULL DEFAULT 0,
			cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
			cache_hit BOOLEAN NOT NULL DEFAULT FALSE,
			stream BOOLEAN NOT NULL DEFAULT FALSE,
			error_msg TEXT NOT NULL DEFAULT '',
			metadata %s NOT NULL DEFAULT '{}'
		)`, ts, js),

		`CREATE INDEX IF NOT EXISTS idx_spend_logs_timestamp ON spend_logs(timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_spend_logs_org_timestamp ON spend_logs(org_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_spend_logs_team_timestamp ON spend_logs(team_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_spend_logs_key_timestamp ON spend_logs(key_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_spend_logs_model_timestamp ON spend_logs(model, timestamp)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS audit_logs (
			id TEXT PRIMARY KEY,
			seq BIGINT NOT NULL UNIQUE,
			timestamp %s NOT NULL,
			event_type TEXT NOT NULL DEFAULT '',
			category TEXT NOT NULL DEFAULT '',
			severity TEXT NOT NULL DEFAULT 'info',
			actor_id TEXT NOT NULL DEFAULT '',
			actor_email TEXT NOT NULL DEFAULT '',
			actor_role TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL DEFAULT '',
			resource_type TEXT NOT NULL DEFAULT '',
			resource_id TEXT NOT NULL DEFAULT '',
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			ip_address TEXT NOT NULL DEFAULT '',
			user_agent TEXT NOT NULL DEFAULT '',
			request_id TEXT NOT NULL DEFAULT '',
			result TEXT NOT NULL DEFAULT '',
			before_json TEXT NOT NULL DEFAULT '',
			after_json TEXT NOT NULL DEFAULT '',
			details_json TEXT NOT NULL DEFAULT '',
			prev_hash TEXT NOT NULL,
			entry_hash TEXT NOT NULL
		)`, ts),

		`CREATE INDEX IF NOT EXISTS idx_audit_logs_timestamp ON audit_logs(timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_org_timestamp ON audit_logs(org_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_actor_timestamp ON audit_logs(actor_id, timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_event_timestamp ON audit_logs(event_type, timestamp)`,
	}
}

func (s *Store) migrate(ctx context.Context) error {
	unlock := s.lockWrite()
	defer unlock()

	ts := timestampColType(s.dialect)
	createMeta := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		name TEXT NOT NULL,
		applied_at %s NOT NULL
	)`, ts)
	if _, err := s.db.ExecContext(ctx, createMeta); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	applied := make(map[int]bool)
	rows, err := s.db.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return fmt.Errorf("query schema_migrations: %w", err)
	}
	for rows.Next() {
		var v int
		if scanErr := rows.Scan(&v); scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan schema_migrations: %w", scanErr)
		}
		applied[v] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate schema_migrations: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close schema_migrations rows: %w", err)
	}

	for _, m := range schemaMigrations() {
		if applied[m.version] {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", m.version, err)
		}
		for _, stmt := range m.stmts(s.dialect) {
			if _, execErr := tx.ExecContext(ctx, stmt); execErr != nil {
				_ = tx.Rollback()
				return fmt.Errorf("migration %d (%s): %w", m.version, m.name, execErr)
			}
		}
		insertVer := s.rebind("INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)")
		if _, err := tx.ExecContext(ctx, insertVer, m.version, m.name, s.formatTime(time.Now().UTC())); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration %d: %w", m.version, err)
		}
	}

	return nil
}
