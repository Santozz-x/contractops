package builder

import (
	"context"
	"errors"
	"fmt"

	"github.com/stellar/go-stellar-sdk/txnbuild"
)

// accountLoader is the part of *rpcclient.Client the sequence source uses.
type accountLoader interface {
	LoadAccount(ctx context.Context, address string) (txnbuild.Account, error)
}

// RPCSequenceSource reads the chain sequence number through the RPC.
type RPCSequenceSource struct{ L accountLoader }

var _ SequenceSource = RPCSequenceSource{}

// NextSequence implements SequenceSource: chain value + 1.
func (s RPCSequenceSource) NextSequence(ctx context.Context, account string) (int64, error) {
	acct, err := s.L.LoadAccount(ctx, account)
	if err != nil {
		return 0, fmt.Errorf("builder: cannot load account: %w", err)
	}
	seq, err := acct.GetSequenceNumber()
	if err != nil {
		return 0, errors.New("builder: account has no sequence number")
	}
	return seq + 1, nil
}
