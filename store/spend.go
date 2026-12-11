package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const insertSpendLogSQL = `INSERT INTO spend_logs (
	id, request_id, timestamp, org_id, team_id, user_id, key_id, key_name,
	provider, region, model, requested_model, endpoint, status_code,
	latency_ms, ttft_ms, prompt_tokens, completion_tokens, total_tokens,
	cached_tokens, cost_usd, cache_hit, stream, error_msg, metadata
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

// InsertSpendLog persists a single inference spend log record.
func (s *Store) InsertSpendLog(ctx context.Context, log *SpendLog) error {
	if log == nil {
		return errors.New("store: spend log must not be nil")
	}
	ctx = normalizeContext(ctx)

	if log.ID == "" {
		id, err := generateID("spnd")
		if err != nil {
			return err
		}
		log.ID = id
	}
	if log.Timestamp.IsZero() {
		log.Timestamp = time.Now().UTC()
	} else {
		log.Timestamp = log.Timestamp.UTC()
	}
	log.CostUSD = sanitizeCost(log.CostUSD)

	metaJSON, err := marshalStringMap(log.Metadata)
	if err != nil {
		return fmt.Errorf("store: marshal spend log metadata: %w", err)
	}

	unlock := s.lockWrite()
	defer unlock()

	query := s.rebind(insertSpendLogSQL)

	_, err = s.db.ExecContext(ctx, query,
		log.ID,
		log.RequestID,
		s.formatTime(log.Timestamp),
		log.OrgID,
		log.TeamID,
		log.UserID,
		log.KeyID,
		log.KeyName,
		log.Provider,
		log.Region,
		log.Model,
		log.RequestedModel,
		log.Endpoint,
		log.StatusCode,
		log.LatencyMs,
		log.TTFTMs,
		log.PromptTokens,
		log.CompletionTokens,
		log.TotalTokens,
		log.CachedTokens,
		log.CostUSD,
		log.CacheHit,
		log.Stream,
		log.ErrorMsg,
		metaJSON,
	)
	if err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert spend log: %w", err)
	}
	return nil
}

type spendDeltaEntry struct {
	id    string
	delta float64
}

func sortedPositiveDeltas(m map[string]float64) []spendDeltaEntry {
	if len(m) == 0 {
		return nil
	}
	entries := make([]spendDeltaEntry, 0, len(m))
	for id, raw := range m {
		if id == "" {
			continue
		}
		d := sanitizeCost(raw)
		if d > 0 {
			entries = append(entries, spendDeltaEntry{id: id, delta: d})
		}
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].id < entries[j].id
	})
	return entries
}

// ApplySpendBatch inserts all spend logs and applies aggregated organization, team, and user
// spend deltas in a single SQL transaction (1 WAL commit on SQLite) with prepared statements.
func (s *Store) ApplySpendBatch(
	ctx context.Context,
	logs []*SpendLog,
	orgDeltas, teamDeltas, userDeltas map[string]float64,
) error {
	ctx = normalizeContext(ctx)

	type preparedSpendLog struct {
		log      *SpendLog
		metaJSON string
	}
	prepared := make([]preparedSpendLog, 0, len(logs))
	now := time.Now().UTC()
	for _, entry := range logs {
		if entry == nil {
			continue
		}
		if entry.ID == "" {
			id, err := generateID("spnd")
			if err != nil {
				return err
			}
			entry.ID = id
		}
		if entry.Timestamp.IsZero() {
			entry.Timestamp = now
		} else {
			entry.Timestamp = entry.Timestamp.UTC()
		}
		entry.CostUSD = sanitizeCost(entry.CostUSD)

		metaJSON, err := marshalStringMap(entry.Metadata)
		if err != nil {
			return fmt.Errorf("store: marshal spend log metadata: %w", err)
		}
		prepared = append(prepared, preparedSpendLog{log: entry, metaJSON: metaJSON})
	}

	orgs := sortedPositiveDeltas(orgDeltas)
	teams := sortedPositiveDeltas(teamDeltas)
	users := sortedPositiveDeltas(userDeltas)

	if len(prepared) == 0 && len(orgs) == 0 && len(teams) == 0 && len(users) == 0 {
		return nil
	}

	unlock := s.lockWrite()
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin spend batch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if len(prepared) > 0 {
		stmt, err := tx.PrepareContext(ctx, s.rebind(insertSpendLogSQL))
		if err != nil {
			return fmt.Errorf("store: prepare spend log batch insert: %w", err)
		}
		for _, item := range prepared {
			l := item.log
			if _, execErr := stmt.ExecContext(ctx,
				l.ID,
				l.RequestID,
				s.formatTime(l.Timestamp),
				l.OrgID,
				l.TeamID,
				l.UserID,
				l.KeyID,
				l.KeyName,
				l.Provider,
				l.Region,
				l.Model,
				l.RequestedModel,
				l.Endpoint,
				l.StatusCode,
				l.LatencyMs,
				l.TTFTMs,
				l.PromptTokens,
				l.CompletionTokens,
				l.TotalTokens,
				l.CachedTokens,
				l.CostUSD,
				l.CacheHit,
				l.Stream,
				l.ErrorMsg,
				item.metaJSON,
			); execErr != nil {
				_ = stmt.Close()
				if isUniqueConstraintErr(execErr) {
					return fmt.Errorf("%w: %w", ErrAlreadyExists, execErr)
				}
				return fmt.Errorf("store: insert spend log batch entry: %w", execErr)
			}
		}
		if closeErr := stmt.Close(); closeErr != nil {
			return fmt.Errorf("store: close spend log batch stmt: %w", closeErr)
		}
	}

	nowParam := s.formatTime(time.Now().UTC())
	applyDeltas := func(name, updateSQL string, entries []spendDeltaEntry) error {
		if len(entries) == 0 {
			return nil
		}
		stmt, err := tx.PrepareContext(ctx, s.rebind(updateSQL))
		if err != nil {
			return fmt.Errorf("store: prepare %s spend batch update: %w", name, err)
		}
		for _, e := range entries {
			if _, execErr := stmt.ExecContext(ctx, e.delta, nowParam, e.id); execErr != nil {
				_ = stmt.Close()
				return fmt.Errorf("store: update %s spend %q: %w", name, e.id, execErr)
			}
		}
		if closeErr := stmt.Close(); closeErr != nil {
			return fmt.Errorf("store: close %s spend batch stmt: %w", name, closeErr)
		}
		return nil
	}

	if err := applyDeltas("organizations", "UPDATE organizations SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?", orgs); err != nil {
		return err
	}
	if err := applyDeltas("teams", "UPDATE teams SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?", teams); err != nil {
		return err
	}
	if err := applyDeltas("users", "UPDATE users SET spent_usd = spent_usd + ?, updated_at = ? WHERE id = ?", users); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit spend batch tx: %w", err)
	}
	return nil
}

func (s *Store) buildSpendWhere(
	start, end *time.Time,
	orgID, teamID, userID, keyID, provider, model string,
	statusCode *int,
	cacheHit *bool,
) (string, []any) {
	var (
		clauses []string
		args    []any
	)
	if start != nil && !start.IsZero() {
		clauses = append(clauses, "timestamp >= ?")
		args = append(args, s.formatTime(*start))
	}
	if end != nil && !end.IsZero() {
		clauses = append(clauses, "timestamp <= ?")
		args = append(args, s.formatTime(*end))
	}
	if orgID != "" {
		clauses = append(clauses, "org_id = ?")
		args = append(args, orgID)
	}
	if teamID != "" {
		clauses = append(clauses, "team_id = ?")
		args = append(args, teamID)
	}
	if userID != "" {
		clauses = append(clauses, "user_id = ?")
		args = append(args, userID)
	}
	if keyID != "" {
		clauses = append(clauses, "key_id = ?")
		args = append(args, keyID)
	}
	if provider != "" {
		clauses = append(clauses, "provider = ?")
		args = append(args, provider)
	}
	if model != "" {
		clauses = append(clauses, "model = ?")
		args = append(args, model)
	}
	if statusCode != nil {
		clauses = append(clauses, "status_code = ?")
		args = append(args, *statusCode)
	}
	if cacheHit != nil {
		clauses = append(clauses, "cache_hit = ?")
		args = append(args, *cacheHit)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// QuerySpendLogs returns filtered, paginated spend logs ordered newest-first along with total count.
func (s *Store) QuerySpendLogs(ctx context.Context, filter SpendFilter) ([]*SpendLog, int64, error) {
	ctx = normalizeContext(ctx)

	whereSQL, args := s.buildSpendWhere(
		filter.StartTime, filter.EndTime,
		filter.OrgID, filter.TeamID, filter.UserID, filter.KeyID,
		filter.Provider, filter.Model,
		filter.StatusCode, filter.CacheHit,
	)

	var countBuilder strings.Builder
	countBuilder.WriteString("SELECT COUNT(*) FROM spend_logs")
	countBuilder.WriteString(whereSQL)
	var total int64
	if err := s.reader().QueryRowContext(ctx, s.rebind(countBuilder.String()), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count spend logs: %w", err)
	}

	var b strings.Builder
	b.WriteString(`SELECT id, request_id, timestamp, org_id, team_id, user_id, key_id, key_name,
		provider, region, model, requested_model, endpoint, status_code,
		latency_ms, ttft_ms, prompt_tokens, completion_tokens, total_tokens,
		cached_tokens, cost_usd, cache_hit, stream, error_msg, metadata
		FROM spend_logs`)
	b.WriteString(whereSQL)
	b.WriteString(" ORDER BY timestamp DESC, id DESC")

	listArgs := append([]any(nil), args...)
	listArgs = appendPagination(&b, listArgs, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(b.String()), listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query spend logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*SpendLog
	for rows.Next() {
		var (
			entry   SpendLog
			ts      dbTime
			metaRaw string
		)
		if scanErr := rows.Scan(
			&entry.ID,
			&entry.RequestID,
			&ts,
			&entry.OrgID,
			&entry.TeamID,
			&entry.UserID,
			&entry.KeyID,
			&entry.KeyName,
			&entry.Provider,
			&entry.Region,
			&entry.Model,
			&entry.RequestedModel,
			&entry.Endpoint,
			&entry.StatusCode,
			&entry.LatencyMs,
			&entry.TTFTMs,
			&entry.PromptTokens,
			&entry.CompletionTokens,
			&entry.TotalTokens,
			&entry.CachedTokens,
			&entry.CostUSD,
			&entry.CacheHit,
			&entry.Stream,
			&entry.ErrorMsg,
			&metaRaw,
		); scanErr != nil {
			return nil, 0, fmt.Errorf("store: scan spend log: %w", scanErr)
		}
		entry.Timestamp = ts.Time()
		var err error
		if entry.Metadata, err = unmarshalStringMap(metaRaw); err != nil {
			return nil, 0, fmt.Errorf("store: decode spend log metadata: %w", err)
		}
		items = append(items, &entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate spend logs: %w", err)
	}
	return items, total, nil
}

// AggregateSpend computes summary spend/token/latency totals and optional grouped rollups
// ("day", "model", "provider", "team", "org", "key", "user") for dashboards and reporting.
func (s *Store) AggregateSpend(ctx context.Context, filter SpendAggregateFilter) (*SpendAggregateResult, error) {
	ctx = normalizeContext(ctx)

	whereSQL, args := s.buildSpendWhere(
		filter.StartTime, filter.EndTime,
		filter.OrgID, filter.TeamID, filter.UserID, filter.KeyID,
		filter.Provider, filter.Model,
		nil, nil,
	)

	cacheHitExpr := "SUM(CASE WHEN cache_hit = TRUE THEN 1 ELSE 0 END)"
	if s.dialect == DialectSQLite {
		cacheHitExpr = "SUM(CASE WHEN cache_hit != 0 THEN 1 ELSE 0 END)"
	}
	errExpr := "SUM(CASE WHEN status_code >= 400 OR error_msg <> '' THEN 1 ELSE 0 END)"

	result := &SpendAggregateResult{
		GroupBy: strings.ToLower(strings.TrimSpace(filter.GroupBy)),
	}

	var summaryBuilder strings.Builder
	summaryBuilder.WriteString("SELECT COUNT(*), COALESCE(")
	summaryBuilder.WriteString(errExpr)
	summaryBuilder.WriteString(", 0), COALESCE(")
	summaryBuilder.WriteString(cacheHitExpr)
	summaryBuilder.WriteString(", 0), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0), ")
	summaryBuilder.WriteString("COALESCE(SUM(total_tokens), 0), COALESCE(SUM(cached_tokens), 0), ")
	summaryBuilder.WriteString("COALESCE(SUM(cost_usd), 0), COALESCE(AVG(latency_ms), 0) FROM spend_logs")
	summaryBuilder.WriteString(whereSQL)

	if err := s.reader().QueryRowContext(ctx, s.rebind(summaryBuilder.String()), args...).Scan(
		&result.TotalRequests,
		&result.ErrorCount,
		&result.CacheHits,
		&result.PromptTokens,
		&result.CompletionTokens,
		&result.TotalTokens,
		&result.CachedTokens,
		&result.TotalCostUSD,
		&result.AvgLatencyMs,
	); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("store: aggregate spend summary: %w", err)
	}

	if result.GroupBy == "" {
		return result, nil
	}

	var groupExpr string
	orderClause := " ORDER BY total_cost DESC, req_count DESC, grp_key ASC"
	switch result.GroupBy {
	case "day", "daily":
		result.GroupBy = "day"
		if s.dialect == DialectPostgres {
			groupExpr = "to_char(timestamp AT TIME ZONE 'UTC', 'YYYY-MM-DD')"
		} else {
			groupExpr = "substr(timestamp, 1, 10)"
		}
		orderClause = " ORDER BY grp_key ASC"
	case "model":
		groupExpr = "model"
	case "provider":
		groupExpr = "provider"
	case "team":
		groupExpr = "team_id"
	case "org":
		groupExpr = "org_id"
	case "key":
		groupExpr = "key_id"
	case "user":
		groupExpr = "user_id"
	default:
		return nil, fmt.Errorf("store: unsupported spend group_by %q", filter.GroupBy)
	}

	var grpBuilder strings.Builder
	grpBuilder.WriteString("SELECT COALESCE(")
	grpBuilder.WriteString(groupExpr)
	grpBuilder.WriteString(", '') AS grp_key, COUNT(*) AS req_count, COALESCE(")
	grpBuilder.WriteString(errExpr)
	grpBuilder.WriteString(", 0), COALESCE(")
	grpBuilder.WriteString(cacheHitExpr)
	grpBuilder.WriteString(", 0), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(completion_tokens), 0), ")
	grpBuilder.WriteString("COALESCE(SUM(total_tokens), 0), COALESCE(SUM(cached_tokens), 0), ")
	grpBuilder.WriteString("COALESCE(SUM(cost_usd), 0) AS total_cost, COALESCE(AVG(latency_ms), 0) FROM spend_logs")
	grpBuilder.WriteString(whereSQL)
	grpBuilder.WriteString(" GROUP BY grp_key")
	grpBuilder.WriteString(orderClause)

	grpArgs := append([]any(nil), args...)
	if filter.Limit > 0 {
		grpBuilder.WriteString(" LIMIT ?")
		grpArgs = append(grpArgs, filter.Limit)
	}

	rows, err := s.reader().QueryContext(ctx, s.rebind(grpBuilder.String()), grpArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: aggregate spend buckets: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var bkt SpendBucket
		if scanErr := rows.Scan(
			&bkt.GroupKey,
			&bkt.RequestCount,
			&bkt.ErrorCount,
			&bkt.CacheHits,
			&bkt.PromptTokens,
			&bkt.CompletionTokens,
			&bkt.TotalTokens,
			&bkt.CachedTokens,
			&bkt.CostUSD,
			&bkt.AvgLatencyMs,
		); scanErr != nil {
			return nil, fmt.Errorf("store: scan spend bucket: %w", scanErr)
		}
		result.Buckets = append(result.Buckets, bkt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate spend buckets: %w", err)
	}

	return result, nil
}
