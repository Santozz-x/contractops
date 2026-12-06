package postgres

import (
	"context"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/storage"
)

// RegistryStore adapts the repositories to registry.Store. Activate writes the
// deployment change and its audit event in one transaction.
type RegistryStore struct {
	uow   storage.UnitOfWork
	actor string
}

var _ registry.Store = (*RegistryStore)(nil)

// NewRegistryStore returns a store whose audit events carry the given actor
// (for example "watcher").
func NewRegistryStore(uow storage.UnitOfWork, actor string) *RegistryStore {
	return &RegistryStore{uow: uow, actor: actor}
}

// Activate implements registry.Store.
func (s *RegistryStore) Activate(ctx context.Context, c registry.Candidate, now time.Time) (registry.Activation, error) {
	var act registry.Activation
	err := s.uow.WithTx(ctx, func(ctx context.Context, r storage.Repos) error {
		var err error
		act, err = r.Deployments().Activate(ctx, c, now)
		if err != nil {
			return err
		}
		details := map[string]any{
			"network":          c.Network,
			"name":             c.Name,
			"contract_id":      c.ContractID,
			"wasm_hash":        c.WasmHash,
			"artifact_hash":    c.ArtifactHash,
			"change":           string(c.Change),
			"generation":       act.Deployment.Generation,
			"revision":         act.NewRevision,
			"verified_ledger":  c.VerifiedLedger,
			"state_continuity": act.Deployment.StateContinuity,
		}
		if act.Superseded != nil {
			details["superseded_contract_id"] = act.Superseded.ContractID
			details["superseded_wasm_hash"] = act.Superseded.WasmHash
		}
		return r.Audit().Append(ctx, storage.AuditEvent{
			Actor: s.actor, Action: "registry.activate", EntityType: "deployment",
			EntityID: act.Deployment.ID, Details: details,
		})
	})
	if err != nil {
		return registry.Activation{}, err
	}
	return act, nil
}

// LoadActive implements registry.Store.
func (s *RegistryStore) LoadActive(ctx context.Context) (registry.View, error) {
	return s.uow.Repos().Deployments().LoadActive(ctx)
}

// CurrentRevision implements registry.Store.
func (s *RegistryStore) CurrentRevision(ctx context.Context) (int64, error) {
	return s.uow.Repos().Deployments().CurrentRevision(ctx)
}

// History implements registry.Store.
func (s *RegistryStore) History(ctx context.Context, network, name string) ([]registry.Deployment, error) {
	return s.uow.Repos().Deployments().History(ctx, network, name)
}
