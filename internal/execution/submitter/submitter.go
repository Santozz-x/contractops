// Package submitter sends a signed transaction exactly once per call and
// classifies the answer. It never loops and never retries: the caller decides
// from the Outcome, and only a definitive "not queued" answer may be re-sent.
package submitter

import (
	"context"
	"errors"
	"fmt"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/protocols/stellarcore"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/execution"
)

// Outcome is the classified answer of sendTransaction.
type Outcome string

const (
	// OutcomeAccepted: RPC status PENDING, the transaction is queued.
	OutcomeAccepted Outcome = "ACCEPTED"
	// OutcomeDuplicate: RPC status DUPLICATE, already known; treated as accepted.
	OutcomeDuplicate Outcome = "DUPLICATE"
	// OutcomeTryAgainLater: definitive "not queued"; the same envelope may be re-sent.
	OutcomeTryAgainLater Outcome = "TRY_AGAIN_LATER"
	// OutcomeRejected: RPC status ERROR, definitive, the transaction was not queued.
	OutcomeRejected Outcome = "REJECTED"
	// OutcomeAmbiguous: transport error, timeout, 5xx or an answer we do not
	// understand: the transaction may or may not have been queued.
	OutcomeAmbiguous Outcome = "AMBIGUOUS"
)

// Definitive reports whether the node definitely did NOT queue the transaction.
func (o Outcome) Definitive() bool { return o == OutcomeTryAgainLater || o == OutcomeRejected }

// Result of one Submit.
type Result struct {
	Outcome               Outcome
	TxHash                string
	ErrorResultXDR        string
	LatestLedger          uint32
	LatestLedgerCloseTime int64
}

// RPC is the part of the Soroban RPC client the submitter uses.
type RPC interface {
	SendTransaction(ctx context.Context, req protocol.SendTransactionRequest) (protocol.SendTransactionResponse, error)
}

// Submitter sends signed transactions.
type Submitter interface {
	// Submit performs exactly one sendTransaction call. A transport-level error
	// is returned as Result{Outcome: OutcomeAmbiguous} with a nil error; only a
	// node answer whose hash differs from ours returns ErrHashMismatch.
	Submit(ctx context.Context, tx execution.SignedTx) (Result, error)
}

// ErrHashMismatch means the node computed a different hash for the envelope we
// sent. That is a bug (wrong passphrase or a hashing error); fail loudly.
var ErrHashMismatch = errors.New("submitter: node reports a different transaction hash")

// RPCSubmitter implements Submitter.
type RPCSubmitter struct{ rpc RPC }

var _ Submitter = (*RPCSubmitter)(nil)

// New returns a submitter.
func New(rpc RPC) *RPCSubmitter { return &RPCSubmitter{rpc: rpc} }

// Submit implements Submitter.
func (s *RPCSubmitter) Submit(ctx context.Context, tx execution.SignedTx) (Result, error) {
	if tx.SignedEnvelopeXDR == "" || tx.TxHash == "" {
		return Result{}, errors.New("submitter: signed envelope and hash are required")
	}
	resp, err := s.rpc.SendTransaction(ctx, protocol.SendTransactionRequest{Transaction: tx.SignedEnvelopeXDR})
	if err != nil {
		// Whatever happened (timeout, reset, 5xx, cancelled), the node may have queued it.
		return Result{Outcome: OutcomeAmbiguous, TxHash: tx.TxHash}, nil
	}
	res := Result{TxHash: resp.Hash, ErrorResultXDR: resp.ErrorResultXDR,
		LatestLedger: resp.LatestLedger, LatestLedgerCloseTime: resp.LatestLedgerCloseTime}
	if resp.Hash != "" && resp.Hash != tx.TxHash {
		res.Outcome = OutcomeAmbiguous
		return res, fmt.Errorf("%w", ErrHashMismatch)
	}
	if res.TxHash == "" {
		res.TxHash = tx.TxHash
	}
	switch resp.Status {
	case stellarcore.TXStatusPending:
		res.Outcome = OutcomeAccepted
	case stellarcore.TXStatusDuplicate:
		res.Outcome = OutcomeDuplicate
	case stellarcore.TXStatusTryAgainLater:
		res.Outcome = OutcomeTryAgainLater
	case stellarcore.TXStatusError:
		res.Outcome = OutcomeRejected
	default:
		res.Outcome = OutcomeAmbiguous
	}
	return res, nil
}

// ResultCode returns the name of the transaction result code in a base64
// TransactionResult (for example "TransactionResultCodeTxBadSeq"), or "" when
// it cannot be decoded.
func ResultCode(errorResultXDR string) string {
	if errorResultXDR == "" {
		return ""
	}
	var r xdr.TransactionResult
	if err := xdr.SafeUnmarshalBase64(errorResultXDR, &r); err != nil {
		return ""
	}
	return r.Result.Code.String()
}

// IsBadSeq reports whether the rejection is tx_bad_seq.
func IsBadSeq(errorResultXDR string) bool {
	var r xdr.TransactionResult
	if errorResultXDR == "" || xdr.SafeUnmarshalBase64(errorResultXDR, &r) != nil {
		return false
	}
	return r.Result.Code == xdr.TransactionResultCodeTxBadSeq
}
