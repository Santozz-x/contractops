package main

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"strings"
	"testing"

	"contractops/internal/testutil/pgtest"
)

func TestUsageAndDownGuard(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), nil, nil, &out, &errb); code != 2 {
		t.Fatalf("no args code = %d", code)
	}
	env := []string{"CONTRACTOPS_DATABASE_URL=postgres://u:secretpw@127.0.0.1:1/x?sslmode=disable"}
	errb.Reset()
	if code := run(context.Background(), []string{"down"}, env, &out, &errb); code != 2 {
		t.Fatalf("down without confirmation code = %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(errb.String(), "--confirm-destroy-data") {
		t.Fatalf("stderr does not explain the guard: %s", errb.String())
	}
}

func TestUnreachableDatabaseNeverPrintsURL(t *testing.T) {
	var out, errb bytes.Buffer
	env := []string{"CONTRACTOPS_DATABASE_URL=postgres://u:secretpw@127.0.0.1:1/x?sslmode=disable"}
	if code := run(context.Background(), []string{"up"}, env, &out, &errb); code != 1 {
		t.Fatalf("code = %d", code)
	}
	for _, s := range []string{out.String(), errb.String()} {
		if strings.Contains(s, "secretpw") || strings.Contains(s, "127.0.0.1") {
			t.Fatalf("output leaks the database URL: %q", s)
		}
	}
}

func TestUpStatusDownAgainstRealDatabase(t *testing.T) {
	db := pgtest.New(t) // gives us a migrated database; use a second empty one via the same server
	_ = db
	base := os.Getenv(pgtest.EnvURL)
	u, _ := url.Parse(base)
	u.Path = "/postgres"
	// Build a brand-new database name through pgtest's own server by reusing the migrated DB's
	// URL is not possible, so exercise the command on the already migrated one.
	dbName := ""
	if err := db.Pool().QueryRow(context.Background(), `SELECT current_database()`).Scan(&dbName); err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + dbName
	env := []string{"CONTRACTOPS_DATABASE_URL=" + u.String()}

	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"up"}, env, &out, &errb); code != 0 || !strings.Contains(out.String(), "up to date") {
		t.Fatalf("up: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"status"}, env, &out, &errb); code != 0 || !strings.Contains(out.String(), "applied  0001_init") {
		t.Fatalf("status: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"down", "--steps", "1", "--confirm-destroy-data"}, env, &out, &errb); code != 0 || !strings.Contains(out.String(), "reverted 0001") {
		t.Fatalf("down: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"up"}, env, &out, &errb); code != 0 || !strings.Contains(out.String(), "applied 0001") {
		t.Fatalf("re-up: code=%d out=%q err=%q", code, out.String(), errb.String())
	}
}
