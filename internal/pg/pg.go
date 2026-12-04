// Package pg is launchit's thin PostgreSQL layer on top of pgx
// (github.com/jackc/pgx/v5). It keeps a small, stable API for the store:
// a pool (DB), transactions (Tx), dedicated sessions (Session, for
// advisory-lock leader election) and fully buffered result sets, so query
// errors surface from Query itself and no connection is held while the
// caller iterates.
package pg

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNoRows is returned by Row.Scan when the query produced no rows.
var ErrNoRows = pgx.ErrNoRows

// IsUniqueViolation reports whether err is a unique-constraint violation.
func IsUniqueViolation(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}

// Result is the outcome of a statement.
type Result struct {
	Tag          string
	RowsAffected int64
}

func result(t pgconn.CommandTag) Result {
	return Result{Tag: t.String(), RowsAffected: t.RowsAffected()}
}

// Querier is implemented by DB, Tx and Session.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (*Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) *Row
	Exec(ctx context.Context, sql string, args ...any) (Result, error)
}

// ---- buffered rows ------------------------------------------------------------

// Rows is a fully buffered result set. Values are decoded lazily by Scan
// using pgx's type system, so every pgx scan target works (including
// pointers for NULLs and Go maps/structs for json/jsonb columns).
type Rows struct {
	oids    []uint32
	formats []int16
	cols    []string
	data    [][][]byte
	idx     int
	m       *pgtype.Map
}

func (r *Rows) Columns() []string { return r.cols }
func (r *Rows) Next() bool        { r.idx++; return r.idx < len(r.data) }
func (r *Rows) Close() error      { return nil }
func (r *Rows) Err() error        { return nil }
func (r *Rows) Len() int          { return len(r.data) }

func (r *Rows) Scan(dest ...any) error {
	if r.idx < 0 || r.idx >= len(r.data) {
		return errors.New("pg: Scan called without a current row")
	}
	row := r.data[r.idx]
	if len(dest) != len(row) {
		return fmt.Errorf("pg: Scan expected %d targets, got %d", len(row), len(dest))
	}
	for i, d := range dest {
		if err := r.m.Scan(r.oids[i], r.formats[i], row[i], d); err != nil {
			return fmt.Errorf("pg: column %s: %w", r.cols[i], err)
		}
	}
	return nil
}

type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func collect(ctx context.Context, q pgxQuerier, sql string, args []any) (*Rows, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &Rows{idx: -1, m: pgtype.NewMap()}
	for _, fd := range rows.FieldDescriptions() {
		out.oids = append(out.oids, fd.DataTypeOID)
		out.formats = append(out.formats, fd.Format)
		out.cols = append(out.cols, fd.Name)
	}
	for rows.Next() {
		raw := rows.RawValues()
		row := make([][]byte, len(raw))
		for i, v := range raw {
			if v != nil {
				row[i] = append([]byte{}, v...) // pgx reuses its buffer
			}
		}
		out.data = append(out.data, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Row is a single-row result.
type Row struct {
	rows *Rows
	err  error
}

func (r *Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if !r.rows.Next() {
		return ErrNoRows
	}
	return r.rows.Scan(dest...)
}

// ---- pool -----------------------------------------------------------------------

// DB is a connection pool.
type DB struct {
	pool *pgxpool.Pool
	cfg  *pgxpool.Config
}

// Open creates a pool and verifies connectivity. The DSN accepts everything
// pgx does, including sslmode=require/verify-full.
func Open(ctx context.Context, dsn string, maxConns int) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if maxConns > 0 {
		cfg.MaxConns = int32(maxConns)
	}
	cfg.ConnConfig.RuntimeParams["timezone"] = "UTC"
	cfg.ConnConfig.RuntimeParams["application_name"] = "launchit"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{pool: pool, cfg: cfg}, nil
}

// Ping opens a single connection to dsn and closes it (readiness checks).
func Ping(ctx context.Context, dsn string) error {
	c, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	return c.Close(ctx)
}

func (db *DB) Query(ctx context.Context, sql string, args ...any) (*Rows, error) {
	return collect(ctx, db.pool, sql, args)
}

func (db *DB) QueryRow(ctx context.Context, sql string, args ...any) *Row {
	rows, err := db.Query(ctx, sql, args...)
	return &Row{rows: rows, err: err}
}

func (db *DB) Exec(ctx context.Context, sql string, args ...any) (Result, error) {
	t, err := db.pool.Exec(ctx, sql, args...)
	return result(t), err
}

func (db *DB) Close() { db.pool.Close() }

// CopyFrom bulk-loads rows into table with COPY.
func (db *DB) CopyFrom(ctx context.Context, table string, cols []string, rows [][]any) (int64, error) {
	return db.pool.CopyFrom(ctx, pgx.Identifier{table}, cols, pgx.CopyFromRows(rows))
}

// ---- transactions ---------------------------------------------------------------------

// Tx is a transaction bound to one connection.
type Tx struct {
	tx pgx.Tx
}

func (db *DB) Begin(ctx context.Context) (*Tx, error) {
	tx, err := db.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &Tx{tx: tx}, nil
}

func (tx *Tx) Query(ctx context.Context, sql string, args ...any) (*Rows, error) {
	return collect(ctx, tx.tx, sql, args)
}

func (tx *Tx) QueryRow(ctx context.Context, sql string, args ...any) *Row {
	rows, err := tx.Query(ctx, sql, args...)
	return &Row{rows: rows, err: err}
}

func (tx *Tx) Exec(ctx context.Context, sql string, args ...any) (Result, error) {
	t, err := tx.tx.Exec(ctx, sql, args...)
	return result(t), err
}

// ExecScript runs several parameterless statements (simple query protocol).
func (tx *Tx) ExecScript(ctx context.Context, sql string) error {
	_, err := tx.tx.Conn().PgConn().Exec(ctx, sql).ReadAll()
	return err
}

func (tx *Tx) Commit(ctx context.Context) error { return tx.tx.Commit(ctx) }

// Rollback is safe to call after Commit (it becomes a no-op).
func (tx *Tx) Rollback(ctx context.Context) error {
	err := tx.tx.Rollback(ctx)
	if errors.Is(err, pgx.ErrTxClosed) {
		return nil
	}
	return err
}

// WithTx runs fn in a transaction, committing on success.
func (db *DB) WithTx(ctx context.Context, fn func(*Tx) error) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ---- sessions ---------------------------------------------------------------------------

// Session is a dedicated connection held outside the pool (used for
// session-scoped advisory locks in leader election).
type Session struct{ c *pgx.Conn }

func (db *DB) Session(ctx context.Context) (*Session, error) {
	c, err := pgx.ConnectConfig(ctx, db.cfg.ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	return &Session{c: c}, nil
}

func (s *Session) Query(ctx context.Context, sql string, args ...any) (*Rows, error) {
	return collect(ctx, s.c, sql, args)
}

func (s *Session) QueryRow(ctx context.Context, sql string, args ...any) *Row {
	rows, err := s.Query(ctx, sql, args...)
	return &Row{rows: rows, err: err}
}

func (s *Session) Exec(ctx context.Context, sql string, args ...any) (Result, error) {
	t, err := s.c.Exec(ctx, sql, args...)
	return result(t), err
}

func (s *Session) Broken() bool { return s.c.IsClosed() }
func (s *Session) Close() error { return s.c.Close(context.Background()) }
