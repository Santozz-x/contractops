package registry

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"contractops/internal/clock"
)

// Store is the persistence port of the registry. The PostgreSQL implementation
// (storage/postgres.RegistryStore) writes the audit event in the same
// transaction as the activation.
type Store interface {
	Activate(ctx context.Context, c Candidate, now time.Time) (Activation, error)
	LoadActive(ctx context.Context) (View, error)
	CurrentRevision(ctx context.Context) (int64, error)
	History(ctx context.Context, network, name string) ([]Deployment, error)
}

// notLoaded is the revision of the placeholder View held before the first load.
const notLoaded int64 = -1

// Service implements Registry and Activator on top of a Store. The in-memory
// View is a cache of PostgreSQL: it is only replaced by a View that was
// loaded from the Store, never edited in place.
type Service struct {
	store Store
	clk   clock.Clock
	log   *slog.Logger
	view  atomic.Pointer[View]
}

var (
	_ Registry  = (*Service)(nil)
	_ Activator = (*Service)(nil)
)

// NewService returns a Service whose View is empty and marked not loaded.
// Call Refresh (or run a Syncer) before serving requests.
func NewService(store Store, clk clock.Clock, log *slog.Logger) *Service {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Service{store: store, clk: clk, log: log}
	s.view.Store(&View{Revision: notLoaded, Deployments: map[Key]Deployment{}})
	return s
}

// Loaded reports whether a View has been loaded from the Store at least once.
func (s *Service) Loaded() bool { return s.view.Load().Revision != notLoaded }

// Current implements Registry.
func (s *Service) Current() *View { return s.view.Load() }

// Resolve implements Registry. It reads only the in-memory View.
func (s *Service) Resolve(_ context.Context, network, name string) (Deployment, error) {
	d, ok := s.view.Load().Lookup(network, name)
	if !ok {
		return Deployment{}, fmt.Errorf("%w: %s/%s", ErrNotRegistered, network, name)
	}
	return d, nil
}

// History implements Registry. It reads PostgreSQL.
func (s *Service) History(ctx context.Context, network, name string) ([]Deployment, error) {
	return s.store.History(ctx, network, name)
}

// Refresh loads the active set from the Store and swaps the View if it is
// not older than the one held. It returns the View now in effect.
func (s *Service) Refresh(ctx context.Context) (*View, error) {
	v, err := s.store.LoadActive(ctx)
	if err != nil {
		return s.view.Load(), fmt.Errorf("registry: load active deployments: %w", err)
	}
	nv := &v
	if nv.Deployments == nil {
		nv.Deployments = map[Key]Deployment{}
	}
	s.swap(nv)
	return s.view.Load(), nil
}

// swap installs nv unless the current View is newer (monotonic revisions).
func (s *Service) swap(nv *View) {
	for {
		cur := s.view.Load()
		if cur != nil && nv.Revision < cur.Revision {
			return
		}
		if s.view.CompareAndSwap(cur, nv) {
			return
		}
	}
}

// Activate implements Activator. The Store commits first; the View is
// swapped only after the commit, from freshly loaded data. If the reload
// fails the activation still stands (PostgreSQL has it) and the Syncer will
// catch the View up.
func (s *Service) Activate(ctx context.Context, c Candidate) (Activation, error) {
	act, err := s.store.Activate(ctx, c, s.clk.Now())
	if err != nil {
		return Activation{}, err
	}
	if _, rerr := s.Refresh(ctx); rerr != nil {
		s.log.Warn("registry view not refreshed after activation; the syncer will catch up",
			"network", c.Network, "name", c.Name, "revision", act.NewRevision)
	}
	return act, nil
}

// SyncerConfig tunes a PollingSyncer.
type SyncerConfig struct {
	// Interval between revision checks. Default 1s.
	Interval time.Duration
}

// PollingSyncer implements Syncer: it polls registry_revisions and reloads
// the View when the revision differs from the one held.
type PollingSyncer struct {
	svc   *Service
	store Store
	clk   clock.Clock
	log   *slog.Logger
	every time.Duration
	wake  chan struct{}
}

var _ Syncer = (*PollingSyncer)(nil)

// NewSyncer returns a PollingSyncer for svc.
func NewSyncer(svc *Service, store Store, clk clock.Clock, log *slog.Logger, cfg SyncerConfig) *PollingSyncer {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	every := cfg.Interval
	if every <= 0 {
		every = time.Second
	}
	return &PollingSyncer{svc: svc, store: store, clk: clk, log: log, every: every, wake: make(chan struct{}, 1)}
}

// Wake asks the syncer to check now instead of waiting for the next tick
// (used by an optional Redis notification; never required for correctness).
func (p *PollingSyncer) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// Run blocks until ctx is done. Errors are logged and retried; the last good
// View stays in effect meanwhile.
func (p *PollingSyncer) Run(ctx context.Context) error {
	for {
		p.tick(ctx)
		timer := p.clk.After(p.every)
		select {
		case <-ctx.Done():
			return nil
		case <-p.wake:
		case <-timer:
		}
	}
}

func (p *PollingSyncer) tick(ctx context.Context) {
	cur := p.svc.Current()
	rev, err := p.store.CurrentRevision(ctx)
	if err != nil {
		if ctx.Err() == nil {
			p.log.Warn("registry sync: cannot read revision; keeping last good view", "revision", cur.Revision)
		}
		return
	}
	if rev == cur.Revision {
		return
	}
	if _, err := p.svc.Refresh(ctx); err != nil && ctx.Err() == nil {
		p.log.Warn("registry sync: reload failed; keeping last good view", "revision", cur.Revision)
	}
}
