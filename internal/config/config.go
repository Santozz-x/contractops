// Package config loads ContractOps settings from environment variables.
//
// Rules:
//   - stdlib only; no .env parsing (export variables, or let docker compose do it);
//   - validation collects every problem and reports variable names with fixed
//     reasons; it never echoes values, so a secret pasted into the wrong
//     variable cannot leak through an error message;
//   - secrets are never held as plain strings: URLs that may carry credentials
//     are SecretURL, the signing key is represented by its SOURCE (file path or
//     variable name) and only read on demand into a redacted Secret;
//   - testnet only: the public-network passphrase and network names that look
//     like mainnet are refused.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Variable names.
const (
	EnvPrefix = "CONTRACTOPS_"

	EnvNetwork           = "CONTRACTOPS_NETWORK"
	EnvNetworkPassphrase = "CONTRACTOPS_NETWORK_PASSPHRASE"
	EnvRPCURL            = "CONTRACTOPS_RPC_URL"
	EnvRPCTimeout        = "CONTRACTOPS_RPC_TIMEOUT"

	EnvArtifactsPath     = "CONTRACTOPS_ARTIFACTS_PATH"
	EnvWatchDebounce     = "CONTRACTOPS_WATCH_DEBOUNCE"
	EnvWatchPollInterval = "CONTRACTOPS_WATCH_POLL_INTERVAL"

	EnvDatabaseURL = "CONTRACTOPS_DATABASE_URL"
	EnvRedisURL    = "CONTRACTOPS_REDIS_URL"

	EnvAPIListenAddr     = "CONTRACTOPS_API_LISTEN_ADDR"
	EnvHTTPReadHeaderTMO = "CONTRACTOPS_HTTP_READ_HEADER_TIMEOUT"
	EnvHTTPReadTimeout   = "CONTRACTOPS_HTTP_READ_TIMEOUT"
	EnvHTTPWriteTimeout  = "CONTRACTOPS_HTTP_WRITE_TIMEOUT"
	EnvShutdownTimeout   = "CONTRACTOPS_SHUTDOWN_TIMEOUT"
	EnvAPIClientsFile    = "CONTRACTOPS_API_CLIENTS_FILE"

	EnvFeeMarginPercent = "CONTRACTOPS_FEE_MARGIN_PERCENT"
	EnvTxTTL            = "CONTRACTOPS_TX_TTL"
	EnvConfirmDeadline  = "CONTRACTOPS_CONFIRM_DEADLINE"
	EnvMaxSendAttempts  = "CONTRACTOPS_OPERATION_MAX_ATTEMPTS"
	EnvMaxFeeStroops    = "CONTRACTOPS_MAX_FEE_STROOPS"
	EnvWorkerID         = "CONTRACTOPS_WORKER_ID"

	EnvRetryMaxAttempts = "CONTRACTOPS_RETRY_MAX_ATTEMPTS"
	EnvRetryInitial     = "CONTRACTOPS_RETRY_INITIAL"
	EnvRetryMax         = "CONTRACTOPS_RETRY_MAX"
	EnvRetryMultiplier  = "CONTRACTOPS_RETRY_MULTIPLIER"
	EnvRetryJitter      = "CONTRACTOPS_RETRY_JITTER"
	EnvRetryOverall     = "CONTRACTOPS_RETRY_OVERALL"

	EnvBreakerFailures    = "CONTRACTOPS_BREAKER_FAILURE_THRESHOLD"
	EnvBreakerWindow      = "CONTRACTOPS_BREAKER_WINDOW"
	EnvBreakerOpenTimeout = "CONTRACTOPS_BREAKER_OPEN_TIMEOUT"
	EnvBreakerHalfOpen    = "CONTRACTOPS_BREAKER_HALF_OPEN_MAX_CALLS"

	EnvSignerKeyFile = "CONTRACTOPS_SIGNER_KEY_FILE"
	EnvSignerKeyEnv  = "CONTRACTOPS_SIGNER_KEY_ENV"
	EnvSignerKeyRef  = "CONTRACTOPS_SIGNER_KEY_REF"

	EnvLogLevel  = "CONTRACTOPS_LOG_LEVEL"
	EnvLogFormat = "CONTRACTOPS_LOG_FORMAT"
)

// Well-known passphrases.
const (
	TestnetPassphrase = "Test SDF Network ; September 2015"
	// PublicPassphrase is refused: this project is testnet only.
	PublicPassphrase = "Public Global Stellar Network ; September 2015"
)

// ErrInvalidConfig is wrapped by *ValidationError.
var ErrInvalidConfig = errors.New("config: invalid configuration")

// Problem is one validation failure. It names the variable and a fixed reason.
type Problem struct {
	Var     string
	Message string
}

// ValidationError lists every problem found, sorted by variable name.
type ValidationError struct{ Problems []Problem }

// Error implements error. No values are included.
func (e *ValidationError) Error() string {
	var b strings.Builder
	b.WriteString("config: invalid configuration:")
	for _, p := range e.Problems {
		fmt.Fprintf(&b, "\n  - %s: %s", p.Var, p.Message)
	}
	return b.String()
}

// Unwrap lets errors.Is(err, ErrInvalidConfig) work.
func (e *ValidationError) Unwrap() error { return ErrInvalidConfig }

// Requirements says which optional parts a given executable needs. The API
// process needs no signer; migrate needs only the database.
type Requirements struct {
	Database   bool
	Redis      bool
	Signer     bool
	APIClients bool
}

// Config is the full typed configuration.
type Config struct {
	Network   NetworkConfig
	Artifacts ArtifactsConfig
	Database  DatabaseConfig
	Redis     RedisConfig
	API       APIConfig
	Execution ExecutionConfig
	Retry     RetryPolicy
	Breaker   BreakerPolicy
	Signer    SignerSource
	Log       LogConfig

	// Warnings are non-fatal findings (unknown CONTRACTOPS_* variables, a
	// wide listen address). Never contains values.
	Warnings []string
}

// NetworkConfig describes the Stellar network and its RPC endpoint.
type NetworkConfig struct {
	Name       string
	Passphrase string
	RPCURL     SecretURL     // may embed an API key in its path
	RPCTimeout time.Duration // http.Client.Timeout for RPC calls
}

// ArtifactsConfig configures the caatinga.artifacts.json watcher.
type ArtifactsConfig struct {
	Path         string
	Debounce     time.Duration // wait for the file to settle before parsing
	PollInterval time.Duration // safety-net poll next to file notifications
}

// DatabaseConfig holds the PostgreSQL URL.
type DatabaseConfig struct{ URL SecretURL }

// RedisConfig holds the optional Redis URL (cache / wake-up only, never truth).
type RedisConfig struct{ URL SecretURL }

// APIConfig configures the HTTP server.
type APIConfig struct {
	ListenAddr        string
	ReadHeaderTimeout time.Duration
	ReadTimeout       time.Duration
	WriteTimeout      time.Duration
	ShutdownTimeout   time.Duration
	// ClientsFile is the JSON file of API clients (token hashes, allowlists). It holds no raw token.
	ClientsFile string
}

// ExecutionConfig holds transaction-building and confirmation settings.
type ExecutionConfig struct {
	// FeeMarginPercent is added on top of the simulated minimum resource fee.
	FeeMarginPercent int
	// TxTTL is how long a built transaction stays valid (time bounds max = now + TxTTL).
	TxTTL time.Duration
	// ConfirmDeadline is how long a SUBMITTED operation waits for a verdict
	// before moving to PENDING_RECONCILIATION.
	ConfirmDeadline time.Duration
	// MaxSendAttempts bounds new-transaction attempts after a definitive tx_bad_seq.
	MaxSendAttempts int
	// MaxFeeStroops is the most the signer will ever sign for one transaction.
	MaxFeeStroops int64
	// WorkerID names this worker process in claims, events and audit. Empty = generated at start.
	WorkerID string
}

// WithFeeMargin returns fee increased by FeeMarginPercent, rounded up. It
// saturates at math.MaxInt64 instead of overflowing.
func (e ExecutionConfig) WithFeeMargin(fee int64) int64 {
	if fee <= 0 {
		return fee
	}
	pct := int64(e.FeeMarginPercent)
	extra := fee / 100 * pct
	rem := fee % 100 * pct
	extra += (rem + 99) / 100
	if fee > math.MaxInt64-extra {
		return math.MaxInt64
	}
	return fee + extra
}

// RetryPolicy mirrors the fields of the resilience retry policy.
type RetryPolicy struct {
	MaxAttempts int
	Initial     time.Duration
	Max         time.Duration
	Multiplier  float64
	Jitter      float64 // 0..1
	Overall     time.Duration
}

// BreakerPolicy configures the circuit breaker per RPC endpoint.
type BreakerPolicy struct {
	FailureThreshold int           // consecutive retryable failures that open the breaker
	Window           time.Duration // failures older than this are forgotten
	OpenTimeout      time.Duration // how long it stays open before a half-open probe
	HalfOpenMaxCalls int           // probes admitted while half-open
}

// LogConfig configures logging.
type LogConfig struct {
	Level  string // debug|info|warn|error
	Format string // json|text
}

// Defaults returns the built-in defaults. Required values (database URL,
// signer source) are left empty.
func Defaults() Config {
	return Config{
		Network: NetworkConfig{
			Name:       "testnet",
			Passphrase: TestnetPassphrase,
			RPCURL:     NewSecretURL("https://soroban-testnet.stellar.org"),
			RPCTimeout: 10 * time.Second,
		},
		Artifacts: ArtifactsConfig{
			Path:         "caatinga.artifacts.json",
			Debounce:     500 * time.Millisecond,
			PollInterval: 5 * time.Second,
		},
		API: APIConfig{
			ListenAddr:        "127.0.0.1:8080",
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       15 * time.Second,
			WriteTimeout:      30 * time.Second,
			ShutdownTimeout:   20 * time.Second,
		},
		Execution: ExecutionConfig{
			FeeMarginPercent: 15,
			TxTTL:            60 * time.Second,
			ConfirmDeadline:  90 * time.Second,
			MaxSendAttempts:  3,
			MaxFeeStroops:    10_000_000, // 1 XLM
		},
		Retry: RetryPolicy{
			MaxAttempts: 4,
			Initial:     200 * time.Millisecond,
			Max:         5 * time.Second,
			Multiplier:  2.0,
			Jitter:      0.5,
			Overall:     30 * time.Second,
		},
		Breaker: BreakerPolicy{
			FailureThreshold: 5,
			Window:           60 * time.Second,
			OpenTimeout:      30 * time.Second,
			HalfOpenMaxCalls: 1,
		},
		Log: LogConfig{Level: "info", Format: "json"},
	}
}

var (
	networkShape  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	envNameShape  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	keyRefShape   = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	workerIDShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
)

// FromEnviron loads configuration from a list of "KEY=value" strings (the
// shape of os.Environ()). It returns a *ValidationError listing every problem.
func FromEnviron(environ []string, req Requirements) (*Config, error) {
	env := make(map[string]string, len(environ))
	for _, kv := range environ {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	l := &loader{env: env}
	cfg := Defaults()

	// --- network
	cfg.Network.Name = l.str(EnvNetwork, cfg.Network.Name)
	cfg.Network.Passphrase = l.str(EnvNetworkPassphrase, cfg.Network.Passphrase)
	cfg.Network.RPCURL = NewSecretURL(l.str(EnvRPCURL, cfg.Network.RPCURL.Reveal()))
	cfg.Network.RPCTimeout = l.dur(EnvRPCTimeout, cfg.Network.RPCTimeout, 500*time.Millisecond, 2*time.Minute)

	// --- artifacts
	cfg.Artifacts.Path = l.str(EnvArtifactsPath, cfg.Artifacts.Path)
	cfg.Artifacts.Debounce = l.dur(EnvWatchDebounce, cfg.Artifacts.Debounce, 10*time.Millisecond, time.Minute)
	cfg.Artifacts.PollInterval = l.dur(EnvWatchPollInterval, cfg.Artifacts.PollInterval, 100*time.Millisecond, time.Hour)

	// --- storage
	cfg.Database.URL = NewSecretURL(l.str(EnvDatabaseURL, ""))
	cfg.Redis.URL = NewSecretURL(l.str(EnvRedisURL, ""))

	// --- api
	cfg.API.ListenAddr = l.str(EnvAPIListenAddr, cfg.API.ListenAddr)
	cfg.API.ReadHeaderTimeout = l.dur(EnvHTTPReadHeaderTMO, cfg.API.ReadHeaderTimeout, time.Second, time.Minute)
	cfg.API.ReadTimeout = l.dur(EnvHTTPReadTimeout, cfg.API.ReadTimeout, time.Second, 10*time.Minute)
	cfg.API.WriteTimeout = l.dur(EnvHTTPWriteTimeout, cfg.API.WriteTimeout, time.Second, 10*time.Minute)
	cfg.API.ShutdownTimeout = l.dur(EnvShutdownTimeout, cfg.API.ShutdownTimeout, time.Second, 5*time.Minute)
	cfg.API.ClientsFile = l.str(EnvAPIClientsFile, "")

	// --- execution
	cfg.Execution.FeeMarginPercent = l.integer(EnvFeeMarginPercent, cfg.Execution.FeeMarginPercent, 0, 100)
	cfg.Execution.TxTTL = l.dur(EnvTxTTL, cfg.Execution.TxTTL, 10*time.Second, 10*time.Minute)
	cfg.Execution.ConfirmDeadline = l.dur(EnvConfirmDeadline, cfg.Execution.ConfirmDeadline, 5*time.Second, time.Hour)
	cfg.Execution.MaxSendAttempts = l.integer(EnvMaxSendAttempts, cfg.Execution.MaxSendAttempts, 1, 10)
	cfg.Execution.MaxFeeStroops = int64(l.integer(EnvMaxFeeStroops, int(cfg.Execution.MaxFeeStroops), 1000, 1_000_000_000))
	cfg.Execution.WorkerID = l.str(EnvWorkerID, "")

	// --- retry
	cfg.Retry.MaxAttempts = l.integer(EnvRetryMaxAttempts, cfg.Retry.MaxAttempts, 1, 20)
	cfg.Retry.Initial = l.dur(EnvRetryInitial, cfg.Retry.Initial, time.Millisecond, time.Minute)
	cfg.Retry.Max = l.dur(EnvRetryMax, cfg.Retry.Max, time.Millisecond, 10*time.Minute)
	cfg.Retry.Multiplier = l.float(EnvRetryMultiplier, cfg.Retry.Multiplier, 1.0, 10.0)
	cfg.Retry.Jitter = l.float(EnvRetryJitter, cfg.Retry.Jitter, 0, 1)
	cfg.Retry.Overall = l.dur(EnvRetryOverall, cfg.Retry.Overall, 0, time.Hour)

	// --- breaker
	cfg.Breaker.FailureThreshold = l.integer(EnvBreakerFailures, cfg.Breaker.FailureThreshold, 1, 1000)
	cfg.Breaker.Window = l.dur(EnvBreakerWindow, cfg.Breaker.Window, time.Second, time.Hour)
	cfg.Breaker.OpenTimeout = l.dur(EnvBreakerOpenTimeout, cfg.Breaker.OpenTimeout, time.Second, time.Hour)
	cfg.Breaker.HalfOpenMaxCalls = l.integer(EnvBreakerHalfOpen, cfg.Breaker.HalfOpenMaxCalls, 1, 100)

	// --- signer: a location, never a value
	cfg.Signer = SignerSource{
		KeyFile: l.str(EnvSignerKeyFile, ""),
		KeyEnv:  l.str(EnvSignerKeyEnv, ""),
		KeyRef:  l.str(EnvSignerKeyRef, "service"),
	}

	// --- log
	cfg.Log.Level = l.str(EnvLogLevel, cfg.Log.Level)
	cfg.Log.Format = l.str(EnvLogFormat, cfg.Log.Format)

	cfg.validate(l, req)
	l.scanUnknown(&cfg)

	if len(l.problems) > 0 {
		sort.SliceStable(l.problems, func(i, j int) bool { return l.problems[i].Var < l.problems[j].Var })
		return nil, &ValidationError{Problems: l.problems}
	}
	sort.Strings(cfg.Warnings)
	return &cfg, nil
}

// ---------------------------------------------------------------------------
// validation
// ---------------------------------------------------------------------------

func (c *Config) validate(l *loader, req Requirements) {
	// network
	if !networkShape.MatchString(c.Network.Name) {
		l.fail(EnvNetwork, "must be lowercase letters, digits, '-' or '_' (max 64 characters)")
	}
	switch strings.ToLower(c.Network.Name) {
	case "mainnet", "public", "pubnet":
		l.fail(EnvNetwork, "this project is testnet only; mainnet is refused")
	}
	if c.Network.Passphrase == "" {
		l.fail(EnvNetworkPassphrase, "must not be empty")
	}
	if c.Network.Passphrase == PublicPassphrase {
		l.fail(EnvNetworkPassphrase, "the public network passphrase is refused; this project is testnet only")
	}
	if c.Network.Name == "testnet" && c.Network.Passphrase != TestnetPassphrase && c.Network.Passphrase != "" && c.Network.Passphrase != PublicPassphrase {
		l.fail(EnvNetworkPassphrase, "does not match the testnet passphrase while CONTRACTOPS_NETWORK is testnet")
	}
	checkURL(l, EnvRPCURL, c.Network.RPCURL.Reveal(), []string{"https", "http"}, true, false)

	// artifacts
	if strings.TrimSpace(c.Artifacts.Path) == "" {
		l.fail(EnvArtifactsPath, "must not be empty")
	}

	// storage
	if c.Database.URL.IsSet() {
		checkURL(l, EnvDatabaseURL, c.Database.URL.Reveal(), []string{"postgres", "postgresql"}, false, true)
	} else if req.Database {
		l.fail(EnvDatabaseURL, "is required")
	}
	if c.Redis.URL.IsSet() {
		checkURL(l, EnvRedisURL, c.Redis.URL.Reveal(), []string{"redis", "rediss"}, false, false)
	} else if req.Redis {
		l.fail(EnvRedisURL, "is required")
	}

	// api
	host, port, err := net.SplitHostPort(c.API.ListenAddr)
	switch {
	case err != nil:
		l.fail(EnvAPIListenAddr, "must be host:port, for example 127.0.0.1:8080")
	default:
		if n, perr := strconv.Atoi(port); perr != nil || n < 1 || n > 65535 {
			l.fail(EnvAPIListenAddr, "port must be a number from 1 to 65535")
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			c.Warnings = append(c.Warnings, EnvAPIListenAddr+" listens on all interfaces; prefer 127.0.0.1 behind a reverse proxy")
		}
	}

	// execution / retry consistency
	if c.Retry.Max < c.Retry.Initial {
		l.fail(EnvRetryMax, "must be >= "+EnvRetryInitial)
	}
	if c.Retry.Overall != 0 && c.Retry.Overall < c.Retry.Initial {
		l.fail(EnvRetryOverall, "must be 0 (no cap) or >= "+EnvRetryInitial)
	}

	// signer
	switch {
	case c.Signer.KeyFile != "" && c.Signer.KeyEnv != "":
		l.fail(EnvSignerKeyFile, "set only one of "+EnvSignerKeyFile+" and "+EnvSignerKeyEnv)
	case c.Signer.KeyEnv != "" && !envNameShape.MatchString(c.Signer.KeyEnv):
		l.fail(EnvSignerKeyEnv, "must be the NAME of an environment variable, not a key")
	case !c.Signer.IsSet() && req.Signer:
		l.fail(EnvSignerKeyFile, "a signer source is required: set "+EnvSignerKeyFile+" (preferred) or "+EnvSignerKeyEnv)
	}

	// api clients
	if c.API.ClientsFile == "" && req.APIClients {
		l.fail(EnvAPIClientsFile, "is required: the API refuses to start without any authorised client")
	}
	if c.Signer.KeyRef != "" && !keyRefShape.MatchString(c.Signer.KeyRef) {
		l.fail(EnvSignerKeyRef, "must be a short logical name (lowercase letters, digits, '.', '_', '-'), never a key")
	}
	if c.Execution.WorkerID != "" && !workerIDShape.MatchString(c.Execution.WorkerID) {
		l.fail(EnvWorkerID, "must be 1-64 characters of letters, digits, '.', '_', '-'")
	}

	// log
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		l.fail(EnvLogLevel, "must be one of debug, info, warn, error")
	}
	switch c.Log.Format {
	case "json", "text":
	default:
		l.fail(EnvLogFormat, "must be json or text")
	}
}

// checkURL validates a URL-valued variable without echoing it.
func checkURL(l *loader, name, raw string, schemes []string, allowLoopbackHTTP, needPath bool) {
	if raw == "" {
		l.fail(name, "must not be empty")
		return
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		l.fail(name, "is not a valid URL")
		return
	}
	ok := false
	for _, s := range schemes {
		if u.Scheme == s {
			ok = true
		}
	}
	if !ok {
		l.fail(name, "scheme must be one of "+strings.Join(schemes, ", "))
		return
	}
	if u.Hostname() == "" {
		l.fail(name, "must include a host")
		return
	}
	if allowLoopbackHTTP {
		// RPC endpoints: https, or http only for loopback (local stack / fake RPC in tests).
		if u.Scheme == "http" {
			ip := net.ParseIP(u.Hostname())
			if u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
				l.fail(name, "plain http is only allowed for localhost / loopback addresses")
				return
			}
		}
		if u.User != nil {
			l.fail(name, "must not contain user:password credentials")
		}
	}
	if needPath && (u.Path == "" || u.Path == "/") {
		l.fail(name, "must name a database (path after the host)")
	}
}

// ---------------------------------------------------------------------------
// loader helpers
// ---------------------------------------------------------------------------

type loader struct {
	env      map[string]string
	used     map[string]bool
	problems []Problem
}

func (l *loader) fail(name, msg string) {
	l.problems = append(l.problems, Problem{Var: name, Message: msg})
}

func (l *loader) lookup(name string) (string, bool) {
	if l.used == nil {
		l.used = map[string]bool{}
	}
	l.used[name] = true
	v, ok := l.env[name]
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false // an empty variable means "use the default"
	}
	return v, true
}

func (l *loader) str(name, def string) string {
	if v, ok := l.lookup(name); ok {
		return v
	}
	return def
}

func (l *loader) dur(name string, def, min, max time.Duration) time.Duration {
	v, ok := l.lookup(name)
	if !ok {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		l.fail(name, "is not a valid duration (examples: 500ms, 10s, 2m)")
		return def
	}
	if d < min || d > max {
		l.fail(name, fmt.Sprintf("must be between %s and %s", min, max))
		return def
	}
	return d
}

func (l *loader) integer(name string, def, min, max int) int {
	v, ok := l.lookup(name)
	if !ok {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		l.fail(name, "is not an integer")
		return def
	}
	if n < min || n > max {
		l.fail(name, fmt.Sprintf("must be between %d and %d", min, max))
		return def
	}
	return n
}

func (l *loader) float(name string, def, min, max float64) float64 {
	v, ok := l.lookup(name)
	if !ok {
		return def
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		l.fail(name, "is not a finite number")
		return def
	}
	if f < min || f > max {
		l.fail(name, fmt.Sprintf("must be between %g and %g", min, max))
		return def
	}
	return f
}

// scanUnknown flags CONTRACTOPS_* variables we do not know. Names that look
// like an attempt to pass the signing key literally are hard errors; other
// unknown names are warnings (usually typos).
func (l *loader) scanUnknown(c *Config) {
	var names []string
	for k := range l.env {
		if strings.HasPrefix(k, EnvPrefix) && !l.used[k] {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, k := range names {
		if strings.HasPrefix(k, "CONTRACTOPS_SIGNER_") || strings.Contains(k, "SECRET") || strings.Contains(k, "SEED") || strings.Contains(k, "PRIVATE") {
			l.fail(k, "unknown variable; keys are never accepted as values. Use "+EnvSignerKeyFile+" or "+EnvSignerKeyEnv)
			continue
		}
		c.Warnings = append(c.Warnings, "unknown variable "+k+" is ignored")
	}
}

// ---------------------------------------------------------------------------
// printing: nothing here can reveal a secret
// ---------------------------------------------------------------------------

// String renders the configuration for logs. Secret-bearing values are
// redacted by their own types; the signer is shown as a location.
func (c Config) String() string {
	var b strings.Builder
	w := func(k string, v any) { fmt.Fprintf(&b, "%s=%v\n", k, v) }
	w("network", c.Network.Name)
	w("network_passphrase", c.Network.Passphrase)
	w("rpc_url", c.Network.RPCURL)
	w("rpc_timeout", c.Network.RPCTimeout)
	w("artifacts_path", c.Artifacts.Path)
	w("watch_debounce", c.Artifacts.Debounce)
	w("watch_poll_interval", c.Artifacts.PollInterval)
	w("database_url", c.Database.URL)
	w("redis_url", c.Redis.URL)
	w("api_listen_addr", c.API.ListenAddr)
	w("http_read_header_timeout", c.API.ReadHeaderTimeout)
	w("http_read_timeout", c.API.ReadTimeout)
	w("http_write_timeout", c.API.WriteTimeout)
	w("shutdown_timeout", c.API.ShutdownTimeout)
	w("api_clients_file", c.API.ClientsFile)
	w("fee_margin_percent", c.Execution.FeeMarginPercent)
	w("tx_ttl", c.Execution.TxTTL)
	w("confirm_deadline", c.Execution.ConfirmDeadline)
	w("operation_max_attempts", c.Execution.MaxSendAttempts)
	w("max_fee_stroops", c.Execution.MaxFeeStroops)
	w("worker_id", c.Execution.WorkerID)
	w("retry", fmt.Sprintf("max_attempts=%d initial=%s max=%s multiplier=%g jitter=%g overall=%s",
		c.Retry.MaxAttempts, c.Retry.Initial, c.Retry.Max, c.Retry.Multiplier, c.Retry.Jitter, c.Retry.Overall))
	w("breaker", fmt.Sprintf("failure_threshold=%d window=%s open_timeout=%s half_open_max_calls=%d",
		c.Breaker.FailureThreshold, c.Breaker.Window, c.Breaker.OpenTimeout, c.Breaker.HalfOpenMaxCalls))
	w("signer_source", c.Signer.String())
	w("log", c.Log.Level+"/"+c.Log.Format)
	return strings.TrimRight(b.String(), "\n")
}

// Format implements fmt.Formatter so that every verb (%v %+v %#v %s) prints
// the safe String form, for both Config and *Config.
func (c Config) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(c.String())) }

// GoString implements fmt.GoStringer.
func (c Config) GoString() string { return c.String() }

// LogValue implements slog.LogValuer.
func (c Config) LogValue() slog.Value { return slog.StringValue(c.String()) }
