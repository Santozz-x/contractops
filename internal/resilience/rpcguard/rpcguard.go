// Package rpcguard wraps the RPC-facing ports of the execution engine with
// retry and circuit breaking.
//
// The asymmetry is the point:
//   - read-only calls (sequence lookup, simulation, transaction lookup) are
//     retried with back-off, each attempt going through the breaker;
//   - the send is never retried here. An ambiguous send counts as an endpoint
//     failure for the breaker, but the outcome stays AMBIGUOUS and the executor
//     parks the operation for the reconciler;
//   - an open breaker before a send means nothing was sent, so it is reported
//     as TRY_AGAIN_LATER (definitive, not queued), never as a failure of an
//     operation that is already SUBMITTED or PENDING_RECONCILIATION.
package rpcguard

import (
	"context"
	"errors"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"

	"contractops/internal/execution"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/reconciler"
	"contractops/internal/execution/simulator"
	"contractops/internal/execution/submitter"
	"contractops/internal/resilience/circuitbreaker"
	"contractops/internal/resilience/retry"
)

// Classify says what a failed RPC call means. Anything that is not clearly a
// verdict about the request (a simulation error, a cancelled context, an open
// breaker) is treated as a transport problem worth retrying.
func Classify(err error) retry.Class {
	switch {
	case err == nil:
		return retry.Permanent
	case errors.Is(err, context.Canceled),
		errors.Is(err, circuitbreaker.ErrOpen),
		errors.Is(err, simulator.ErrSimulationFailed),
		errors.Is(err, simulator.ErrRestoreRequired),
		errors.Is(err, simulator.ErrExtraSignerNeeded),
		errors.Is(err, simulator.ErrBadSimulation),
		errors.Is(err, submitter.ErrHashMismatch):
		return retry.Permanent
	}
	return retry.Retryable
}

// CountsAsEndpointFailure is the breaker's view: only transport-level problems
// say something about the node.
func CountsAsEndpointFailure(err error) bool { return Classify(err) == retry.Retryable }

// Guard combines one retrier with one breaker (one breaker per RPC endpoint).
type Guard struct {
	Retrier retry.Retrier
	Breaker *circuitbreaker.Breaker
}

// Read runs a read-only call: retried, each attempt through the breaker.
// ErrOpen is returned at once (no waiting for a breaker that stays open for
// longer than any sensible retry): callers wait on their own schedule.
func (g Guard) Read(ctx context.Context, fn func(context.Context) error) error {
	r := g.Retrier
	r.Classify = Classify
	return r.Do(ctx, func(ctx context.Context) error { return g.Breaker.Do(ctx, fn) })
}

// Sequence guards a builder.SequenceSource.
type Sequence struct {
	Inner builder.SequenceSource
	G     Guard
}

var _ builder.SequenceSource = Sequence{}

// NextSequence implements builder.SequenceSource.
func (s Sequence) NextSequence(ctx context.Context, account string) (n int64, err error) {
	err = s.G.Read(ctx, func(ctx context.Context) error {
		var e error
		n, e = s.Inner.NextSequence(ctx, account)
		return e
	})
	return n, err
}

// Simulator guards a simulator.Simulator.
type Simulator struct {
	Inner simulator.Simulator
	G     Guard
}

var _ simulator.Simulator = Simulator{}

// Simulate implements simulator.Simulator.
func (s Simulator) Simulate(ctx context.Context, u builder.Unsigned) (res simulator.Result, err error) {
	err = s.G.Read(ctx, func(ctx context.Context) error {
		var e error
		res, e = s.Inner.Simulate(ctx, u)
		return e
	})
	return res, err
}

// Lookup guards the reconciler's getTransaction port.
type Lookup struct {
	Inner reconciler.RPC
	G     Guard
}

var _ reconciler.RPC = Lookup{}

// GetTransaction implements reconciler.RPC.
func (l Lookup) GetTransaction(ctx context.Context, req protocol.GetTransactionRequest) (resp protocol.GetTransactionResponse, err error) {
	err = l.G.Read(ctx, func(ctx context.Context) error {
		var e error
		resp, e = l.Inner.GetTransaction(ctx, req)
		return e
	})
	return resp, err
}

// Submitter guards a submitter.Submitter with a breaker only: no retries.
type Submitter struct {
	Inner   submitter.Submitter
	Breaker *circuitbreaker.Breaker
}

var _ submitter.Submitter = Submitter{}

// errAmbiguous marks an ambiguous send for the breaker's accounting only.
var errAmbiguous = errors.New("rpcguard: send outcome unknown")

// Submit implements submitter.Submitter. It makes at most one call to the node.
func (s Submitter) Submit(ctx context.Context, tx execution.SignedTx) (submitter.Result, error) {
	var (
		res  submitter.Result
		serr error
	)
	err := s.Breaker.Do(ctx, func(ctx context.Context) error {
		res, serr = s.Inner.Submit(ctx, tx)
		if serr == nil && res.Outcome == submitter.OutcomeAmbiguous {
			return errAmbiguous // the node is not answering properly: tell the breaker
		}
		return nil
	})
	switch {
	case errors.Is(err, circuitbreaker.ErrOpen):
		// Nothing was sent. This is the one case where "try again" is literally true.
		return submitter.Result{Outcome: submitter.OutcomeTryAgainLater, TxHash: tx.TxHash}, nil
	case err != nil && !errors.Is(err, errAmbiguous):
		return res, err
	}
	return res, serr
}
