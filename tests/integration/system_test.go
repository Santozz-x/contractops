// Package integration runs the real binaries (cmd/api and cmd/worker, built by the
// test) against a real PostgreSQL database and a fake Soroban RPC. It exercises
// what the unit tests cannot: process wiring, configuration, the watcher
// activating a new deployment while the worker keeps running, and shutdown.
package integration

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

	"github.com/stellar/go-stellar-sdk/keypair"

	"contractops/internal/api"
	"contractops/internal/testutil/fakerpc"
	"contractops/internal/testutil/pgtest"
)

const (
	contractID = "CD5IKLG6COQEJIZOXQFI52YBQHBEE3FPGIK6LF7JMU4P5O2XLUH3NT75"
	wasmV1     = "db993090ed704a01cc46ffbb18b34b8fcc66e8ecd1ad1c51c3c54a860cc9a522"
	wasmV2     = "89180a6f1600ff55fc418c42c3360e207d01ece6d2cf1c31d92008199d072525"
	depositor  = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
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
	if p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("%s did not exit cleanly after SIGTERM: %v\n%s", filepath.Base(p.cmd.Path), err, p.logs.String())
		}
	case <-time.After(30 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Errorf("%s ignored SIGTERM", filepath.Base(p.cmd.Path))
	}
}

func build(t *testing.T) (apiBin, workerBin string) {
	t.Helper()
	dir := t.TempDir()
	apiBin, workerBin = filepath.Join(dir, "api"), filepath.Join(dir, "worker")
	for _, b := range [][2]string{{"./cmd/api", apiBin}, {"./cmd/worker", workerBin}} {
		c := exec.Command("go", "build", "-o", b[1], b[0])
		c.Dir = "../.."
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v\n%s", b[0], err, out)
		}
	}
	return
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

type system struct {
	t       *testing.T
	base    string
	token   string
	rpc     *fakerpc.Server
	artPath string
	worker  *proc
	api     *proc
	seed    string
}

func artifact(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "fixtures", "artifacts", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newSystem(t *testing.T) *system {
	t.Helper()
	if testing.Short() {
		t.Skip("system test builds binaries")
	}
	apiBin, workerBin := build(t)
	_, dbURL := pgtest.NewWithURL(t)
	rpc := fakerpc.New(t)
	kp := keypair.MustRandom()
	rpc.SetAccount(kp.Address(), 500)
	rpc.SetInstance(contractID, wasmV1)

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "signer_key")
	if err := os.WriteFile(keyPath, []byte(kp.Seed()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	artPath := filepath.Join(dir, "caatinga.artifacts.json")
	if err := os.WriteFile(artPath, artifact(t, "valid-v1.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok, hash, err := api.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	clients, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
		"id": "agent", "token_sha256": hash, "key_ref": "service", "admin": true,
		"allow":           []map[string]any{{"contract": "payment_vault", "methods": []string{"deposit", "withdraw"}}},
		"rate_per_minute": 6000, "burst": 1000,
	}}})
	clientsPath := filepath.Join(dir, "clients.json")
	if err := os.WriteFile(clientsPath, clients, 0o600); err != nil {
		t.Fatal(err)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()

	common := []string{
		"CONTRACTOPS_DATABASE_URL=" + dbURL,
		"CONTRACTOPS_RPC_URL=" + rpc.URL,
		"CONTRACTOPS_LOG_FORMAT=json",
		"CONTRACTOPS_SHUTDOWN_TIMEOUT=10s",
	}
	s := &system{t: t, base: "http://" + addr, token: tok, rpc: rpc, artPath: artPath, seed: kp.Seed()}
	s.worker = start(t, workerBin, append(append([]string{}, common...),
		"CONTRACTOPS_ARTIFACTS_PATH="+artPath, "CONTRACTOPS_WATCH_POLL_INTERVAL=500ms", "CONTRACTOPS_WATCH_DEBOUNCE=100ms",
		"CONTRACTOPS_SIGNER_KEY_FILE="+keyPath, "CONTRACTOPS_WORKER_ID=sys-worker"))
	s.api = start(t, apiBin, append(append([]string{}, common...),
		"CONTRACTOPS_API_LISTEN_ADDR="+addr, "CONTRACTOPS_API_CLIENTS_FILE="+clientsPath))
	t.Cleanup(func() {
		out := s.worker.logs.String() + s.api.logs.String()
		for _, secret := range []string{s.seed, dbURL, s.token, hash} {
			if strings.Contains(out, secret) {
				t.Errorf("a secret leaked into process logs")
			}
		}
	})

	fakerpc.WaitFor(t, "API healthy", 30*time.Second, func() bool {
		resp, err := http.Get(s.base + "/api/v1/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
	fakerpc.WaitFor(t, "registry has payment_vault", 30*time.Second, func() bool {
		return strings.Contains(s.get("/api/v1/system/deployments"), wasmV1)
	})
	return s
}

func (s *system) req(method, path, body string, hdr ...string) (int, map[string]string, string) {
	s.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, _ := http.NewRequest(method, s.base+path, rd)
	r.Header.Set("Authorization", "Bearer "+s.token)
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests && !strings.Contains(path, "/operations") {
		// Our own polling can drain the client's bucket; reads wait and retry. Creates are not retried: a 429 there is a failure.
		time.Sleep(200 * time.Millisecond)
		return s.req(method, path, body, hdr...)
	}
	b, _ := io.ReadAll(resp.Body)
	h := map[string]string{}
	for k := range resp.Header {
		h[k] = resp.Header.Get(k)
	}
	return resp.StatusCode, h, string(b)
}

func (s *system) get(path string) string { _, _, b := s.req("GET", path, ""); return b }

func (s *system) deposit(key string, amount int) (int, map[string]string, map[string]any) {
	body := fmt.Sprintf(`{"contract":"payment_vault","method":"deposit","args":[{"type":"address","value":"%s"},{"type":"i128","value":"%d"}]}`, depositor, amount)
	code, h, b := s.req("POST", "/api/v1/operations", body, "Idempotency-Key", key)
	var m map[string]any
	_ = json.Unmarshal([]byte(b), &m)
	return code, h, m
}

func (s *system) operation(id string) map[string]any {
	var m map[string]any
	_ = json.Unmarshal([]byte(s.get("/api/v1/operations/"+id)), &m)
	return m
}

func (s *system) waitState(id, want string, d time.Duration) map[string]any {
	s.t.Helper()
	var last map[string]any
	fakerpc.WaitFor(s.t, "operation "+id+" to reach "+want, d, func() bool {
		last = s.operation(id)
		if st, _ := last["state"].(string); st == "FAILED" && want != "FAILED" {
			s.t.Fatalf("operation failed: %v\nworker logs:\n%s", last["error"], s.worker.logs.String())
		}
		return last["state"] == want
	})
	return last
}

// confirmWhenSent plays the ledger: whatever hash the worker sends is confirmed.
func (s *system) confirmWhenSent(n int) {
	s.t.Helper()
	fakerpc.WaitFor(s.t, fmt.Sprintf("%d transaction(s) sent", n), 30*time.Second, func() bool { return len(s.rpc.SentHashes()) >= n })
	for _, h := range s.rpc.SentHashes() {
		s.rpc.Confirm(h, true)
	}
}

func TestHappyPathIdempotencyAndHotSwapWithoutRestart(t *testing.T) {
	s := newSystem(t)
	workerPID, apiPID := s.worker.cmd.Process.Pid, s.api.cmd.Process.Pid

	// 1. A deposit travels API -> worker -> RPC -> CONFIRMED against V1.
	code, _, op := s.deposit("sys-key-0001", 1000000)
	if code != 202 {
		t.Fatalf("create: %d %v", code, op)
	}
	id := op["id"].(string)
	s.confirmWhenSent(1)
	done := s.waitState(id, "CONFIRMED", 30*time.Second)
	pin := done["pinned"].(map[string]any)
	if pin["wasm_hash"] != wasmV1 || pin["contract_id"] != contractID {
		t.Fatalf("operation not pinned to V1: %v", pin)
	}

	// 2. The same key and body again: same operation, flagged replay, nothing new sent.
	code, h, again := s.deposit("sys-key-0001", 1000000)
	if code != 200 || h["Idempotent-Replayed"] != "true" || again["id"] != id {
		t.Fatalf("replay: %d %v %v", code, h, again)
	}
	if n := len(s.rpc.SentHashes()); n != 1 {
		t.Fatalf("a replay must not send again; %d transactions sent", n)
	}
	// ... and the same key with another body is refused.
	if code, _, _ = s.deposit("sys-key-0001", 5); code != 422 {
		t.Fatalf("key reuse with another body: %d", code)
	}

	// 3. Caatinga upgrades the contract in place while the processes keep running.
	s.rpc.SetInstance(contractID, wasmV2)
	if err := os.WriteFile(s.artPath, artifact(t, "valid-v2-inplace-history.json"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakerpc.WaitFor(t, "registry serves V2", 30*time.Second, func() bool {
		return strings.Contains(s.get("/api/v1/system/deployments"), wasmV2)
	})
	code, _, op2 := s.deposit("sys-key-0002", 7)
	if code != 202 {
		t.Fatalf("create after swap: %d %v", code, op2)
	}
	s.confirmWhenSent(2)
	done2 := s.waitState(op2["id"].(string), "CONFIRMED", 30*time.Second)
	if pin := done2["pinned"].(map[string]any); pin["wasm_hash"] != wasmV2 || pin["contract_id"] != contractID {
		t.Fatalf("second operation should use V2 at the SAME contract id: %v", pin)
	}
	// The earlier operation keeps its original pin.
	if pin := s.operation(id)["pinned"].(map[string]any); pin["wasm_hash"] != wasmV1 {
		t.Fatalf("history rewritten: %v", pin)
	}
	if s.worker.cmd.Process.Pid != workerPID || s.api.cmd.Process.Pid != apiPID || s.worker.cmd.ProcessState != nil || s.api.cmd.ProcessState != nil {
		t.Fatal("a process restarted during the swap")
	}

	// 4. Versions endpoint shows the continuity.
	if v := s.get("/api/v1/contracts/payment_vault/versions"); !strings.Contains(v, wasmV1) || !strings.Contains(v, wasmV2) {
		t.Fatalf("versions lacks one of the two wasm hashes: %s", v)
	}

	s.api.stop(t)
	s.worker.stop(t)
}

func TestAmbiguousSendIsSettledWithoutASecondTransaction(t *testing.T) {
	s := newSystem(t)
	// The node processes the send but the connection dies: the worker cannot know.
	s.rpc.Inject("sendTransaction", fakerpc.FaultProcessThenDrop)
	code, _, op := s.deposit("sys-amb-0001", 42)
	if code != 202 {
		t.Fatalf("create: %d %v", code, op)
	}
	id := op["id"].(string)
	s.confirmWhenSent(1)
	s.waitState(id, "CONFIRMED", 45*time.Second)
	if n := len(s.rpc.SentHashes()); n != 1 {
		t.Fatalf("an ambiguous send must never be re-sent as a new transaction: %d sent", n)
	}
	s.api.stop(t)
	s.worker.stop(t)
}

func TestRPCOutageDoesNotLoseTheOperation(t *testing.T) {
	s := newSystem(t)
	// The node is down for the first calls of the simulation.
	s.rpc.Inject("simulateTransaction", fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultHTTP500, fakerpc.FaultDrop)
	code, _, op := s.deposit("sys-out-0001", 9)
	if code != 202 {
		t.Fatalf("the API must accept work while the chain is unhealthy: %d %v", code, op)
	}
	id := op["id"].(string)
	s.confirmWhenSent(1)
	s.waitState(id, "CONFIRMED", 60*time.Second)
	s.api.stop(t)
	s.worker.stop(t)
}
