package artifacts

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRealCaptures parses every file captured from a real Caatinga run.
// These files are produced by the Caatinga CLI against testnet, not derived from the spec.
func TestRealCaptures(t *testing.T) {
	files, err := filepath.Glob("../../../tests/fixtures/artifacts/real/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no real captures found: %v", err)
	}
	for _, f := range files {
		t.Run(filepath.Base(f), func(t *testing.T) {
			data, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			snap, err := Parse(data)
			if err != nil {
				t.Fatalf("real Caatinga output rejected by parser: %v", err)
			}
			if len(snap.UnknownFields) != 0 {
				t.Errorf("parser saw fields it does not know: %v", snap.UnknownFields)
			}
		})
	}
}
