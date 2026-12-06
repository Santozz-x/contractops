package builder

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/args"
)

const (
	acct     = "GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX"
	acct2    = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
	contract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
)

func parse(t *testing.T, s string) []xdr.ScVal {
	t.Helper()
	v, err := args.ParseArgs(json.RawMessage(s))
	if err != nil {
		t.Fatalf("ParseArgs(%s): %v", s, err)
	}
	return v
}

func call(args []xdr.ScVal) execution.Call {
	return execution.Call{
		Network:       "testnet",
		Deployment:    registry.Deployment{ContractID: contract},
		Method:        "deposit",
		Args:          args,
		SourceKey:     "service",
		SourceAccount: acct2,
	}
}

func TestBuildProducesTheExpectedTransaction(t *testing.T) {
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	b := NewTxBuilder(Config{TTL: 60 * time.Second}, clk)
	args := parse(t, `[{"type":"address","value":"`+acct2+`"},{"type":"i128","value":"1000000"}]`)
	u, err := b.Build(context.Background(), call(args), 4242)
	if err != nil {
		t.Fatal(err)
	}
	if u.Sequence != 4242 || u.SourceAccount != acct2 || u.MaxTime != 1_800_000_060 {
		t.Fatalf("unsigned = %+v", u)
	}
	gtx, err := txnbuild.TransactionFromXDR(u.EnvelopeXDR)
	if err != nil {
		t.Fatal(err)
	}
	tx, ok := gtx.Transaction()
	if !ok {
		t.Fatal("not a simple transaction")
	}
	if tx.SourceAccount().AccountID != acct2 || tx.SequenceNumber() != 4242 {
		t.Fatalf("source/sequence = %s/%d", tx.SourceAccount().AccountID, tx.SequenceNumber())
	}
	if tx.BaseFee() != txnbuild.MinBaseFee || len(tx.Operations()) != 1 {
		t.Fatalf("fee/ops = %d/%d", tx.BaseFee(), len(tx.Operations()))
	}
	tb := tx.Timebounds()
	if tb.MinTime != 0 || tb.MaxTime != 1_800_000_060 {
		t.Fatalf("timebounds = %+v", tb)
	}
	inv, ok := tx.Operations()[0].(*txnbuild.InvokeHostFunction)
	if !ok {
		t.Fatalf("operation is %T", tx.Operations()[0])
	}
	ic := inv.HostFunction.InvokeContract
	if inv.HostFunction.Type != xdr.HostFunctionTypeHostFunctionTypeInvokeContract || string(ic.FunctionName) != "deposit" || len(ic.Args) != 2 {
		t.Fatalf("host function = %+v", inv.HostFunction)
	}
	if s, _ := ic.ContractAddress.String(); s != contract {
		t.Fatalf("contract = %s", s)
	}
	if len(inv.Auth) != 0 || inv.Ext.SorobanData != nil {
		t.Fatal("simulation input must carry no auth and no soroban data")
	}
	// Same inputs, same bytes: the builder is deterministic.
	u2, _ := b.Build(context.Background(), call(args), 4242)
	if u2.EnvelopeXDR != u.EnvelopeXDR {
		t.Fatal("builder is not deterministic")
	}
	// Hash is computable and stable.
	h, err := tx.HashHex(network.TestNetworkPassphrase)
	if err != nil || len(h) != 64 {
		t.Fatalf("hash = %q, %v", h, err)
	}
}

func TestBuildValidatesItsInputs(t *testing.T) {
	b := NewTxBuilder(Config{}, clock.NewFake(time.Unix(1, 0)))
	good := call(nil)
	cases := map[string]func(c *execution.Call) int64{
		"zero sequence":       func(c *execution.Call) int64 { return 0 },
		"negative sequence":   func(c *execution.Call) int64 { return -3 },
		"bad source":          func(c *execution.Call) int64 { c.SourceAccount = "GABC"; return 1 },
		"empty method":        func(c *execution.Call) int64 { c.Method = ""; return 1 },
		"long method":         func(c *execution.Call) int64 { c.Method = strings.Repeat("a", 33); return 1 },
		"account as contract": func(c *execution.Call) int64 { c.Deployment.ContractID = acct; return 1 },
		"garbage contract id": func(c *execution.Call) int64 { c.Deployment.ContractID = "nope"; return 1 },
	}
	for name, mut := range cases {
		c := good
		seq := mut(&c)
		if _, err := b.Build(context.Background(), c, seq); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := b.Build(context.Background(), good, 1); err != nil {
		t.Fatalf("good call with no args: %v", err)
	}
}
