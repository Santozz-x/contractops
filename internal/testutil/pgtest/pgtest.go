// Package pgtest gives each test its own freshly migrated PostgreSQL database.
// It needs CONTRACTOPS_TEST_DATABASE_URL (an admin-capable URL on a server that
// may host throwaway databases); without it, tests are skipped, never failed.
package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"contractops/internal/storage/postgres"
	"contractops/migrations"
)

// EnvURL is the variable that points at the test server.
const EnvURL = "CONTRACTOPS_TEST_DATABASE_URL"

// New creates a database named contractops_t_<random>, applies every
// migration, and returns a connected DB. The database is dropped on cleanup.
func New(t testing.TB) *postgres.DB {
	t.Helper()
	db, _ := NewWithURL(t)
	return db
}

// NewWithURL is New plus the URL of the new database, for tests that start a
// binary (cmd/api, cmd/worker) against it. The URL carries the test server's
// credentials: pass it through the child's environment, never log it.
func NewWithURL(t testing.TB) (*postgres.DB, string) {
	t.Helper()
	base := os.Getenv(EnvURL)
	if base == "" {
		t.Skipf("%s not set: skipping PostgreSQL test", EnvURL)
	}
	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("pgtest: %s is not a URL", EnvURL)
	}
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		t.Fatal(err)
	}
	name := "contractops_t_" + hex.EncodeToString(rnd[:])

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatalf("pgtest: cannot reach the test server: %v", sanitizeErr(err))
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("pgtest: CREATE DATABASE: %v", sanitizeErr(err))
	}
	_ = admin.Close(ctx)

	u.Path = "/" + name
	db, err := postgres.Open(ctx, u.String(), postgres.Options{MaxConns: 8})
	if err != nil {
		t.Fatalf("pgtest: open: %v", err)
	}
	ms, err := postgres.LoadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(ctx, ms); err != nil {
		db.Close()
		t.Fatalf("pgtest: migrate: %v", err)
	}
	t.Cleanup(func() {
		db.Close()
		cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer ccancel()
		c, err := pgx.Connect(cctx, base)
		if err != nil {
			return
		}
		defer c.Close(cctx)
		_, _ = c.Exec(cctx, `DROP DATABASE IF EXISTS `+pgx.Identifier{name}.Sanitize()+` WITH (FORCE)`)
	})
	return db, u.String()
}

func sanitizeErr(err error) string {
	// pgx connection errors can echo host/user; keep only the category.
	if err == nil {
		return ""
	}
	return "connection or server error"
}
