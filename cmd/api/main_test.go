package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"contractops/internal/api"
	"contractops/internal/testutil/pgtest"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func TestAPIStartsServesAndStopsGracefully(t *testing.T) {
	_, dbURL := pgtest.NewWithURL(t)
	tok, hash, err := api.NewToken()
	if err != nil {
		t.Fatal(err)
	}
	clients, _ := json.Marshal(map[string]any{"clients": []map[string]any{{
		"id": "ci", "token_sha256": hash, "key_ref": "service",
		"allow":           []map[string]any{{"contract": "payment_vault", "methods": []string{"deposit"}}},
		"rate_per_minute": 60, "burst": 10,
	}}})
	path := filepath.Join(t.TempDir(), "clients.json")
	if err := os.WriteFile(path, clients, 0o600); err != nil {
		t.Fatal(err)
	}
	addr := freeAddr(t)
	env := []string{
		"CONTRACTOPS_DATABASE_URL=" + dbURL,
		"CONTRACTOPS_API_CLIENTS_FILE=" + path,
		"CONTRACTOPS_API_LISTEN_ADDR=" + addr,
		"CONTRACTOPS_LOG_FORMAT=json",
	}
	var logs syncBuf
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	code := make(chan int, 1)
	go func() { code <- run(ctx, env, &logs) }()

	base := "http://" + addr
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(base + "/api/v1/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("API did not become healthy; logs:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Authenticated route works with the token; without it, 401.
	req, _ := http.NewRequest("GET", base+"/api/v1/contracts", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 401 {
		t.Fatalf("anonymous /contracts: err=%v status=%v", err, resp)
	}
	resp.Body.Close()
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("authenticated /contracts: err=%v status=%v", err, resp)
	}
	resp.Body.Close()

	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit code %d; logs:\n%s", c, logs.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("API did not stop after cancellation")
	}
	out := logs.String()
	if strings.Contains(out, tok) || strings.Contains(out, hash) || strings.Contains(out, dbURL) {
		t.Fatal("logs leak a token, a token hash or the database URL")
	}
	if !strings.Contains(out, "api started") || !strings.Contains(out, "api stopped") {
		t.Fatalf("missing lifecycle log lines:\n%s", out)
	}
}

func TestAPIRefusesToStartWithoutRequiredConfig(t *testing.T) {
	var logs syncBuf
	if c := run(context.Background(), []string{"CONTRACTOPS_LOG_FORMAT=json"}, &logs); c == 0 {
		t.Fatal("expected a non-zero exit code")
	}
	if !strings.Contains(logs.String(), "CONTRACTOPS_DATABASE_URL") {
		t.Fatalf("the error should name the missing variable, got:\n%s", logs.String())
	}
}
