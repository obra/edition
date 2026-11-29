package db

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

//go:embed migrations/postgres/*.sql migrations/sqlite/*.sql
var migrationsFS embed.FS

// Migrate applies pending embedded migrations for the database's dialect in
// filename order. Each migration runs in its own transaction and is recorded
// in schema_migrations, so repeated calls are no-ops. Both dialects use the
// same migration file names, so schema_migrations reads the same on either.
// On Postgres, unqualified objects are created in the connection's current
// schema, which keeps per-test schemas isolated.
func Migrate(ctx context.Context, database DB) error {
	dir := "migrations/" + database.Dialect().String()

	createTable := `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
		)`
	if database.Dialect() == SQLite {
		createTable = `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version TEXT PRIMARY KEY,
			applied_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%d %H:%M:%f000+00:00', 'now'))
		)`
	}
	if _, err := database.Exec(ctx, createTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrationsFS, dir)
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".sql") {
			continue
		}
		if err := applyMigration(ctx, database, dir, name); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	return nil
}

func applyMigration(ctx context.Context, database DB, dir, name string) error {
	var applied bool
	if err := database.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, name).
		Scan(&applied); err != nil {
		return fmt.Errorf("check applied: %w", err)
	}
	if applied {
		return nil
	}

	body, err := migrationsFS.ReadFile(dir + "/" + name)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}

	tx, err := database.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() {
		_ = tx.Rollback(context.Background())
	}()

	// Serialize migrations across test schemas that share one Postgres
	// database so the CREATE EXTENSION statement cannot race between
	// parallel test runs. A SQLite transaction already holds the write lock.
	if database.Dialect() == Postgres {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(829347521)`); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
	}

	// Re-check under the lock in case another connection applied it while we
	// waited.
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, name).
		Scan(&applied); err != nil {
		return fmt.Errorf("re-check applied: %w", err)
	}
	if applied {
		return nil
	}

	if _, err := tx.Exec(ctx, string(body)); err != nil {
		return fmt.Errorf("apply SQL: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version) VALUES ($1)`, name); err != nil {
		return fmt.Errorf("record migration: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
