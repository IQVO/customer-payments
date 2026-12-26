// Package postgres provides pgxpool-backed implementations of the outbound
// ports plus a golang-migrate runner over the SQL migrations EMBEDDED in this
// package (migrations/), so the binary needs no migrations directory on disk.
package postgres

import (
	"context"
	"fmt"

	"github.com/exaring/otelpgx"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/IQVO/customer-payments/internal/adapters/outbound/pgtrace"
)

// MaxConns is this adapter's per-process connection ceiling.
const MaxConns = 10

// StatementTimeout bounds how long a single query may hold a connection.
const StatementTimeout = "5s"

// NewPool opens a connection pool against databaseURL with MaxConns and
// StatementTimeout applied to every connection.
func NewPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	config.MaxConns = MaxConns
	config.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET statement_timeout = '"+StatementTimeout+"'")
		return err
	}
	// Statement text only on spans, never bound argument values.
	config.ConnConfig.Tracer = pgtrace.New()
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if err := otelpgx.RecordStats(pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: record pool stats: %w", err)
	}
	return pool, nil
}
