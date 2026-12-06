package artifacts_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"contractops/internal/contracts/artifacts"
)

// ---------------------------------------------------------------------------
// Fixture-driven tests.
// ---------------------------------------------------------------------------

func TestParseFixtures(t *testing.T) {
	idA := contractIDFor(t, "payment_vault/instance-1")
	idB := contractIDFor(t, "payment_vault/instance-2")
	h1 := wasmHashFor("payment_vault/v1")
	h2 := wasmHashFor("payment_vault/v2")

	valid := []struct {
		file       string
		version    int
		id, hash   string
		strategy   artifacts.UpgradeStrategy
		historyLen int
		unknown    []string
	}{
		{"valid-v1.json", 1, idA, h1, "", 0, nil},
		{"valid-v2-initial.json", 2, idA, h1, artifacts.UpgradeStrategyInPlace, 0, nil},
		{"valid-v2-inplace-history.json", 2, idA, h2, artifacts.UpgradeStrategyInPlace, 1, nil},
		{"valid-v2-new-contract-history.json", 2, idB, h2, artifacts.UpgradeStrategyRedeploy, 1, nil},
		{"valid-v2-unknown-fields.json", 2, idA, h1, "", 0, []string{
			"generatedBy",
			"networks.testnet.contracts.payment_vault.futureContractField",
			"networks.testnet.futureNetworkField",
		}},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.file, func(t *testing.T) {
			data := readFixture(t, tc.file)
			snap, err := artifacts.Parse(data)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if snap.Version != tc.version {
				t.Errorf("version = %d, want %d", snap.Version, tc.version)
			}
			if snap.Project != "contractops-demo" {
				t.Errorf("project = %q", snap.Project)
			}
			c, err := snap.Contract("testnet", "payment_vault")
			if err != nil {
				t.Fatalf("Contract: %v", err)
			}
			if c.ContractID != tc.id || c.WasmHash != tc.hash {
				t.Errorf("id/hash = %s/%s, want %s/%s", c.ContractID, c.WasmHash, tc.id, tc.hash)
			}
			if c.UpgradeStrategy != tc.strategy {
				t.Errorf("strategy = %q, want %q", c.UpgradeStrategy, tc.strategy)
			}
			if len(c.History) != tc.historyLen {
				t.Errorf("history len = %d, want %d", len(c.History), tc.historyLen)
			}
			if c.DeployedAt.IsZero() {
				t.Error("deployedAt not set")
			}
			if got, want := strings.Join(snap.UnknownFields, ","), strings.Join(tc.unknown, ","); got != want {
				t.Errorf("unknown fields = %q, want %q", got, want)
			}
			if want := sha256Hex(data); snap.ContentHash != want {
				t.Errorf("ContentHash = %s, want %s", snap.ContentHash, want)
			}
			if string(snap.Networks["testnet"].DependencyGraph) == "" {
				t.Error("dependencyGraph not carried")
			}
		})
	}

	t.Run("valid/history-contents", func(t *testing.T) {
		snap := mustParse(t, readFixture(t, "valid-v2-inplace-history.json"))
		c, _ := snap.Contract("testnet", "payment_vault")
		h := c.History[0]
		if h.ContractID != idA || h.WasmHash != h1 {
			t.Errorf("history id/hash = %s/%s", h.ContractID, h.WasmHash)
		}
		if h.Reason != artifacts.ReasonUpgrade || h.UpgradeType != artifacts.UpgradeTypeInPlace {
			t.Errorf("reason/type = %s/%s", h.Reason, h.UpgradeType)
		}
		if h.DeployedAt == nil || h.SupersededAt == nil || !h.SupersededAt.After(*h.DeployedAt) {
			t.Errorf("history timestamps = %v / %v", h.DeployedAt, h.SupersededAt)
		}
		snap2 := mustParse(t, readFixture(t, "valid-v2-new-contract-history.json"))
		c2, _ := snap2.Contract("testnet", "payment_vault")
		if c2.History[0].Reason != artifacts.ReasonForceRedeploy || c2.History[0].UpgradeType != artifacts.UpgradeTypeNewContract {
			t.Errorf("new-contract history = %+v", c2.History[0])
		}
	})

	t.Run("valid/resolved-args-primitives", func(t *testing.T) {
		snap := mustParse(t, readFixture(t, "valid-v2-initial.json"))
		c, _ := snap.Contract("testnet", "payment_vault")
		if c.ResolvedDeployArgs["admin"] != "deployer" {
			t.Errorf("admin = %#v", c.ResolvedDeployArgs["admin"])
		}
		if c.ResolvedDeployArgs["fee_bps"] != json.Number("30") {
			t.Errorf("fee_bps = %#v", c.ResolvedDeployArgs["fee_bps"])
		}
		if c.ResolvedDeployArgs["paused"] != false {
			t.Errorf("paused = %#v", c.ResolvedDeployArgs["paused"])
		}
	})

	invalid := []struct {
		file string
		kind error
		path string // substring expected in ParseError.Path
		// retryable is whether a watcher should retry instead of rejecting.
		retryable bool
	}{
		{"invalid-contract-id-format.json", artifacts.ErrInvalidContractID, "contracts.payment_vault.contractId", false},
		{"invalid-contract-id-checksum.json", artifacts.ErrContractIDChecksum, "contracts.payment_vault.contractId", false},
		{"invalid-wasm-hash.json", artifacts.ErrInvalidWasmHash, "contracts.payment_vault.wasmHash", false},
		{"invalid-version-3.json", artifacts.ErrUnsupportedVersion, "version", false},
		{"invalid-empty-networks.json", artifacts.ErrNoNetworks, "networks", false},
		{"invalid-malformed.json", artifacts.ErrMalformedJSON, "", true},
		{"invalid-truncated.json", artifacts.ErrTruncated, "", true},
		{"invalid-duplicate-contract-names.json", artifacts.ErrDuplicateKey, "networks.testnet.contracts.payment_vault", false},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.file, func(t *testing.T) {
			snap, err := artifacts.Parse(readFixture(t, tc.file))
			if err == nil {
				t.Fatalf("Parse succeeded, want %v", tc.kind)
			}
			if snap != nil {
				t.Error("snapshot must be nil on error")
			}
			if !errors.Is(err, tc.kind) {
				t.Fatalf("error = %v, want Is(%v)", err, tc.kind)
			}
			var pe *artifacts.ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("error %T is not *ParseError", err)
			}
			if !strings.Contains(pe.Path, tc.path) {
				t.Errorf("path = %q, want substring %q", pe.Path, tc.path)
			}
			if got := artifacts.IsRetryable(err); got != tc.retryable {
				t.Errorf("IsRetryable = %v, want %v", got, tc.retryable)
			}
		})
	}

	t.Run("wrong-network", func(t *testing.T) {
		snap := mustParse(t, readFixture(t, "wrong-network.json"))
		if _, err := snap.Network("testnet"); !errors.Is(err, artifacts.ErrNetworkNotFound) {
			t.Fatalf("Network(testnet) err = %v, want ErrNetworkNotFound", err)
		}
		if _, err := snap.Contract("testnet", "payment_vault"); !errors.Is(err, artifacts.ErrNetworkNotFound) {
			t.Fatalf("Contract err = %v, want ErrNetworkNotFound", err)
		}
		if _, err := snap.Contract("mainnet", "nope"); !errors.Is(err, artifacts.ErrContractNotFound) {
			t.Fatalf("Contract(unknown) err = %v, want ErrContractNotFound", err)
		}
		if got := snap.NetworkNames(); len(got) != 1 || got[0] != "mainnet" {
			t.Errorf("NetworkNames = %v", got)
		}
	})
}

// Every strict prefix of a valid document must be rejected, never accepted
// and never a panic, and it must be classified as retryable (half-written).
func TestParseEveryTruncationIsRejectedAndRetryable(t *testing.T) {
	for _, file := range []string{"valid-v2-inplace-history.json", "valid-v1.json"} {
		full := bytes.TrimSpace(readFixture(t, file))
		for n := 0; n < len(full); n++ {
			_, err := artifacts.Parse(full[:n])
			if err == nil {
				t.Fatalf("%s: prefix of %d/%d bytes was accepted", file, n, len(full))
			}
			if !artifacts.IsRetryable(err) {
				t.Fatalf("%s: prefix of %d bytes gave non-retryable error %v", file, n, err)
			}
		}
		if _, err := artifacts.Parse(full); err != nil {
			t.Fatalf("%s: full document rejected: %v", file, err)
		}
	}
}

// ---------------------------------------------------------------------------
// Mutation table: start from a valid document, break exactly one thing.
// ---------------------------------------------------------------------------

func baseDoc(t testing.TB) obj {
	t.Helper()
	return artifactDoc(2, "testnet", obj{
		"payment_vault": contractDoc(contractIDFor(t, "payment_vault/instance-1"), wasmHashFor("payment_vault/v1"), t0, obj{
			"upgradeStrategy": "in-place",
			"history": []any{obj{
				"contractId":   contractIDFor(t, "payment_vault/instance-1"),
				"wasmHash":     wasmHashFor("payment_vault/v0"),
				"deployedAt":   t0,
				"supersededAt": t1,
				"reason":       "upgrade",
				"upgradeType":  "in-place",
			}},
			"metadata": obj{},
		}),
	})
}

func contractOf(doc obj) obj {
	return doc["networks"].(obj)["testnet"].(obj)["contracts"].(obj)["payment_vault"].(obj)
}
func networkOf(doc obj) obj { return doc["networks"].(obj)["testnet"].(obj) }
func historyOf(doc obj) obj { return contractOf(doc)["history"].([]any)[0].(obj) }

func TestParseStructuralViolations(t *testing.T) {
	const cpath = "networks.testnet.contracts.payment_vault."
	cases := []struct {
		name   string
		mutate func(d obj)
		// raw, if non-empty, replaces the first element with the second in the
		// marshaled text (for values encoding/json would never emit).
		raw  [2]string
		kind error
		path string
	}{
		// root
		{name: "project missing", mutate: func(d obj) { delete(d, "project") }, kind: artifacts.ErrMissingField, path: "project"},
		{name: "project wrong type", mutate: func(d obj) { d["project"] = 7 }, kind: artifacts.ErrWrongType, path: "project"},
		{name: "project empty", mutate: func(d obj) { d["project"] = "" }, kind: artifacts.ErrInvalidValue, path: "project"},
		{name: "version missing", mutate: func(d obj) { delete(d, "version") }, kind: artifacts.ErrMissingField, path: "version"},
		{name: "version string", mutate: func(d obj) { d["version"] = "2" }, kind: artifacts.ErrWrongType, path: "version"},
		{name: "version float", raw: [2]string{`"version": 2`, `"version": 2.5`}, kind: artifacts.ErrWrongType, path: "version"},
		{name: "version exponent", raw: [2]string{`"version": 2`, `"version": 2e0`}, kind: artifacts.ErrWrongType, path: "version"},
		{name: "version bool", mutate: func(d obj) { d["version"] = true }, kind: artifacts.ErrWrongType, path: "version"},
		{name: "version null", mutate: func(d obj) { d["version"] = nil }, kind: artifacts.ErrWrongType, path: "version"},
		{name: "version zero", mutate: func(d obj) { d["version"] = 0 }, kind: artifacts.ErrUnsupportedVersion, path: "version"},
		{name: "version negative", mutate: func(d obj) { d["version"] = -1 }, kind: artifacts.ErrUnsupportedVersion, path: "version"},
		{name: "version 3", mutate: func(d obj) { d["version"] = 3 }, kind: artifacts.ErrUnsupportedVersion, path: "version"},
		{name: "version huge", raw: [2]string{`"version": 2`, `"version": 99999999999999999999999`}, kind: artifacts.ErrUnsupportedVersion, path: "version"},
		{name: "version checked before other fields", mutate: func(d obj) { d["version"] = 9; delete(d, "project") }, kind: artifacts.ErrUnsupportedVersion, path: "version"},
		{name: "networks missing", mutate: func(d obj) { delete(d, "networks") }, kind: artifacts.ErrMissingField, path: "networks"},
		{name: "networks array", mutate: func(d obj) { d["networks"] = []any{} }, kind: artifacts.ErrWrongType, path: "networks"},
		{name: "networks null", mutate: func(d obj) { d["networks"] = nil }, kind: artifacts.ErrWrongType, path: "networks"},
		{name: "networks empty", mutate: func(d obj) { d["networks"] = obj{} }, kind: artifacts.ErrNoNetworks, path: "networks"},
		// network
		{name: "network not object", mutate: func(d obj) { d["networks"].(obj)["testnet"] = "x" }, kind: artifacts.ErrWrongType, path: "networks.testnet"},
		{name: "network name empty", mutate: func(d obj) { d["networks"].(obj)[""] = obj{"contracts": obj{}} }, kind: artifacts.ErrInvalidValue, path: "networks"},
		{name: "contracts missing", mutate: func(d obj) { delete(networkOf(d), "contracts") }, kind: artifacts.ErrMissingField, path: "networks.testnet.contracts"},
		{name: "contracts array", mutate: func(d obj) { networkOf(d)["contracts"] = []any{} }, kind: artifacts.ErrWrongType, path: "networks.testnet.contracts"},
		{name: "dependencyGraph string", mutate: func(d obj) { networkOf(d)["dependencyGraph"] = "x" }, kind: artifacts.ErrWrongType, path: "networks.testnet.dependencyGraph"},
		// contract
		{name: "contract not object", mutate: func(d obj) { networkOf(d)["contracts"].(obj)["payment_vault"] = 1 }, kind: artifacts.ErrWrongType, path: "contracts.payment_vault"},
		{name: "contract name empty", mutate: func(d obj) { networkOf(d)["contracts"].(obj)[""] = obj{} }, kind: artifacts.ErrInvalidValue, path: "contracts"},
		{name: "contractId missing", mutate: func(d obj) { delete(contractOf(d), "contractId") }, kind: artifacts.ErrMissingField, path: cpath + "contractId"},
		{name: "contractId number", mutate: func(d obj) { contractOf(d)["contractId"] = 5 }, kind: artifacts.ErrWrongType, path: cpath + "contractId"},
		{name: "contractId null", mutate: func(d obj) { contractOf(d)["contractId"] = nil }, kind: artifacts.ErrWrongType, path: cpath + "contractId"},
		{name: "contractId empty", mutate: func(d obj) { contractOf(d)["contractId"] = "" }, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId lowercase", mutate: func(d obj) {
			contractOf(d)["contractId"] = strings.ToLower(contractIDFor(t, "payment_vault/instance-1"))
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId too short", mutate: func(d obj) {
			contractOf(d)["contractId"] = contractIDFor(t, "payment_vault/instance-1")[:55]
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId too long", mutate: func(d obj) {
			contractOf(d)["contractId"] = contractIDFor(t, "payment_vault/instance-1") + "A"
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId padded", mutate: func(d obj) {
			contractOf(d)["contractId"] = " " + contractIDFor(t, "payment_vault/instance-1")
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId base32 digit 1", mutate: func(d obj) {
			contractOf(d)["contractId"] = "C" + strings.Repeat("1", 55)
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId is account key", mutate: func(d obj) { contractOf(d)["contractId"] = accountIDFor(t, "x") }, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "contractId bad checksum", mutate: func(d obj) {
			contractOf(d)["contractId"] = corruptChecksum(t, contractIDFor(t, "payment_vault/instance-1"))
		}, kind: artifacts.ErrContractIDChecksum, path: cpath + "contractId"},
		{name: "contractId bad checksum is also invalid id", mutate: func(d obj) {
			contractOf(d)["contractId"] = corruptChecksum(t, contractIDFor(t, "payment_vault/instance-1"))
		}, kind: artifacts.ErrInvalidContractID, path: cpath + "contractId"},
		{name: "wasmHash missing", mutate: func(d obj) { delete(contractOf(d), "wasmHash") }, kind: artifacts.ErrMissingField, path: cpath + "wasmHash"},
		{name: "wasmHash number", mutate: func(d obj) { contractOf(d)["wasmHash"] = 1 }, kind: artifacts.ErrWrongType, path: cpath + "wasmHash"},
		{name: "wasmHash uppercase", mutate: func(d obj) { contractOf(d)["wasmHash"] = strings.ToUpper(wasmHashFor("x")) }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "wasmHash"},
		{name: "wasmHash 63 chars", mutate: func(d obj) { contractOf(d)["wasmHash"] = wasmHashFor("x")[:63] }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "wasmHash"},
		{name: "wasmHash 65 chars", mutate: func(d obj) { contractOf(d)["wasmHash"] = wasmHashFor("x") + "0" }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "wasmHash"},
		{name: "wasmHash non hex", mutate: func(d obj) { contractOf(d)["wasmHash"] = strings.Repeat("g", 64) }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "wasmHash"},
		{name: "wasmHash 0x prefix", mutate: func(d obj) { contractOf(d)["wasmHash"] = "0x" + wasmHashFor("x")[:62] }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "wasmHash"},
		{name: "deployedAt missing", mutate: func(d obj) { delete(contractOf(d), "deployedAt") }, kind: artifacts.ErrMissingField, path: cpath + "deployedAt"},
		{name: "deployedAt not rfc3339", mutate: func(d obj) { contractOf(d)["deployedAt"] = "yesterday" }, kind: artifacts.ErrInvalidTimestamp, path: cpath + "deployedAt"},
		{name: "deployedAt space separator", mutate: func(d obj) { contractOf(d)["deployedAt"] = "2026-12-06 10:00:00" }, kind: artifacts.ErrInvalidTimestamp, path: cpath + "deployedAt"},
		{name: "deployedAt no zone", mutate: func(d obj) { contractOf(d)["deployedAt"] = "2026-12-06T10:00:00" }, kind: artifacts.ErrInvalidTimestamp, path: cpath + "deployedAt"},
		{name: "deployedAt epoch number", mutate: func(d obj) { contractOf(d)["deployedAt"] = 1780000000 }, kind: artifacts.ErrWrongType, path: cpath + "deployedAt"},
		{name: "sourcePath number", mutate: func(d obj) { contractOf(d)["sourcePath"] = 3 }, kind: artifacts.ErrWrongType, path: cpath + "sourcePath"},
		{name: "wasmPath bool", mutate: func(d obj) { contractOf(d)["wasmPath"] = true }, kind: artifacts.ErrWrongType, path: cpath + "wasmPath"},
		{name: "dependencies object", mutate: func(d obj) { contractOf(d)["dependencies"] = obj{} }, kind: artifacts.ErrWrongType, path: cpath + "dependencies"},
		{name: "dependencies non-string element", mutate: func(d obj) { contractOf(d)["dependencies"] = []any{"a", 1} }, kind: artifacts.ErrWrongType, path: cpath + "dependencies[1]"},
		{name: "resolvedDeployArgs array", mutate: func(d obj) { contractOf(d)["resolvedDeployArgs"] = []any{} }, kind: artifacts.ErrWrongType, path: cpath + "resolvedDeployArgs"},
		{name: "resolvedDeployArgs nested object", mutate: func(d obj) { contractOf(d)["resolvedDeployArgs"] = obj{"a": obj{"b": 1}} }, kind: artifacts.ErrInvalidValue, path: cpath + "resolvedDeployArgs.a"},
		{name: "resolvedDeployArgs nested array", mutate: func(d obj) { contractOf(d)["resolvedDeployArgs"] = obj{"a": []any{1}} }, kind: artifacts.ErrInvalidValue, path: cpath + "resolvedDeployArgs.a"},
		{name: "upgradeStrategy unknown", mutate: func(d obj) { contractOf(d)["upgradeStrategy"] = "bogus" }, kind: artifacts.ErrInvalidEnum, path: cpath + "upgradeStrategy"},
		{name: "upgradeStrategy wrong case", mutate: func(d obj) { contractOf(d)["upgradeStrategy"] = "In-Place" }, kind: artifacts.ErrInvalidEnum, path: cpath + "upgradeStrategy"},
		{name: "upgradeStrategy number", mutate: func(d obj) { contractOf(d)["upgradeStrategy"] = 1 }, kind: artifacts.ErrWrongType, path: cpath + "upgradeStrategy"},
		{name: "metadata array", mutate: func(d obj) { contractOf(d)["metadata"] = []any{} }, kind: artifacts.ErrWrongType, path: cpath + "metadata"},
		// history
		{name: "history object", mutate: func(d obj) { contractOf(d)["history"] = obj{} }, kind: artifacts.ErrWrongType, path: cpath + "history"},
		{name: "history element not object", mutate: func(d obj) { contractOf(d)["history"] = []any{"x"} }, kind: artifacts.ErrWrongType, path: cpath + "history[0]"},
		{name: "history contractId missing", mutate: func(d obj) { delete(historyOf(d), "contractId") }, kind: artifacts.ErrMissingField, path: cpath + "history[0].contractId"},
		{name: "history contractId bad checksum", mutate: func(d obj) {
			historyOf(d)["contractId"] = corruptChecksum(t, contractIDFor(t, "payment_vault/instance-1"))
		}, kind: artifacts.ErrContractIDChecksum, path: cpath + "history[0].contractId"},
		{name: "history wasmHash bad", mutate: func(d obj) { historyOf(d)["wasmHash"] = "abc" }, kind: artifacts.ErrInvalidWasmHash, path: cpath + "history[0].wasmHash"},
		{name: "history deployedAt bad", mutate: func(d obj) { historyOf(d)["deployedAt"] = "nope" }, kind: artifacts.ErrInvalidTimestamp, path: cpath + "history[0].deployedAt"},
		{name: "history supersededAt bad", mutate: func(d obj) { historyOf(d)["supersededAt"] = "nope" }, kind: artifacts.ErrInvalidTimestamp, path: cpath + "history[0].supersededAt"},
		{name: "history reason unknown", mutate: func(d obj) { historyOf(d)["reason"] = "bogus" }, kind: artifacts.ErrInvalidEnum, path: cpath + "history[0].reason"},
		{name: "history upgradeType unknown", mutate: func(d obj) { historyOf(d)["upgradeType"] = "bogus" }, kind: artifacts.ErrInvalidEnum, path: cpath + "history[0].upgradeType"},
		{name: "history metadata string", mutate: func(d obj) { historyOf(d)["metadata"] = "x" }, kind: artifacts.ErrWrongType, path: cpath + "history[0].metadata"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := baseDoc(t)
			// Sanity: the base document is valid before we break it.
			if tc.mutate != nil {
				tc.mutate(doc)
			}
			data := marshalFixture(t, doc)
			if tc.raw[0] != "" {
				if !bytes.Contains(data, []byte(tc.raw[0])) {
					t.Fatalf("raw target %q not found in base document", tc.raw[0])
				}
				data = bytes.Replace(data, []byte(tc.raw[0]), []byte(tc.raw[1]), 1)
			}
			snap, err := artifacts.Parse(data)
			if err == nil {
				t.Fatalf("Parse succeeded (%v), want %v", snap.Project, tc.kind)
			}
			if !errors.Is(err, tc.kind) {
				t.Fatalf("error = %v, want Is(%v)", err, tc.kind)
			}
			var pe *artifacts.ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("error %T is not *ParseError", err)
			}
			if !strings.Contains(pe.Path, tc.path) {
				t.Errorf("path = %q, want it to contain %q", pe.Path, tc.path)
			}
			if artifacts.IsRetryable(err) {
				t.Errorf("schema violation must not be retryable: %v", err)
			}
		})
	}

	t.Run("base document is valid", func(t *testing.T) {
		if _, err := artifacts.Parse(marshalFixture(t, baseDoc(t))); err != nil {
			t.Fatalf("base document rejected: %v", err)
		}
	})
}

func TestParseUnsupportedVersionCarriesNumber(t *testing.T) {
	_, err := artifacts.Parse(readFixture(t, "invalid-version-3.json"))
	var pe *artifacts.ParseError
	if !errors.As(err, &pe) || pe.Version != 3 {
		t.Fatalf("err = %v, Version = %v, want 3", err, pe)
	}
	if !errors.Is(err, artifacts.ErrUnsupportedVersion) {
		t.Fatalf("not ErrUnsupportedVersion: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Tolerated variations.
// ---------------------------------------------------------------------------

func TestParseTolerates(t *testing.T) {
	t.Run("optional fields null or absent", func(t *testing.T) {
		doc := baseDoc(t)
		c := contractOf(doc)
		for _, k := range []string{"sourcePath", "wasmPath", "dependencies", "resolvedDeployArgs", "upgradeStrategy", "history", "metadata"} {
			c[k] = nil
		}
		networkOf(doc)["dependencyGraph"] = nil
		snap := mustParse(t, marshalFixture(t, doc))
		got, _ := snap.Contract("testnet", "payment_vault")
		if got.UpgradeStrategy != artifacts.UpgradeStrategyUnset || len(got.History) != 0 || got.SourcePath != "" {
			t.Errorf("null optional fields not treated as absent: %+v", got)
		}
		if snap.Networks["testnet"].DependencyGraph != nil {
			t.Error("null dependencyGraph should be absent")
		}
	})

	t.Run("only required fields", func(t *testing.T) {
		doc := artifactDoc(2, "testnet", obj{"c": obj{
			"contractId": contractIDFor(t, "c"),
			"wasmHash":   wasmHashFor("c"),
			"deployedAt": t0,
		}})
		delete(networkOf(doc), "dependencyGraph")
		mustParse(t, marshalFixture(t, doc))
	})

	t.Run("network with no contracts", func(t *testing.T) {
		doc := artifactDoc(2, "testnet", obj{})
		snap := mustParse(t, marshalFixture(t, doc))
		if len(snap.Networks["testnet"].Contracts) != 0 {
			t.Error("expected zero contracts")
		}
	})

	t.Run("dependencyGraph as array", func(t *testing.T) {
		doc := baseDoc(t)
		networkOf(doc)["dependencyGraph"] = []any{"a", "b"}
		snap := mustParse(t, marshalFixture(t, doc))
		if string(snap.Networks["testnet"].DependencyGraph) != `["a","b"]` && !strings.Contains(string(snap.Networks["testnet"].DependencyGraph), `"a"`) {
			t.Errorf("dependencyGraph = %s", snap.Networks["testnet"].DependencyGraph)
		}
	})

	t.Run("all primitive deploy args", func(t *testing.T) {
		doc := baseDoc(t)
		contractOf(doc)["resolvedDeployArgs"] = obj{"s": "x", "n": 1.5, "i": json.Number("12345678901234567890"), "b": true, "f": false, "z": nil}
		snap := mustParse(t, marshalFixture(t, doc))
		c, _ := snap.Contract("testnet", "payment_vault")
		a := c.ResolvedDeployArgs
		if a["s"] != "x" || a["b"] != true || a["f"] != false {
			t.Errorf("args = %#v", a)
		}
		if v, ok := a["z"]; !ok || v != nil {
			t.Errorf("null arg = %#v, %v", v, ok)
		}
		if a["i"] != json.Number("12345678901234567890") {
			t.Errorf("large integer lost precision: %#v", a["i"])
		}
	})

	t.Run("free-form metadata keeps numbers exact", func(t *testing.T) {
		doc := baseDoc(t)
		contractOf(doc)["metadata"] = obj{"nested": obj{"list": []any{1, "a", nil}}, "big": json.Number("12345678901234567890")}
		snap := mustParse(t, marshalFixture(t, doc))
		c, _ := snap.Contract("testnet", "payment_vault")
		if c.Metadata["big"] != json.Number("12345678901234567890") {
			t.Errorf("metadata big = %#v", c.Metadata["big"])
		}
	})

	t.Run("timestamps with offset and fraction normalize to UTC", func(t *testing.T) {
		doc := baseDoc(t)
		contractOf(doc)["deployedAt"] = "2026-12-06T07:00:00.250-03:00"
		snap := mustParse(t, marshalFixture(t, doc))
		c, _ := snap.Contract("testnet", "payment_vault")
		if got := c.DeployedAt.Format("2006-01-02T15:04:05.000Z07:00"); got != "2026-12-06T10:00:00.250Z" {
			t.Errorf("deployedAt = %s", got)
		}
	})

	t.Run("surrounding whitespace and CRLF", func(t *testing.T) {
		data := readFixture(t, "valid-v2-initial.json")
		data = append([]byte("\r\n  \t"), bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n"))...)
		mustParse(t, data)
	})
}

// ---------------------------------------------------------------------------
// Whole-input problems.
// ---------------------------------------------------------------------------

func TestParseInputProblems(t *testing.T) {
	valid := readFixture(t, "valid-v2-initial.json")
	deep := strings.Repeat(`{"a":`, artifacts.MaxDepth+5) + "1" + strings.Repeat("}", artifacts.MaxDepth+5)

	cases := []struct {
		name  string
		input []byte
		kind  error
	}{
		{"nil", nil, artifacts.ErrEmptyInput},
		{"empty", []byte{}, artifacts.ErrEmptyInput},
		{"whitespace only", []byte(" \n\t\r\n"), artifacts.ErrEmptyInput},
		{"NUL bytes", bytes.Repeat([]byte{0}, 16), artifacts.ErrMalformedJSON},
		{"garbage", []byte("not json at all"), artifacts.ErrMalformedJSON},
		{"open brace only", []byte("{"), artifacts.ErrTruncated},
		{"cut after colon", []byte(`{"project":`), artifacts.ErrTruncated},
		{"cut inside string", []byte(`{"project":"abc`), artifacts.ErrTruncated},
		{"cut inside array", []byte(`{"a":[1,2`), artifacts.ErrTruncated},
		{"top-level null", []byte("null"), artifacts.ErrWrongType},
		{"top-level array", []byte("[]"), artifacts.ErrWrongType},
		{"top-level number", []byte("42"), artifacts.ErrWrongType},
		{"top-level string", []byte(`"x"`), artifacts.ErrWrongType},
		{"empty object", []byte("{}"), artifacts.ErrMissingField},
		{"trailing comma", []byte(`{"project":"x",}`), artifacts.ErrMalformedJSON},
		{"single quotes", []byte(`{'project':'x'}`), artifacts.ErrMalformedJSON},
		{"comment", []byte("{ /* c */ }"), artifacts.ErrMalformedJSON},
		{"two documents", append(append([]byte(nil), valid...), valid...), artifacts.ErrMalformedJSON},
		{"trailing garbage", append(append([]byte(nil), valid...), []byte("x")...), artifacts.ErrMalformedJSON},
		{"UTF-8 BOM", append([]byte("\xef\xbb\xbf"), valid...), artifacts.ErrMalformedJSON},
		{"too large", bytes.Repeat([]byte(" "), artifacts.MaxSize+1), artifacts.ErrTooLarge},
		{"too deep", []byte(deep), artifacts.ErrTooDeep},
		{"dup root key", []byte(`{"version":1,"version":2}`), artifacts.ErrDuplicateKey},
		{"dup nested key", []byte(`{"networks":{"a":{},"a":{}}}`), artifacts.ErrDuplicateKey},
		{"dup key inside array element", []byte(`{"x":[{"k":1,"k":2}]}`), artifacts.ErrDuplicateKey},
		{"dup key in free-form metadata", []byte(`{"project":"p","version":2,"networks":{"n":{"contracts":{"c":{"metadata":{"k":1,"k":2}}}}}}`), artifacts.ErrDuplicateKey},
		{"same key in sibling objects is fine but file invalid", []byte(`{"a":{"k":1},"b":{"k":2}}`), artifacts.ErrMissingField},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			snap, err := artifacts.Parse(tc.input)
			if err == nil || snap != nil {
				t.Fatalf("Parse = (%v, %v), want error %v", snap, err, tc.kind)
			}
			if !errors.Is(err, tc.kind) {
				t.Fatalf("error = %v, want Is(%v)", err, tc.kind)
			}
			var pe *artifacts.ParseError
			if !errors.As(err, &pe) {
				t.Fatalf("error %T is not *ParseError", err)
			}
		})
	}
}

func TestSentinelHierarchy(t *testing.T) {
	if !errors.Is(artifacts.ErrTruncated, artifacts.ErrMalformedJSON) {
		t.Error("ErrTruncated must be an ErrMalformedJSON")
	}
	if !errors.Is(artifacts.ErrContractIDChecksum, artifacts.ErrInvalidContractID) {
		t.Error("ErrContractIDChecksum must be an ErrInvalidContractID")
	}
	if errors.Is(artifacts.ErrMalformedJSON, artifacts.ErrTruncated) {
		t.Error("ErrMalformedJSON must not be an ErrTruncated")
	}
	if artifacts.IsRetryable(nil) {
		t.Error("IsRetryable(nil) must be false")
	}
	if artifacts.IsRetryable(errors.New("other")) {
		t.Error("IsRetryable(foreign error) must be false")
	}
}

// ---------------------------------------------------------------------------
// Errors must not leak file contents.
// ---------------------------------------------------------------------------

func TestErrorsNeverLeakValues(t *testing.T) {
	const marker = "LEAKMARKER-9f3a"
	cases := []struct {
		name   string
		mutate func(d obj)
		raw    [2]string
	}{
		{"project type", func(d obj) { d["project"] = obj{"x": marker} }, [2]string{}},
		{"version string", func(d obj) { d["version"] = marker }, [2]string{}},
		{"contractId", func(d obj) { contractOf(d)["contractId"] = marker }, [2]string{}},
		{"contractId shape ok bad checksum", func(d obj) {
			contractOf(d)["contractId"] = corruptChecksum(t, contractIDFor(t, "payment_vault/instance-1"))
		}, [2]string{}},
		{"wasmHash", func(d obj) { contractOf(d)["wasmHash"] = marker }, [2]string{}},
		{"deployedAt", func(d obj) { contractOf(d)["deployedAt"] = marker }, [2]string{}},
		{"upgradeStrategy", func(d obj) { contractOf(d)["upgradeStrategy"] = marker }, [2]string{}},
		{"history reason", func(d obj) { historyOf(d)["reason"] = marker }, [2]string{}},
		{"history upgradeType", func(d obj) { historyOf(d)["upgradeType"] = marker }, [2]string{}},
		{"deploy arg object", func(d obj) { contractOf(d)["resolvedDeployArgs"] = obj{"k": obj{"v": marker}} }, [2]string{}},
		{"dependencies element", func(d obj) { contractOf(d)["dependencies"] = []any{marker, 1} }, [2]string{}},
		{"metadata type", func(d obj) { contractOf(d)["metadata"] = marker }, [2]string{}},
		{"unsupported version", func(d obj) { d["version"] = 7 }, [2]string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := baseDoc(t)
			tc.mutate(doc)
			_, err := artifacts.Parse(marshalFixture(t, doc))
			if err == nil {
				t.Fatal("expected an error")
			}
			msg := err.Error()
			if strings.Contains(msg, marker) {
				t.Errorf("error leaks file content: %s", msg)
			}
		})
	}

	t.Run("malformed input does not echo offending characters", func(t *testing.T) {
		_, err := artifacts.Parse([]byte(`{"project": LEAKMARKER-9f3a}`))
		if err == nil || strings.Contains(err.Error(), "LEAKMARKER") {
			t.Fatalf("err = %v", err)
		}
	})

	t.Run("the whole error text for a bad contractId is field name plus fixed text", func(t *testing.T) {
		doc := baseDoc(t)
		contractOf(doc)["contractId"] = marker
		_, err := artifacts.Parse(marshalFixture(t, doc))
		want := "artifacts: invalid contract id at networks.testnet.contracts.payment_vault.contractId: " +
			"expected 'C' followed by 55 base32 characters (A-Z, 2-7)"
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
	})
}

func TestDynamicKeysAreSanitizedInPaths(t *testing.T) {
	weird := "te\nst\x1b[31m" + strings.Repeat("x", 200)
	doc := artifactDoc(2, "testnet", obj{})
	doc["networks"] = obj{weird: obj{"contracts": "bad"}}
	_, err := artifacts.Parse(marshalFixture(t, doc))
	if err == nil {
		t.Fatal("expected an error")
	}
	var pe *artifacts.ParseError
	if !errors.As(err, &pe) {
		t.Fatal("not a ParseError")
	}
	for _, r := range pe.Path {
		if r < 0x20 || r == 0x7f || r > 0x7e {
			t.Fatalf("unsafe rune %q in path %q", r, pe.Path)
		}
	}
	if len(pe.Path) > 128 {
		t.Errorf("path not length-capped: %d bytes", len(pe.Path))
	}
	if strings.ContainsAny(err.Error(), "\n\x1b") {
		t.Error("error text contains control characters")
	}
}

// ---------------------------------------------------------------------------
// Content hash.
// ---------------------------------------------------------------------------

func TestContentHash(t *testing.T) {
	data := readFixture(t, "valid-v2-initial.json")
	snap := mustParse(t, data)
	if snap.ContentHash != sha256Hex(data) {
		t.Errorf("snapshot hash %s != sha256 %s", snap.ContentHash, sha256Hex(data))
	}
	if artifacts.ContentHash(data) != snap.ContentHash {
		t.Error("ContentHash(bytes) != Snapshot.ContentHash")
	}
	if len(snap.ContentHash) != 64 || snap.ContentHash != strings.ToLower(snap.ContentHash) {
		t.Errorf("hash not 64 lowercase hex: %s", snap.ContentHash)
	}

	// Deterministic across parses.
	if again := mustParse(t, data); again.ContentHash != snap.ContentHash {
		t.Error("hash not deterministic")
	}

	// Byte-sensitive: a whitespace-only change is a different hash even though
	// the parsed meaning is identical. The watcher wants "did the bytes
	// change"; semantic comparison is Diff's job.
	spaced := append(append([]byte(nil), data...), '\n')
	if mustParse(t, spaced).ContentHash == snap.ContentHash {
		t.Error("whitespace change must change the content hash")
	}

	// Available for rejected input too.
	bad := readFixture(t, "invalid-truncated.json")
	if _, err := artifacts.Parse(bad); err == nil {
		t.Fatal("truncated fixture must be rejected")
	}
	if artifacts.ContentHash(bad) != sha256Hex(bad) {
		t.Error("ContentHash on rejected input is wrong")
	}
	if artifacts.ContentHash(nil) != sha256Hex(nil) {
		t.Error("ContentHash(nil) is wrong")
	}
}

func TestValidators(t *testing.T) {
	if err := artifacts.ValidContractID(contractIDFor(t, "x")); err != nil {
		t.Errorf("valid id rejected: %v", err)
	}
	if err := artifacts.ValidContractID(accountIDFor(t, "x")); !errors.Is(err, artifacts.ErrInvalidContractID) {
		t.Errorf("account id: %v", err)
	}
	if err := artifacts.ValidWasmHash(wasmHashFor("x")); err != nil {
		t.Errorf("valid hash rejected: %v", err)
	}
	if err := artifacts.ValidWasmHash("ABC"); !errors.Is(err, artifacts.ErrInvalidWasmHash) {
		t.Errorf("bad hash: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Helpers.
// ---------------------------------------------------------------------------

func mustParse(t testing.TB, data []byte) *artifacts.Snapshot {
	t.Helper()
	snap, err := artifacts.Parse(data)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return snap
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
