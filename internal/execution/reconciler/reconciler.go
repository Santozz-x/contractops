package reconciler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"contractops/internal/clock"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/submitter"
	"contractops/internal/storage"
)

// Config tunes the reconciliation loop.
type Config struct {
	// Worker identifies this process in claims and events.
	Worker string
	// PollInterval is how long an unresolved operation is left alone before it is
	// looked at again. It is implemented with the claim lease: after a PENDING
	// verdict the claim is simply not released, so ClaimNext skips the row until
	// the lease runs out. No hot loop, and no in-memory timer to lose on restart.
	PollInterval time.Duration
	// ConfirmDeadline is how long an accepted transaction may stay SUBMITTED
	// without being found before it is handed to PENDING_RECONCILIATION.
	ConfirmDeadline time.Duration
	// IdleSleep is how long Run waits when there is nothing to claim.
	IdleSleep time.Duration
}

func (c *Config) defaults() {
	if c.Worker == "" {
		c.Worker = "reconciler"
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 3 * time.Second
	}
	if c.ConfirmDeadline <= 0 {
		c.ConfirmDeadline = time.Minute
	}
	if c.IdleSleep <= 0 {
		c.IdleSleep = time.Second
	}
}

// Reconciler resolves operations whose transaction was (or may have been) sent.
// It never builds, signs or sends: it only reads the chain and moves the
// operation to a terminal state when the chain gives a definitive answer.
type Reconciler struct {
	uow     storage.UnitOfWork
	checker interface {
		Check(ctx context.Context, rec Record) (Verdict, Detail, error)
	}
	clk clock.Clock
	cfg Config
	log *slog.Logger
}

// New returns a Reconciler.
func New(uow storage.UnitOfWork, checker *Checker, clk clock.Clock, cfg Config, log *slog.Logger) *Reconciler {
	cfg.defaults()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Reconciler{uow: uow, checker: checker, clk: clk, cfg: cfg, log: log}
}

// ReconcileOnce claims at most one unresolved operation and looks at it once.
// It reports whether something was claimed. A transport error talking to the
// RPC never fails an operation: the claim stays, and the row is retried after PollInterval.
func (r *Reconciler) ReconcileOnce(ctx context.Context) (bool, error) {
	ops := r.uow.Repos().Operations()
	now := r.clk.Now()
	// Accepted but not yet seen on chain, and everything already parked.
	for _, spec := range []storage.ClaimSpec{
		{States: []operation.State{operation.PendingReconciliation}},
		{States: []operation.State{operation.Submitted}, SendOutcomes: []string{string(submitter.OutcomeAccepted), string(submitter.OutcomeDuplicate)}},
	} {
		spec.Worker, spec.Lease, spec.Now = r.cfg.Worker, r.cfg.PollInterval, now
		op, err := ops.ClaimNext(ctx, spec)
		if err != nil {
			return false, fmt.Errorf("reconciler: claim: %w", err)
		}
		if op != nil {
			return true, r.Apply(ctx, *op)
		}
	}
	return false, nil
}

// Apply looks at one claimed operation and applies the verdict. It is exported
// so tests (and an operator tool) can drive a specific operation.
func (r *Reconciler) Apply(ctx context.Context, op storage.Operation) error {
	if op.State != operation.Submitted && op.State != operation.PendingReconciliation {
		return ErrNotClaimed
	}
	if op.TxHash == "" {
		// Cannot happen (the schema forbids it); never guess.
		return fmt.Errorf("reconciler: operation %s in %s has no transaction hash", op.ID, op.State)
	}
	verdict, det, err := r.checker.Check(ctx, Record{
		OperationID: op.ID, TxHash: op.TxHash, MaxTime: op.MaxTime, MaxLedger: op.MaxLedger,
		SubmittedAfterLedger: op.SubmittedAfterLedger,
	})
	if err != nil {
		r.log.Warn("reconcile lookup failed; will retry", "operation", op.ID, "error", err.Error())
		return nil // the claim lease is the retry delay
	}
	actor := "reconciler:" + r.cfg.Worker
	ops := r.uow.Repos().Operations()

	var to operation.State
	switch verdict {
	case VerdictConfirmed:
		to = operation.Confirmed
	case VerdictFailed:
		to = operation.Failed
	case VerdictExpired:
		to = operation.Expired
	case VerdictPending:
		if op.State == operation.Submitted && r.clk.Now().Sub(op.StateEnteredAt) >= r.cfg.ConfirmDeadline {
			err := ops.Transition(ctx, op.ID, operation.Submitted, operation.PendingReconciliation, operation.Data{
				Actor: actor, ReasonCode: "CONFIRM_DEADLINE", Detail: "accepted by the node but not seen on chain within the deadline"})
			return ignoreConflict(err)
		}
		return nil
	default:
		return fmt.Errorf("reconciler: unknown verdict %q", verdict)
	}
	data := operation.Data{Actor: actor, ReasonCode: det.Reason, Detail: det.Message}
	if to == operation.Confirmed || to == operation.Failed {
		data.ResultXDR = det.ResultXDR
	}
	if err := ops.Transition(ctx, op.ID, op.State, to, data); err != nil {
		return ignoreConflict(err)
	}
	r.log.Info("operation resolved", "operation", op.ID, "state", to, "reason", det.Reason, "ledger", det.Ledger)
	return nil
}

// ignoreConflict: another worker moved the operation first, which is fine.
func ignoreConflict(err error) error {
	if errors.Is(err, operation.ErrStateConflict) {
		return nil
	}
	return err
}

// Run loops until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		worked, err := r.ReconcileOnce(ctx)
		if err != nil && ctx.Err() == nil {
			r.log.Error("reconcile iteration failed", "error", err.Error())
		}
		if !worked || err != nil {
			if serr := r.clk.Sleep(ctx, r.cfg.IdleSleep); serr != nil {
				return nil
			}
		}
	}
	return nil
}
