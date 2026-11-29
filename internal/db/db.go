// Package db provides Edition's database handle, embedded schema migrations,
// and an isolated per-test database harness.
//
// Edition runs on either PostgreSQL (with pgvector) or SQLite. Open picks the
// backend from the connection string: a "sqlite:" URL opens a SQLite file and
// anything else is handed to pgx. Both backends satisfy the same DB interface,
// which mirrors the subset of pgx that Edition uses, so callers write one
// query and branch on Dialect only where the SQL itself must differ.
package db

import (
	"context"
	"database/sql"
	"strings"
)

// Dialect names the SQL dialect a DB speaks.
type Dialect int

const (
	// Postgres is PostgreSQL 17 with the pgvector extension.
	Postgres Dialect = iota
	// SQLite is SQLite 3.54+ through the pure-Go modernc.org/sqlite driver.
	SQLite
)

// String returns the dialect's lowercase name.
func (d Dialect) String() string {
	if d == SQLite {
		return "sqlite"
	}
	return "postgres"
}

// ErrNoRows is returned by Row.Scan when a query matched no rows. pgx's own
// ErrNoRows also satisfies errors.Is(err, ErrNoRows).
var ErrNoRows = sql.ErrNoRows

// Result reports what an Exec changed.
type Result interface {
	RowsAffected() int64
}

// Row is the result of QueryRow. Scan returns ErrNoRows when nothing matched.
type Row interface {
	Scan(dest ...any) error
}

// Rows iterates a query result. Callers must Close it.
type Rows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
	Close()
}

// Querier runs SQL. Both DB and Tx implement it.
//
// SQL uses Postgres-style $1, $2 placeholders on both backends. Arguments and
// scan destinations of type time.Time, Vector, []string and []int64 work on
// both backends; the SQLite adapter converts them to its storage formats.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (Result, error)
	Query(ctx context.Context, sql string, args ...any) (Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) Row
	Dialect() Dialect
}

// Tx is an open transaction. Rollback after Commit is a harmless no-op.
type Tx interface {
	Querier
	Commit(ctx context.Context) error
	Rollback(ctx context.Context) error
}

// DB is a connection pool for one Edition database.
type DB interface {
	Querier
	// Begin starts a transaction. On SQLite it takes the write lock at once
	// (BEGIN IMMEDIATE), so transactions serialize instead of failing late.
	Begin(ctx context.Context) (Tx, error)
	Ping(ctx context.Context) error
	Close()
}

// Open connects to the database named by url and verifies connectivity.
// A url starting with "sqlite:" opens a SQLite file (see OpenSQLite); any
// other url is treated as a PostgreSQL connection string.
func Open(ctx context.Context, url string) (DB, error) {
	if path, ok := SQLitePath(url); ok {
		return OpenSQLite(ctx, path)
	}
	return OpenPostgres(ctx, url)
}

// SQLitePath extracts the file path from a "sqlite:" URL. Both
// "sqlite:edition.db" and "sqlite:///var/lib/edition/edition.db" work; the
// latter names the absolute path /var/lib/edition/edition.db.
func SQLitePath(url string) (string, bool) {
	rest, ok := strings.CutPrefix(url, "sqlite:")
	if !ok {
		return "", false
	}
	return strings.TrimPrefix(rest, "//"), true
}

// IsUniqueViolation reports whether err is a unique or primary-key
// constraint violation on either backend.
func IsUniqueViolation(err error) bool {
	return constraintKind(err) == constraintUnique
}

// IsForeignKeyViolation reports whether err is a foreign-key constraint
// violation on either backend.
func IsForeignKeyViolation(err error) bool {
	return constraintKind(err) == constraintForeignKey
}

type constraint int

const (
	constraintNone constraint = iota
	constraintUnique
	constraintForeignKey
)

func constraintKind(err error) constraint {
	if err == nil {
		return constraintNone
	}
	if kind := pgConstraintKind(err); kind != constraintNone {
		return kind
	}
	return sqliteConstraintKind(err)
}
