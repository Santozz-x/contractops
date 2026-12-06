// Command migrate applies the embedded SQL migrations.
//
//	migrate up                              apply every pending migration
//	migrate status                          list applied migrations
//	migrate down --steps N --confirm-destroy-data
//	                                        undo the newest N migrations (DESTRUCTIVE)
//
// The database URL comes from CONTRACTOPS_DATABASE_URL and is never printed.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"contractops/internal/config"
	"contractops/internal/storage/postgres"
	"contractops/migrations"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Environ(), os.Stdout, os.Stderr))
}

func run(ctx context.Context, args, environ []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	cmd, rest := args[0], args[1:]

	var steps int
	var confirm bool
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	if cmd == "down" {
		fs.IntVar(&steps, "steps", 0, "number of migrations to undo (required)")
		fs.BoolVar(&confirm, "confirm-destroy-data", false, "acknowledge that down drops tables and data")
	}
	switch cmd {
	case "up", "status", "down":
		if err := fs.Parse(rest); err != nil {
			return 2
		}
	default:
		usage(stderr)
		return 2
	}

	if cmd == "down" && (steps <= 0 || !confirm) {
		fmt.Fprintln(stderr, "down is destructive: it drops tables and their data.")
		fmt.Fprintln(stderr, "pass --steps N and --confirm-destroy-data to proceed")
		return 2
	}

	cfg, err := config.FromEnviron(environ, config.Requirements{Database: true})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ms, err := postgres.LoadMigrations(migrations.FS)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	octx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	db, err := postgres.Open(octx, cfg.Database.URL.Reveal(), postgres.Options{MaxConns: 2})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	defer db.Close()

	switch cmd {
	case "up":
		ran, err := db.Migrate(octx, ms)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if len(ran) == 0 {
			fmt.Fprintln(stdout, "database is up to date")
		}
		for _, v := range ran {
			fmt.Fprintf(stdout, "applied %04d\n", v)
		}
	case "status":
		applied, err := db.MigrationStatus(octx)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		have := map[int]bool{}
		for _, a := range applied {
			have[a.Version] = true
			fmt.Fprintf(stdout, "applied  %04d_%s\n", a.Version, a.Name)
		}
		for _, m := range ms {
			if !have[m.Version] {
				fmt.Fprintf(stdout, "pending  %04d_%s\n", m.Version, m.Name)
			}
		}
	case "down":
		undone, err := db.Rollback(octx, ms, steps)
		for _, v := range undone {
			fmt.Fprintf(stdout, "reverted %04d\n", v)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: migrate up | status | down --steps N --confirm-destroy-data")
}
