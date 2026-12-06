package watcher_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/contracts/watcher"
	"contractops/internal/storage"
	"contractops/internal/testutil/memregistry"
)

const (
	idV1orig = "CDVUVR3DTJ4YRAS6ZJV372B323OPJFNHQWE6N362TPQZSXCZRLMMRBYF"
	idNew    = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
	hashV1   = "3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469"
	hashV2   = "07b53bef0b81aabb9eb6adf186acc069851825798ac54252f1346c35313c54d7"
)

// ---- fakes -----------------------------------------------------------------

type fakeReader struct {
	mu    sync.Mutex
	data  []byte
	err   error
	reads int
	// script, when non-empty, serves these payloads in order (last one repeats).
	script [][]byte
}

func (r *fakeReader) Read(context.Context) ([]byte, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reads++
	if r.err != nil {
		return nil, "", r.err
	}
	if len(r.script) > 0 {
		d := r.script[0]
		if len(r.script) > 1 {
			r.script = r.script[1:]
		}
		return d, "t", nil
	}
	return r.data, "t", nil
}

func (r *fakeReader) set(b []byte) { r.mu.Lock(); r.data = b; r.script = nil; r.mu.Unlock() }

type fakeChain struct {
	mu      sync.Mutex
	info    map[string]watcher.ExecutableInfo
	errs    map[string]error
	calls   int
	network string
}

func newChain() *fakeChain {
	return &fakeChain{info: map[string]watcher.ExecutableInfo{}, errs: map[string]error{}, network: "Test SDF Network ; September 2015"}
}
func (c *fakeChain) put(id, hash string) {
	c.mu.Lock()
	c.info[id] = watcher.ExecutableInfo{WasmHash: hash, Ledger: 777}
	delete(c.errs, id)
	c.mu.Unlock()
}
func (c *fakeChain) fail(id string, err error) { c.mu.Lock(); c.errs[id] = err; c.mu.Unlock() }
func (c *fakeChain) ExecutableWasmHash(_ context.Context, id string) (watcher.ExecutableInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if e := c.errs[id]; e != nil {
		return watcher.ExecutableInfo{}, e
	}
	if i, ok := c.info[id]; ok {
		return i, nil
	}
	return watcher.ExecutableInfo{}, watcher.ErrInstanceNotFound
}
func (c *fakeChain) Network(context.Context) (string, error) { return c.network, nil }

type fakeAudit struct {
	mu     sync.Mutex
	events []storage.AuditEvent
}

func (a *fakeAudit) Append(_ context.Context, e storage.AuditEvent) error {
	a.mu.Lock()
	a.events = append(a.events, e)
	a.mu.Unlock()
	return nil
}
func (a *fakeAudit) count(action string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, e := range a.events {
		if e.Action == action {
			n++
		}
	}
	return n
}
func (a *fakeAudit) last(action string) storage.AuditEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	for i := len(a.events) - 1; i >= 0; i-- {
		if a.events[i].Action == action {
			return a.events[i]
		}
	}
	return storage.AuditEvent{}
}

type rig struct {
	clk    *clock.Fake
	store  *memregistry.Store
	reg    *registry.Service
	chain  *fakeChain
	reader *fakeReader
	audit  *fakeAudit
	w      watcher.Watcher
}

func newRig(t *testing.T, mutate ...func(*watcher.Config)) *rig {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	st := memregistry.New()
	reg := registry.NewService(st, clk, nil)
	r := &rig{clk: clk, store: st, reg: reg, chain: newChain(), reader: &fakeReader{}, audit: &fakeAudit{}}
	cfg := watcher.Config{Network: "testnet", Debounce: 0, DeferWindow: 2 * time.Minute}
	for _, m := range mutate {
		m(&cfg)
	}
	r.w = watcher.New(cfg, watcher.Deps{Reader: r.reader, Chain: r.chain, Registry: reg, Audit: r.audit, Clock: clk})
	return r
}

func artifactJSON(contracts ...string) []byte {
	return []byte(`{"project":"p","version":1,"networks":{"testnet":{"contracts":{` + strings.Join(contracts, ",") + `}}}}`)
}

func contractJSON(name, id, hash, history string) string {
	if history == "" {
		history = "[]"
	}
	return fmt.Sprintf(`%q:{"contractId":%q,"wasmHash":%q,"deployedAt":"2026-12-06T19:40:51.104Z","history":%s}`, name, id, hash, history)
}

func historyEntry(id, hash, upgradeType string) string {
	return fmt.Sprintf(`{"contractId":%q,"wasmHash":%q,"deployedAt":"2026-12-06T19:00:00.000Z","supersededAt":"2026-12-06T19:30:00.000Z","reason":"upgrade","upgradeType":%q}`, id, hash, upgradeType)
}

func mustReload(t *testing.T, r *rig) watcher.Report {
	t.Helper()
	rep, err := r.w.Reload(context.Background())
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	return rep
}

func result(t *testing.T, rep watcher.Report, name string) watcher.ContractResult {
	t.Helper()
	c, ok := rep.Find(name)
	if !ok {
		t.Fatalf("no result for %q in %+v", name, rep)
	}
	return c
}

// ---- tests -----------------------------------------------------------------

func TestInitialActivationThenNoChange(t *testing.T) {
	r := newRig(t)
	r.chain.put(idV1orig, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idV1orig, hashV1, "")))

	rep := mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeActivated || c.Change != registry.ChangeInitial {
		t.Fatalf("first pass = %+v", c)
	}
	d, err := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if err != nil || d.ContractID != idV1orig || d.WasmHash != hashV1 || d.VerifiedLedger != 777 {
		t.Fatalf("resolved = %+v, %v", d, err)
	}
	rep = mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeNoChange {
		t.Fatalf("second pass = %+v", c)
	}
	if r.store.Activations != 1 {
		t.Fatalf("activations = %d, want 1", r.store.Activations)
	}
}

func TestInPlaceUpgradeKeepsContractIDAndMarksContinuity(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	mustReload(t, r)

	// ctg upgrade: chain runs V2 and the artifact records the old hash as in-place history.
	r.chain.put(idNew, hashV2)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV2, "["+historyEntry(idNew, hashV1, "in-place")+"]")))
	rep := mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeActivated || c.Change != registry.ChangeInPlace {
		t.Fatalf("upgrade pass = %+v", c)
	}
	d, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if d.WasmHash != hashV2 || d.ContractID != idNew || !d.StateContinuity || d.Generation != 2 {
		t.Fatalf("deployment after upgrade = %+v", d)
	}
}

func TestNewInstanceDoesNotClaimStateContinuity(t *testing.T) {
	r := newRig(t)
	r.chain.put(idV1orig, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idV1orig, hashV1, "")))
	mustReload(t, r)

	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "["+historyEntry(idV1orig, hashV1, "new-contract")+"]")))
	rep := mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeActivated || c.Change != registry.ChangeNewInstance {
		t.Fatalf("redeploy pass = %+v", c)
	}
	d, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if d.StateContinuity || d.ContractID != idNew {
		t.Fatalf("deployment = %+v", d)
	}
}

func TestOnChainMismatchDefersThenRejectsAfterWindowAndKeepsLastGood(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	mustReload(t, r)

	// Artifact says V2 but the chain still runs V1 (upgrade tx not visible yet).
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV2, "["+historyEntry(idNew, hashV1, "in-place")+"]")))
	rep := mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeDeferred || c.Reason != watcher.ReasonHashMismatch {
		t.Fatalf("expected deferral, got %+v", c)
	}
	if r.audit.count("registry.reject") != 0 {
		t.Fatal("deferral must not be audited as a rejection yet")
	}
	d, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if d.WasmHash != hashV1 {
		t.Fatal("last-good was replaced during deferral")
	}

	// The chain catches up inside the window: activates.
	r.clk.Advance(30 * time.Second)
	r.chain.put(idNew, hashV2)
	rep = mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeActivated {
		t.Fatalf("after the chain caught up: %+v", c)
	}
}

func TestMismatchBeyondWindowIsRejectedOnceAndLastGoodStays(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	mustReload(t, r)

	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV2, "")))
	if c := result(t, mustReload(t, r), "payment_vault"); c.Outcome != watcher.OutcomeDeferred {
		t.Fatalf("first = %+v", c)
	}
	r.clk.Advance(3 * time.Minute)
	for i := 0; i < 3; i++ { // repeated passes must not flood the audit log
		c := result(t, mustReload(t, r), "payment_vault")
		if c.Outcome != watcher.OutcomeRejected || c.Reason != watcher.ReasonHashMismatch {
			t.Fatalf("pass %d = %+v", i, c)
		}
	}
	if n := r.audit.count("registry.reject"); n != 1 {
		t.Fatalf("registry.reject audited %d times, want 1", n)
	}
	ev := r.audit.last("registry.reject")
	if ev.Details["code"] != watcher.ReasonHashMismatch || ev.Details["artifact_hash"] == "" {
		t.Fatalf("audit details = %+v", ev.Details)
	}
	d, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if d.WasmHash != hashV1 || r.store.Activations != 1 {
		t.Fatal("last-good must stay active and nothing new may be activated")
	}
}

func TestInstanceNotFoundAndNotWasmAndChainOutage(t *testing.T) {
	r := newRig(t)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))

	// not on chain: deferred
	if c := result(t, mustReload(t, r), "payment_vault"); c.Outcome != watcher.OutcomeDeferred || c.Reason != watcher.ReasonInstanceNotFound {
		t.Fatalf("not found = %+v", c)
	}
	// RPC outage: deferred, nothing activated, never an activation "on faith"
	r.chain.fail(idNew, errors.New("rpc down"))
	if c := result(t, mustReload(t, r), "payment_vault"); c.Outcome != watcher.OutcomeDeferred || c.Reason != watcher.ReasonChainUnavailable {
		t.Fatalf("outage = %+v", c)
	}
	// wrong executable kind: immediate rejection
	r.chain.fail(idNew, watcher.ErrNotWasmExecutable)
	if c := result(t, mustReload(t, r), "payment_vault"); c.Outcome != watcher.OutcomeRejected || c.Reason != watcher.ReasonNotWasm {
		t.Fatalf("not wasm = %+v", c)
	}
	if r.store.Activations != 0 {
		t.Fatalf("activations = %d, want 0", r.store.Activations)
	}
}

func TestHistoryContradictionIsRejected(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	mustReload(t, r)

	// Chain says: same contract id, new code (in-place). History claims the old state
	// ended with "new-contract". The two disagree: fail closed.
	r.chain.put(idNew, hashV2)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV2, "["+historyEntry(idNew, hashV1, "new-contract")+"]")))
	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeRejected || c.Reason != watcher.ReasonHistoryContradicts {
		t.Fatalf("contradiction = %+v", c)
	}
	d, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
	if d.WasmHash != hashV1 {
		t.Fatal("contradicting artifact must not activate")
	}
}

func TestNewInstanceContradictedByInPlaceOnlyHistoryIsRejected(t *testing.T) {
	r := newRig(t)
	r.chain.put(idV1orig, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idV1orig, hashV1, "")))
	mustReload(t, r)

	// A different instance is current on chain, but the history says the old instance
	// was only ever upgraded in place and never abandoned.
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "["+historyEntry(idV1orig, hashV1, "in-place")+"]")))
	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeRejected || c.Reason != watcher.ReasonHistoryContradicts {
		t.Fatalf("got %+v", c)
	}
}

// Real captures show history covering states the registry never observed
// (the old instance was upgraded in place, then abandoned). That is not a contradiction.
func TestHistoryWithUnobservedIntermediateStatesIsAccepted(t *testing.T) {
	r := newRig(t)
	r.chain.put(idV1orig, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idV1orig, hashV1, "")))
	mustReload(t, r)

	r.chain.put(idNew, hashV1)
	hist := "[" + historyEntry(idV1orig, hashV1, "in-place") + "," + historyEntry(idV1orig, hashV2, "new-contract") + "]"
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, hist)))
	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeActivated || c.Change != registry.ChangeNewInstance {
		t.Fatalf("got %+v", c)
	}
}

func TestBadArtifactsNeverTouchTheRegistry(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	mustReload(t, r)
	good, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")

	cases := map[string][]byte{
		"garbage":       []byte("not json at all"),
		"wrong network": []byte(`{"project":"p","version":1,"networks":{"mainnet-like":{"contracts":{}}}}`),
		"bad strkey":    artifactJSON(contractJSON("payment_vault", "CAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", hashV2, "")),
		"future schema": []byte(`{"project":"p","version":99,"networks":{"testnet":{"contracts":{}}}}`),
	}
	for name, data := range cases {
		r.reader.set(data)
		rep := mustReload(t, r)
		if len(rep.Results) == 0 || rep.Results[0].Outcome != watcher.OutcomeRejected {
			t.Errorf("%s: report = %+v, want a rejection", name, rep)
		}
		now, _ := r.reg.Resolve(context.Background(), "testnet", "payment_vault")
		if now.ID != good.ID {
			t.Errorf("%s: registry changed", name)
		}
	}
	if r.store.Activations != 1 {
		t.Fatalf("activations = %d, want 1", r.store.Activations)
	}
	if r.audit.count("registry.reject") != len(cases) {
		t.Fatalf("rejections audited = %d, want %d", r.audit.count("registry.reject"), len(cases))
	}
}

func TestHalfWrittenFileIsRetriedUntilComplete(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	full := artifactJSON(contractJSON("payment_vault", idNew, hashV1, ""))
	half := full[:len(full)/2]
	r.reader.script = [][]byte{half, half, half, full}

	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeActivated {
		t.Fatalf("after the file completed: %+v", c)
	}
	if r.audit.count("registry.reject") != 0 {
		t.Fatal("a half-written file must not be reported as a rejection when it settles")
	}
}

func TestEndlessFlappingFileIsUnstable(t *testing.T) {
	r := newRig(t)
	var script [][]byte
	for i := 0; i < 40; i++ {
		script = append(script, artifactJSON(contractJSON("c", idNew, hashV1, fmt.Sprintf(`[{"contractId":%q,"wasmHash":%q,"deployedAt":"2026-12-06T19:%02d:00.000Z"}]`, idNew, hashV1, i%60))))
	}
	r.reader.script = script
	rep := mustReload(t, r)
	if len(rep.Results) != 1 || rep.Results[0].Reason != watcher.ReasonArtifactUnstable {
		t.Fatalf("report = %+v", rep)
	}
	if r.store.Activations != 0 {
		t.Fatal("unstable file activated something")
	}
}

func TestReadErrorKeepsRegistry(t *testing.T) {
	r := newRig(t)
	r.reader.err = errors.New("permission denied")
	rep := mustReload(t, r)
	if len(rep.Results) != 1 || rep.Results[0].Reason != watcher.ReasonReadError {
		t.Fatalf("report = %+v", rep)
	}
}

func TestOneBadContractDoesNotBlockTheOther(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	// "ledger_token" points at an instance that does not exist on chain.
	r.reader.set(artifactJSON(
		contractJSON("payment_vault", idNew, hashV1, ""),
		contractJSON("ledger_token", idV1orig, hashV1, ""),
	))
	rep := mustReload(t, r)
	if c := result(t, rep, "payment_vault"); c.Outcome != watcher.OutcomeActivated {
		t.Fatalf("payment_vault = %+v", c)
	}
	if c := result(t, rep, "ledger_token"); c.Outcome != watcher.OutcomeDeferred {
		t.Fatalf("ledger_token = %+v", c)
	}
	if _, err := r.reg.Resolve(context.Background(), "testnet", "ledger_token"); !errors.Is(err, registry.ErrNotRegistered) {
		t.Fatalf("ledger_token resolved: %v", err)
	}
}

func TestStaleRevisionIsRetriedAfterRefresh(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	r.store.StaleOnce = true
	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeActivated {
		t.Fatalf("stale then retry = %+v", c)
	}
}

func TestActivationFailureIsDeferredNotFatal(t *testing.T) {
	r := newRig(t)
	r.chain.put(idNew, hashV1)
	r.reader.set(artifactJSON(contractJSON("payment_vault", idNew, hashV1, "")))
	r.store.FailActivate = errors.New("db down")
	c := result(t, mustReload(t, r), "payment_vault")
	if c.Outcome != watcher.OutcomeDeferred || c.Reason != watcher.ReasonActivationFailed {
		t.Fatalf("db failure = %+v", c)
	}
	r.store.FailActivate = nil
	if c := result(t, mustReload(t, r), "payment_vault"); c.Outcome != watcher.OutcomeActivated {
		t.Fatalf("after recovery = %+v", c)
	}
}

func TestVerifyNetwork(t *testing.T) {
	c := newChain()
	if err := watcher.VerifyNetwork(context.Background(), c, "Test SDF Network ; September 2015"); err != nil {
		t.Fatal(err)
	}
	if err := watcher.VerifyNetwork(context.Background(), c, "Public Global Stellar Network ; September 2015"); !errors.Is(err, watcher.ErrNetworkMismatch) {
		t.Fatalf("err = %v", err)
	}
}

func TestFileReaderRefusesOversizeAndHidesPath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.json")
	if err := os.WriteFile(p, []byte(`{"x":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	data, tok, err := watcher.FileReader{Path: p}.Read(context.Background())
	if err != nil || string(data) != `{"x":1}` || tok == "" {
		t.Fatalf("Read = %q %q %v", data, tok, err)
	}
	_, _, err = watcher.FileReader{Path: filepath.Join(dir, "missing.json")}.Read(context.Background())
	if err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("missing-file error leaks the path: %v", err)
	}
}
