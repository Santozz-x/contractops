package artifacts

import (
	"encoding/json"
	"sort"
	"time"
)

// Limits applied by Parse before any semantic work.
const (
	// MaxSize is the largest accepted input in bytes. A real artifact file is a
	// few KiB; anything near this size is not an artifact file.
	MaxSize = 8 << 20
	// MaxDepth is the deepest accepted JSON nesting. The documented schema
	// reaches 8 levels (root, networks, network, contracts, contract, history,
	// entry, metadata); 32 leaves room for free-form metadata without
	// allowing pathological input.
	MaxDepth = 32
)

// Supported schema versions.
const (
	MinSupportedVersion = 1
	MaxSupportedVersion = 2
)

// UpgradeStrategy is the optional per-contract "upgradeStrategy" field.
type UpgradeStrategy string

const (
	// UpgradeStrategyUnset means the field was absent.
	UpgradeStrategyUnset UpgradeStrategy = ""
	// UpgradeStrategyInPlace keeps the contract ID and swaps the WASM.
	UpgradeStrategyInPlace UpgradeStrategy = "in-place"
	// UpgradeStrategyRedeploy creates a new contract instance.
	UpgradeStrategyRedeploy UpgradeStrategy = "redeploy"
)

// HistoryReason is the optional "reason" of a history entry.
type HistoryReason string

const (
	ReasonUpgrade       HistoryReason = "upgrade"
	ReasonRollback      HistoryReason = "rollback"
	ReasonForceRedeploy HistoryReason = "force-redeploy"
)

// HistoryUpgradeType is the optional "upgradeType" of a history entry.
type HistoryUpgradeType string

const (
	// UpgradeTypeInPlace: the entry records a previous WASM of the same instance.
	UpgradeTypeInPlace HistoryUpgradeType = "in-place"
	// UpgradeTypeNewContract: the entry records a previous, now abandoned, instance.
	UpgradeTypeNewContract HistoryUpgradeType = "new-contract"
)

// Snapshot is a fully validated, immutable-by-convention view of one
// caatinga.artifacts.json file. It is only ever produced by Parse.
type Snapshot struct {
	// Project is the "project" field.
	Project string
	// Version is the schema version: 1 or 2.
	Version int
	// Networks maps network name to its contents. Never empty.
	Networks map[string]Network
	// ContentHash is the lowercase hex SHA-256 of the exact bytes that were
	// parsed. Use it for change detection: equal hash means equal file.
	ContentHash string
	// UnknownFields lists, sorted, the dotted paths of fields that are not part
	// of the documented schema. They are tolerated, never interpreted.
	UnknownFields []string
}

// Network is one entry of "networks".
type Network struct {
	Name string
	// DependencyGraph is the raw JSON of "dependencyGraph" (an object or an
	// array), or nil when absent. Its inner shape is not documented in the
	// sources we have, so it is carried opaque rather than guessed.
	DependencyGraph json.RawMessage
	// Contracts maps contract name to its record. May be empty.
	Contracts map[string]Contract
}

// Contract is one entry of networks.<name>.contracts.
type Contract struct {
	Name       string
	ContractID string
	WasmHash   string
	DeployedAt time.Time

	SourcePath string
	WasmPath   string
	// Dependencies are contract names this contract depends on.
	Dependencies []string
	// ResolvedDeployArgs holds primitives only: string, json.Number, bool or nil.
	ResolvedDeployArgs map[string]any
	UpgradeStrategy    UpgradeStrategy
	History            []HistoryEntry
	// Metadata is free-form; numbers are json.Number.
	Metadata map[string]any
}

// HistoryEntry is one element of a contract's "history".
type HistoryEntry struct {
	ContractID   string
	WasmHash     string
	DeployedAt   *time.Time
	SupersededAt *time.Time
	Reason       HistoryReason
	UpgradeType  HistoryUpgradeType
	Metadata     map[string]any
}

// NetworkNames returns the network names in sorted order.
func (s *Snapshot) NetworkNames() []string {
	names := make([]string, 0, len(s.Networks))
	for n := range s.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// Network returns the named network, or a *ParseError wrapping
// ErrNetworkNotFound. This is the "wrong network" check: a file that only
// contains another network must not be used for this one.
func (s *Snapshot) Network(name string) (Network, error) {
	n, ok := s.Networks[name]
	if !ok {
		return Network{}, &ParseError{
			Kind:   ErrNetworkNotFound,
			Path:   joinPath("networks", sanitizeKey(name)),
			Offset: -1,
		}
	}
	return n, nil
}

// Contract returns the named contract of the named network.
func (s *Snapshot) Contract(network, name string) (Contract, error) {
	n, err := s.Network(network)
	if err != nil {
		return Contract{}, err
	}
	c, ok := n.Contracts[name]
	if !ok {
		return Contract{}, &ParseError{
			Kind:   ErrContractNotFound,
			Path:   joinPath("networks", sanitizeKey(network), "contracts", sanitizeKey(name)),
			Offset: -1,
		}
	}
	return c, nil
}

// ContractNames returns the contract names of the network in sorted order.
func (n Network) ContractNames() []string {
	names := make([]string, 0, len(n.Contracts))
	for c := range n.Contracts {
		names = append(names, c)
	}
	sort.Strings(names)
	return names
}
