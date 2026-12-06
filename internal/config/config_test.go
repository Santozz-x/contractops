package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	dbSecret    = "pg-PASSWORD-s3cr3t-9911"
	redisSecret = "redis-PASSWORD-s3cr3t-7722"
	rpcSecret   = "rpc-API-KEY-s3cr3t-5533"
	keySecret   = "SXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX-fake"
)

var allSecrets = []string{dbSecret, redisSecret, rpcSecret, keySecret}

func baseEnv() []string {
	return []string{
		EnvDatabaseURL + "=postgres://ops:" + dbSecret + "@db.internal:5432/contractops?sslmode=disable",
		EnvRedisURL + "=redis://:" + redisSecret + "@cache.internal:6379/0",
		EnvRPCURL + "=https://rpc.example.test/v1/" + rpcSecret,
	}
}

func mustLoad(t *testing.T, env []string, req Requirements) *Config {
	t.Helper()
	c, err := FromEnviron(env, req)
	if err != nil {
		t.Fatalf("FromEnviron: %v", err)
	}
	return c
}

func TestDefaults(t *testing.T) {
	c := mustLoad(t, []string{EnvDatabaseURL + "=postgres://u@localhost:5432/db"}, Requirements{Database: true})
	if c.Network.Name != "testnet" || c.Network.Passphrase != TestnetPassphrase {
		t.Errorf("network defaults: %s / %s", c.Network.Name, c.Network.Passphrase)
	}
	if c.Execution.FeeMarginPercent != 15 {
		t.Errorf("fee margin default = %d, want 15", c.Execution.FeeMarginPercent)
	}
	if c.Network.RPCTimeout != 10*time.Second || c.Artifacts.Debounce != 500*time.Millisecond {
		t.Errorf("timeouts: %v %v", c.Network.RPCTimeout, c.Artifacts.Debounce)
	}
	if c.Artifacts.Path != "caatinga.artifacts.json" {
		t.Errorf("artifacts path = %q", c.Artifacts.Path)
	}
	if c.API.ListenAddr != "127.0.0.1:8080" {
		t.Errorf("listen = %q", c.API.ListenAddr)
	}
	if c.Retry.MaxAttempts < 1 || c.Breaker.FailureThreshold < 1 || c.Execution.TxTTL <= 0 || c.Execution.ConfirmDeadline <= 0 {
		t.Errorf("policy defaults not set: %+v %+v %+v", c.Retry, c.Breaker, c.Execution)
	}
	if c.Signer.IsSet() {
		t.Error("signer must be unset by default")
	}
	if len(c.Warnings) != 0 {
		t.Errorf("warnings: %v", c.Warnings)
	}
}

func TestOverrides(t *testing.T) {
	env := append(baseEnv(),
		EnvNetwork+"=testnet",
		EnvArtifactsPath+"=/data/caatinga.artifacts.json",
		EnvWatchDebounce+"=250ms",
		EnvRPCTimeout+"=3s",
		EnvAPIListenAddr+"=127.0.0.1:9090",
		EnvFeeMarginPercent+"=25",
		EnvTxTTL+"=45s",
		EnvConfirmDeadline+"=2m",
		EnvRetryMaxAttempts+"=6",
		EnvRetryInitial+"=100ms",
		EnvRetryMax+"=2s",
		EnvRetryMultiplier+"=1.5",
		EnvRetryJitter+"=0.25",
		EnvRetryOverall+"=0s",
		EnvBreakerFailures+"=8",
		EnvBreakerOpenTimeout+"=45s",
		EnvSignerKeyFile+"=/run/secrets/signer",
		EnvLogLevel+"=debug",
		EnvLogFormat+"=text",
	)
	c := mustLoad(t, env, Requirements{Database: true, Signer: true})
	if c.Artifacts.Path != "/data/caatinga.artifacts.json" || c.Artifacts.Debounce != 250*time.Millisecond {
		t.Errorf("artifacts: %+v", c.Artifacts)
	}
	if c.Network.RPCTimeout != 3*time.Second || c.Execution.FeeMarginPercent != 25 || c.Execution.TxTTL != 45*time.Second || c.Execution.ConfirmDeadline != 2*time.Minute {
		t.Errorf("network/execution: %+v %+v", c.Network, c.Execution)
	}
	if c.Retry.MaxAttempts != 6 || c.Retry.Multiplier != 1.5 || c.Retry.Jitter != 0.25 || c.Retry.Overall != 0 {
		t.Errorf("retry: %+v", c.Retry)
	}
	if c.Breaker.FailureThreshold != 8 || c.Breaker.OpenTimeout != 45*time.Second {
		t.Errorf("breaker: %+v", c.Breaker)
	}
	if c.Signer.KeyFile != "/run/secrets/signer" || c.Signer.KeyEnv != "" {
		t.Errorf("signer: %+v", c.Signer)
	}
	if c.Network.RPCURL.Reveal() != "https://rpc.example.test/v1/"+rpcSecret {
		t.Error("Reveal must return the raw RPC URL")
	}
	if c.Log.Level != "debug" || c.Log.Format != "text" {
		t.Errorf("log: %+v", c.Log)
	}
}

func TestEmptyVariableMeansDefault(t *testing.T) {
	c := mustLoad(t, append(baseEnv(), EnvFeeMarginPercent+"=", EnvTxTTL+"=  "), Requirements{})
	if c.Execution.FeeMarginPercent != 15 || c.Execution.TxTTL != 60*time.Second {
		t.Errorf("empty variables must fall back to defaults: %+v", c.Execution)
	}
}

func TestRequirements(t *testing.T) {
	cases := []struct {
		name string
		env  []string
		req  Requirements
		want string // variable expected in the error, "" for success
	}{
		{"nothing required, nothing set", nil, Requirements{}, ""},
		{"database required but missing", nil, Requirements{Database: true}, EnvDatabaseURL},
		{"redis required but missing", baseEnv()[:1], Requirements{Redis: true}, EnvRedisURL},
		{"signer required but missing", baseEnv(), Requirements{Signer: true}, EnvSignerKeyFile},
		{"signer via env name", append(baseEnv(), EnvSignerKeyEnv+"=MY_SIGNER_KEY"), Requirements{Signer: true}, ""},
		{"signer via file", append(baseEnv(), EnvSignerKeyFile+"=/run/secrets/k"), Requirements{Signer: true}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FromEnviron(tc.env, tc.req)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertProblem(t, err, tc.want)
		})
	}
}

func assertProblem(t *testing.T, err error, variable string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a problem with %s, got none", variable)
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("error does not wrap ErrInvalidConfig: %v", err)
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("not a *ValidationError: %T", err)
	}
	for _, p := range ve.Problems {
		if p.Var == variable {
			return
		}
	}
	t.Fatalf("no problem for %s in: %v", variable, err)
}

func TestValidationProblems(t *testing.T) {
	cases := []struct {
		name string
		set  string
		want string
	}{
		{"mainnet name", EnvNetwork + "=mainnet", EnvNetwork},
		{"pubnet name", EnvNetwork + "=PUBNET", EnvNetwork},
		{"network bad chars", EnvNetwork + "=Test Net!", EnvNetwork},
		{"public passphrase", EnvNetworkPassphrase + "=" + PublicPassphrase, EnvNetworkPassphrase},
		{"passphrase mismatches testnet", EnvNetworkPassphrase + "=Some Other Network", EnvNetworkPassphrase},
		{"rpc plain http remote", EnvRPCURL + "=http://rpc.example.test", EnvRPCURL},
		{"rpc ftp", EnvRPCURL + "=ftp://rpc.example.test", EnvRPCURL},
		{"rpc no host", EnvRPCURL + "=https:///path", EnvRPCURL},
		{"rpc userinfo", EnvRPCURL + "=https://user:pw@rpc.example.test", EnvRPCURL},
		{"rpc garbage", EnvRPCURL + "=%%%", EnvRPCURL},
		{"db wrong scheme", EnvDatabaseURL + "=mysql://u@h/db", EnvDatabaseURL},
		{"db no database name", EnvDatabaseURL + "=postgres://u@h:5432", EnvDatabaseURL},
		{"redis wrong scheme", EnvRedisURL + "=http://h:6379", EnvRedisURL},
		{"listen no port", EnvAPIListenAddr + "=127.0.0.1", EnvAPIListenAddr},
		{"listen bad port", EnvAPIListenAddr + "=127.0.0.1:99999", EnvAPIListenAddr},
		{"listen port zero", EnvAPIListenAddr + "=127.0.0.1:0", EnvAPIListenAddr},
		{"duration garbage", EnvRPCTimeout + "=fast", EnvRPCTimeout},
		{"duration too small", EnvRPCTimeout + "=1ms", EnvRPCTimeout},
		{"duration too large", EnvTxTTL + "=48h", EnvTxTTL},
		{"duration negative", EnvConfirmDeadline + "=-5s", EnvConfirmDeadline},
		{"fee margin not int", EnvFeeMarginPercent + "=fifteen", EnvFeeMarginPercent},
		{"fee margin negative", EnvFeeMarginPercent + "=-1", EnvFeeMarginPercent},
		{"fee margin above 100", EnvFeeMarginPercent + "=101", EnvFeeMarginPercent},
		{"retry attempts zero", EnvRetryMaxAttempts + "=0", EnvRetryMaxAttempts},
		{"retry multiplier NaN", EnvRetryMultiplier + "=NaN", EnvRetryMultiplier},
		{"retry multiplier below 1", EnvRetryMultiplier + "=0.5", EnvRetryMultiplier},
		{"retry jitter above 1", EnvRetryJitter + "=1.5", EnvRetryJitter},
		{"retry max below initial", EnvRetryMax + "=1ms", EnvRetryMax},
		{"breaker threshold zero", EnvBreakerFailures + "=0", EnvBreakerFailures},
		{"signer env is not a name", EnvSignerKeyEnv + "=not a name", EnvSignerKeyEnv},
		{"log level", EnvLogLevel + "=verbose", EnvLogLevel},
		{"log format", EnvLogFormat + "=xml", EnvLogFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := append(append([]string(nil), baseEnv()...), tc.set)
			_, err := FromEnviron(env, Requirements{Database: true})
			if tc.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			assertProblem(t, err, tc.want)
		})
	}

	t.Run("signer file and env together", func(t *testing.T) {
		_, err := FromEnviron(append(baseEnv(), EnvSignerKeyFile+"=/x", EnvSignerKeyEnv+"=Y"), Requirements{})
		assertProblem(t, err, EnvSignerKeyFile)
	})

	t.Run("all problems are reported at once, sorted", func(t *testing.T) {
		_, err := FromEnviron([]string{EnvNetwork + "=mainnet", EnvTxTTL + "=1h", EnvFeeMarginPercent + "=x"}, Requirements{Database: true})
		var ve *ValidationError
		if !errors.As(err, &ve) || len(ve.Problems) < 4 {
			t.Fatalf("want >= 4 problems, got %v", err)
		}
		for i := 1; i < len(ve.Problems); i++ {
			if ve.Problems[i-1].Var > ve.Problems[i].Var {
				t.Errorf("problems not sorted: %v", ve.Problems)
			}
		}
	})
}

func TestUnknownVariables(t *testing.T) {
	t.Run("typo is a warning", func(t *testing.T) {
		c := mustLoad(t, append(baseEnv(), "CONTRACTOPS_FEE_MARGN_PERCENT=20"), Requirements{})
		if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "CONTRACTOPS_FEE_MARGN_PERCENT") {
			t.Errorf("warnings = %v", c.Warnings)
		}
		if strings.Contains(c.Warnings[0], "20") {
			t.Errorf("warning echoes the value: %v", c.Warnings)
		}
	})
	t.Run("variables of other projects are ignored", func(t *testing.T) {
		c := mustLoad(t, append(baseEnv(), "PATH=/usr/bin", "HOME=/root"), Requirements{})
		if len(c.Warnings) != 0 {
			t.Errorf("warnings = %v", c.Warnings)
		}
	})
	for _, name := range []string{"CONTRACTOPS_SIGNER_SECRET", "CONTRACTOPS_SIGNER_SEED", "CONTRACTOPS_SIGNER_KEY", "CONTRACTOPS_PRIVATE_KEY", "CONTRACTOPS_STELLAR_SEED"} {
		t.Run("literal key variable refused: "+name, func(t *testing.T) {
			_, err := FromEnviron(append(baseEnv(), name+"="+keySecret), Requirements{})
			assertProblem(t, err, name)
			if strings.Contains(err.Error(), keySecret) {
				t.Errorf("error leaks the key: %v", err)
			}
		})
	}
	t.Run("wide listen address warns", func(t *testing.T) {
		c := mustLoad(t, append(baseEnv(), EnvAPIListenAddr+"=0.0.0.0:8080"), Requirements{})
		if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], EnvAPIListenAddr) {
			t.Errorf("warnings = %v", c.Warnings)
		}
	})
}

func TestLoopbackHTTPAllowedForRPC(t *testing.T) {
	for _, u := range []string{"http://localhost:8000", "http://127.0.0.1:8000/rpc", "http://[::1]:8000"} {
		mustLoad(t, []string{EnvRPCURL + "=" + u}, Requirements{})
	}
}

// ---------------------------------------------------------------------------
// Redaction
// ---------------------------------------------------------------------------

func fullConfig(t *testing.T) *Config {
	t.Helper()
	return mustLoad(t, append(baseEnv(), EnvSignerKeyFile+"=/run/secrets/signer"), Requirements{Database: true, Signer: true})
}

func assertNoSecrets(t *testing.T, what, text string) {
	t.Helper()
	for _, s := range allSecrets {
		if strings.Contains(text, s) {
			t.Errorf("%s leaks %q:\n%s", what, s, text)
		}
	}
}

func TestRedactionEveryPrintingPath(t *testing.T) {
	c := fullConfig(t)

	outputs := map[string]string{
		"Sprint(cfg)":             fmt.Sprint(*c),
		"Sprint(&cfg)":            fmt.Sprint(c),
		"%v":                      fmt.Sprintf("%v", *c),
		"%+v":                     fmt.Sprintf("%+v", *c),
		"%#v":                     fmt.Sprintf("%#v", *c),
		"%s":                      fmt.Sprintf("%s", *c),
		"%q":                      fmt.Sprintf("%q", *c),
		"%v pointer":              fmt.Sprintf("%v", c),
		"%+v pointer":             fmt.Sprintf("%+v", c),
		"%#v pointer":             fmt.Sprintf("%#v", c),
		"String()":                c.String(),
		"%v of Database":          fmt.Sprintf("%v", c.Database),
		"%+v of Database":         fmt.Sprintf("%+v", c.Database),
		"%#v of Database":         fmt.Sprintf("%#v", c.Database),
		"%v of Network":           fmt.Sprintf("%v", c.Network),
		"%+v of Network":          fmt.Sprintf("%+v", c.Network),
		"%#v of Network":          fmt.Sprintf("%#v", c.Network),
		"%v of Redis":             fmt.Sprintf("%+v", c.Redis),
		"%x of SecretURL":         fmt.Sprintf("%x", c.Database.URL),
		"%d of SecretURL":         fmt.Sprintf("%d", c.Database.URL),
		"%v of []SecretURL":       fmt.Sprintf("%v", []SecretURL{c.Database.URL, c.Redis.URL}),
		"%v of map":               fmt.Sprintf("%v", map[string]SecretURL{"db": c.Database.URL}),
		"%v of struct{SecretURL}": fmt.Sprintf("%+v", struct{ U SecretURL }{c.Database.URL}),
		"SecretURL.String":        c.Database.URL.String() + c.Redis.URL.String() + c.Network.RPCURL.String(),
		"SecretURL.GoString":      c.Database.URL.GoString(),
	}
	for name, out := range outputs {
		assertNoSecrets(t, name, out)
	}

	// JSON, whole config and parts.
	for name, v := range map[string]any{"cfg": *c, "&cfg": c, "database": c.Database, "network": c.Network, "url": c.Database.URL} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json %s: %v", name, err)
		}
		assertNoSecrets(t, "json "+name, string(b))
	}
	b, _ := json.MarshalIndent(c, "", " ")
	assertNoSecrets(t, "json indent", string(b))
	txt, _ := c.Database.URL.MarshalText()
	assertNoSecrets(t, "MarshalText", string(txt))

	// slog, text and JSON handlers, as a value and as an attr.
	for name, h := range map[string]func(*bytes.Buffer) slog.Handler{
		"slog text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
		"slog json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
	} {
		var buf bytes.Buffer
		lg := slog.New(h(&buf))
		lg.Info("loaded", "config", *c, "db", c.Database.URL, "rpc", c.Network.RPCURL, "any", c, "net", c.Network, "dbcfg", c.Database)
		lg.With("config", c).Info("again")
		assertNoSecrets(t, name, buf.String())
	}
}

func TestRedactedFormKeepsOnlyHost(t *testing.T) {
	cases := map[string]string{
		"postgres://ops:" + dbSecret + "@db.internal:5432/contractops?sslmode=disable": "postgres://db.internal:5432/" + redacted,
		"redis://:" + redisSecret + "@cache.internal:6379/0":                           "redis://cache.internal:6379/" + redacted,
		"https://rpc.example.test/v1/" + rpcSecret:                                     "https://rpc.example.test/" + redacted,
		"https://soroban-testnet.stellar.org":                                          "https://soroban-testnet.stellar.org",
		"https://soroban-testnet.stellar.org/":                                         "https://soroban-testnet.stellar.org",
		"https://rpc.example.test?apikey=" + rpcSecret:                                 "https://rpc.example.test/" + redacted,
		"": "<unset>",
		"not a url with " + rpcSecret + " inside": redacted,
	}
	for raw, want := range cases {
		got := NewSecretURL(raw).String()
		if got != want {
			t.Errorf("String(%q) = %q, want %q", raw, got, want)
		}
		assertNoSecrets(t, "redacted form", got)
	}
}

func TestSummaryShowsSafeFacts(t *testing.T) {
	s := fullConfig(t).String()
	for _, want := range []string{"network=testnet", "fee_margin_percent=15", "signer_source=file:/run/secrets/signer",
		"database_url=postgres://db.internal:5432/" + redacted, "tx_ttl=1m0s", "confirm_deadline=1m30s"} {
		if !strings.Contains(s, want) {
			t.Errorf("summary missing %q:\n%s", want, s)
		}
	}
}

func TestErrorsNeverEchoValues(t *testing.T) {
	// Put a distinctive marker into the value of every variable, in a way that
	// is invalid for it, and make sure no error mentions it.
	const marker = "LEAKMARK-8d41"
	vars := []string{EnvNetwork, EnvNetworkPassphrase, EnvRPCURL, EnvRPCTimeout, EnvArtifactsPath, EnvWatchDebounce,
		EnvWatchPollInterval, EnvDatabaseURL, EnvRedisURL, EnvAPIListenAddr, EnvHTTPReadHeaderTMO, EnvHTTPReadTimeout,
		EnvHTTPWriteTimeout, EnvShutdownTimeout, EnvFeeMarginPercent, EnvTxTTL, EnvConfirmDeadline, EnvMaxSendAttempts,
		EnvRetryMaxAttempts, EnvRetryInitial, EnvRetryMax, EnvRetryMultiplier, EnvRetryJitter, EnvRetryOverall,
		EnvBreakerFailures, EnvBreakerWindow, EnvBreakerOpenTimeout, EnvBreakerHalfOpen, EnvSignerKeyEnv, EnvLogLevel, EnvLogFormat}
	env := make([]string, 0, len(vars)+2)
	for _, v := range vars {
		env = append(env, v+"="+marker+" "+dbSecret)
	}
	env = append(env, "CONTRACTOPS_SIGNER_SEED="+marker)
	_, err := FromEnviron(env, Requirements{Database: true, Signer: true})
	if err == nil {
		t.Fatal("expected errors")
	}
	if strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), dbSecret) {
		t.Fatalf("error echoes a value:\n%s", err)
	}
	var ve *ValidationError
	errors.As(err, &ve)
	if len(ve.Problems) < len(vars)-3 {
		t.Errorf("expected nearly one problem per variable, got %d", len(ve.Problems))
	}
}

// ---------------------------------------------------------------------------
// Signer source
// ---------------------------------------------------------------------------

func TestSignerSourceIsALocationNotAValue(t *testing.T) {
	c := mustLoad(t, append(baseEnv(), EnvSignerKeyEnv+"=OPS_SIGNER_SEED"), Requirements{Signer: true})
	if c.Signer.KeyEnv != "OPS_SIGNER_SEED" || c.Signer.KeyFile != "" {
		t.Fatalf("signer = %+v", c.Signer)
	}
	if got := c.Signer.String(); got != "env:OPS_SIGNER_SEED" {
		t.Errorf("String = %q", got)
	}
	// Even if the key variable is present in the process environment, Config does not hold it.
	env := append(baseEnv(), EnvSignerKeyEnv+"=OPS_SIGNER_SEED", "OPS_SIGNER_SEED="+keySecret)
	c = mustLoad(t, env, Requirements{Signer: true})
	assertNoSecrets(t, "config with key in environ", fmt.Sprintf("%v %+v %#v", *c, *c, *c))
	b, _ := json.Marshal(c)
	assertNoSecrets(t, "json", string(b))
	if strings.Contains(fmt.Sprintf("%+v", *c), keySecret) {
		t.Error("Config holds the key value")
	}
}

func writeKey(t *testing.T, mode os.FileMode, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "signer.key")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSignerLoadFromFile(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("ok, trims whitespace, redacted", func(t *testing.T) {
		p := writeKey(t, 0o600, keySecret+"\n")
		sec, err := SignerSource{KeyFile: p}.Load(noEnv)
		if err != nil {
			t.Fatal(err)
		}
		if string(sec.Reveal()) != keySecret {
			t.Error("Reveal did not return the trimmed key")
		}
		if sec.Len() != len(keySecret) {
			t.Errorf("Len = %d", sec.Len())
		}
		out := fmt.Sprintf("%v|%+v|%#v|%s|%q|%x|%d", sec, sec, sec, sec, sec, sec, sec)
		out += sec.String() + sec.GoString()
		b, _ := json.Marshal(struct{ K Secret }{sec})
		out += string(b)
		var buf bytes.Buffer
		slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "key", sec)
		out += buf.String()
		assertNoSecrets(t, "Secret", out)
		sec.Zero()
		if bytes.Contains(sec.Reveal(), []byte("SXXX")) {
			t.Error("Zero did not wipe")
		}
	})
	t.Run("0400 is fine", func(t *testing.T) {
		if _, err := (SignerSource{KeyFile: writeKey(t, 0o400, keySecret)}).Load(noEnv); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("group readable refused", func(t *testing.T) {
		_, err := SignerSource{KeyFile: writeKey(t, 0o640, keySecret)}.Load(noEnv)
		if err == nil || !strings.Contains(err.Error(), "accessible by group or others") {
			t.Fatalf("err = %v", err)
		}
		assertNoSecrets(t, "error", err.Error())
	})
	t.Run("world readable refused", func(t *testing.T) {
		if _, err := (SignerSource{KeyFile: writeKey(t, 0o644, keySecret)}).Load(noEnv); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("missing file", func(t *testing.T) {
		_, err := SignerSource{KeyFile: filepath.Join(t.TempDir(), "nope")}.Load(noEnv)
		if err == nil || !strings.Contains(err.Error(), "does not exist") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("directory", func(t *testing.T) {
		if _, err := (SignerSource{KeyFile: t.TempDir()}).Load(noEnv); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("empty file", func(t *testing.T) {
		if _, err := (SignerSource{KeyFile: writeKey(t, 0o600, " \n")}).Load(noEnv); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("oversized file", func(t *testing.T) {
		if _, err := (SignerSource{KeyFile: writeKey(t, 0o600, strings.Repeat("A", maxSecretFile+1))}).Load(noEnv); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("no source", func(t *testing.T) {
		if _, err := (SignerSource{}).Load(noEnv); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestSignerLoadFromEnv(t *testing.T) {
	lookup := func(m map[string]string) func(string) (string, bool) {
		return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
	}
	t.Run("ok", func(t *testing.T) {
		sec, err := SignerSource{KeyEnv: "K"}.Load(lookup(map[string]string{"K": " " + keySecret + " "}))
		if err != nil || string(sec.Reveal()) != keySecret {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("unset", func(t *testing.T) {
		_, err := SignerSource{KeyEnv: "K"}.Load(lookup(nil))
		if err == nil || !strings.Contains(err.Error(), "K is not set") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("blank", func(t *testing.T) {
		if _, err := (SignerSource{KeyEnv: "K"}).Load(lookup(map[string]string{"K": "  "})); err == nil {
			t.Fatal("expected error")
		}
	})
}

// ---------------------------------------------------------------------------
// Fee margin
// ---------------------------------------------------------------------------

func TestWithFeeMargin(t *testing.T) {
	cases := []struct {
		pct  int
		fee  int64
		want int64
	}{
		{15, 100, 115},
		{15, 1000, 1150},
		{15, 1, 2}, // 1.15 rounds up
		{15, 7, 9}, // 8.05 rounds up
		{15, 0, 0},
		{15, -5, -5}, // nonsense in, unchanged out
		{0, 12345, 12345},
		{100, 12345, 24690},
		{15, math.MaxInt64, math.MaxInt64}, // saturates
		{15, math.MaxInt64 - 1, math.MaxInt64},
		{15, 123456789, 141975308}, // 123456789*1.15 = 141975357.35 -> ceil (141975307.35)
	}
	for _, tc := range cases {
		got := ExecutionConfig{FeeMarginPercent: tc.pct}.WithFeeMargin(tc.fee)
		if got != tc.want {
			t.Errorf("WithFeeMargin(pct=%d, fee=%d) = %d, want %d", tc.pct, tc.fee, got, tc.want)
		}
	}
}

func TestFromEnvironIgnoresMalformedEntries(t *testing.T) {
	mustLoad(t, []string{"NOEQUALSIGN", "=novar", EnvNetwork + "=testnet"}, Requirements{})
}

func TestAPIClientsFileAndWorkerSettings(t *testing.T) {
	// The API cannot start without a clients file; the worker does not need one.
	if _, err := FromEnviron(baseEnv(), Requirements{Database: true, APIClients: true}); err == nil ||
		!strings.Contains(err.Error(), EnvAPIClientsFile) {
		t.Fatalf("err = %v", err)
	}
	c := mustLoad(t, append(baseEnv(), EnvAPIClientsFile+"=/run/secrets/clients.json", EnvMaxFeeStroops+"=2500000",
		EnvWorkerID+"=worker-a.1", EnvSignerKeyRef+"=ops-key"), Requirements{Database: true, APIClients: true})
	if c.API.ClientsFile != "/run/secrets/clients.json" || c.Execution.MaxFeeStroops != 2_500_000 ||
		c.Execution.WorkerID != "worker-a.1" || c.Signer.KeyRef != "ops-key" {
		t.Fatalf("loaded = %+v / %+v / %+v", c.API, c.Execution, c.Signer)
	}
	if d := mustLoad(t, baseEnv(), Requirements{Database: true}); d.Signer.KeyRef != "service" || d.Execution.MaxFeeStroops != 10_000_000 {
		t.Fatalf("defaults = %q / %d", d.Signer.KeyRef, d.Execution.MaxFeeStroops)
	}
	for name, env := range map[string][]string{
		"key ref that is a seed": {EnvSignerKeyRef + "=SXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"},
		"worker id with spaces":  {EnvWorkerID + "=bad id"},
		"fee cap too small":      {EnvMaxFeeStroops + "=1"},
		"fee cap absurd":         {EnvMaxFeeStroops + "=999999999999"},
	} {
		if _, err := FromEnviron(append(baseEnv(), env...), Requirements{Database: true}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// The key ref error must not echo the offending value.
	_, err := FromEnviron(append(baseEnv(), EnvSignerKeyRef+"=SXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXXX"), Requirements{})
	if err == nil || strings.Contains(err.Error(), "SXXXX") {
		t.Fatalf("err = %v", err)
	}
}
