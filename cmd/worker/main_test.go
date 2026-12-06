package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"

	"contractops/internal/testutil/fakerpc"
	"contractops/internal/testutil/pgtest"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestWorkerStartsLoadsTheKeyWithoutLeakingItAndStops(t *testing.T) {
	_, dbURL := pgtest.NewWithURL(t)
	rpc := fakerpc.New(t)
	kp := keypair.MustRandom()
	t.Setenv("TEST_WORKER_SEED", kp.Seed())
	rpc.SetAccount(kp.Address(), 100)

	art, err := os.ReadFile("../../caatinga.artifacts.json")
	if err != nil {
		t.Skip("repository artifacts file not present")
	}
	artPath := filepath.Join(t.TempDir(), "caatinga.artifacts.json")
	if err := os.WriteFile(artPath, art, 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"CONTRACTOPS_DATABASE_URL=" + dbURL,
		"CONTRACTOPS_RPC_URL=" + rpc.URL,
		"CONTRACTOPS_ARTIFACTS_PATH=" + artPath,
		"CONTRACTOPS_SIGNER_KEY_ENV=TEST_WORKER_SEED",
		"CONTRACTOPS_WORKER_ID=test-worker",
		"CONTRACTOPS_LOG_FORMAT=json",
		"CONTRACTOPS_SHUTDOWN_TIMEOUT=5s",
	}
	var logs syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code := make(chan int, 1)
	go func() { code <- run(ctx, env, &logs) }()

	fakerpc.WaitFor(t, "worker start", 30*time.Second, func() bool { return strings.Contains(logs.String(), "worker started") })
	time.Sleep(300 * time.Millisecond) // let every loop run at least once
	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit code %d; logs:\n%s", c, logs.String())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("worker did not stop; logs:\n%s", logs.String())
	}
	out := logs.String()
	for _, secret := range []string{kp.Seed(), dbURL} {
		if strings.Contains(out, secret) {
			t.Fatal("logs leak a secret (seed or database URL)")
		}
	}
	if !strings.Contains(out, kp.Address()) {
		t.Fatalf("the public signer account should be logged; logs:\n%s", out)
	}
	if !strings.Contains(out, "worker stopped") {
		t.Fatalf("missing shutdown line; logs:\n%s", out)
	}
}

func TestWorkerRefusesToStartWithoutAKey(t *testing.T) {
	var logs syncBuf
	c := run(context.Background(), []string{"CONTRACTOPS_DATABASE_URL=postgres://u:p@127.0.0.1:1/x"}, &logs)
	if c == 0 {
		t.Fatal("expected a non-zero exit code")
	}
	if !strings.Contains(logs.String(), "CONTRACTOPS_SIGNER_KEY") {
		t.Fatalf("the error should point at the signer variables, got:\n%s", logs.String())
	}
}
