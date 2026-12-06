// Package storage declares the persistence interfaces ContractOps depends on.
// Implementations live in internal/storage/postgres. PostgreSQL is the source
// of truth; nothing here is a cache.
package storage

import (
	"context"
	"errors"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/resilience/idempotency"
)

// UnitOfWork runs several repository calls in one database transaction.
type UnitOfWork interface {
	// WithTx runs fn in one transaction (READ COMMITTED plus explicit row
	// locks and compare-and-swap). It rolls back when fn returns an error or
	// panics, and commits otherwise.
	WithTx(ctx context.Context, fn func(ctx context.Context, r Repos) error) error
	// Repos returns a non-transactional handle (each call is its own statement).
	Repos() Repos
}

// Repos groups the repositories. Handles obtained inside WithTx share the transaction.
type Repos interface {
	Operations() OperationRepo
	Deployments() DeploymentRepo
	Leases() AccountLeaseRepo
	Audit() AuditRepo
	Idempotency() idempotency.Store
}

// DeploymentRepo persists registry deployments.
type DeploymentRepo interface {
	// Activate inserts the new row, supersedes the old active row and bumps
	// registry_revisions. Call it inside WithTx together with the audit append.
	// It fails with ErrStaleRevision when c.BaseRevision is not the current revision.
	Activate(ctx context.Context, c registry.Candidate, now time.Time) (registry.Activation, error)
	// LoadActive returns all ACTIVE deployments and the revision, from one snapshot.
	LoadActive(ctx context.Context) (registry.View, error)
	// CurrentRevision returns registry_revisions.revision.
	CurrentRevision(ctx context.Context) (int64, error)
	// History returns every deployment of (network, name), newest first.
	History(ctx context.Context, network, name string) ([]registry.Deployment, error)
}

// AuditEvent is one append-only audit record. Details must never hold secrets.
type AuditEvent struct {
	Actor       string
	Action      string
	EntityType  string
	EntityID    string
	Principal   string
	OperationID string
	Details     map[string]any
}

// AuditRepo is append-only: there is deliberately no update or delete method.
type AuditRepo interface {
	Append(ctx context.Context, e AuditEvent) error
}

// Locker takes cluster-wide singleton locks (PostgreSQL advisory locks).
type Locker interface {
	// TryLock tries to take the named lock without blocking. It returns
	// (nil, false, nil) when someone else holds it. pingEvery is how often the
	// holder verifies that its lock-bearing connection is still alive.
	TryLock(ctx context.Context, name string, pingEvery time.Duration) (Lease, bool, error)
}

// Lease is a held lock.
type Lease interface {
	// Lost is closed when the lock may no longer be held (connection died).
	Lost() <-chan struct{}
	// Release gives the lock up. Safe to call more than once.
	Release(ctx context.Context) error
}

// Errors common to the storage layer.
var (
	// ErrStaleRevision is returned by DeploymentRepo.Activate on a revision mismatch.
	ErrStaleRevision = registry.ErrStaleCandidate
	// ErrNotFound is returned when a row does not exist.
	ErrNotFound = errors.New("storage: not found")
	// ErrIllegalState maps SQLSTATE CO001 (illegal operation state transition).
	ErrIllegalState = errors.New("storage: illegal state transition")
	// ErrWriteOnce maps SQLSTATE CO002 (write-once column changed).
	ErrWriteOnce = errors.New("storage: write-once column violated")
	// ErrImmutable maps SQLSTATE CO003 (immutable row or column modified).
	ErrImmutable = errors.New("storage: immutable data modified")
	// ErrAppendOnly maps SQLSTATE CO004 (append-only table).
	ErrAppendOnly = errors.New("storage: append-only table")
)
