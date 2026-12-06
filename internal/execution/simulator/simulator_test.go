package simulator_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/network"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/args"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/simulator"
	"contractops/internal/testutil/fakerpc"
)

const (
	src      = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
	contract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
)

func margin15(f int64) int64 { return f + (f*15+99)/100 }

func setup(t *testing.T) (*fakerpc.Server, *simulator.RPCSimulator, builder.Unsigned) {
	t.Helper()
	srv := fakerpc.New(t)
	client := rpcclient.NewClient(srv.URL, &http.Client{Timeout: 300 * time.Millisecond})
	sim := simulator.New(client, simulator.Config{Passphrase: network.TestNetworkPassphrase, FeeMargin: margin15})
	b := builder.NewTxBuilder(builder.Config{TTL: time.Minute}, clock.NewFake(time.Unix(1_800_000_000, 0)))
	args, err := args.ParseArgs([]byte(`[{"type":"address","value":"` + src + `"},{"type":"i128","value":"1000000"}]`))
	if err != nil {
		t.Fatal(err)
	}
	u, err := b.Build(context.Background(), execution.Call{
		Network: "testnet", Deployment: registry.Deployment{ContractID: contract}, Method: "deposit",
		Args: args, SourceKey: "service", SourceAccount: src}, 77)
	if err != nil {
		t.Fatal(err)
	}
	return srv, sim, u
}

func parseTx(t *testing.T, env string) *txnbuild.Transaction {
	t.Helper()
	g, err := txnbuild.TransactionFromXDR(env)
	if err != nil {
		t.Fatal(err)
	}
	tx, _ := g.Transaction()
	return tx
}

func TestAssemblyAddsFootprintAuthAndFee(t *testing.T) {
	srv, sim, u := setup(t)
	contractAddr, _ := args.ParseAddress(contract)
	srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		r := fakerpc.DefaultSimulation(4321)
		auth := []string{fakerpc.SourceAccountAuth(contractAddr, "deposit")}
		r.Results[0].AuthXDR = &auth
		return r
	}
	res, err := sim.Simulate(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	tx := parseTx(t, res.Prepared.EnvelopeXDR)
	op := tx.Operations()[0].(*txnbuild.InvokeHostFunction)
	if len(op.Auth) != 1 || op.Auth[0].Credentials.Type != xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount {
		t.Fatalf("auth not carried over: %+v", op.Auth)
	}
	if op.Ext.SorobanData == nil || int64(op.Ext.SorobanData.ResourceFee) != 57_500 { // 50000 + 15%
		t.Fatalf("soroban data = %+v", op.Ext.SorobanData)
	}
	// total fee = inclusion (100) + resource fee
	if tx.MaxFee() != 100+57_500 || res.Prepared.ResourceFee != 57_500 {
		t.Fatalf("fee = %d, resource = %d", tx.MaxFee(), res.Prepared.ResourceFee)
	}
	// sequence, source and time bounds survive assembly untouched
	if tx.SequenceNumber() != 77 || tx.SourceAccount().AccountID != src || tx.Timebounds().MaxTime != u.MaxTime {
		t.Fatalf("tx fields changed: seq=%d src=%s", tx.SequenceNumber(), tx.SourceAccount().AccountID)
	}
	if res.Prepared.Sequence != 77 || res.Prepared.MaxTime != u.MaxTime || res.Prepared.SourceAccount != src {
		t.Fatalf("prepared = %+v", res.Prepared)
	}
	want, _ := tx.HashHex(network.TestNetworkPassphrase)
	if res.Prepared.TxHash != want {
		t.Fatalf("hash = %s, want %s", res.Prepared.TxHash, want)
	}
	if res.LatestLedger != 4321 || res.MinResourceFee != 40_000 || res.ReturnXDR == "" {
		t.Fatalf("result = %+v", res)
	}
	// The unsigned simulation input and the assembled transaction must differ in hash.
	if in := parseTx(t, u.EnvelopeXDR); func() bool { h, _ := in.HashHex(network.TestNetworkPassphrase); return h == want }() {
		t.Fatal("assembly did not change the transaction")
	}
}

func TestMinResourceFeeWinsWhenHigherThanTheSimulatedFee(t *testing.T) {
	srv, sim, u := setup(t)
	srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		r := fakerpc.DefaultSimulation(1)
		r.MinResourceFee = 200_000 // above the 50_000 in the transaction data
		return r
	}
	res, err := sim.Simulate(context.Background(), u)
	if err != nil {
		t.Fatal(err)
	}
	if res.Prepared.ResourceFee != margin15(200_000) {
		t.Fatalf("resource fee = %d, want %d", res.Prepared.ResourceFee, margin15(200_000))
	}
}

func TestSimulationErrorsAreClassified(t *testing.T) {
	srv, sim, u := setup(t)
	contractAddr, _ := args.ParseAddress(contract)

	srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		return protocol.SimulateTransactionResponse{Error: "HostError: Error(Contract, #3)\n" + strings.Repeat("x", 2000)}
	}
	_, err := sim.Simulate(context.Background(), u)
	if !errors.Is(err, simulator.ErrSimulationFailed) || !strings.Contains(err.Error(), "Error(Contract, #3)") || len(err.Error()) > 700 {
		t.Fatalf("simulation error = %v (len %d)", err, len(err.Error()))
	}

	srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		r := fakerpc.DefaultSimulation(1)
		r.RestorePreamble = &protocol.RestorePreamble{TransactionDataXDR: "x", MinResourceFee: 1}
		return r
	}
	if _, err := sim.Simulate(context.Background(), u); !errors.Is(err, simulator.ErrRestoreRequired) {
		t.Fatalf("restore err = %v", err)
	}

	srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		r := fakerpc.DefaultSimulation(1)
		signer, _ := args.ParseAddress(src)
		e := xdr.SorobanAuthorizationEntry{
			Credentials: xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
				Address: &xdr.SorobanAddressCredentials{Address: signer, Nonce: 1, SignatureExpirationLedger: 2,
					Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}}},
			RootInvocation: xdr.SorobanAuthorizedInvocation{Function: xdr.SorobanAuthorizedFunction{
				Type:       xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
				ContractFn: &xdr.InvokeContractArgs{ContractAddress: contractAddr, FunctionName: "deposit"}}},
		}
		b64, _ := xdr.MarshalBase64(e)
		auth := []string{b64}
		r.Results[0].AuthXDR = &auth
		return r
	}
	if _, err := sim.Simulate(context.Background(), u); !errors.Is(err, simulator.ErrExtraSignerNeeded) {
		t.Fatalf("extra signer err = %v", err)
	}
}

func TestMalformedSimulationResponsesAreRejected(t *testing.T) {
	srv, sim, u := setup(t)
	mutations := map[string]func(*protocol.SimulateTransactionResponse){
		"no results":       func(r *protocol.SimulateTransactionResponse) { r.Results = nil },
		"two results":      func(r *protocol.SimulateTransactionResponse) { r.Results = append(r.Results, r.Results[0]) },
		"no data":          func(r *protocol.SimulateTransactionResponse) { r.TransactionDataXDR = "" },
		"garbage data":     func(r *protocol.SimulateTransactionResponse) { r.TransactionDataXDR = "AAAA" },
		"garbage auth":     func(r *protocol.SimulateTransactionResponse) { a := []string{"AAAA"}; r.Results[0].AuthXDR = &a },
		"absurd fee":       func(r *protocol.SimulateTransactionResponse) { r.MinResourceFee = 1 << 40 },
		"negative min fee": func(r *protocol.SimulateTransactionResponse) { r.MinResourceFee = -5; r.TransactionDataXDR = "AAAA" },
	}
	for name, mut := range mutations {
		srv.Simulate = func(string) protocol.SimulateTransactionResponse {
			r := fakerpc.DefaultSimulation(1)
			mut(&r)
			return r
		}
		if _, err := sim.Simulate(context.Background(), u); !errors.Is(err, simulator.ErrBadSimulation) {
			t.Errorf("%s: err = %v, want ErrBadSimulation", name, err)
		}
	}
}

func TestTransportFailuresAreNotConfusedWithSimulationErrors(t *testing.T) {
	srv, sim, u := setup(t)
	for name, f := range map[string]fakerpc.Fault{"drop": fakerpc.FaultDrop, "500": fakerpc.FaultHTTP500, "hang": fakerpc.FaultHang} {
		srv.Inject("simulateTransaction", f)
		_, err := sim.Simulate(context.Background(), u)
		if err == nil {
			t.Fatalf("%s: no error", name)
		}
		for _, sentinel := range []error{simulator.ErrSimulationFailed, simulator.ErrRestoreRequired, simulator.ErrExtraSignerNeeded, simulator.ErrBadSimulation} {
			if errors.Is(err, sentinel) {
				t.Errorf("%s: transport failure classified as %v", name, sentinel)
			}
		}
	}
	// And it recovers once the node does.
	if _, err := sim.Simulate(context.Background(), u); err != nil {
		t.Fatalf("after faults: %v", err)
	}
}

func TestInputMustBeASingleInvokeHostFunction(t *testing.T) {
	_, sim, _ := setup(t)
	acct := txnbuild.NewSimpleAccount(src, 5)
	tx, err := txnbuild.NewTransaction(txnbuild.TransactionParams{SourceAccount: &acct, IncrementSequenceNum: true,
		Operations: []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 100}}, BaseFee: 100,
		Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, 1_900_000_000)}})
	if err != nil {
		t.Fatal(err)
	}
	b64, _ := tx.Base64()
	if _, err := sim.Simulate(context.Background(), builder.Unsigned{EnvelopeXDR: b64, SourceAccount: src, Sequence: 6, MaxTime: 1_900_000_000}); err == nil {
		t.Fatal("a non-Soroban transaction was assembled")
	}
	if _, err := sim.Simulate(context.Background(), builder.Unsigned{EnvelopeXDR: "not xdr"}); err == nil {
		t.Fatal("garbage envelope accepted")
	}
}
