package db

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const defaultTestDatabaseURL = "postgres://edition:edition@127.0.0.1:55433/edition_test?sslmode=disable"

// TestDatabaseURL returns the database tests run against:
// EDITION_TEST_DATABASE_URL, or the local Postgres test container. Set it to
// "sqlite:" to run the suite on SQLite instead.
func TestDatabaseURL() string {
	if dsn := os.Getenv("EDITION_TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return defaultTestDatabaseURL
}

// TestDialect reports which backend NewTestPool uses.
func TestDialect() Dialect {
	if _, ok := SQLitePath(TestDatabaseURL()); ok {
		return SQLite
	}
	return Postgres
}

// NewTestPool returns a freshly migrated, empty database for one test and
// removes it when the test finishes.
//
// On Postgres it creates a uniquely named schema and a pool whose
// connections search that schema before public, so parallel test runs
// against the same database never collide. On SQLite each test gets its own
// database file in t.TempDir.
func NewTestPool(t *testing.T) DB {
	t.Helper()
	if TestDialect() == SQLite {
		return newSQLiteTestDB(t)
	}
	return newPostgresTestDB(t)
}

func newSQLiteTestDB(t *testing.T) DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	database, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "edition_test.db"))
	if err != nil {
		t.Fatalf("open SQLite test database: %v", err)
	}
	if err := Migrate(ctx, database); err != nil {
		database.Close()
		t.Fatalf("migrate SQLite test database: %v", err)
	}
	t.Cleanup(database.Close)
	return database
}

func newPostgresTestDB(t *testing.T) DB {
	t.Helper()

	dsn := TestDatabaseURL()
	schema := "test_" + randomHex(t, 8)
	quoted := pgx.Identifier{schema}.Sanitize()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}

	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		_ = admin.Close(context.Background())
		t.Fatalf("create test schema %s: %v", schema, err)
	}

	// fail cleans up the half-created schema before stopping the test.
	fail := func(format string, args ...any) {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		_, _ = admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE")
		_ = admin.Close(cleanupCtx)
		t.Fatalf(format, args...)
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		fail("parse test database URL: %v", err)
	}
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET search_path TO "+quoted+", public")
		return err
	}

	database, err := openPostgresConfig(ctx, cfg)
	if err != nil {
		fail("create test pool: %v", err)
	}

	if err := Migrate(ctx, database); err != nil {
		database.Close()
		fail("migrate test schema %s: %v", schema, err)
	}

	t.Cleanup(func() {
		database.Close()

		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		if _, err := admin.Exec(cleanupCtx, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Logf("drop test schema %s: %v", schema, err)
		}
		_ = admin.Close(cleanupCtx)
	})

	return database
}

// SkipUnlessPostgres skips a test that exercises Postgres-only behavior,
// such as pgvector HNSW indexes, when the suite runs on SQLite.
func SkipUnlessPostgres(t *testing.T) {
	t.Helper()
	if TestDialect() != Postgres {
		t.Skip("Postgres-only behavior")
	}
}

func randomHex(t *testing.T, size int) string {
	t.Helper()
	buf := make([]byte, size)
	if _, err := rand.Read(buf); err != nil {
		t.Fatalf("generate random test schema name: %v", err)
	}
	return hex.EncodeToString(buf)
}
