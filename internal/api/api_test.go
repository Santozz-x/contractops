package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"contractops/internal/api"
	"contractops/internal/clock"
	"contractops/internal/contracts/registry"
	"contractops/internal/execution/intake"
	"contractops/internal/execution/operation"
	"contractops/internal/storage"
	"contractops/internal/testutil/opfix"
)

const (
	acct = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
	seed = "SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY"
)

var goodArgs = `[{"type":"address","value":"` + acct + `"},{"type":"i128","value":"1000000"}]`

// pg-backed registry for the tests: the real view of the real database.
type dbRegistry struct{ f *opfix.Fixture }

func (r dbRegistry) Current() *registry.View {
	v, _ := r.f.DB.Repos().Deployments().LoadActive(context.Background())
	return &v
}
func (r dbRegistry) Resolve(_ context.Context, n, name string) (registry.Deployment, error) {
	d, ok := r.Current().Lookup(n, name)
	if !ok {
		return registry.Deployment{}, registry.ErrNotRegistered
	}
	return d, nil
}
func (r dbRegistry) History(ctx context.Context, n, name string) ([]registry.Deployment, error) {
	return r.f.DB.Repos().Deployments().History(ctx, n, name)
}
func (r dbRegistry) Loaded() bool { return true }

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type rig struct {
	t         *testing.T
	f         *opfix.Fixture
	srv       *api.Server
	h         http.Handler
	clk       *clock.Fake
	logs      *syncBuf
	tokenA    string
	tokenB    string
	tokenAd   string
	tokenSlow string
	ping      func(context.Context) error
}

func newRig(t *testing.T) *rig {
	t.Helper()
	f := opfix.New(t)
	r := &rig{t: t, f: f, clk: clock.NewFake(time.Now()), logs: &syncBuf{}}
	tA, hA, _ := api.NewToken()
	tB, hB, _ := api.NewToken()
	tAd, hAd, _ := api.NewToken()
	tS, hS, _ := api.NewToken()
	r.tokenA, r.tokenB, r.tokenAd, r.tokenSlow = tA, tB, tAd, tS
	clients := fmt.Sprintf(`{"clients":[
	 {"id":"agent-a","token_sha256":%q,"key_ref":"service","allow":[{"contract":"payment_vault","methods":["deposit","withdraw"]},{"contract":"ghost","methods":["boo"]}],"rate_per_minute":6000,"burst":1000},
	 {"id":"agent-b","token_sha256":%q,"key_ref":"service","allow":[{"contract":"payment_vault","methods":["deposit"]}]},
	 {"id":"slow","token_sha256":%q,"key_ref":"service","allow":[{"contract":"payment_vault","methods":["deposit"]}],"rate_per_minute":60,"burst":3},
	 {"id":"ops","token_sha256":%q,"key_ref":"service","admin":true,"allow":[{"contract":"payment_vault","methods":["deposit"]}]}]}`, hA, hB, hS, hAd)
	cs, err := api.ParseClients([]byte(clients))
	if err != nil {
		t.Fatal(err)
	}
	r.ping = func(context.Context) error { return nil }
	srv, err := api.New(api.Deps{UoW: f.DB, Registry: dbRegistry{f}, Intake: intake.New(f.DB), Clients: cs, Clock: r.clk,
		Log: slog.New(slog.NewJSONHandler(r.logs, nil)), Network: "testnet", Version: "test",
		Ping: func(ctx context.Context) error { return r.ping(ctx) }})
	if err != nil {
		t.Fatal(err)
	}
	r.srv, r.h = srv, srv.Handler()
	return r
}

type resp struct {
	*httptest.ResponseRecorder
}

func (r *rig) do(method, path, token, body string, hdr ...string) resp {
	r.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.RemoteAddr = "192.0.2.10:4000"
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i+1] == "-" {
			req.Header.Del(hdr[i])
		} else {
			req.Header.Set(hdr[i], hdr[i+1])
		}
	}
	w := httptest.NewRecorder()
	r.h.ServeHTTP(w, req)
	return resp{w}
}

func (w resp) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body is not JSON: %q", w.Body.String())
	}
	return m
}

func (w resp) errCode(t *testing.T) string {
	t.Helper()
	e, _ := w.json(t)["error"].(map[string]any)
	if e == nil {
		t.Fatalf("not an error envelope: %s", w.Body.String())
	}
	if e["correlation_id"] == "" || e["message"] == "" {
		t.Fatalf("incomplete envelope: %s", w.Body.String())
	}
	return e["code"].(string)
}

func create(r *rig, token, key, body string) resp {
	return r.do("POST", "/api/v1/operations", token, body, "Idempotency-Key", key)
}

func okBody(method string) string {
	return `{"contract":"payment_vault","method":"` + method + `","args":` + goodArgs + `}`
}

// ---- authentication, correlation, limits ------------------------------------

func TestAuthentication(t *testing.T) {
	r := newRig(t)
	for name, c := range map[string]struct{ hdr, val string }{
		"no header":      {"Authorization", "-"},
		"wrong scheme":   {"Authorization", "Basic abc"},
		"empty bearer":   {"Authorization", "Bearer "},
		"unknown token":  {"Authorization", "Bearer ctk_notatoken"},
		"token + spaces": {"Authorization", "Bearer " + r.tokenA + " extra"},
	} {
		w := r.do("GET", "/api/v1/contracts", "", "", c.hdr, c.val)
		if w.Code != 401 || w.Header().Get("WWW-Authenticate") == "" || w.errCode(t) != "unauthorized" {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	if w := r.do("GET", "/api/v1/contracts", r.tokenA, ""); w.Code != 200 {
		t.Fatalf("valid token: %d %s", w.Code, w.Body.String())
	}
	// Public routes need no token.
	for _, p := range []string{"/api/v1/health", "/api/v1/openapi.json"} {
		if w := r.do("GET", p, "", ""); w.Code != 200 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

func TestTokensNeverAppearInLogsOrResponses(t *testing.T) {
	r := newRig(t)
	r.do("GET", "/api/v1/contracts?x=secret-in-query", r.tokenA, "")
	bad := r.do("GET", "/api/v1/contracts", "ctk_wrongtoken_value", "")
	create(r, r.tokenA, "k-log-1", okBody("deposit"))
	logs := r.logs.String()
	for _, secret := range []string{r.tokenA, r.tokenB, "ctk_wrongtoken_value", "secret-in-query", acct} {
		if strings.Contains(logs, secret) || strings.Contains(bad.Body.String(), secret) {
			t.Fatalf("%q leaked into logs or an error body", secret)
		}
	}
	if !strings.Contains(logs, `"principal":"agent-a"`) || !strings.Contains(logs, `"route":"/api/v1/operations"`) {
		t.Fatalf("access log lacks principal/route: %s", logs)
	}
}

func TestCorrelationID(t *testing.T) {
	r := newRig(t)
	w := r.do("GET", "/api/v1/health", "", "", "X-Correlation-Id", "trace-12345678")
	if w.Header().Get("X-Correlation-Id") != "trace-12345678" {
		t.Fatalf("not echoed: %q", w.Header().Get("X-Correlation-Id"))
	}
	w = r.do("GET", "/api/v1/health", "", "", "X-Correlation-Id", "bad id\r\nX-Evil: 1")
	if id := w.Header().Get("X-Correlation-Id"); len(id) < 8 || strings.ContainsAny(id, " \r\n") || w.Header().Get("X-Evil") != "" {
		t.Fatalf("unsafe correlation id accepted: %q", id)
	}
	e := r.do("GET", "/api/v1/contracts", "", "")
	body := e.json(t)["error"].(map[string]any)
	if body["correlation_id"] != e.Header().Get("X-Correlation-Id") {
		t.Fatal("error body and header disagree on the correlation id")
	}
}

func TestRateLimitPerClientAndOnFailedLogins(t *testing.T) {
	r := newRig(t)
	for i := 0; i < 3; i++ { // "slow" has burst 3
		if w := r.do("GET", "/api/v1/contracts", r.tokenSlow, ""); w.Code != 200 {
			t.Fatalf("call %d: %d", i, w.Code)
		}
	}
	w := r.do("GET", "/api/v1/contracts", r.tokenSlow, "")
	if w.Code != 429 || w.Header().Get("Retry-After") == "" || w.errCode(t) != "rate_limited" {
		t.Fatalf("limit: %d %s", w.Code, w.Body.String())
	}
	if r.do("GET", "/api/v1/contracts", r.tokenB, "").Code != 200 {
		t.Fatal("one client's limit affected another")
	}
	r.clk.Advance(2 * time.Second)
	if r.do("GET", "/api/v1/contracts", r.tokenSlow, "").Code != 200 {
		t.Fatal("bucket did not refill")
	}
	// Guessing tokens is rationed per source address.
	got429 := false
	for i := 0; i < 40; i++ {
		if r.do("GET", "/api/v1/contracts", fmt.Sprintf("ctk_guess%d", i), "").Code == 429 {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("unlimited failed authentications")
	}
}

func TestUniformErrorsForUnknownRoutesAndMethods(t *testing.T) {
	r := newRig(t)
	if w := r.do("GET", "/nope", "", ""); w.Code != 404 || w.errCode(t) != "not_found" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if w := r.do("DELETE", "/api/v1/health", "", ""); w.Code != 405 || w.errCode(t) != "method_not_allowed" {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestSecurityHeaders(t *testing.T) {
	r := newRig(t)
	h := r.do("GET", "/api/v1/health", "", "").Header()
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Security-Policy") == "" {
		t.Fatalf("headers = %v", h)
	}
}

// ---- creating operations ----------------------------------------------------

func TestCreateOperationAcceptedThenReplayed(t *testing.T) {
	r := newRig(t)
	w := create(r, r.tokenA, "key-0001", okBody("deposit"))
	if w.Code != 202 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	op := w.json(t)
	id, _ := op["id"].(string)
	if op["state"] != "RECEIVED" || op["terminal"] != false || w.Header().Get("Location") != "/api/v1/operations/"+id ||
		op["contract"] != "payment_vault" || op["pinned"] != nil || op["transaction"] != nil {
		t.Fatalf("body = %s", w.Body.String())
	}
	// Same request, reformatted JSON: the same operation, 200, flagged as a replay.
	again := create(r, r.tokenA, "key-0001", `{ "method":"deposit", "args": `+goodArgs+`, "contract":"payment_vault" }`)
	if again.Code != 200 || again.Header().Get("Idempotent-Replayed") != "true" || again.json(t)["id"] != id {
		t.Fatalf("replay: %d %s", again.Code, again.Body.String())
	}
	// Same key, another request.
	other := create(r, r.tokenA, "key-0001", `{"contract":"payment_vault","method":"deposit","args":[{"type":"i128","value":"7"}]}`)
	if other.Code != 422 || other.errCode(t) != "idempotency_key_reused" {
		t.Fatalf("reuse: %d %s", other.Code, other.Body.String())
	}
	// Keys are per client.
	if b := create(r, r.tokenB, "key-0001", okBody("deposit")); b.Code != 202 || b.json(t)["id"] == id {
		t.Fatalf("another client with the same key: %d", b.Code)
	}
	var n int
	r.f.DB.Pool().QueryRow(context.Background(), `SELECT count(*) FROM operations`).Scan(&n)
	if n != 2 {
		t.Fatalf("%d operations", n)
	}
	ops, _ := r.f.Ops().Get(context.Background(), id)
	if string(ops.KeyRef) != "service" || ops.Principal != "agent-a" {
		t.Fatalf("stored principal/key = %q/%q: the server must decide them", ops.Principal, ops.KeyRef)
	}
}

func TestCreateOperationRejections(t *testing.T) {
	r := newRig(t)
	big := `{"contract":"payment_vault","method":"deposit","args":[{"type":"string","value":"` + strings.Repeat("x", 70<<10) + `"}]}`
	cases := []struct {
		name   string
		token  string
		hdr    []string
		body   string
		status int
		code   string
	}{
		{"no idempotency key", r.tokenA, []string{"Idempotency-Key", "-"}, okBody("deposit"), 400, "idempotency_key_required"},
		{"bad idempotency key", r.tokenA, []string{"Idempotency-Key", "has space"}, okBody("deposit"), 400, "idempotency_key_invalid"},
		{"wrong content type", r.tokenA, []string{"Idempotency-Key", "k-ct", "Content-Type", "text/plain"}, okBody("deposit"), 415, "unsupported_media_type"},
		{"not json", r.tokenA, []string{"Idempotency-Key", "k-nj"}, `{nope`, 400, "invalid_json"},
		{"unknown field", r.tokenA, []string{"Idempotency-Key", "k-uf"}, `{"contract":"payment_vault","method":"deposit","key_ref":"admin"}`, 400, "invalid_json"},
		{"two documents", r.tokenA, []string{"Idempotency-Key", "k-2d"}, okBody("deposit") + okBody("deposit"), 400, "invalid_json"},
		{"body too large", r.tokenA, []string{"Idempotency-Key", "k-big"}, big, 413, "body_too_large"},
		{"other network", r.tokenA, []string{"Idempotency-Key", "k-net"}, `{"network":"mainnet","contract":"payment_vault","method":"deposit"}`, 422, "unsupported_network"},
		{"method not in allowlist", r.tokenA, []string{"Idempotency-Key", "k-ma"}, okBody("upgrade"), 403, "method_not_allowed"},
		{"contract not in allowlist", r.tokenA, []string{"Idempotency-Key", "k-ca"}, `{"contract":"other","method":"deposit"}`, 403, "method_not_allowed"},
		{"allowed but unregistered contract", r.tokenA, []string{"Idempotency-Key", "k-uc"}, `{"contract":"ghost","method":"boo"}`, 404, "contract_not_found"},
		{"other client's method", r.tokenB, []string{"Idempotency-Key", "k-bw"}, okBody("withdraw"), 403, "method_not_allowed"},
		{"bad contract name", r.tokenA, []string{"Idempotency-Key", "k-bn"}, `{"contract":"../etc","method":"deposit"}`, 422, "invalid_request"},
		{"bad args type", r.tokenA, []string{"Idempotency-Key", "k-ba"}, `{"contract":"payment_vault","method":"deposit","args":[{"type":"i128","value":"abc"}]}`, 422, "invalid_args"},
		{"args not an array", r.tokenA, []string{"Idempotency-Key", "k-an"}, `{"contract":"payment_vault","method":"deposit","args":{"a":1}}`, 422, "invalid_args"},
	}
	for _, c := range cases {
		w := r.do("POST", "/api/v1/operations", c.token, c.body, append([]string{"Idempotency-Key", "-"}, c.hdr...)...)
		if w.Code != c.status || w.errCode(t) != c.code {
			t.Errorf("%s: got %d %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.code)
		}
	}
	var n int
	r.f.DB.Pool().QueryRow(context.Background(), `SELECT count(*) FROM operations`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d operations were created by rejected requests", n)
	}
}

func TestArgumentValuesAreNeverEchoedBack(t *testing.T) {
	r := newRig(t)
	w := create(r, r.tokenA, "k-secret", `{"contract":"payment_vault","method":"deposit","args":[{"type":"address","value":"`+seed+`"}]}`)
	if w.Code != 422 || strings.Contains(w.Body.String(), seed) || strings.Contains(r.logs.String(), seed) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestACallerCannotChooseTheSigningKey(t *testing.T) {
	r := newRig(t)
	for _, f := range []string{"key_ref", "keyRef", "signer", "source_account", "principal"} {
		w := create(r, r.tokenA, "k-"+f, `{"contract":"payment_vault","method":"deposit","`+f+`":"admin"}`)
		if w.Code != 400 {
			t.Errorf("field %q accepted: %d", f, w.Code)
		}
	}
}

// ---- reading operations -----------------------------------------------------

func TestOperationsAreVisibleOnlyToTheirOwner(t *testing.T) {
	r := newRig(t)
	id := create(r, r.tokenA, "key-owner", okBody("deposit")).json(t)["id"].(string)
	for _, p := range []string{"/api/v1/operations/" + id, "/api/v1/operations/" + id + "/events"} {
		if w := r.do("GET", p, r.tokenA, ""); w.Code != 200 {
			t.Errorf("owner %s: %d", p, w.Code)
		}
		w := r.do("GET", p, r.tokenB, "")
		if w.Code != 404 || w.errCode(t) != "operation_not_found" {
			t.Errorf("stranger %s: %d %s", p, w.Code, w.Body.String())
		}
		// "Not yours" and "does not exist" look identical.
		other := strings.Replace(p, id, "00000000-0000-4000-8000-000000000000", 1)
		if x := r.do("GET", other, r.tokenB, ""); x.Code != 404 || x.Body.String() != strings.ReplaceAll(w.Body.String(), w.Header().Get("X-Correlation-Id"), x.Header().Get("X-Correlation-Id")) {
			t.Errorf("existence leaks through the answer: %q vs %q", x.Body.String(), w.Body.String())
		}
	}
	if w := r.do("GET", "/api/v1/operations/not-a-uuid", r.tokenA, ""); w.Code != 404 {
		t.Errorf("malformed id: %d", w.Code)
	}
	list := r.do("GET", "/api/v1/operations", r.tokenB, "").json(t)["operations"].([]any)
	if len(list) != 0 {
		t.Fatalf("client B lists %d operations of client A", len(list))
	}
	list = r.do("GET", "/api/v1/operations?limit=5&state=received", r.tokenA, "").json(t)["operations"].([]any)
	if len(list) != 1 {
		t.Fatalf("client A lists %d operations", len(list))
	}
	for _, q := range []string{"limit=0", "limit=1000", "limit=x", "state=bogus"} {
		if w := r.do("GET", "/api/v1/operations?"+q, r.tokenA, ""); w.Code != 400 || w.errCode(t) != "invalid_query" {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}

func TestOperationViewFollowsTheLifecycleAndExposesWhatMatters(t *testing.T) {
	r := newRig(t)
	id := create(r, r.tokenA, "key-life", okBody("deposit")).json(t)["id"].(string)
	hash := strings.Repeat("ab", 32)
	mv := func(from, to operation.State, d operation.Data) {
		t.Helper()
		if err := r.f.Ops().Transition(context.Background(), id, from, to, d); err != nil {
			t.Fatal(err)
		}
	}
	mv(operation.Received, operation.Validating, operation.Data{Actor: "w", ReasonCode: "CLAIMED"})
	mv(operation.Validating, operation.Simulating, operation.Data{Actor: "w", ReasonCode: "VALIDATED", DeploymentID: r.f.Deployment.ID,
		ContractID: opfix.ContractID, WasmHash: opfix.WasmV1, SourceAccount: acct})
	mv(operation.Simulating, operation.Signing, operation.Data{Actor: "w", ReasonCode: "ASSEMBLED"})
	mv(operation.Signing, operation.Submitted, operation.Data{Actor: "w", ReasonCode: "SIGNED", TxHash: hash, SignedEnvelopeXDR: "AAAA-SECRET-ENVELOPE", Sequence: 11, MaxTime: 2_000_000_000})
	r.f.Ops().RecordSend(context.Background(), id, 1, storageSend("ACCEPTED"))

	w := r.do("GET", "/api/v1/operations/"+id, r.tokenA, "")
	v := w.json(t)
	pin, _ := v["pinned"].(map[string]any)
	tx, _ := v["transaction"].(map[string]any)
	if v["state"] != "SUBMITTED" || pin["contract_id"] != opfix.ContractID || pin["wasm_hash"] != opfix.WasmV1 ||
		tx["hash"] != hash || tx["send_outcome"] != "ACCEPTED" || tx["source_account"] != acct || tx["sequence"] != float64(11) {
		t.Fatalf("view = %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "AAAA-SECRET-ENVELOPE") || strings.Contains(w.Body.String(), "key_ref") || strings.Contains(w.Body.String(), "service") {
		t.Fatalf("view exposes internals: %s", w.Body.String())
	}
	mv(operation.Submitted, operation.Confirmed, operation.Data{Actor: "reconciler", ReasonCode: "ON_CHAIN_SUCCESS", ResultXDR: "RESULT=="})
	v = r.do("GET", "/api/v1/operations/"+id, r.tokenA, "").json(t)
	if v["state"] != "CONFIRMED" || v["terminal"] != true || v["result_xdr"] != "RESULT==" || v["completed_at"] == nil {
		t.Fatalf("final view = %v", v)
	}

	ev := r.do("GET", "/api/v1/operations/"+id+"/events", r.tokenA, "").json(t)["events"].([]any)
	if len(ev) != 6 || ev[0].(map[string]any)["to"] != "RECEIVED" || ev[5].(map[string]any)["reason_code"] != "ON_CHAIN_SUCCESS" {
		t.Fatalf("events = %v", ev)
	}

	// By transaction hash.
	tw := r.do("GET", "/api/v1/transactions/"+strings.ToUpper(hash), r.tokenA, "")
	tv := tw.json(t)
	if tw.Code != 200 || tv["current_attempt"] != true || tv["operation"].(map[string]any)["id"] != id {
		t.Fatalf("tx lookup: %d %s", tw.Code, tw.Body.String())
	}
	if w := r.do("GET", "/api/v1/transactions/"+hash, r.tokenB, ""); w.Code != 404 {
		t.Fatalf("stranger finds the transaction: %d", w.Code)
	}
	for _, h := range []string{strings.Repeat("0", 64), "short", "zz" + strings.Repeat("a", 62)} {
		if w := r.do("GET", "/api/v1/transactions/"+h, r.tokenA, ""); w.Code != 404 || w.errCode(t) != "transaction_not_found" {
			t.Errorf("hash %q: %d", h, w.Code)
		}
	}
}

// ---- registry views ---------------------------------------------------------

func TestContractsAndVersionsFollowTheRegistry(t *testing.T) {
	r := newRig(t)
	list := r.do("GET", "/api/v1/contracts", r.tokenA, "").json(t)["contracts"].([]any)
	if len(list) != 1 {
		t.Fatalf("contracts = %v", list)
	}
	c := list[0].(map[string]any)
	if c["name"] != "payment_vault" || c["contract_id"] != opfix.ContractID || c["wasm_hash"] != opfix.WasmV1 || c["generation"] != float64(1) {
		t.Fatalf("contract = %v", c)
	}
	allowed := c["allowed_methods"].([]any)
	if len(allowed) != 2 || allowed[0] != "deposit" {
		t.Fatalf("allowed = %v", allowed)
	}
	if b := r.do("GET", "/api/v1/contracts/payment_vault", r.tokenB, "").json(t)["allowed_methods"].([]any); len(b) != 1 {
		t.Fatalf("client B allowed = %v", b)
	}

	// An in-place upgrade lands: the next request already resolves the new hash, same contract id.
	r.f.Activate(t, registry.ChangeInPlace, opfix.ContractID, opfix.WasmV2, opfix.Artifact2, 1)
	c = r.do("GET", "/api/v1/contracts/payment_vault", r.tokenA, "").json(t)
	if c["wasm_hash"] != opfix.WasmV2 || c["contract_id"] != opfix.ContractID || c["generation"] != float64(2) || c["state_continuity"] != true || c["change"] != "IN_PLACE" {
		t.Fatalf("after upgrade = %v", c)
	}
	vs := r.do("GET", "/api/v1/contracts/payment_vault/versions", r.tokenA, "").json(t)["versions"].([]any)
	if len(vs) != 2 || vs[0].(map[string]any)["status"] != "ACTIVE" || vs[1].(map[string]any)["status"] != "SUPERSEDED" {
		t.Fatalf("versions = %v", vs)
	}
	sd := r.do("GET", "/api/v1/system/deployments", r.tokenA, "").json(t)
	if sd["revision"] != float64(2) || len(sd["deployments"].([]any)) != 1 {
		t.Fatalf("system deployments = %v", sd)
	}
	for _, p := range []string{"/api/v1/contracts/nope", "/api/v1/contracts/nope/versions", "/api/v1/contracts/..%2Fetc"} {
		if w := r.do("GET", p, r.tokenA, ""); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
}

func TestHealth(t *testing.T) {
	r := newRig(t)
	h := r.do("GET", "/api/v1/health", "", "").json(t)
	if h["status"] != "ok" || h["database"] != "ok" || h["registry"].(map[string]any)["loaded"] != true {
		t.Fatalf("health = %v", h)
	}
	r.ping = func(context.Context) error { return errors.New("db down: password=hunter2") }
	w := r.do("GET", "/api/v1/health", "", "")
	if w.Code != 503 || w.json(t)["status"] != "degraded" || strings.Contains(w.Body.String(), "hunter2") {
		t.Fatalf("degraded health: %d %s", w.Code, w.Body.String())
	}
}

func TestSystemStatusIsForAdminsOnly(t *testing.T) {
	r := newRig(t)
	create(r, r.tokenA, "k-status", okBody("deposit"))
	if w := r.do("GET", "/api/v1/system/status", r.tokenA, ""); w.Code != 403 || w.errCode(t) != "forbidden" {
		t.Fatalf("non-admin: %d", w.Code)
	}
	w := r.do("GET", "/api/v1/system/status", r.tokenAd, "")
	ops := w.json(t)["operations"].(map[string]any)
	if w.Code != 200 || ops["in_flight"] != float64(1) || ops["by_state"].(map[string]any)["RECEIVED"] != float64(1) {
		t.Fatalf("status: %d %s", w.Code, w.Body.String())
	}
}

// ---- the document -----------------------------------------------------------

func TestOpenAPIDocumentMatchesTheRoutes(t *testing.T) {
	r := newRig(t)
	var doc struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(r.do("GET", "/api/v1/openapi.json", "", "").Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	documented := map[string]bool{}
	for p, ms := range doc.Paths {
		for m := range ms {
			documented[strings.ToUpper(m)+" "+openToGin(p)] = true
		}
	}
	routes := map[string]bool{}
	for _, rt := range r.srv.Routes() {
		k := rt.Method + " " + rt.Path
		routes[k] = true
		if !documented[k] {
			t.Errorf("route %s is not in the OpenAPI document", k)
		}
	}
	for k := range documented {
		if !routes[k] {
			t.Errorf("OpenAPI documents %s but no such route exists", k)
		}
	}
}

func openToGin(p string) string {
	out := p
	for {
		i := strings.Index(out, "{")
		if i < 0 {
			return out
		}
		j := strings.Index(out, "}")
		out = out[:i] + ":" + out[i+1:j] + out[j+1:]
	}
}

func TestMain(m *testing.M) { os.Exit(m.Run()) }

func storageSend(outcome string) storage.SendRecord {
	return storage.SendRecord{Outcome: outcome, At: time.Now()}
}
