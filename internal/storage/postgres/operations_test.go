package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/execution/operation"
	"contractops/internal/storage"
	"contractops/internal/storage/postgres"
	"contractops/internal/testutil/pgtest"
)

const (
	acct1 = "GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX"
	acct2 = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
	tx1   = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tx2   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type env struct {
	db  *postgres.DB
	ops storage.OperationRepo
	l   storage.AccountLeaseRepo
	dep registry.Deployment
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db := pgtest.New(t)
	act, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0)
	if err != nil {
		t.Fatal(err)
	}
	return &env{db: db, ops: db.Repos().Operations(), l: db.Repos().Leases(), dep: act.Deployment}
}

func (e *env) create(t *testing.T, key string) storage.Operation {
	t.Helper()
	op, err := e.ops.Create(context.Background(), storage.NewOperation{
		Principal: "agent-1", IdempotencyKey: key, Network: "testnet", ContractName: "payment_vault",
		Method: "deposit", Args: []byte(`[{"type":"i128","value":"5"}]`), KeyRef: "service"})
	if err != nil {
		t.Fatal(err)
	}
	return op
}

func pin(e *env, account string) operation.Data {
	return operation.Data{Actor: "w1", ReasonCode: "VALIDATED", DeploymentID: e.dep.ID, ContractID: cid1, WasmHash: hashA, SourceAccount: account}
}

func send(hash string) operation.Data {
	return operation.Data{Actor: "w1", ReasonCode: "SIGNED", TxHash: hash, SignedEnvelopeXDR: "AAAA", Sequence: 10, MaxTime: 2000000000, MaxLedger: 99999, SubmittedAfterLedger: 500}
}

func plain(actor, reason string) operation.Data {
	return operation.Data{Actor: actor, ReasonCode: reason}
}

func (e *env) tr(t *testing.T, id string, from, to operation.State, d operation.Data) {
	t.Helper()
	if err := e.ops.Transition(context.Background(), id, from, to, d); err != nil {
		t.Fatalf("%s -> %s: %v", from, to, err)
	}
}

// toSubmitted drives a fresh operation to SUBMITTED with tx hash h.
func (e *env) toSubmitted(t *testing.T, key, account, h string) storage.Operation {
	t.Helper()
	op := e.create(t, key)
	e.tr(t, op.ID, operation.Received, operation.Validating, plain("w1", "CLAIMED"))
	e.tr(t, op.ID, operation.Validating, operation.Simulating, pin(e, account))
	e.tr(t, op.ID, operation.Simulating, operation.Signing, plain("w1", "ASSEMBLED"))
	e.tr(t, op.ID, operation.Signing, operation.Submitted, send(h))
	got, err := e.ops.Get(context.Background(), op.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestCreateAndHappyLifecycleWritesEvents(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.create(t, "k1")
	if op.State != operation.Received || op.Attempt != 1 || op.KeyRef != "service" || string(op.Args) == "" {
		t.Fatalf("created = %+v", op)
	}
	e.tr(t, op.ID, operation.Received, operation.Validating, plain("w1", "CLAIMED"))
	e.tr(t, op.ID, operation.Validating, operation.Simulating, pin(e, acct1))
	e.tr(t, op.ID, operation.Simulating, operation.Signing, plain("w1", "ASSEMBLED"))
	e.tr(t, op.ID, operation.Signing, operation.Submitted, send(tx1))
	e.tr(t, op.ID, operation.Submitted, operation.Confirmed, operation.Data{Actor: "reconciler", ReasonCode: "ON_CHAIN_SUCCESS", ResultXDR: "RES"})

	got, _ := e.ops.Get(ctx, op.ID)
	if got.State != operation.Confirmed || got.TxHash != tx1 || got.Sequence != 10 || got.MaxLedger != 99999 ||
		got.SubmittedAfterLedger != 500 || got.ResultXDR != "RES" || got.CompletedAt == nil ||
		got.ContractID != cid1 || got.SourceAccount != acct1 || got.DeploymentID != e.dep.ID {
		t.Fatalf("final = %+v", got)
	}
	evs, err := e.ops.Events(ctx, op.ID)
	if err != nil || len(evs) != 6 {
		t.Fatalf("events = %d, %v", len(evs), err)
	}
	if evs[0].From != "" || evs[0].To != operation.Received || evs[0].ReasonCode != "CREATED" || evs[5].To != operation.Confirmed || evs[5].Actor != "reconciler" {
		t.Fatalf("event log wrong: %+v", evs)
	}
	atts, _ := e.ops.Attempts(ctx, op.ID)
	if len(atts) != 1 || atts[0].TxHash != tx1 || atts[0].AttemptNo != 1 || atts[0].SendOutcome != "" {
		t.Fatalf("attempts = %+v", atts)
	}
}

func TestCreateRejectsKeyMaterialAsKeyRef(t *testing.T) {
	e := newEnv(t)
	_, err := e.ops.Create(context.Background(), storage.NewOperation{Principal: "p", IdempotencyKey: "k", Network: "testnet",
		ContractName: "c", Method: "m", KeyRef: "SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY"})
	if err == nil {
		t.Fatal("a seed was accepted as key_ref")
	}
}

func TestTransitionIsCompareAndSwap(t *testing.T) {
	e := newEnv(t)
	op := e.create(t, "k1")
	const n = 6
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = e.ops.Transition(context.Background(), op.ID, operation.Received, operation.Validating, plain("w", "CLAIMED"))
		}(i)
	}
	wg.Wait()
	wins, conflicts := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			wins++
		case errors.Is(err, operation.ErrStateConflict):
			conflicts++
		default:
			t.Errorf("unexpected: %v", err)
		}
	}
	if wins != 1 || conflicts != n-1 {
		t.Fatalf("wins=%d conflicts=%d", wins, conflicts)
	}
	evs, _ := e.ops.Events(context.Background(), op.ID)
	if len(evs) != 2 {
		t.Fatalf("losers must not write events: %d events", len(evs))
	}
	if err := e.ops.Transition(context.Background(), "00000000-0000-0000-0000-000000000000", operation.Received, operation.Validating, plain("w", "x")); !errors.Is(err, operation.ErrNotFound) {
		t.Fatalf("missing op err = %v", err)
	}
}

func TestIllegalTransitionsRefusedInGoAndInSQL(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.create(t, "k1")
	if err := e.ops.Transition(ctx, op.ID, operation.Received, operation.Confirmed, plain("w", "x")); !errors.Is(err, operation.ErrIllegalTransition) {
		t.Fatalf("Go-level err = %v", err)
	}
	// Bypass Go: the trigger must still refuse.
	_, err := e.db.Pool().Exec(ctx, `UPDATE operations SET state = 'CONFIRMED' WHERE id = $1`, op.ID)
	if err == nil || !strings.Contains(err.Error(), "CO001") && !strings.Contains(err.Error(), "illegal") {
		t.Fatalf("direct SQL RECEIVED->CONFIRMED err = %v", err)
	}
	got, _ := e.ops.Get(ctx, op.ID)
	if got.State != operation.Received {
		t.Fatalf("state = %s", got.State)
	}
}

func TestTransactionColumnsAreWriteOnceAndTerminalRowsFrozen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.toSubmitted(t, "k1", acct1, tx1)
	for _, stmt := range []string{
		`UPDATE operations SET tx_hash = '` + tx2 + `' WHERE id = $1`,
		`UPDATE operations SET signed_envelope_xdr = 'BBBB' WHERE id = $1`,
		`UPDATE operations SET sequence = 11 WHERE id = $1`,
		`UPDATE operations SET max_time = 1 WHERE id = $1`,
		`UPDATE operations SET source_account = '` + acct2 + `' WHERE id = $1`,
		`UPDATE operations SET contract_id = '` + cid2 + `' WHERE id = $1`,
		`UPDATE operations SET method = 'withdraw' WHERE id = $1`,
		`UPDATE operations SET attempt = 2 WHERE id = $1`,
	} {
		if _, err := e.db.Pool().Exec(ctx, stmt, op.ID); err == nil {
			t.Errorf("accepted: %s", stmt)
		}
	}
	e.tr(t, op.ID, operation.Submitted, operation.Failed, operation.Data{Actor: "r", ReasonCode: "CHAIN_FAILED", Detail: "tx failed"})
	if _, err := e.db.Pool().Exec(ctx, `UPDATE operations SET error_detail = 'x' WHERE id = $1`, op.ID); err == nil {
		t.Error("terminal row was modified")
	}
	got, _ := e.ops.Get(ctx, op.ID)
	if got.ErrorCode != "CHAIN_FAILED" || got.ErrorDetail != "tx failed" || got.TxHash != tx1 {
		t.Fatalf("final = %+v", got)
	}
}

func TestSendCommitNeedsEverythingAndStaysValidInSQL(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.create(t, "k1")
	e.tr(t, op.ID, operation.Received, operation.Validating, plain("w", "c"))
	e.tr(t, op.ID, operation.Validating, operation.Simulating, pin(e, acct1))
	e.tr(t, op.ID, operation.Simulating, operation.Signing, plain("w", "a"))
	if err := e.ops.Transition(ctx, op.ID, operation.Signing, operation.Submitted, plain("w", "SIGNED")); !errors.Is(err, operation.ErrInvalidData) {
		t.Fatalf("send without tx data err = %v", err)
	}
	// The same via raw SQL: the trigger demands the transaction columns.
	if _, err := e.db.Pool().Exec(ctx, `UPDATE operations SET state = 'SUBMITTED' WHERE id = $1`, op.ID); err == nil {
		t.Fatal("SQL let SIGNING -> SUBMITTED through without a transaction")
	}
}

func TestBadSequenceRetryKeepsHistoryOfAttempts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.toSubmitted(t, "k1", acct1, tx1)
	e.tr(t, op.ID, operation.Submitted, operation.Simulating, plain("w1", "TX_BAD_SEQ"))
	got, _ := e.ops.Get(ctx, op.ID)
	if got.Attempt != 2 || got.TxHash != "" || got.SignedEnvelopeXDR != "" || got.Sequence != 0 || got.SubmittedAfterLedger != 0 {
		t.Fatalf("after retry reset = %+v", got)
	}
	e.tr(t, op.ID, operation.Simulating, operation.Signing, plain("w1", "ASSEMBLED"))
	d := send(tx2)
	d.Sequence = 11
	e.tr(t, op.ID, operation.Signing, operation.Submitted, d)
	atts, _ := e.ops.Attempts(ctx, op.ID)
	if len(atts) != 2 || atts[0].TxHash != tx1 || atts[1].TxHash != tx2 || atts[1].AttemptNo != 2 {
		t.Fatalf("attempts = %+v", atts)
	}
	// The old transaction hash can never be reused.
	if _, err := e.db.Pool().Exec(ctx, `UPDATE operation_attempts SET tx_hash = $2 WHERE operation_id = $1 AND attempt_no = 1`, op.ID, tx2); err == nil {
		t.Fatal("attempt rows are not immutable")
	}
}

func TestRecordSendUpdatesCurrentAttemptOnly(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.toSubmitted(t, "k1", acct1, tx1)
	if op.SendOutcome != "" || op.SendCount != 0 {
		t.Fatalf("fresh submitted = %+v", op)
	}
	at := t0.Add(time.Minute)
	if err := e.ops.RecordSend(ctx, op.ID, 1, storage.SendRecord{Outcome: "TRY_AGAIN_LATER", At: at}); err != nil {
		t.Fatal(err)
	}
	if err := e.ops.RecordSend(ctx, op.ID, 1, storage.SendRecord{Outcome: "ACCEPTED", At: at.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	got, _ := e.ops.Get(ctx, op.ID)
	if got.SendOutcome != "ACCEPTED" || got.SendCount != 2 || got.LastSentAt == nil || !got.LastSentAt.Equal(at.Add(time.Second)) {
		t.Fatalf("after sends = %+v", got)
	}
	if err := e.ops.RecordSend(ctx, op.ID, 1, storage.SendRecord{Outcome: "NOPE", At: at}); err == nil {
		t.Fatal("invalid outcome accepted")
	}
	if err := e.ops.RecordSend(ctx, op.ID, 9, storage.SendRecord{Outcome: "ACCEPTED", At: at}); err == nil {
		t.Fatal("recorded a send for an attempt that does not exist")
	}
}

func TestClaimNextHandsEachOperationToExactlyOneWorker(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const total = 24
	for i := 0; i < total; i++ {
		e.create(t, "k"+string(rune('a'+i)))
	}
	now := t0
	claimedBy := map[string]string{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			name := "worker-" + string(rune('0'+w))
			for {
				op, err := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: []operation.State{operation.Received}, Worker: name, Lease: time.Minute, Now: now})
				if err != nil {
					t.Error(err)
					return
				}
				if op == nil {
					return
				}
				mu.Lock()
				if prev, dup := claimedBy[op.ID]; dup {
					t.Errorf("operation %s claimed by %s and %s", op.ID, prev, name)
				}
				claimedBy[op.ID] = name
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	if len(claimedBy) != total {
		t.Fatalf("claimed %d of %d", len(claimedBy), total)
	}
}

func TestClaimLeaseExpiryReleaseAndFilters(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.create(t, "k1")
	spec := storage.ClaimSpec{States: []operation.State{operation.Received}, Worker: "w1", Lease: time.Minute, Now: t0}
	got, err := e.ops.ClaimNext(ctx, spec)
	if err != nil || got == nil || got.ID != op.ID || got.LeasedBy != "w1" {
		t.Fatalf("claim = %+v, %v", got, err)
	}
	// Held: nobody else gets it.
	spec2 := spec
	spec2.Worker, spec2.Now = "w2", t0.Add(30*time.Second)
	if g, _ := e.ops.ClaimNext(ctx, spec2); g != nil {
		t.Fatal("claimed a held lease")
	}
	// The holder can extend; a stranger cannot.
	if ok, _ := e.ops.ExtendLease(ctx, op.ID, "w2", time.Minute, spec2.Now); ok {
		t.Fatal("stranger extended the lease")
	}
	if ok, err := e.ops.ExtendLease(ctx, op.ID, "w1", time.Minute, spec2.Now); err != nil || !ok {
		t.Fatalf("holder could not extend: %v %v", ok, err)
	}
	// Expired (crashed worker): reclaimable.
	spec3 := spec
	spec3.Worker, spec3.Now = "w3", t0.Add(10*time.Minute)
	if g, _ := e.ops.ClaimNext(ctx, spec3); g == nil || g.LeasedBy != "w3" {
		t.Fatalf("expired lease not reclaimed: %+v", g)
	}
	// Explicit release.
	if err := e.ops.ReleaseClaim(ctx, op.ID, "w3"); err != nil {
		t.Fatal(err)
	}
	if g, _ := e.ops.ClaimNext(ctx, spec2); g == nil {
		t.Fatal("released operation not claimable")
	}
	// State filter.
	if g, _ := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: []operation.State{operation.Signing}, Worker: "w", Lease: time.Minute, Now: t0.Add(time.Hour)}); g != nil {
		t.Fatal("claimed an operation outside the requested states")
	}
	// Send-outcome filter: "" means never sent.
	sub := e.toSubmitted(t, "k2", acct2, tx2)
	later := t0.Add(24 * time.Hour)
	if g, _ := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: []operation.State{operation.Submitted}, SendOutcomes: []string{"ACCEPTED"}, Worker: "r", Lease: time.Minute, Now: later}); g != nil {
		t.Fatal("never-sent operation matched ACCEPTED")
	}
	if g, _ := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: []operation.State{operation.Submitted}, SendOutcomes: []string{""}, Worker: "r", Lease: time.Minute, Now: later}); g == nil || g.ID != sub.ID {
		t.Fatalf("never-sent filter missed the operation: %+v", g)
	}
	_ = e.ops.ReleaseClaim(ctx, sub.ID, "r")
	_ = e.ops.RecordSend(ctx, sub.ID, 1, storage.SendRecord{Outcome: "ACCEPTED", At: later})
	if g, _ := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: []operation.State{operation.Submitted}, SendOutcomes: []string{"ACCEPTED", "DUPLICATE"}, Worker: "r", Lease: time.Minute, Now: later.Add(time.Second)}); g == nil || g.SendOutcome != "ACCEPTED" {
		t.Fatalf("accepted filter missed the operation: %+v", g)
	}
}

func TestTerminalOperationsAreNeverClaimedAndReleaseIsHarmless(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	op := e.create(t, "k1")
	e.tr(t, op.ID, operation.Received, operation.Failed, plain("api", "CANCELLED"))
	if g, _ := e.ops.ClaimNext(ctx, storage.ClaimSpec{States: operation.All, Worker: "w", Lease: time.Minute, Now: t0}); g != nil {
		t.Fatal("claimed a terminal operation")
	}
	if err := e.ops.ReleaseClaim(ctx, op.ID, "w"); err != nil {
		t.Fatalf("ReleaseClaim on terminal: %v", err)
	}
}

func TestListAndListStale(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.create(t, "k1")
	b := e.create(t, "k2")
	e.tr(t, b.ID, operation.Received, operation.Validating, plain("w", "c"))
	all, err := e.ops.List(ctx, storage.ListFilter{Principal: "agent-1"})
	if err != nil || len(all) != 2 {
		t.Fatalf("List = %d, %v", len(all), err)
	}
	if none, _ := e.ops.List(ctx, storage.ListFilter{Principal: "someone-else"}); len(none) != 0 {
		t.Fatal("principal filter leaks")
	}
	val, _ := e.ops.List(ctx, storage.ListFilter{States: []operation.State{operation.Validating}})
	if len(val) != 1 || val[0].ID != b.ID {
		t.Fatalf("state filter = %+v", val)
	}
	stale, err := e.ops.ListStale(ctx, operation.Received, time.Now().Add(time.Hour), 10)
	if err != nil || len(stale) != 1 || stale[0].ID != a.ID {
		t.Fatalf("ListStale = %+v, %v", stale, err)
	}
	if fresh, _ := e.ops.ListStale(ctx, operation.Received, time.Now().Add(-time.Hour), 10); len(fresh) != 0 {
		t.Fatal("ListStale returned a fresh operation")
	}
}

func TestAccountLeaseExclusionRenewReleaseTakeover(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	a := e.create(t, "ka")
	b := e.create(t, "kb")
	ttl := time.Minute

	if err := e.l.Acquire(ctx, acct1, a.ID, ttl, t0); err != nil {
		t.Fatal(err)
	}
	if err := e.l.Acquire(ctx, acct1, a.ID, ttl, t0.Add(time.Second)); err != nil {
		t.Fatalf("re-acquire by the holder: %v", err)
	}
	if err := e.l.Acquire(ctx, acct1, b.ID, ttl, t0.Add(2*time.Second)); !errors.Is(err, storage.ErrLeaseHeld) {
		t.Fatalf("second op err = %v", err)
	}
	if err := e.l.Acquire(ctx, acct2, b.ID, ttl, t0); err != nil {
		t.Fatalf("different account must not contend: %v", err)
	}
	if err := e.l.Renew(ctx, acct1, a.ID, ttl, t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := e.l.Renew(ctx, acct1, b.ID, ttl, t0); !errors.Is(err, storage.ErrLeaseNotHeld) {
		t.Fatalf("renew by non-holder err = %v", err)
	}
	// Expired lease of an operation that never got past RECEIVED: taken over.
	c := e.create(t, "kc")
	if err := e.l.Acquire(ctx, acct1, c.ID, ttl, t0.Add(time.Hour)); err != nil {
		t.Fatalf("takeover of a dead pre-submit holder: %v", err)
	}
	// Release by a non-holder is a no-op; by the holder it frees the account.
	_ = e.l.Release(ctx, acct1, a.ID)
	if err := e.l.Acquire(ctx, acct1, a.ID, ttl, t0.Add(time.Hour+time.Second)); !errors.Is(err, storage.ErrLeaseHeld) {
		t.Fatalf("release by non-holder freed the lease: %v", err)
	}
	if err := e.l.Release(ctx, acct1, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := e.l.Acquire(ctx, acct1, a.ID, ttl, t0.Add(time.Hour+time.Second)); err != nil {
		t.Fatal(err)
	}
}

func TestLeaseOfUnresolvedTransactionIsNeverTakenOver(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	sub := e.toSubmitted(t, "k1", acct1, tx1)
	if err := e.l.Acquire(ctx, acct1, sub.ID, time.Minute, t0); err != nil {
		t.Fatal(err)
	}
	other := e.create(t, "k2")
	// Far in the future the lease is expired, but its transaction may still apply.
	if err := e.l.Acquire(ctx, acct1, other.ID, time.Minute, t0.Add(48*time.Hour)); !errors.Is(err, storage.ErrLeaseHeld) {
		t.Fatalf("took over the lease of a SUBMITTED operation: %v", err)
	}
	e.tr(t, sub.ID, operation.Submitted, operation.PendingReconciliation, plain("w", "AMBIGUOUS"))
	if err := e.l.Acquire(ctx, acct1, other.ID, time.Minute, t0.Add(48*time.Hour)); !errors.Is(err, storage.ErrLeaseHeld) {
		t.Fatalf("took over the lease of a PENDING_RECONCILIATION operation: %v", err)
	}
	// Terminal state releases it automatically.
	e.tr(t, sub.ID, operation.PendingReconciliation, operation.Expired, plain("r", "EXPIRED"))
	if err := e.l.Acquire(ctx, acct1, other.ID, time.Minute, t0.Add(48*time.Hour)); err != nil {
		t.Fatalf("lease not released by the terminal transition: %v", err)
	}
}
