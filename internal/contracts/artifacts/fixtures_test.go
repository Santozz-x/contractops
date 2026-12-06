package artifacts_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/strkey"
)

// Fixtures live in tests/fixtures/artifacts. They are SPEC-DERIVED: written
// from the schema in docs/phase0-feasibility.md, not captured from a real
// Caatinga run. This file is the single place that generates them, so every
// strkey is produced by the SDK and no checksum is ever typed by hand.
//
// Regenerate with:
//
//	go test ./internal/contracts/artifacts -run TestFixturesUpToDate -update-fixtures
var updateFixtures = flag.Bool("update-fixtures", false, "rewrite tests/fixtures/artifacts from the generator")

const fixturesDir = "../../../tests/fixtures/artifacts"

const (
	t0 = "2026-12-06T10:00:00Z" // first deploy
	t1 = "2026-12-06T11:30:00Z" // upgrade / redeploy
)

// contractIDFor returns a valid contract strkey derived deterministically
// from label. The checksum comes from the SDK.
func contractIDFor(tb testing.TB, label string) string {
	tb.Helper()
	sum := sha256.Sum256([]byte("contractops-fixture-id:" + label))
	id, err := strkey.Encode(strkey.VersionByteContract, sum[:])
	if err != nil {
		tb.Fatalf("encode contract strkey: %v", err)
	}
	return id
}

// accountIDFor returns a valid G... account strkey: a well-formed strkey of
// the wrong kind, the realistic way to get a contractId wrong.
func accountIDFor(tb testing.TB, label string) string {
	tb.Helper()
	sum := sha256.Sum256([]byte("contractops-fixture-account:" + label))
	id, err := strkey.Encode(strkey.VersionByteAccountID, sum[:])
	if err != nil {
		tb.Fatalf("encode account strkey: %v", err)
	}
	return id
}

func wasmHashFor(label string) string {
	sum := sha256.Sum256([]byte("contractops-fixture-wasm:" + label))
	return hex.EncodeToString(sum[:])
}

// corruptChecksum changes the last character of a valid strkey to another
// base32 character and proves, with the SDK, that the result keeps the right
// shape but no longer verifies.
func corruptChecksum(tb testing.TB, id string) string {
	tb.Helper()
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	last := id[len(id)-1]
	for i := 0; i < len(alphabet); i++ {
		cand := id[:len(id)-1] + string(alphabet[i])
		if alphabet[i] == last {
			continue
		}
		if _, err := strkey.Decode(strkey.VersionByteContract, cand); err != nil {
			return cand
		}
	}
	tb.Fatal("could not corrupt strkey checksum")
	return ""
}

type obj = map[string]any

func contractDoc(id, hash, deployedAt string, extra obj) obj {
	c := obj{
		"contractId":         id,
		"wasmHash":           hash,
		"deployedAt":         deployedAt,
		"sourcePath":         "contracts/payment_vault",
		"wasmPath":           "target/wasm32v1-none/release/payment_vault.wasm",
		"dependencies":       []any{},
		"resolvedDeployArgs": obj{"admin": "deployer", "fee_bps": 30, "paused": false},
	}
	for k, v := range extra {
		c[k] = v
	}
	return c
}

func artifactDoc(version int, network string, contracts obj) obj {
	return obj{
		"project": "contractops-demo",
		"version": version,
		"networks": obj{
			network: obj{
				"dependencyGraph": obj{"payment_vault": []any{}},
				"contracts":       contracts,
			},
		},
	}
}

func marshalFixture(tb testing.TB, doc any) []byte {
	tb.Helper()
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		tb.Fatalf("marshal fixture: %v", err)
	}
	return append(b, '\n')
}

// fixtureSet builds every fixture file, keyed by file name.
func fixtureSet(tb testing.TB) map[string][]byte {
	tb.Helper()
	idA := contractIDFor(tb, "payment_vault/instance-1")
	idB := contractIDFor(tb, "payment_vault/instance-2")
	h1 := wasmHashFor("payment_vault/v1")
	h2 := wasmHashFor("payment_vault/v2")

	out := map[string][]byte{}

	// Valid: schema version 1, no upgrade fields.
	out["valid-v1.json"] = marshalFixture(tb, artifactDoc(1, "testnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, nil),
	}))

	// Valid: schema version 2, freshly deployed, empty history.
	out["valid-v2-initial.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, obj{
			"upgradeStrategy": "in-place",
			"history":         []any{},
			"metadata":        obj{},
		}),
	}))

	// Valid: schema version 2 after an in-place upgrade. Same contractId, new
	// wasmHash, the old hash moved to history with upgradeType in-place.
	out["valid-v2-inplace-history.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idA, h2, t1, obj{
			"upgradeStrategy": "in-place",
			"history": []any{obj{
				"contractId":   idA,
				"wasmHash":     h1,
				"deployedAt":   t0,
				"supersededAt": t1,
				"reason":       "upgrade",
				"upgradeType":  "in-place",
			}},
			"metadata": obj{},
		}),
	}))

	// Valid: schema version 2 after a forced redeploy. New contractId, the old
	// instance recorded in history with upgradeType new-contract.
	out["valid-v2-new-contract-history.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idB, h2, t1, obj{
			"upgradeStrategy": "redeploy",
			"history": []any{obj{
				"contractId":   idA,
				"wasmHash":     h1,
				"deployedAt":   t0,
				"supersededAt": t1,
				"reason":       "force-redeploy",
				"upgradeType":  "new-contract",
			}},
			"metadata": obj{},
		}),
	}))

	// Valid: unknown optional fields at several levels must be tolerated and
	// reported, not rejected.
	unk := artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, obj{
			"futureContractField": "tolerated",
		}),
	})
	unk["generatedBy"] = "spec-derived-fixture"
	unk["networks"].(obj)["testnet"].(obj)["futureNetworkField"] = true
	out["valid-v2-unknown-fields.json"] = marshalFixture(tb, unk)

	// Valid schema, but the only network is "mainnet": a consumer asking for
	// "testnet" must be told the network is missing.
	out["wrong-network.json"] = marshalFixture(tb, artifactDoc(2, "mainnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, nil),
	}))

	// Invalid: contractId is a well-formed G... account strkey, not a C... id.
	out["invalid-contract-id-format.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(accountIDFor(tb, "payment_vault"), h1, t0, nil),
	}))

	// Invalid: right shape, strkey checksum does not verify.
	out["invalid-contract-id-checksum.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(corruptChecksum(tb, idA), h1, t0, nil),
	}))

	// Invalid: wasmHash has 63 hex characters.
	out["invalid-wasm-hash.json"] = marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idA, h1[:63], t0, nil),
	}))

	// Invalid: schema version 3 is newer than we understand.
	out["invalid-version-3.json"] = marshalFixture(tb, artifactDoc(3, "testnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, nil),
	}))

	// Invalid: "networks" present but empty.
	empty := artifactDoc(2, "testnet", nil)
	empty["networks"] = obj{}
	out["invalid-empty-networks.json"] = marshalFixture(tb, empty)

	// Invalid: not JSON.
	out["invalid-malformed.json"] = []byte("{\n  \"project\": \"contractops-demo\",\n  \"version\": 2,\n  \"networks\": { , , }\n}\n")

	// Invalid: a half-written file, a valid v2 document cut off mid-value.
	whole := marshalFixture(tb, artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(idA, h1, t0, obj{"upgradeStrategy": "in-place"}),
	}))
	cut := bytes.Index(whole, []byte(`"wasmHash"`)) + len(`"wasmHash": "`) + 20
	out["invalid-truncated.json"] = append([]byte(nil), whole[:cut]...)

	// Invalid: the same contract name twice in one "contracts" object. Must be
	// written as text; no JSON encoder will emit duplicate keys.
	one := func(id, hash string) string {
		b, _ := json.MarshalIndent(contractDoc(id, hash, t0, nil), "        ", "  ")
		return string(b)
	}
	out["invalid-duplicate-contract-names.json"] = []byte(fmt.Sprintf(`{
  "project": "contractops-demo",
  "version": 2,
  "networks": {
    "testnet": {
      "contracts": {
        "payment_vault": %s,
        "payment_vault": %s
      }
    }
  }
}
`, one(idA, h1), one(idB, h2)))

	return out
}

func readFixture(tb testing.TB, name string) []byte {
	tb.Helper()
	b, err := os.ReadFile(filepath.Join(fixturesDir, name))
	if err != nil {
		tb.Fatalf("read fixture %s: %v (regenerate with -update-fixtures)", name, err)
	}
	return b
}

// TestFixturesUpToDate guarantees the committed files are exactly what the
// generator produces, so fixtures can never drift from the SDK-derived values.
func TestFixturesUpToDate(t *testing.T) {
	set := fixtureSet(t)

	if *updateFixtures {
		if err := os.MkdirAll(fixturesDir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, data := range set {
			if err := os.WriteFile(filepath.Join(fixturesDir, name), data, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	names := make([]string, 0, len(set))
	for n := range set {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			got := readFixture(t, name)
			if !bytes.Equal(got, set[name]) {
				t.Fatalf("fixture %s differs from generator output; run with -update-fixtures", name)
			}
		})
	}

	// No stray .json files that the generator does not know about.
	entries, err := os.ReadDir(fixturesDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			if _, ok := set[e.Name()]; !ok {
				t.Errorf("unexpected fixture file %s not produced by the generator", e.Name())
			}
		}
	}
}
