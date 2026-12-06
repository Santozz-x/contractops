package artifacts_test

import (
	"errors"
	"sort"
	"testing"

	"contractops/internal/contracts/artifacts"
)

// FuzzParse checks that Parse never panics on arbitrary bytes and that its
// answers are internally consistent: errors are typed and printable, and a
// successful result only ever contains values that pass the field validators.
func FuzzParse(f *testing.F) {
	set := fixtureSet(f)
	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		f.Add(set[n])
	}
	for _, s := range []string{
		"", " ", "{", "}", "[]", "null", "{}", `{"version":2}`, `{"version":1e400}`,
		`{"project":"p","version":2,"networks":{"n":{"contracts":{}}}}`,
		"\xef\xbb\xbf{}", "{\"a\":\"\xff\xfe\"}", `{"a":{"a":{"a":{}}}}`,
	} {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		snap, err := artifacts.Parse(data)
		if err != nil {
			if snap != nil {
				t.Fatal("snapshot returned together with an error")
			}
			var pe *artifacts.ParseError
			if !errors.As(err, &pe) || pe.Kind == nil {
				t.Fatalf("error %T is not a populated *ParseError", err)
			}
			msg := err.Error()
			if msg == "" || len(msg) > 1024 {
				t.Fatalf("error message length %d", len(msg))
			}
			for _, r := range msg {
				if r < 0x20 || r > 0x7e {
					t.Fatalf("non-printable rune %q in error message", r)
				}
			}
			return
		}
		if snap.Version != 1 && snap.Version != 2 {
			t.Fatalf("accepted version %d", snap.Version)
		}
		if snap.Project == "" || len(snap.Networks) == 0 {
			t.Fatal("accepted a snapshot without project or networks")
		}
		if snap.ContentHash != artifacts.ContentHash(data) {
			t.Fatal("content hash mismatch")
		}
		for _, n := range snap.Networks {
			for _, c := range n.Contracts {
				if err := artifacts.ValidContractID(c.ContractID); err != nil {
					t.Fatalf("accepted bad contract id: %v", err)
				}
				if err := artifacts.ValidWasmHash(c.WasmHash); err != nil {
					t.Fatalf("accepted bad wasm hash: %v", err)
				}
				for _, h := range c.History {
					if err := artifacts.ValidContractID(h.ContractID); err != nil {
						t.Fatalf("accepted bad history contract id: %v", err)
					}
					if err := artifacts.ValidWasmHash(h.WasmHash); err != nil {
						t.Fatalf("accepted bad history wasm hash: %v", err)
					}
				}
			}
		}
		// A snapshot must always diff cleanly against itself.
		if artifacts.Diff(snap, snap).Actionable() != nil {
			t.Fatal("snapshot differs from itself")
		}
	})
}
