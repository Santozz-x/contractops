package watcher

import (
	"context"
	"errors"
	"fmt"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// ChainReader is the minimal on-chain surface the watcher needs.
type ChainReader interface {
	// ExecutableWasmHash returns the hex wasm hash of the contract instance, the
	// ledger it was read at and the instance entry's liveUntilLedgerSeq. It
	// returns ErrInstanceNotFound when the ledger entry is absent (never deployed
	// or archived: indistinguishable here) and ErrNotWasmExecutable for other
	// executable kinds.
	ExecutableWasmHash(ctx context.Context, contractID string) (ExecutableInfo, error)
	// Network returns the network passphrase the RPC node serves.
	Network(ctx context.Context) (passphrase string, err error)
}

// ExecutableInfo describes the executable of a contract instance.
type ExecutableInfo struct {
	WasmHash        string
	Ledger          uint32
	LiveUntilLedger *uint32
}

// Errors returned by ChainReader implementations.
var (
	ErrInstanceNotFound  = errors.New("watcher: contract instance not found on chain")
	ErrNotWasmExecutable = errors.New("watcher: contract executable is not a WASM")
	ErrNetworkMismatch   = errors.New("watcher: RPC node serves a different network than configured")
)

// rpcAPI is the part of *rpcclient.Client the adapter uses.
type rpcAPI interface {
	GetLedgerEntries(ctx context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error)
	GetNetwork(ctx context.Context) (protocol.GetNetworkResponse, error)
}

// RPCChain implements ChainReader over the Soroban RPC.
type RPCChain struct{ api rpcAPI }

var _ ChainReader = (*RPCChain)(nil)

// NewRPCChain wraps an RPC client (normally *rpcclient.Client).
func NewRPCChain(api rpcAPI) *RPCChain { return &RPCChain{api: api} }

// instanceLedgerKey builds the base64 LedgerKey of a contract's instance entry.
func instanceLedgerKey(contractID string) (string, error) {
	raw, err := strkey.Decode(strkey.VersionByteContract, contractID)
	if err != nil {
		return "", fmt.Errorf("watcher: contract id is not a valid strkey: %w", err)
	}
	var cid xdr.ContractId
	if len(raw) != len(cid) {
		return "", errors.New("watcher: contract id has the wrong length")
	}
	copy(cid[:], raw)
	addr := xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid}
	var key xdr.LedgerKey
	if err := key.SetContractData(addr, xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance}, xdr.ContractDataDurabilityPersistent); err != nil {
		return "", err
	}
	return xdr.MarshalBase64(key)
}

// ExecutableWasmHash implements ChainReader.
func (c *RPCChain) ExecutableWasmHash(ctx context.Context, contractID string) (ExecutableInfo, error) {
	key, err := instanceLedgerKey(contractID)
	if err != nil {
		return ExecutableInfo{}, err
	}
	resp, err := c.api.GetLedgerEntries(ctx, protocol.GetLedgerEntriesRequest{Keys: []string{key}})
	if err != nil {
		return ExecutableInfo{}, fmt.Errorf("watcher: getLedgerEntries: %w", err)
	}
	if len(resp.Entries) == 0 {
		return ExecutableInfo{}, ErrInstanceNotFound
	}
	var data xdr.LedgerEntryData
	if err := xdr.SafeUnmarshalBase64(resp.Entries[0].DataXDR, &data); err != nil {
		return ExecutableInfo{}, fmt.Errorf("watcher: undecodable ledger entry: %w", err)
	}
	if data.Type != xdr.LedgerEntryTypeContractData || data.ContractData == nil {
		return ExecutableInfo{}, errors.New("watcher: ledger entry is not contract data")
	}
	val := data.ContractData.Val
	if val.Type != xdr.ScValTypeScvContractInstance || val.Instance == nil {
		return ExecutableInfo{}, errors.New("watcher: ledger entry is not a contract instance")
	}
	exe := val.Instance.Executable
	if exe.Type != xdr.ContractExecutableTypeContractExecutableWasm || exe.WasmHash == nil {
		return ExecutableInfo{}, ErrNotWasmExecutable
	}
	return ExecutableInfo{
		WasmHash:        hexLower(exe.WasmHash[:]),
		Ledger:          resp.LatestLedger,
		LiveUntilLedger: resp.Entries[0].LiveUntilLedgerSeq,
	}, nil
}

// Network implements ChainReader.
func (c *RPCChain) Network(ctx context.Context) (string, error) {
	resp, err := c.api.GetNetwork(ctx)
	if err != nil {
		return "", fmt.Errorf("watcher: getNetwork: %w", err)
	}
	return resp.Passphrase, nil
}

// VerifyNetwork fails with ErrNetworkMismatch when the node serves another
// network. A wrong passphrase makes every hash and signature wrong, so callers
// treat this as fatal at startup.
func VerifyNetwork(ctx context.Context, c ChainReader, passphrase string) error {
	got, err := c.Network(ctx)
	if err != nil {
		return err
	}
	if got != passphrase {
		return ErrNetworkMismatch
	}
	return nil
}

func hexLower(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}
