package reconciler_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"

	"contractops/internal/clock"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/reconciler"
	"contractops/internal/testutil/fakerpc"
	"contractops/internal/testutil/opfix"
)

const acct = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"

type rig struct {
	f   *opfix.Fixture
	srv *fakerpc.Server
	clk *clock.Fake
	rec *reconciler.Reconciler
}

func newRig(t *testing.T, cfg reconciler.Config) *rig {
	t.Helper()
	f := opfix.New(t)
	srv := fakerpc.New(t)
	clk := clock.NewFake(time.Now())
	checker := reconciler.NewChecker(rpcclient.NewClient(srv.URL, &http.Client{Timeout: 300 * time.Millisecond}), 10*time.Second)
	cfg.Worker = "r1"
	return &rig{f: f, srv: srv, clk: clk, rec: reconciler.New(f.DB, checker, clk, cfg, nil)}
}

func (r *rig) state(t *testing.T, id string) operation.State {
	t.Helper()
	op, err := r.f.Ops().Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return op.State
}

func txFor(hash string, clk clock.Clock) opfix.Tx {
	return opfix.Tx{Hash: hash, Account: acct, MaxTime: clk.Now().Unix() + 60, SubmittedAfter: 900}
}

func TestConfirmedAndFailedOnChain(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: time.Second})
	hs := map[string]string{"ok": rep("a"), "bad": rep("b")}
	ok := r.f.ToSubmitted(t, "k1", txFor(hs["ok"], r.clk), "ACCEPTED")
	bad := r.f.ToSubmitted(t, "k2", opfix.Tx{Hash: hs["bad"], Account: "GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX", MaxTime: r.clk.Now().Unix() + 60, SubmittedAfter: 900}, "DUPLICATE")
	r.srv.Confirm(hs["ok"], true)
	r.srv.Confirm(hs["bad"], false)
	for i := 0; i < 2; i++ {
		if worked, err := r.rec.ReconcileOnce(context.Background()); !worked || err != nil {
			t.Fatalf("iteration %d: worked=%v err=%v", i, worked, err)
		}
	}
	if s := r.state(t, ok.ID); s != operation.Confirmed {
		t.Fatalf("ok = %s", s)
	}
	if s := r.state(t, bad.ID); s != operation.Failed {
		t.Fatalf("bad = %s", s)
	}
	if worked, _ := r.rec.ReconcileOnce(context.Background()); worked {
		t.Fatal("terminal operations must never be claimed again")
	}
	got, _ := r.f.Ops().Get(context.Background(), ok.ID)
	if got.ResultXDR == "" || got.ErrorCode != "" {
		t.Fatalf("confirmed op result/error: %+v", got)
	}
	ev, _ := r.f.Ops().Events(context.Background(), ok.ID)
	last := ev[len(ev)-1]
	if last.To != operation.Confirmed || last.ReasonCode != reconciler.ReasonOnChainSuccess || last.Actor != "reconciler:r1" {
		t.Fatalf("last event = %+v", last)
	}
}

func rep(c string) string {
	s := ""
	for i := 0; i < 64; i++ {
		s += c
	}
	return s
}

func TestPendingIsLeftAloneUntilThePollIntervalPasses(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: 5 * time.Second, ConfirmDeadline: time.Hour})
	op := r.f.ToSubmitted(t, "k1", txFor(rep("c"), r.clk), "ACCEPTED")
	r.srv.SetLedger(1000, r.clk.Now().Unix(), 1)

	if worked, _ := r.rec.ReconcileOnce(context.Background()); !worked {
		t.Fatal("first look expected")
	}
	if worked, _ := r.rec.ReconcileOnce(context.Background()); worked {
		t.Fatal("an unresolved operation must not be re-checked before PollInterval (no hot loop)")
	}
	calls := r.srv.Calls("getTransaction")
	r.clk.Advance(6 * time.Second)
	if worked, _ := r.rec.ReconcileOnce(context.Background()); !worked {
		t.Fatal("expected a second look after the interval")
	}
	if r.srv.Calls("getTransaction") != calls+1 || r.state(t, op.ID) != operation.Submitted {
		t.Fatalf("calls=%d state=%s", r.srv.Calls("getTransaction"), r.state(t, op.ID))
	}
}

func TestSubmittedMovesToPendingReconciliationAfterTheDeadline(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: time.Second, ConfirmDeadline: 30 * time.Second})
	op := r.f.ToSubmitted(t, "k1", txFor(rep("d"), r.clk), "ACCEPTED")
	r.srv.SetLedger(1000, r.clk.Now().Unix(), 1)
	r.clk.Advance(31 * time.Second)
	r.srv.SetLedger(1001, r.clk.Now().Unix()-70, 1) // chain time still before max_time: not expired
	if _, err := r.rec.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, op.ID); s != operation.PendingReconciliation {
		t.Fatalf("state = %s", s)
	}
	// And from there the chain can still settle it.
	r.srv.Confirm(rep("d"), true)
	r.clk.Advance(2 * time.Second)
	if _, err := r.rec.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s := r.state(t, op.ID); s != operation.Confirmed {
		t.Fatalf("state = %s", s)
	}
}

func TestExpiryOnlyWhenTheChainProvesIt(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: time.Second})
	op := r.f.ToSubmitted(t, "k1", txFor(rep("e"), r.clk), "AMBIGUOUS")
	// SUBMITTED + AMBIGUOUS belongs to the executor, not to the reconciler.
	if worked, _ := r.rec.ReconcileOnce(context.Background()); worked {
		t.Fatal("reconciler must not claim SUBMITTED with an ambiguous outcome")
	}
	r.f.Move(t, op.ID, operation.Submitted, operation.PendingReconciliation, operation.Data{Actor: "w", ReasonCode: "SEND_AMBIGUOUS"})

	r.srv.SetLedger(1000, r.clk.Now().Unix(), 1) // before max_time
	r.rec.ReconcileOnce(context.Background())
	if s := r.state(t, op.ID); s != operation.PendingReconciliation {
		t.Fatalf("expired too early: %s", s)
	}
	r.clk.Advance(2 * time.Second)
	r.srv.SetLedger(1100, r.clk.Now().Unix()+200, 950) // past max_time, but retention rolled past the submission
	r.rec.ReconcileOnce(context.Background())
	if s := r.state(t, op.ID); s != operation.PendingReconciliation {
		t.Fatalf("expired although retention does not cover the submission: %s", s)
	}
	r.clk.Advance(2 * time.Second)
	r.srv.SetLedger(1100, r.clk.Now().Unix()+200, 1)
	r.rec.ReconcileOnce(context.Background())
	if s := r.state(t, op.ID); s != operation.Expired {
		t.Fatalf("state = %s", s)
	}
}

func TestRPCOutageNeverFailsAnOperation(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: time.Second})
	op := r.f.ToSubmitted(t, "k1", txFor(rep("f"), r.clk), "ACCEPTED")
	for _, f := range []fakerpc.Fault{fakerpc.FaultDrop, fakerpc.FaultHTTP500, fakerpc.FaultHang} {
		r.srv.Inject("getTransaction", f)
		if _, err := r.rec.ReconcileOnce(context.Background()); err != nil {
			t.Fatalf("outage surfaced as an error: %v", err)
		}
		if s := r.state(t, op.ID); s != operation.Submitted {
			t.Fatalf("outage moved the operation to %s", s)
		}
		r.clk.Advance(2 * time.Second)
	}
	r.srv.Confirm(rep("f"), true)
	r.rec.ReconcileOnce(context.Background())
	if s := r.state(t, op.ID); s != operation.Confirmed {
		t.Fatalf("recovery after outage: %s", s)
	}
}

func TestTwoReconcilersNeverResolveTheSameOperationTwice(t *testing.T) {
	r := newRig(t, reconciler.Config{PollInterval: time.Second})
	checker := reconciler.NewChecker(rpcclient.NewClient(r.srv.URL, nil), 0)
	other := reconciler.New(r.f.DB, checker, r.clk, reconciler.Config{Worker: "r2", PollInterval: time.Second}, nil)
	op := r.f.ToSubmitted(t, "k1", txFor(rep("9"), r.clk), "ACCEPTED")
	r.srv.Confirm(rep("9"), true)
	a, _ := r.rec.ReconcileOnce(context.Background())
	b, _ := other.ReconcileOnce(context.Background())
	if a == b {
		t.Fatalf("exactly one reconciler must claim it: a=%v b=%v", a, b)
	}
	if r.state(t, op.ID) != operation.Confirmed {
		t.Fatal("not confirmed")
	}
}

func TestApplyRejectsOperationsItDoesNotOwn(t *testing.T) {
	r := newRig(t, reconciler.Config{})
	op := r.f.Create(t, "k1")
	if err := r.rec.Apply(context.Background(), op); err != reconciler.ErrNotClaimed {
		t.Fatalf("err = %v", err)
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	r := newRig(t, reconciler.Config{IdleSleep: 10 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	rt := reconciler.New(r.f.DB, reconciler.NewChecker(rpcclient.NewClient(r.srv.URL, nil), 0), clock.Real{}, reconciler.Config{IdleSleep: 10 * time.Millisecond}, nil)
	go func() { done <- rt.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop")
	}
}
