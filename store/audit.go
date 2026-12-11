package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// AuditGenesisHash is the prev_hash used for the very first entry in the tamper-evident audit chain.
const AuditGenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

const postgresAuditAdvisoryLockKey int64 = 728391042

// ComputeAuditEntryHash deterministically computes the SHA-256 entry_hash for an audit log row
// from prev_hash and all canonical fields.
func ComputeAuditEntryHash(entry *AuditLog) string {
	h := sha256.New()
	writeField := func(val string) {
		_, _ = h.Write([]byte(val))
		_, _ = h.Write([]byte{0})
	}
	ts := entry.Timestamp.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
	writeField(entry.PrevHash)
	writeField(strconv.FormatInt(entry.Seq, 10))
	writeField(entry.ID)
	writeField(ts)
	writeField(entry.EventType)
	writeField(entry.Category)
	writeField(entry.Severity)
	writeField(entry.ActorID)
	writeField(entry.ActorEmail)
	writeField(entry.ActorRole)
	writeField(entry.Action)
	writeField(entry.ResourceType)
	writeField(entry.ResourceID)
	writeField(entry.OrgID)
	writeField(entry.TeamID)
	writeField(entry.IPAddress)
	writeField(entry.UserAgent)
	writeField(entry.RequestID)
	writeField(entry.Result)
	writeField(entry.BeforeJSON)
	writeField(entry.AfterJSON)
	writeField(entry.DetailsJSON)
	return hex.EncodeToString(h.Sum(nil))
}

// InsertAuditLog appends an entry to audit_logs and chains its SHA-256 entry_hash to the
// immediately preceding entry atomically.
func (s *Store) InsertAuditLog(ctx context.Context, entry *AuditLog) error {
	if entry == nil {
		return errors.New("store: audit log entry must not be nil")
	}
	ctx = normalizeContext(ctx)

	if entry.ID == "" {
		id, err := generateID("aud")
		if err != nil {
			return err
		}
		entry.ID = id
	}
	if entry.Timestamp.IsZero() {
		entry.Timestamp = time.Now().UTC().Truncate(time.Microsecond)
	} else {
		entry.Timestamp = entry.Timestamp.UTC().Truncate(time.Microsecond)
	}
	if entry.Severity == "" {
		entry.Severity = "info"
	}

	s.auditMu.Lock()
	defer s.auditMu.Unlock()

	unlock := s.lockWrite()
	defer unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin audit insert tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if s.dialect == DialectPostgres {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1)", postgresAuditAdvisoryLockKey); err != nil {
			return fmt.Errorf("store: acquire audit advisory lock: %w", err)
		}
	}

	var (
		lastSeq  int64
		lastHash string
	)
	err = tx.QueryRowContext(ctx, "SELECT seq, entry_hash FROM audit_logs ORDER BY seq DESC LIMIT 1").Scan(&lastSeq, &lastHash)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("store: fetch latest audit hash: %w", err)
		}
		lastSeq = 0
		lastHash = AuditGenesisHash
	}

	entry.Seq = lastSeq + 1
	entry.PrevHash = lastHash
	entry.EntryHash = ComputeAuditEntryHash(entry)

	insertSQL := s.rebind(`INSERT INTO audit_logs (
		id, seq, timestamp, event_type, category, severity,
		actor_id, actor_email, actor_role, action, resource_type, resource_id,
		org_id, team_id, ip_address, user_agent, request_id, result,
		before_json, after_json, details_json, prev_hash, entry_hash
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)

	if _, err := tx.ExecContext(ctx, insertSQL,
		entry.ID,
		entry.Seq,
		s.formatTime(entry.Timestamp),
		entry.EventType,
		entry.Category,
		entry.Severity,
		entry.ActorID,
		entry.ActorEmail,
		entry.ActorRole,
		entry.Action,
		entry.ResourceType,
		entry.ResourceID,
		entry.OrgID,
		entry.TeamID,
		entry.IPAddress,
		entry.UserAgent,
		entry.RequestID,
		entry.Result,
		entry.BeforeJSON,
		entry.AfterJSON,
		entry.DetailsJSON,
		entry.PrevHash,
		entry.EntryHash,
	); err != nil {
		if isUniqueConstraintErr(err) {
			return fmt.Errorf("%w: %w", ErrAlreadyExists, err)
		}
		return fmt.Errorf("store: insert audit log: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit audit insert tx: %w", err)
	}
	return nil
}

// QueryAuditLogs returns filtered, paginated audit logs ordered newest-first along with total count.
func (s *Store) QueryAuditLogs(ctx context.Context, filter AuditFilter) ([]*AuditLog, int64, error) {
	ctx = normalizeContext(ctx)

	var (
		clauses []string
		args    []any
	)
	if filter.StartTime != nil && !filter.StartTime.IsZero() {
		clauses = append(clauses, "timestamp >= ?")
		args = append(args, s.formatTime(*filter.StartTime))
	}
	if filter.EndTime != nil && !filter.EndTime.IsZero() {
		clauses = append(clauses, "timestamp <= ?")
		args = append(args, s.formatTime(*filter.EndTime))
	}
	if filter.EventType != "" {
		clauses = append(clauses, "event_type = ?")
		args = append(args, filter.EventType)
	}
	if filter.Category != "" {
		clauses = append(clauses, "category = ?")
		args = append(args, filter.Category)
	}
	if filter.Severity != "" {
		clauses = append(clauses, "severity = ?")
		args = append(args, filter.Severity)
	}
	if filter.ActorID != "" {
		clauses = append(clauses, "actor_id = ?")
		args = append(args, filter.ActorID)
	}
	if filter.ActorEmail != "" {
		clauses = append(clauses, "actor_email = ?")
		args = append(args, filter.ActorEmail)
	}
	if filter.Action != "" {
		clauses = append(clauses, "action = ?")
		args = append(args, filter.Action)
	}
	if filter.ResourceType != "" {
		clauses = append(clauses, "resource_type = ?")
		args = append(args, filter.ResourceType)
	}
	if filter.ResourceID != "" {
		clauses = append(clauses, "resource_id = ?")
		args = append(args, filter.ResourceID)
	}
	if filter.OrgID != "" {
		clauses = append(clauses, "org_id = ?")
		args = append(args, filter.OrgID)
	}
	if filter.TeamID != "" {
		clauses = append(clauses, "team_id = ?")
		args = append(args, filter.TeamID)
	}
	if filter.RequestID != "" {
		clauses = append(clauses, "request_id = ?")
		args = append(args, filter.RequestID)
	}
	if filter.Result != "" {
		clauses = append(clauses, "result = ?")
		args = append(args, filter.Result)
	}

	whereSQL := ""
	if len(clauses) > 0 {
		whereSQL = " WHERE " + strings.Join(clauses, " AND ")
	}

	var countBuilder strings.Builder
	countBuilder.WriteString("SELECT COUNT(*) FROM audit_logs")
	countBuilder.WriteString(whereSQL)
	var total int64
	if err := s.reader().QueryRowContext(ctx, s.rebind(countBuilder.String()), args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("store: count audit logs: %w", err)
	}

	var b strings.Builder
	b.WriteString(`SELECT id, seq, timestamp, event_type, category, severity,
		actor_id, actor_email, actor_role, action, resource_type, resource_id,
		org_id, team_id, ip_address, user_agent, request_id, result,
		before_json, after_json, details_json, prev_hash, entry_hash
		FROM audit_logs`)
	b.WriteString(whereSQL)
	b.WriteString(" ORDER BY seq DESC")

	listArgs := append([]any(nil), args...)
	listArgs = appendPagination(&b, listArgs, filter.Limit, filter.Offset)

	rows, err := s.reader().QueryContext(ctx, s.rebind(b.String()), listArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query audit logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var items []*AuditLog
	for rows.Next() {
		entry, scanErr := scanAuditLog(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("store: iterate audit logs: %w", err)
	}
	return items, total, nil
}

func scanAuditLog(row rowScanner) (*AuditLog, error) {
	var (
		entry AuditLog
		ts    dbTime
	)
	err := row.Scan(
		&entry.ID,
		&entry.Seq,
		&ts,
		&entry.EventType,
		&entry.Category,
		&entry.Severity,
		&entry.ActorID,
		&entry.ActorEmail,
		&entry.ActorRole,
		&entry.Action,
		&entry.ResourceType,
		&entry.ResourceID,
		&entry.OrgID,
		&entry.TeamID,
		&entry.IPAddress,
		&entry.UserAgent,
		&entry.RequestID,
		&entry.Result,
		&entry.BeforeJSON,
		&entry.AfterJSON,
		&entry.DetailsJSON,
		&entry.PrevHash,
		&entry.EntryHash,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan audit log: %w", err)
	}
	entry.Timestamp = ts.Time()
	return &entry, nil
}

// VerifyAuditChain walks every entry in audit_logs in sequence order and verifies
// sequence continuity, prev_hash linkage, and SHA-256 entry_hash integrity.
func (s *Store) VerifyAuditChain(ctx context.Context) (*AuditChainVerification, error) {
	ctx = normalizeContext(ctx)

	rows, err := s.reader().QueryContext(ctx, `SELECT id, seq, timestamp, event_type, category, severity,
		actor_id, actor_email, actor_role, action, resource_type, resource_id,
		org_id, team_id, ip_address, user_agent, request_id, result,
		before_json, after_json, details_json, prev_hash, entry_hash
		FROM audit_logs ORDER BY seq ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: query audit chain: %w", err)
	}
	defer func() { _ = rows.Close() }()

	expectedPrev := AuditGenesisHash
	var expectedSeq int64 = 1
	var checked int64
	lastHash := AuditGenesisHash

	for rows.Next() {
		entry, scanErr := scanAuditLog(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		checked++

		if entry.Seq != expectedSeq {
			return &AuditChainVerification{
				Valid:          false,
				EntriesChecked: checked,
				FirstBrokenID:  entry.ID,
				FirstBrokenSeq: entry.Seq,
				LastHash:       lastHash,
				Reason:         fmt.Sprintf("sequence gap: expected seq %d, got %d", expectedSeq, entry.Seq),
			}, nil
		}
		if entry.PrevHash != expectedPrev {
			return &AuditChainVerification{
				Valid:          false,
				EntriesChecked: checked,
				FirstBrokenID:  entry.ID,
				FirstBrokenSeq: entry.Seq,
				LastHash:       lastHash,
				Reason:         "prev_hash mismatch with preceding audit entry",
			}, nil
		}
		recomputed := ComputeAuditEntryHash(entry)
		if entry.EntryHash != recomputed {
			return &AuditChainVerification{
				Valid:          false,
				EntriesChecked: checked,
				FirstBrokenID:  entry.ID,
				FirstBrokenSeq: entry.Seq,
				LastHash:       lastHash,
				Reason:         "entry_hash mismatch: audit record content was modified",
			}, nil
		}

		expectedPrev = entry.EntryHash
		lastHash = entry.EntryHash
		expectedSeq++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: iterate audit chain: %w", err)
	}

	return &AuditChainVerification{
		Valid:          true,
		EntriesChecked: checked,
		LastHash:       lastHash,
	}, nil
}
