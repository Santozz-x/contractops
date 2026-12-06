package watcher_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/contracts/watcher"
	"contractops/internal/storage"
	"contractops/internal/testutil/memregistry"
)

// memLocker is a process-local stand-in for PostgreSQL advisory locks.
type memLocker struct {
	mu    sync.Mutex
	held  bool
	lease *memLease
}

type memLease struct {
	l    *memLocker
	lost chan struct{}
	once sync.Once
}

func (m *memLocker) TryLock(context.Context, string, time.Duration) (storage.Lease, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.held {
		return nil, false, nil
	}
	m.held = true
	m.lease = &memLease{l: m, lost: make(chan struct{})}
	return m.lease, true, nil
}

func (m *memLocker) holding() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.held }

func (l *memLease) Lost() <-chan struct{} { return l.lost }
func (l *memLease) Release(context.Context) error {
	l.l.mu.Lock()
	defer l.l.mu.Unlock()
	if l.l.lease == l {
		l.l.held = false
	}
	return nil
}
func (l *memLease) lose() { l.once.Do(func() { close(l.lost) }) }

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func fastCfg() watcher.Config {
	return watcher.Config{Network: "testnet", Debounce: 20 * time.Millisecond, PollInterval: 100 * time.Millisecond,
		DeferRetry: 50 * time.Millisecond, DeferWindow: time.Minute, LockPing: 20 * time.Millisecond}
}

// A real file, real fsnotify: rewriting the artifact hot-swaps the registry
// without anything restarting.
func TestRunHotSwapsOnFileChange(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "caatinga.artifacts.json")
	write := func(b []byte) {
		t.Helper()
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil { // atomic replace, like editors and some tools do
			t.Fatal(err)
		}
	}
	write(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))

	store := memregistry.New()
	reg := registry.NewService(store, clock.Real{}, nil)
	chain := newChain()
	chain.put(idNew, hashV1)
	cfg := fastCfg()
	cfg.PollInterval = time.Hour // prove it is the notification, not the poll
	cfg.DeferRetry = time.Hour
	w := watcher.New(cfg, watcher.Deps{Reader: watcher.FileReader{Path: path}, Chain: chain, Registry: reg,
		Audit: &fakeAudit{}, Locker: &memLocker{}, Clock: clock.Real{}})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()

	eventually(t, "initial activation", func() bool {
		d, err := reg.Resolve(ctx, "testnet", "payment_vault")
		return err == nil && d.WasmHash == hashV1
	})

	chain.put(idNew, hashV2)
	write(artifactJSON(contractJSON("payment_vault", idNew, hashV2, "["+historyEntry(idNew, hashV1, "in-place")+"]")))
	eventually(t, "hot swap to V2", func() bool {
		d, err := reg.Resolve(ctx, "testnet", "payment_vault")
		return err == nil && d.WasmHash == hashV2 && d.Generation == 2
	})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on context cancel")
	}
}

func TestOnlyOneWatcherLeadsAndStandbyTakesOver(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	if err := os.WriteFile(path, artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := &memLocker{}
	mk := func() (*memregistry.Store, *fakeChain, watcher.Watcher) {
		st := memregistry.New()
		reg := registry.NewService(st, clock.Real{}, nil)
		ch := newChain()
		ch.put(idNew, hashV1)
		return st, ch, watcher.New(fastCfg(), watcher.Deps{Reader: watcher.FileReader{Path: path}, Chain: ch,
			Registry: reg, Audit: &fakeAudit{}, Locker: lock, Clock: clock.Real{}})
	}
	_, chA, wA := mk()
	stB, chB, wB := mk()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctxA, cancelA := context.WithCancel(ctx)
	doneA := make(chan struct{})
	go func() { _ = wA.Run(ctxA); close(doneA) }()
	eventually(t, "A leads", func() bool { return lock.holding() })
	go func() { _ = wB.Run(ctx) }()

	time.Sleep(300 * time.Millisecond)
	chB.mu.Lock()
	callsB := chB.calls
	chB.mu.Unlock()
	if callsB != 0 {
		t.Fatalf("standby watcher touched the chain %d times while A held the lock", callsB)
	}
	if stB.ActivationCount() != 0 {
		t.Fatal("standby activated")
	}
	chA.mu.Lock()
	if chA.calls == 0 {
		chA.mu.Unlock()
		t.Fatal("leader never verified on chain")
	}
	chA.mu.Unlock()

	// Leader goes away: standby takes over and activates.
	cancelA()
	<-doneA
	eventually(t, "B takes over", func() bool {
		v, _ := stB.LoadActive(ctx)
		_, ok := v.Lookup("testnet", "payment_vault")
		return ok
	})
}

func TestLostLockStopsLeadingAndReacquires(t *testing.T) {
	lock := &memLocker{}
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	cfg := fastCfg()
	w := watcher.New(cfg, watcher.Deps{Reader: r.reader, Chain: r.chain, Registry: r.reg, Audit: r.audit, Locker: lock, Clock: clock.Real{}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = w.Run(ctx) }()
	eventually(t, "leading", func() bool { return lock.holding() })
	first := lock.lease
	first.lose()
	eventually(t, "re-acquired a new lease", func() bool {
		lock.mu.Lock()
		defer lock.mu.Unlock()
		return lock.held && lock.lease != first
	})
}
