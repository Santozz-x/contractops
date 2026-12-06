package artifacts

import "sort"

// ChangeKind classifies what happened to one contract between two snapshots.
type ChangeKind string

const (
	// Unchanged: same contractId and same wasmHash. Other fields (timestamps,
	// history, metadata, paths) may differ; they do not change the deployed
	// identity and are deliberately ignored here.
	Unchanged ChangeKind = "unchanged"

	// WasmHashChanged: same contractId, different wasmHash. This is an
	// in-place upgrade (or rollback): the instance and its storage stay, the
	// code changes. The new version must be verified against the chain
	// before it is activated.
	WasmHashChanged ChangeKind = "wasm-hash-changed"

	// IDChanged: different contractId. This is a new instance with empty
	// state, whatever the wasmHash is. It is never an upgrade.
	IDChanged ChangeKind = "id-changed"

	// Added: present only in the new snapshot.
	Added ChangeKind = "added"

	// Removed: present only in the old snapshot.
	Removed ChangeKind = "removed"
)

// Change is the classification of one contract.
type Change struct {
	Network  string
	Contract string
	Kind     ChangeKind
	// Old is nil for Added; New is nil for Removed.
	Old *Contract
	New *Contract
	// HistoryRecorded is meaningful for WasmHashChanged and IDChanged only.
	// It reports whether New.History contains an entry for the state that was
	// replaced (old contractId+wasmHash for an in-place change, old contractId
	// for a new instance). False means the artifact changed without leaving
	// the trail Caatinga is documented to leave, which callers should treat
	// with suspicion (for example a hand-edited file).
	HistoryRecorded bool
}

// Changes is the ordered result of Diff: sorted by network, then contract.
type Changes []Change

// Actionable returns only the entries that are not Unchanged.
func (cs Changes) Actionable() Changes {
	var out Changes
	for _, c := range cs {
		if c.Kind != Unchanged {
			out = append(out, c)
		}
	}
	return out
}

// Has reports whether any entry has the given kind.
func (cs Changes) Has(kind ChangeKind) bool {
	for _, c := range cs {
		if c.Kind == kind {
			return true
		}
	}
	return false
}

// Diff compares two snapshots contract by contract. Either argument may be
// nil: a nil old snapshot yields every contract as Added, a nil new snapshot
// yields every contract as Removed. Contracts are matched by network name and
// contract name. A network that appears or disappears is reported contract by
// contract.
func Diff(oldSnap, newSnap *Snapshot) Changes {
	type key struct{ network, contract string }
	oldC := map[key]Contract{}
	newC := map[key]Contract{}
	collect := func(s *Snapshot, into map[key]Contract) {
		if s == nil {
			return
		}
		for nn, n := range s.Networks {
			for cn, c := range n.Contracts {
				into[key{nn, cn}] = c
			}
		}
	}
	collect(oldSnap, oldC)
	collect(newSnap, newC)

	keys := make([]key, 0, len(oldC)+len(newC))
	seen := map[key]struct{}{}
	for k := range oldC {
		keys = append(keys, k)
		seen[k] = struct{}{}
	}
	for k := range newC {
		if _, ok := seen[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].network != keys[j].network {
			return keys[i].network < keys[j].network
		}
		return keys[i].contract < keys[j].contract
	})

	out := make(Changes, 0, len(keys))
	for _, k := range keys {
		o, hadOld := oldC[k]
		n, hadNew := newC[k]
		ch := Change{Network: k.network, Contract: k.contract}
		switch {
		case !hadOld:
			ch.Kind = Added
			ch.New = &n
		case !hadNew:
			ch.Kind = Removed
			ch.Old = &o
		default:
			ch.Old, ch.New = &o, &n
			switch {
			case o.ContractID != n.ContractID:
				ch.Kind = IDChanged
				ch.HistoryRecorded = historyHasInstance(n.History, o.ContractID)
			case o.WasmHash != n.WasmHash:
				ch.Kind = WasmHashChanged
				ch.HistoryRecorded = historyHasState(n.History, o.ContractID, o.WasmHash)
			default:
				ch.Kind = Unchanged
			}
		}
		out = append(out, ch)
	}
	return out
}

func historyHasInstance(h []HistoryEntry, id string) bool {
	for _, e := range h {
		if e.ContractID == id {
			return true
		}
	}
	return false
}

func historyHasState(h []HistoryEntry, id, hash string) bool {
	for _, e := range h {
		if e.ContractID == id && e.WasmHash == hash {
			return true
		}
	}
	return false
}
