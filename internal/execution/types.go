// Package execution holds the value types shared by the transaction pipeline
// (builder, simulator, signer, submitter, reconciler) and the Executor that
// orchestrates them. The value types do no I/O.
package execution

import (
	"context"

	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/contracts/registry"
	"contractops/internal/security"
)

// Call is a validated, resolved request: where to call, what, and with whom.
type Call struct {
	Network    string
	Deployment registry.Deployment // pinned at validation time
	Method     string
	Args       []xdr.ScVal
	// SourceKey is the LOGICAL key name; never key material.
	SourceKey security.KeyRef
	// SourceAccount is the G... address of SourceKey, resolved through the signer.
	SourceAccount string
}

// PreparedTx is a final, unsigned transaction.
type PreparedTx struct {
	EnvelopeXDR   string // base64, no signatures
	TxHash        string // hex, over the network passphrase
	SourceAccount string
	Sequence      int64
	MaxTime       int64  // unix seconds, from the time bounds
	MaxLedger     uint32 // 0 if unused
	ResourceFee   int64
}

// SignedTx is a prepared transaction plus its signed envelope.
type SignedTx struct {
	PreparedTx
	SignedEnvelopeXDR string
}

// Executor drives operations through the pre-send and send phases. Resolution
// of sent transactions belongs to the reconciler.
type Executor interface {
	// RunOnce claims one runnable operation and drives it until it must wait,
	// is handed to the reconciler, or reaches a terminal state. It reports
	// whether an operation was claimed.
	RunOnce(ctx context.Context) (bool, error)
	// Run loops RunOnce until ctx is cancelled.
	Run(ctx context.Context) error
}
