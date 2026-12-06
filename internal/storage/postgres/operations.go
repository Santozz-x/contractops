package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"contractops/internal/execution/operation"
	"contractops/internal/security"
	"contractops/internal/storage"
)

type operationRepo struct{ q querier }

var _ storage.OperationRepo = (*operationRepo)(nil)

const opSelect = `
SELECT o.id, o.principal, o.idempotency_key, o.state, o.network, o.contract_name, o.method, o.args_json,
       o.key_ref, o.attempt,
       o.deployment_id::text, o.contract_id, o.wasm_hash, o.source_account,
       o.tx_hash, o.signed_envelope_xdr, o.sequence, o.max_time, o.max_ledger, o.submitted_after_ledger,
       o.result_xdr, o.error_code, o.error_detail, o.leased_by, o.lease_until,
       o.created_at, o.updated_at, o.state_entered_at, o.completed_at,
       a.send_outcome, a.send_count, a.last_sent_at
FROM operations o
LEFT JOIN operation_attempts a ON a.operation_id = o.id AND a.attempt_no = o.attempt`

func scanOperation(row pgx.Row) (storage.Operation, error) {
	var (
		o                                    storage.Operation
		state, keyRef                        string
		args                                 []byte
		depID, contractID, wasm, src         *string
		txHash, env                          *string
		seq, maxTime, maxLedger, subLedger   *int64
		result, errCode, errDetail, leasedBy *string
		sendOutcome                          *string
		sendCount                            *int
	)
	err := row.Scan(&o.ID, &o.Principal, &o.IdempotencyKey, &state, &o.Network, &o.ContractName, &o.Method, &args,
		&keyRef, &o.Attempt,
		&depID, &contractID, &wasm, &src,
		&txHash, &env, &seq, &maxTime, &maxLedger, &subLedger,
		&result, &errCode, &errDetail, &leasedBy, &o.LeaseUntil,
		&o.CreatedAt, &o.UpdatedAt, &o.StateEnteredAt, &o.CompletedAt,
		&sendOutcome, &sendCount, &o.LastSentAt)
	if err != nil {
		return storage.Operation{}, err
	}
	o.State = operation.State(state)
	o.KeyRef = security.KeyRef(keyRef)
	o.Args = json.RawMessage(args)
	o.DeploymentID, o.ContractID, o.WasmHash, o.SourceAccount = deref(depID), deref(contractID), deref(wasm), deref(src)
	o.TxHash, o.SignedEnvelopeXDR = deref(txHash), deref(env)
	if seq != nil {
		o.Sequence = *seq
	}
	if maxTime != nil {
		o.MaxTime = *maxTime
	}
	if maxLedger != nil {
		o.MaxLedger = uint32(*maxLedger)
	}
	if subLedger != nil {
		o.SubmittedAfterLedger = uint32(*subLedger)
	}
	o.ResultXDR, o.ErrorCode, o.ErrorDetail, o.LeasedBy = deref(result), deref(errCode), deref(errDetail), deref(leasedBy)
	o.SendOutcome = deref(sendOutcome)
	if sendCount != nil {
		o.SendCount = *sendCount
	}
	return o, nil
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nullIf(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Create implements storage.OperationRepo.
func (r *operationRepo) Create(ctx context.Context, n storage.NewOperation) (storage.Operation, error) {
	if err := n.KeyRef.Validate(); err != nil {
		return storage.Operation{}, err
	}
	args := n.Args
	if len(args) == 0 {
		args = json.RawMessage(`[]`)
	}
	actor := n.Actor
	if actor == "" {
		actor = "api"
	}
	var id string
	err := r.q.QueryRow(ctx, `
		WITH ins AS (
			INSERT INTO operations (principal, idempotency_key, network, contract_name, method, args_json, key_ref)
			VALUES ($1, $2, $3, $4, $5, $6::jsonb, $7)
			RETURNING id
		), ev AS (
			INSERT INTO operation_events (operation_id, from_state, to_state, attempt, reason_code, actor)
			SELECT id, NULL, 'RECEIVED', 1, 'CREATED', $8 FROM ins
		)
		SELECT id::text FROM ins`,
		n.Principal, n.IdempotencyKey, n.Network, n.ContractName, n.Method, string(args), string(n.KeyRef), actor).Scan(&id)
	if err != nil {
		return storage.Operation{}, mapError(err)
	}
	return r.Get(ctx, id)
}

// Get implements storage.OperationRepo.
func (r *operationRepo) Get(ctx context.Context, id string) (storage.Operation, error) {
	o, err := scanOperation(r.q.QueryRow(ctx, opSelect+` WHERE o.id = $1::uuid`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.Operation{}, operation.ErrNotFound
	}
	if err != nil {
		return storage.Operation{}, mapError(err)
	}
	return o, nil
}

// Transition implements storage.OperationRepo.
func (r *operationRepo) Transition(ctx context.Context, id string, from, to operation.State, d operation.Data) error {
	if !operation.CanTransition(from, to) {
		return fmt.Errorf("%w: %s -> %s", operation.ErrIllegalTransition, from, to)
	}
	if err := operation.ValidateData(from, to, d); err != nil {
		return err
	}

	// Assignments are built per move; every value is a bind parameter.
	args := []any{id, string(from), string(to)}
	add := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	sets := []string{"state = $3"}
	switch {
	case operation.IsSend(from, to):
		maxLedger := any(nil)
		if d.MaxLedger != 0 {
			maxLedger = int64(d.MaxLedger)
		}
		subLedger := any(nil)
		if d.SubmittedAfterLedger != 0 {
			subLedger = int64(d.SubmittedAfterLedger)
		}
		sets = append(sets,
			"tx_hash = "+add(d.TxHash),
			"signed_envelope_xdr = "+add(d.SignedEnvelopeXDR),
			"sequence = "+add(d.Sequence),
			"max_time = "+add(d.MaxTime),
			"max_ledger = "+add(maxLedger),
			"submitted_after_ledger = "+add(subLedger))
	case operation.IsRetryReset(from, to):
		sets = append(sets, "tx_hash = NULL", "signed_envelope_xdr = NULL", "sequence = NULL", "max_time = NULL",
			"max_ledger = NULL", "submitted_after_ledger = NULL", "attempt = attempt + 1")
	case from == operation.Validating && to == operation.Simulating:
		sets = append(sets,
			"deployment_id = "+add(d.DeploymentID)+"::uuid",
			"contract_id = "+add(d.ContractID),
			"wasm_hash = "+add(d.WasmHash),
			"source_account = "+add(d.SourceAccount))
	}
	if to == operation.Failed || to == operation.Expired {
		sets = append(sets, "error_code = "+add(d.ReasonCode), "error_detail = "+add(nullIf(d.Detail)))
	}
	if d.ResultXDR != "" {
		sets = append(sets, "result_xdr = "+add(d.ResultXDR))
	}
	reason, detail, actor := add(d.ReasonCode), add(nullIf(d.Detail)), add(d.Actor)

	sql := `WITH upd AS (
			UPDATE operations SET ` + strings.Join(sets, ", ") + `
			WHERE id = $1::uuid AND state = $2
			RETURNING id, attempt
		), ev AS (
			INSERT INTO operation_events (operation_id, from_state, to_state, attempt, reason_code, detail, actor)
			SELECT id, $2, $3, attempt, ` + reason + `, ` + detail + `, ` + actor + ` FROM upd
		)
		SELECT count(*) FROM upd`
	var n int
	if err := r.q.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		err = mapError(err)
		if errors.Is(err, storage.ErrIllegalState) {
			return fmt.Errorf("%w: %w", operation.ErrIllegalTransition, err)
		}
		return err
	}
	if n == 1 {
		return nil
	}
	var cur string
	err := r.q.QueryRow(ctx, `SELECT state FROM operations WHERE id = $1::uuid`, id).Scan(&cur)
	if errors.Is(err, pgx.ErrNoRows) {
		return operation.ErrNotFound
	}
	if err != nil {
		return mapError(err)
	}
	return fmt.Errorf("%w: expected %s, found %s", operation.ErrStateConflict, from, cur)
}

// ClaimNext implements storage.OperationRepo.
func (r *operationRepo) ClaimNext(ctx context.Context, spec storage.ClaimSpec) (*storage.Operation, error) {
	if len(spec.States) == 0 || spec.Worker == "" || spec.Lease <= 0 {
		return nil, errors.New("storage: ClaimNext needs states, a worker and a lease")
	}
	states := make([]string, len(spec.States))
	for i, s := range spec.States {
		states[i] = string(s)
	}
	var outcomes any
	if len(spec.SendOutcomes) > 0 {
		outcomes = spec.SendOutcomes
	}
	var claimed *storage.Operation
	err := inTx(ctx, r.q, func(tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `
			SELECT o.id::text FROM operations o
			LEFT JOIN operation_attempts a ON a.operation_id = o.id AND a.attempt_no = o.attempt
			WHERE o.state = ANY($1::text[])
			  AND (o.lease_until IS NULL OR o.lease_until <= $2)
			  AND ($3::text[] IS NULL OR COALESCE(a.send_outcome, '') = ANY($3::text[]))
			ORDER BY o.created_at, o.id
			LIMIT 1
			FOR UPDATE OF o SKIP LOCKED`, states, spec.Now, outcomes).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE operations SET leased_by = $2, lease_until = $3 WHERE id = $1::uuid`,
			id, spec.Worker, spec.Now.Add(spec.Lease)); err != nil {
			return err
		}
		o, err := scanOperation(tx.QueryRow(ctx, opSelect+` WHERE o.id = $1::uuid`, id))
		if err != nil {
			return err
		}
		claimed = &o
		return nil
	})
	if err != nil {
		return nil, mapError(err)
	}
	return claimed, nil
}

// ExtendLease implements storage.OperationRepo.
func (r *operationRepo) ExtendLease(ctx context.Context, id, worker string, lease time.Duration, now time.Time) (bool, error) {
	tag, err := r.q.Exec(ctx, `UPDATE operations SET lease_until = $4
		WHERE id = $1::uuid AND leased_by = $2 AND lease_until > $3`, id, worker, now, now.Add(lease))
	if err != nil {
		return false, mapError(err)
	}
	return tag.RowsAffected() == 1, nil
}

// ReleaseClaim implements storage.OperationRepo.
func (r *operationRepo) ReleaseClaim(ctx context.Context, id, worker string) error {
	_, err := r.q.Exec(ctx, `UPDATE operations SET leased_by = NULL, lease_until = NULL
		WHERE id = $1::uuid AND leased_by = $2 AND state NOT IN ('CONFIRMED', 'FAILED', 'EXPIRED')`, id, worker)
	return mapError(err)
}

// RecordSend implements storage.OperationRepo.
func (r *operationRepo) RecordSend(ctx context.Context, id string, attempt int, rec storage.SendRecord) error {
	tag, err := r.q.Exec(ctx, `UPDATE operation_attempts
		SET send_outcome = $3, send_error_xdr = $4, send_count = send_count + 1, last_sent_at = $5
		WHERE operation_id = $1::uuid AND attempt_no = $2`, id, attempt, rec.Outcome, nullIf(rec.ErrorXDR), rec.At)
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("storage: no attempt %d recorded for operation", attempt)
	}
	return nil
}

// Attempts implements storage.OperationRepo.
func (r *operationRepo) Attempts(ctx context.Context, id string) ([]storage.Attempt, error) {
	rows, err := r.q.Query(ctx, `SELECT operation_id::text, attempt_no, source_account, tx_hash, signed_envelope_xdr,
		sequence, max_time, max_ledger, send_outcome, send_error_xdr, send_count, created_at, last_sent_at
		FROM operation_attempts WHERE operation_id = $1::uuid ORDER BY attempt_no`, id)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var out []storage.Attempt
	for rows.Next() {
		var (
			a            storage.Attempt
			maxLedger    *int64
			outcome, exr *string
		)
		if err := rows.Scan(&a.OperationID, &a.AttemptNo, &a.SourceAccount, &a.TxHash, &a.SignedEnvelopeXDR,
			&a.Sequence, &a.MaxTime, &maxLedger, &outcome, &exr, &a.SendCount, &a.CreatedAt, &a.LastSentAt); err != nil {
			return nil, err
		}
		if maxLedger != nil {
			a.MaxLedger = uint32(*maxLedger)
		}
		a.SendOutcome, a.SendErrorXDR = deref(outcome), deref(exr)
		out = append(out, a)
	}
	return out, mapError(rows.Err())
}

// ListStale implements storage.OperationRepo.
func (r *operationRepo) ListStale(ctx context.Context, state operation.State, olderThan time.Time, limit int) ([]storage.Operation, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return r.list(ctx, opSelect+` WHERE o.state = $1 AND o.state_entered_at < $2 ORDER BY o.state_entered_at LIMIT $3`,
		string(state), olderThan, limit)
}

// List implements storage.OperationRepo.
func (r *operationRepo) List(ctx context.Context, f storage.ListFilter) ([]storage.Operation, error) {
	limit := f.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var states any
	if len(f.States) > 0 {
		ss := make([]string, len(f.States))
		for i, s := range f.States {
			ss[i] = string(s)
		}
		states = ss
	}
	return r.list(ctx, opSelect+` WHERE ($1 = '' OR o.principal = $1) AND ($2::text[] IS NULL OR o.state = ANY($2::text[]))
		ORDER BY o.created_at DESC, o.id LIMIT $3`, f.Principal, states, limit)
}

func (r *operationRepo) list(ctx context.Context, sql string, args ...any) ([]storage.Operation, error) {
	rows, err := r.q.Query(ctx, sql, args...)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var out []storage.Operation
	for rows.Next() {
		o, err := scanOperation(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, mapError(rows.Err())
}

// Events implements storage.OperationRepo.
func (r *operationRepo) Events(ctx context.Context, id string) ([]storage.OperationEvent, error) {
	rows, err := r.q.Query(ctx, `SELECT id, from_state, to_state, attempt, reason_code, detail, actor, occurred_at
		FROM operation_events WHERE operation_id = $1::uuid ORDER BY id`, id)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var out []storage.OperationEvent
	for rows.Next() {
		var (
			e            storage.OperationEvent
			from, detail *string
			to           string
		)
		if err := rows.Scan(&e.ID, &from, &to, &e.Attempt, &e.ReasonCode, &detail, &e.Actor, &e.OccurredAt); err != nil {
			return nil, err
		}
		e.From, e.To, e.Detail = operation.State(deref(from)), operation.State(to), deref(detail)
		out = append(out, e)
	}
	return out, mapError(rows.Err())
}

// CountByState implements storage.OperationRepo.
func (r *operationRepo) CountByState(ctx context.Context) (map[operation.State]int, error) {
	rows, err := r.q.Query(ctx, `SELECT state, count(*) FROM operations GROUP BY state`)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	out := map[operation.State]int{}
	for rows.Next() {
		var (
			st string
			n  int
		)
		if err := rows.Scan(&st, &n); err != nil {
			return nil, mapError(err)
		}
		out[operation.State(st)] = n
	}
	return out, mapError(rows.Err())
}

// FindByTxHash implements storage.OperationRepo.
func (r *operationRepo) FindByTxHash(ctx context.Context, hash string) (storage.Operation, int, error) {
	var (
		id      string
		attempt int
	)
	err := r.q.QueryRow(ctx, `SELECT operation_id::text, attempt_no FROM operation_attempts WHERE tx_hash = $1`, hash).Scan(&id, &attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return storage.Operation{}, 0, operation.ErrNotFound
	}
	if err != nil {
		return storage.Operation{}, 0, mapError(err)
	}
	op, err := r.Get(ctx, id)
	return op, attempt, err
}
