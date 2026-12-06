package watcher_test

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"contractops/internal/clock"
	"contractops/internal/contracts/artifacts"
	"contractops/internal/contracts/registry"
	"contractops/internal/contracts/watcher"
	"contractops/internal/storage/postgres"
	"contractops/internal/testutil/pgtest"
)

// Replays the three REAL caatinga.artifacts.json captures from testnet
// (first deploy, redeploy to a new instance, in-place upgrade) through the
// real PostgreSQL-backed registry, and checks a second process follows via Syncer.
func TestReplayRealCapturesAgainstPostgres(t *testing.T) {
	files, err := filepath.Glob("../../../tests/fixtures/artifacts/real/*.json")
	if err != nil || len(files) < 3 {
		t.Fatalf("real captures missing: %v (%d files)", err, len(files))
	}
	sort.Strings(files) // 01, 02, 04: chronological

	db := pgtest.New(t)
	clk := clock.NewFake(time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC))

	store := postgres.NewRegistryStore(db, "watcher")
	reg := registry.NewService(store, clk, nil)

	// A second "process" (the API) that only follows PostgreSQL.
	apiReg := registry.NewService(postgres.NewRegistryStore(db, "api"), clock.Real{}, nil)
	syncer := registry.NewSyncer(apiReg, postgres.NewRegistryStore(db, "api"), clock.Real{}, nil, registry.SyncerConfig{Interval: 20 * time.Millisecond})
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	go func() { _ = syncer.Run(sctx) }()

	chain := newChain()
	reader := &fakeReader{}
	w := watcher.New(watcher.Config{Network: "testnet"}, watcher.Deps{
		Reader: reader, Chain: chain, Registry: reg, Audit: db.Repos().Audit(), Clock: clk})

	type want struct {
		change     registry.ChangeKind
		continuity bool
		generation int64
	}
	wants := []want{
		{registry.ChangeInitial, false, 1},
		{registry.ChangeNewInstance, false, 2},
		{registry.ChangeInPlace, true, 3},
	}
	for i, f := range files[:3] {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := artifacts.Parse(data)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		c, err := snap.Contract("testnet", "payment_vault")
		if err != nil {
			t.Fatal(err)
		}
		chain.put(c.ContractID, c.WasmHash) // the chain agrees with the artifact
		reader.set(data)

		rep, err := w.Reload(context.Background())
		if err != nil {
			t.Fatalf("%s: Reload: %v", filepath.Base(f), err)
		}
		res := result(t, rep, "payment_vault")
		if res.Outcome != watcher.OutcomeActivated || res.Change != wants[i].change {
			t.Fatalf("%s: result = %+v, want %s activated", filepath.Base(f), res, wants[i].change)
		}
		d, err := reg.Resolve(context.Background(), "testnet", "payment_vault")
		if err != nil || d.ContractID != c.ContractID || d.WasmHash != c.WasmHash ||
			d.Generation != wants[i].generation || d.StateContinuity != wants[i].continuity || d.ArtifactHash != snap.ContentHash {
			t.Fatalf("%s: deployment = %+v, %v", filepath.Base(f), d, err)
		}
		eventually(t, "api process follows revision", func() bool {
			ad, err := apiReg.Resolve(context.Background(), "testnet", "payment_vault")
			return err == nil && ad.ID == d.ID
		})
	}

	hist, err := reg.History(context.Background(), "testnet", "payment_vault")
	if err != nil || len(hist) != 3 || hist[0].Generation != 3 {
		t.Fatalf("history = %+v, %v", hist, err)
	}

	var activates, rejects int
	if err := db.Pool().QueryRow(context.Background(),
		`SELECT count(*) FILTER (WHERE action = 'registry.activate'), count(*) FILTER (WHERE action = 'registry.reject') FROM audit_events`).
		Scan(&activates, &rejects); err != nil {
		t.Fatal(err)
	}
	if activates != 3 || rejects != 0 {
		t.Fatalf("audit: activates=%d rejects=%d, want 3 and 0", activates, rejects)
	}
}
