package storage

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"contractops/internal/execution/operation"
	"contractops/internal/security"
)

// NewOperation is the request to create an operation. Everything here is
// decided by the server side (API/policy), never by the model or caller:
// KeyRef is chosen by policy and is a logical name.
type NewOperation struct {
	Principal      string
	IdempotencyKey string
	Network        string
	ContractName   string
	Method         string
	// Args is the typed JSON argument list (see execution/builder).
	Args   json.RawMessage
	KeyRef security.KeyRef
	// Actor is recorded on the creation event (for example "api").
	Actor string
}

// Operation is one row of operations, with the send state of its current attempt.
type Operation struct {
	ID             string
	Principal      string
	IdempotencyKey string
	State          operation.State
	Network        string
	ContractName   string
	Method         string
	Args           json.RawMessage
	KeyRef         security.KeyRef
	Attempt        int

	DeploymentID string
	ContractID   string
	WasmHash     string

	SourceAccount        string
	TxHash               string
	SignedEnvelopeXDR    string
	Sequence             int64
	MaxTime              int64
	MaxLedger            uint32
	SubmittedAfterLedger uint32

	ResultXDR   string
	ErrorCode   string
	ErrorDetail string

	LeasedBy   string
	LeaseUntil *time.Time

	CreatedAt      time.Time
	UpdatedAt      time.Time
	StateEnteredAt time.Time
	CompletedAt    *time.Time

	// From the current attempt row (empty/zero before the first send).
	SendOutcome string
	SendCount   int
	LastSentAt  *time.Time
}

// Pinned reports whether the deployment has been pinned.
func (o Operation) Pinned() bool { return o.DeploymentID != "" }

// ClaimSpec describes which work a claimer wants.
type ClaimSpec struct {
	States []operation.State
	// SendOutcomes, when non-empty, restricts to operations whose current attempt has
	// one of these outcomes. The empty string stands for "never sent".
	SendOutcomes []string
	Worker       string
	Lease        time.Duration
	// Now is the claimer's clock; a lease is free when lease_until <= Now.
	Now time.Time
}

// ListFilter selects operations for listing.
type ListFilter struct {
	Principal string
	States    []operation.State
	Limit     int
}

// SendRecord is the outcome of one sendTransaction call.
type SendRecord struct {
	Outcome  string // submitter.Outcome value
	ErrorXDR string
	At       time.Time
}

// Attempt is one transmitted transaction of an operation.
type Attempt struct {
	OperationID       string
	AttemptNo         int
	SourceAccount     string
	TxHash            string
	SignedEnvelopeXDR string
	Sequence          int64
	MaxTime           int64
	MaxLedger         uint32
	SendOutcome       string
	SendErrorXDR      string
	SendCount         int
	CreatedAt         time.Time
	LastSentAt        *time.Time
}

// OperationRepo persists operations and their transitions.
type OperationRepo interface {
	// Create inserts the operation in state RECEIVED together with its creation event.
	Create(ctx context.Context, op NewOperation) (Operation, error)
	Get(ctx context.Context, id string) (Operation, error)
	// FindByTxHash returns the operation that has (or had, in an earlier attempt) a
	// transaction with this hash, and the attempt number that carried it.
	// It returns operation.ErrNotFound when no operation matches.
	FindByTxHash(ctx context.Context, hash string) (Operation, int, error)
	// Transition is a compare-and-swap: it applies the move only if the row is
	// in `from`, writes the operation_events row in the same statement, and
	// returns operation.ErrStateConflict otherwise. Moves outside the state
	// machine fail with operation.ErrIllegalTransition (checked in Go and again
	// by a database trigger).
	Transition(ctx context.Context, id string, from, to operation.State, d operation.Data) error
	// ClaimNext leases the oldest runnable operation (FOR UPDATE SKIP LOCKED).
	// It returns (nil, nil) when nothing is available.
	ClaimNext(ctx context.Context, spec ClaimSpec) (*Operation, error)
	// ExtendLease renews a claim held by worker. It reports false if the claim was lost.
	ExtendLease(ctx context.Context, id, worker string, lease time.Duration, now time.Time) (bool, error)
	// ReleaseClaim gives the claim up (no-op for terminal operations).
	ReleaseClaim(ctx context.Context, id, worker string) error
	// RecordSend stores the outcome of one sendTransaction for the current attempt
	// (a column update, not a state transition).
	RecordSend(ctx context.Context, id string, attempt int, rec SendRecord) error
	Attempts(ctx context.Context, id string) ([]Attempt, error)
	ListStale(ctx context.Context, state operation.State, olderThan time.Time, limit int) ([]Operation, error)
	List(ctx context.Context, f ListFilter) ([]Operation, error)
	// Events returns the transition log of an operation, oldest first.
	Events(ctx context.Context, id string) ([]OperationEvent, error)
	// CountByState returns how many operations are in each state (states with none are absent).
	CountByState(ctx context.Context) (map[operation.State]int, error)
}

// OperationEvent is one row of the transition log.
type OperationEvent struct {
	ID         int64
	From       operation.State // empty for the creation event
	To         operation.State
	Attempt    int
	ReasonCode string
	Detail     string
	Actor      string
	OccurredAt time.Time
}

// AccountLeaseRepo serialises transactions per source account (sequence numbers).
type AccountLeaseRepo interface {
	// Acquire succeeds iff no live lease exists for the account, or the caller
	// already holds it. An expired lease is taken over only when its holder is
	// still before SUBMITTED; a lease of an unresolved transaction is never taken over.
	Acquire(ctx context.Context, account, operationID string, ttl time.Duration, now time.Time) error
	// Release drops the lease held by operationID. Terminal transitions drop it automatically.
	Release(ctx context.Context, account, operationID string) error
	// Renew extends a held lease; ErrLeaseNotHeld if operationID does not hold it.
	Renew(ctx context.Context, account, operationID string, ttl time.Duration, now time.Time) error
}

// Lease errors.
var (
	ErrLeaseHeld    = errors.New("storage: account lease is held by another operation")
	ErrLeaseNotHeld = errors.New("storage: account lease is not held by this operation")
)
