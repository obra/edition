package db

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenPostgres parses dsn, creates a pgx pool, and verifies connectivity.
func OpenPostgres(ctx context.Context, dsn string) (DB, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	return openPostgresConfig(ctx, cfg)
}

func openPostgresConfig(ctx context.Context, cfg *pgxpool.Config) (DB, error) {
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create database pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &pgDB{pool: pool}, nil
}

// pgDB adapts a pgx pool to DB.
type pgDB struct {
	pool *pgxpool.Pool
}

func (p *pgDB) Dialect() Dialect { return Postgres }

func (p *pgDB) Exec(ctx context.Context, sql string, args ...any) (Result, error) {
	return p.pool.Exec(ctx, sql, args...)
}

func (p *pgDB) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	return p.pool.Query(ctx, sql, args...)
}

func (p *pgDB) QueryRow(ctx context.Context, sql string, args ...any) Row {
	return p.pool.QueryRow(ctx, sql, args...)
}

func (p *pgDB) Begin(ctx context.Context) (Tx, error) {
	tx, err := p.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return pgTx{tx: tx}, nil
}

func (p *pgDB) Ping(ctx context.Context) error { return p.pool.Ping(ctx) }

func (p *pgDB) Close() { p.pool.Close() }

// pgTx adapts a pgx transaction to Tx.
type pgTx struct {
	tx pgx.Tx
}

func (t pgTx) Dialect() Dialect { return Postgres }

func (t pgTx) Exec(ctx context.Context, sql string, args ...any) (Result, error) {
	return t.tx.Exec(ctx, sql, args...)
}

func (t pgTx) Query(ctx context.Context, sql string, args ...any) (Rows, error) {
	return t.tx.Query(ctx, sql, args...)
}

func (t pgTx) QueryRow(ctx context.Context, sql string, args ...any) Row {
	return t.tx.QueryRow(ctx, sql, args...)
}

func (t pgTx) Commit(ctx context.Context) error { return t.tx.Commit(ctx) }

func (t pgTx) Rollback(ctx context.Context) error {
	err := t.tx.Rollback(ctx)
	if errors.Is(err, pgx.ErrTxClosed) {
		return nil
	}
	return err
}

func pgConstraintKind(err error) constraint {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return constraintNone
	}
	switch pgErr.Code {
	case "23505":
		return constraintUnique
	case "23503":
		return constraintForeignKey
	}
	return constraintNone
}
