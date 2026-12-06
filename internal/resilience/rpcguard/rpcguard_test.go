package rpcguard_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"
	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/network"
	protocol "github.com/stellar/go-stellar-sdk/protocols/rpc"
	"github.com/stellar/go-stellar-sdk/txnbuild"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/reconciler"
	"contractops/internal/execution/simulator"
	"contractops/internal/execution/submitter"
	cb "contractops/internal/resilience/circuitbreaker"
	"contractops/internal/resilience/retry"
	"contractops/internal/resilience/rpcguard"
	"contractops/internal/testutil/fakerpc"
)

// instant is a clock whose Sleep returns at once but moves time forward.
type instant struct {
	*clock.Fake
	slept []time.Duration
}

func (c *instant) Sleep(_ context.Context, d time.Duration) error {
	c.slept = append(c.slept, d)
	c.Fake.Advance(d)
	return nil
}

type rig struct {
	srv    *fakerpc.Server
	clk    *instant
	client *rpcclient.Client
	g      rpcguard.Guard
	br     *cb.Breaker
	kp     *keypair.Full
}

func newRig(t *testing.T, attempts, threshold int) *rig {
	t.Helper()
	srv := fakerpc.New(t)
	clk := &instant{Fake: clock.NewFake(time.Unix(1_800_000_000, 0))}
	kp, _ := keypair.Random()
	srv.SetAccount(kp.Address(), 9)
	br := cb.New(cb.Config{FailureThreshold: threshold, Window: time.Minute, OpenTimeout: 30 * time.Second, HalfOpenMaxCalls: 1,
		Counts: rpcguard.CountsAsEndpointFailure}, clk)
	g := rpcguard.Guard{Breaker: br, Retrier: retry.Retrier{
		Policy: retry.Policy{MaxAttempts: attempts, Initial: 100 * time.Millisecond, Max: time.Second, Multiplier: 2, Jitter: 0},
		Clock:  clk}}
	return &rig{srv: srv, clk: clk, client: rpcclient.NewClient(srv.URL, &http.Client{Timeout: 200 * time.Millisecond}), g: g, br: br, kp: kp}
}

func (r *rig) signed(t *testing.T) execution.SignedTx {
	t.Helper()
	b := builder.NewTxBuilder(builder.Config{TTL: time.Minute}, r.clk)
	u, err := b.Build(context.Background(), execution.Call{Deployment: registry.Deployment{ContractID: "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"},
		Method: "deposit", SourceAccount: r.kp.Address()}, 10)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := txnbuild.TransactionFromXDR(u.EnvelopeXDR)
	tx, _ := g.Transaction()
	st, _ := tx.Sign(network.TestNetworkPassphrase, r.kp)
	env, _ := st.Base64()
	h, _ := st.HashHex(network.TestNetworkPassphrase)
	return execution.SignedTx{PreparedTx: execution.PreparedTx{TxHash: h, SourceAccount: r.kp.Address(), Sequence: 10}, SignedEnvelopeXDR: env}
}

func TestReadsAreRetriedUntilTheNodeAnswers(t *testing.T) {
	r := newRig(t, 4, 10)
	seq := rpcguard.Sequence{Inner: builder.RPCSequenceSource{L: r.client}, G: r.g}
	r.srv.Inject("getLedgerEntries", fakerpc.FaultHTTP500, fakerpc.FaultDrop)
	n, err := seq.NextSequence(context.Background(), r.kp.Address())
	if err != nil || n != 10 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if c := r.srv.Calls("getLedgerEntries"); c != 3 {
		t.Fatalf("%d calls, want 3 (two failures and one success)", c)
	}
	if len(r.clk.slept) != 2 || r.clk.slept[0] != 100*time.Millisecond || r.clk.slept[1] != 200*time.Millisecond {
		t.Fatalf("back-off = %v", r.clk.slept)
	}
}

func TestReadsGiveUpAfterTheBudgetAndSayHow(t *testing.T) {
	r := newRig(t, 3, 10)
	lk := rpcguard.Lookup{Inner: r.client, G: r.g}
	r.srv.Inject("getTransaction", fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500)
	_, err := lk.GetTransaction(context.Background(), protocol.GetTransactionRequest{Hash: "aa"})
	var ex *retry.ExhaustedError
	if !errors.As(err, &ex) || ex.Attempts != 3 || r.srv.Calls("getTransaction") != 3 {
		t.Fatalf("err=%v calls=%d", err, r.srv.Calls("getTransaction"))
	}
}

func TestSimulationVerdictsAreNeitherRetriedNorCountedAgainstTheNode(t *testing.T) {
	r := newRig(t, 4, 2)
	sim := simulator.New(r.client, simulator.Config{Passphrase: network.TestNetworkPassphrase})
	g := rpcguard.Simulator{Inner: sim, G: r.g}
	r.srv.Simulate = func(string) protocol.SimulateTransactionResponse {
		return protocol.SimulateTransactionResponse{Error: "HostError: Error(Contract, #3)"}
	}
	b := builder.NewTxBuilder(builder.Config{TTL: time.Minute}, r.clk)
	u, _ := b.Build(context.Background(), execution.Call{Deployment: registry.Deployment{ContractID: "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"},
		Method: "deposit", SourceAccount: r.kp.Address()}, 10)
	for i := 0; i < 5; i++ {
		if _, err := g.Simulate(context.Background(), u); !errors.Is(err, simulator.ErrSimulationFailed) {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if r.srv.Calls("simulateTransaction") != 5 {
		t.Fatalf("a simulation error was retried: %d calls for 5 requests", r.srv.Calls("simulateTransaction"))
	}
	if r.br.State() != cb.Closed {
		t.Fatal("simulation errors opened the breaker; they say nothing about the node")
	}
}

func TestBreakerOpensThenFailsFastWithoutTouchingTheNode(t *testing.T) {
	r := newRig(t, 1, 3)
	lk := rpcguard.Lookup{Inner: r.client, G: r.g}
	for i := 0; i < 3; i++ {
		r.srv.Inject("getTransaction", fakerpc.FaultHTTP500)
		lk.GetTransaction(context.Background(), protocol.GetTransactionRequest{Hash: "aa"})
	}
	if r.br.State() != cb.Open {
		t.Fatalf("state = %v", r.br.State())
	}
	before := r.srv.Calls("getTransaction")
	_, err := lk.GetTransaction(context.Background(), protocol.GetTransactionRequest{Hash: "aa"})
	if !errors.Is(err, cb.ErrOpen) || r.srv.Calls("getTransaction") != before {
		t.Fatalf("err=%v node calls %d -> %d", err, before, r.srv.Calls("getTransaction"))
	}
	// An open breaker is not retried in a loop either.
	r2 := newRig(t, 5, 1)
	r2.srv.Inject("getLedgerEntries", fakerpc.FaultHTTP500)
	seq := rpcguard.Sequence{Inner: builder.RPCSequenceSource{L: r2.client}, G: rpcguard.Guard{Breaker: r2.br, Retrier: retry.Retrier{
		Policy: retry.Policy{MaxAttempts: 1}, Clock: r2.clk}}}
	seq.NextSequence(context.Background(), r2.kp.Address())
	if _, err := seq.NextSequence(context.Background(), r2.kp.Address()); !errors.Is(err, cb.ErrOpen) {
		t.Fatalf("err = %v", err)
	}
	// After the open timeout one probe goes through and closes the breaker.
	r.clk.Advance(31 * time.Second)
	if _, err := lk.GetTransaction(context.Background(), protocol.GetTransactionRequest{Hash: "aa"}); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if r.br.State() != cb.Closed {
		t.Fatalf("state = %v", r.br.State())
	}
}

func TestSendIsNeverRetriedAndAmbiguityFeedsTheBreaker(t *testing.T) {
	r := newRig(t, 5, 2)
	sub := rpcguard.Submitter{Inner: submitter.New(r.client), Breaker: r.br}
	tx := r.signed(t)
	r.srv.Inject("sendTransaction", fakerpc.FaultProcessThenDrop)
	res, err := sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeAmbiguous || r.srv.Calls("sendTransaction") != 1 {
		t.Fatalf("res=%+v err=%v calls=%d", res, err, r.srv.Calls("sendTransaction"))
	}
	r.srv.Inject("sendTransaction", fakerpc.FaultHTTP500)
	res, _ = sub.Submit(context.Background(), tx)
	if res.Outcome != submitter.OutcomeAmbiguous || r.srv.Calls("sendTransaction") != 2 {
		t.Fatalf("res=%+v calls=%d", res, r.srv.Calls("sendTransaction"))
	}
	if r.br.State() != cb.Open {
		t.Fatalf("two ambiguous sends should open the breaker, state = %v", r.br.State())
	}
	// Open: nothing is sent, and the answer says so truthfully.
	res, err = sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeTryAgainLater || !res.Outcome.Definitive() || r.srv.Calls("sendTransaction") != 2 {
		t.Fatalf("open breaker: res=%+v err=%v calls=%d", res, err, r.srv.Calls("sendTransaction"))
	}
	// Probe after the timeout: the real send happens and closes the breaker. The node did process the
	// first (answer-lost) send, so the same envelope now comes back as DUPLICATE: same hash, applied once.
	r.clk.Advance(31 * time.Second)
	res, err = sub.Submit(context.Background(), tx)
	if err != nil || res.Outcome != submitter.OutcomeDuplicate || r.br.State() != cb.Closed || len(r.srv.SentHashes()) != 1 {
		t.Fatalf("probe: res=%+v err=%v state=%v", res, err, r.br.State())
	}
}

func TestDefinitiveSendAnswersDoNotTripTheBreaker(t *testing.T) {
	r := newRig(t, 1, 2)
	sub := rpcguard.Submitter{Inner: submitter.New(r.client), Breaker: r.br}
	tx := r.signed(t)
	for i := 0; i < 4; i++ {
		r.srv.Inject("sendTransaction", fakerpc.FaultTryAgainLater)
		if res, _ := sub.Submit(context.Background(), tx); res.Outcome != submitter.OutcomeTryAgainLater {
			t.Fatalf("res = %+v", res)
		}
	}
	if r.br.State() != cb.Closed {
		t.Fatal("TRY_AGAIN_LATER is an answer, not an outage")
	}
}

func TestHashMismatchPassesThroughUncounted(t *testing.T) {
	r := newRig(t, 1, 1)
	sub := rpcguard.Submitter{Inner: lying{}, Breaker: r.br}
	if _, err := sub.Submit(context.Background(), r.signed(t)); !errors.Is(err, submitter.ErrHashMismatch) {
		t.Fatalf("err = %v", err)
	}
	if r.br.State() != cb.Closed {
		t.Fatal("a hash mismatch opened the breaker")
	}
}

type lying struct{}

func (lying) Submit(context.Context, execution.SignedTx) (submitter.Result, error) {
	return submitter.Result{Outcome: submitter.OutcomeAmbiguous}, submitter.ErrHashMismatch
}

var _ reconciler.RPC = rpcguard.Lookup{}
