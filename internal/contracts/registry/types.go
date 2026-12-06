// Package registry maps a logical contract name on a network to the single
// active deployment. Reads are lock-free against an immutable in-memory View;
// writes go through PostgreSQL first and the View is swapped afterwards.
package registry

import (
	"context"
	"errors"
	"sort"
	"time"
)

// DeploymentStatus is the lifecycle of one deployment row.
type DeploymentStatus string

const (
	StatusActive     DeploymentStatus = "ACTIVE"
	StatusSuperseded DeploymentStatus = "SUPERSEDED"
)

// ChangeKind says how a deployment relates to the one it replaced.
type ChangeKind string

const (
	// ChangeInitial: first time this (network, name) is seen.
	ChangeInitial ChangeKind = "INITIAL"
	// ChangeInPlace: same contract id, new wasm hash. State carries over.
	ChangeInPlace ChangeKind = "IN_PLACE"
	// ChangeNewInstance: different contract id. State does not carry over.
	ChangeNewInstance ChangeKind = "NEW_INSTANCE"
)

// Valid reports whether k is a known kind.
func (k ChangeKind) Valid() bool {
	return k == ChangeInitial || k == ChangeInPlace || k == ChangeNewInstance
}

// Deployment is one immutable fact: contract id X ran wasm hash H as logical
// name N on network K.
type Deployment struct {
	ID              string
	Network         string
	Name            string
	ContractID      string
	WasmHash        string
	Generation      int64
	Change          ChangeKind
	StateContinuity bool
	Status          DeploymentStatus
	ArtifactHash    string
	VerifiedLedger  uint32
	ActivatedAt     time.Time
	SupersededAt    *time.Time
}

// Key identifies a logical contract on a network.
type Key struct{ Network, Name string }

// View is an immutable, internally consistent picture of all active
// deployments. A View is never mutated after construction.
type View struct {
	// Revision equals registry_revisions.revision at the time of loading.
	Revision    int64
	Deployments map[Key]Deployment
}

// Lookup returns the active deployment for key.
func (v *View) Lookup(network, name string) (Deployment, bool) {
	if v == nil {
		return Deployment{}, false
	}
	d, ok := v.Deployments[Key{Network: network, Name: name}]
	return d, ok
}

// Keys returns the keys in the view, sorted by network then name.
func (v *View) Keys() []Key {
	if v == nil {
		return nil
	}
	keys := make([]Key, 0, len(v.Deployments))
	for k := range v.Deployments {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Network != keys[j].Network {
			return keys[i].Network < keys[j].Network
		}
		return keys[i].Name < keys[j].Name
	})
	return keys
}

// Candidate is what the watcher proposes to activate.
type Candidate struct {
	Network, Name        string
	ContractID, WasmHash string
	ArtifactHash         string
	Change               ChangeKind
	VerifiedLedger       uint32
	// BaseRevision is the Revision of the View the candidate was computed against.
	BaseRevision int64
}

// Activation is the result of a successful Activate.
type Activation struct {
	Deployment  Deployment
	NewRevision int64
	// Superseded is the deployment that stopped being active, if any.
	Superseded *Deployment
}

// Registry resolves logical names. It is the only call execution and agents
// use to turn a name into a target.
type Registry interface {
	// Resolve never touches the network or the database. ErrNotRegistered if absent.
	Resolve(ctx context.Context, network, name string) (Deployment, error)
	// Current returns the immutable view.
	Current() *View
	// History returns every deployment of (network, name), newest first.
	History(ctx context.Context, network, name string) ([]Deployment, error)
}

// Activator is used only by the watcher (single writer).
type Activator interface {
	// Activate persists the candidate and swaps the View. It fails with
	// ErrStaleCandidate when the candidate was built against an older revision.
	Activate(ctx context.Context, c Candidate) (Activation, error)
}

// Syncer keeps a process's in-memory View equal to PostgreSQL.
type Syncer interface {
	Run(ctx context.Context) error
}

// Errors returned by the package.
var (
	ErrNotRegistered    = errors.New("registry: contract not registered")
	ErrStaleCandidate   = errors.New("registry: candidate built against an outdated revision")
	ErrInvalidCandidate = errors.New("registry: invalid candidate")
)
