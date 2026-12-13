package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SCIMTokenRecord stores a hashed SCIM v2 bearer token for IdP provisioning.
type SCIMTokenRecord struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	TokenHash      string     `json:"-"`
	OrgID          string     `json:"org_id,omitempty"`
	AllowedDomains []string   `json:"allowed_domains,omitempty"`
	Active         bool       `json:"active"`
	LastUsedAt     *time.Time `json:"last_used_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// MCPServerRecord stores a dynamically registered MCP server configuration.
type MCPServerRecord struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	ConfigJSON string    `json:"config_json"`
	Enabled    bool      `json:"enabled"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// A2AAgentRecord stores an A2A (Agent-to-Agent) registry entry.
type A2AAgentRecord struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Description  string    `json:"description,omitempty"`
	Adapter      string    `json:"adapter"`
	EndpointURL  string    `json:"endpoint_url"`
	ConfigJSON   string    `json:"config_json,omitempty"`
	CardJSON     string    `json:"card_json,omitempty"`
	AllowedOrgs  []string  `json:"allowed_orgs,omitempty"`
	AllowedTeams []string  `json:"allowed_teams,omitempty"`
	AllowedKeys  []string  `json:"allowed_keys,omitempty"`
	Killed       bool      `json:"killed"`
	KilledReason string    `json:"killed_reason,omitempty"`
	Enabled      bool      `json:"enabled"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

// GuardrailPolicyRecord stores a dynamically configured guardrail policy.
type GuardrailPolicyRecord struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Kind        string    `json:"kind"`
	Mode        string    `json:"mode"`
	ConfigJSON  string    `json:"config_json"`
	ScopeOrgID  string    `json:"scope_org_id,omitempty"`
	ScopeTeamID string    `json:"scope_team_id,omitempty"`
	ScopeKeyID  string    `json:"scope_key_id,omitempty"`
	Enabled     bool      `json:"enabled"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// VectorStoreRecord represents an OpenAI-compatible vector store.
type VectorStoreRecord struct {
	ID             string            `json:"id"`
	Name           string            `json:"name"`
	TenantID       string            `json:"tenant_id,omitempty"`
	OrgID          string            `json:"org_id,omitempty"`
	TeamID         string            `json:"team_id,omitempty"`
	EmbeddingModel string            `json:"embedding_model,omitempty"`
	Dimensions     int               `json:"dimensions,omitempty"`
	Status         string            `json:"status"`
	FileCount      int               `json:"file_count"`
	UsageBytes     int64             `json:"usage_bytes"`
	Metadata       map[string]string `json:"metadata,omitempty"`
	ExpiresAt      *time.Time        `json:"expires_at,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// VectorStoreFileRecord represents a file attached to a vector store.
type VectorStoreFileRecord struct {
	ID            string            `json:"id"`
	VectorStoreID string            `json:"vector_store_id"`
	FileID        string            `json:"file_id,omitempty"`
	Filename      string            `json:"filename,omitempty"`
	Status        string            `json:"status"`
	ChunkCount    int               `json:"chunk_count"`
	UsageBytes    int64             `json:"usage_bytes"`
	LastError     string            `json:"last_error,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

// VectorChunkRecord stores an embedded text chunk for similarity search.
type VectorChunkRecord struct {
	ID            string            `json:"id"`
	VectorStoreID string            `json:"vector_store_id"`
	FileID        string            `json:"file_id,omitempty"`
	ChunkIndex    int               `json:"chunk_index"`
	Content       string            `json:"content"`
	Embedding     []float64         `json:"embedding,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
}

// PromptRecord represents a versioned prompt template header.
type PromptRecord struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	TenantID      string            `json:"tenant_id,omitempty"`
	OrgID         string            `json:"org_id,omitempty"`
	TeamID        string            `json:"team_id,omitempty"`
	Description   string            `json:"description,omitempty"`
	LatestVersion int               `json:"latest_version"`
	Tags          []string          `json:"tags,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
}

// PromptVersionRecord represents an immutable version of a prompt template.
type PromptVersionRecord struct {
	ID            string    `json:"id"`
	PromptID      string    `json:"prompt_id"`
	Version       int       `json:"version"`
	Template      string    `json:"template"`
	SystemPrompt  string    `json:"system_prompt,omitempty"`
	Model         string    `json:"model,omitempty"`
	Variables     []string  `json:"variables,omitempty"`
	CommitMessage string    `json:"commit_message,omitempty"`
	CreatedBy     string    `json:"created_by,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// EvalRecord stores an OpenAI-compatible evaluation definition.
type EvalRecord struct {
	ID               string            `json:"id"`
	Name             string            `json:"name"`
	TenantID         string            `json:"tenant_id,omitempty"`
	OrgID            string            `json:"org_id,omitempty"`
	TeamID           string            `json:"team_id,omitempty"`
	DataSourceConfig string            `json:"data_source_config"`
	TestingCriteria  string            `json:"testing_criteria"`
	Metadata         map[string]string `json:"metadata,omitempty"`
	CreatedAt        time.Time         `json:"created_at"`
	UpdatedAt        time.Time         `json:"updated_at"`
}

// EvalRunRecord stores a single evaluation run and its item results.
type EvalRunRecord struct {
	ID           string     `json:"id"`
	EvalID       string     `json:"eval_id"`
	Name         string     `json:"name,omitempty"`
	Status       string     `json:"status"`
	Model        string     `json:"model,omitempty"`
	ResultCounts string     `json:"result_counts"`
	ResultsJSON  string     `json:"results_json"`
	ErrorMsg     string     `json:"error_msg,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
}

// VideoJobRecord stores a video generation job.
type VideoJobRecord struct {
	ID            string            `json:"id"`
	TenantID      string            `json:"tenant_id,omitempty"`
	OrgID         string            `json:"org_id,omitempty"`
	TeamID        string            `json:"team_id,omitempty"`
	KeyID         string            `json:"key_id,omitempty"`
	Provider      string            `json:"provider"`
	Model         string            `json:"model"`
	Prompt        string            `json:"prompt"`
	Status        string            `json:"status"`
	Progress      int               `json:"progress"`
	UpstreamJobID string            `json:"upstream_job_id,omitempty"`
	VideoURL      string            `json:"video_url,omitempty"`
	ContentType   string            `json:"content_type,omitempty"`
	Seconds       int               `json:"seconds,omitempty"`
	Size          string            `json:"size,omitempty"`
	CostUSD       float64           `json:"cost_usd,omitempty"`
	ErrorMsg      string            `json:"error_msg,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     time.Time         `json:"created_at"`
	UpdatedAt     time.Time         `json:"updated_at"`
	CompletedAt   *time.Time        `json:"completed_at,omitempty"`
}

// BlockUserVirtualKeys blocks all virtual keys owned by userID (e.g. on SCIM deprovisioning).
func (s *Store) BlockUserVirtualKeys(ctx context.Context, userID, reason string) (int64, error) {
	ctx = normalizeContext(ctx)
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return 0, nil
	}
	unlock := s.lockWrite()
	defer unlock()

	q := s.rebind(`UPDATE virtual_keys SET blocked = TRUE, is_active = FALSE, blocked_reason = ?, updated_at = ? WHERE user_id = ?`)
	res, err := s.db.ExecContext(ctx, q, reason, s.formatTime(time.Now().UTC()), userID)
	if err != nil {
		return 0, fmt.Errorf("store: block user virtual keys: %w", err)
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

// --- SCIM Tokens ---

func (s *Store) CreateSCIMToken(ctx context.Context, rec *SCIMTokenRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.TokenHash) == "" {
		return fmt.Errorf("store: scim token hash is required")
	}
	if rec.ID == "" {
		id, err := generateID("scim")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	domainsJSON, err := marshalStringSlice(rec.AllowedDomains)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO scim_tokens (id, name, token_hash, org_id, allowed_domains, active, last_used_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.Name, rec.TokenHash, rec.OrgID, domainsJSON, rec.Active, s.formatOptionalTime(rec.LastUsedAt), s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		if isUniqueConstraintErr(err) {
			return ErrAlreadyExists
		}
		return fmt.Errorf("store: create scim token: %w", err)
	}
	return nil
}

func (s *Store) GetSCIMTokenByHash(ctx context.Context, tokenHash string) (*SCIMTokenRecord, error) {
	ctx = normalizeContext(ctx)
	q := s.rebind(`SELECT id, name, token_hash, org_id, allowed_domains, active, last_used_at, created_at, updated_at FROM scim_tokens WHERE token_hash = ?`)
	row := s.reader().QueryRowContext(ctx, q, tokenHash)
	return scanSCIMToken(row)
}

func (s *Store) ListSCIMTokens(ctx context.Context) ([]*SCIMTokenRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, token_hash, org_id, allowed_domains, active, last_used_at, created_at, updated_at FROM scim_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: list scim tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*SCIMTokenRecord
	for rows.Next() {
		rec, scanErr := scanSCIMToken(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteSCIMToken(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM scim_tokens WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("store: delete scim token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) TouchSCIMToken(ctx context.Context, id string, usedAt time.Time) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	_, err := s.db.ExecContext(ctx, s.rebind(`UPDATE scim_tokens SET last_used_at = ?, updated_at = ? WHERE id = ?`), s.formatTime(usedAt.UTC()), s.formatTime(usedAt.UTC()), id)
	return err
}

func scanSCIMToken(row rowScanner) (*SCIMTokenRecord, error) {
	var rec SCIMTokenRecord
	var domainsRaw string
	var lastUsed, createdAt, updatedAt dbTime
	err := row.Scan(&rec.ID, &rec.Name, &rec.TokenHash, &rec.OrgID, &domainsRaw, &rec.Active, &lastUsed, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan scim token: %w", err)
	}
	rec.AllowedDomains, _ = unmarshalStringSlice(domainsRaw)
	rec.LastUsedAt = lastUsed.Ptr()
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	return &rec, nil
}

// --- Dynamic MCP Servers ---

func (s *Store) UpsertMCPServer(ctx context.Context, rec *MCPServerRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.Name) == "" {
		return fmt.Errorf("store: mcp server name is required")
	}
	if rec.ID == "" {
		id, err := generateID("mcp")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	storedCfg, err := s.encryptField(rec.ConfigJSON)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO mcp_servers (id, name, config_json, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET config_json = excluded.config_json, enabled = excluded.enabled, updated_at = excluded.updated_at`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.Name, storedCfg, rec.Enabled, s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: upsert mcp server: %w", err)
	}
	return nil
}

func (s *Store) ListMCPServers(ctx context.Context) ([]*MCPServerRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, config_json, enabled, created_at, updated_at FROM mcp_servers ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list mcp servers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*MCPServerRecord
	for rows.Next() {
		var rec MCPServerRecord
		var rawCfg string
		var createdAt, updatedAt dbTime
		if err := rows.Scan(&rec.ID, &rec.Name, &rawCfg, &rec.Enabled, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("store: scan mcp server: %w", err)
		}
		dec, err := s.decryptField(rawCfg)
		if err != nil {
			return nil, err
		}
		rec.ConfigJSON = dec
		rec.CreatedAt = createdAt.Time()
		rec.UpdatedAt = updatedAt.Time()
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteMCPServer(ctx context.Context, nameOrID string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM mcp_servers WHERE id = ? OR name = ?`), nameOrID, nameOrID)
	if err != nil {
		return fmt.Errorf("store: delete mcp server: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- A2A Agents ---

func (s *Store) UpsertA2AAgent(ctx context.Context, rec *A2AAgentRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.Name) == "" {
		return fmt.Errorf("store: a2a agent name is required")
	}
	if rec.ID == "" {
		id, err := generateID("agent")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	if rec.Adapter == "" {
		rec.Adapter = "a2a"
	}
	if rec.CardJSON == "" {
		rec.CardJSON = "{}"
	}
	if rec.ConfigJSON == "" {
		rec.ConfigJSON = "{}"
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	storedCfg, err := s.encryptField(rec.ConfigJSON)
	if err != nil {
		return err
	}
	orgsJSON, err := marshalStringSlice(rec.AllowedOrgs)
	if err != nil {
		return err
	}
	teamsJSON, err := marshalStringSlice(rec.AllowedTeams)
	if err != nil {
		return err
	}
	keysJSON, err := marshalStringSlice(rec.AllowedKeys)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO a2a_agents (id, name, description, adapter, endpoint_url, config_json, card_json, allowed_orgs, allowed_teams, allowed_keys, killed, killed_reason, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET description = excluded.description, adapter = excluded.adapter, endpoint_url = excluded.endpoint_url, config_json = excluded.config_json, card_json = excluded.card_json, allowed_orgs = excluded.allowed_orgs, allowed_teams = excluded.allowed_teams, allowed_keys = excluded.allowed_keys, killed = excluded.killed, killed_reason = excluded.killed_reason, enabled = excluded.enabled, updated_at = excluded.updated_at`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.Name, rec.Description, rec.Adapter, rec.EndpointURL, storedCfg, rec.CardJSON, orgsJSON, teamsJSON, keysJSON, rec.Killed, rec.KilledReason, rec.Enabled, s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: upsert a2a agent: %w", err)
	}
	return nil
}

func (s *Store) GetA2AAgent(ctx context.Context, idOrName string) (*A2AAgentRecord, error) {
	ctx = normalizeContext(ctx)
	q := s.rebind(`SELECT id, name, description, adapter, endpoint_url, config_json, card_json, allowed_orgs, allowed_teams, allowed_keys, killed, killed_reason, enabled, created_at, updated_at FROM a2a_agents WHERE id = ? OR name = ?`)
	return s.scanA2AAgent(s.reader().QueryRowContext(ctx, q, idOrName, idOrName))
}

func (s *Store) ListA2AAgents(ctx context.Context) ([]*A2AAgentRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, description, adapter, endpoint_url, config_json, card_json, allowed_orgs, allowed_teams, allowed_keys, killed, killed_reason, enabled, created_at, updated_at FROM a2a_agents ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list a2a agents: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*A2AAgentRecord
	for rows.Next() {
		rec, err := s.scanA2AAgent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) SetA2AAgentKilled(ctx context.Context, idOrName string, killed bool, reason string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`UPDATE a2a_agents SET killed = ?, killed_reason = ?, updated_at = ? WHERE id = ? OR name = ?`), killed, reason, s.formatTime(time.Now().UTC()), idOrName, idOrName)
	if err != nil {
		return fmt.Errorf("store: set a2a agent killed: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteA2AAgent(ctx context.Context, idOrName string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM a2a_agents WHERE id = ? OR name = ?`), idOrName, idOrName)
	if err != nil {
		return fmt.Errorf("store: delete a2a agent: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) scanA2AAgent(row rowScanner) (*A2AAgentRecord, error) {
	var rec A2AAgentRecord
	var rawCfg, orgsRaw, teamsRaw, keysRaw string
	var createdAt, updatedAt dbTime
	err := row.Scan(&rec.ID, &rec.Name, &rec.Description, &rec.Adapter, &rec.EndpointURL, &rawCfg, &rec.CardJSON, &orgsRaw, &teamsRaw, &keysRaw, &rec.Killed, &rec.KilledReason, &rec.Enabled, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan a2a agent: %w", err)
	}
	dec, err := s.decryptField(rawCfg)
	if err != nil {
		return nil, err
	}
	rec.ConfigJSON = dec
	rec.AllowedOrgs, _ = unmarshalStringSlice(orgsRaw)
	rec.AllowedTeams, _ = unmarshalStringSlice(teamsRaw)
	rec.AllowedKeys, _ = unmarshalStringSlice(keysRaw)
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	return &rec, nil
}

// --- Dynamic Guardrail Policies ---

func (s *Store) UpsertGuardrailPolicy(ctx context.Context, rec *GuardrailPolicyRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.Name) == "" || strings.TrimSpace(rec.Kind) == "" {
		return fmt.Errorf("store: guardrail policy name and kind are required")
	}
	if rec.ID == "" {
		id, err := generateID("gr")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	if rec.Mode == "" {
		rec.Mode = "pre_call"
	}
	if rec.ConfigJSON == "" {
		rec.ConfigJSON = "{}"
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	storedCfg, err := s.encryptField(rec.ConfigJSON)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO guardrail_policies (id, name, kind, mode, config_json, scope_org_id, scope_team_id, scope_key_id, enabled, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, mode = excluded.mode, config_json = excluded.config_json, scope_org_id = excluded.scope_org_id, scope_team_id = excluded.scope_team_id, scope_key_id = excluded.scope_key_id, enabled = excluded.enabled, updated_at = excluded.updated_at`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.Name, rec.Kind, rec.Mode, storedCfg, rec.ScopeOrgID, rec.ScopeTeamID, rec.ScopeKeyID, rec.Enabled, s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: upsert guardrail policy: %w", err)
	}
	return nil
}

func (s *Store) ListGuardrailPolicies(ctx context.Context) ([]*GuardrailPolicyRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, `SELECT id, name, kind, mode, config_json, scope_org_id, scope_team_id, scope_key_id, enabled, created_at, updated_at FROM guardrail_policies ORDER BY name ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list guardrail policies: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*GuardrailPolicyRecord
	for rows.Next() {
		var rec GuardrailPolicyRecord
		var rawCfg string
		var createdAt, updatedAt dbTime
		if err := rows.Scan(&rec.ID, &rec.Name, &rec.Kind, &rec.Mode, &rawCfg, &rec.ScopeOrgID, &rec.ScopeTeamID, &rec.ScopeKeyID, &rec.Enabled, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("store: scan guardrail policy: %w", err)
		}
		dec, err := s.decryptField(rawCfg)
		if err != nil {
			return nil, err
		}
		rec.ConfigJSON = dec
		rec.CreatedAt = createdAt.Time()
		rec.UpdatedAt = updatedAt.Time()
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteGuardrailPolicy(ctx context.Context, idOrName string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM guardrail_policies WHERE id = ? OR name = ?`), idOrName, idOrName)
	if err != nil {
		return fmt.Errorf("store: delete guardrail policy: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- Vector Stores, Files & Chunks ---

func (s *Store) CreateVectorStore(ctx context.Context, rec *VectorStoreRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil {
		return fmt.Errorf("store: vector store is nil")
	}
	if rec.ID == "" {
		id, err := generateID("vs")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	if rec.Status == "" {
		rec.Status = "completed"
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO vector_stores (id, name, tenant_id, org_id, team_id, embedding_model, dimensions, status, file_count, usage_bytes, metadata, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.Name, rec.TenantID, rec.OrgID, rec.TeamID, rec.EmbeddingModel, rec.Dimensions, rec.Status, rec.FileCount, rec.UsageBytes, metaJSON, s.formatOptionalTime(rec.ExpiresAt), s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: create vector store: %w", err)
	}
	return nil
}

func (s *Store) GetVectorStore(ctx context.Context, id string) (*VectorStoreRecord, error) {
	ctx = normalizeContext(ctx)
	q := s.rebind(`SELECT id, name, tenant_id, org_id, team_id, embedding_model, dimensions, status, file_count, usage_bytes, metadata, expires_at, created_at, updated_at FROM vector_stores WHERE id = ?`)
	return scanVectorStore(s.reader().QueryRowContext(ctx, q, id))
}

func (s *Store) ListVectorStores(ctx context.Context, tenantID string, limit int) ([]*VectorStoreRecord, error) {
	ctx = normalizeContext(ctx)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var b strings.Builder
	var args []any
	b.WriteString(`SELECT id, name, tenant_id, org_id, team_id, embedding_model, dimensions, status, file_count, usage_bytes, metadata, expires_at, created_at, updated_at FROM vector_stores`)
	if tenantID != "" {
		b.WriteString(` WHERE tenant_id = ?`)
		args = append(args, tenantID)
	}
	b.WriteString(` ORDER BY created_at DESC LIMIT ?`)
	args = append(args, limit)
	rows, err := s.reader().QueryContext(ctx, s.rebind(b.String()), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list vector stores: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*VectorStoreRecord
	for rows.Next() {
		rec, err := scanVectorStore(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateVectorStore(ctx context.Context, rec *VectorStoreRecord) error {
	ctx = normalizeContext(ctx)
	rec.UpdatedAt = time.Now().UTC()
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return err
	}
	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`UPDATE vector_stores SET name = ?, embedding_model = ?, dimensions = ?, status = ?, file_count = ?, usage_bytes = ?, metadata = ?, expires_at = ?, updated_at = ? WHERE id = ?`)
	res, err := s.db.ExecContext(ctx, q, rec.Name, rec.EmbeddingModel, rec.Dimensions, rec.Status, rec.FileCount, rec.UsageBytes, metaJSON, s.formatOptionalTime(rec.ExpiresAt), s.formatTime(rec.UpdatedAt), rec.ID)
	if err != nil {
		return fmt.Errorf("store: update vector store: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteVectorStore(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	_, _ = s.db.ExecContext(ctx, s.rebind(`DELETE FROM vector_chunks WHERE vector_store_id = ?`), id)
	_, _ = s.db.ExecContext(ctx, s.rebind(`DELETE FROM vector_store_files WHERE vector_store_id = ?`), id)
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM vector_stores WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("store: delete vector store: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanVectorStore(row rowScanner) (*VectorStoreRecord, error) {
	var rec VectorStoreRecord
	var metaRaw string
	var expiresAt, createdAt, updatedAt dbTime
	err := row.Scan(&rec.ID, &rec.Name, &rec.TenantID, &rec.OrgID, &rec.TeamID, &rec.EmbeddingModel, &rec.Dimensions, &rec.Status, &rec.FileCount, &rec.UsageBytes, &metaRaw, &expiresAt, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan vector store: %w", err)
	}
	rec.Metadata, _ = unmarshalStringMap(metaRaw)
	rec.ExpiresAt = expiresAt.Ptr()
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	return &rec, nil
}

func (s *Store) AddVectorStoreFileAndChunks(ctx context.Context, file *VectorStoreFileRecord, chunks []*VectorChunkRecord) error {
	ctx = normalizeContext(ctx)
	if file == nil || strings.TrimSpace(file.VectorStoreID) == "" {
		return fmt.Errorf("store: vector_store_id is required")
	}
	if file.ID == "" {
		id, err := generateID("vsf")
		if err != nil {
			return err
		}
		file.ID = id
	}
	if file.Status == "" {
		file.Status = "completed"
	}
	now := time.Now().UTC()
	if file.CreatedAt.IsZero() {
		file.CreatedAt = now
	}
	file.UpdatedAt = now
	file.ChunkCount = len(chunks)
	attrJSON, err := marshalStringMap(file.Attributes)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	qFile := s.rebind(`INSERT INTO vector_store_files (id, vector_store_id, file_id, filename, status, chunk_count, usage_bytes, last_error, attributes, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if _, err := tx.ExecContext(ctx, qFile, file.ID, file.VectorStoreID, file.FileID, file.Filename, file.Status, file.ChunkCount, file.UsageBytes, file.LastError, attrJSON, s.formatTime(file.CreatedAt), s.formatTime(file.UpdatedAt)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: insert vector store file: %w", err)
	}
	qChunk := s.rebind(`INSERT INTO vector_chunks (id, vector_store_id, file_id, chunk_index, content, embedding_json, attributes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	for i, ch := range chunks {
		if ch.ID == "" {
			id, genErr := generateID("vch")
			if genErr != nil {
				_ = tx.Rollback()
				return genErr
			}
			ch.ID = id
		}
		if ch.CreatedAt.IsZero() {
			ch.CreatedAt = now
		}
		embJSON, mErr := json.Marshal(ch.Embedding)
		if mErr != nil {
			_ = tx.Rollback()
			return mErr
		}
		cAttr, mErr := marshalStringMap(ch.Attributes)
		if mErr != nil {
			_ = tx.Rollback()
			return mErr
		}
		fileRef := ch.FileID
		if fileRef == "" {
			fileRef = file.ID
		}
		if _, err := tx.ExecContext(ctx, qChunk, ch.ID, file.VectorStoreID, fileRef, i, ch.Content, string(embJSON), cAttr, s.formatTime(ch.CreatedAt)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: insert vector chunk: %w", err)
		}
	}
	qStats := s.rebind(`UPDATE vector_stores SET file_count = file_count + 1, usage_bytes = usage_bytes + ?, updated_at = ? WHERE id = ?`)
	if _, err := tx.ExecContext(ctx, qStats, file.UsageBytes, s.formatTime(now), file.VectorStoreID); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: update vector store stats: %w", err)
	}
	return tx.Commit()
}

func (s *Store) ListVectorStoreFiles(ctx context.Context, vectorStoreID string) ([]*VectorStoreFileRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, s.rebind(`SELECT id, vector_store_id, file_id, filename, status, chunk_count, usage_bytes, last_error, attributes, created_at, updated_at FROM vector_store_files WHERE vector_store_id = ? ORDER BY created_at DESC`), vectorStoreID)
	if err != nil {
		return nil, fmt.Errorf("store: list vector store files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*VectorStoreFileRecord
	for rows.Next() {
		var rec VectorStoreFileRecord
		var attrRaw string
		var createdAt, updatedAt dbTime
		if err := rows.Scan(&rec.ID, &rec.VectorStoreID, &rec.FileID, &rec.Filename, &rec.Status, &rec.ChunkCount, &rec.UsageBytes, &rec.LastError, &attrRaw, &createdAt, &updatedAt); err != nil {
			return nil, fmt.Errorf("store: scan vector store file: %w", err)
		}
		rec.Attributes, _ = unmarshalStringMap(attrRaw)
		rec.CreatedAt = createdAt.Time()
		rec.UpdatedAt = updatedAt.Time()
		out = append(out, &rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteVectorStoreFile(ctx context.Context, vectorStoreID, fileID string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	var usageBytes int64
	_ = s.db.QueryRowContext(ctx, s.rebind(`SELECT usage_bytes FROM vector_store_files WHERE vector_store_id = ? AND (id = ? OR file_id = ?)`), vectorStoreID, fileID, fileID).Scan(&usageBytes)
	_, _ = s.db.ExecContext(ctx, s.rebind(`DELETE FROM vector_chunks WHERE vector_store_id = ? AND file_id = ?`), vectorStoreID, fileID)
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM vector_store_files WHERE vector_store_id = ? AND (id = ? OR file_id = ?)`), vectorStoreID, fileID, fileID)
	if err != nil {
		return fmt.Errorf("store: delete vector store file: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	_, _ = s.db.ExecContext(ctx, s.rebind(`UPDATE vector_stores SET file_count = CASE WHEN file_count > 0 THEN file_count - 1 ELSE 0 END, usage_bytes = CASE WHEN usage_bytes >= ? THEN usage_bytes - ? ELSE 0 END, updated_at = ? WHERE id = ?`), usageBytes, usageBytes, s.formatTime(time.Now().UTC()), vectorStoreID)
	return nil
}

func (s *Store) ListVectorChunks(ctx context.Context, vectorStoreID string) ([]*VectorChunkRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, s.rebind(`SELECT id, vector_store_id, file_id, chunk_index, content, embedding_json, attributes, created_at FROM vector_chunks WHERE vector_store_id = ? ORDER BY file_id, chunk_index`), vectorStoreID)
	if err != nil {
		return nil, fmt.Errorf("store: list vector chunks: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*VectorChunkRecord
	for rows.Next() {
		var rec VectorChunkRecord
		var embRaw, attrRaw string
		var createdAt dbTime
		if err := rows.Scan(&rec.ID, &rec.VectorStoreID, &rec.FileID, &rec.ChunkIndex, &rec.Content, &embRaw, &attrRaw, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan vector chunk: %w", err)
		}
		if embRaw != "" {
			_ = json.Unmarshal([]byte(embRaw), &rec.Embedding)
		}
		rec.Attributes, _ = unmarshalStringMap(attrRaw)
		rec.CreatedAt = createdAt.Time()
		out = append(out, &rec)
	}
	return out, rows.Err()
}

// --- Versioned Prompts ---

func (s *Store) CreatePrompt(ctx context.Context, p *PromptRecord, v *PromptVersionRecord) error {
	ctx = normalizeContext(ctx)
	if p == nil || v == nil || strings.TrimSpace(p.Name) == "" {
		return fmt.Errorf("store: prompt name and initial version are required")
	}
	if p.ID == "" {
		id, err := generateID("pmpt")
		if err != nil {
			return err
		}
		p.ID = id
	}
	now := time.Now().UTC()
	p.LatestVersion = 1
	p.CreatedAt = now
	p.UpdatedAt = now
	if v.ID == "" {
		id, err := generateID("pmpv")
		if err != nil {
			return err
		}
		v.ID = id
	}
	v.PromptID = p.ID
	v.Version = 1
	v.CreatedAt = now
	tagsJSON, err := marshalStringSlice(p.Tags)
	if err != nil {
		return err
	}
	metaJSON, err := marshalStringMap(p.Metadata)
	if err != nil {
		return err
	}
	varsJSON, err := marshalStringSlice(v.Variables)
	if err != nil {
		return err
	}

	unlock := s.lockWrite()
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO prompts (id, name, tenant_id, org_id, team_id, description, latest_version, tags, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		p.ID, p.Name, p.TenantID, p.OrgID, p.TeamID, p.Description, p.LatestVersion, tagsJSON, metaJSON, s.formatTime(p.CreatedAt), s.formatTime(p.UpdatedAt)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: create prompt: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO prompt_versions (id, prompt_id, version, template, system_prompt, model, variables, commit_message, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		v.ID, v.PromptID, v.Version, v.Template, v.SystemPrompt, v.Model, varsJSON, v.CommitMessage, v.CreatedBy, s.formatTime(v.CreatedAt)); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("store: create prompt version: %w", err)
	}
	return tx.Commit()
}

func (s *Store) AddPromptVersion(ctx context.Context, promptID string, v *PromptVersionRecord) (*PromptVersionRecord, error) {
	ctx = normalizeContext(ctx)
	if v == nil || strings.TrimSpace(promptID) == "" {
		return nil, fmt.Errorf("store: prompt id and version are required")
	}
	if v.ID == "" {
		id, err := generateID("pmpv")
		if err != nil {
			return nil, err
		}
		v.ID = id
	}
	varsJSON, err := marshalStringSlice(v.Variables)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()

	unlock := s.lockWrite()
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	var latest int
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT latest_version FROM prompts WHERE id = ?`), promptID).Scan(&latest); err != nil {
		_ = tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	v.PromptID = promptID
	v.Version = latest + 1
	v.CreatedAt = now
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO prompt_versions (id, prompt_id, version, template, system_prompt, model, variables, commit_message, created_by, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		v.ID, v.PromptID, v.Version, v.Template, v.SystemPrompt, v.Model, varsJSON, v.CommitMessage, v.CreatedBy, s.formatTime(v.CreatedAt)); err != nil {
		_ = tx.Rollback()
		return nil, fmt.Errorf("store: insert prompt version: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE prompts SET latest_version = ?, updated_at = ? WHERE id = ?`), v.Version, s.formatTime(now), promptID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Store) GetPrompt(ctx context.Context, id string) (*PromptRecord, error) {
	ctx = normalizeContext(ctx)
	return scanPrompt(s.reader().QueryRowContext(ctx, s.rebind(`SELECT id, name, tenant_id, org_id, team_id, description, latest_version, tags, metadata, created_at, updated_at FROM prompts WHERE id = ?`), id))
}

func (s *Store) GetPromptVersion(ctx context.Context, promptID string, version int) (*PromptVersionRecord, error) {
	ctx = normalizeContext(ctx)
	if version <= 0 {
		p, err := s.GetPrompt(ctx, promptID)
		if err != nil {
			return nil, err
		}
		version = p.LatestVersion
	}
	return scanPromptVersion(s.reader().QueryRowContext(ctx, s.rebind(`SELECT id, prompt_id, version, template, system_prompt, model, variables, commit_message, created_by, created_at FROM prompt_versions WHERE prompt_id = ? AND version = ?`), promptID, version))
}

func (s *Store) ListPrompts(ctx context.Context, tenantID string) ([]*PromptRecord, error) {
	ctx = normalizeContext(ctx)
	var q string
	var args []any
	if tenantID != "" {
		q = s.rebind(`SELECT id, name, tenant_id, org_id, team_id, description, latest_version, tags, metadata, created_at, updated_at FROM prompts WHERE tenant_id = ? ORDER BY updated_at DESC`)
		args = append(args, tenantID)
	} else {
		q = `SELECT id, name, tenant_id, org_id, team_id, description, latest_version, tags, metadata, created_at, updated_at FROM prompts ORDER BY updated_at DESC`
	}
	rows, err := s.reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list prompts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*PromptRecord
	for rows.Next() {
		rec, err := scanPrompt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) ListPromptVersions(ctx context.Context, promptID string) ([]*PromptVersionRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, s.rebind(`SELECT id, prompt_id, version, template, system_prompt, model, variables, commit_message, created_by, created_at FROM prompt_versions WHERE prompt_id = ? ORDER BY version DESC`), promptID)
	if err != nil {
		return nil, fmt.Errorf("store: list prompt versions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*PromptVersionRecord
	for rows.Next() {
		rec, err := scanPromptVersion(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeletePrompt(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	_, _ = s.db.ExecContext(ctx, s.rebind(`DELETE FROM prompt_versions WHERE prompt_id = ?`), id)
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM prompts WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("store: delete prompt: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanPrompt(row rowScanner) (*PromptRecord, error) {
	var rec PromptRecord
	var tagsRaw, metaRaw string
	var createdAt, updatedAt dbTime
	err := row.Scan(&rec.ID, &rec.Name, &rec.TenantID, &rec.OrgID, &rec.TeamID, &rec.Description, &rec.LatestVersion, &tagsRaw, &metaRaw, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan prompt: %w", err)
	}
	rec.Tags, _ = unmarshalStringSlice(tagsRaw)
	rec.Metadata, _ = unmarshalStringMap(metaRaw)
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	return &rec, nil
}

func scanPromptVersion(row rowScanner) (*PromptVersionRecord, error) {
	var rec PromptVersionRecord
	var varsRaw string
	var createdAt dbTime
	err := row.Scan(&rec.ID, &rec.PromptID, &rec.Version, &rec.Template, &rec.SystemPrompt, &rec.Model, &varsRaw, &rec.CommitMessage, &rec.CreatedBy, &createdAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan prompt version: %w", err)
	}
	rec.Variables, _ = unmarshalStringSlice(varsRaw)
	rec.CreatedAt = createdAt.Time()
	return &rec, nil
}

// --- Evals & Eval Runs ---

func (s *Store) CreateEval(ctx context.Context, rec *EvalRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.Name) == "" {
		return fmt.Errorf("store: eval name is required")
	}
	if rec.ID == "" {
		id, err := generateID("eval")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	if rec.DataSourceConfig == "" {
		rec.DataSourceConfig = "{}"
	}
	if rec.TestingCriteria == "" {
		rec.TestingCriteria = "[]"
	}
	now := time.Now().UTC()
	rec.CreatedAt = now
	rec.UpdatedAt = now
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return err
	}
	unlock := s.lockWrite()
	defer unlock()
	_, err = s.db.ExecContext(ctx, s.rebind(`INSERT INTO evals (id, name, tenant_id, org_id, team_id, data_source_config, testing_criteria, metadata, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		rec.ID, rec.Name, rec.TenantID, rec.OrgID, rec.TeamID, rec.DataSourceConfig, rec.TestingCriteria, metaJSON, s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt))
	if err != nil {
		return fmt.Errorf("store: create eval: %w", err)
	}
	return nil
}

func (s *Store) GetEval(ctx context.Context, id string) (*EvalRecord, error) {
	ctx = normalizeContext(ctx)
	return scanEval(s.reader().QueryRowContext(ctx, s.rebind(`SELECT id, name, tenant_id, org_id, team_id, data_source_config, testing_criteria, metadata, created_at, updated_at FROM evals WHERE id = ?`), id))
}

func (s *Store) ListEvals(ctx context.Context, tenantID string) ([]*EvalRecord, error) {
	ctx = normalizeContext(ctx)
	var q string
	var args []any
	if tenantID != "" {
		q = s.rebind(`SELECT id, name, tenant_id, org_id, team_id, data_source_config, testing_criteria, metadata, created_at, updated_at FROM evals WHERE tenant_id = ? ORDER BY created_at DESC`)
		args = append(args, tenantID)
	} else {
		q = `SELECT id, name, tenant_id, org_id, team_id, data_source_config, testing_criteria, metadata, created_at, updated_at FROM evals ORDER BY created_at DESC`
	}
	rows, err := s.reader().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list evals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*EvalRecord
	for rows.Next() {
		rec, err := scanEval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteEval(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	_, _ = s.db.ExecContext(ctx, s.rebind(`DELETE FROM eval_runs WHERE eval_id = ?`), id)
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM evals WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("store: delete eval: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanEval(row rowScanner) (*EvalRecord, error) {
	var rec EvalRecord
	var metaRaw string
	var createdAt, updatedAt dbTime
	err := row.Scan(&rec.ID, &rec.Name, &rec.TenantID, &rec.OrgID, &rec.TeamID, &rec.DataSourceConfig, &rec.TestingCriteria, &metaRaw, &createdAt, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan eval: %w", err)
	}
	rec.Metadata, _ = unmarshalStringMap(metaRaw)
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	return &rec, nil
}

func (s *Store) SaveEvalRun(ctx context.Context, rec *EvalRunRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil || strings.TrimSpace(rec.EvalID) == "" {
		return fmt.Errorf("store: eval_id is required")
	}
	if rec.ID == "" {
		id, err := generateID("evalrun")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	if rec.ResultCounts == "" {
		rec.ResultCounts = "{}"
	}
	if rec.ResultsJSON == "" {
		rec.ResultsJSON = "[]"
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = time.Now().UTC()
	}
	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO eval_runs (id, eval_id, name, status, model, result_counts, results_json, error_msg, created_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET status = excluded.status, result_counts = excluded.result_counts, results_json = excluded.results_json, error_msg = excluded.error_msg, completed_at = excluded.completed_at`)
	_, err := s.db.ExecContext(ctx, q, rec.ID, rec.EvalID, rec.Name, rec.Status, rec.Model, rec.ResultCounts, rec.ResultsJSON, rec.ErrorMsg, s.formatTime(rec.CreatedAt), s.formatOptionalTime(rec.CompletedAt))
	if err != nil {
		return fmt.Errorf("store: save eval run: %w", err)
	}
	return nil
}

func (s *Store) GetEvalRun(ctx context.Context, evalID, runID string) (*EvalRunRecord, error) {
	ctx = normalizeContext(ctx)
	return scanEvalRun(s.reader().QueryRowContext(ctx, s.rebind(`SELECT id, eval_id, name, status, model, result_counts, results_json, error_msg, created_at, completed_at FROM eval_runs WHERE eval_id = ? AND id = ?`), evalID, runID))
}

func (s *Store) ListEvalRuns(ctx context.Context, evalID string) ([]*EvalRunRecord, error) {
	ctx = normalizeContext(ctx)
	rows, err := s.reader().QueryContext(ctx, s.rebind(`SELECT id, eval_id, name, status, model, result_counts, results_json, error_msg, created_at, completed_at FROM eval_runs WHERE eval_id = ? ORDER BY created_at DESC`), evalID)
	if err != nil {
		return nil, fmt.Errorf("store: list eval runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*EvalRunRecord
	for rows.Next() {
		rec, err := scanEvalRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func scanEvalRun(row rowScanner) (*EvalRunRecord, error) {
	var rec EvalRunRecord
	var createdAt, completedAt dbTime
	err := row.Scan(&rec.ID, &rec.EvalID, &rec.Name, &rec.Status, &rec.Model, &rec.ResultCounts, &rec.ResultsJSON, &rec.ErrorMsg, &createdAt, &completedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan eval run: %w", err)
	}
	rec.CreatedAt = createdAt.Time()
	rec.CompletedAt = completedAt.Ptr()
	return &rec, nil
}

// --- Video Jobs ---

func (s *Store) SaveVideoJob(ctx context.Context, rec *VideoJobRecord) error {
	ctx = normalizeContext(ctx)
	if rec == nil {
		return fmt.Errorf("store: video job is nil")
	}
	if rec.ID == "" {
		id, err := generateID("vid")
		if err != nil {
			return err
		}
		rec.ID = id
	}
	now := time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = now
	}
	rec.UpdatedAt = now
	metaJSON, err := marshalStringMap(rec.Metadata)
	if err != nil {
		return err
	}
	unlock := s.lockWrite()
	defer unlock()
	q := s.rebind(`INSERT INTO video_jobs (id, tenant_id, org_id, team_id, key_id, provider, model, prompt, status, progress, upstream_job_id, video_url, content_type, seconds, size, cost_usd, error_msg, metadata, created_at, updated_at, completed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET status = excluded.status, progress = excluded.progress, upstream_job_id = excluded.upstream_job_id, video_url = excluded.video_url, content_type = excluded.content_type, cost_usd = excluded.cost_usd, error_msg = excluded.error_msg, metadata = excluded.metadata, updated_at = excluded.updated_at, completed_at = excluded.completed_at`)
	_, err = s.db.ExecContext(ctx, q, rec.ID, rec.TenantID, rec.OrgID, rec.TeamID, rec.KeyID, rec.Provider, rec.Model, rec.Prompt, rec.Status, rec.Progress, rec.UpstreamJobID, rec.VideoURL, rec.ContentType, rec.Seconds, rec.Size, sanitizeCost(rec.CostUSD), rec.ErrorMsg, metaJSON, s.formatTime(rec.CreatedAt), s.formatTime(rec.UpdatedAt), s.formatOptionalTime(rec.CompletedAt))
	if err != nil {
		return fmt.Errorf("store: save video job: %w", err)
	}
	return nil
}

func (s *Store) GetVideoJob(ctx context.Context, id string) (*VideoJobRecord, error) {
	ctx = normalizeContext(ctx)
	return scanVideoJob(s.reader().QueryRowContext(ctx, s.rebind(`SELECT id, tenant_id, org_id, team_id, key_id, provider, model, prompt, status, progress, upstream_job_id, video_url, content_type, seconds, size, cost_usd, error_msg, metadata, created_at, updated_at, completed_at FROM video_jobs WHERE id = ?`), id))
}

func (s *Store) ListVideoJobs(ctx context.Context, tenantID string, limit int) ([]*VideoJobRecord, error) {
	ctx = normalizeContext(ctx)
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var b strings.Builder
	var args []any
	b.WriteString(`SELECT id, tenant_id, org_id, team_id, key_id, provider, model, prompt, status, progress, upstream_job_id, video_url, content_type, seconds, size, cost_usd, error_msg, metadata, created_at, updated_at, completed_at FROM video_jobs`)
	if tenantID != "" {
		b.WriteString(` WHERE tenant_id = ?`)
		args = append(args, tenantID)
	}
	b.WriteString(` ORDER BY created_at DESC LIMIT ?`)
	args = append(args, limit)
	rows, err := s.reader().QueryContext(ctx, s.rebind(b.String()), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list video jobs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*VideoJobRecord
	for rows.Next() {
		rec, err := scanVideoJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteVideoJob(ctx context.Context, id string) error {
	ctx = normalizeContext(ctx)
	unlock := s.lockWrite()
	defer unlock()
	res, err := s.db.ExecContext(ctx, s.rebind(`DELETE FROM video_jobs WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("store: delete video job: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanVideoJob(row rowScanner) (*VideoJobRecord, error) {
	var rec VideoJobRecord
	var metaRaw string
	var createdAt, updatedAt, completedAt dbTime
	err := row.Scan(&rec.ID, &rec.TenantID, &rec.OrgID, &rec.TeamID, &rec.KeyID, &rec.Provider, &rec.Model, &rec.Prompt, &rec.Status, &rec.Progress, &rec.UpstreamJobID, &rec.VideoURL, &rec.ContentType, &rec.Seconds, &rec.Size, &rec.CostUSD, &rec.ErrorMsg, &metaRaw, &createdAt, &updatedAt, &completedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan video job: %w", err)
	}
	rec.Metadata, _ = unmarshalStringMap(metaRaw)
	rec.CreatedAt = createdAt.Time()
	rec.UpdatedAt = updatedAt.Time()
	rec.CompletedAt = completedAt.Ptr()
	return &rec, nil
}
