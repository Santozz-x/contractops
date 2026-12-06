// Package watcher turns changes of caatinga.artifacts.json into validated
// registry activations. It never trusts the file alone: every candidate is
// checked against the chain, and any failure keeps the last-good deployment.
package watcher

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"contractops/internal/clock"
	"contractops/internal/contracts/artifacts"
	"contractops/internal/contracts/registry"
	"contractops/internal/contracts/versions"
	"contractops/internal/storage"
)

// Outcome is the per-contract result of one pipeline pass.
type Outcome string

const (
	OutcomeActivated Outcome = "ACTIVATED"
	OutcomeNoChange  Outcome = "NO_CHANGE"
	OutcomeRejected  Outcome = "REJECTED"
	// OutcomeDeferred: artifact and chain disagree, possibly a race. Last-good
	// stays active; the pass is retried until the defer window ends.
	OutcomeDeferred Outcome = "DEFERRED"
)

// Machine-readable reasons.
const (
	ReasonParseError         = "PARSE_ERROR"
	ReasonArtifactUnstable   = "ARTIFACT_UNSTABLE"
	ReasonReadError          = "READ_ERROR"
	ReasonNetworkNotFound    = "NETWORK_NOT_IN_ARTIFACT"
	ReasonInstanceNotFound   = "INSTANCE_NOT_FOUND"
	ReasonNotWasm            = "NOT_WASM"
	ReasonHashMismatch       = "ONCHAIN_HASH_MISMATCH"
	ReasonChainUnavailable   = "CHAIN_UNAVAILABLE"
	ReasonHistoryContradicts = "HISTORY_CONTRADICTS_CHAIN"
	ReasonStaleRevision      = "STALE_REVISION"
	ReasonActivationFailed   = "ACTIVATION_FAILED"
	ReasonRegistryNotLoaded  = "REGISTRY_NOT_LOADED"
)

// Report is the result of one pass.
type Report struct {
	ArtifactHash string
	Results      []ContractResult
}

// ContractResult is the verdict for one contract of the configured network.
type ContractResult struct {
	Network, Name string
	Outcome       Outcome
	Reason        string
	Change        registry.ChangeKind
}

// Pending reports whether any contract is Deferred or Rejected (so the pass is worth repeating).
func (r Report) Pending() bool {
	for _, c := range r.Results {
		if c.Outcome == OutcomeDeferred || c.Outcome == OutcomeRejected {
			return true
		}
	}
	return false
}

// Find returns the result for a contract name.
func (r Report) Find(name string) (ContractResult, bool) {
	for _, c := range r.Results {
		if c.Name == name {
			return c, true
		}
	}
	return ContractResult{}, false
}

// Watcher is the artifact watcher.
type Watcher interface {
	// Run blocks until ctx is done. Only one process cluster-wide is active at a time.
	Run(ctx context.Context) error
	// Reload forces one pipeline pass now.
	Reload(ctx context.Context) (Report, error)
}

// Registry is the part of registry.Service the watcher uses.
type Registry interface {
	Current() *registry.View
	Loaded() bool
	Refresh(ctx context.Context) (*registry.View, error)
	Activate(ctx context.Context, c registry.Candidate) (registry.Activation, error)
}

// Config tunes the watcher.
type Config struct {
	// Network is the network name to read from the artifact (for example "testnet").
	Network string
	// Debounce is the settle time between the reads that must agree.
	Debounce time.Duration
	// PollInterval is the safety-net poll next to file notifications.
	PollInterval time.Duration
	// StableReads is how many consecutive identical reads are required. Default 2.
	StableReads int
	// ParseRetries bounds re-reads when the file looks half-written. Default 5.
	ParseRetries int
	// DeferWindow is how long a chain/artifact disagreement is tolerated. Default 2m.
	DeferWindow time.Duration
	// DeferRetry is the poll interval while something is deferred. Default 2s.
	DeferRetry time.Duration
	// LockName is the advisory lock that makes the watcher a singleton. Default "registry_watcher".
	LockName string
	// LockPing is how often the lock holder checks its connection. Default 2s.
	LockPing time.Duration
	// Actor is recorded on audit events. Default "watcher".
	Actor string
}

func (c *Config) applyDefaults() {
	if c.StableReads <= 0 {
		c.StableReads = 2
	}
	if c.ParseRetries <= 0 {
		c.ParseRetries = 5
	}
	if c.DeferWindow <= 0 {
		c.DeferWindow = 2 * time.Minute
	}
	if c.DeferRetry <= 0 {
		c.DeferRetry = 2 * time.Second
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 5 * time.Second
	}
	if c.LockName == "" {
		c.LockName = "registry_watcher"
	}
	if c.LockPing <= 0 {
		c.LockPing = 2 * time.Second
	}
	if c.Actor == "" {
		c.Actor = "watcher"
	}
}

// Deps are the collaborators of a watcher.
type Deps struct {
	Reader   Reader
	Chain    ChainReader
	Registry Registry
	Audit    storage.AuditRepo
	Locker   storage.Locker
	Clock    clock.Clock
	Log      *slog.Logger
}

type watcherImpl struct {
	cfg Config
	Deps

	mu            sync.Mutex // one pass at a time
	lastPending   bool
	deferredSince map[string]time.Time // key -> first time the disagreement was seen
	lastRejected  map[string]string    // contract key -> reject id already audited
}

var _ Watcher = (*watcherImpl)(nil)

// New builds a watcher. All Deps except Locker and Log are required for Reload;
// Locker is required for Run.
func New(cfg Config, d Deps) Watcher {
	cfg.applyDefaults()
	if d.Log == nil {
		d.Log = slog.New(slog.DiscardHandler)
	}
	if d.Clock == nil {
		d.Clock = clock.Real{}
	}
	return &watcherImpl{cfg: cfg, Deps: d, deferredSince: map[string]time.Time{}, lastRejected: map[string]string{}}
}

// Reload implements Watcher. It always runs the full pipeline.
func (w *watcherImpl) Reload(ctx context.Context) (Report, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pass(ctx)
}

func (w *watcherImpl) pass(ctx context.Context) (Report, error) {
	if !w.Registry.Loaded() {
		if _, err := w.Registry.Refresh(ctx); err != nil {
			return Report{}, fmt.Errorf("watcher: registry not loaded: %w", err)
		}
	}

	data, hash, err := w.readStable(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return Report{}, ctx.Err()
		}
		w.rejectOnce(ctx, "", "", hash, reasonFor(err), map[string]any{"error_kind": errKind(err)})
		w.lastPending = true
		return Report{ArtifactHash: hash, Results: []ContractResult{{
			Network: w.cfg.Network, Outcome: OutcomeRejected, Reason: reasonFor(err)}}}, nil
	}

	snap, err := artifacts.Parse(data)
	if err != nil {
		w.rejectOnce(ctx, "", "", hash, ReasonParseError, map[string]any{"error_kind": errKind(err)})
		w.lastPending = true
		return Report{ArtifactHash: hash, Results: []ContractResult{{
			Network: w.cfg.Network, Outcome: OutcomeRejected, Reason: ReasonParseError}}}, nil
	}

	netw, err := snap.Network(w.cfg.Network)
	if err != nil {
		w.rejectOnce(ctx, "", "", hash, ReasonNetworkNotFound, nil)
		w.lastPending = true
		return Report{ArtifactHash: hash, Results: []ContractResult{{
			Network: w.cfg.Network, Outcome: OutcomeRejected, Reason: ReasonNetworkNotFound}}}, nil
	}

	rep := Report{ArtifactHash: snap.ContentHash}
	names := netw.ContractNames()
	sort.Strings(names)
	for _, name := range names {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		rep.Results = append(rep.Results, w.processContract(ctx, snap.ContentHash, netw.Contracts[name]))
	}
	w.lastPending = rep.Pending()
	return rep, nil
}

// readStable reads until StableReads consecutive reads agree and parse does
// not report a half-written file. It returns the content hash even on failure.
func (w *watcherImpl) readStable(ctx context.Context) (data []byte, hash string, err error) {
	maxReads := w.cfg.StableReads + w.cfg.ParseRetries + 4
	stable := 0
	var prev string
	for i := 0; i < maxReads; i++ {
		var d []byte
		d, _, err = w.Reader.Read(ctx)
		if err != nil {
			return nil, hash, fmt.Errorf("%w", err)
		}
		h := artifacts.ContentHash(d)
		hash = h
		if h == prev {
			stable++
		} else {
			stable, prev = 1, h
		}
		if stable >= w.cfg.StableReads {
			// A stable but half-written (truncated/empty) file is retried a bounded number of times.
			if _, perr := artifacts.Parse(d); perr != nil && artifacts.IsRetryable(perr) && i < maxReads-1 {
				stable = 0
			} else {
				return d, h, nil
			}
		}
		if err := w.Clock.Sleep(ctx, w.cfg.Debounce); err != nil {
			return nil, hash, err
		}
	}
	return nil, hash, errUnstable
}

var errUnstable = errors.New("watcher: artifacts file did not settle")

func reasonFor(err error) string {
	if errors.Is(err, errUnstable) {
		return ReasonArtifactUnstable
	}
	return ReasonReadError
}

func errKind(err error) string {
	var pe *artifacts.ParseError
	if errors.As(err, &pe) {
		return pe.Kind.Error()
	}
	if errors.Is(err, errUnstable) {
		return "unstable"
	}
	return "read error"
}

func contractKey(network, name string) string { return network + "/" + name }

func (w *watcherImpl) processContract(ctx context.Context, artifactHash string, c artifacts.Contract) ContractResult {
	res := ContractResult{Network: w.cfg.Network, Name: c.Name}
	ck := contractKey(w.cfg.Network, c.Name)
	fields := map[string]any{"contract_id": c.ContractID, "wasm_hash": c.WasmHash}

	view := w.Registry.Current()
	var active *registry.Deployment
	if d, ok := view.Lookup(w.cfg.Network, c.Name); ok {
		active = &d
	}
	kind, noop := versions.Classify(active, c.ContractID, c.WasmHash)
	if noop {
		w.clearPending(ck)
		res.Outcome = OutcomeNoChange
		return res
	}
	res.Change = kind

	// On-chain verification: the decisive evidence. Fail closed.
	info, err := w.Chain.ExecutableWasmHash(ctx, c.ContractID)
	var reason string
	switch {
	case err == nil && info.WasmHash == c.WasmHash:
	case err == nil:
		reason = ReasonHashMismatch
	case errors.Is(err, ErrNotWasmExecutable):
		return w.reject(ctx, res, ck, artifactHash, ReasonNotWasm, fields)
	case errors.Is(err, ErrInstanceNotFound):
		reason = ReasonInstanceNotFound
	default:
		if ctx.Err() != nil {
			res.Outcome = OutcomeDeferred
			res.Reason = ReasonChainUnavailable
			return res
		}
		reason = ReasonChainUnavailable
	}
	if reason != "" {
		return w.deferOrReject(ctx, res, ck, artifactHash, reason, fields)
	}
	delete(w.deferredSince, deferKey(ck, artifactHash))

	// Cross-check the artifact history against the chain-derived classification.
	if active != nil && historyContradicts(c.History, active, kind) {
		return w.reject(ctx, res, ck, artifactHash, ReasonHistoryContradicts, fields)
	}

	for try := 0; try < 3; try++ {
		view = w.Registry.Current()
		active = nil
		if d, ok := view.Lookup(w.cfg.Network, c.Name); ok {
			active = &d
		}
		kind, noop = versions.Classify(active, c.ContractID, c.WasmHash)
		if noop {
			w.clearPending(ck)
			res.Outcome, res.Change = OutcomeNoChange, ""
			return res
		}
		res.Change = kind
		act, aerr := w.Registry.Activate(ctx, registry.Candidate{
			Network: w.cfg.Network, Name: c.Name, ContractID: c.ContractID, WasmHash: c.WasmHash,
			ArtifactHash: artifactHash, Change: kind, VerifiedLedger: info.Ledger, BaseRevision: view.Revision,
		})
		switch {
		case aerr == nil:
			w.clearPending(ck)
			w.Log.Info("registry activated", "network", w.cfg.Network, "name", c.Name,
				"change", string(kind), "generation", act.Deployment.Generation, "revision", act.NewRevision)
			res.Outcome = OutcomeActivated
			return res
		case errors.Is(aerr, registry.ErrStaleCandidate):
			if _, rerr := w.Registry.Refresh(ctx); rerr != nil {
				res.Outcome, res.Reason = OutcomeDeferred, ReasonStaleRevision
				return res
			}
		default:
			w.Log.Error("registry activation failed", "network", w.cfg.Network, "name", c.Name)
			res.Outcome, res.Reason = OutcomeDeferred, ReasonActivationFailed
			return res
		}
	}
	res.Outcome, res.Reason = OutcomeDeferred, ReasonStaleRevision
	return res
}

func deferKey(ck, artifactHash string) string { return ck + "|" + artifactHash }

// deferOrReject keeps the last-good deployment and tolerates the disagreement
// for DeferWindow; after that it becomes a rejection.
func (w *watcherImpl) deferOrReject(ctx context.Context, res ContractResult, ck, artifactHash, reason string, fields map[string]any) ContractResult {
	dk := deferKey(ck, artifactHash)
	now := w.Clock.Now()
	first, seen := w.deferredSince[dk]
	if !seen {
		w.deferredSince[dk] = now
		first = now
	}
	if now.Sub(first) < w.cfg.DeferWindow {
		w.Log.Warn("registry candidate deferred", "name", res.Name, "reason", reason)
		res.Outcome, res.Reason = OutcomeDeferred, reason
		return res
	}
	return w.reject(ctx, res, ck, artifactHash, reason, fields)
}

func (w *watcherImpl) reject(ctx context.Context, res ContractResult, ck, artifactHash, reason string, fields map[string]any) ContractResult {
	w.rejectOnce(ctx, res.Network, res.Name, artifactHash, reason, fields)
	res.Outcome, res.Reason = OutcomeRejected, reason
	return res
}

func (w *watcherImpl) clearPending(ck string) {
	delete(w.lastRejected, ck)
	for k := range w.deferredSince {
		if len(k) > len(ck) && k[:len(ck)+1] == ck+"|" {
			delete(w.deferredSince, k)
		}
	}
}

// rejectOnce audits a rejection, but only the first time the same
// (contract, artifact, reason) is seen, so polling never floods the audit log.
func (w *watcherImpl) rejectOnce(ctx context.Context, network, name, artifactHash, reason string, fields map[string]any) {
	ck := contractKey(network, name)
	id := artifactHash + "|" + reason
	if w.lastRejected[ck] == id {
		return
	}
	w.lastRejected[ck] = id
	details := map[string]any{"code": reason, "artifact_hash": artifactHash}
	if network != "" {
		details["network"] = network
	}
	if name != "" {
		details["name"] = name
	}
	for k, v := range fields {
		details[k] = v
	}
	w.Log.Warn("registry candidate rejected", "name", name, "reason", reason)
	if w.Audit == nil {
		return
	}
	// The audit write must survive a cancelled pass context but not hang forever.
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := w.Audit.Append(actx, storage.AuditEvent{
		Actor: w.cfg.Actor, Action: "registry.reject", EntityType: "contract", EntityID: ck, Details: details,
	}); err != nil {
		w.Log.Error("cannot write registry.reject audit event", "reason", reason)
		// Let the next pass try again.
		delete(w.lastRejected, ck)
	}
}

// historyContradicts reports whether the artifact history explicitly
// disagrees with the chain-derived classification. Each history entry records
// a past state (contract id + wasm hash) and how it ended: "in-place" (same
// instance upgraded) or "new-contract" (instance abandoned for a new one).
//
// History can cover intermediate states this registry never observed (the
// watcher may have been down, or a file write was missed), so only the most
// recent relevant entry is compared, never the exact active state alone:
//
//	IN_PLACE (same id, new hash): the latest entry for exactly the active
//	  (id, hash) must not say "new-contract" - that state ended by abandoning
//	  the instance, yet the same instance is current.
//	NEW_INSTANCE (different id): the latest entry for the active contract id
//	  must not say "in-place" - the old instance is recorded as upgraded in
//	  place, never abandoned, yet a different instance is now current.
//
// Missing or untyped entries never contradict: history is advisory.
func historyContradicts(history []artifacts.HistoryEntry, active *registry.Deployment, kind registry.ChangeKind) bool {
	var (
		match func(artifacts.HistoryEntry) bool
		bad   artifacts.HistoryUpgradeType
	)
	switch kind {
	case registry.ChangeInPlace:
		match = func(h artifacts.HistoryEntry) bool {
			return h.ContractID == active.ContractID && h.WasmHash == active.WasmHash
		}
		bad = artifacts.UpgradeTypeNewContract
	case registry.ChangeNewInstance:
		match = func(h artifacts.HistoryEntry) bool { return h.ContractID == active.ContractID }
		bad = artifacts.UpgradeTypeInPlace
	default:
		return false
	}
	var (
		latest *artifacts.HistoryEntry
		idx    int
	)
	for i := range history {
		h := &history[i]
		if !match(*h) {
			continue
		}
		if latest == nil || endedLater(*h, i, *latest, idx) {
			latest, idx = h, i
		}
	}
	return latest != nil && latest.UpgradeType == bad
}

// endedLater orders entries by supersededAt, falling back to file order.
func endedLater(a artifacts.HistoryEntry, ai int, b artifacts.HistoryEntry, bi int) bool {
	switch {
	case a.SupersededAt != nil && b.SupersededAt != nil && !a.SupersededAt.Equal(*b.SupersededAt):
		return a.SupersededAt.After(*b.SupersededAt)
	default:
		return ai > bi
	}
}
