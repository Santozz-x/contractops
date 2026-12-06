// Package e2e is the real-network test: it deploys payment_vault V1 to Stellar
// testnet with the Caatinga CLI, runs the real API and worker against the public
// testnet RPC, executes an operation, upgrades the contract in place to V2 with
// the backend still running, and executes a second operation. Chain state is
// read back independently with the Caatinga CLI.
//
// It spends testnet funds and takes minutes, so it only runs when
// CONTRACTOPS_E2E_TESTNET=1. Requirements: stellar and ctg on PATH, a funded
// testnet identity "cops-admin" (deployer/admin) and "cops-service" (the
// backend signer), the signer's seed in secrets/signer_key (git-ignored, 0600),
// and CONTRACTOPS_TEST_DATABASE_URL. Testnet only: the passphrase is fixed.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"contractops/internal/api"
	"contractops/internal/testutil/pgtest"
)

const (
	wasmV1        = "3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469" // evidence/01: reproducible V1 build
	servicePublic = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"         // cops-service (public)
	rpcURL        = "https://soroban-testnet.stellar.org"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type proc struct {
	cmd  *exec.Cmd
	logs *lockedBuf
	done chan error
}

func (p *proc) stop(t *testing.T) {
	t.Helper()
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("%s exited with %v after SIGTERM", filepath.Base(p.cmd.Path), err)
		}
	case <-time.After(40 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Errorf("%s ignored SIGTERM", filepath.Base(p.cmd.Path))
	}
}

func start(t *testing.T, bin string, env []string) *proc {
	t.Helper()
	p := &proc{cmd: exec.Command(bin), logs: &lockedBuf{}, done: make(chan error, 1)}
	p.cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	p.cmd.Stderr, p.cmd.Stdout = p.logs, p.logs
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.done <- p.cmd.Wait() }()
	t.Cleanup(func() {
		if p.cmd.ProcessState == nil {
			_ = p.cmd.Process.Kill()
		}
	})
	return p
}

func run(t *testing.T, dir string, extraEnv []string, name string, args ...string) string {
	t.Helper()
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Env = append(os.Environ(), extraEnv...)
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	t.Logf("$ %s %s", name, strings.Join(args, " "))
	if err := c.Run(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out.String())
	}
	return out.String()
}

type harness struct {
	t     *testing.T
	base  string
	token string
}

func (h *harness) req(method, path, body string, hdr ...string) (int, string) {
	h.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, _ := http.NewRequest(method, h.base+path, rd)
	r.Header.Set("Authorization", "Bearer "+h.token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// try is req without failing the test: used while the processes are still starting.
func (h *harness) try(method, path string) (string, bool) {
	r, _ := http.NewRequest(method, h.base+path, nil)
	r.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b), resp.StatusCode == 200
}

// waitFor polls gently: the API rate-limits the client, and a real chain is slow anyway.
func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(500 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (h *harness) deposit(key string, amount int) map[string]any {
	h.t.Helper()
	body := fmt.Sprintf(`{"contract":"payment_vault","method":"deposit","args":[{"type":"address","value":"%s"},{"type":"i128","value":"%d"}]}`, servicePublic, amount)
	code, b := h.req("POST", "/api/v1/operations", body, "Idempotency-Key", key)
	if code != 202 {
		h.t.Fatalf("create operation: %d %s", code, b)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(b), &m)
	return m
}

func (h *harness) wait(id string, d time.Duration) map[string]any {
	h.t.Helper()
	var last map[string]any
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		_, b := h.req("GET", "/api/v1/operations/"+id, "")
		last = nil
		_ = json.Unmarshal([]byte(b), &last)
		switch last["state"] {
		case "CONFIRMED":
			return last
		case "FAILED", "EXPIRED":
			h.t.Fatalf("operation ended %v: %v", last["state"], last["error"])
		}
		time.Sleep(2 * time.Second)
	}
	h.t.Fatalf("operation %s did not confirm in %s; last view: %v", id, d, last)
	return nil
}

func TestTestnetDeployOperateUpgradeOperate(t *testing.T) {
	if os.Getenv("CONTRACTOPS_E2E_TESTNET") != "1" {
		t.Skip("set CONTRACTOPS_E2E_TESTNET=1 to run against the public testnet")
	}
	root, _ := filepath.Abs("../..")
	keyPath := filepath.Join(root, "secrets", "signer_key")
	if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("secrets/signer_key must exist with mode 0600")
	}
	path := filepath.Join(root, "tools", "bin") + ":" + filepath.Join(root, "tools", "caatinga", "node_modules", ".bin") + ":" + os.Getenv("PATH")
	t.Setenv("PATH", path)
	// Recent Stellar CLI versions no longer read ./.stellar; present the project's git-ignored
	// keystore as the CLI's config dir without touching the user's global configuration.
	xdg := t.TempDir()
	if err := os.Symlink(filepath.Join(root, ".stellar"), filepath.Join(xdg, "stellar")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdg)
	evidenceDir := os.Getenv("CONTRACTOPS_E2E_EVIDENCE_DIR")

	// ---- 1. A fresh V1 instance, deployed and initialised by the Caatinga CLI. ----
	// ctg deploy ships whatever WASM is already on disk, so build V1 explicitly first.
	run(t, root, []string{"CONTRACTOPS_VAULT_VERSION=v1"}, "ctg", "build", "payment_vault")
	run(t, root, []string{"CONTRACTOPS_VAULT_VERSION=v1"}, "ctg", "deploy", "payment_vault", "-n", "testnet", "-s", "cops-admin", "--force", "--upgrade", "--no-generate", "--no-wire")
	run(t, root, nil, "ctg", "invoke", "payment_vault.initialize", "-n", "testnet", "-s", "cops-admin", "--", "--admin", "cops-admin")
	art := readArtifact(t, filepath.Join(root, "caatinga.artifacts.json"))
	t.Logf("V1 instance %s wasm %s", art.ContractID, art.WasmHash)
	if art.WasmHash != wasmV1 {
		t.Fatalf("the deployed WASM is not the V1 build (%s)", art.WasmHash)
	}
	if v := lastValue(run(t, root, nil, "ctg", "read", "payment_vault.version", "-n", "testnet")); v != "1" {
		t.Fatalf("version() should be 1, got %q", v)
	}

	// ---- 2. The real backend. ----
	apiBin, workerBin := buildBinaries(t, root)
	_, dbURL := pgtest.NewWithURL(t)
	tok, hash, err := api.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	clients, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
		"id": "e2e", "token_sha256": hash, "key_ref": "service", "admin": true,
		"allow":           []map[string]any{{"contract": "payment_vault", "methods": []string{"deposit", "withdraw"}}},
		"rate_per_minute": 6000, "burst": 1000,
	}}})
	dir := t.TempDir()
	clientsPath := filepath.Join(dir, "clients.json")
	if err := os.WriteFile(clientsPath, clients, 0o600); err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	common := []string{"CONTRACTOPS_DATABASE_URL=" + dbURL, "CONTRACTOPS_RPC_URL=" + rpcURL, "CONTRACTOPS_LOG_FORMAT=json", "CONTRACTOPS_SHUTDOWN_TIMEOUT=20s"}
	worker := start(t, workerBin, append(append([]string{}, common...), "CONTRACTOPS_ARTIFACTS_PATH="+filepath.Join(root, "caatinga.artifacts.json"),
		"CONTRACTOPS_WATCH_POLL_INTERVAL=1s", "CONTRACTOPS_SIGNER_KEY_FILE="+keyPath, "CONTRACTOPS_WORKER_ID=e2e-worker"))
	apiProc := start(t, apiBin, append(append([]string{}, common...), "CONTRACTOPS_API_LISTEN_ADDR="+addr, "CONTRACTOPS_API_CLIENTS_FILE="+clientsPath))
	h := &harness{t: t, base: "http://" + addr, token: tok}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("worker logs (tail):\n%s\napi logs (tail):\n%s", tail(worker.logs.String(), 40), tail(apiProc.logs.String(), 25))
		}
	})
	waitFor(t, "registry serves the V1 instance", 90*time.Second, func() bool {
		b, _ := h.try("GET", "/api/v1/system/deployments")
		return strings.Contains(b, art.ContractID) && strings.Contains(b, art.WasmHash)
	})

	// ---- 3. Operation against V1. ----
	op1 := h.deposit("e2e-deposit-v1", 1_000_000)
	done1 := h.wait(op1["id"].(string), 3*time.Minute)
	bal1 := run(t, root, nil, "ctg", "read", "payment_vault.get_balance", "-n", "testnet", "--no-resolve-aliases", "--", "--account", servicePublic)
	t.Logf("balance after V1 deposit: %s", lastValue(bal1))
	if v := lastValue(bal1); v != "1000000" {
		t.Fatalf("on-chain balance should be 1000000, got %q", v)
	}

	// ---- 4. Upgrade in place while the backend keeps running. ----
	workerPID := worker.cmd.Process.Pid
	run(t, root, []string{"CONTRACTOPS_VAULT_VERSION=v2"}, "ctg", "upgrade", "payment_vault", "-n", "testnet", "-s", "cops-admin")
	art2 := readArtifact(t, filepath.Join(root, "caatinga.artifacts.json"))
	if art2.ContractID != art.ContractID || art2.WasmHash == art.WasmHash {
		t.Fatalf("an in-place upgrade must keep the contract id and change the wasm hash: %+v -> %+v", art, art2)
	}
	waitFor(t, "registry serves V2 without a restart", 90*time.Second, func() bool {
		b, _ := h.try("GET", "/api/v1/system/deployments")
		return strings.Contains(b, art2.WasmHash)
	})
	if worker.cmd.Process.Pid != workerPID || worker.cmd.ProcessState != nil {
		t.Fatal("the worker restarted")
	}

	// ---- 5. Operation against V2, same contract id; state must have survived. ----
	op2 := h.deposit("e2e-deposit-v2", 500_000)
	done2 := h.wait(op2["id"].(string), 3*time.Minute)
	pin2 := done2["pinned"].(map[string]any)
	if pin2["wasm_hash"] != art2.WasmHash || pin2["contract_id"] != art.ContractID {
		t.Fatalf("second operation not pinned to V2 at the same id: %v", pin2)
	}
	bal2 := run(t, root, nil, "ctg", "read", "payment_vault.get_balance", "-n", "testnet", "--no-resolve-aliases", "--", "--account", servicePublic)
	t.Logf("balance after V2 deposit: %s", lastValue(bal2))
	if v := lastValue(bal2); v != "1500000" {
		t.Fatalf("on-chain balance should be 1500000 (state preserved across the upgrade), got %q", v)
	}
	if v := lastValue(run(t, root, nil, "ctg", "read", "payment_vault.version", "-n", "testnet")); v != "2" {
		t.Fatalf("version() should be 2 after the upgrade, got %q", v)
	}

	// ---- 6. Evidence. ----
	_, ev1 := h.req("GET", "/api/v1/operations/"+op1["id"].(string)+"/events", "")
	_, ev2 := h.req("GET", "/api/v1/operations/"+op2["id"].(string)+"/events", "")
	_, versions := h.req("GET", "/api/v1/contracts/payment_vault/versions", "")
	if evidenceDir != "" {
		doc := map[string]any{
			"network": "testnet", "contract_id": art.ContractID, "v1_wasm_hash": art.WasmHash, "v2_wasm_hash": art2.WasmHash,
			"operation_v1": done1, "operation_v2": done2,
			"events_v1": json.RawMessage(ev1), "events_v2": json.RawMessage(ev2), "versions": json.RawMessage(versions),
			"balance_after_v1": lastValue(bal1), "balance_after_v2": lastValue(bal2),
			"worker_pid_unchanged": true,
		}
		b, _ := json.MarshalIndent(doc, "", "  ")
		if err := os.WriteFile(filepath.Join(evidenceDir, "e2e-testnet-run.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Secrets must not appear in what the processes printed.
	seed, _ := os.ReadFile(keyPath)
	out := worker.logs.String() + apiProc.logs.String()
	for _, secret := range []string{strings.TrimSpace(string(seed)), dbURL, tok, hash} {
		if secret != "" && strings.Contains(out, secret) {
			t.Error("a secret leaked into process logs")
		}
	}
	apiProc.stop(t)
	worker.stop(t)
}

type artifactEntry struct {
	ContractID string `json:"contractId"`
	WasmHash   string `json:"wasmHash"`
}

func readArtifact(t *testing.T, path string) artifactEntry {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Networks map[string]struct {
			Contracts map[string]artifactEntry `json:"contracts"`
		} `json:"networks"`
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	e, ok := f.Networks["testnet"].Contracts["payment_vault"]
	if !ok {
		t.Fatal("artifacts file has no testnet payment_vault")
	}
	return e
}

func buildBinaries(t *testing.T, root string) (apiBin, workerBin string) {
	t.Helper()
	d := t.TempDir()
	apiBin, workerBin = filepath.Join(d, "api"), filepath.Join(d, "worker")
	for _, b := range [][2]string{{"./cmd/api", apiBin}, {"./cmd/worker", workerBin}} {
		run(t, root, nil, "go", "build", "-o", b[1], b[0])
	}
	return
}

func tail(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// lastValue returns the value a `ctg read` printed: its last non-empty line, without the
// "ℹ " marker and the JSON quotes. The CLI banner contains version numbers, so substring
// checks on the whole output would pass for the wrong reason.
func lastValue(out string) string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(lines[i]), "ℹ"))
		if l != "" {
			return strings.Trim(l, `"`)
		}
	}
	return ""
}
