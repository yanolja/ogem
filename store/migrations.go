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
		{
			version: 2,
			name:    "enterprise_platform_schema",
			stmts:   migrationV2Statements,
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

func migrationV2Statements(d Dialect) []string {
	ts := timestampColType(d)
	js := jsonColType(d)

	return []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS scim_tokens (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			token_hash TEXT NOT NULL UNIQUE,
			org_id TEXT NOT NULL DEFAULT '',
			allowed_domains %s NOT NULL DEFAULT '[]',
			active BOOLEAN NOT NULL DEFAULT TRUE,
			last_used_at %s,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, ts, ts, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS mcp_servers (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			config_json TEXT NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS a2a_agents (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			description TEXT NOT NULL DEFAULT '',
			adapter TEXT NOT NULL DEFAULT 'a2a',
			endpoint_url TEXT NOT NULL DEFAULT '',
			config_json TEXT NOT NULL DEFAULT '{}',
			card_json %s NOT NULL DEFAULT '{}',
			allowed_orgs %s NOT NULL DEFAULT '[]',
			allowed_teams %s NOT NULL DEFAULT '[]',
			allowed_keys %s NOT NULL DEFAULT '[]',
			killed BOOLEAN NOT NULL DEFAULT FALSE,
			killed_reason TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, js, js, js, ts, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS guardrail_policies (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL,
			mode TEXT NOT NULL DEFAULT 'pre_call',
			config_json TEXT NOT NULL DEFAULT '{}',
			scope_org_id TEXT NOT NULL DEFAULT '',
			scope_team_id TEXT NOT NULL DEFAULT '',
			scope_key_id TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT TRUE,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_guardrail_policies_scope ON guardrail_policies(scope_org_id, scope_team_id, scope_key_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS vector_stores (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL DEFAULT '',
			tenant_id TEXT NOT NULL DEFAULT '',
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			embedding_model TEXT NOT NULL DEFAULT '',
			dimensions INTEGER NOT NULL DEFAULT 0,
			status TEXT NOT NULL DEFAULT 'completed',
			file_count INTEGER NOT NULL DEFAULT 0,
			usage_bytes BIGINT NOT NULL DEFAULT 0,
			metadata %s NOT NULL DEFAULT '{}',
			expires_at %s,
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, ts, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_vector_stores_tenant ON vector_stores(tenant_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS vector_store_files (
			id TEXT PRIMARY KEY,
			vector_store_id TEXT NOT NULL REFERENCES vector_stores(id) ON DELETE CASCADE,
			file_id TEXT NOT NULL DEFAULT '',
			filename TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'completed',
			chunk_count INTEGER NOT NULL DEFAULT 0,
			usage_bytes BIGINT NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			attributes %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_vector_store_files_vs ON vector_store_files(vector_store_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS vector_chunks (
			id TEXT PRIMARY KEY,
			vector_store_id TEXT NOT NULL REFERENCES vector_stores(id) ON DELETE CASCADE,
			file_id TEXT NOT NULL DEFAULT '',
			chunk_index INTEGER NOT NULL DEFAULT 0,
			content TEXT NOT NULL,
			embedding_json TEXT NOT NULL DEFAULT '[]',
			attributes %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL
		)`, js, ts),

		`CREATE INDEX IF NOT EXISTS idx_vector_chunks_vs ON vector_chunks(vector_store_id)`,
		`CREATE INDEX IF NOT EXISTS idx_vector_chunks_file ON vector_chunks(vector_store_id, file_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS prompts (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			tenant_id TEXT NOT NULL DEFAULT '',
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			description TEXT NOT NULL DEFAULT '',
			latest_version INTEGER NOT NULL DEFAULT 1,
			tags %s NOT NULL DEFAULT '[]',
			metadata %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_prompts_tenant_name ON prompts(tenant_id, name)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS prompt_versions (
			id TEXT PRIMARY KEY,
			prompt_id TEXT NOT NULL REFERENCES prompts(id) ON DELETE CASCADE,
			version INTEGER NOT NULL,
			template TEXT NOT NULL,
			system_prompt TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			variables %s NOT NULL DEFAULT '[]',
			commit_message TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			created_at %s NOT NULL,
			UNIQUE(prompt_id, version)
		)`, js, ts),

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS evals (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			tenant_id TEXT NOT NULL DEFAULT '',
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			data_source_config %s NOT NULL DEFAULT '{}',
			testing_criteria %s NOT NULL DEFAULT '[]',
			metadata %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL
		)`, js, js, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_evals_tenant ON evals(tenant_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS eval_runs (
			id TEXT PRIMARY KEY,
			eval_id TEXT NOT NULL REFERENCES evals(id) ON DELETE CASCADE,
			name TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			model TEXT NOT NULL DEFAULT '',
			result_counts %s NOT NULL DEFAULT '{}',
			results_json %s NOT NULL DEFAULT '[]',
			error_msg TEXT NOT NULL DEFAULT '',
			created_at %s NOT NULL,
			completed_at %s
		)`, js, js, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_eval_runs_eval ON eval_runs(eval_id)`,

		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS video_jobs (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL DEFAULT '',
			org_id TEXT NOT NULL DEFAULT '',
			team_id TEXT NOT NULL DEFAULT '',
			key_id TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			prompt TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'queued',
			progress INTEGER NOT NULL DEFAULT 0,
			upstream_job_id TEXT NOT NULL DEFAULT '',
			video_url TEXT NOT NULL DEFAULT '',
			content_type TEXT NOT NULL DEFAULT 'video/mp4',
			seconds INTEGER NOT NULL DEFAULT 0,
			size TEXT NOT NULL DEFAULT '',
			cost_usd DOUBLE PRECISION NOT NULL DEFAULT 0,
			error_msg TEXT NOT NULL DEFAULT '',
			metadata %s NOT NULL DEFAULT '{}',
			created_at %s NOT NULL,
			updated_at %s NOT NULL,
			completed_at %s
		)`, js, ts, ts, ts),

		`CREATE INDEX IF NOT EXISTS idx_video_jobs_tenant ON video_jobs(tenant_id, created_at)`,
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
