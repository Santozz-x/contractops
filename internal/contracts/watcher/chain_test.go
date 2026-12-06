package watcher

import (
	"context"
	"errors"
	"testing"

	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

const testContract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"

type fakeRPC struct {
	entries []protocol.LedgerEntryResult
	err     error
	gotKeys []string
	pass    string
}

func (f *fakeRPC) GetLedgerEntries(_ context.Context, req protocol.GetLedgerEntriesRequest) (protocol.GetLedgerEntriesResponse, error) {
	f.gotKeys = req.Keys
	if f.err != nil {
		return protocol.GetLedgerEntriesResponse{}, f.err
	}
	return protocol.GetLedgerEntriesResponse{Entries: f.entries, LatestLedger: 4242}, nil
}

func (f *fakeRPC) GetNetwork(context.Context) (protocol.GetNetworkResponse, error) {
	return protocol.GetNetworkResponse{Passphrase: f.pass}, nil
}

func instanceEntry(t *testing.T, exe xdr.ContractExecutable) protocol.LedgerEntryResult {
	t.Helper()
	raw, _ := strkey.Decode(strkey.VersionByteContract, testContract)
	var cid xdr.ContractId
	copy(cid[:], raw)
	data := xdr.LedgerEntryData{
		Type: xdr.LedgerEntryTypeContractData,
		ContractData: &xdr.ContractDataEntry{
			Contract:   xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid},
			Key:        xdr.ScVal{Type: xdr.ScValTypeScvLedgerKeyContractInstance},
			Durability: xdr.ContractDataDurabilityPersistent,
			Val:        xdr.ScVal{Type: xdr.ScValTypeScvContractInstance, Instance: &xdr.ScContractInstance{Executable: exe}},
		},
	}
	b64, err := xdr.MarshalBase64(data)
	if err != nil {
		t.Fatal(err)
	}
	live := uint32(5000)
	return protocol.LedgerEntryResult{DataXDR: b64, LiveUntilLedgerSeq: &live}
}

func TestRPCChainReadsWasmHash(t *testing.T) {
	var h xdr.Hash
	for i := range h {
		h[i] = byte(i)
	}
	f := &fakeRPC{entries: []protocol.LedgerEntryResult{instanceEntry(t, xdr.ContractExecutable{
		Type: xdr.ContractExecutableTypeContractExecutableWasm, WasmHash: &h})}}
	info, err := NewRPCChain(f).ExecutableWasmHash(context.Background(), testContract)
	if err != nil {
		t.Fatal(err)
	}
	if info.WasmHash != "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f" || info.Ledger != 4242 || info.LiveUntilLedger == nil || *info.LiveUntilLedger != 5000 {
		t.Fatalf("info = %+v", info)
	}
	if len(f.gotKeys) != 1 {
		t.Fatalf("keys = %v", f.gotKeys)
	}
	// The request key must decode back to a contract-data key for that contract's instance.
	var key xdr.LedgerKey
	if err := xdr.SafeUnmarshalBase64(f.gotKeys[0], &key); err != nil {
		t.Fatal(err)
	}
	cd := key.MustContractData()
	if cd.Key.Type != xdr.ScValTypeScvLedgerKeyContractInstance || cd.Durability != xdr.ContractDataDurabilityPersistent {
		t.Fatalf("wrong key shape: %+v", cd)
	}
	if got, _ := cd.Contract.String(); got != testContract {
		t.Fatalf("key contract = %q", got)
	}
}

func TestRPCChainNotFoundNotWasmAndErrors(t *testing.T) {
	ctx := context.Background()
	if _, err := NewRPCChain(&fakeRPC{}).ExecutableWasmHash(ctx, testContract); !errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("empty entries err = %v", err)
	}
	asset := &fakeRPC{entries: []protocol.LedgerEntryResult{instanceEntry(t, xdr.ContractExecutable{
		Type: xdr.ContractExecutableTypeContractExecutableStellarAsset})}}
	if _, err := NewRPCChain(asset).ExecutableWasmHash(ctx, testContract); !errors.Is(err, ErrNotWasmExecutable) {
		t.Fatalf("stellar asset err = %v", err)
	}
	down := errors.New("connection refused")
	if _, err := NewRPCChain(&fakeRPC{err: down}).ExecutableWasmHash(ctx, testContract); !errors.Is(err, down) || errors.Is(err, ErrInstanceNotFound) {
		t.Fatalf("transport error must stay distinguishable from not-found, got %v", err)
	}
	if _, err := NewRPCChain(&fakeRPC{}).ExecutableWasmHash(ctx, "GABC"); err == nil {
		t.Fatal("invalid contract id accepted")
	}
	garbage := &fakeRPC{entries: []protocol.LedgerEntryResult{{DataXDR: "AAAA"}}}
	if _, err := NewRPCChain(garbage).ExecutableWasmHash(ctx, testContract); err == nil {
		t.Fatal("undecodable entry accepted")
	}
}

func TestRPCChainNetwork(t *testing.T) {
	got, err := NewRPCChain(&fakeRPC{pass: "p"}).Network(context.Background())
	if err != nil || got != "p" {
		t.Fatalf("Network = %q, %v", got, err)
	}
}
