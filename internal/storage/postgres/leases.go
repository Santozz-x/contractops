package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"contractops/internal/storage"
)

type leaseRepo struct{ q querier }

var _ storage.AccountLeaseRepo = (*leaseRepo)(nil)

// Acquire implements storage.AccountLeaseRepo.
func (r *leaseRepo) Acquire(ctx context.Context, account, operationID string, ttl time.Duration, now time.Time) error {
	if ttl <= 0 {
		return errors.New("storage: lease ttl must be positive")
	}
	exp := now.Add(ttl)
	return inTx(ctx, r.q, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO account_leases (account, operation_id, acquired_at, renewed_at, expires_at)
			VALUES ($1, $2::uuid, $3, $3, $4) ON CONFLICT (account) DO NOTHING`, account, operationID, now, exp)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return nil
		}
		var holder, holderState string
		var expires time.Time
		err = tx.QueryRow(ctx, `SELECT l.operation_id::text, l.expires_at, o.state
			FROM account_leases l JOIN operations o ON o.id = l.operation_id
			WHERE l.account = $1 FOR UPDATE OF l`, account).Scan(&holder, &expires, &holderState)
		if errors.Is(err, pgx.ErrNoRows) {
			// released between the insert and the select: try once more
			tag, err = tx.Exec(ctx, `INSERT INTO account_leases (account, operation_id, acquired_at, renewed_at, expires_at)
				VALUES ($1, $2::uuid, $3, $3, $4) ON CONFLICT (account) DO NOTHING`, account, operationID, now, exp)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 1 {
				return nil
			}
			return storage.ErrLeaseHeld
		}
		if err != nil {
			return err
		}
		switch {
		case holder == operationID:
			_, err = tx.Exec(ctx, `UPDATE account_leases SET renewed_at = $2, expires_at = $3 WHERE account = $1`, account, now, exp)
			return err
		case !expires.After(now) && holderBeforeSubmit(holderState):
			// The previous holder died before anything was sent: its sequence was never used.
			if _, err = tx.Exec(ctx, `DELETE FROM account_leases WHERE account = $1`, account); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO account_leases (account, operation_id, acquired_at, renewed_at, expires_at)
				VALUES ($1, $2::uuid, $3, $3, $4)`, account, operationID, now, exp)
			return err
		default:
			return storage.ErrLeaseHeld
		}
	})
}

func holderBeforeSubmit(state string) bool {
	switch state {
	case "RECEIVED", "VALIDATING", "SIMULATING", "SIGNING":
		return true
	}
	return false
}

// Release implements storage.AccountLeaseRepo.
func (r *leaseRepo) Release(ctx context.Context, account, operationID string) error {
	_, err := r.q.Exec(ctx, `DELETE FROM account_leases WHERE account = $1 AND operation_id = $2::uuid`, account, operationID)
	return mapError(err)
}

// Renew implements storage.AccountLeaseRepo.
func (r *leaseRepo) Renew(ctx context.Context, account, operationID string, ttl time.Duration, now time.Time) error {
	tag, err := r.q.Exec(ctx, `UPDATE account_leases SET renewed_at = $3, expires_at = $4
		WHERE account = $1 AND operation_id = $2::uuid`, account, operationID, now, now.Add(ttl))
	if err != nil {
		return mapError(err)
	}
	if tag.RowsAffected() != 1 {
		return storage.ErrLeaseNotHeld
	}
	return nil
}
