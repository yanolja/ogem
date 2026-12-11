package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// Dialect identifies the backing SQL database engine.
type Dialect string

const (
	DialectSQLite           Dialect = "sqlite"
	DialectPostgres         Dialect = "postgres"
	encryptedFieldPrefix            = "enc:v1:"
	kmsEncryptedFieldPrefix         = "kms:v1:"
)

// FieldCipher encrypts and decrypts sensitive fields persisted at rest.
// *security.FieldEncryptor and *security.KMSEnvelopeCipher implement this interface directly.
type FieldCipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(ciphertext string) (string, error)
}

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("store: record not found")
	// ErrAlreadyExists is returned when inserting a record violates a uniqueness constraint.
	ErrAlreadyExists = errors.New("store: record already exists")
)

// Config configures the SQL persistence store.
type Config struct {
	Driver       string `yaml:"driver" json:"driver"`                 // "sqlite" (default) or "postgres"
	DSN          string `yaml:"dsn" json:"dsn"`                       // SQLite path / ":memory:" or Postgres URL
	MaxOpenConns int    `yaml:"max_open_conns" json:"max_open_conns"` // Connection pool limit
	MaxIdleConns int    `yaml:"max_idle_conns" json:"max_idle_conns"` // Idle connection pool limit
}

// Store provides dialect-aware SQL persistence for OGEM control-plane and analytics records.
type Store struct {
	db       *sql.DB
	readDB   *sql.DB
	dialect  Dialect
	writeMu  sync.Mutex
	auditMu  sync.Mutex
	cipherMu sync.RWMutex
	cipher   FieldCipher
}

// Open initializes a SQLite or PostgreSQL database connection, applies pragmas/settings,
// and runs idempotent schema migrations.
func Open(cfg Config) (*Store, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	dsn := strings.TrimSpace(cfg.DSN)

	if driver == "" {
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			driver = string(DialectPostgres)
		} else {
			driver = string(DialectSQLite)
		}
	}

	var (
		dialect    Dialect
		db         *sql.DB
		isMemoryDB bool
		readDSN    string
	)

	switch driver {
	case "sqlite", "sqlite3":
		dialect = DialectSQLite
		if dsn == "" {
			dsn = ":memory:"
		}
		openDSN, isMem, err := prepareSQLiteDSN(dsn)
		if err != nil {
			return nil, fmt.Errorf("store: prepare sqlite dsn: %w", err)
		}
		isMemoryDB = isMem
		if !isMemoryDB {
			readDSN = prepareSQLiteReadDSN(dsn)
		}
		db, err = sql.Open("sqlite", openDSN)
		if err != nil {
			return nil, fmt.Errorf("store: open sqlite database: %w", err)
		}
	case "postgres", "postgresql", "pgx":
		dialect = DialectPostgres
		if dsn == "" {
			return nil, errors.New("store: postgres driver requires a non-empty DSN")
		}
		var err error
		db, err = openPostgresDB(dsn)
		if err != nil {
			return nil, fmt.Errorf("store: open postgres database: %w", err)
		}
	default:
		return nil, fmt.Errorf("store: unsupported driver %q (expected sqlite or postgres)", cfg.Driver)
	}

	// Configure connection pooling safely.
	switch dialect {
	case DialectSQLite:
		// Pin writer pool to 1 connection for SQLite (both :memory: and file-backed WAL)
		// to eliminate SQLITE_BUSY writer contention. File-backed SQLite opens a separate
		// concurrent read-only pool (readDB) after WAL mode and migrations complete.
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	case DialectPostgres:
		maxOpen := cfg.MaxOpenConns
		if maxOpen <= 0 {
			maxOpen = 25
		}
		maxIdle := cfg.MaxIdleConns
		if maxIdle <= 0 || maxIdle > maxOpen {
			maxIdle = min(5, maxOpen)
		}
		db.SetMaxOpenConns(maxOpen)
		db.SetMaxIdleConns(maxIdle)
		db.SetConnMaxLifetime(30 * time.Minute)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: ping %s database: %w", dialect, err)
	}

	if dialect == DialectSQLite {
		if err := applySQLitePragmas(ctx, db, isMemoryDB); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store: apply sqlite pragmas: %w", err)
		}
	}

	s := &Store{
		db:      db,
		readDB:  db,
		dialect: dialect,
	}

	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: run migrations: %w", err)
	}

	// For file-backed WAL SQLite, open a dedicated concurrent read-only pool
	// after the DB file, WAL mode, and schema migrations are initialized.
	if dialect == DialectSQLite && !isMemoryDB && readDSN != "" {
		readDB, err := sql.Open("sqlite", readDSN)
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store: open sqlite read pool: %w", err)
		}
		readMaxOpen := max(4, runtime.NumCPU())
		if cfg.MaxOpenConns > readMaxOpen {
			readMaxOpen = cfg.MaxOpenConns
		}
		readDB.SetMaxOpenConns(readMaxOpen)
		readDB.SetMaxIdleConns(readMaxOpen)
		if err := readDB.PingContext(ctx); err != nil {
			_ = readDB.Close()
			_ = db.Close()
			return nil, fmt.Errorf("store: ping sqlite read pool: %w", err)
		}
		s.readDB = readDB
	}

	return s, nil
}

func prepareSQLiteDSN(rawDSN string) (openDSN string, isMemory bool, err error) {
	if rawDSN == ":memory:" {
		return ":memory:", true, nil
	}

	if strings.HasPrefix(rawDSN, "file:") {
		if strings.Contains(rawDSN, ":memory:") || strings.Contains(rawDSN, "mode=memory") {
			return rawDSN, true, nil
		}
		// Extract path component from file URI to ensure parent directory exists.
		withoutScheme := strings.TrimPrefix(rawDSN, "file:")
		pathPart := withoutScheme
		if idx := strings.IndexByte(pathPart, '?'); idx >= 0 {
			pathPart = pathPart[:idx]
		}
		if pathPart != "" && pathPart != ":memory:" {
			cleanPath := filepath.Clean(pathPart)
			if dir := filepath.Dir(cleanPath); dir != "" && dir != "." {
				if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
					return "", false, fmt.Errorf("create directory %q: %w", dir, mkErr)
				}
			}
		}
		return appendSQLitePragmasToURI(rawDSN), false, nil
	}

	// Plain filesystem path.
	cleanPath := filepath.Clean(rawDSN)
	if dir := filepath.Dir(cleanPath); dir != "" && dir != "." {
		if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
			return "", false, fmt.Errorf("create directory %q: %w", dir, mkErr)
		}
	}

	uri := (&url.URL{
		Scheme: "file",
		Opaque: cleanPath,
	}).String()
	return appendSQLitePragmasToURI(uri), false, nil
}

func appendSQLitePragmasToURI(uri string) string {
	pragmas := []string{
		"_pragma=journal_mode(WAL)",
		"_pragma=busy_timeout(5000)",
		"_pragma=foreign_keys(ON)",
		"_pragma=synchronous(NORMAL)",
	}
	sep := "?"
	if strings.Contains(uri, "?") {
		sep = "&"
	}
	var b strings.Builder
	b.WriteString(uri)
	for _, p := range pragmas {
		if !strings.Contains(uri, p) {
			b.WriteString(sep)
			b.WriteString(p)
			sep = "&"
		}
	}
	return b.String()
}

func prepareSQLiteReadDSN(rawDSN string) string {
	var baseURI string
	if strings.HasPrefix(rawDSN, "file:") {
		baseURI = rawDSN
	} else {
		cleanPath := filepath.Clean(rawDSN)
		baseURI = (&url.URL{
			Scheme: "file",
			Opaque: cleanPath,
		}).String()
	}

	pathPart := baseURI
	rawQuery := ""
	if idx := strings.IndexByte(baseURI, '?'); idx >= 0 {
		pathPart = baseURI[:idx]
		rawQuery = baseURI[idx+1:]
	}

	var kept []string
	if rawQuery != "" {
		for _, part := range strings.Split(rawQuery, "&") {
			if part == "" {
				continue
			}
			lower := strings.ToLower(part)
			if strings.HasPrefix(lower, "mode=") || strings.Contains(lower, "journal_mode") {
				continue
			}
			kept = append(kept, part)
		}
	}

	required := []string{
		"mode=ro",
		"_pragma=busy_timeout(5000)",
		"_pragma=query_only(ON)",
		"_pragma=foreign_keys(ON)",
	}
	existing := strings.Join(kept, "&")
	for _, req := range required {
		if !strings.Contains(existing, req) {
			kept = append(kept, req)
		}
	}
	return pathPart + "?" + strings.Join(kept, "&")
}

func applySQLitePragmas(ctx context.Context, db *sql.DB, isMemory bool) error {
	pragmas := []string{
		"PRAGMA busy_timeout=5000",
		"PRAGMA foreign_keys=ON",
		"PRAGMA synchronous=NORMAL",
	}
	if !isMemory {
		pragmas = append([]string{"PRAGMA journal_mode=WAL"}, pragmas...)
	}
	for _, stmt := range pragmas {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// Close closes the underlying database connection pool(s).
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var errs []error
	if s.readDB != nil && s.readDB != s.db {
		if err := s.readDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.db != nil {
		if err := s.db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Store) reader() *sql.DB {
	if s == nil {
		return nil
	}
	if s.readDB != nil {
		return s.readDB
	}
	return s.db
}

// ReadDB returns the underlying read-only *sql.DB handle (separate pool on file-backed SQLite,
// shared with DB() on in-memory SQLite and Postgres).
func (s *Store) ReadDB() *sql.DB {
	return s.reader()
}

// Ping verifies database connectivity.
func (s *Store) Ping(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("store: database not initialized")
	}
	return s.db.PingContext(normalizeContext(ctx))
}

// Dialect returns the active SQL dialect.
func (s *Store) Dialect() Dialect {
	if s == nil {
		return ""
	}
	return s.dialect
}

// DB returns the underlying *sql.DB handle.
func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// SetFieldCipher configures transparent at-rest field encryption for sensitive columns.
// Passing nil disables encryption for subsequent writes.
func (s *Store) SetFieldCipher(c FieldCipher) {
	if s == nil {
		return
	}
	s.cipherMu.Lock()
	s.cipher = c
	s.cipherMu.Unlock()
}

func (s *Store) fieldCipher() FieldCipher {
	if s == nil {
		return nil
	}
	s.cipherMu.RLock()
	c := s.cipher
	s.cipherMu.RUnlock()
	return c
}

func isEncryptedValue(val string) bool {
	return strings.HasPrefix(val, encryptedFieldPrefix) || strings.HasPrefix(val, kmsEncryptedFieldPrefix)
}

func isQuotedEncryptedValue(val string) bool {
	return strings.HasPrefix(val, `"`+encryptedFieldPrefix) || strings.HasPrefix(val, `"`+kmsEncryptedFieldPrefix)
}

func (s *Store) encryptField(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	c := s.fieldCipher()
	if c == nil {
		return plaintext, nil
	}
	if isEncryptedValue(plaintext) {
		return plaintext, nil
	}
	return c.Encrypt(plaintext)
}

func (s *Store) decryptField(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !isEncryptedValue(stored) {
		// Gracefully return legacy plaintext rows written before encryption was enabled.
		return stored, nil
	}
	c := s.fieldCipher()
	if c == nil {
		return "", errors.New("store: encrypted field encountered but no field cipher is configured")
	}
	return c.Decrypt(stored)
}

func (s *Store) encryptJSONField(plaintext string) (string, error) {
	enc, err := s.encryptField(plaintext)
	if err != nil {
		return "", err
	}
	if s.dialect == DialectPostgres && isEncryptedValue(enc) {
		// Postgres JSONB columns require valid JSON syntax; store ciphertext as a JSON string literal.
		wrapped, marshalErr := json.Marshal(enc)
		if marshalErr != nil {
			return "", marshalErr
		}
		return string(wrapped), nil
	}
	return enc, nil
}

func (s *Store) decryptJSONField(stored string) (string, error) {
	trimmed := strings.TrimSpace(stored)
	if isQuotedEncryptedValue(trimmed) {
		var unwrapped string
		if err := json.Unmarshal([]byte(trimmed), &unwrapped); err == nil {
			stored = unwrapped
		}
	}
	return s.decryptField(stored)
}

// Rebind converts '?' placeholders into '$1, $2, ...' for PostgreSQL while
// preserving question marks inside single-quoted string literals.
func Rebind(dialect Dialect, query string) string {
	if dialect != DialectPostgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	argIdx := 1
	inSingleQuote := false

	for i := 0; i < len(query); i++ {
		ch := query[i]
		if ch == '\'' {
			b.WriteByte(ch)
			if inSingleQuote && i+1 < len(query) && query[i+1] == '\'' {
				// Escaped single quote inside string literal.
				b.WriteByte('\'')
				i++
				continue
			}
			inSingleQuote = !inSingleQuote
			continue
		}
		if ch == '?' && !inSingleQuote {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(argIdx))
			argIdx++
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func (s *Store) rebind(query string) string {
	return Rebind(s.dialect, query)
}

func (s *Store) lockWrite() func() {
	if s.dialect != DialectSQLite {
		return func() {}
	}
	s.writeMu.Lock()
	return s.writeMu.Unlock
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func generateID(prefix string) (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("store: generate id: %w", err)
	}
	return prefix + "_" + hex.EncodeToString(buf), nil
}

// formatTime returns a dialect-appropriate timestamp argument.
func (s *Store) formatTime(t time.Time) any {
	u := t.UTC()
	if s.dialect == DialectPostgres {
		return u
	}
	return u.Format(time.RFC3339Nano)
}

// formatOptionalTime returns a dialect-appropriate nullable timestamp argument.
func (s *Store) formatOptionalTime(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return s.formatTime(*t)
}

func nullableString(val string) any {
	if strings.TrimSpace(val) == "" {
		return nil
	}
	return val
}

func nullableInt64(val *int64) any {
	if val == nil {
		return nil
	}
	return *val
}

func nullableFloat64(val *float64) any {
	if val == nil {
		return nil
	}
	return *val
}

// dbTime scans timestamps from either native time.Time (pgx/sqlite) or RFC3339/SQLite strings.
type dbTime struct {
	t     time.Time
	valid bool
}

func (dt *dbTime) Scan(src any) error {
	if src == nil {
		dt.t = time.Time{}
		dt.valid = false
		return nil
	}
	switch v := src.(type) {
	case time.Time:
		dt.t = v.UTC()
		dt.valid = true
		return nil
	case string:
		parsed, err := parseTimestampString(v)
		if err != nil {
			return err
		}
		dt.t = parsed
		dt.valid = true
		return nil
	case []byte:
		parsed, err := parseTimestampString(string(v))
		if err != nil {
			return err
		}
		dt.t = parsed
		dt.valid = true
		return nil
	default:
		return fmt.Errorf("store: cannot scan %T into timestamp", src)
	}
}

func (dt dbTime) Time() time.Time {
	return dt.t
}

func (dt dbTime) Ptr() *time.Time {
	if !dt.valid {
		return nil
	}
	cp := dt.t
	return &cp
}

func parseTimestampString(raw string) (time.Time, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, trimmed); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("store: invalid timestamp %q", raw)
}

func marshalStringSlice(items []string) (string, error) {
	if len(items) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalStringSlice(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "[]" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func marshalStringMap(m map[string]string) (string, error) {
	if len(m) == 0 {
		return "{}", nil
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func unmarshalStringMap(raw string) (map[string]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return nil, nil
	}
	var out map[string]string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out, nil
}

func isUniqueConstraintErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") ||
		strings.Contains(msg, "duplicate key") ||
		strings.Contains(msg, "sqlstate 23505")
}

// NextBudgetReset computes the next budget window reset timestamp strictly after `from`
// for calendar keywords ("hourly", "daily", "weekly", "monthly"), shorthand day counts ("1d", "7d", "30d"),
// or standard Go duration strings ("24h", "1h30m", etc.).
func NextBudgetReset(from time.Time, duration string) (time.Time, bool) {
	d := strings.ToLower(strings.TrimSpace(duration))
	if d == "" {
		return time.Time{}, false
	}
	u := from.UTC()
	switch d {
	case "hourly":
		return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), 0, 0, 0, time.UTC).Add(time.Hour), true
	case "daily":
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1), true
	case "weekly":
		daysUntilMonday := (8 - int(u.Weekday())) % 7
		if daysUntilMonday == 0 {
			daysUntilMonday = 7
		}
		return time.Date(u.Year(), u.Month(), u.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, daysUntilMonday), true
	case "monthly":
		return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0), true
	}
	if strings.HasSuffix(d, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(d, "d")); err == nil && days > 0 {
			return u.Add(time.Duration(days) * 24 * time.Hour), true
		}
	}
	if parsed, err := time.ParseDuration(d); err == nil && parsed > 0 {
		return u.Add(parsed), true
	}
	return time.Time{}, false
}

func advanceResetPast(currentReset, now time.Time, duration string) (time.Time, bool) {
	d := strings.ToLower(strings.TrimSpace(duration))
	if d == "" {
		return time.Time{}, false
	}
	// Calendar keywords advance relative to now directly.
	switch d {
	case "hourly", "daily", "weekly", "monthly":
		return NextBudgetReset(now, d)
	}
	// Fixed durations advance from currentReset so rolling schedule cadence is preserved.
	var step time.Duration
	if strings.HasSuffix(d, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(d, "d")); err == nil && days > 0 {
			step = time.Duration(days) * 24 * time.Hour
		}
	} else if parsed, err := time.ParseDuration(d); err == nil && parsed > 0 {
		step = parsed
	}
	if step <= 0 {
		return time.Time{}, false
	}
	next := currentReset.UTC()
	if next.IsZero() {
		next = now.UTC()
	}
	for !next.After(now.UTC()) {
		next = next.Add(step)
	}
	return next, true
}
