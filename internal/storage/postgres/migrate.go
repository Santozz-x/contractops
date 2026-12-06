package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// Migration is one numbered schema change.
type Migration struct {
	Version int
	Name    string
	Up      string
	Down    string
}

// Checksum is the SHA-256 of the up script.
func (m Migration) Checksum() string {
	sum := sha256.Sum256([]byte(m.Up))
	return hex.EncodeToString(sum[:])
}

// Migration errors.
var (
	ErrChecksumMismatch = errors.New("migrate: an applied migration was modified")
	ErrUnknownApplied   = errors.New("migrate: database has a migration this build does not know")
	ErrNoDownScript     = errors.New("migrate: migration has no down script")
)

var migrationFile = regexp.MustCompile(`^(\d{4})_([a-z0-9_]+)\.(up|down)\.sql$`)

// LoadMigrations reads NNNN_name.up.sql / .down.sql files from fsys (flat).
func LoadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	byVersion := map[int]*Migration{}
	for _, e := range entries {
		m := migrationFile.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		v, _ := strconv.Atoi(m[1])
		body, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, err
		}
		mig := byVersion[v]
		if mig == nil {
			mig = &Migration{Version: v, Name: m[2]}
			byVersion[v] = mig
		}
		if mig.Name != m[2] {
			return nil, fmt.Errorf("migrate: version %04d has two names (%s, %s)", v, mig.Name, m[2])
		}
		if m[3] == "up" {
			mig.Up = string(body)
		} else {
			mig.Down = string(body)
		}
	}
	out := make([]Migration, 0, len(byVersion))
	for _, m := range byVersion {
		if m.Up == "" {
			return nil, fmt.Errorf("migrate: version %04d has no up script", m.Version)
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	for i, m := range out {
		if m.Version != i+1 {
			return nil, fmt.Errorf("migrate: versions must be contiguous from 1, found %04d at position %d", m.Version, i+1)
		}
	}
	return out, nil
}

// Applied is a row of schema_migrations.
type Applied struct {
	Version  int
	Name     string
	Checksum string
}

const migrateLockName = "contractops_migrate"

const ensureMigrationsTable = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version    integer     PRIMARY KEY,
    name       text        NOT NULL,
    checksum   text        NOT NULL,
    applied_at timestamptz NOT NULL DEFAULT now()
)`

// Migrate applies every pending migration in order, each in its own
// transaction, under a cluster-wide advisory lock. It returns the versions it applied.
func (d *DB) Migrate(ctx context.Context, ms []Migration) ([]int, error) {
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, migrateLockName); err != nil {
		return nil, err
	}
	defer func() {
		// If this fails the session closes with the connection, which also drops the lock.
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, migrateLockName); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	if _, err := conn.Exec(ctx, ensureMigrationsTable); err != nil {
		return nil, err
	}
	applied, err := loadApplied(ctx, conn)
	if err != nil {
		return nil, err
	}
	known := map[int]Migration{}
	for _, m := range ms {
		known[m.Version] = m
	}
	for _, a := range applied {
		m, ok := known[a.Version]
		if !ok {
			return nil, fmt.Errorf("%w: version %04d", ErrUnknownApplied, a.Version)
		}
		if m.Checksum() != a.Checksum {
			return nil, fmt.Errorf("%w: version %04d (%s)", ErrChecksumMismatch, a.Version, a.Name)
		}
	}
	done := map[int]bool{}
	for _, a := range applied {
		done[a.Version] = true
	}
	var ran []int
	for _, m := range ms {
		if done[m.Version] {
			continue
		}
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return ran, err
		}
		if _, err := tx.Exec(ctx, m.Up); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return ran, fmt.Errorf("migrate: %04d_%s failed: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (version, name, checksum) VALUES ($1, $2, $3)`,
			m.Version, m.Name, m.Checksum()); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return ran, err
		}
		if err := tx.Commit(ctx); err != nil {
			return ran, err
		}
		ran = append(ran, m.Version)
	}
	return ran, nil
}

// Rollback undoes the newest `steps` applied migrations by running their down
// scripts. It is destructive: the caller (cmd/migrate) must demand explicit confirmation.
func (d *DB) Rollback(ctx context.Context, ms []Migration, steps int) ([]int, error) {
	if steps <= 0 {
		return nil, errors.New("migrate: steps must be positive")
	}
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, migrateLockName); err != nil {
		return nil, err
	}
	defer func() {
		if _, err := conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, migrateLockName); err != nil {
			_ = conn.Conn().Close(context.WithoutCancel(ctx))
		}
	}()
	if _, err := conn.Exec(ctx, ensureMigrationsTable); err != nil {
		return nil, err
	}
	applied, err := loadApplied(ctx, conn)
	if err != nil {
		return nil, err
	}
	known := map[int]Migration{}
	for _, m := range ms {
		known[m.Version] = m
	}
	var undone []int
	for i := len(applied) - 1; i >= 0 && len(undone) < steps; i-- {
		m, ok := known[applied[i].Version]
		if !ok {
			return undone, fmt.Errorf("%w: version %04d", ErrUnknownApplied, applied[i].Version)
		}
		if m.Down == "" {
			return undone, fmt.Errorf("%w: %04d_%s", ErrNoDownScript, m.Version, m.Name)
		}
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return undone, err
		}
		if _, err := tx.Exec(ctx, m.Down); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return undone, fmt.Errorf("migrate: down %04d_%s failed: %w", m.Version, m.Name, err)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM schema_migrations WHERE version = $1`, m.Version); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return undone, err
		}
		if err := tx.Commit(ctx); err != nil {
			return undone, err
		}
		undone = append(undone, m.Version)
	}
	return undone, nil
}

// MigrationStatus returns the applied migrations, oldest first. It creates
// schema_migrations if missing (so a fresh database reports an empty list).
func (d *DB) MigrationStatus(ctx context.Context) ([]Applied, error) {
	if _, err := d.pool.Exec(ctx, ensureMigrationsTable); err != nil {
		return nil, err
	}
	return loadApplied(ctx, d.pool)
}

func loadApplied(ctx context.Context, q querier) ([]Applied, error) {
	rows, err := q.Query(ctx, `SELECT version, name, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Applied
	for rows.Next() {
		var a Applied
		if err := rows.Scan(&a.Version, &a.Name, &a.Checksum); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
