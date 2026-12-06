package api_test

import (
	"os/exec"
	"strings"
	"testing"
)

// The API process must not contain any code able to sign or send a transaction:
// even a bug or a compromised dependency path in the API cannot reach a key.
func TestAPIBinaryHasNoSigningCode(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool not available")
	}
	out, err := exec.Command("go", "list", "-deps", "contractops/cmd/api").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	forbidden := []string{
		"contractops/internal/execution/signer",
		"contractops/internal/execution/builder",
		"contractops/internal/execution/simulator",
		"contractops/internal/execution/submitter",
		"contractops/internal/execution/executor",
		"contractops/internal/execution/reconciler",
		"contractops/internal/resilience/rpcguard",
		"github.com/stellar/go-stellar-sdk/keypair",
		"github.com/stellar/go-stellar-sdk/txnbuild",
		"github.com/stellar/go-stellar-sdk/clients/rpcclient",
	}
	deps := "\n" + string(out)
	for _, f := range forbidden {
		if strings.Contains(deps, "\n"+f+"\n") {
			t.Errorf("cmd/api links %s", f)
		}
	}
	// The key-loading code lives in config (the worker's), but the API config path must not read keys:
	// cmd/api never calls SignerSource.Load; this guards the import of the secret type only.
}

// Agents and API packages must not import the execution internals directly either.
func TestAPIPackageImportsNoExecutionInternals(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go tool not available")
	}
	out, err := exec.Command("go", "list", "-f", `{{join .Imports "\n"}}`, "contractops/internal/api").CombinedOutput()
	if err != nil {
		t.Fatalf("go list: %v\n%s", err, out)
	}
	for _, line := range strings.Split(string(out), "\n") {
		for _, bad := range []string{"execution/signer", "execution/builder", "execution/simulator", "execution/submitter", "execution/executor"} {
			if strings.HasSuffix(line, bad) {
				t.Errorf("internal/api imports %s", line)
			}
		}
	}
}
