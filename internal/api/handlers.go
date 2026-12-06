package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"contractops/internal/contracts/registry"
	"contractops/internal/execution/args"
	"contractops/internal/execution/intake"
	"contractops/internal/execution/operation"
	"contractops/internal/execution/recovery"
	"contractops/internal/resilience/idempotency"
	"contractops/internal/storage"
)

const maxBody = 64 << 10

var (
	uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hashShape = regexp.MustCompile(`^[0-9a-f]{64}$`)
	idemShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	nameShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
)

type loadedRegistry interface{ Loaded() bool }

func (s *Server) health(c *gin.Context) {
	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	db := "ok"
	if s.d.Ping != nil && s.d.Ping(ctx) != nil {
		db = "unavailable"
	}
	loaded := true
	if l, ok := s.d.Registry.(loadedRegistry); ok {
		loaded = l.Loaded()
	}
	status, code := "ok", http.StatusOK
	if db != "ok" || !loaded {
		status, code = "degraded", http.StatusServiceUnavailable
	}
	var rev int64
	if v := s.d.Registry.Current(); v != nil {
		rev = v.Revision
	}
	c.JSON(code, gin.H{"status": status, "database": db, "registry": gin.H{"loaded": loaded, "revision": rev},
		"network": s.d.Network, "version": s.d.Version})
}

func (s *Server) activeContracts() []registry.Deployment {
	v := s.d.Registry.Current()
	var out []registry.Deployment
	for _, k := range v.Keys() {
		if k.Network != s.d.Network {
			continue
		}
		d, _ := v.Lookup(k.Network, k.Name)
		out = append(out, d)
	}
	return out
}

func (s *Server) contractFor(c *gin.Context, d registry.Deployment) contractView {
	return contractView{deploymentView: toDeploymentView(d), AllowedMethods: clientOf(c).AllowedMethods(d.Name)}
}

func (s *Server) listContracts(c *gin.Context) {
	out := []contractView{}
	for _, d := range s.activeContracts() {
		out = append(out, s.contractFor(c, d))
	}
	c.JSON(http.StatusOK, gin.H{"contracts": out})
}

func (s *Server) getContract(c *gin.Context) {
	name := c.Param("name")
	if !nameShape.MatchString(name) {
		s.fail(c, http.StatusNotFound, "contract_not_found", "no such contract")
		return
	}
	d, ok := s.d.Registry.Current().Lookup(s.d.Network, name)
	if !ok {
		s.fail(c, http.StatusNotFound, "contract_not_found", "no such contract")
		return
	}
	c.JSON(http.StatusOK, s.contractFor(c, d))
}

func (s *Server) contractVersions(c *gin.Context) {
	name := c.Param("name")
	if !nameShape.MatchString(name) {
		s.fail(c, http.StatusNotFound, "contract_not_found", "no such contract")
		return
	}
	hist, err := s.d.Registry.History(c.Request.Context(), s.d.Network, name)
	if err != nil {
		s.internal(c, "registry history", err)
		return
	}
	if len(hist) == 0 {
		s.fail(c, http.StatusNotFound, "contract_not_found", "no such contract")
		return
	}
	out := make([]deploymentView, len(hist))
	for i, d := range hist {
		out[i] = toDeploymentView(d)
	}
	c.JSON(http.StatusOK, gin.H{"contract": name, "versions": out})
}

func (s *Server) systemDeployments(c *gin.Context) {
	v := s.d.Registry.Current()
	out := []deploymentView{}
	for _, d := range s.activeContracts() {
		out = append(out, toDeploymentView(d))
	}
	c.JSON(http.StatusOK, gin.H{"revision": v.Revision, "network": s.d.Network, "deployments": out})
}

func (s *Server) systemStatus(c *gin.Context) {
	if !clientOf(c).Admin {
		s.fail(c, http.StatusForbidden, "forbidden", "this endpoint is for administrative clients")
		return
	}
	rep, err := recovery.Inspect(c.Request.Context(), s.d.UoW, s.d.Clock, 10*time.Minute)
	if err != nil {
		s.internal(c, "recovery inspect", err)
		return
	}
	byState := map[string]int{}
	for st, n := range rep.ByState {
		byState[string(st)] = n
	}
	c.JSON(http.StatusOK, gin.H{
		"operations": gin.H{"by_state": byState, "in_flight": rep.InFlight,
			"oldest_pending_reconciliation_seconds": int64(rep.OldestPending.Seconds()), "needs_attention": rep.NeedsAttention},
		"registry_revision": s.d.Registry.Current().Revision,
	})
}

type createRequest struct {
	Network  string          `json:"network"`
	Contract string          `json:"contract"`
	Method   string          `json:"method"`
	Args     json.RawMessage `json:"args"`
}

func (s *Server) createOperation(c *gin.Context) {
	cl := clientOf(c)
	key := c.GetHeader("Idempotency-Key")
	if key == "" {
		s.fail(c, http.StatusBadRequest, "idempotency_key_required", "send an Idempotency-Key header (1-128 characters: letters, digits, . _ : -)")
		return
	}
	if !idemShape.MatchString(key) {
		s.fail(c, http.StatusBadRequest, "idempotency_key_invalid", "Idempotency-Key must be 1-128 characters of letters, digits, . _ : -")
		return
	}
	if mt, _, err := mime.ParseMediaType(c.GetHeader("Content-Type")); err != nil || mt != "application/json" {
		s.fail(c, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var req createRequest
	if !s.decodeBody(c, &req) {
		return
	}
	if req.Network == "" {
		req.Network = s.d.Network
	}
	if req.Network != s.d.Network {
		s.fail(c, http.StatusUnprocessableEntity, "unsupported_network", "this deployment serves only "+s.d.Network)
		return
	}
	if !nameShape.MatchString(req.Contract) || !methodShape.MatchString(req.Method) {
		s.fail(c, http.StatusUnprocessableEntity, "invalid_request", "contract and method must be valid names")
		return
	}
	// Authorisation first: a client learns nothing about contracts it may not call.
	if !cl.Allows(req.Contract, req.Method) {
		s.fail(c, http.StatusForbidden, "method_not_allowed", "this client may not call that method on that contract")
		return
	}
	if _, ok := s.d.Registry.Current().Lookup(req.Network, req.Contract); !ok {
		s.fail(c, http.StatusNotFound, "contract_not_found", "no such contract is registered")
		return
	}
	raw := bytes.TrimSpace(req.Args)
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("[]")
	}
	if _, err := args.ParseArgs(raw); err != nil {
		s.fail(c, http.StatusUnprocessableEntity, "invalid_args", err.Error())
		return
	}

	res, err := s.d.Intake.Submit(c.Request.Context(), intake.Request{
		Principal: cl.ID, IdempotencyKey: key, Network: req.Network, ContractName: req.Contract,
		Method: req.Method, Args: raw, KeyRef: cl.KeyRef, Actor: "api:" + cl.ID})
	switch {
	case errors.Is(err, idempotency.ErrFingerprintMismatch):
		s.fail(c, http.StatusUnprocessableEntity, "idempotency_key_reused", "this Idempotency-Key was already used with a different request")
		return
	case errors.Is(err, intake.ErrInvalid):
		s.fail(c, http.StatusUnprocessableEntity, "invalid_request", "the request is not valid")
		return
	case err != nil:
		s.internal(c, "create operation", err)
		return
	}
	body := toOperationView(res.Operation)
	c.Header("Location", body.Links.Self)
	if res.Created {
		c.JSON(http.StatusAccepted, body)
		return
	}
	c.Header("Idempotent-Replayed", "true")
	c.JSON(http.StatusOK, body)
}

// decodeBody reads a strict JSON object of bounded size.
func (s *Server) decodeBody(c *gin.Context, dst any) bool {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBody)
	dec := json.NewDecoder(c.Request.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			s.fail(c, http.StatusRequestEntityTooLarge, "body_too_large", "the request body is larger than 64 KiB")
			return false
		}
		s.fail(c, http.StatusBadRequest, "invalid_json", "the body is not a valid JSON object of the expected shape")
		return false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		s.fail(c, http.StatusBadRequest, "invalid_json", "unexpected data after the JSON object")
		return false
	}
	return true
}

// owned loads an operation and hides it from everyone but its principal: an
// operation of another client is indistinguishable from a missing one.
func (s *Server) owned(c *gin.Context, op storage.Operation, err error) (storage.Operation, bool) {
	if errors.Is(err, operation.ErrNotFound) || (err == nil && op.Principal != clientOf(c).ID) {
		s.fail(c, http.StatusNotFound, "operation_not_found", "no such operation")
		return storage.Operation{}, false
	}
	if err != nil {
		s.internal(c, "load operation", err)
		return storage.Operation{}, false
	}
	return op, true
}

func (s *Server) getOperation(c *gin.Context) {
	id := c.Param("id")
	if !uuidShape.MatchString(id) {
		s.fail(c, http.StatusNotFound, "operation_not_found", "no such operation")
		return
	}
	op, err := s.d.UoW.Repos().Operations().Get(c.Request.Context(), id)
	if op, ok := s.owned(c, op, err); ok {
		c.JSON(http.StatusOK, toOperationView(op))
	}
}

func (s *Server) operationEvents(c *gin.Context) {
	id := c.Param("id")
	if !uuidShape.MatchString(id) {
		s.fail(c, http.StatusNotFound, "operation_not_found", "no such operation")
		return
	}
	repo := s.d.UoW.Repos().Operations()
	op, err := repo.Get(c.Request.Context(), id)
	op, ok := s.owned(c, op, err)
	if !ok {
		return
	}
	evs, err := repo.Events(c.Request.Context(), op.ID)
	if err != nil {
		s.internal(c, "load events", err)
		return
	}
	out := make([]eventView, len(evs))
	for i, e := range evs {
		out[i] = toEventView(e)
	}
	c.JSON(http.StatusOK, gin.H{"operation_id": op.ID, "events": out})
}

func (s *Server) listOperations(c *gin.Context) {
	limit := 20
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 100 {
			s.fail(c, http.StatusBadRequest, "invalid_query", "limit must be between 1 and 100")
			return
		}
		limit = n
	}
	var states []operation.State
	if v := c.Query("state"); v != "" {
		for _, p := range strings.Split(v, ",") {
			st := operation.State(strings.ToUpper(strings.TrimSpace(p)))
			if !st.Valid() {
				s.fail(c, http.StatusBadRequest, "invalid_query", "state must be a comma-separated list of operation states")
				return
			}
			states = append(states, st)
		}
	}
	// Principal is always the caller: an empty principal would list everyone's operations.
	ops, err := s.d.UoW.Repos().Operations().List(c.Request.Context(), storage.ListFilter{Principal: clientOf(c).ID, States: states, Limit: limit})
	if err != nil {
		s.internal(c, "list operations", err)
		return
	}
	out := make([]operationView, len(ops))
	for i, o := range ops {
		out[i] = toOperationView(o)
	}
	c.JSON(http.StatusOK, gin.H{"operations": out})
}

func (s *Server) getTransaction(c *gin.Context) {
	h := strings.ToLower(c.Param("hash"))
	if !hashShape.MatchString(h) {
		s.fail(c, http.StatusNotFound, "transaction_not_found", "no such transaction")
		return
	}
	op, attempt, err := s.d.UoW.Repos().Operations().FindByTxHash(c.Request.Context(), h)
	if errors.Is(err, operation.ErrNotFound) || (err == nil && op.Principal != clientOf(c).ID) {
		s.fail(c, http.StatusNotFound, "transaction_not_found", "no such transaction")
		return
	}
	if err != nil {
		s.internal(c, "find transaction", err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"hash": h, "attempt": attempt, "current_attempt": attempt == op.Attempt, "operation": toOperationView(op)})
}

// internal answers 500 without leaking the cause; the correlation id ties the
// client's report to the log line.
func (s *Server) internal(c *gin.Context, what string, err error) {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		s.fail(c, http.StatusServiceUnavailable, "unavailable", "the request could not be completed in time; retry")
		return
	}
	s.d.Log.Error("request failed", "what", what, "correlation_id", cidOf(c), "error", truncate(err.Error(), 300))
	s.fail(c, http.StatusInternalServerError, "internal", "internal error")
}
