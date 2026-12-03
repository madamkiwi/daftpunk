// Package db opens the Postgres pool, holds the single-server advisory lock, and applies the
// embedded schema migrations. Startup calls these in that order (see internal/startup).
package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/madamkiwi/daftpunk/migrations"
)

// serverLockKey is the advisory lock that only one Daftpunk server may hold per database.
// The value is arbitrary but fixed.
const serverLockKey int64 = 0x6275737962656501

// ErrLocked means another Daftpunk server already holds this database.
var ErrLocked = errors.New("another Daftpunk server is already using this database")

func Open(ctx context.Context, url string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("reach database: %w", err)
	}
	return pool, nil
}

// ServerLock is a dedicated connection that holds the session-level advisory lock for as long
// as the server runs. Closing it releases the lock.
type ServerLock struct{ conn *pgx.Conn }

// AcquireServerLock takes the lock without waiting and returns ErrLocked when it is taken.
func AcquireServerLock(ctx context.Context, url string) (*ServerLock, error) {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("open lock connection: %w", err)
	}
	var ok bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", serverLockKey).Scan(&ok); err != nil {
		conn.Close(ctx)
		return nil, fmt.Errorf("take server lock: %w", err)
	}
	if !ok {
		conn.Close(ctx)
		return nil, ErrLocked
	}
	return &ServerLock{conn: conn}, nil
}

func (l *ServerLock) Release(ctx context.Context) {
	if l != nil && l.conn != nil {
		_ = l.conn.Close(ctx)
	}
}

// Migrate applies every embedded migration not yet recorded in schema_migrations, each in its
// own transaction, in name order. It must run while the server lock is held.
func Migrate(ctx context.Context, pool *pgxpool.Pool) ([]string, error) {
	if _, err := pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name text PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return nil, fmt.Errorf("create schema_migrations: %w", err)
	}
	names, err := fs.Glob(migrations.Files, "*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	applied := map[string]bool{}
	rows, err := pool.Query(ctx, "SELECT name FROM schema_migrations")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		applied[n] = true
	}
	rows.Close()

	var ran []string
	for _, name := range names {
		if applied[name] {
			continue
		}
		body, err := migrations.Files.ReadFile(name)
		if err != nil {
			return ran, err
		}
		err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (name) VALUES ($1)", name)
			return err
		})
		if err != nil {
			return ran, fmt.Errorf("migration %s: %w", strings.TrimSuffix(name, ".sql"), err)
		}
		ran = append(ran, name)
	}
	return ran, nil
}
