package signer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/clock"
	"contractops/internal/config"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/args"
	"contractops/internal/execution/builder"
	"contractops/internal/storage"
)

const contract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"

type memAudit struct {
	mu     sync.Mutex
	events []storage.AuditEvent
	fail   error
}

func (a *memAudit) Append(_ context.Context, e storage.AuditEvent) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fail != nil {
		return a.fail
	}
	a.events = append(a.events, e)
	return nil
}

func (a *memAudit) actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, e := range a.events {
		out = append(out, e.Action)
	}
	return out
}

type rig struct {
	kp    *keypair.Full
	s     *FileSigner
	audit *memAudit
	clk   *clock.Fake
	b     *builder.TxBuilder
}

func newRig(t *testing.T, mutate ...func(*Policy)) *rig {
	t.Helper()
	kp, err := keypair.Random()
	if err != nil {
		t.Fatal(err)
	}
	clk := clock.NewFake(time.Unix(1_800_000_000, 0))
	audit := &memAudit{}
	pol := Policy{MaxFee: 1_000_000, MaxTTL: 5 * time.Minute, AllowContract: func(id string) bool { return id == contract }}
	for _, m := range mutate {
		m(&pol)
	}
	s, err := NewFileSigner(network.TestNetworkPassphrase, pol, clk, audit)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddKey("service", config.Secret{}); err == nil {
		t.Fatal("empty secret accepted")
	}
	if err := s.AddKey("service", secretOf(t, kp.Seed())); err != nil {
		t.Fatal(err)
	}
	return &rig{kp: kp, s: s, audit: audit, clk: clk, b: builder.NewTxBuilder(builder.Config{TTL: time.Minute}, clk)}
}

// secretOf goes through the real loading path: a 0600 file read by SignerSource.Load.
func secretOf(t *testing.T, seed string) config.Secret {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(seed+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sec, err := config.SignerSource{KeyFile: path}.Load(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	return sec
}

func (r *rig) request(t *testing.T) Request {
	t.Helper()
	u, err := r.b.Build(context.Background(), execution.Call{
		Network: "testnet", Deployment: registry.Deployment{ContractID: contract}, Method: "deposit",
		SourceKey: "service", SourceAccount: r.kp.Address()}, 10)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := txnbuild.TransactionFromXDR(u.EnvelopeXDR)
	tx, _ := g.Transaction()
	h, _ := tx.HashHex(network.TestNetworkPassphrase)
	return Request{Key: "service", NetworkPassphrase: network.TestNetworkPassphrase, EnvelopeXDR: u.EnvelopeXDR, TxHash: h, OperationID: "op-1"}
}

func TestSignsAValidRequestAndTheSignatureVerifies(t *testing.T) {
	r := newRig(t)
	req := r.request(t)
	sig, err := r.s.Sign(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := hexTo32(req.TxHash)
	if err := r.kp.Verify(raw[:], sig.Signature); err != nil {
		t.Fatalf("signature does not verify: %v", err)
	}
	if got := r.audit.actions(); len(got) != 1 || got[0] != "sign.request" {
		t.Fatalf("audit = %v", got)
	}
	ev := r.audit.events[0]
	if ev.OperationID != "op-1" || ev.Details["contract_id"] != contract || ev.Details["function"] != "deposit" {
		t.Fatalf("audit event = %+v", ev)
	}
	if addr, err := r.s.PublicKey(context.Background(), "service"); err != nil || addr != r.kp.Address() {
		t.Fatalf("PublicKey = %q, %v", addr, err)
	}
	if _, err := r.s.PublicKey(context.Background(), "nobody"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("unknown key err = %v", err)
	}
}

func TestRefusals(t *testing.T) {
	type tc struct {
		name   string
		mutate func(r *rig, req *Request)
		code   string
	}
	otherKP, _ := keypair.Random()
	cases := []tc{
		{"wrong network", func(r *rig, q *Request) { q.NetworkPassphrase = network.PublicNetworkPassphrase }, "WRONG_NETWORK"},
		{"hash does not match envelope", func(r *rig, q *Request) { q.TxHash = strings.Repeat("0", 64) }, "HASH_MISMATCH"},
		{"garbage envelope", func(r *rig, q *Request) { q.EnvelopeXDR = "AAAA" }, "UNDECODABLE_ENVELOPE"},
		{"source is not the signing key", func(r *rig, q *Request) {
			g, _ := txnbuild.TransactionFromXDR(q.EnvelopeXDR)
			tx, _ := g.Transaction()
			acct := txnbuild.NewSimpleAccount(otherKP.Address(), 9)
			op := tx.Operations()[0]
			t2, _ := txnbuild.NewTransaction(txnbuild.TransactionParams{SourceAccount: &acct, Operations: []txnbuild.Operation{op}, BaseFee: 100,
				Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, r.clk.Now().Unix()+60)}})
			q.EnvelopeXDR, _ = t2.Base64()
			q.TxHash, _ = t2.HashHex(network.TestNetworkPassphrase)
		}, "SOURCE_NOT_SIGNING_KEY"},
		{"contract not allowed", func(r *rig, q *Request) { r.s.policy.AllowContract = func(string) bool { return false } }, "CONTRACT_NOT_ALLOWED"},
		{"no contract policy at all", func(r *rig, q *Request) { r.s.policy.AllowContract = nil }, "CONTRACT_NOT_ALLOWED"},
		{"fee above cap", func(r *rig, q *Request) { r.s.policy.MaxFee = 50 }, "FEE_ABOVE_CAP"},
		{"already expired", func(r *rig, q *Request) { r.clk.Advance(2 * time.Minute) }, "TIME_BOUNDS_OUT_OF_POLICY"},
		{"validity too long", func(r *rig, q *Request) { r.s.policy.MaxTTL = 10 * time.Second }, "TIME_BOUNDS_OUT_OF_POLICY"},
		{"not a contract invocation", func(r *rig, q *Request) {
			acct := txnbuild.NewSimpleAccount(r.kp.Address(), 9)
			t2, _ := txnbuild.NewTransaction(txnbuild.TransactionParams{SourceAccount: &acct, Operations: []txnbuild.Operation{&txnbuild.BumpSequence{BumpTo: 1}},
				BaseFee: 100, Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, r.clk.Now().Unix()+60)}})
			q.EnvelopeXDR, _ = t2.Base64()
			q.TxHash, _ = t2.HashHex(network.TestNetworkPassphrase)
		}, "ONLY_CONTRACT_INVOCATION"},
		{"already signed", func(r *rig, q *Request) {
			g, _ := txnbuild.TransactionFromXDR(q.EnvelopeXDR)
			tx, _ := g.Transaction()
			signed, _ := tx.Sign(network.TestNetworkPassphrase, r.kp)
			q.EnvelopeXDR, _ = signed.Base64()
		}, "ALREADY_SIGNED"},
		{"unknown key", func(r *rig, q *Request) { q.Key = "ghost" }, ""},
	}
	for _, c := range cases {
		r := newRig(t)
		req := r.request(t)
		c.mutate(r, &req)
		_, err := r.s.Sign(context.Background(), req)
		if err == nil {
			t.Errorf("%s: signed", c.name)
			continue
		}
		if c.code == "" {
			if !errors.Is(err, ErrUnknownKey) {
				t.Errorf("%s: err = %v", c.name, err)
			}
			continue
		}
		if !errors.Is(err, ErrPolicyRefused) || !strings.Contains(err.Error(), c.code) {
			t.Errorf("%s: err = %v, want %s", c.name, err, c.code)
		}
		if got := r.audit.actions(); len(got) != 1 || got[0] != "sign.refused" {
			t.Errorf("%s: audit = %v, want one sign.refused", c.name, got)
		}
	}
}

func TestExtraSignerAuthAndFeeBumpAreRefused(t *testing.T) {
	r := newRig(t)
	req := r.request(t)
	// auth entry with address credentials in the operation
	g, _ := txnbuild.TransactionFromXDR(req.EnvelopeXDR)
	tx, _ := g.Transaction()
	inv := tx.Operations()[0].(*txnbuild.InvokeHostFunction)
	addr, _ := args.ParseAddress(r.kp.Address())
	inv.Auth = []xdr.SorobanAuthorizationEntry{{
		Credentials: xdr.SorobanCredentials{Type: xdr.SorobanCredentialsTypeSorobanCredentialsAddress,
			Address: &xdr.SorobanAddressCredentials{Address: addr, Signature: xdr.ScVal{Type: xdr.ScValTypeScvVoid}}},
		RootInvocation: xdr.SorobanAuthorizedInvocation{Function: xdr.SorobanAuthorizedFunction{
			Type:       xdr.SorobanAuthorizedFunctionTypeSorobanAuthorizedFunctionTypeContractFn,
			ContractFn: inv.HostFunction.InvokeContract}},
	}}
	acct := txnbuild.NewSimpleAccount(r.kp.Address(), 9)
	t2, err := txnbuild.NewTransaction(txnbuild.TransactionParams{SourceAccount: &acct, Operations: []txnbuild.Operation{inv}, BaseFee: 100,
		Preconditions: txnbuild.Preconditions{TimeBounds: txnbuild.NewTimebounds(0, r.clk.Now().Unix()+60)}})
	if err != nil {
		t.Fatal(err)
	}
	req.EnvelopeXDR, _ = t2.Base64()
	req.TxHash, _ = t2.HashHex(network.TestNetworkPassphrase)
	if _, err := r.s.Sign(context.Background(), req); err == nil || !strings.Contains(err.Error(), "EXTRA_SIGNER_AUTH") {
		t.Fatalf("extra signer auth err = %v", err)
	}

	fb, err := txnbuild.NewFeeBumpTransaction(txnbuild.FeeBumpTransactionParams{Inner: t2, FeeAccount: r.kp.Address(), BaseFee: 200})
	if err != nil {
		t.Fatal(err)
	}
	fbB64, _ := fb.Base64()
	req.EnvelopeXDR = fbB64
	if _, err := r.s.Sign(context.Background(), req); err == nil || !strings.Contains(err.Error(), "FEE_BUMP_NOT_ALLOWED") {
		t.Fatalf("fee bump err = %v", err)
	}
}

func TestNoAuditNoSignature(t *testing.T) {
	r := newRig(t)
	r.audit.fail = errors.New("db down")
	if _, err := r.s.Sign(context.Background(), r.request(t)); !errors.Is(err, ErrPolicyRefused) {
		t.Fatalf("signed while the audit log was unavailable: %v", err)
	}
}

func TestKeyMaterialNeverAppearsInFormattedOutput(t *testing.T) {
	r := newRig(t)
	seed := r.kp.Seed()
	for _, out := range []string{
		fmt.Sprintf("%v", r.s), fmt.Sprintf("%+v", r.s), fmt.Sprintf("%#v", r.s), fmt.Sprintf("%v", r.s.keys),
		fmt.Sprintf("%+v", r.s.keys["service"]), fmt.Sprintf("%s", r.s.keys["service"]),
	} {
		if strings.Contains(out, seed) || strings.Contains(out, seed[1:20]) {
			t.Fatalf("seed leaked in %q", out)
		}
	}
}

func TestAddKeyRejectsBadSeedsAndWipesTheSecret(t *testing.T) {
	r := newRig(t)
	bad := secretOf(t, "not a seed")
	if err := r.s.AddKey("other", bad); err == nil {
		t.Fatal("bad seed accepted")
	}
	for _, b := range bad.Reveal() {
		if b != 0 {
			t.Fatal("secret not wiped after a failed AddKey")
		}
	}
	good, _ := keypair.Random()
	sec := secretOf(t, good.Seed())
	if err := r.s.AddKey("Not A Valid Ref", sec); err == nil {
		t.Fatal("invalid key ref accepted")
	}
	if _, err := NewFileSigner("", Policy{}, nil, nil); err == nil {
		t.Fatal("signer without policy limits or audit constructed")
	}
}
