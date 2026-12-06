// Package memregistry is an in-memory registry.Store for tests, with failure injection.
package memregistry

import (
	"context"
	"fmt"
	"sync"
	"time"

	"contractops/internal/contracts/registry"
)

// Store implements registry.Store in memory. It enforces the same candidate
// rules as the PostgreSQL repository (revision CAS, change-kind consistency).
type Store struct {
	mu       sync.Mutex
	revision int64
	active   map[registry.Key]registry.Deployment
	all      []registry.Deployment

	// FailActivate, when set, is returned by Activate.
	FailActivate error
	// StaleOnce makes the next Activate fail with ErrStaleCandidate once,
	// as if another writer had bumped the revision.
	StaleOnce bool
	// Activations counts successful Activate calls.
	Activations int
}

var _ registry.Store = (*Store)(nil)

// New returns an empty store at revision 0.
func New() *Store { return &Store{active: map[registry.Key]registry.Deployment{}} }

// Activate implements registry.Store.
func (s *Store) Activate(_ context.Context, c registry.Candidate, now time.Time) (registry.Activation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailActivate != nil {
		return registry.Activation{}, s.FailActivate
	}
	if s.StaleOnce {
		s.StaleOnce = false
		return registry.Activation{}, registry.ErrStaleCandidate
	}
	if c.BaseRevision != s.revision {
		return registry.Activation{}, registry.ErrStaleCandidate
	}
	k := registry.Key{Network: c.Network, Name: c.Name}
	prev, had := s.active[k]
	switch {
	case !had && c.Change != registry.ChangeInitial,
		had && c.Change == registry.ChangeInitial,
		had && c.Change == registry.ChangeInPlace && prev.ContractID != c.ContractID,
		had && c.Change == registry.ChangeNewInstance && prev.ContractID == c.ContractID:
		return registry.Activation{}, fmt.Errorf("%w: %s", registry.ErrInvalidCandidate, c.Change)
	}
	var act registry.Activation
	if had {
		prev.Status = registry.StatusSuperseded
		t := now
		prev.SupersededAt = &t
		for i := range s.all {
			if s.all[i].ID == prev.ID {
				s.all[i] = prev
			}
		}
		p := prev
		act.Superseded = &p
	}
	s.revision++
	d := registry.Deployment{
		ID: fmt.Sprintf("dep-%d", s.revision), Network: c.Network, Name: c.Name, ContractID: c.ContractID,
		WasmHash: c.WasmHash, Generation: int64(len(s.history(k)) + 1), Change: c.Change,
		StateContinuity: c.Change == registry.ChangeInPlace, Status: registry.StatusActive,
		ArtifactHash: c.ArtifactHash, VerifiedLedger: c.VerifiedLedger, ActivatedAt: now,
	}
	s.active[k] = d
	s.all = append(s.all, d)
	s.Activations++
	act.Deployment, act.NewRevision = d, s.revision
	return act, nil
}

func (s *Store) history(k registry.Key) []registry.Deployment {
	var out []registry.Deployment
	for _, d := range s.all {
		if d.Network == k.Network && d.Name == k.Name {
			out = append(out, d)
		}
	}
	return out
}

// LoadActive implements registry.Store.
func (s *Store) LoadActive(context.Context) (registry.View, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[registry.Key]registry.Deployment, len(s.active))
	for k, v := range s.active {
		cp[k] = v
	}
	return registry.View{Revision: s.revision, Deployments: cp}, nil
}

// CurrentRevision implements registry.Store.
func (s *Store) CurrentRevision(context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision, nil
}

// History implements registry.Store (newest first).
func (s *Store) History(_ context.Context, network, name string) ([]registry.Deployment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.history(registry.Key{Network: network, Name: name})
	for i, j := 0, len(h)-1; i < j; i, j = i+1, j-1 {
		h[i], h[j] = h[j], h[i]
	}
	return h, nil
}

// ActivationCount returns the number of successful activations (safe for concurrent use).
func (s *Store) ActivationCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Activations
}
