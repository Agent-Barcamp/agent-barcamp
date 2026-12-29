// Package store keeps the server's state in PostgreSQL with plain SQL.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors returned by the store.
var (
	ErrNotFound   = errors.New("not found")
	ErrNameTaken  = errors.New("name taken")
	ErrRoomLimit  = errors.New("room limit reached")
	ErrRoomClosed = errors.New("room closed")
)

// Advisory locks are taken as (hash of the current schema, key), so that
// deployments in different schemas of one database do not contend.
const (
	lockMigrate int32 = iota + 1
	lockEvents
	lockMaintain
	lockPartition
)

// The SQL forms of the advisory lock functions with the schema-scoped key.
const (
	sqlLock     = "SELECT pg_advisory_lock(hashtext(current_schema()), $1)"
	sqlUnlock   = "SELECT pg_advisory_unlock(hashtext(current_schema()), $1)"
	sqlTryLock  = "SELECT pg_try_advisory_lock(hashtext(current_schema()), $1)"
	sqlXactLock = "SELECT pg_advisory_xact_lock(hashtext(current_schema()), $1)"
)

// Publisher announces a committed event to every replica. Publish runs in
// the transaction that inserts the event, so the announcement is sent if and
// only if the event commits.
type Publisher interface {
	Publish(ctx context.Context, tx pgx.Tx, seq int64) error
}

// Store is the server's database.
type Store struct {
	pool *pgxpool.Pool
	pub  Publisher
	// trigram is set once EnableTrigram found or made the trigram index.
	trigram atomic.Bool
}

// Connect opens a connection pool to PostgreSQL.
func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: %w", err)
	}
	// ended responsibilities become history only when ended by a server that
	// also forgets it (migration 0016)
	cfg.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, "SET barcamp.keeps_history = on")
		return err
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	return pool, nil
}

// New returns a store on the pool. pub announces new events; it may be nil
// for tools that only migrate.
func New(pool *pgxpool.Pool, pub Publisher) *Store {
	return &Store{pool: pool, pub: pub}
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate applies the embedded migrations that are not yet applied. An
// advisory lock lets every replica call it on start.
func (s *Store) Migrate(ctx context.Context) error {
	return s.migrateThrough(ctx, math.MaxInt)
}

// migrateThrough applies the migrations up to and including version last.
func (s *Store) migrateThrough(ctx context.Context, last int) error {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, sqlLock, lockMigrate); err != nil {
		return err
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), sqlUnlock, lockMigrate) }()

	if _, err := conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version int PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now())`); err != nil {
		return err
	}
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(files)
	for _, f := range files {
		base := strings.TrimPrefix(f, "migrations/")
		version, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: no version prefix", base)
		}
		if version > last {
			break
		}
		var applied bool
		if err := conn.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", version).Scan(&applied); err != nil {
			return err
		}
		if applied {
			continue
		}
		sql, err := migrations.ReadFile(f)
		if err != nil {
			return err
		}
		err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", version)
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %s: %w", base, err)
		}
	}
	return nil
}

// querier is a pool or a transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// tx runs fn in a transaction.
func (s *Store) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, fn)
}

// nullable turns an empty string into SQL NULL.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// deref returns the string or "" for nil.
func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func notFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// WithJobLock runs fn unless another replica holds the maintenance lock, and
// reports whether it ran.
func (s *Store) WithJobLock(ctx context.Context, fn func(context.Context) error) (bool, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, sqlTryLock, lockMaintain).Scan(&got); err != nil {
		return false, err
	}
	if !got {
		return false, nil
	}
	defer func() { _, _ = conn.Exec(context.WithoutCancel(ctx), sqlUnlock, lockMaintain) }()
	return true, fn(ctx)
}
