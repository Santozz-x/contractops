package reconciler_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"

	"contractops/internal/execution/reconciler"
	"contractops/internal/testutil/fakerpc"
)

const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func newChecker(t *testing.T) (*fakerpc.Server, *reconciler.Checker) {
	t.Helper()
	srv := fakerpc.New(t)
	return srv, reconciler.NewChecker(rpcclient.NewClient(srv.URL, &http.Client{Timeout: 300 * time.Millisecond}), 10*time.Second)
}

func rec() reconciler.Record {
	return reconciler.Record{OperationID: "op", TxHash: hash, MaxTime: 1_800_000_060, SubmittedAfterLedger: 900}
}

func TestOnChainVerdicts(t *testing.T) {
	srv, c := newChecker(t)
	srv.Confirm(hash, true)
	v, d, err := c.Check(context.Background(), rec())
	if err != nil || v != reconciler.VerdictConfirmed || d.Reason != reconciler.ReasonOnChainSuccess || d.ResultXDR == "" {
		t.Fatalf("success = %v %+v %v", v, d, err)
	}
	srv2, c2 := newChecker(t)
	srv2.Confirm(hash, false)
	v, d, err = c2.Check(context.Background(), rec())
	if err != nil || v != reconciler.VerdictFailed || d.Reason != reconciler.ReasonOnChainFailed || d.Message == "" {
		t.Fatalf("failed = %v %+v %v", v, d, err)
	}
}

func TestNotFoundExpiryRules(t *testing.T) {
	srv, c := newChecker(t)
	// Chain time is before max_time: it could still be included.
	srv.SetLedger(1000, 1_800_000_000, 1)
	if v, d, _ := c.Check(context.Background(), rec()); v != reconciler.VerdictPending || d.Reason != reconciler.ReasonNotFoundYet {
		t.Fatalf("before max_time: %v %+v", v, d)
	}
	// Past max_time but inside the guard window (10s): still pending.
	srv.SetLedger(1001, 1_800_000_065, 1)
	if v, _, _ := c.Check(context.Background(), rec()); v != reconciler.VerdictPending {
		t.Fatalf("inside guard: %v", v)
	}
	// Beyond max_time + guard, retention covers the submission: expired.
	srv.SetLedger(1100, 1_800_000_080, 1)
	if v, d, _ := c.Check(context.Background(), rec()); v != reconciler.VerdictExpired || d.Reason != reconciler.ReasonExpired {
		t.Fatalf("expired: %v %+v", v, d)
	}
	// Same, but the RPC window already rolled past the submission: proves nothing.
	srv.SetLedger(1100, 1_800_000_080, 950)
	if v, d, _ := c.Check(context.Background(), rec()); v != reconciler.VerdictPending || d.Reason != reconciler.ReasonRetentionUnknown {
		t.Fatalf("retention rolled: %v %+v", v, d)
	}
	// Unknown submission ledger: cannot prove it either.
	srv.SetLedger(1100, 1_800_000_080, 1)
	r := rec()
	r.SubmittedAfterLedger = 0
	if v, _, _ := c.Check(context.Background(), r); v != reconciler.VerdictPending {
		t.Fatalf("unknown submission ledger must stay pending, got %v", v)
	}
}

func TestMaxLedgerBoundAlsoProvesExpiry(t *testing.T) {
	srv, c := newChecker(t)
	r := rec()
	r.MaxTime = 0
	r.MaxLedger = 1000
	srv.SetLedger(1001, 1_800_000_000, 1)
	if v, _, _ := c.Check(context.Background(), r); v != reconciler.VerdictPending { // latest == max+1: not yet
		t.Fatalf("at max+1: %v", v)
	}
	srv.SetLedger(1002, 1_800_000_000, 1)
	if v, _, _ := c.Check(context.Background(), r); v != reconciler.VerdictExpired {
		t.Fatalf("beyond max ledger: %v", v)
	}
}

func TestTransportErrorIsNotAVerdict(t *testing.T) {
	srv, c := newChecker(t)
	for _, f := range []fakerpc.Fault{fakerpc.FaultDrop, fakerpc.FaultHTTP500, fakerpc.FaultHang} {
		srv.Inject("getTransaction", f)
		v, _, err := c.Check(context.Background(), rec())
		if err == nil || v != reconciler.VerdictPending {
			t.Fatalf("fault %v: verdict %v, err %v", f, v, err)
		}
		if errors.Is(err, context.Canceled) {
			t.Fatal("unexpected cancel")
		}
	}
}
