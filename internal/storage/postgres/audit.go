package postgres

import (
	"context"
	"encoding/json"
	"fmt"

	"contractops/internal/storage"
)

type auditRepo struct{ q querier }

// Append implements storage.AuditRepo.
func (a *auditRepo) Append(ctx context.Context, e storage.AuditEvent) error {
	details := e.Details
	if details == nil {
		details = map[string]any{}
	}
	raw, err := json.Marshal(details)
	if err != nil {
		return fmt.Errorf("storage: audit details are not JSON: %w", err)
	}
	_, err = a.q.Exec(ctx, `
		INSERT INTO audit_events (actor, action, entity_type, entity_id, principal, operation_id, details)
		VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), NULLIF($5, ''), NULLIF($6, '')::uuid, $7::jsonb)`,
		e.Actor, e.Action, e.EntityType, e.EntityID, e.Principal, e.OperationID, string(raw))
	return mapError(err)
}
