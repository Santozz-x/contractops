// Command api serves the ContractOps HTTP API. It reads the registry and
// writes RECEIVED operations; it holds no key material and links no signing
// code (see internal/api/arch_test.go).
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"contractops/internal/api"
	"contractops/internal/clock"
	"contractops/internal/config"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution/intake"
	"contractops/internal/observability"
	"contractops/internal/storage/postgres"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// `api healthcheck` probes the local server and exits 0/1: the image has no shell or curl.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck(os.Environ()))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Environ(), os.Stderr))
}

func run(ctx context.Context, environ []string, stderr io.Writer) int {
	cfg, err := config.FromEnviron(environ, config.Requirements{Database: true, APIClients: true})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	log := observability.NewLogger(stderr, cfg.Log.Level, cfg.Log.Format)
	for _, w := range cfg.Warnings {
		log.Warn("configuration", "warning", w)
	}
	clients, err := api.LoadClients(cfg.API.ClientsFile)
	if err != nil {
		log.Error("clients file", "error", err)
		return 1
	}

	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	db, err := postgres.Open(octx, cfg.Database.URL.Reveal(), postgres.Options{MaxConns: 10})
	cancel()
	if err != nil {
		log.Error("database", "error", err)
		return 1
	}
	defer db.Close()

	clk := clock.Real{}
	store := postgres.NewRegistryStore(db, "api")
	reg := registry.NewService(store, clk, log)
	rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
	_, rerr := reg.Refresh(rctx)
	rcancel()
	if rerr != nil {
		log.Error("registry cannot be loaded", "error", rerr)
		return 1
	}
	syncer := registry.NewSyncer(reg, store, clk, log, registry.SyncerConfig{Interval: time.Second})

	srv, err := api.New(api.Deps{UoW: db, Registry: reg, Intake: intake.New(db), Clients: clients, Clock: clk, Log: log,
		Network: cfg.Network.Name, Ping: db.Ping, Version: version})
	if err != nil {
		log.Error("api", "error", err)
		return 1
	}
	httpSrv := srv.HTTPServer(cfg.API.ListenAddr, cfg.API.ReadHeaderTimeout, cfg.API.ReadTimeout, cfg.API.WriteTimeout)

	runCtx, stopAll := context.WithCancel(ctx)
	defer stopAll()
	go func() { _ = syncer.Run(runCtx) }()
	errc := make(chan error, 1)
	go func() { errc <- httpSrv.ListenAndServe() }()
	log.Info("api started", "listen", cfg.API.ListenAddr, "network", cfg.Network.Name, "clients", len(clients.IDs()),
		"registry_revision", reg.Current().Revision, "version", version)

	select {
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("http server stopped", "error", err)
			return 1
		}
	case <-ctx.Done():
	}
	shutdown, scancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.API.ShutdownTimeout)
	defer scancel()
	if err := httpSrv.Shutdown(shutdown); err != nil {
		log.Error("graceful shutdown failed", "error", err)
		return 1
	}
	log.Info("api stopped")
	return 0
}

// healthcheck asks this container's own API for /api/v1/health. A wildcard listen
// address is probed through loopback.
func healthcheck(environ []string) int {
	addr := "127.0.0.1:8080"
	for _, kv := range environ {
		if v, ok := strings.CutPrefix(kv, config.EnvAPIListenAddr+"="); ok && v != "" {
			addr = v
		}
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 1
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort(host, port) + "/api/v1/health")
	if err != nil {
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
