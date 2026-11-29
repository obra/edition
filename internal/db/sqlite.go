package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// sqliteTimeLayout is how SQLite stores every timestamp: UTC with a fixed
// six-digit fraction, so text comparison and ORDER BY match time order. The
// schema's column defaults produce the same shape with strftime.
const sqliteTimeLayout = "2006-01-02 15:04:05.000000+00:00"

// sqliteParseLayouts accepts sqliteTimeLayout plus the shapes SQLite's own
// date functions and older writers produce.
var sqliteParseLayouts = []string{
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02T15:04:05.999999999-07:00",
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

// formatSQLiteTime rounds to microseconds, as Postgres does, before
// formatting.
func formatSQLiteTime(t time.Time) string {
	return t.UTC().Round(time.Microsecond).Format(sqliteTimeLayout)
}

func parseSQLiteTime(s string) (time.Time, error) {
	for _, layout := range sqliteParseLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("parse SQLite timestamp %q", s)
}

func init() {
	registerSQLiteFunctions()
}

// registerSQLiteFunctions installs the Postgres functions Edition's shared
// SQL relies on, plus the helpers Dialect methods emit, on every SQLite
// connection the "sqlite" driver opens.
func registerSQLiteFunctions() {
	sqlite.MustRegisterScalarFunction("now", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
		return formatSQLiteTime(time.Now()), nil
	})
	// Postgres GREATEST and LEAST ignore NULL arguments; SQLite's
	// multi-argument max and min return NULL if any argument is NULL.
	sqlite.MustRegisterDeterministicScalarFunction("greatest", -1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return pickNonNull(args, 1)
	})
	sqlite.MustRegisterDeterministicScalarFunction("least", -1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return pickNonNull(args, -1)
	})
	sqlite.MustRegisterDeterministicScalarFunction("cosine_distance", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}
		a, err := vectorArg(args[0])
		if err != nil {
			return nil, err
		}
		b, err := vectorArg(args[1])
		if err != nil {
			return nil, err
		}
		dist, err := cosineDistance(a, b)
		if err != nil {
			return nil, err
		}
		// SQLite turns NaN into NULL, which sorts first. Report a zero
		// vector as infinitely far instead, so it sorts last like pgvector's
		// NaN and never passes a similarity floor.
		if math.IsNaN(dist) {
			return math.Inf(1), nil
		}
		return dist, nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("add_seconds", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if args[0] == nil || args[1] == nil {
			return nil, nil
		}
		t, err := timeArg(args[0])
		if err != nil {
			return nil, err
		}
		secs, err := floatArg(args[1])
		if err != nil {
			return nil, err
		}
		return formatSQLiteTime(t.Add(time.Duration(secs * float64(time.Second)))), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("epoch_seconds", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		if args[0] == nil {
			return nil, nil
		}
		t, err := timeArg(args[0])
		if err != nil {
			return nil, err
		}
		return float64(t.UnixMicro()) / 1e6, nil
	})
}

// pickNonNull returns the largest (sign 1) or smallest (sign -1) non-NULL
// argument, or NULL when every argument is NULL.
func pickNonNull(args []driver.Value, sign int) (driver.Value, error) {
	var best driver.Value
	for _, arg := range args {
		if arg == nil {
			continue
		}
		if best == nil {
			best = arg
			continue
		}
		cmp, err := compareValues(arg, best)
		if err != nil {
			return nil, err
		}
		if cmp*sign > 0 {
			best = arg
		}
	}
	return best, nil
}

func compareValues(a, b driver.Value) (int, error) {
	if as, ok := a.(string); ok {
		bs, ok := b.(string)
		if !ok {
			return 0, fmt.Errorf("greatest/least: cannot compare %T with %T", a, b)
		}
		return strings.Compare(as, bs), nil
	}
	af, err := floatArg(a)
	if err != nil {
		return 0, err
	}
	bf, err := floatArg(b)
	if err != nil {
		return 0, err
	}
	switch {
	case af < bf:
		return -1, nil
	case af > bf:
		return 1, nil
	}
	return 0, nil
}

func floatArg(v driver.Value) (float64, error) {
	switch x := v.(type) {
	case int64:
		return float64(x), nil
	case float64:
		return x, nil
	}
	return 0, fmt.Errorf("expected a number, got %T", v)
}

func timeArg(v driver.Value) (time.Time, error) {
	switch x := v.(type) {
	case string:
		return parseSQLiteTime(x)
	case time.Time:
		return x, nil
	}
	return time.Time{}, fmt.Errorf("expected a timestamp, got %T", v)
}

func vectorArg(v driver.Value) ([]float32, error) {
	buf, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("expected a vector BLOB, got %T", v)
	}
	return decodeVectorBlob(buf)
}

// OpenSQLite opens (creating if needed) the SQLite database file at path in
// WAL mode with foreign keys on, and verifies it is usable.
func OpenSQLite(ctx context.Context, path string) (DB, error) {
	if path == "" {
		return nil, errors.New("sqlite database path is empty")
	}
	if path == ":memory:" || strings.Contains(path, "mode=memory") {
		// Each pooled connection would get its own private in-memory
		// database, so writes on one would be invisible to the next.
		return nil, errors.New("in-memory SQLite is not supported; use a file path")
	}
	dsn := path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)" +
		"&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	pool, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	if err := pool.PingContext(ctx); err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("open sqlite database %s: %w", path, err)
	}
	return &sqliteDB{pool: pool}, nil
}

// sqliteDB adapts database/sql over modernc.org/sqlite to DB.
type sqliteDB struct {
	pool *sql.DB
}

func (s *sqliteDB) Dialect() Dialect { return SQLite }

func (s *sqliteDB) Exec(ctx context.Context, query string, args ...any) (Result, error) {
	return sqliteExec(ctx, s.pool, query, args)
}

func (s *sqliteDB) Query(ctx context.Context, query string, args ...any) (Rows, error) {
	return sqliteQuery(ctx, s.pool, query, args)
}

func (s *sqliteDB) QueryRow(ctx context.Context, query string, args ...any) Row {
	return sqliteQueryRow(ctx, s.pool, query, args)
}

func (s *sqliteDB) Begin(ctx context.Context) (Tx, error) {
	tx, err := s.pool.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	return sqliteTx{tx: tx}, nil
}

func (s *sqliteDB) Ping(ctx context.Context) error { return s.pool.PingContext(ctx) }

func (s *sqliteDB) Close() { _ = s.pool.Close() }

// sqliteTx adapts a database/sql transaction to Tx.
type sqliteTx struct {
	tx *sql.Tx
}

func (t sqliteTx) Dialect() Dialect { return SQLite }

func (t sqliteTx) Exec(ctx context.Context, query string, args ...any) (Result, error) {
	return sqliteExec(ctx, t.tx, query, args)
}

func (t sqliteTx) Query(ctx context.Context, query string, args ...any) (Rows, error) {
	return sqliteQuery(ctx, t.tx, query, args)
}

func (t sqliteTx) QueryRow(ctx context.Context, query string, args ...any) Row {
	return sqliteQueryRow(ctx, t.tx, query, args)
}

func (t sqliteTx) Commit(context.Context) error { return t.tx.Commit() }

func (t sqliteTx) Rollback(context.Context) error {
	err := t.tx.Rollback()
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}

// sqlRunner is the part of *sql.DB and *sql.Tx the adapter uses.
type sqlRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type sqliteResult struct {
	affected int64
}

func (r sqliteResult) RowsAffected() int64 { return r.affected }

func sqliteExec(ctx context.Context, r sqlRunner, query string, args []any) (Result, error) {
	converted, err := sqliteArgs(args)
	if err != nil {
		return nil, err
	}
	res, err := r.ExecContext(ctx, query, converted...)
	if err != nil {
		return nil, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	return sqliteResult{affected: affected}, nil
}

func sqliteQuery(ctx context.Context, r sqlRunner, query string, args []any) (Rows, error) {
	converted, err := sqliteArgs(args)
	if err != nil {
		return nil, err
	}
	rows, err := r.QueryContext(ctx, query, converted...)
	if err != nil {
		return nil, err
	}
	return &sqliteRows{rows: rows}, nil
}

func sqliteQueryRow(ctx context.Context, r sqlRunner, query string, args []any) Row {
	rows, err := sqliteQuery(ctx, r, query, args)
	return &sqliteRow{rows: rows, err: err}
}

// sqliteRows converts scanned values into the Go types pgx would produce.
type sqliteRows struct {
	rows *sql.Rows
}

func (r *sqliteRows) Next() bool { return r.rows.Next() }

func (r *sqliteRows) Err() error { return r.rows.Err() }

func (r *sqliteRows) Close() { _ = r.rows.Close() }

func (r *sqliteRows) Scan(dest ...any) error {
	return scanSQLite(r.rows, dest)
}

// sqliteRow reads the first row and closes the result, like pgx's Row.
type sqliteRow struct {
	rows Rows
	err  error
}

func (r *sqliteRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	defer r.rows.Close()
	if !r.rows.Next() {
		if err := r.rows.Err(); err != nil {
			return err
		}
		return ErrNoRows
	}
	if err := r.rows.Scan(dest...); err != nil {
		return err
	}
	// A statement such as INSERT ... RETURNING reports a constraint failure
	// only when the result is drained, so finish it before reporting success.
	for r.rows.Next() {
	}
	return r.rows.Err()
}

// sqliteArgs converts arguments to the values SQLite stores.
func sqliteArgs(args []any) ([]any, error) {
	out := make([]any, len(args))
	for i, arg := range args {
		v, err := sqliteArg(arg)
		if err != nil {
			return nil, fmt.Errorf("argument $%d: %w", i+1, err)
		}
		out[i] = v
	}
	return out, nil
}

func sqliteArg(arg any) (any, error) {
	switch v := arg.(type) {
	case time.Time:
		return formatSQLiteTime(v), nil
	case *time.Time:
		if v == nil {
			return nil, nil
		}
		return formatSQLiteTime(*v), nil
	case Vector:
		return encodeVectorBlob(v.vec), nil
	case *Vector:
		if v == nil {
			return nil, nil
		}
		return encodeVectorBlob(v.vec), nil
	case []string:
		if v == nil {
			v = []string{}
		}
		return jsonText(v)
	case []int64:
		if v == nil {
			v = []int64{}
		}
		return jsonText(v)
	case []int:
		if v == nil {
			v = []int{}
		}
		return jsonText(v)
	case []float32, []float64, []int32:
		return nil, fmt.Errorf("unsupported SQLite argument type %T; use db.Vector or []int64", arg)
	}
	return arg, nil
}

func jsonText(v any) (string, error) {
	buf, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// scanSQLite scans one row, routing destinations that need conversion
// through an intermediate value.
func scanSQLite(rows *sql.Rows, dest []any) error {
	holders := make([]any, len(dest))
	converts := make([]func() error, 0, len(dest))
	for i, d := range dest {
		switch target := d.(type) {
		case *time.Time:
			var raw any
			holders[i] = &raw
			converts = append(converts, func() error {
				if raw == nil {
					return fmt.Errorf("column %d: cannot scan NULL into *time.Time", i)
				}
				t, err := sqliteTimeValue(raw)
				*target = t
				return err
			})
		case **time.Time:
			var raw any
			holders[i] = &raw
			converts = append(converts, func() error {
				if raw == nil {
					*target = nil
					return nil
				}
				t, err := sqliteTimeValue(raw)
				*target = &t
				return err
			})
		case *sql.NullTime:
			var raw any
			holders[i] = &raw
			converts = append(converts, func() error {
				if raw == nil {
					*target = sql.NullTime{}
					return nil
				}
				t, err := sqliteTimeValue(raw)
				*target = sql.NullTime{Time: t, Valid: err == nil}
				return err
			})
		case *Vector:
			var raw []byte
			holders[i] = &raw
			converts = append(converts, func() error {
				if raw == nil {
					*target = Vector{}
					return nil
				}
				vec, err := decodeVectorBlob(raw)
				*target = Vector{vec: vec}
				return err
			})
		case *[]string:
			var raw sql.NullString
			holders[i] = &raw
			converts = append(converts, func() error {
				return jsonArray(raw, target)
			})
		case *[]int64:
			var raw sql.NullString
			holders[i] = &raw
			converts = append(converts, func() error {
				return jsonArray(raw, target)
			})
		default:
			holders[i] = d
		}
	}
	if err := rows.Scan(holders...); err != nil {
		return err
	}
	for _, convert := range converts {
		if err := convert(); err != nil {
			return err
		}
	}
	return nil
}

func sqliteTimeValue(raw any) (time.Time, error) {
	switch v := raw.(type) {
	case time.Time:
		return v.UTC(), nil
	case string:
		return parseSQLiteTime(v)
	case []byte:
		return parseSQLiteTime(string(v))
	}
	return time.Time{}, fmt.Errorf("cannot scan %T into time.Time", raw)
}

// jsonArray decodes a JSON array column, treating NULL as an empty slice to
// match Postgres arrays declared NOT NULL DEFAULT '{}'.
func jsonArray[T any](raw sql.NullString, target *[]T) error {
	if !raw.Valid || raw.String == "" {
		*target = []T{}
		return nil
	}
	var out []T
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		return fmt.Errorf("decode JSON array: %w", err)
	}
	if out == nil {
		out = []T{}
	}
	*target = out
	return nil
}

func sqliteConstraintKind(err error) constraint {
	var sqliteErr *sqlite.Error
	if !errors.As(err, &sqliteErr) {
		return constraintNone
	}
	switch sqliteErr.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return constraintUnique
	case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return constraintForeignKey
	}
	return constraintNone
}
