package versions

import (
	"testing"

	"contractops/internal/contracts/registry"
)

func TestClassify(t *testing.T) {
	active := &registry.Deployment{ContractID: "CA", WasmHash: "h1"}
	cases := []struct {
		name     string
		active   *registry.Deployment
		id, hash string
		kind     registry.ChangeKind
		noop     bool
	}{
		{"first time", nil, "CA", "h1", registry.ChangeInitial, false},
		{"same everything", active, "CA", "h1", "", true},
		{"upgrade in place", active, "CA", "h2", registry.ChangeInPlace, false},
		{"redeploy new instance", active, "CB", "h1", registry.ChangeNewInstance, false},
		{"new instance and new code", active, "CB", "h2", registry.ChangeNewInstance, false},
	}
	for _, c := range cases {
		kind, noop := Classify(c.active, c.id, c.hash)
		if kind != c.kind || noop != c.noop {
			t.Errorf("%s: got (%q,%v), want (%q,%v)", c.name, kind, noop, c.kind, c.noop)
		}
	}
}
