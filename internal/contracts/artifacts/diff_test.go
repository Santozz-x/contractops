package artifacts_test

import (
	"testing"

	"contractops/internal/contracts/artifacts"
)

// spec describes one contract for building small synthetic snapshots.
type spec struct {
	network, name, idLabel, hashLabel string
	history                           []any
	deployedAt                        string
}

func buildSnapshot(t *testing.T, specs ...spec) *artifacts.Snapshot {
	t.Helper()
	nets := obj{}
	for _, s := range specs {
		n, ok := nets[s.network].(obj)
		if !ok {
			n = obj{"contracts": obj{}}
			nets[s.network] = n
		}
		at := s.deployedAt
		if at == "" {
			at = t0
		}
		extra := obj{}
		if s.history != nil {
			extra["history"] = s.history
		}
		n["contracts"].(obj)[s.name] = contractDoc(contractIDFor(t, s.idLabel), wasmHashFor(s.hashLabel), at, extra)
	}
	doc := obj{"project": "p", "version": 2, "networks": nets}
	return mustParse(t, marshalFixture(t, doc))
}

func hist(t *testing.T, idLabel, hashLabel, upgradeType string) []any {
	return []any{obj{
		"contractId":   contractIDFor(t, idLabel),
		"wasmHash":     wasmHashFor(hashLabel),
		"deployedAt":   t0,
		"supersededAt": t1,
		"upgradeType":  upgradeType,
	}}
}

func TestDiff(t *testing.T) {
	type want struct {
		network, contract string
		kind              artifacts.ChangeKind
		history           bool
	}
	cases := []struct {
		name     string
		old, new *artifacts.Snapshot
		want     []want
	}{
		{
			name: "both nil",
			want: nil,
		},
		{
			name: "nil old: everything added",
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}, spec{network: "testnet", name: "b", idLabel: "b1", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.Added, false}, {"testnet", "b", artifacts.Added, false}},
		},
		{
			name: "nil new: everything removed",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.Removed, false}},
		},
		{
			name: "identical",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.Unchanged, false}},
		},
		{
			name: "same id and hash, other fields differ: still unchanged",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new: buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1",
				deployedAt: t1, history: hist(t, "zz", "zz", "in-place")}),
			want: []want{{"testnet", "a", artifacts.Unchanged, false}},
		},
		{
			name: "in-place upgrade with history",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new: buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h2",
				history: hist(t, "a1", "h1", "in-place")}),
			want: []want{{"testnet", "a", artifacts.WasmHashChanged, true}},
		},
		{
			name: "hash changed without history trail",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h2"}),
			want: []want{{"testnet", "a", artifacts.WasmHashChanged, false}},
		},
		{
			name: "hash changed, history records a different hash",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new: buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h3",
				history: hist(t, "a1", "h2", "in-place")}),
			want: []want{{"testnet", "a", artifacts.WasmHashChanged, false}},
		},
		{
			name: "rollback to an older hash is still wasm-hash-changed",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h2"}),
			new: buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1",
				history: hist(t, "a1", "h2", "in-place")}),
			want: []want{{"testnet", "a", artifacts.WasmHashChanged, true}},
		},
		{
			name: "new instance, different hash",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new: buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a2", hashLabel: "h2",
				history: hist(t, "a1", "h1", "new-contract")}),
			want: []want{{"testnet", "a", artifacts.IDChanged, true}},
		},
		{
			name: "new instance, same hash is still id-changed",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a2", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.IDChanged, false}},
		},
		{
			name: "id and hash both change: id-changed wins",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a2", hashLabel: "h9"}),
			want: []want{{"testnet", "a", artifacts.IDChanged, false}},
		},
		{
			name: "contract added",
			old:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new: buildSnapshot(t,
				spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"},
				spec{network: "testnet", name: "b", idLabel: "b1", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.Unchanged, false}, {"testnet", "b", artifacts.Added, false}},
		},
		{
			name: "contract removed",
			old: buildSnapshot(t,
				spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"},
				spec{network: "testnet", name: "b", idLabel: "b1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			want: []want{{"testnet", "a", artifacts.Unchanged, false}, {"testnet", "b", artifacts.Removed, false}},
		},
		{
			name: "network appears and another disappears",
			old:  buildSnapshot(t, spec{network: "mainnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			new:  buildSnapshot(t, spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"}),
			want: []want{{"mainnet", "a", artifacts.Removed, false}, {"testnet", "a", artifacts.Added, false}},
		},
		{
			name: "same contract name on two networks is matched per network",
			old: buildSnapshot(t,
				spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"},
				spec{network: "futurenet", name: "a", idLabel: "a2", hashLabel: "h1"}),
			new: buildSnapshot(t,
				spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h2"},
				spec{network: "futurenet", name: "a", idLabel: "a2", hashLabel: "h1"}),
			want: []want{{"futurenet", "a", artifacts.Unchanged, false}, {"testnet", "a", artifacts.WasmHashChanged, false}},
		},
		{
			name: "mixed, output sorted by network then contract",
			old: buildSnapshot(t,
				spec{network: "testnet", name: "zeta", idLabel: "z1", hashLabel: "h1"},
				spec{network: "testnet", name: "alpha", idLabel: "a1", hashLabel: "h1"},
				spec{network: "testnet", name: "gone", idLabel: "g1", hashLabel: "h1"},
				spec{network: "testnet", name: "mid", idLabel: "m1", hashLabel: "h1"}),
			new: buildSnapshot(t,
				spec{network: "testnet", name: "zeta", idLabel: "z1", hashLabel: "h1"},
				spec{network: "testnet", name: "alpha", idLabel: "a2", hashLabel: "h1"},
				spec{network: "testnet", name: "mid", idLabel: "m1", hashLabel: "h2"},
				spec{network: "testnet", name: "new", idLabel: "n1", hashLabel: "h1"}),
			want: []want{
				{"testnet", "alpha", artifacts.IDChanged, false},
				{"testnet", "gone", artifacts.Removed, false},
				{"testnet", "mid", artifacts.WasmHashChanged, false},
				{"testnet", "new", artifacts.Added, false},
				{"testnet", "zeta", artifacts.Unchanged, false},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := artifacts.Diff(tc.old, tc.new)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d changes %+v, want %d", len(got), summarize(got), len(tc.want))
			}
			for i, w := range tc.want {
				g := got[i]
				if g.Network != w.network || g.Contract != w.contract || g.Kind != w.kind || g.HistoryRecorded != w.history {
					t.Errorf("change[%d] = %s/%s %s history=%v, want %s/%s %s history=%v",
						i, g.Network, g.Contract, g.Kind, g.HistoryRecorded, w.network, w.contract, w.kind, w.history)
				}
				switch g.Kind {
				case artifacts.Added:
					if g.Old != nil || g.New == nil {
						t.Errorf("change[%d]: Added must have New only", i)
					}
				case artifacts.Removed:
					if g.Old == nil || g.New != nil {
						t.Errorf("change[%d]: Removed must have Old only", i)
					}
				default:
					if g.Old == nil || g.New == nil {
						t.Errorf("change[%d]: %s must have Old and New", i, g.Kind)
					}
				}
			}
		})
	}
}

func summarize(cs artifacts.Changes) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Network+"/"+c.Contract+":"+string(c.Kind))
	}
	return out
}

func TestDiffFixtures(t *testing.T) {
	load := func(name string) *artifacts.Snapshot { return mustParse(t, readFixture(t, name)) }
	initial := load("valid-v2-initial.json")

	cases := []struct {
		name     string
		old, new *artifacts.Snapshot
		kind     artifacts.ChangeKind
		history  bool
	}{
		{"initial -> initial", initial, load("valid-v2-initial.json"), artifacts.Unchanged, false},
		{"v1 -> v2 initial (same id and hash)", load("valid-v1.json"), initial, artifacts.Unchanged, false},
		{"initial -> in-place upgrade", initial, load("valid-v2-inplace-history.json"), artifacts.WasmHashChanged, true},
		{"initial -> forced redeploy", initial, load("valid-v2-new-contract-history.json"), artifacts.IDChanged, true},
		{"in-place -> redeploy", load("valid-v2-inplace-history.json"), load("valid-v2-new-contract-history.json"), artifacts.IDChanged, true},
		{"upgrade then roll back by hand-editing file", load("valid-v2-inplace-history.json"), initial, artifacts.WasmHashChanged, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := artifacts.Diff(tc.old, tc.new)
			if len(got) != 1 {
				t.Fatalf("got %v", summarize(got))
			}
			if got[0].Kind != tc.kind || got[0].HistoryRecorded != tc.history {
				t.Errorf("kind=%s history=%v, want %s/%v", got[0].Kind, got[0].HistoryRecorded, tc.kind, tc.history)
			}
		})
	}
}

func TestChangesHelpers(t *testing.T) {
	old := buildSnapshot(t,
		spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"},
		spec{network: "testnet", name: "b", idLabel: "b1", hashLabel: "h1"})
	cur := buildSnapshot(t,
		spec{network: "testnet", name: "a", idLabel: "a1", hashLabel: "h1"},
		spec{network: "testnet", name: "b", idLabel: "b1", hashLabel: "h2"})
	cs := artifacts.Diff(old, cur)
	if len(cs) != 2 {
		t.Fatalf("len = %d", len(cs))
	}
	act := cs.Actionable()
	if len(act) != 1 || act[0].Contract != "b" {
		t.Errorf("Actionable = %v", summarize(act))
	}
	if !cs.Has(artifacts.Unchanged) || !cs.Has(artifacts.WasmHashChanged) || cs.Has(artifacts.Added) {
		t.Error("Has returned a wrong answer")
	}
	if len(artifacts.Diff(old, old).Actionable()) != 0 {
		t.Error("identical snapshots must have no actionable changes")
	}
}
