package builder

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/clock"
	"contractops/internal/execution"
	"contractops/internal/execution/args"
)

// Unsigned is the simulation input: a transaction with an empty footprint and no auth.
type Unsigned struct {
	EnvelopeXDR   string
	SourceAccount string
	Sequence      int64
	MaxTime       int64
}

// Builder builds the transaction that is sent to simulation.
type Builder interface {
	// Build does no network I/O. seq is the next usable sequence number
	// (chain value + 1), taken while the account lease is held.
	Build(ctx context.Context, c execution.Call, seq int64) (Unsigned, error)
}

// SequenceSource returns the next usable sequence number of an account
// (the chain value + 1). Never cache it across account leases.
type SequenceSource interface {
	NextSequence(ctx context.Context, account string) (int64, error)
}

// Config tunes the builder.
type Config struct {
	// TTL is how long the transaction stays valid: max time = now + TTL.
	TTL time.Duration
	// BaseFee is the inclusion fee per operation in stroops (>= txnbuild.MinBaseFee).
	BaseFee int64
}

// TxBuilder implements Builder.
type TxBuilder struct {
	cfg Config
	clk clock.Clock
}

var _ Builder = (*TxBuilder)(nil)

// NewTxBuilder returns a builder. The clock is injected because txnbuild's own
// NewTimeout reads the wall clock.
func NewTxBuilder(cfg Config, clk clock.Clock) *TxBuilder {
	if cfg.TTL <= 0 {
		cfg.TTL = 60 * time.Second
	}
	if cfg.BaseFee < txnbuild.MinBaseFee {
		cfg.BaseFee = txnbuild.MinBaseFee
	}
	return &TxBuilder{cfg: cfg, clk: clk}
}

// Build implements Builder.
func (b *TxBuilder) Build(_ context.Context, c execution.Call, seq int64) (Unsigned, error) {
	if seq <= 0 {
		return Unsigned{}, errors.New("builder: sequence must be positive")
	}
	if _, err := strkey.Decode(strkey.VersionByteAccountID, c.SourceAccount); err != nil {
		return Unsigned{}, errors.New("builder: source account is not a valid G... address")
	}
	if len(c.Method) == 0 || len(c.Method) > 32 {
		return Unsigned{}, errors.New("builder: method must be 1-32 characters")
	}
	contract, err := args.ParseAddress(c.Deployment.ContractID)
	if err != nil || contract.Type != xdr.ScAddressTypeScAddressTypeContract {
		return Unsigned{}, errors.New("builder: deployment contract id is not a valid C... address")
	}
	args := c.Args
	if args == nil {
		args = []xdr.ScVal{}
	}
	op := &txnbuild.InvokeHostFunction{
		HostFunction: xdr.HostFunction{
			Type: xdr.HostFunctionTypeHostFunctionTypeInvokeContract,
			InvokeContract: &xdr.InvokeContractArgs{
				ContractAddress: contract,
				FunctionName:    xdr.ScSymbol(c.Method),
				Args:            args,
			},
		},
		SourceAccount: c.SourceAccount,
	}
	maxTime := b.clk.Now().Add(b.cfg.TTL).Unix()
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{
		// A fresh SimpleAccount per build: the sequence is used as-is (no increment).
		SourceAccount:        &txnbuild.SimpleAccount{AccountID: c.SourceAccount, Sequence: seq},
		IncrementSequenceNum: false,
		Operations:           []txnbuild.Operation{op},
		BaseFee:              b.cfg.BaseFee,
		Preconditions:        txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, maxTime)},
	})
	if err != nil {
		return Unsigned{}, fmt.Errorf("builder: cannot build transaction: %w", err)
	}
	env, err := tx.Base64()
	if err != nil {
		return Unsigned{}, fmt.Errorf("builder: cannot encode transaction: %w", err)
	}
	return Unsigned{EnvelopeXDR: env, SourceAccount: c.SourceAccount, Sequence: seq, MaxTime: maxTime}, nil
}
