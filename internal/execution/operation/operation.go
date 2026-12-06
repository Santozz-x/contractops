// Package operation is the pure state machine of a ContractOps operation.
// No I/O. The same table exists in SQL (operation_transition_allowed); a test
// compares the two over the whole state x state matrix.
package operation

import "errors"

// State is the lifecycle position of an operation.
type State string

const (
	Received              State = "RECEIVED"
	Validating            State = "VALIDATING"
	Simulating            State = "SIMULATING"
	Signing               State = "SIGNING"
	Submitted             State = "SUBMITTED"
	PendingReconciliation State = "PENDING_RECONCILIATION"
	Confirmed             State = "CONFIRMED"
	Failed                State = "FAILED"
	Expired               State = "EXPIRED"
)

// All lists every state in lifecycle order.
var All = []State{Received, Validating, Simulating, Signing, Submitted, PendingReconciliation, Confirmed, Failed, Expired}

// Valid reports whether s is a known state.
func (s State) Valid() bool {
	for _, v := range All {
		if s == v {
			return true
		}
	}
	return false
}

// Terminal reports whether no transition can leave s.
func (s State) Terminal() bool { return s == Confirmed || s == Failed || s == Expired }

// String implements fmt.Stringer.
func (s State) String() string { return string(s) }

type pair struct{ from, to State }

// transitions is the single Go-side copy of the table in interfaces.md 9.1.
var transitions = map[pair]struct{}{
	{Received, Validating}:             {},
	{Received, Failed}:                 {},
	{Validating, Simulating}:           {},
	{Validating, Failed}:               {},
	{Simulating, Signing}:              {},
	{Simulating, Failed}:               {},
	{Signing, Submitted}:               {},
	{Signing, Failed}:                  {},
	{Submitted, Confirmed}:             {},
	{Submitted, Failed}:                {},
	{Submitted, PendingReconciliation}: {},
	{Submitted, Expired}:               {},
	{Submitted, Simulating}:            {}, // only after a definitive tx_bad_seq; attempt + 1
	{PendingReconciliation, Confirmed}: {},
	{PendingReconciliation, Failed}:    {},
	{PendingReconciliation, Expired}:   {},
}

// CanTransition is the single source of truth (Go side) for which moves are legal.
func CanTransition(from, to State) bool {
	_, ok := transitions[pair{from, to}]
	return ok
}

// IsRetryReset reports whether the move is the bad-sequence retry
// (SUBMITTED -> SIMULATING): the only move that clears the transaction columns
// and increments the attempt counter.
func IsRetryReset(from, to State) bool { return from == Submitted && to == Simulating }

// IsSend reports whether the move is the commit that makes a signed
// transaction durable before it is sent (SIGNING -> SUBMITTED).
func IsSend(from, to State) bool { return from == Signing && to == Submitted }

// Data is what a transition may write. The repository rejects fields that are
// illegal for the target state.
type Data struct {
	// Actor is who performs the transition (worker id, "api", "reconciler"). Required.
	Actor string
	// ReasonCode is a short machine code recorded in operation_events. Required.
	ReasonCode string
	// Detail is free text for humans; never secrets.
	Detail string

	// Pin (VALIDATING -> SIMULATING): the deployment and source account the
	// operation will use. Written once.
	DeploymentID  string
	ContractID    string
	WasmHash      string
	SourceAccount string

	// Send commit (SIGNING -> SUBMITTED): the transaction, written exactly once per attempt.
	TxHash            string
	SignedEnvelopeXDR string
	Sequence          int64
	MaxTime           int64
	MaxLedger         uint32
	// SubmittedAfterLedger is the latest ledger known before the transaction was
	// sent (from the simulation). The reconciler uses it for the RPC retention check.
	SubmittedAfterLedger uint32

	// Terminal data.
	ResultXDR string
}

// Errors.
var (
	ErrIllegalTransition = errors.New("operation: illegal transition")
	ErrStateConflict     = errors.New("operation: state changed concurrently")
	ErrNotFound          = errors.New("operation: not found")
	// ErrInvalidData is returned when Data carries fields that do not belong to the target state.
	ErrInvalidData = errors.New("operation: transition data not valid for this move")
)

// ValidateData checks that d carries exactly what the move needs.
func ValidateData(from, to State, d Data) error {
	if d.Actor == "" || d.ReasonCode == "" {
		return errors.Join(ErrInvalidData, errors.New("actor and reason code are required"))
	}
	hasTx := d.TxHash != "" || d.SignedEnvelopeXDR != "" || d.Sequence != 0 || d.MaxTime != 0 || d.MaxLedger != 0 || d.SubmittedAfterLedger != 0
	hasPin := d.DeploymentID != "" || d.ContractID != "" || d.WasmHash != "" || d.SourceAccount != ""
	switch {
	case IsSend(from, to):
		if d.TxHash == "" || d.SignedEnvelopeXDR == "" || d.Sequence <= 0 || d.MaxTime <= 0 {
			return errors.Join(ErrInvalidData, errors.New("SIGNING -> SUBMITTED needs tx hash, signed envelope, sequence and max time"))
		}
		if hasPin {
			return errors.Join(ErrInvalidData, errors.New("pin data is not allowed when sending"))
		}
	case from == Validating && to == Simulating:
		if d.DeploymentID == "" || d.ContractID == "" || d.WasmHash == "" || d.SourceAccount == "" {
			return errors.Join(ErrInvalidData, errors.New("VALIDATING -> SIMULATING needs the pinned deployment and source account"))
		}
		if hasTx {
			return errors.Join(ErrInvalidData, errors.New("transaction data is not allowed before signing"))
		}
	default:
		if hasTx || hasPin {
			return errors.Join(ErrInvalidData, errors.New("this move carries no transaction or pin data"))
		}
	}
	if d.ResultXDR != "" && !(to == Confirmed || to == Failed) {
		return errors.Join(ErrInvalidData, errors.New("result is only recorded on CONFIRMED or FAILED"))
	}
	return nil
}
