// Package reconciler decides what became of a transaction that was sent (or
// may have been sent). It only reads: it never builds, signs or sends.
package reconciler

import (
	"context"
	"errors"
	"fmt"
	"time"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Verdict is the result of one lookup.
type Verdict string

const (
	// VerdictConfirmed: getTransaction SUCCESS.
	VerdictConfirmed Verdict = "CONFIRMED"
	// VerdictFailed: included and failed on chain (the fee was charged).
	VerdictFailed Verdict = "FAILED"
	// VerdictExpired: NOT_FOUND and provably unable to be included any more.
	VerdictExpired Verdict = "EXPIRED"
	// VerdictPending: cannot decide yet.
	VerdictPending Verdict = "PENDING"
)

// Record is what Check needs to know about a transaction.
type Record struct {
	OperationID string
	TxHash      string
	// MaxTime and MaxLedger are the bounds persisted with the transaction.
	MaxTime   int64
	MaxLedger uint32
	// SubmittedAfterLedger is the latest ledger known when the transaction was
	// built/sent (0 = unknown), used for the RPC retention check.
	SubmittedAfterLedger uint32
}

// Detail explains a verdict.
type Detail struct {
	Reason    string
	ResultXDR string
	Ledger    uint32
	Message   string
}

// RPC is the part of the Soroban RPC client the checker uses.
type RPC interface {
	GetTransaction(ctx context.Context, req protocol.GetTransactionRequest) (protocol.GetTransactionResponse, error)
}

// Checker looks a transaction up once.
type Checker struct {
	rpc RPC
	// Guard is added to MaxTime before NOT_FOUND may prove expiry (ledger close
	// time granularity plus RPC lag). Default 10s.
	guard time.Duration
}

// NewChecker returns a Checker. guard <= 0 means 10 seconds.
func NewChecker(rpc RPC, guard time.Duration) *Checker {
	if guard <= 0 {
		guard = 10 * time.Second
	}
	return &Checker{rpc: rpc, guard: guard}
}

// Reason codes.
const (
	ReasonOnChainSuccess   = "ON_CHAIN_SUCCESS"
	ReasonOnChainFailed    = "ON_CHAIN_FAILED"
	ReasonExpired          = "TX_EXPIRED"
	ReasonNotFoundYet      = "NOT_FOUND_YET"
	ReasonRetentionUnknown = "RETENTION_WINDOW_PASSED"
	ReasonUnknownStatus    = "UNKNOWN_STATUS"
)

// Check implements the rules of docs/interfaces.md 5.4. A transport error is
// returned as an error: the verdict is simply "not yet known".
func (c *Checker) Check(ctx context.Context, rec Record) (Verdict, Detail, error) {
	resp, err := c.rpc.GetTransaction(ctx, protocol.GetTransactionRequest{Hash: rec.TxHash})
	if err != nil {
		return VerdictPending, Detail{}, fmt.Errorf("reconciler: getTransaction: %w", err)
	}
	switch resp.Status {
	case protocol.TransactionStatusSuccess:
		return VerdictConfirmed, Detail{Reason: ReasonOnChainSuccess, ResultXDR: resp.ResultXDR, Ledger: resp.Ledger}, nil
	case protocol.TransactionStatusFailed:
		return VerdictFailed, Detail{Reason: ReasonOnChainFailed, ResultXDR: resp.ResultXDR, Ledger: resp.Ledger,
			Message: resultSummary(resp.ResultXDR)}, nil
	case protocol.TransactionStatusNotFound:
		return c.notFound(rec, resp)
	default:
		return VerdictPending, Detail{Reason: ReasonUnknownStatus}, nil
	}
}

func (c *Checker) notFound(rec Record, resp protocol.GetTransactionResponse) (Verdict, Detail, error) {
	// Rule 2: the transaction can no longer be valid. The bounds are the ones persisted with it.
	timeUp := rec.MaxTime > 0 && resp.LatestLedgerCloseTime > rec.MaxTime+int64(c.guard/time.Second)
	ledgerUp := rec.MaxLedger != 0 && resp.LatestLedger > rec.MaxLedger+1
	if !timeUp && !ledgerUp {
		return VerdictPending, Detail{Reason: ReasonNotFoundYet}, nil
	}
	// Rule 3: NOT_FOUND only proves absence if the RPC still retains the ledger range
	// in which the transaction could have been included.
	if rec.SubmittedAfterLedger == 0 || resp.OldestLedger == 0 || resp.OldestLedger > rec.SubmittedAfterLedger {
		return VerdictPending, Detail{Reason: ReasonRetentionUnknown,
			Message: "the RPC retention window no longer covers the submission; resolve manually"}, nil
	}
	return VerdictExpired, Detail{Reason: ReasonExpired}, nil
}

func resultSummary(resultXDR string) string {
	var r xdr.TransactionResult
	if resultXDR == "" || xdr.SafeUnmarshalBase64(resultXDR, &r) != nil {
		return ""
	}
	return r.Result.Code.String()
}

// ErrNotClaimed is returned by Apply when the operation is not in a state the reconciler owns.
var ErrNotClaimed = errors.New("reconciler: operation is not in a reconcilable state")
