package executor

import (
	"context"
	"errors"
	"time"

	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/execution"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/submitter"
	"contractops/internal/storage"
)

func attachSignature(unsignedXDR string, sig xdr.DecoratedSignature) (string, error) {
	g, err := txnbuild.TransactionFromXDR(unsignedXDR)
	if err != nil {
		return "", errors.New("executor: cannot decode the assembled envelope")
	}
	tx, ok := g.Transaction()
	if !ok {
		return "", errors.New("executor: the assembled envelope is not a plain transaction")
	}
	signed, err := tx.AddSignatureDecorated(sig)
	if err != nil {
		return "", errors.New("executor: cannot attach the signature")
	}
	return signed.Base64()
}

// send handles an operation in SUBMITTED that the executor owns.
func (e *Executor) send(ctx context.Context, op storage.Operation, justCommitted bool) (bool, error) {
	switch submitter.Outcome(op.SendOutcome) {
	case "":
		if !justCommitted {
			// Another (dead) worker committed this and never recorded a send result.
			// It may or may not have reached the node: never send blind.
			return false, e.park(ctx, op, "SEND_STATE_UNKNOWN",
				"the worker stopped after committing the transaction and before recording the send result")
		}
	case submitter.OutcomeAmbiguous:
		return false, e.park(ctx, op, "SEND_AMBIGUOUS", "the earlier send outcome was ambiguous")
	case submitter.OutcomeRejected:
		return e.rejected(ctx, op, e.storedErrorXDR(ctx, op))
	case submitter.OutcomeTryAgainLater:
		if e.now().Unix() > op.MaxTime || op.SendCount >= e.cfg.MaxResend {
			return false, e.fail(ctx, op, "SEND_NOT_ACCEPTED",
				"the node kept answering TRY_AGAIN_LATER; the transaction was never queued")
		}
	default: // ACCEPTED / DUPLICATE: the reconciler's
		return false, e.d.UoW.Repos().Operations().ReleaseClaim(ctx, op.ID, e.cfg.Worker)
	}
	return e.doSend(ctx, op)
}

// persistCtx outlives a cancelled request so that the outcome of a send that
// already happened is never lost.
func persistCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
}

func (e *Executor) doSend(ctx context.Context, op storage.Operation) (bool, error) {
	repos := e.d.UoW.Repos()
	// Keep the claim for the duration of the call, and stop if it was lost.
	held, err := repos.Operations().ExtendLease(ctx, op.ID, e.cfg.Worker, e.cfg.Lease, e.now())
	if err != nil || !held {
		return false, err
	}
	tx := execution.SignedTx{
		PreparedTx: execution.PreparedTx{EnvelopeXDR: "", TxHash: op.TxHash, SourceAccount: op.SourceAccount,
			Sequence: op.Sequence, MaxTime: op.MaxTime, MaxLedger: op.MaxLedger},
		SignedEnvelopeXDR: op.SignedEnvelopeXDR,
	}
	res, serr := e.d.Submitter.Submit(ctx, tx)

	pctx, cancel := persistCtx(ctx)
	defer cancel()
	reason := ""
	if serr != nil { // the node answered with a different hash: we cannot trust anything about the outcome
		res.Outcome = submitter.OutcomeAmbiguous
		reason = "SEND_HASH_MISMATCH"
	}
	if err := repos.Operations().RecordSend(pctx, op.ID, op.Attempt, storage.SendRecord{
		Outcome: string(res.Outcome), ErrorXDR: res.ErrorResultXDR, At: e.now()}); err != nil {
		return false, err
	}
	e.log.Info("transaction sent", "operation", op.ID, "attempt", op.Attempt, "tx_hash", op.TxHash, "outcome", res.Outcome)

	switch res.Outcome {
	case submitter.OutcomeAccepted, submitter.OutcomeDuplicate:
		return false, repos.Operations().ReleaseClaim(pctx, op.ID, e.cfg.Worker)
	case submitter.OutcomeTryAgainLater:
		delay := e.cfg.ResendDelay << min(op.SendCount, 4)
		return false, e.wait(pctx, op, delay)
	case submitter.OutcomeRejected:
		return e.rejected(pctx, op, res.ErrorResultXDR)
	default: // ambiguous
		if reason == "" {
			reason = "SEND_AMBIGUOUS"
		}
		return false, e.park(pctx, op, reason, "the send outcome is unknown; resolving by looking the transaction up, never by sending again")
	}
}

// park hands a possibly-sent transaction to the reconciler.
func (e *Executor) park(ctx context.Context, op storage.Operation, code, detail string) error {
	repos := e.d.UoW.Repos()
	err := repos.Operations().Transition(ctx, op.ID, operation.Submitted, operation.PendingReconciliation,
		operation.Data{Actor: e.actor(), ReasonCode: code, Detail: detail})
	if err = ignoreConflict(err); err != nil {
		return err
	}
	return repos.Operations().ReleaseClaim(ctx, op.ID, e.cfg.Worker)
}

// rejected handles a definitive sendTransaction ERROR: the transaction was not queued.
func (e *Executor) rejected(ctx context.Context, op storage.Operation, errXDR string) (bool, error) {
	code := submitter.ResultCode(errXDR)
	if submitter.IsBadSeq(errXDR) && op.Attempt < e.cfg.MaxAttempts {
		err := e.d.UoW.Repos().Operations().Transition(ctx, op.ID, operation.Submitted, operation.Simulating,
			operation.Data{Actor: e.actor(), ReasonCode: "BAD_SEQUENCE", Detail: "rebuilding with a fresh sequence number; the previous transaction was not queued"})
		if errors.Is(err, operation.ErrStateConflict) {
			return false, nil
		}
		return err == nil, err
	}
	return false, e.failWith(ctx, op, "SEND_REJECTED", "the node refused the transaction: "+code, errXDR)
}

// storedErrorXDR reads the error result recorded for the current attempt (crash recovery path).
func (e *Executor) storedErrorXDR(ctx context.Context, op storage.Operation) string {
	attempts, err := e.d.UoW.Repos().Operations().Attempts(ctx, op.ID)
	if err != nil {
		return ""
	}
	for _, a := range attempts {
		if a.AttemptNo == op.Attempt {
			return a.SendErrorXDR
		}
	}
	return ""
}
