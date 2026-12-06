package executor_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"

	"contractops/internal/clock"
	"contractops/internal/config"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/executor"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/reconciler"
	"contractops/internal/execution/signer"
	"contractops/internal/execution/simulator"
	"contractops/internal/execution/submitter"
	"contractops/internal/resilience/circuitbreaker"
	"contractops/internal/resilience/retry"
	"contractops/internal/resilience/rpcguard"
	"contractops/internal/storage"
	"contractops/internal/testutil/fakerpc"
	"contractops/internal/testutil/opfix"
)

// stubRegistry is a registry whose active view tests can swap.
type stubRegistry struct {
	mu   sync.Mutex
	view *registry.View
}

func (s *stubRegistry) set(d registry.Deployment) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.view = &registry.View{Revision: 1, Deployments: map[registry.Key]registry.Deployment{{Network: d.Network, Name: d.Name}: d}}
}
func (s *stubRegistry) Current() *registry.View { s.mu.Lock(); defer s.mu.Unlock(); return s.view }
func (s *stubRegistry) Resolve(_ context.Context, n, name string) (registry.Deployment, error) {
	d, ok := s.Current().Lookup(n, name)
	if !ok {
		return registry.Deployment{}, registry.ErrNotRegistered
	}
	return d, nil
}
func (s *stubRegistry) History(context.Context, string, string) ([]registry.Deployment, error) {
	return nil, nil
}

type rig struct {
	t      *testing.T
	f      *opfix.Fixture
	srv    *fakerpc.Server
	clk    *clock.Fake
	reg    *stubRegistry
	kp     *keypair.Full
	br     *circuitbreaker.Breaker
	ex     *executor.Executor
	rec    *reconciler.Reconciler
	client *rpcclient.Client
	deps   executor.Deps
}

type opt func(*rigOpts)
type rigOpts struct {
	guarded   bool
	cfg       executor.Config
	allow     func(string) bool
	authorize executor.Authorizer
}

func newRig(t *testing.T, opts ...opt) *rig {
	t.Helper()
	var o rigOpts
	o.allow = func(id string) bool { return id == opfix.ContractID }
	o.cfg = executor.Config{Worker: "w1", Lease: 20 * time.Second, RetryDelay: 2 * time.Second, ResendDelay: 2 * time.Second}
	for _, f := range opts {
		f(&o)
	}
	f := opfix.New(t)
	srv := fakerpc.New(t)
	kp, _ := keypair.Random()
	srv.SetAccount(kp.Address(), 9)
	clk := clock.NewFake(time.Now())
	client := rpcclient.NewClient(srv.URL, &http.Client{Timeout: 300 * time.Millisecond})

	sg, err := signer.NewFileSigner(network.TestNetworkPassphrase,
		signer.Policy{MaxFee: 10_000_000, MaxTTL: 5 * time.Minute, AllowContract: o.allow}, clk, f.DB.Repos().Audit())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(kp.Seed()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sec, err := config.SignerSource{KeyFile: path}.Load(os.LookupEnv)
	if err != nil {
		t.Fatal(err)
	}
	if err := sg.AddKey("service", sec); err != nil {
		t.Fatal(err)
	}
	reg := &stubRegistry{}
	reg.set(f.Deployment)

	deps := executor.Deps{
		UoW: f.DB, Registry: reg, Signer: sg,
		Builder:   builder.NewTxBuilder(builder.Config{TTL: time.Minute}, clk),
		Sequence:  builder.RPCSequenceSource{L: client},
		Simulator: simulator.New(client, simulator.Config{Passphrase: network.TestNetworkPassphrase}),
		Submitter: submitter.New(client), Clock: clk, NetworkPassphrase: network.TestNetworkPassphrase,
		Authorize: o.authorize,
	}
	var br *circuitbreaker.Breaker
	var lookup reconciler.RPC = client
	if o.guarded {
		// One breaker per RPC endpoint, shared by every adapter, exactly as the worker wires it.
		br = circuitbreaker.New(circuitbreaker.Config{FailureThreshold: 2, Window: time.Minute, OpenTimeout: 30 * time.Second,
			Counts: rpcguard.CountsAsEndpointFailure}, clk)
		g := rpcguard.Guard{Breaker: br, Retrier: retry.Retrier{Clock: instantSleep{clk},
			Policy: retry.Policy{MaxAttempts: 2, Initial: time.Millisecond, Multiplier: 1}}}
		deps.Sequence = rpcguard.Sequence{Inner: deps.Sequence, G: g}
		deps.Simulator = rpcguard.Simulator{Inner: deps.Simulator, G: g}
		deps.Submitter = rpcguard.Submitter{Inner: deps.Submitter, Breaker: br}
		lookup = rpcguard.Lookup{Inner: client, G: g}
	}
	ex, err := executor.New(deps, o.cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := reconciler.New(f.DB, reconciler.NewChecker(lookup, 0), clk, reconciler.Config{Worker: "r1", PollInterval: time.Second}, nil)
	return &rig{t: t, f: f, srv: srv, clk: clk, reg: reg, kp: kp, br: br, ex: ex, rec: rec, client: client, deps: deps}
}

func (r *rig) op(id string) storage.Operation {
	r.t.Helper()
	op, err := r.f.Ops().Get(context.Background(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	return op
}

func (r *rig) run() bool {
	r.t.Helper()
	worked, err := r.ex.RunOnce(context.Background())
	if err != nil {
		r.t.Fatalf("RunOnce: %v", err)
	}
	return worked
}

func (r *rig) states(id string) []operation.State {
	ev, err := r.f.Ops().Events(context.Background(), id)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []operation.State
	for _, e := range ev {
		out = append(out, e.To)
	}
	return out
}

func (r *rig) lastEvent(id string) storage.OperationEvent {
	ev, _ := r.f.Ops().Events(context.Background(), id)
	return ev[len(ev)-1]
}

func equal(a, b []operation.State) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestHappyPathFromReceivedToConfirmed(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	if !r.run() {
		t.Fatal("nothing claimed")
	}
	got := r.op(op.ID)
	want := []operation.State{operation.Received, operation.Validating, operation.Simulating, operation.Signing, operation.Submitted}
	if got.State != operation.Submitted || !equal(r.states(op.ID), want) {
		t.Fatalf("state=%s events=%v", got.State, r.states(op.ID))
	}
	if got.SendOutcome != "ACCEPTED" || got.SendCount != 1 || got.TxHash == "" || got.SignedEnvelopeXDR == "" ||
		got.SourceAccount != r.kp.Address() || got.Sequence != 10 || got.ContractID != opfix.ContractID || got.SubmittedAfterLedger == 0 {
		t.Fatalf("persisted op = %+v", got)
	}
	if !r.srv.Received(got.TxHash) || r.srv.Calls("sendTransaction") != 1 {
		t.Fatalf("node received=%v sends=%d", r.srv.Received(got.TxHash), r.srv.Calls("sendTransaction"))
	}
	if got.LeasedBy != "" {
		t.Fatalf("claim must be released for the reconciler, leased by %q", got.LeasedBy)
	}
	if r.run() {
		t.Fatal("an accepted operation belongs to the reconciler, not the executor")
	}
	// The reconciler finishes the job and the account is free again.
	r.srv.Confirm(got.TxHash, true)
	if worked, err := r.rec.ReconcileOnce(context.Background()); !worked || err != nil {
		t.Fatalf("reconcile: %v %v", worked, err)
	}
	if s := r.op(op.ID).State; s != operation.Confirmed {
		t.Fatalf("state = %s", s)
	}
	if err := r.f.DB.Repos().Leases().Acquire(context.Background(), r.kp.Address(), r.f.Create(t, "probe").ID, time.Minute, r.clk.Now()); err != nil {
		t.Fatalf("account lease not released after confirmation: %v", err)
	}
	atts, _ := r.f.Ops().Attempts(context.Background(), op.ID)
	if len(atts) != 1 || atts[0].TxHash != got.TxHash {
		t.Fatalf("attempts = %+v", atts)
	}
}

func TestTheTransactionIsDurableBeforeItIsSent(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	var seenInDB storage.Operation
	// While the node is "receiving" the transaction, read what the database already holds.
	r.srv.OnSend = func(hash string) {
		seenInDB, _ = r.f.Ops().Get(context.Background(), op.ID)
	}
	r.run()
	if seenInDB.State != operation.Submitted || seenInDB.TxHash == "" || seenInDB.SignedEnvelopeXDR == "" {
		t.Fatalf("at send time the database held %s with hash %q", seenInDB.State, seenInDB.TxHash)
	}
	if seenInDB.TxHash != r.op(op.ID).TxHash {
		t.Fatal("hash changed after sending")
	}
}

func TestAmbiguousSendIsNeverResentAndTheReconcilerSettlesIt(t *testing.T) {
	for name, fault := range map[string]fakerpc.Fault{
		"hang (timeout)": fakerpc.FaultHang, "answer lost after processing": fakerpc.FaultProcessThenDrop,
		"connection dropped": fakerpc.FaultDrop, "http 500": fakerpc.FaultHTTP500,
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			op := r.f.Create(t, "k1")
			r.srv.Inject("sendTransaction", fault)
			r.run()
			got := r.op(op.ID)
			if got.State != operation.PendingReconciliation || got.SendOutcome != "AMBIGUOUS" {
				t.Fatalf("state=%s outcome=%s", got.State, got.SendOutcome)
			}
			for i := 0; i < 3; i++ {
				r.clk.Advance(time.Minute)
				if r.run() {
					t.Fatal("the executor must not touch a PENDING_RECONCILIATION operation")
				}
			}
			if n := r.srv.Calls("sendTransaction"); n != 1 {
				t.Fatalf("sendTransaction was called %d times; an ambiguous send must never be repeated", n)
			}
			if len(r.srv.SentHashes()) > 1 {
				t.Fatalf("node holds %d transactions", len(r.srv.SentHashes()))
			}
			// The chain decides.
			if r.srv.Received(got.TxHash) {
				r.srv.Confirm(got.TxHash, true)
				r.clk.Advance(2 * time.Second)
				r.rec.ReconcileOnce(context.Background())
				if s := r.op(op.ID).State; s != operation.Confirmed {
					t.Fatalf("state = %s", s)
				}
			}
			if r.lastEvent(op.ID).ReasonCode == "" {
				t.Fatal("event without reason")
			}
		})
	}
}

func TestCancelledContextDuringSendStillRecordsTheOutcome(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.srv.Inject("sendTransaction", fakerpc.FaultHang)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := r.ex.RunOnce(ctx); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	got := r.op(op.ID)
	if got.State != operation.PendingReconciliation || got.SendOutcome != "AMBIGUOUS" {
		t.Fatalf("state=%s outcome=%q: a shutdown during send lost the outcome", got.State, got.SendOutcome)
	}
}

func TestTryAgainLaterResendsTheExactStoredEnvelopeAfterTheDelay(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.srv.Inject("sendTransaction", fakerpc.FaultTryAgainLater)
	r.run()
	first := r.op(op.ID)
	if first.State != operation.Submitted || first.SendOutcome != "TRY_AGAIN_LATER" || r.srv.Received(first.TxHash) {
		t.Fatalf("after first send: state=%s outcome=%s received=%v", first.State, first.SendOutcome, r.srv.Received(first.TxHash))
	}
	if r.run() {
		t.Fatal("the resend must wait for the back-off, not spin")
	}
	r.clk.Advance(3 * time.Second)
	if !r.run() {
		t.Fatal("the resend never came")
	}
	second := r.op(op.ID)
	if second.TxHash != first.TxHash || second.SignedEnvelopeXDR != first.SignedEnvelopeXDR || second.Sequence != first.Sequence {
		t.Fatal("a resend must use the stored envelope, not a rebuilt one")
	}
	if second.SendOutcome != "ACCEPTED" || second.SendCount != 2 || second.Attempt != 1 {
		t.Fatalf("second = outcome %s count %d attempt %d", second.SendOutcome, second.SendCount, second.Attempt)
	}
	if got := r.srv.SentHashes(); len(got) != 1 || got[0] != first.TxHash {
		t.Fatalf("node saw %v", got)
	}
}

func TestTryAgainLaterForeverFailsOnlyBecauseItWasNeverQueued(t *testing.T) {
	r := newRig(t, func(o *rigOpts) { o.cfg.MaxResend = 2 })
	op := r.f.Create(t, "k1")
	r.srv.Inject("sendTransaction", fakerpc.FaultTryAgainLater, fakerpc.FaultTryAgainLater, fakerpc.FaultTryAgainLater)
	for i := 0; i < 4 && !r.op(op.ID).State.Terminal(); i++ {
		r.run()
		r.clk.Advance(10 * time.Second)
	}
	got := r.op(op.ID)
	if got.State != operation.Failed || r.lastEvent(op.ID).ReasonCode != "SEND_NOT_ACCEPTED" {
		t.Fatalf("state=%s reason=%s", got.State, r.lastEvent(op.ID).ReasonCode)
	}
	if len(r.srv.SentHashes()) != 0 {
		t.Fatal("the node must never have queued it")
	}
}

func TestBadSequenceBuildsAFreshTransactionWithANewHash(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	bumped := false
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		if !bumped { // another party used our sequence while we were simulating
			bumped = true
			r.srv.SetAccount(r.kp.Address(), 19)
		}
		return fakerpc.DefaultSimulation(1100)
	}
	r.run()
	got := r.op(op.ID)
	if got.State != operation.Submitted || got.Attempt != 2 || got.Sequence != 20 || got.SendOutcome != "ACCEPTED" {
		t.Fatalf("state=%s attempt=%d seq=%d outcome=%s", got.State, got.Attempt, got.Sequence, got.SendOutcome)
	}
	atts, _ := r.f.Ops().Attempts(context.Background(), op.ID)
	if len(atts) != 2 || atts[0].TxHash == atts[1].TxHash || atts[0].SendOutcome != "REJECTED" || atts[1].SendOutcome != "ACCEPTED" {
		t.Fatalf("attempts = %+v", atts)
	}
	if r.srv.Received(atts[0].TxHash) || !r.srv.Received(atts[1].TxHash) {
		t.Fatal("only the second transaction may exist on the node")
	}
	if !equal(r.states(op.ID), []operation.State{operation.Received, operation.Validating, operation.Simulating, operation.Signing,
		operation.Submitted, operation.Simulating, operation.Signing, operation.Submitted}) {
		t.Fatalf("events = %v", r.states(op.ID))
	}
}

func TestBadSequenceStopsAfterMaxAttempts(t *testing.T) {
	r := newRig(t, func(o *rigOpts) { o.cfg.MaxAttempts = 1 })
	op := r.f.Create(t, "k1")
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		r.srv.SetAccount(r.kp.Address(), 19)
		return fakerpc.DefaultSimulation(1100)
	}
	r.run()
	got := r.op(op.ID)
	if got.State != operation.Failed || got.ErrorCode != "SEND_REJECTED" || got.ResultXDR == "" {
		t.Fatalf("state=%s code=%s result=%q", got.State, got.ErrorCode, got.ResultXDR)
	}
	if !strings.Contains(got.ErrorDetail, "TxBadSeq") && !strings.Contains(strings.ToLower(got.ErrorDetail), "bad") {
		t.Fatalf("detail = %q", got.ErrorDetail)
	}
}

func TestCrashRecovery(t *testing.T) {
	t.Run("SUBMITTED with no recorded send is parked, never sent blind", func(t *testing.T) {
		r := newRig(t)
		op := r.f.ToSubmitted(t, "k1", opfix.Tx{Hash: strings.Repeat("a", 64), Account: r.kp.Address(), MaxTime: r.clk.Now().Unix() + 60}, "")
		r.run()
		if s := r.op(op.ID).State; s != operation.PendingReconciliation {
			t.Fatalf("state = %s", s)
		}
		if r.srv.Calls("sendTransaction") != 0 {
			t.Fatal("recovery sent a transaction it could not account for")
		}
	})
	t.Run("SIGNING means nothing was sent: fail it", func(t *testing.T) {
		r := newRig(t)
		op := r.f.Create(t, "k1")
		r.f.Move(t, op.ID, operation.Received, operation.Validating, operation.Data{Actor: "dead", ReasonCode: "CLAIMED"})
		r.f.Move(t, op.ID, operation.Validating, operation.Simulating, operation.Data{Actor: "dead", ReasonCode: "VALIDATED",
			DeploymentID: r.f.Deployment.ID, ContractID: opfix.ContractID, WasmHash: opfix.WasmV1, SourceAccount: r.kp.Address()})
		r.f.Move(t, op.ID, operation.Simulating, operation.Signing, operation.Data{Actor: "dead", ReasonCode: "ASSEMBLED"})
		r.run()
		got := r.op(op.ID)
		if got.State != operation.Failed || got.ErrorCode != "SIGNING_INTERRUPTED" || r.srv.Calls("sendTransaction") != 0 {
			t.Fatalf("state=%s code=%s sends=%d", got.State, got.ErrorCode, r.srv.Calls("sendTransaction"))
		}
	})
	t.Run("a SUBMITTED operation with a recorded ambiguous send is parked", func(t *testing.T) {
		r := newRig(t)
		op := r.f.ToSubmitted(t, "k1", opfix.Tx{Hash: strings.Repeat("b", 64), Account: r.kp.Address(), MaxTime: r.clk.Now().Unix() + 60}, "AMBIGUOUS")
		r.run()
		if s := r.op(op.ID).State; s != operation.PendingReconciliation || r.srv.Calls("sendTransaction") != 0 {
			t.Fatalf("state=%s sends=%d", s, r.srv.Calls("sendTransaction"))
		}
	})
	t.Run("a recorded rejection is acted on after a restart", func(t *testing.T) {
		r := newRig(t)
		op := r.f.ToSubmitted(t, "k1", opfix.Tx{Hash: strings.Repeat("c", 64), Account: r.kp.Address(), MaxTime: r.clk.Now().Unix() + 60}, "")
		if err := r.f.Ops().RecordSend(context.Background(), op.ID, 1, storage.SendRecord{Outcome: "REJECTED", ErrorXDR: fakerpc.TxBadSeqResult(), At: time.Now()}); err != nil {
			t.Fatal(err)
		}
		// The executor needs a lease on the account like a real run would have held.
		if err := r.f.DB.Repos().Leases().Acquire(context.Background(), r.kp.Address(), op.ID, time.Minute, r.clk.Now()); err != nil {
			t.Fatal(err)
		}
		r.run()
		got := r.op(op.ID)
		if got.Attempt != 2 || got.State != operation.Submitted {
			t.Fatalf("state=%s attempt=%d", got.State, got.Attempt)
		}
	})
	t.Run("a half-done SIMULATING step is simply redone", func(t *testing.T) {
		r := newRig(t)
		op := r.f.Create(t, "k1")
		r.f.Move(t, op.ID, operation.Received, operation.Validating, operation.Data{Actor: "dead", ReasonCode: "CLAIMED"})
		if err := r.f.DB.Repos().Leases().Acquire(context.Background(), r.kp.Address(), op.ID, time.Minute, r.clk.Now()); err != nil {
			t.Fatal(err)
		}
		r.f.Move(t, op.ID, operation.Validating, operation.Simulating, operation.Data{Actor: "dead", ReasonCode: "VALIDATED",
			DeploymentID: r.f.Deployment.ID, ContractID: opfix.ContractID, WasmHash: opfix.WasmV1, SourceAccount: r.kp.Address()})
		r.run()
		if got := r.op(op.ID); got.State != operation.Submitted || got.SendOutcome != "ACCEPTED" {
			t.Fatalf("state=%s outcome=%s", got.State, got.SendOutcome)
		}
	})
}

func TestRegistryChangeBeforeSigningFailsWithoutSending(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		// An in-place upgrade lands while we are simulating.
		next := r.f.Deployment
		next.ID, next.WasmHash, next.Generation = "00000000-0000-0000-0000-000000000099", opfix.WasmV2, 2
		r.reg.set(next)
		return fakerpc.DefaultSimulation(1100)
	}
	r.run()
	got := r.op(op.ID)
	if got.State != operation.Failed || got.ErrorCode != "REGISTRY_CHANGED" || r.srv.Calls("sendTransaction") != 0 || got.TxHash != "" {
		t.Fatalf("state=%s code=%s sends=%d hash=%q", got.State, got.ErrorCode, r.srv.Calls("sendTransaction"), got.TxHash)
	}
	if err := r.f.DB.Repos().Leases().Acquire(context.Background(), r.kp.Address(), r.f.Create(t, "probe").ID, time.Minute, r.clk.Now()); err != nil {
		t.Fatalf("lease not released after failure: %v", err)
	}
}

func TestOperationStaysPinnedToItsDeploymentOnceSubmitted(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.run()
	before := r.op(op.ID)
	next := r.f.Deployment
	next.ID, next.WasmHash = "00000000-0000-0000-0000-000000000099", opfix.WasmV2
	r.reg.set(next) // upgrade after SUBMITTED: must not matter
	r.srv.Confirm(before.TxHash, true)
	r.rec.ReconcileOnce(context.Background())
	after := r.op(op.ID)
	if after.State != operation.Confirmed || after.DeploymentID != before.DeploymentID || after.WasmHash != opfix.WasmV1 {
		t.Fatalf("state=%s deployment=%s wasm=%s", after.State, after.DeploymentID, after.WasmHash)
	}
}

func TestPermanentRefusalsFailBeforeAnythingIsBuilt(t *testing.T) {
	cases := map[string]struct {
		n    storage.NewOperation
		code string
		opts []opt
	}{
		"unknown contract": {storage.NewOperation{IdempotencyKey: "a", ContractName: "nope"}, "UNKNOWN_CONTRACT", nil},
		"bad args":         {storage.NewOperation{IdempotencyKey: "b", Args: []byte(`[{"type":"i128","value":"x"}]`)}, "BAD_ARGS", nil},
		"unknown key":      {storage.NewOperation{IdempotencyKey: "c", KeyRef: "ghost"}, "UNKNOWN_KEY", nil},
		"policy denies": {storage.NewOperation{IdempotencyKey: "d"}, "POLICY_DENIED", []opt{func(o *rigOpts) {
			o.authorize = func(context.Context, storage.Operation, registry.Deployment) error { return os.ErrPermission }
		}}},
		"signer policy denies the contract": {storage.NewOperation{IdempotencyKey: "e"}, "SIGNER_REFUSED", []opt{func(o *rigOpts) {
			o.allow = func(string) bool { return false }
		}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, c.opts...)
			op := r.f.CreateOp(t, c.n)
			r.run()
			got := r.op(op.ID)
			if got.State != operation.Failed || got.ErrorCode != c.code {
				t.Fatalf("state=%s code=%s detail=%q", got.State, got.ErrorCode, got.ErrorDetail)
			}
			if r.srv.Calls("sendTransaction") != 0 || got.TxHash != "" {
				t.Fatal("a refused operation must leave nothing behind")
			}
		})
	}
}

func TestSimulationErrorsAreReportedAndNotRetried(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		return protocol.SimulateTransactionResponse{Error: "HostError: Error(Contract, #3)"}
	}
	r.run()
	got := r.op(op.ID)
	if got.State != operation.Failed || got.ErrorCode != "SIMULATION_FAILED" || !strings.Contains(got.ErrorDetail, "Contract, #3") {
		t.Fatalf("state=%s code=%s detail=%q", got.State, got.ErrorCode, got.ErrorDetail)
	}
	if r.srv.Calls("simulateTransaction") != 1 {
		t.Fatalf("simulated %d times", r.srv.Calls("simulateTransaction"))
	}
}

func TestRPCOutageBeforeSendWaitsThenSucceedsOrGivesUp(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		r := newRig(t)
		op := r.f.Create(t, "k1")
		r.srv.Inject("simulateTransaction", fakerpc.FaultHTTP500)
		r.run()
		if s := r.op(op.ID).State; s != operation.Simulating {
			t.Fatalf("state = %s", s)
		}
		if r.run() {
			t.Fatal("must wait before retrying")
		}
		r.clk.Advance(3 * time.Second)
		r.run()
		if s := r.op(op.ID).State; s != operation.Submitted {
			t.Fatalf("state = %s", s)
		}
	})
	t.Run("gives up when too old, having sent nothing", func(t *testing.T) {
		r := newRig(t, func(o *rigOpts) { o.cfg.MaxPreSendAge = time.Minute })
		op := r.f.Create(t, "k1")
		r.srv.Inject("simulateTransaction", fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500)
		r.run()
		r.clk.Advance(2 * time.Minute)
		r.run()
		got := r.op(op.ID)
		if got.State != operation.Failed || got.ErrorCode != "RPC_UNAVAILABLE" || r.srv.Calls("sendTransaction") != 0 {
			t.Fatalf("state=%s code=%s", got.State, got.ErrorCode)
		}
	})
}

func TestOneAccountOneTransactionAtATime(t *testing.T) {
	r := newRig(t)
	a := r.f.Create(t, "k1")
	b := r.f.Create(t, "k2")
	r.run() // drives a to SUBMITTED
	r.run() // b: the account is reserved by a's unresolved transaction
	if s := r.op(a.ID).State; s != operation.Submitted {
		t.Fatalf("a = %s", s)
	}
	if s := r.op(b.ID).State; s != operation.Validating {
		t.Fatalf("b = %s, it must wait for the account", s)
	}
	if r.srv.Calls("sendTransaction") != 1 {
		t.Fatal("b sent while a was unresolved")
	}
	// Even a long wait does not let b take over a's lease while a is unresolved.
	r.clk.Advance(time.Hour)
	r.run()
	if s := r.op(b.ID).State; s.Terminal() && r.op(b.ID).ErrorCode != "ACCOUNT_BUSY" {
		t.Fatalf("b = %s", s)
	}
	if r.srv.Calls("sendTransaction") != 1 {
		t.Fatal("b sent while a was unresolved")
	}
}

func TestSecondOperationRunsAfterTheFirstIsResolved(t *testing.T) {
	r := newRig(t)
	a := r.f.Create(t, "k1")
	b := r.f.Create(t, "k2")
	r.run()
	r.run()
	ta := r.op(a.ID).TxHash
	r.srv.Confirm(ta, true)
	r.srv.SetAccount(r.kp.Address(), 10)
	r.rec.ReconcileOnce(context.Background())
	r.clk.Advance(3 * time.Second)
	r.run()
	gb := r.op(b.ID)
	if gb.State != operation.Submitted || gb.Sequence != 11 || gb.TxHash == ta {
		t.Fatalf("b: state=%s seq=%d", gb.State, gb.Sequence)
	}
}

func TestTwoWorkersNeverSendTheSameOperationTwice(t *testing.T) {
	r := newRig(t)
	other, err := executor.New(r.deps, executor.Config{Worker: "w2", Lease: 20 * time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	op := r.f.Create(t, "k1")
	var wg sync.WaitGroup
	for _, e := range []*executor.Executor{r.ex, other} {
		wg.Add(1)
		go func(e *executor.Executor) {
			defer wg.Done()
			e.RunOnce(context.Background())
		}(e)
	}
	wg.Wait()
	if n := r.srv.Calls("sendTransaction"); n != 1 {
		t.Fatalf("sendTransaction called %d times", n)
	}
	if s := r.op(op.ID).State; s != operation.Submitted {
		t.Fatalf("state = %s", s)
	}
}

func TestNoSecretsInOperationsEventsOrAudit(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")
	r.run()
	seed := r.kp.Seed()
	got := r.op(op.ID)
	ev, _ := r.f.Ops().Events(context.Background(), op.ID)
	blob := got.ErrorDetail + got.SignedEnvelopeXDR + got.KeyRef.String()
	for _, e := range ev {
		blob += e.Detail + e.ReasonCode + e.Actor
	}
	var auditBlob string
	rows, err := r.f.DB.Pool().Query(context.Background(), `SELECT details::text || action FROM audit_events`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		auditBlob += s
		n++
	}
	if n == 0 {
		t.Fatal("signing left no audit record")
	}
	if strings.Contains(blob+auditBlob, seed) || strings.Contains(blob+auditBlob, "S"+seed[1:8]) {
		t.Fatal("key material leaked into the database")
	}
}

// instantSleep makes the in-call retry back-off cost no wall time.
type instantSleep struct{ *clock.Fake }

func (instantSleep) Sleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

func TestOutageBeforeSendOpensTheBreakerAndNeverFailsTheOperation(t *testing.T) {
	r := newRig(t, func(o *rigOpts) { o.guarded = true })
	op := r.f.Create(t, "k1")
	r.srv.Inject("simulateTransaction", fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500)
	r.run() // two attempts, both fail: the breaker opens
	if r.br.State() != circuitbreaker.Open {
		t.Fatalf("breaker = %v", r.br.State())
	}
	if s := r.op(op.ID).State; s != operation.Simulating {
		t.Fatalf("state = %s: an outage is a reason to wait", s)
	}
	calls := r.srv.Calls("simulateTransaction")
	r.clk.Advance(3 * time.Second)
	r.run() // breaker still open: no call reaches the node
	if r.srv.Calls("simulateTransaction") != calls || r.op(op.ID).State != operation.Simulating {
		t.Fatalf("simulate calls %d -> %d, state %s", calls, r.srv.Calls("simulateTransaction"), r.op(op.ID).State)
	}
	r.clk.Advance(31 * time.Second) // open timeout over: one probe; the third injected fault is consumed by it
	r.run()
	r.clk.Advance(31 * time.Second)
	r.run()
	got := r.op(op.ID)
	if got.State != operation.Submitted || got.SendOutcome != "ACCEPTED" {
		t.Fatalf("after recovery: state=%s outcome=%s", got.State, got.SendOutcome)
	}
}

func TestOpenBreakerBeforeTheSendMeansNotSentAndTheSameEnvelopeGoesLater(t *testing.T) {
	r := newRig(t, func(o *rigOpts) { o.guarded = true })
	op := r.f.Create(t, "k1")
	trip := errors.New("node down")
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		// The node degrades right after the simulation answered: the breaker opens before the send.
		for i := 0; i < 2; i++ {
			_ = r.br.Do(context.Background(), func(context.Context) error { return trip })
		}
		return fakerpc.DefaultSimulation(1100)
	}
	r.run()
	first := r.op(op.ID)
	if first.State != operation.Submitted || first.SendOutcome != "TRY_AGAIN_LATER" || first.TxHash == "" {
		t.Fatalf("state=%s outcome=%s", first.State, first.SendOutcome)
	}
	if r.srv.Calls("sendTransaction") != 0 {
		t.Fatal("a send reached the node although its breaker was open")
	}
	r.srv.Simulate = nil
	r.clk.Advance(31 * time.Second) // breaker half-open; the back-off is over
	r.run()
	second := r.op(op.ID)
	if second.TxHash != first.TxHash || second.SignedEnvelopeXDR != first.SignedEnvelopeXDR || second.Attempt != 1 ||
		second.SendOutcome != "ACCEPTED" || second.SendCount != 2 || r.srv.Calls("sendTransaction") != 1 {
		t.Fatalf("second = outcome %s count %d attempt %d sends %d", second.SendOutcome, second.SendCount, second.Attempt, r.srv.Calls("sendTransaction"))
	}
}

func TestOpenBreakerNeverFailsOrReSendsAPendingOperation(t *testing.T) {
	r := newRig(t, func(o *rigOpts) { o.guarded = true })
	op := r.f.Create(t, "k1")
	r.srv.Inject("sendTransaction", fakerpc.FaultDrop)
	r.run()
	pending := r.op(op.ID)
	if pending.State != operation.PendingReconciliation {
		t.Fatalf("state = %s", pending.State)
	}
	// The node stops answering lookups: the breaker opens, the operation is left alone.
	r.srv.Inject("getTransaction", fakerpc.FaultHTTP500, fakerpc.FaultHTTP500) // two attempts of the first lookup open the breaker
	for i := 0; i < 3; i++ {
		r.clk.Advance(2 * time.Second)
		r.rec.ReconcileOnce(context.Background())
	}
	if r.br.State() != circuitbreaker.Open {
		t.Fatalf("breaker = %v", r.br.State())
	}
	before := r.srv.Calls("getTransaction")
	r.clk.Advance(2 * time.Second)
	r.rec.ReconcileOnce(context.Background())
	if r.srv.Calls("getTransaction") != before {
		t.Fatal("the reconciler hammered an endpoint whose breaker is open")
	}
	if s := r.op(op.ID).State; s != operation.PendingReconciliation {
		t.Fatalf("an open breaker moved a PENDING_RECONCILIATION operation to %s", s)
	}
	if r.srv.Calls("sendTransaction") != 1 {
		t.Fatal("something was sent while the operation was pending")
	}
	// Recovery: the chain answers and decides.
	r.srv.Confirm(pending.TxHash, true)
	r.clk.Advance(31 * time.Second)
	r.rec.ReconcileOnce(context.Background())
	r.clk.Advance(31 * time.Second)
	r.rec.ReconcileOnce(context.Background())
	if s := r.op(op.ID).State; s != operation.Confirmed {
		t.Fatalf("state = %s", s)
	}
}

// crashingSubmitter simulates a process that dies in the middle of the send call.
type crashingSubmitter struct{ inner submitter.Submitter }

type processDied struct{}

func (c crashingSubmitter) Submit(context.Context, execution.SignedTx) (submitter.Result, error) {
	panic(processDied{})
}

func TestWorkerDyingBetweenCommitAndSendIsRecoveredWithoutASecondTransaction(t *testing.T) {
	r := newRig(t)
	op := r.f.Create(t, "k1")

	dying := r.deps
	dying.Submitter = crashingSubmitter{}
	victim, err := executor.New(dying, executor.Config{Worker: "doomed", Lease: 20 * time.Second}, nil)
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			if p := recover(); p != nil {
				if _, ok := p.(processDied); !ok {
					panic(p)
				}
			}
		}()
		victim.RunOnce(context.Background())
	}()
	stuck := r.op(op.ID)
	if stuck.State != operation.Submitted || stuck.SendOutcome != "" || stuck.TxHash == "" || stuck.LeasedBy != "doomed" {
		t.Fatalf("after the crash: state=%s outcome=%q hash=%q lease=%q", stuck.State, stuck.SendOutcome, stuck.TxHash, stuck.LeasedBy)
	}
	if r.srv.Calls("sendTransaction") != 0 {
		t.Fatal("the crashed worker had not sent anything")
	}

	// While the dead worker's claim is still valid nobody touches the operation.
	if r.run() {
		t.Fatal("a live claim was taken over")
	}
	// The claim expires; the survivor parks the operation instead of sending blind.
	r.clk.Advance(21 * time.Second)
	if !r.run() {
		t.Fatal("the survivor never picked it up")
	}
	parked := r.op(op.ID)
	if parked.State != operation.PendingReconciliation || r.lastEvent(op.ID).ReasonCode != "SEND_STATE_UNKNOWN" || r.srv.Calls("sendTransaction") != 0 {
		t.Fatalf("state=%s reason=%s sends=%d", parked.State, r.lastEvent(op.ID).ReasonCode, r.srv.Calls("sendTransaction"))
	}
	if parked.TxHash != stuck.TxHash || parked.SignedEnvelopeXDR != stuck.SignedEnvelopeXDR {
		t.Fatal("recovery changed the stored transaction")
	}

	// The chain never saw it. Once it can no longer be included, it expires and the account is free.
	r.srv.SetLedger(1100, r.clk.Now().Unix()+int64(10*time.Minute/time.Second), 1)
	r.clk.Advance(2 * time.Second)
	r.rec.ReconcileOnce(context.Background())
	done := r.op(op.ID)
	if done.State != operation.Expired {
		t.Fatalf("state = %s", done.State)
	}
	if r.srv.Calls("sendTransaction") != 0 || len(r.srv.SentHashes()) != 0 {
		t.Fatal("a transaction was sent during recovery")
	}
	if err := r.f.DB.Repos().Leases().Acquire(context.Background(), r.kp.Address(), r.f.Create(t, "probe").ID, time.Minute, r.clk.Now()); err != nil {
		t.Fatalf("account lease not released on expiry: %v", err)
	}
}
