// Package recovery reports what a restarted process inherits. It does not
// repair anything itself: recovery is built into the claim protocol (an
// operation whose worker died becomes claimable when its claim lease runs out,
// and the executor/reconciler decide from the persisted state; see
// docs/interfaces.md 5.5). This package makes that visible at start-up and in
// the system endpoint.
package recovery

import (
	"context"
	"time"

	"contractops/internal/clock"
	"contractops/internal/execution/operation"
	"contractops/internal/storage"
)

// Report is a snapshot of the work in flight.
type Report struct {
	ByState map[operation.State]int
	// InFlight counts every non-terminal operation.
	InFlight int
	// OldestPending is the age of the oldest PENDING_RECONCILIATION operation (0 if none).
	OldestPending time.Duration
	// NeedsAttention is true when something has been waiting for the reconciler longer than the threshold.
	NeedsAttention bool
}

// Inspect builds a Report. attention is how long an operation may wait in
// PENDING_RECONCILIATION before it is flagged.
func Inspect(ctx context.Context, uow storage.UnitOfWork, clk clock.Clock, attention time.Duration) (Report, error) {
	ops := uow.Repos().Operations()
	counts, err := ops.CountByState(ctx)
	if err != nil {
		return Report{}, err
	}
	rep := Report{ByState: counts}
	for st, n := range counts {
		if !st.Terminal() {
			rep.InFlight += n
		}
	}
	if counts[operation.PendingReconciliation] > 0 {
		stale, err := ops.ListStale(ctx, operation.PendingReconciliation, clk.Now().Add(time.Second), 1)
		if err != nil {
			return Report{}, err
		}
		if len(stale) > 0 {
			rep.OldestPending = clk.Now().Sub(stale[0].StateEnteredAt)
			rep.NeedsAttention = attention > 0 && rep.OldestPending > attention
		}
	}
	return rep, nil
}
