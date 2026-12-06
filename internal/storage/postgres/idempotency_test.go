package postgres_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"contractops/internal/resilience/idempotency"
	"contractops/internal/storage"
	"contractops/internal/testutil/pgtest"
)

var fpA = strings.Repeat("a", 64)
var fpB = strings.Repeat("b", 64)

func TestIdempotencyBeginReturnsTheSameRecordForTheSameRequest(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	st := db.Repos().Idempotency()
	rec, created, err := st.Begin(ctx, "p1", "k1", fpA)
	if err != nil || !created || rec.Status != idempotency.Pending || rec.OperationID != "" {
		t.Fatalf("first = %+v created=%v err=%v", rec, created, err)
	}
	again, created, err := st.Begin(ctx, "p1", "k1", fpA)
	if err != nil || created || again.Fingerprint != fpA {
		t.Fatalf("replay = %+v created=%v err=%v", again, created, err)
	}
	if _, _, err := st.Begin(ctx, "p1", "k1", fpB); !errors.Is(err, idempotency.ErrFingerprintMismatch) {
		t.Fatalf("different request under the same key: %v", err)
	}
	// Keys are per principal.
	if _, created, err := st.Begin(ctx, "p2", "k1", fpB); err != nil || !created {
		t.Fatalf("other principal: created=%v err=%v", created, err)
	}
}

func TestIdempotencyConcurrentBeginsCreateExactlyOne(t *testing.T) {
	db := pgtest.New(t)
	const n = 20
	var wg sync.WaitGroup
	created := make([]bool, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, created[i], errs[i] = db.Repos().Idempotency().Begin(context.Background(), "p", "same-key", fpA)
		}(i)
	}
	wg.Wait()
	won := 0
	for i := range created {
		if errs[i] != nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
		if created[i] {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d callers believe they created the record", won)
	}
}

func TestIdempotencyAttachCompleteAndImmutability(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	st := e.db.Repos().Idempotency()
	op := e.create(t, "k-op")
	if _, _, err := st.Begin(ctx, "p", "k", fpA); err != nil {
		t.Fatal(err)
	}
	if err := st.Attach(ctx, "p", "k", op.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.Attach(ctx, "p", "k", op.ID); !errors.Is(err, idempotency.ErrAlreadyAttached) {
		t.Fatalf("second attach: %v", err)
	}
	if err := st.Attach(ctx, "nobody", "k", op.ID); !errors.Is(err, idempotency.ErrNotFound) {
		t.Fatalf("attach to a missing record: %v", err)
	}
	if err := st.Complete(ctx, "p", "k", 202, []byte(`{"id":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if err := st.Complete(ctx, "p", "k", 500, []byte(`{}`)); err == nil {
		t.Fatal("a stored response snapshot was overwritten")
	}
	got, err := st.Get(ctx, "p", "k")
	if err != nil || got.Status != idempotency.Completed || got.ResponseStatus != 202 || string(got.ResponseBody) != `{"id": "x"}` && string(got.ResponseBody) != `{"id":"x"}` || got.OperationID != op.ID {
		t.Fatalf("got = %+v err=%v body=%s", got, err, got.ResponseBody)
	}
	// The identity of a record cannot be rewritten, even with raw SQL.
	_, err = e.db.Pool().Exec(ctx, `UPDATE idempotency_records SET fingerprint = $1 WHERE principal = 'p'`, fpB)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("fingerprint rewrite: %v", err)
	}
	if _, err := e.db.Pool().Exec(ctx, `DELETE FROM idempotency_records WHERE principal = 'p'`); err == nil {
		t.Fatal("a live record was deleted")
	}
}

func TestIdempotencyExpiredRecordsAreReplacedAndPurged(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	st := db.Repos().Idempotency()
	if _, _, err := st.Begin(ctx, "p", "old", fpA); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Begin(ctx, "p", "keep", fpA); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool().Exec(ctx, `UPDATE idempotency_records SET expires_at = created_at + interval '1 millisecond' WHERE idempotency_key = 'old'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := st.Get(ctx, "p", "old"); !errors.Is(err, idempotency.ErrNotFound) {
		t.Fatalf("expired record still visible: %v", err)
	}
	rec, created, err := st.Begin(ctx, "p", "old", fpB) // the key is free again, with another request
	if err != nil || !created || rec.Fingerprint != fpB {
		t.Fatalf("reuse after expiry: %+v created=%v err=%v", rec, created, err)
	}
	if _, err := db.Pool().Exec(ctx, `UPDATE idempotency_records SET expires_at = created_at + interval '1 millisecond' WHERE idempotency_key = 'old'`); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	n, err := st.Purge(ctx)
	if err != nil || n != 1 {
		t.Fatalf("purged %d, err %v", n, err)
	}
	if _, err := st.Get(ctx, "p", "keep"); err != nil {
		t.Fatalf("a live record was purged: %v", err)
	}
}

func TestIdempotencyBeginInsideARolledBackTransactionLeavesNothing(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	boom := errors.New("boom")
	err := db.WithTx(ctx, func(ctx context.Context, r storage.Repos) error {
		if _, _, err := r.Idempotency().Begin(ctx, "p", "k", fpA); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if _, err := db.Repos().Idempotency().Get(ctx, "p", "k"); !errors.Is(err, idempotency.ErrNotFound) {
		t.Fatalf("rolled-back record leaked: %v", err)
	}
}
