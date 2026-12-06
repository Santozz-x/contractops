package recovery_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"contractops/internal/clock"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/recovery"
	"contractops/internal/testutil/opfix"
)

func TestInspectCountsWorkInFlightAndFlagsOldPendingOperations(t *testing.T) {
	f := opfix.New(t)
	clk := clock.NewFake(time.Now())
	rep, err := recovery.Inspect(context.Background(), f.DB, clk, time.Minute)
	if err != nil || rep.InFlight != 0 || rep.NeedsAttention || len(rep.ByState) != 0 {
		t.Fatalf("empty: %+v %v", rep, err)
	}
	f.Create(t, "received")
	sub := f.ToSubmitted(t, "sub", opfix.Tx{Hash: strings.Repeat("a", 64), Account: "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI", MaxTime: clk.Now().Unix() + 60}, "AMBIGUOUS")
	f.Move(t, sub.ID, operation.Submitted, operation.PendingReconciliation, operation.Data{Actor: "w", ReasonCode: "SEND_AMBIGUOUS"})
	done := f.ToSubmitted(t, "done", opfix.Tx{Hash: strings.Repeat("b", 64), Account: "GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX", MaxTime: clk.Now().Unix() + 60}, "ACCEPTED")
	f.Move(t, done.ID, operation.Submitted, operation.Confirmed, operation.Data{Actor: "r", ReasonCode: "ON_CHAIN_SUCCESS"})

	rep, err = recovery.Inspect(context.Background(), f.DB, clk, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rep.InFlight != 2 || rep.ByState[operation.Received] != 1 || rep.ByState[operation.PendingReconciliation] != 1 || rep.ByState[operation.Confirmed] != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if rep.NeedsAttention {
		t.Fatal("flagged too early")
	}
	clk.Advance(5 * time.Minute)
	rep, _ = recovery.Inspect(context.Background(), f.DB, clk, time.Minute)
	if !rep.NeedsAttention || rep.OldestPending < 4*time.Minute {
		t.Fatalf("report = %+v", rep)
	}
}
