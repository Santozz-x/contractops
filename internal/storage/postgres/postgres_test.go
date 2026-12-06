package postgres_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/storage"
	"contractops/internal/storage/postgres"
	"contractops/internal/testutil/pgtest"
	"contractops/migrations"
)

const (
	cid1  = "CDVUVR3DTJ4YRAS6ZJV372B323OPJFNHQWE6N362TPQZSXCZRLMMRBYF"
	cid2  = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
	hashA = "3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469"
	hashB = "07b53bef0b81aabb9eb6adf186acc069851825798ac54252f1346c35313c54d7"
	art1  = "1111111111111111111111111111111111111111111111111111111111111111"
	art2  = "2222222222222222222222222222222222222222222222222222222222222222"
)

var t0 = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

func cand(change registry.ChangeKind, cid, wasm, art string, base int64) registry.Candidate {
	return registry.Candidate{Network: "testnet", Name: "payment_vault", ContractID: cid, WasmHash: wasm,
		ArtifactHash: art, Change: change, VerifiedLedger: 100, BaseRevision: base}
}

func activate(t *testing.T, db *postgres.DB, c registry.Candidate, now time.Time) (registry.Activation, error) {
	t.Helper()
	var act registry.Activation
	err := db.WithTx(context.Background(), func(ctx context.Context, r storage.Repos) error {
		var err error
		act, err = r.Deployments().Activate(ctx, c, now)
		return err
	})
	return act, err
}

func TestMigrateIsIdempotentAndChecksummed(t *testing.T) {
	db := pgtest.New(t) // already migrated once
	ctx := context.Background()
	ms, err := postgres.LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	ran, err := db.Migrate(ctx, ms)
	if err != nil || len(ran) != 0 {
		t.Fatalf("second Migrate = %v, %v; want nothing to do", ran, err)
	}
	st, err := db.MigrationStatus(ctx)
	if err != nil || len(st) != len(ms) {
		t.Fatalf("status = %v, %v", st, err)
	}
	tampered := append([]postgres.Migration(nil), ms...)
	tampered[0].Up += "\n-- edited"
	if _, err := db.Migrate(ctx, tampered); !errors.Is(err, postgres.ErrChecksumMismatch) {
		t.Fatalf("tampered migration err = %v, want ErrChecksumMismatch", err)
	}
}

func TestMigrateRollbackThenUp(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	ms, _ := postgres.LoadMigrations(migrations.FS)
	undone, err := db.Rollback(ctx, ms, 1)
	if err != nil || len(undone) != 1 {
		t.Fatalf("Rollback = %v, %v", undone, err)
	}
	var n int
	if err := db.Pool().QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_name = 'deployments'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("deployments table still present (n=%d, err=%v)", n, err)
	}
	if ran, err := db.Migrate(ctx, ms); err != nil || len(ran) != 1 {
		t.Fatalf("re-Migrate = %v, %v", ran, err)
	}
}

func TestActivateInitialInPlaceNewInstance(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	repo := db.Repos().Deployments()

	rev, err := repo.CurrentRevision(ctx)
	if err != nil || rev != 0 {
		t.Fatalf("revision = %d, %v", rev, err)
	}
	a1, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0)
	if err != nil {
		t.Fatal(err)
	}
	if a1.NewRevision != 1 || a1.Deployment.Generation != 1 || a1.Deployment.StateContinuity || a1.Superseded != nil {
		t.Fatalf("initial activation = %+v", a1)
	}

	a2, err := activate(t, db, cand(registry.ChangeInPlace, cid1, hashB, art2, 1), t0.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if a2.NewRevision != 2 || a2.Deployment.Generation != 2 || !a2.Deployment.StateContinuity {
		t.Fatalf("in-place activation = %+v", a2)
	}
	if a2.Superseded == nil || a2.Superseded.Status != registry.StatusSuperseded || a2.Superseded.SupersededAt == nil {
		t.Fatalf("superseded = %+v", a2.Superseded)
	}

	a3, err := activate(t, db, cand(registry.ChangeNewInstance, cid2, hashB, art2, 2), t0.Add(2*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if a3.Deployment.Generation != 3 || a3.Deployment.StateContinuity {
		t.Fatalf("new instance activation = %+v", a3)
	}

	view, err := repo.LoadActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if view.Revision != 3 || len(view.Deployments) != 1 {
		t.Fatalf("view = %+v", view)
	}
	d, ok := view.Lookup("testnet", "payment_vault")
	if !ok || d.ContractID != cid2 || d.Generation != 3 {
		t.Fatalf("active = %+v", d)
	}

	hist, err := repo.History(ctx, "testnet", "payment_vault")
	if err != nil || len(hist) != 3 {
		t.Fatalf("history = %v, %v", hist, err)
	}
	if hist[0].Generation != 3 || hist[2].Generation != 1 || hist[1].Status != registry.StatusSuperseded {
		t.Fatalf("history order/status wrong: %+v", hist)
	}
}

func TestActivateRejectsStaleRevisionAndBadKinds(t *testing.T) {
	db := pgtest.New(t)
	if _, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0); err != nil {
		t.Fatal(err)
	}
	if _, err := activate(t, db, cand(registry.ChangeInPlace, cid1, hashB, art2, 0), t0); !errors.Is(err, registry.ErrStaleCandidate) {
		t.Fatalf("stale candidate err = %v", err)
	}
	cases := map[string]registry.Candidate{
		"INITIAL when active":       cand(registry.ChangeInitial, cid2, hashB, art2, 1),
		"IN_PLACE with other id":    cand(registry.ChangeInPlace, cid2, hashB, art2, 1),
		"NEW_INSTANCE with same id": cand(registry.ChangeNewInstance, cid1, hashB, art2, 1),
		"unknown change kind":       cand(registry.ChangeKind("X"), cid1, hashB, art2, 1),
	}
	for name, c := range cases {
		if _, err := activate(t, db, c, t0); !errors.Is(err, registry.ErrInvalidCandidate) {
			t.Errorf("%s: err = %v, want ErrInvalidCandidate", name, err)
		}
	}
	// Nothing changed.
	rev, _ := db.Repos().Deployments().CurrentRevision(context.Background())
	if rev != 1 {
		t.Fatalf("revision = %d after rejected activations, want 1", rev)
	}
}

func TestActivateRollsBackAtomically(t *testing.T) {
	db := pgtest.New(t)
	if _, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := db.WithTx(context.Background(), func(ctx context.Context, r storage.Repos) error {
		if _, err := r.Deployments().Activate(ctx, cand(registry.ChangeInPlace, cid1, hashB, art2, 1), t0.Add(time.Minute)); err != nil {
			return err
		}
		return boom // audit append would fail here in real life
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	view, _ := db.Repos().Deployments().LoadActive(context.Background())
	d, _ := view.Lookup("testnet", "payment_vault")
	if view.Revision != 1 || d.WasmHash != hashA {
		t.Fatalf("rolled-back activation leaked: revision=%d active=%+v", view.Revision, d)
	}
}

func TestConcurrentActivateOnlyOneWins(t *testing.T) {
	db := pgtest.New(t)
	if _, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	results := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, results[i] = activate(t, db, cand(registry.ChangeInPlace, cid1, hashB, art2, 1), t0.Add(time.Minute))
		}(i)
	}
	wg.Wait()
	ok, stale := 0, 0
	for _, err := range results {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, registry.ErrStaleCandidate):
			stale++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if ok != 1 || stale != n-1 {
		t.Fatalf("winners=%d stale=%d, want 1 and %d", ok, stale, n-1)
	}
	view, _ := db.Repos().Deployments().LoadActive(context.Background())
	if view.Revision != 2 || len(view.Deployments) != 1 {
		t.Fatalf("view = %+v", view)
	}
}

func TestSupersededAtNeverBeforeActivatedAt(t *testing.T) {
	db := pgtest.New(t)
	if _, err := activate(t, db, cand(registry.ChangeInitial, cid1, hashA, art1, 0), t0); err != nil {
		t.Fatal(err)
	}
	// Clock stepped back: the supersede timestamp must still satisfy the DB constraint.
	if _, err := activate(t, db, cand(registry.ChangeInPlace, cid1, hashB, art2, 1), t0.Add(-time.Hour)); err != nil {
		t.Fatalf("activation with a backwards clock failed: %v", err)
	}
}

func TestAuditAppendOnly(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	err := db.Repos().Audit().Append(ctx, storage.AuditEvent{
		Actor: "watcher", Action: "registry.activate", EntityType: "deployment", EntityID: "x",
		Details: map[string]any{"change": "INITIAL"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Pool().Exec(ctx, `UPDATE audit_events SET actor = 'evil'`); err == nil {
		t.Fatal("UPDATE on audit_events succeeded")
	}
	if _, err := db.Pool().Exec(ctx, `DELETE FROM audit_events`); err == nil {
		t.Fatal("DELETE on audit_events succeeded")
	}
	if err := db.Repos().Audit().Append(ctx, storage.AuditEvent{Actor: "", Action: "a"}); err == nil {
		t.Fatal("empty actor accepted")
	}
}

func TestAdvisoryLockIsExclusiveAndReleasable(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	l1, ok, err := db.TryLock(ctx, "registry_watcher", 50*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("first TryLock = %v, %v", ok, err)
	}
	l2, ok, err := db.TryLock(ctx, "registry_watcher", 50*time.Millisecond)
	if err != nil || ok || l2 != nil {
		t.Fatalf("second TryLock = %v, %v; want contended", ok, err)
	}
	other, ok, err := db.TryLock(ctx, "another_name", 50*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("different name should not contend: %v, %v", ok, err)
	}
	_ = other.Release(ctx)
	if err := l1.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := l1.Release(ctx); err != nil {
		t.Fatalf("double release: %v", err)
	}
	l3, ok, err := db.TryLock(ctx, "registry_watcher", 50*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("lock not reacquirable after release: %v, %v", ok, err)
	}
	_ = l3.Release(ctx)
}

func TestAdvisoryLockLostWhenConnectionDies(t *testing.T) {
	db := pgtest.New(t)
	ctx := context.Background()
	l, ok, err := db.TryLock(ctx, "registry_watcher", 30*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("TryLock = %v, %v", ok, err)
	}
	// Kill the holder's backend from another connection. pg_locks is cluster-wide, so the
	// filter on this test's own database is essential: other test packages run in parallel
	// against the same server and must not lose their connections.
	if _, err := db.Pool().Exec(ctx, `
		SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND granted AND pid <> pg_backend_pid()
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-l.Lost():
	case <-time.After(5 * time.Second):
		t.Fatal("Lost was not signalled after the connection died")
	}
	_ = l.Release(ctx)
	l2, ok, err := db.TryLock(ctx, "registry_watcher", 30*time.Millisecond)
	if err != nil || !ok {
		t.Fatalf("lock should be free after the holder died: %v, %v", ok, err)
	}
	_ = l2.Release(ctx)
}
