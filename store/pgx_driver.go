package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// openPostgresDB opens a *sql.DB backed by github.com/jackc/pgx/v5 using database/sql's
// native connection pool via driver.Connector (no init() driver registration required).
func openPostgresDB(dsn string) (*sql.DB, error) {
	connCfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres dsn: %w", err)
	}
	return sql.OpenDB(&pgxConnector{config: connCfg}), nil
}

type pgxConnector struct {
	config *pgx.ConnConfig
}

func (c *pgxConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := pgx.ConnectConfig(ctx, c.config.Copy())
	if err != nil {
		return nil, err
	}
	return &pgxConn{conn: conn}, nil
}

func (c *pgxConnector) Driver() driver.Driver {
	return pgxSQLDriver{}
}

type pgxSQLDriver struct{}

func (pgxSQLDriver) Open(name string) (driver.Conn, error) {
	connCfg, err := pgx.ParseConfig(name)
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(context.Background(), connCfg)
	if err != nil {
		return nil, err
	}
	return &pgxConn{conn: conn}, nil
}

type pgxConn struct {
	conn *pgx.Conn
	tx   pgx.Tx
}

var (
	_ driver.Conn              = (*pgxConn)(nil)
	_ driver.ConnBeginTx       = (*pgxConn)(nil)
	_ driver.ExecerContext     = (*pgxConn)(nil)
	_ driver.QueryerContext    = (*pgxConn)(nil)
	_ driver.Pinger            = (*pgxConn)(nil)
	_ driver.SessionResetter   = (*pgxConn)(nil)
	_ driver.Validator         = (*pgxConn)(nil)
	_ driver.NamedValueChecker = (*pgxConn)(nil)
)

func (c *pgxConn) Prepare(query string) (driver.Stmt, error) {
	return &pgxStmt{conn: c, query: query}, nil
}

func (c *pgxConn) Close() error {
	if c.conn == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.conn.Close(ctx)
}

func (c *pgxConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *pgxConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.conn.IsClosed() {
		return nil, driver.ErrBadConn
	}
	pgOpts := pgx.TxOptions{}
	if opts.ReadOnly {
		pgOpts.AccessMode = pgx.ReadOnly
	}
	switch sql.IsolationLevel(opts.Isolation) {
	case sql.LevelDefault:
		// default
	case sql.LevelReadUncommitted:
		pgOpts.IsoLevel = pgx.ReadUncommitted
	case sql.LevelReadCommitted:
		pgOpts.IsoLevel = pgx.ReadCommitted
	case sql.LevelRepeatableRead:
		pgOpts.IsoLevel = pgx.RepeatableRead
	case sql.LevelSerializable:
		pgOpts.IsoLevel = pgx.Serializable
	default:
		return nil, fmt.Errorf("store: unsupported postgres isolation level %d", opts.Isolation)
	}
	tx, err := c.conn.BeginTx(ctx, pgOpts)
	if err != nil {
		return nil, err
	}
	c.tx = tx
	return &pgxTx{conn: c, tx: tx}, nil
}

func (c *pgxConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.conn.IsClosed() {
		return nil, driver.ErrBadConn
	}
	rawArgs := namedValuesToAny(args)
	var (
		tag interface{ RowsAffected() int64 }
		err error
	)
	if c.tx != nil {
		tag, err = c.tx.Exec(ctx, query, rawArgs...)
	} else {
		tag, err = c.conn.Exec(ctx, query, rawArgs...)
	}
	if err != nil {
		return nil, err
	}
	return pgxResult{rowsAffected: tag.RowsAffected()}, nil
}

func (c *pgxConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.conn.IsClosed() {
		return nil, driver.ErrBadConn
	}
	rawArgs := namedValuesToAny(args)
	var (
		rows pgx.Rows
		err  error
	)
	if c.tx != nil {
		rows, err = c.tx.Query(ctx, query, rawArgs...)
	} else {
		rows, err = c.conn.Query(ctx, query, rawArgs...)
	}
	if err != nil {
		return nil, err
	}
	fds := rows.FieldDescriptions()
	cols := make([]string, len(fds))
	for i, fd := range fds {
		cols[i] = fd.Name
	}
	return &pgxRows{rows: rows, cols: cols}, nil
}

func (c *pgxConn) Ping(ctx context.Context) error {
	if c.conn.IsClosed() {
		return driver.ErrBadConn
	}
	return c.conn.Ping(ctx)
}

func (c *pgxConn) ResetSession(_ context.Context) error {
	if c.conn == nil || c.conn.IsClosed() {
		return driver.ErrBadConn
	}
	c.tx = nil
	return nil
}

func (c *pgxConn) IsValid() bool {
	return c.conn != nil && !c.conn.IsClosed()
}

func (c *pgxConn) CheckNamedValue(nv *driver.NamedValue) error {
	if nv == nil {
		return nil
	}
	// Accept standard database/sql driver values directly without coercing time.Time or nil.
	switch nv.Value.(type) {
	case nil, int64, float64, bool, []byte, string, time.Time:
		return nil
	case int:
		nv.Value = int64(nv.Value.(int))
		return nil
	case int32:
		nv.Value = int64(nv.Value.(int32))
		return nil
	default:
		return driver.ErrSkip
	}
}

type pgxTx struct {
	conn *pgxConn
	tx   pgx.Tx
}

func (t *pgxTx) Commit() error {
	t.conn.tx = nil
	return t.tx.Commit(context.Background())
}

func (t *pgxTx) Rollback() error {
	t.conn.tx = nil
	err := t.tx.Rollback(context.Background())
	if errors.Is(err, pgx.ErrTxClosed) {
		return nil
	}
	return err
}

type pgxStmt struct {
	conn  *pgxConn
	query string
}

func (s *pgxStmt) Close() error  { return nil }
func (s *pgxStmt) NumInput() int { return -1 }

func (s *pgxStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.conn.ExecContext(context.Background(), s.query, valuesToNamed(args))
}

func (s *pgxStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.QueryContext(context.Background(), s.query, valuesToNamed(args))
}

func (s *pgxStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.conn.ExecContext(ctx, s.query, args)
}

func (s *pgxStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.conn.QueryContext(ctx, s.query, args)
}

type pgxResult struct {
	rowsAffected int64
}

func (r pgxResult) LastInsertId() (int64, error) {
	return 0, errors.New("store: LastInsertId is not supported by postgres")
}

func (r pgxResult) RowsAffected() (int64, error) {
	return r.rowsAffected, nil
}

type pgxRows struct {
	rows pgx.Rows
	cols []string
}

func (r *pgxRows) Columns() []string {
	return r.cols
}

func (r *pgxRows) Close() error {
	r.rows.Close()
	return r.rows.Err()
}

func (r *pgxRows) Next(dest []driver.Value) error {
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	vals, err := r.rows.Values()
	if err != nil {
		return err
	}
	for i := range dest {
		if i >= len(vals) {
			dest[i] = nil
			continue
		}
		dest[i] = toDriverValue(vals[i])
	}
	return nil
}

func toDriverValue(v any) driver.Value {
	if v == nil {
		return nil
	}
	switch x := v.(type) {
	case int64, float64, bool, []byte, string, time.Time:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case int16:
		return int64(x)
	case int8:
		return int64(x)
	case uint32:
		return int64(x)
	case uint16:
		return int64(x)
	case uint8:
		return int64(x)
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x)
		}
		return fmt.Sprintf("%d", x)
	case float32:
		return float64(x)
	case pgtype.Numeric:
		if !x.Valid {
			return nil
		}
		f8, err := x.Float64Value()
		if err == nil && f8.Valid {
			return f8.Float64
		}
		return fmt.Sprintf("%v", x)
	default:
		return fmt.Sprintf("%v", x)
	}
}

func namedValuesToAny(args []driver.NamedValue) []any {
	out := make([]any, len(args))
	for i, a := range args {
		out[i] = a.Value
	}
	return out
}

func valuesToNamed(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}
