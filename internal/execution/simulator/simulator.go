// Package simulator runs transaction simulation and assembles the final
// transaction by hand: the SDK has no helper that turns a simulation response
// into a sendable transaction.
package simulator

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/execution"
	"contractops/internal/execution/builder"
)

// RPC is the part of the Soroban RPC client the simulator uses.
type RPC interface {
	SimulateTransaction(ctx context.Context, req protocol.SimulateTransactionRequest) (protocol.SimulateTransactionResponse, error)
}

// Result is the assembled, unsigned transaction plus simulation facts.
type Result struct {
	Prepared       execution.PreparedTx
	ReturnXDR      string // base64 ScVal, may be empty
	MinResourceFee int64
	LatestLedger   uint32   // ledger the simulation ran against
	Events         []string // diagnostic events, base64
}

// Simulator simulates and assembles.
type Simulator interface {
	Simulate(ctx context.Context, u builder.Unsigned) (Result, error)
}

// Errors. All are permanent in v1 (see docs/interfaces.md X-05, X-06).
var (
	ErrSimulationFailed  = errors.New("simulator: simulation reported an error")
	ErrRestoreRequired   = errors.New("simulator: archived entries need RestoreFootprint")
	ErrExtraSignerNeeded = errors.New("simulator: non-source-account auth required")
	ErrBadSimulation     = errors.New("simulator: simulation response is not usable")
)

// Config tunes assembly.
type Config struct {
	// Passphrase is the network passphrase used to hash the final transaction.
	Passphrase string
	// FeeMargin raises the resource fee (for example config.ExecutionConfig.WithFeeMargin).
	FeeMargin func(fee int64) int64
}

// RPCSimulator implements Simulator on top of an RPC client.
type RPCSimulator struct {
	rpc RPC
	cfg Config
}

var _ Simulator = (*RPCSimulator)(nil)

// New returns a simulator.
func New(rpc RPC, cfg Config) *RPCSimulator {
	if cfg.FeeMargin == nil {
		cfg.FeeMargin = func(f int64) int64 { return f }
	}
	return &RPCSimulator{rpc: rpc, cfg: cfg}
}

const maxErrText = 512

// Simulate implements Simulator. Transport errors from the RPC are returned
// unchanged (wrapped) so the caller's retry policy can classify them.
func (s *RPCSimulator) Simulate(ctx context.Context, u builder.Unsigned) (Result, error) {
	resp, err := s.rpc.SimulateTransaction(ctx, protocol.SimulateTransactionRequest{Transaction: u.EnvelopeXDR})
	if err != nil {
		return Result{}, fmt.Errorf("simulator: simulateTransaction: %w", err)
	}
	if resp.Error != "" {
		msg := resp.Error
		if len(msg) > maxErrText {
			msg = msg[:maxErrText] + "..."
		}
		return Result{}, fmt.Errorf("%w: %s", ErrSimulationFailed, msg)
	}
	if resp.RestorePreamble != nil {
		return Result{}, ErrRestoreRequired
	}
	if len(resp.Results) != 1 {
		return Result{}, fmt.Errorf("%w: expected one result, got %d", ErrBadSimulation, len(resp.Results))
	}
	if resp.TransactionDataXDR == "" {
		return Result{}, fmt.Errorf("%w: no transaction data", ErrBadSimulation)
	}
	var data xdr.SorobanTransactionData
	if err := xdr.SafeUnmarshalBase64(resp.TransactionDataXDR, &data); err != nil {
		return Result{}, fmt.Errorf("%w: undecodable transaction data", ErrBadSimulation)
	}

	var auth []xdr.SorobanAuthorizationEntry
	if res := resp.Results[0]; res.AuthXDR != nil {
		for _, a := range *res.AuthXDR {
			var e xdr.SorobanAuthorizationEntry
			if err := xdr.SafeUnmarshalBase64(a, &e); err != nil {
				return Result{}, fmt.Errorf("%w: undecodable auth entry", ErrBadSimulation)
			}
			// v1 signs only with the transaction source account.
			if e.Credentials.Type != xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount {
				return Result{}, ErrExtraSignerNeeded
			}
			auth = append(auth, e)
		}
	}

	// Resource fee: never below what the node says is the minimum, plus the configured margin.
	fee := int64(data.ResourceFee)
	if resp.MinResourceFee > fee {
		fee = resp.MinResourceFee
	}
	fee = s.cfg.FeeMargin(fee)
	if fee < 0 || fee > math.MaxInt32 {
		return Result{}, fmt.Errorf("%w: resource fee out of range", ErrBadSimulation)
	}
	data.ResourceFee = xdr.Int64(fee)

	var env xdr.TransactionEnvelope
	if err := xdr.SafeUnmarshalBase64(u.EnvelopeXDR, &env); err != nil {
		return Result{}, errors.New("simulator: input transaction is not decodable")
	}
	if env.Type != xdr.EnvelopeTypeEnvelopeTypeTx || env.V1 == nil || len(env.V1.Tx.Operations) != 1 ||
		env.V1.Tx.Operations[0].Body.Type != xdr.OperationTypeInvokeHostFunction ||
		env.V1.Tx.Operations[0].Body.InvokeHostFunctionOp == nil {
		return Result{}, errors.New("simulator: input is not a single InvokeHostFunction transaction")
	}
	tx := &env.V1.Tx
	tx.Operations[0].Body.InvokeHostFunctionOp.Auth = auth
	tx.Ext = xdr.TransactionExt{V: 1, SorobanData: &data}
	// total fee = inclusion fee already in the input + resource fee
	total := int64(tx.Fee) + fee
	if total > math.MaxUint32 {
		return Result{}, fmt.Errorf("%w: total fee out of range", ErrBadSimulation)
	}
	tx.Fee = xdr.Uint32(total)

	envB64, err := xdr.MarshalBase64(env)
	if err != nil {
		return Result{}, fmt.Errorf("simulator: cannot encode transaction: %w", err)
	}
	gtx, err := txnbuild.TransactionFromXDR(envB64)
	if err != nil {
		return Result{}, fmt.Errorf("simulator: cannot re-read transaction: %w", err)
	}
	ptx, ok := gtx.Transaction()
	if !ok {
		return Result{}, errors.New("simulator: unexpected transaction kind")
	}
	hash, err := ptx.HashHex(s.cfg.Passphrase)
	if err != nil {
		return Result{}, fmt.Errorf("simulator: cannot hash transaction: %w", err)
	}

	ret := ""
	if resp.Results[0].ReturnValueXDR != nil {
		ret = *resp.Results[0].ReturnValueXDR
	}
	return Result{
		Prepared: execution.PreparedTx{
			EnvelopeXDR:   envB64,
			TxHash:        hash,
			SourceAccount: u.SourceAccount,
			Sequence:      u.Sequence,
			MaxTime:       u.MaxTime,
			ResourceFee:   fee,
		},
		ReturnXDR:      ret,
		MinResourceFee: resp.MinResourceFee,
		LatestLedger:   resp.LatestLedger,
		Events:         resp.EventsXDR,
	}, nil
}

// Truncate is exported for callers that persist simulation error text.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.TrimSpace(s[:n]) + "..."
}
