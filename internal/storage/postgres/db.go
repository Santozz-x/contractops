// Package postgres implements internal/storage on PostgreSQL via pgx.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"contractops/internal/resilience/idempotency"
	"contractops/internal/storage"
)

// querier is what both *pgxpool.Pool and pgx.Tx provide.
type querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	// Begin starts a transaction (pool) or a savepoint (already inside one).
	Begin(ctx context.Context) (pgx.Tx, error)
}

// inTx runs fn atomically. Inside WithTx it uses a savepoint, so it composes.
func inTx(ctx context.Context, q querier, fn func(tx pgx.Tx) error) error {
	tx, err := q.Begin(ctx)
	if err != nil {
		return mapError(err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	return mapError(tx.Commit(ctx))
}

// Options tunes the connection pool.
type Options struct {
	MaxConns          int32
	MinConns          int32
	ConnectTimeout    time.Duration
	HealthCheckPeriod time.Duration
}

// DB is the PostgreSQL-backed storage. It implements storage.UnitOfWork.
type DB struct {
	pool *pgxpool.Pool
}

var (
	_ storage.UnitOfWork = (*DB)(nil)
	_ storage.Locker     = (*DB)(nil)
)

// Open connects and verifies the connection. The URL is a secret: errors from
// here never include it.
func Open(ctx context.Context, databaseURL string, opt Options) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("storage: database URL is not valid")
	}
	if opt.MaxConns > 0 {
		cfg.MaxConns = opt.MaxConns
	}
	if opt.MinConns > 0 {
		cfg.MinConns = opt.MinConns
	}
	if opt.HealthCheckPeriod > 0 {
		cfg.HealthCheckPeriod = opt.HealthCheckPeriod
	}
	timeout := opt.ConnectTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	cfg.ConnConfig.ConnectTimeout = timeout
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("storage: cannot create connection pool")
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("storage: database is unreachable: %s", sanitize(err))
	}
	return &DB{pool: pool}, nil
}

// Close releases the pool.
func (d *DB) Close() { d.pool.Close() }

// Ping checks connectivity.
func (d *DB) Ping(ctx context.Context) error { return d.pool.Ping(ctx) }

// Pool exposes the pool to sibling packages inside this module (migrations, tests).
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

// WithTx implements storage.UnitOfWork.
func (d *DB) WithTx(ctx context.Context, fn func(ctx context.Context, r storage.Repos) error) (err error) {
	tx, err := d.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return mapError(err)
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()
	if err = fn(ctx, newRepos(tx)); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return mapError(err)
	}
	return nil
}

// Repos implements storage.UnitOfWork.
func (d *DB) Repos() storage.Repos { return newRepos(d.pool) }

type repos struct{ q querier }

func newRepos(q querier) *repos { return &repos{q: q} }

func (r *repos) Operations() storage.OperationRepo   { return &operationRepo{q: r.q} }
func (r *repos) Leases() storage.AccountLeaseRepo    { return &leaseRepo{q: r.q} }
func (r *repos) Deployments() storage.DeploymentRepo { return &deploymentRepo{q: r.q} }
func (r *repos) Audit() storage.AuditRepo            { return &auditRepo{q: r.q} }
func (r *repos) Idempotency() idempotency.Store      { return &idempotencyRepo{q: r.q} }

// mapError converts the custom SQLSTATE values raised by the guard triggers
// into sentinel errors. Other errors pass through unchanged.
func mapError(err error) error {
	if err == nil {
		return nil
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "CO001":
			return fmt.Errorf("%w: %s", storage.ErrIllegalState, pg.Message)
		case "CO002":
			return fmt.Errorf("%w: %s", storage.ErrWriteOnce, pg.Message)
		case "CO003":
			return fmt.Errorf("%w: %s", storage.ErrImmutable, pg.Message)
		case "CO004":
			return fmt.Errorf("%w: %s", storage.ErrAppendOnly, pg.Message)
		}
	}
	return err
}

// sanitize keeps the error category but drops anything that could carry the
// connection string.
func sanitize(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return "server error " + pg.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) {
		return "canceled"
	}
	return "connection failed"
}
