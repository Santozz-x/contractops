// Package executor drives an operation from RECEIVED to the moment its
// transaction is handed to the reconciler. It owns every side effect before
// and during the send; the reconciler owns everything after.
//
// Safety rules enforced here (docs/interfaces.md 9.2):
//   - the transaction hash, signed envelope, sequence and bounds are committed
//     to PostgreSQL (SIGNING -> SUBMITTED) BEFORE sendTransaction is called;
//   - an ambiguous send outcome never leads to a new transaction or a resend:
//     SUBMITTED -> PENDING_RECONCILIATION;
//   - only the exact stored envelope is re-sent, and only after a definitive
//     TRY_AGAIN_LATER answer, before max time;
//   - a new transaction is built only after a definitive tx_bad_seq answer
//     (SUBMITTED -> SIMULATING, attempt + 1);
//   - a worker that finds a SUBMITTED operation with no recorded send outcome
//     did not itself just commit it, so it cannot know whether it was sent:
//     it parks it for the reconciler instead of sending.
package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/args"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/signer"
	"contractops/internal/execution/simulator"
	"contractops/internal/execution/submitter"
	"contractops/internal/storage"
)

// Authorizer is an optional per-operation policy check run during VALIDATING.
// A non-nil error is a permanent refusal (FAILED, POLICY_DENIED).
type Authorizer func(ctx context.Context, op storage.Operation, dep registry.Deployment) error

// Deps are the collaborators of an Executor.
type Deps struct {
	UoW               storage.UnitOfWork
	Registry          registry.Registry
	Signer            signer.Signer
	Builder           builder.Builder
	Sequence          builder.SequenceSource
	Simulator         simulator.Simulator
	Submitter         submitter.Submitter
	Clock             clock.Clock
	NetworkPassphrase string
	// Authorize may be nil.
	Authorize Authorizer
}

// Config tunes the executor.
type Config struct {
	// Worker identifies this process in claims and events. Required.
	Worker string
	// Lease is the claim lease while an operation is being driven.
	Lease time.Duration
	// AccountLeaseTTL bounds how long a source account stays reserved while the
	// operation has not yet been sent.
	AccountLeaseTTL time.Duration
	// MaxAttempts is the number of transactions built for one operation
	// (bad-sequence retries included).
	MaxAttempts int
	// MaxResend is the number of sends of one stored envelope (TRY_AGAIN_LATER).
	MaxResend int
	// RetryDelay is the wait before a transient pre-send error is retried.
	RetryDelay time.Duration
	// ResendDelay is the base wait before re-sending after TRY_AGAIN_LATER (doubles each time).
	ResendDelay time.Duration
	// MaxPreSendAge is how long an operation may sit before SUBMITTED with
	// retryable errors before it fails (nothing was sent, so this is safe).
	MaxPreSendAge time.Duration
	// IdleSleep is how long Run waits when there is no work.
	IdleSleep time.Duration
}

func (c *Config) defaults() {
	if c.Lease <= 0 {
		c.Lease = 30 * time.Second
	}
	if c.AccountLeaseTTL <= 0 {
		c.AccountLeaseTTL = 2 * time.Minute
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.MaxResend <= 0 {
		c.MaxResend = 5
	}
	if c.RetryDelay <= 0 {
		c.RetryDelay = 2 * time.Second
	}
	if c.ResendDelay <= 0 {
		c.ResendDelay = 2 * time.Second
	}
	if c.MaxPreSendAge <= 0 {
		c.MaxPreSendAge = 5 * time.Minute
	}
	if c.IdleSleep <= 0 {
		c.IdleSleep = time.Second
	}
}

// Executor implements execution.Executor.
type Executor struct {
	d   Deps
	cfg Config
	log *slog.Logger
}

var _ execution.Executor = (*Executor)(nil)

// New validates the dependencies and returns an Executor.
func New(d Deps, cfg Config, log *slog.Logger) (*Executor, error) {
	if d.UoW == nil || d.Registry == nil || d.Signer == nil || d.Builder == nil || d.Sequence == nil ||
		d.Simulator == nil || d.Submitter == nil || d.Clock == nil || d.NetworkPassphrase == "" || cfg.Worker == "" {
		return nil, errors.New("executor: every dependency, the network passphrase and a worker id are required")
	}
	cfg.defaults()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Executor{d: d, cfg: cfg, log: log}, nil
}

// Send outcomes that leave work for the executor. ACCEPTED and DUPLICATE belong to the reconciler.
var claimOutcomes = []string{
	"",
	string(submitter.OutcomeTryAgainLater),
	string(submitter.OutcomeRejected),
	string(submitter.OutcomeAmbiguous),
}

// RunOnce implements execution.Executor.
func (e *Executor) RunOnce(ctx context.Context) (bool, error) {
	op, err := e.d.UoW.Repos().Operations().ClaimNext(ctx, storage.ClaimSpec{
		States: []operation.State{operation.Received, operation.Validating, operation.Simulating,
			operation.Signing, operation.Submitted},
		SendOutcomes: claimOutcomes,
		Worker:       e.cfg.Worker,
		Lease:        e.cfg.Lease,
		Now:          e.d.Clock.Now(),
	})
	if err != nil {
		return false, fmt.Errorf("executor: claim: %w", err)
	}
	if op == nil {
		return false, nil
	}
	return true, e.drive(ctx, *op)
}

// Run implements execution.Executor.
func (e *Executor) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		worked, err := e.RunOnce(ctx)
		if err != nil && ctx.Err() == nil {
			e.log.Error("executor iteration failed", "error", err.Error())
		}
		if !worked || err != nil {
			if e.d.Clock.Sleep(ctx, e.cfg.IdleSleep) != nil {
				return nil
			}
		}
	}
	return nil
}

func (e *Executor) actor() string { return "executor:" + e.cfg.Worker }

func (e *Executor) now() time.Time { return e.d.Clock.Now() }

// drive runs the operation until it has to wait or is no longer ours.
func (e *Executor) drive(ctx context.Context, op storage.Operation) error {
	justCommitted := false // true only right after THIS call committed SUBMITTED
	for i := 0; i < 16; i++ {
		if op.State.Terminal() {
			return nil
		}
		var (
			cont bool
			err  error
		)
		switch op.State {
		case operation.Received:
			cont, err = e.receive(ctx, op)
		case operation.Validating:
			cont, err = e.validate(ctx, op)
		case operation.Simulating:
			cont, justCommitted, err = e.simulateAndSign(ctx, op)
		case operation.Signing:
			// Only a crashed worker leaves an operation here, and nothing was sent.
			cont, err = false, e.fail(ctx, op, "SIGNING_INTERRUPTED", "the worker stopped between assembling and recording the signed transaction; nothing was sent")
		case operation.Submitted:
			cont, err = e.send(ctx, op, justCommitted)
			justCommitted = false
		default: // PENDING_RECONCILIATION: not ours
			return e.d.UoW.Repos().Operations().ReleaseClaim(ctx, op.ID, e.cfg.Worker)
		}
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
		next, err := e.d.UoW.Repos().Operations().Get(ctx, op.ID)
		if err != nil {
			return err
		}
		op = next
	}
	return nil
}

// fail moves op from its current state to FAILED. A concurrent change is not an error.
func (e *Executor) fail(ctx context.Context, op storage.Operation, code, detail string) error {
	return e.failWith(ctx, op, code, detail, "")
}

func (e *Executor) failWith(ctx context.Context, op storage.Operation, code, detail, resultXDR string) error {
	err := e.d.UoW.Repos().Operations().Transition(ctx, op.ID, op.State, operation.Failed, operation.Data{
		Actor: e.actor(), ReasonCode: code, Detail: truncate(detail, 480), ResultXDR: resultXDR})
	e.log.Info("operation failed", "operation", op.ID, "from", op.State, "reason", code)
	return ignoreConflict(err)
}

func ignoreConflict(err error) error {
	if errors.Is(err, operation.ErrStateConflict) {
		return nil
	}
	return err
}

func truncate(s string, n int) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) > n {
		return s[:n]
	}
	return s
}

// wait leaves op where it is and makes ClaimNext skip it for d. The claim
// lease is the retry timer, so it survives restarts and needs no goroutine.
func (e *Executor) wait(ctx context.Context, op storage.Operation, d time.Duration) error {
	_, err := e.d.UoW.Repos().Operations().ExtendLease(ctx, op.ID, e.cfg.Worker, d, e.now())
	return err
}

func (e *Executor) tooOld(op storage.Operation) bool {
	return e.now().Sub(op.CreatedAt) > e.cfg.MaxPreSendAge
}

// retryLater handles a transient pre-send error: wait, or give up when too old.
func (e *Executor) retryLater(ctx context.Context, op storage.Operation, code string, cause error) (bool, error) {
	if ctx.Err() != nil {
		return false, nil
	}
	e.log.Warn("transient error before send; will retry", "operation", op.ID, "state", op.State, "reason", code, "error", truncate(cause.Error(), 200))
	if e.tooOld(op) {
		return false, e.fail(ctx, op, code, "gave up after "+e.cfg.MaxPreSendAge.String()+": "+cause.Error())
	}
	return false, e.wait(ctx, op, e.cfg.RetryDelay)
}

func (e *Executor) receive(ctx context.Context, op storage.Operation) (bool, error) {
	err := e.d.UoW.Repos().Operations().Transition(ctx, op.ID, operation.Received, operation.Validating,
		operation.Data{Actor: e.actor(), ReasonCode: "CLAIMED"})
	if errors.Is(err, operation.ErrStateConflict) {
		return false, nil
	}
	return err == nil, err
}

func (e *Executor) validate(ctx context.Context, op storage.Operation) (bool, error) {
	dep, err := e.d.Registry.Resolve(ctx, op.Network, op.ContractName)
	if err != nil {
		return false, e.fail(ctx, op, "UNKNOWN_CONTRACT", err.Error())
	}
	if _, err := args.ParseArgs(op.Args); err != nil {
		return false, e.fail(ctx, op, "BAD_ARGS", err.Error())
	}
	account, err := e.d.Signer.PublicKey(ctx, op.KeyRef)
	if err != nil {
		if errors.Is(err, signer.ErrUnknownKey) {
			return false, e.fail(ctx, op, "UNKNOWN_KEY", "no signing key is configured for the requested key reference")
		}
		return false, e.fail(ctx, op, "SIGNER_ERROR", err.Error())
	}
	if e.d.Authorize != nil {
		if err := e.d.Authorize(ctx, op, dep); err != nil {
			return false, e.fail(ctx, op, "POLICY_DENIED", err.Error())
		}
	}
	// Reserve the account and pin the deployment in one database transaction.
	err = e.d.UoW.WithTx(ctx, func(ctx context.Context, r storage.Repos) error {
		if err := r.Leases().Acquire(ctx, account, op.ID, e.cfg.AccountLeaseTTL, e.now()); err != nil {
			return err
		}
		return r.Operations().Transition(ctx, op.ID, operation.Validating, operation.Simulating, operation.Data{
			Actor: e.actor(), ReasonCode: "VALIDATED",
			DeploymentID: dep.ID, ContractID: dep.ContractID, WasmHash: dep.WasmHash, SourceAccount: account})
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, storage.ErrLeaseHeld):
		if e.tooOld(op) {
			return false, e.fail(ctx, op, "ACCOUNT_BUSY", "the signing account stayed busy with another transaction")
		}
		return false, e.wait(ctx, op, e.cfg.RetryDelay)
	case errors.Is(err, operation.ErrStateConflict):
		return false, nil
	default:
		return false, err
	}
}

func pinned(op storage.Operation) registry.Deployment {
	return registry.Deployment{ID: op.DeploymentID, Network: op.Network, Name: op.ContractName,
		ContractID: op.ContractID, WasmHash: op.WasmHash}
}

func permanentSimulation(err error) (string, bool) {
	switch {
	case errors.Is(err, simulator.ErrSimulationFailed):
		return "SIMULATION_FAILED", true
	case errors.Is(err, simulator.ErrRestoreRequired):
		return "RESTORE_REQUIRED", true
	case errors.Is(err, simulator.ErrExtraSignerNeeded):
		return "EXTRA_SIGNER_NEEDED", true
	case errors.Is(err, simulator.ErrBadSimulation):
		return "BAD_SIMULATION", true
	}
	return "", false
}

// simulateAndSign performs SIMULATING -> SIGNING -> SUBMITTED in one call: the
// assembled transaction exists only in memory until the SUBMITTED commit (the
// schema forbids a transaction hash before it), so the two transitions cannot
// be split across separate steps without persisting an unsent hash.
func (e *Executor) simulateAndSign(ctx context.Context, op storage.Operation) (cont, committed bool, err error) {
	repos := e.d.UoW.Repos()
	if err := repos.Leases().Renew(ctx, op.SourceAccount, op.ID, e.cfg.AccountLeaseTTL, e.now()); err != nil {
		if errors.Is(err, storage.ErrLeaseNotHeld) {
			return false, false, e.fail(ctx, op, "ACCOUNT_LEASE_LOST", "the account reservation expired before the transaction was built")
		}
		return false, false, err
	}
	args, err := args.ParseArgs(op.Args)
	if err != nil {
		return false, false, e.fail(ctx, op, "BAD_ARGS", err.Error())
	}
	call := execution.Call{Network: op.Network, Deployment: pinned(op), Method: op.Method, Args: args,
		SourceKey: op.KeyRef, SourceAccount: op.SourceAccount}

	seq, err := e.d.Sequence.NextSequence(ctx, op.SourceAccount)
	if err != nil {
		c, e2 := e.retryLater(ctx, op, "RPC_UNAVAILABLE", err)
		return c, false, e2
	}
	unsigned, err := e.d.Builder.Build(ctx, call, seq)
	if err != nil {
		return false, false, e.fail(ctx, op, "BUILD_FAILED", err.Error())
	}
	sim, err := e.d.Simulator.Simulate(ctx, unsigned)
	if err != nil {
		if code, ok := permanentSimulation(err); ok {
			return false, false, e.fail(ctx, op, code, err.Error())
		}
		c, e2 := e.retryLater(ctx, op, "RPC_UNAVAILABLE", err)
		return c, false, e2
	}

	// Rule 6: the pinned deployment must still be the active one when we enter SIGNING.
	if cur, ok := e.d.Registry.Current().Lookup(op.Network, op.ContractName); !ok || cur.ID != op.DeploymentID {
		return false, false, e.fail(ctx, op, "REGISTRY_CHANGED", "the pinned deployment is no longer active; create a new operation")
	}
	if err := repos.Operations().Transition(ctx, op.ID, operation.Simulating, operation.Signing,
		operation.Data{Actor: e.actor(), ReasonCode: "ASSEMBLED"}); err != nil {
		return false, false, ignoreConflict(err)
	}
	signing := op
	signing.State = operation.Signing

	sig, err := e.d.Signer.Sign(ctx, signer.Request{Key: op.KeyRef, NetworkPassphrase: e.d.NetworkPassphrase,
		EnvelopeXDR: sim.Prepared.EnvelopeXDR, TxHash: sim.Prepared.TxHash, OperationID: op.ID})
	if err != nil {
		code := "SIGNER_ERROR"
		if errors.Is(err, signer.ErrPolicyRefused) {
			code = "SIGNER_REFUSED"
		}
		return false, false, e.fail(ctx, signing, code, err.Error())
	}
	signed, err := attachSignature(sim.Prepared.EnvelopeXDR, sig)
	if err != nil {
		return false, false, e.fail(ctx, signing, "SIGNER_ERROR", err.Error())
	}
	err = repos.Operations().Transition(ctx, op.ID, operation.Signing, operation.Submitted, operation.Data{
		Actor: e.actor(), ReasonCode: "SIGNED",
		TxHash: sim.Prepared.TxHash, SignedEnvelopeXDR: signed, Sequence: sim.Prepared.Sequence,
		MaxTime: sim.Prepared.MaxTime, MaxLedger: sim.Prepared.MaxLedger, SubmittedAfterLedger: sim.LatestLedger})
	if err != nil {
		return false, false, ignoreConflict(err)
	}
	return true, true, nil
}
