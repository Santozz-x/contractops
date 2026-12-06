// Command worker executes operations: it claims RECEIVED operations, builds,
// simulates, signs and sends the transaction, and reconciles the result. It is
// the only process that holds a signing key. It also runs the artifact
// watcher (a cluster singleton) that keeps the contract registry current.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/stellar/go-stellar-sdk/clients/rpcclient"

	"contractops/internal/clock"
	"contractops/internal/config"
	"contractops/internal/contracts/registry"
	"contractops/internal/contracts/watcher"
	"contractops/internal/execution/builder"
	"contractops/internal/execution/executor"
	"contractops/internal/execution/reconciler"
	"contractops/internal/execution/recovery"
	"contractops/internal/execution/signer"
	"contractops/internal/execution/simulator"
	"contractops/internal/execution/submitter"
	"contractops/internal/observability"
	"contractops/internal/resilience/circuitbreaker"
	"contractops/internal/resilience/retry"
	"contractops/internal/resilience/rpcguard"
	"contractops/internal/security"
	"contractops/internal/storage/postgres"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Environ(), os.Stderr))
}

func workerID(cfg *config.Config) string {
	if cfg.Execution.WorkerID != "" {
		return cfg.Execution.WorkerID
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	host, _ := os.Hostname()
	if host == "" {
		host = "worker"
	}
	return fmt.Sprintf("%s-%d-%s", host, os.Getpid(), hex.EncodeToString(b[:]))
}

func run(ctx context.Context, environ []string, stderr io.Writer) int {
	cfg, err := config.FromEnviron(environ, config.Requirements{Database: true, Signer: true})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	log := observability.NewLogger(stderr, cfg.Log.Level, cfg.Log.Format)
	for _, w := range cfg.Warnings {
		log.Warn("configuration", "warning", w)
	}
	id := workerID(cfg)
	clk := clock.Real{}

	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	db, err := postgres.Open(octx, cfg.Database.URL.Reveal(), postgres.Options{MaxConns: 15})
	cancel()
	if err != nil {
		log.Error("database", "error", err)
		return 1
	}
	defer db.Close()

	rpc := rpcclient.NewClient(cfg.Network.RPCURL.Reveal(), &http.Client{Timeout: cfg.Network.RPCTimeout})
	chain := watcher.NewRPCChain(rpc)
	vctx, vcancel := context.WithTimeout(ctx, 45*time.Second)
	err = verifyNetwork(vctx, chain, cfg.Network.Passphrase, log)
	vcancel()
	if err != nil {
		log.Error("the RPC does not serve the configured network; refusing to start", "error", err)
		return 1
	}

	// Registry: this process keeps its View in step with PostgreSQL and also runs the watcher.
	rstore := postgres.NewRegistryStore(db, "watcher")
	reg := registry.NewService(rstore, clk, log)
	rctx, rcancel := context.WithTimeout(ctx, 30*time.Second)
	_, err = reg.Refresh(rctx)
	rcancel()
	if err != nil {
		log.Error("registry cannot be loaded", "error", err)
		return 1
	}
	syncer := registry.NewSyncer(reg, rstore, clk, log, registry.SyncerConfig{Interval: time.Second})
	wat := watcher.New(watcher.Config{Network: cfg.Network.Name, Debounce: cfg.Artifacts.Debounce, PollInterval: cfg.Artifacts.PollInterval},
		watcher.Deps{Reader: watcher.FileReader{Path: cfg.Artifacts.Path}, Chain: chain, Registry: reg,
			Audit: db.Repos().Audit(), Locker: db, Clock: clk, Log: log})

	// Resilience: one breaker for the one RPC endpoint, shared by every adapter.
	breaker := circuitbreaker.New(circuitbreaker.Config{
		FailureThreshold: cfg.Breaker.FailureThreshold, Window: cfg.Breaker.Window,
		OpenTimeout: cfg.Breaker.OpenTimeout, HalfOpenMaxCalls: cfg.Breaker.HalfOpenMaxCalls,
		Counts: rpcguard.CountsAsEndpointFailure,
		OnChange: func(from, to circuitbreaker.State) {
			log.Warn("rpc circuit breaker changed state", "from", from.String(), "to", to.String())
		}}, clk)
	guard := rpcguard.Guard{Breaker: breaker, Retrier: retry.Retrier{Clock: clk, Policy: retry.Policy{
		MaxAttempts: cfg.Retry.MaxAttempts, Initial: cfg.Retry.Initial, Max: cfg.Retry.Max,
		Multiplier: cfg.Retry.Multiplier, Jitter: cfg.Retry.Jitter, Overall: cfg.Retry.Overall}}}

	// Signer: the only holder of key material. The secret is read once, registered and wiped.
	keyRef := security.KeyRef(cfg.Signer.KeyRef)
	secret, err := cfg.Signer.Load(os.LookupEnv)
	if err != nil {
		log.Error("signer key cannot be loaded", "source", cfg.Signer.String(), "error", err)
		return 1
	}
	sg, err := signer.NewFileSigner(cfg.Network.Passphrase, signer.Policy{
		MaxFee: cfg.Execution.MaxFeeStroops, MaxTTL: cfg.Execution.TxTTL + 30*time.Second,
		// Deny by default: only contracts the registry currently serves may be signed for.
		AllowContract: func(contractID string) bool {
			v := reg.Current()
			for _, k := range v.Keys() {
				if d, ok := v.Lookup(k.Network, k.Name); ok && k.Network == cfg.Network.Name && d.ContractID == contractID {
					return true
				}
			}
			return false
		}}, clk, db.Repos().Audit())
	if err != nil {
		log.Error("signer", "error", err)
		return 1
	}
	if err := sg.AddKey(keyRef, secret); err != nil {
		log.Error("signer key rejected", "error", err)
		return 1
	}
	account, _ := sg.PublicKey(ctx, keyRef)

	deps := executor.Deps{
		UoW: db, Registry: reg, Signer: sg,
		Builder:   builder.NewTxBuilder(builder.Config{TTL: cfg.Execution.TxTTL}, clk),
		Sequence:  rpcguard.Sequence{Inner: builder.RPCSequenceSource{L: rpc}, G: guard},
		Simulator: rpcguard.Simulator{Inner: simulator.New(rpc, simulator.Config{Passphrase: cfg.Network.Passphrase, FeeMargin: cfg.Execution.WithFeeMargin}), G: guard},
		Submitter: rpcguard.Submitter{Inner: submitter.New(rpc), Breaker: breaker},
		Clock:     clk, NetworkPassphrase: cfg.Network.Passphrase,
	}
	rec := reconciler.New(db, reconciler.NewChecker(rpcguard.Lookup{Inner: rpc, G: guard}, 0), clk,
		reconciler.Config{Worker: id, ConfirmDeadline: cfg.Execution.ConfirmDeadline}, log)

	if rep, err := recovery.Inspect(ctx, db, clk, 10*time.Minute); err == nil {
		log.Info("inherited work", "in_flight", rep.InFlight, "oldest_pending_reconciliation", rep.OldestPending.String(), "needs_attention", rep.NeedsAttention)
	}
	log.Info("worker started", "worker", id, "network", cfg.Network.Name, "signer_account", account, "key_ref", string(keyRef),
		"registry_revision", reg.Current().Revision, "version", version)

	runCtx, stopAll := context.WithCancel(ctx)
	defer stopAll()
	var wg sync.WaitGroup
	start := func(name string, fn func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fn(runCtx); err != nil && runCtx.Err() == nil {
				log.Error("loop stopped unexpectedly", "loop", name, "error", err)
				stopAll()
			}
		}()
	}
	start("registry-syncer", syncer.Run)
	start("artifact-watcher", wat.Run)
	for i := 1; i <= 2; i++ { // two claimers; per-account serialisation keeps them safe
		ecfg := executor.Config{Worker: fmt.Sprintf("%s-x%d", id, i), MaxAttempts: cfg.Execution.MaxSendAttempts}
		ex, err := executor.New(deps, ecfg, log)
		if err != nil {
			log.Error("executor", "error", err)
			stopAll()
			break
		}
		start(ecfg.Worker, ex.Run)
	}
	start("reconciler", rec.Run)
	start("idempotency-purge", func(ctx context.Context) error { return purgeLoop(ctx, db, clk, log) })

	<-runCtx.Done()
	log.Info("shutting down: finishing in-flight steps")
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(cfg.API.ShutdownTimeout):
		log.Warn("some loops did not stop in time; claims expire by themselves and the work is recovered on restart")
	}
	log.Info("worker stopped")
	return 0
}

// verifyNetwork retries for a while: the RPC may still be starting.
func verifyNetwork(ctx context.Context, chain watcher.ChainReader, passphrase string, log interface{ Warn(string, ...any) }) error {
	var err error
	for i := 0; i < 8; i++ {
		if err = watcher.VerifyNetwork(ctx, chain, passphrase); err == nil {
			return nil
		}
		log.Warn("cannot verify the network yet", "attempt", i+1, "error", err.Error())
		select {
		case <-ctx.Done():
			return err
		case <-time.After(3 * time.Second):
		}
	}
	return err
}

func purgeLoop(ctx context.Context, db *postgres.DB, clk clock.Clock, log interface{ Info(string, ...any) }) error {
	for {
		if n, err := db.Repos().Idempotency().Purge(ctx); err == nil && n > 0 {
			log.Info("expired idempotency records purged", "count", n)
		}
		if err := clk.Sleep(ctx, time.Hour); err != nil {
			return nil
		}
	}
}
