package registry

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"contractops/internal/clock"
)

// memStore is an in-memory Store with failure injection.
type memStore struct {
	mu        sync.Mutex
	revision  int64
	active    map[Key]Deployment
	loadErr   error
	revErr    error
	actErr    error
	loadCalls int
}

func newMemStore() *memStore { return &memStore{active: map[Key]Deployment{}} }

func (m *memStore) Activate(_ context.Context, c Candidate, now time.Time) (Activation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.actErr != nil {
		return Activation{}, m.actErr
	}
	if c.BaseRevision != m.revision {
		return Activation{}, ErrStaleCandidate
	}
	k := Key{c.Network, c.Name}
	old, had := m.active[k]
	m.revision++
	d := Deployment{ID: "d" + string(rune('0'+m.revision)), Network: c.Network, Name: c.Name, ContractID: c.ContractID,
		WasmHash: c.WasmHash, Generation: m.revision, Change: c.Change, Status: StatusActive, ActivatedAt: now}
	m.active[k] = d
	act := Activation{Deployment: d, NewRevision: m.revision}
	if had {
		act.Superseded = &old
	}
	return act, nil
}

func (m *memStore) LoadActive(context.Context) (View, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loadCalls++
	if m.loadErr != nil {
		return View{}, m.loadErr
	}
	cp := make(map[Key]Deployment, len(m.active))
	for k, v := range m.active {
		cp[k] = v
	}
	return View{Revision: m.revision, Deployments: cp}, nil
}

func (m *memStore) CurrentRevision(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.revision, m.revErr
}

func (m *memStore) History(context.Context, string, string) ([]Deployment, error) { return nil, nil }

func (m *memStore) setRevErr(err error) { m.mu.Lock(); m.revErr = err; m.mu.Unlock() }

func TestResolveBeforeAndAfterLoad(t *testing.T) {
	st := newMemStore()
	svc := NewService(st, clock.NewFake(time.Unix(0, 0)), nil)
	if svc.Loaded() {
		t.Fatal("service claims to be loaded before the first Refresh")
	}
	if _, err := svc.Resolve(context.Background(), "testnet", "payment_vault"); !errors.Is(err, ErrNotRegistered) {
		t.Fatalf("err = %v", err)
	}
	if _, err := svc.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !svc.Loaded() || svc.Current().Revision != 0 {
		t.Fatalf("after refresh: loaded=%v revision=%d", svc.Loaded(), svc.Current().Revision)
	}
}

func TestActivateSwapsViewAndKeepsOldViewImmutable(t *testing.T) {
	st := newMemStore()
	svc := NewService(st, clock.NewFake(time.Unix(100, 0)), nil)
	ctx := context.Background()
	if _, err := svc.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	before := svc.Current()
	act, err := svc.Activate(ctx, Candidate{Network: "testnet", Name: "v", ContractID: "C1", WasmHash: "h1", Change: ChangeInitial, BaseRevision: 0})
	if err != nil || act.NewRevision != 1 {
		t.Fatalf("Activate = %+v, %v", act, err)
	}
	d, err := svc.Resolve(ctx, "testnet", "v")
	if err != nil || d.ContractID != "C1" {
		t.Fatalf("Resolve = %+v, %v", d, err)
	}
	if len(before.Deployments) != 0 || before.Revision != 0 {
		t.Fatal("a View captured before the swap was mutated")
	}
	if got := svc.Current().Revision; got != 1 {
		t.Fatalf("revision = %d", got)
	}
}

func TestActivateErrorKeepsPreviousView(t *testing.T) {
	st := newMemStore()
	svc := NewService(st, clock.NewFake(time.Unix(0, 0)), nil)
	ctx := context.Background()
	_, _ = svc.Refresh(ctx)
	if _, err := svc.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h1", Change: ChangeInitial, BaseRevision: 0}); err != nil {
		t.Fatal(err)
	}
	// stale
	if _, err := svc.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h2", Change: ChangeInPlace, BaseRevision: 0}); !errors.Is(err, ErrStaleCandidate) {
		t.Fatalf("err = %v", err)
	}
	// store failure
	st.mu.Lock()
	st.actErr = errors.New("db down")
	st.mu.Unlock()
	if _, err := svc.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h2", Change: ChangeInPlace, BaseRevision: 1}); err == nil {
		t.Fatal("expected error")
	}
	d, _ := svc.Resolve(ctx, "n", "v")
	if d.WasmHash != "h1" || svc.Current().Revision != 1 {
		t.Fatalf("view changed despite failed activation: %+v rev=%d", d, svc.Current().Revision)
	}
}

func TestActivateSucceedsEvenIfReloadFails(t *testing.T) {
	st := newMemStore()
	svc := NewService(st, clock.NewFake(time.Unix(0, 0)), nil)
	ctx := context.Background()
	_, _ = svc.Refresh(ctx)
	st.mu.Lock()
	st.loadErr = errors.New("reload failed")
	st.mu.Unlock()
	act, err := svc.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h1", Change: ChangeInitial, BaseRevision: 0})
	if err != nil || act.NewRevision != 1 {
		t.Fatalf("Activate = %+v, %v", act, err)
	}
	if svc.Current().Revision != 0 {
		t.Fatal("view advanced although the reload failed")
	}
	// The syncer repairs it.
	st.mu.Lock()
	st.loadErr = nil
	st.mu.Unlock()
	clk := clock.NewFake(time.Unix(0, 0))
	sy := NewSyncer(svc, st, clk, nil, SyncerConfig{Interval: time.Second})
	sy.tick(ctx)
	if svc.Current().Revision != 1 {
		t.Fatalf("syncer did not repair the view: revision=%d", svc.Current().Revision)
	}
}

func TestSwapNeverGoesBackwards(t *testing.T) {
	st := newMemStore()
	svc := NewService(st, clock.NewFake(time.Unix(0, 0)), nil)
	svc.swap(&View{Revision: 5, Deployments: map[Key]Deployment{}})
	svc.swap(&View{Revision: 3, Deployments: map[Key]Deployment{}})
	if got := svc.Current().Revision; got != 5 {
		t.Fatalf("revision = %d, want 5", got)
	}
}

func TestSyncerPicksUpExternalChangeAndSurvivesOutage(t *testing.T) {
	st := newMemStore()
	clk := clock.NewFake(time.Unix(0, 0))
	svc := NewService(st, clk, nil)
	sy := NewSyncer(svc, st, clk, nil, SyncerConfig{Interval: time.Second})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sy.Run(ctx) }()

	waitRev := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if svc.Current().Revision == want {
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatalf("revision = %d, want %d", svc.Current().Revision, want)
	}
	waitRev(0) // initial load

	// Another process activates.
	if _, err := st.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h1", Change: ChangeInitial, BaseRevision: 0}, clk.Now()); err != nil {
		t.Fatal(err)
	}
	for clk.Waiters() == 0 {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(time.Second)
	waitRev(1)

	// Outage: the view keeps serving the last good state.
	st.setRevErr(errors.New("db down"))
	for clk.Waiters() == 0 {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(time.Second)
	if d, err := svc.Resolve(ctx, "n", "v"); err != nil || d.ContractID != "C1" {
		t.Fatalf("lost last good view during outage: %+v %v", d, err)
	}
	st.setRevErr(nil)

	// Wake skips the wait.
	if _, err := st.Activate(ctx, Candidate{Network: "n", Name: "v", ContractID: "C1", WasmHash: "h2", Change: ChangeInPlace, BaseRevision: 1}, clk.Now()); err != nil {
		t.Fatal(err)
	}
	sy.Wake()
	waitRev(2)

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
