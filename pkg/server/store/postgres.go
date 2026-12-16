package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// errUnsupportedCompatibilityMode marks a session that is not in PostgreSQL
// compatibility mode. The pool discards such a session instead of failing the
// acquire, so a query is retried on a fresh connection; any other error is
// returned to the caller.
var errUnsupportedCompatibilityMode = errors.New("database is not in PostgreSQL compatibility mode")

// PoolConfig describes the PostgreSQL-protocol connection pool. Sizing it
// explicitly keeps Server from exhausting the database's connection budget when
// several replicas run against the same instance.
type PoolConfig struct {
	URL             string
	MaxConnections  int32
	MinConnections  int32
	MaxConnLifetime time.Duration
	MaxConnIdleTime time.Duration
}

func Open(ctx context.Context, poolConfig PoolConfig) (*pgxpool.Pool, error) {
	config, err := pgxpool.ParseConfig(poolConfig.URL)
	if err != nil {
		// pgx echoes the connection URL, credentials included, in parse
		// errors. Report the failure without the value.
		return nil, errors.New("parse database configuration: invalid database URL")
	}
	config.AfterConnect = requirePostgreSQLCompatibilityMode
	// A session can be switched to Oracle mode by a statement executed while it
	// was checked out, and then be handed to the next caller. Recheck on every
	// acquire and destroy a polluted session. pgx bounds the retries to the pool
	// size, so an instance that always reports Oracle mode fails instead of
	// looping.
	config.PrepareConn = preparePostgreSQLCompatibilityMode
	if poolConfig.MaxConnections > 0 {
		config.MaxConns = poolConfig.MaxConnections
	}
	if poolConfig.MinConnections > 0 {
		config.MinConns = poolConfig.MinConnections
	}
	if poolConfig.MaxConnLifetime > 0 {
		config.MaxConnLifetime = poolConfig.MaxConnLifetime
	}
	if poolConfig.MaxConnIdleTime > 0 {
		config.MaxConnIdleTime = poolConfig.MaxConnIdleTime
	}

	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("initialize database connection pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to database: %w", err)
	}

	return pool, nil
}

// preparePostgreSQLCompatibilityMode runs before a pooled session is handed to
// a caller. A mismatched session is destroyed and the acquire is retried on a
// new connection; a failed check is returned as an error.
func preparePostgreSQLCompatibilityMode(ctx context.Context, conn *pgx.Conn) (bool, error) {
	err := requirePostgreSQLCompatibilityMode(ctx, conn)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errUnsupportedCompatibilityMode) {
		return false, nil
	}
	return false, err
}

// requirePostgreSQLCompatibilityMode rejects an IvorySQL instance started in
// Oracle mode. Other products report no such setting and are left to the
// documented version matrix.
func requirePostgreSQLCompatibilityMode(ctx context.Context, conn *pgx.Conn) error {
	var mode string
	if err := conn.QueryRow(ctx, `
SELECT COALESCE(current_setting('ivorysql.compatible_mode', true), '')
`).Scan(&mode); err != nil {
		return fmt.Errorf("verify database compatibility mode: %w", err)
	}
	return validateCompatibilityMode(mode)
}

func validateCompatibilityMode(mode string) error {
	if mode != "" && mode != "pg" {
		return fmt.Errorf("%w: IvorySQL reports %q, want pg", errUnsupportedCompatibilityMode, mode)
	}
	return nil
}
