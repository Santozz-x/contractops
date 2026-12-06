package postgres

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"contractops/internal/resilience/idempotency"
)

type idempotencyRepo struct{ q querier }

var _ idempotency.Store = (*idempotencyRepo)(nil)

const idemCols = `principal, idempotency_key, fingerprint, COALESCE(operation_id::text, ''), status,
	COALESCE(response_status, 0), response_body, created_at, expires_at`

func scanRecord(row pgx.Row) (idempotency.Record, error) {
	var (
		r    idempotency.Record
		body []byte
		st   string
	)
	if err := row.Scan(&r.Principal, &r.Key, &r.Fingerprint, &r.OperationID, &st, &r.ResponseStatus, &body, &r.CreatedAt, &r.ExpiresAt); err != nil {
		return idempotency.Record{}, err
	}
	r.Status = idempotency.Status(st)
	if body != nil {
		r.ResponseBody = json.RawMessage(body)
	}
	return r, nil
}

// Begin implements idempotency.Store.
func (s *idempotencyRepo) Begin(ctx context.Context, principal, key, fingerprint string) (idempotency.Record, bool, error) {
	// An expired record no longer protects anything: replace it (the trigger only allows purging expired rows).
	if _, err := s.q.Exec(ctx, `DELETE FROM idempotency_records
		WHERE principal = $1 AND idempotency_key = $2 AND expires_at <= now()`, principal, key); err != nil {
		return idempotency.Record{}, false, mapError(err)
	}
	// ON CONFLICT DO NOTHING waits for a concurrent inserter of the same key to finish,
	// so a loser always sees the winner's committed row in the SELECT below.
	rec, err := scanRecord(s.q.QueryRow(ctx, `
		INSERT INTO idempotency_records (principal, idempotency_key, fingerprint)
		VALUES ($1, $2, $3)
		ON CONFLICT (principal, idempotency_key) DO NOTHING
		RETURNING `+idemCols, principal, key, fingerprint))
	if err == nil {
		return rec, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return idempotency.Record{}, false, mapError(err)
	}
	rec, err = scanRecord(s.q.QueryRow(ctx, `SELECT `+idemCols+` FROM idempotency_records
		WHERE principal = $1 AND idempotency_key = $2`, principal, key))
	if errors.Is(err, pgx.ErrNoRows) {
		// Purged between the two statements: the caller may simply retry.
		return idempotency.Record{}, false, idempotency.ErrNotFound
	}
	if err != nil {
		return idempotency.Record{}, false, mapError(err)
	}
	if rec.Fingerprint != fingerprint {
		return rec, false, idempotency.ErrFingerprintMismatch
	}
	return rec, false, nil
}

// Attach implements idempotency.Store.
func (s *idempotencyRepo) Attach(ctx context.Context, principal, key, operationID string) error {
	tag, err := s.q.Exec(ctx, `UPDATE idempotency_records SET operation_id = $3::uuid
		WHERE principal = $1 AND idempotency_key = $2 AND operation_id IS NULL`, principal, key, operationID)
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() == 0 {
		if _, gerr := s.Get(ctx, principal, key); gerr != nil {
			return gerr
		}
		return idempotency.ErrAlreadyAttached
	}
	return nil
}

// Complete implements idempotency.Store.
func (s *idempotencyRepo) Complete(ctx context.Context, principal, key string, status int, body json.RawMessage) error {
	tag, err := s.q.Exec(ctx, `UPDATE idempotency_records
		SET status = 'COMPLETED', response_status = $3, response_body = $4::jsonb, completed_at = now()
		WHERE principal = $1 AND idempotency_key = $2 AND status = 'PENDING'`, principal, key, status, string(body))
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() == 0 {
		if _, gerr := s.Get(ctx, principal, key); gerr != nil {
			return gerr
		}
		return errors.New("idempotency: response already stored")
	}
	return nil
}

// Get implements idempotency.Store.
func (s *idempotencyRepo) Get(ctx context.Context, principal, key string) (idempotency.Record, error) {
	rec, err := scanRecord(s.q.QueryRow(ctx, `SELECT `+idemCols+` FROM idempotency_records
		WHERE principal = $1 AND idempotency_key = $2 AND expires_at > now()`, principal, key))
	if errors.Is(err, pgx.ErrNoRows) {
		return idempotency.Record{}, idempotency.ErrNotFound
	}
	return rec, mapError(err)
}

// Purge implements idempotency.Store.
func (s *idempotencyRepo) Purge(ctx context.Context) (int, error) {
	tag, err := s.q.Exec(ctx, `DELETE FROM idempotency_records WHERE expires_at <= now()`)
	if err != nil {
		return 0, mapError(err)
	}
	return int(tag.RowsAffected()), nil
}
