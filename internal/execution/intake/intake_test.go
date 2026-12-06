package intake_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"contractops/internal/execution/intake"
	"contractops/internal/execution/operation"
	"contractops/internal/resilience/idempotency"
	"contractops/internal/testutil/opfix"
)

const args = `[{"type":"address","value":"GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"},{"type":"i128","value":"5"}]`

func req(key, a string) intake.Request {
	return intake.Request{Principal: "agent-1", IdempotencyKey: key, Network: "testnet", ContractName: "payment_vault",
		Method: "deposit", Args: []byte(a), KeyRef: "service"}
}

func count(t *testing.T, f *opfix.Fixture) int {
	t.Helper()
	var n int
	if err := f.DB.Pool().QueryRow(context.Background(), `SELECT count(*) FROM operations`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestReplayReturnsTheSameOperationAndCreatesNothingNew(t *testing.T) {
	f := opfix.New(t)
	s := intake.New(f.DB)
	first, err := s.Submit(context.Background(), req("k1", args))
	if err != nil || !first.Created || first.Operation.State != operation.Received {
		t.Fatalf("first = %+v err=%v", first, err)
	}
	// Same request, different JSON formatting: still the same request.
	second, err := s.Submit(context.Background(), req("k1", " [ "+args[1:len(args)-1]+" ] "))
	if err != nil || second.Created || second.Operation.ID != first.Operation.ID {
		t.Fatalf("replay = %+v err=%v", second, err)
	}
	if n := count(t, f); n != 1 {
		t.Fatalf("%d operations", n)
	}
	ev, _ := f.Ops().Events(context.Background(), first.Operation.ID)
	if len(ev) != 1 || ev[0].Actor != "api" {
		t.Fatalf("events = %+v", ev)
	}
}

func TestSameKeyWithAnotherRequestIsRefused(t *testing.T) {
	f := opfix.New(t)
	s := intake.New(f.DB)
	if _, err := s.Submit(context.Background(), req("k1", args)); err != nil {
		t.Fatal(err)
	}
	other := req("k1", `[{"type":"i128","value":"6"}]`)
	if _, err := s.Submit(context.Background(), other); !errors.Is(err, idempotency.ErrFingerprintMismatch) {
		t.Fatalf("err = %v", err)
	}
	other = req("k1", args)
	other.KeyRef = "admin"
	if _, err := s.Submit(context.Background(), other); !errors.Is(err, idempotency.ErrFingerprintMismatch) {
		t.Fatalf("key ref change: err = %v", err)
	}
	if n := count(t, f); n != 1 {
		t.Fatalf("%d operations", n)
	}
}

func TestConcurrentIdenticalRequestsCreateOneOperation(t *testing.T) {
	f := opfix.New(t)
	s := intake.New(f.DB)
	const n = 16
	var wg sync.WaitGroup
	ids := make([]string, n)
	created := make([]bool, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := s.Submit(context.Background(), req("race", args))
			ids[i], created[i], errs[i] = r.Operation.ID, r.Created, err
		}(i)
	}
	wg.Wait()
	won := 0
	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatal("callers got different operations")
		}
		if created[i] {
			won++
		}
	}
	if won != 1 || count(t, f) != 1 {
		t.Fatalf("won=%d operations=%d", won, count(t, f))
	}
}

func TestInvalidRequestsAreRejectedAndLeaveNoRecordSoTheKeyStaysUsable(t *testing.T) {
	f := opfix.New(t)
	s := intake.New(f.DB)
	bad := map[string]intake.Request{
		"no key": req("", args),
		"seed as keyref": func() intake.Request {
			r := req("a", args)
			r.KeyRef = "SAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
			return r
		}(),
		"bad args":        req("b", `[{"type":"i128","value":"x"}]`),
		"args not an arr": req("c", `{"a":1}`),
		"no method":       func() intake.Request { r := req("d", args); r.Method = ""; return r }(),
	}
	for name, r := range bad {
		if _, err := s.Submit(context.Background(), r); !errors.Is(err, intake.ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if n := count(t, f); n != 0 {
		t.Fatalf("%d operations from invalid requests", n)
	}
	var recs int
	f.DB.Pool().QueryRow(context.Background(), `SELECT count(*) FROM idempotency_records`).Scan(&recs)
	if recs != 0 {
		t.Fatalf("%d idempotency records from invalid requests", recs)
	}
	if res, err := s.Submit(context.Background(), req("b", args)); err != nil || !res.Created {
		t.Fatalf("corrected request under the same key: %+v %v", res, err)
	}
}
