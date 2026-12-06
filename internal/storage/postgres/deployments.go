package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"contractops/internal/contracts/registry"
	"contractops/internal/storage"
)

type deploymentRepo struct{ q querier }

const deploymentColumns = `id, network, name, contract_id, wasm_hash, generation, change_kind,
	state_continuity, status, artifact_hash, verified_ledger, activated_at, superseded_at`

func scanDeployment(row pgx.Row) (registry.Deployment, error) {
	var (
		d      registry.Deployment
		change string
		status string
		ledger int64
	)
	err := row.Scan(&d.ID, &d.Network, &d.Name, &d.ContractID, &d.WasmHash, &d.Generation, &change,
		&d.StateContinuity, &status, &d.ArtifactHash, &ledger, &d.ActivatedAt, &d.SupersededAt)
	if err != nil {
		return registry.Deployment{}, err
	}
	d.Change = registry.ChangeKind(change)
	d.Status = registry.DeploymentStatus(status)
	d.VerifiedLedger = uint32(ledger)
	return d, nil
}

// Activate implements storage.DeploymentRepo. It must run inside one transaction
// (DB.WithTx); the row lock on registry_revisions serialises writers.
func (r *deploymentRepo) Activate(ctx context.Context, c registry.Candidate, now time.Time) (registry.Activation, error) {
	if !c.Change.Valid() || c.Network == "" || c.Name == "" || c.ContractID == "" || c.WasmHash == "" || c.ArtifactHash == "" {
		return registry.Activation{}, fmt.Errorf("%w: incomplete candidate", registry.ErrInvalidCandidate)
	}

	var revision int64
	if err := r.q.QueryRow(ctx, `SELECT revision FROM registry_revisions WHERE id = 1 FOR UPDATE`).Scan(&revision); err != nil {
		return registry.Activation{}, mapError(err)
	}
	if revision != c.BaseRevision {
		return registry.Activation{}, registry.ErrStaleCandidate
	}

	var prev *registry.Deployment
	p, err := scanDeployment(r.q.QueryRow(ctx, `
		SELECT `+deploymentColumns+` FROM deployments
		WHERE network = $1 AND name = $2 AND status = 'ACTIVE' FOR UPDATE`, c.Network, c.Name))
	switch {
	case err == nil:
		prev = &p
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return registry.Activation{}, mapError(err)
	}

	// The change kind must agree with what is actually being replaced.
	switch {
	case prev == nil && c.Change != registry.ChangeInitial:
		return registry.Activation{}, fmt.Errorf("%w: %s without an active deployment", registry.ErrInvalidCandidate, c.Change)
	case prev != nil && c.Change == registry.ChangeInitial:
		return registry.Activation{}, fmt.Errorf("%w: INITIAL but %s/%s is already active", registry.ErrInvalidCandidate, c.Network, c.Name)
	case prev != nil && c.Change == registry.ChangeInPlace && prev.ContractID != c.ContractID:
		return registry.Activation{}, fmt.Errorf("%w: IN_PLACE requires the same contract id", registry.ErrInvalidCandidate)
	case prev != nil && c.Change == registry.ChangeNewInstance && prev.ContractID == c.ContractID:
		return registry.Activation{}, fmt.Errorf("%w: NEW_INSTANCE requires a different contract id", registry.ErrInvalidCandidate)
	}

	var maxGen int64
	if err := r.q.QueryRow(ctx, `SELECT COALESCE(max(generation), 0) FROM deployments WHERE network = $1 AND name = $2`,
		c.Network, c.Name).Scan(&maxGen); err != nil {
		return registry.Activation{}, mapError(err)
	}

	act := registry.Activation{}
	if prev != nil {
		// GREATEST keeps superseded_at >= activated_at even if the injected clock stepped back.
		tag, err := r.q.Exec(ctx, `
			UPDATE deployments SET status = 'SUPERSEDED', superseded_at = GREATEST($2::timestamptz, activated_at)
			WHERE id = $1 AND status = 'ACTIVE'`, prev.ID, now)
		if err != nil {
			return registry.Activation{}, mapError(err)
		}
		if tag.RowsAffected() != 1 {
			return registry.Activation{}, fmt.Errorf("storage: supersede affected %d rows", tag.RowsAffected())
		}
		sup, err := scanDeployment(r.q.QueryRow(ctx, `SELECT `+deploymentColumns+` FROM deployments WHERE id = $1`, prev.ID))
		if err != nil {
			return registry.Activation{}, mapError(err)
		}
		act.Superseded = &sup
	}

	continuity := c.Change == registry.ChangeInPlace
	nd, err := scanDeployment(r.q.QueryRow(ctx, `
		INSERT INTO deployments (network, name, contract_id, wasm_hash, generation, change_kind,
			state_continuity, status, artifact_hash, verified_ledger, activated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'ACTIVE', $8, $9, $10)
		RETURNING `+deploymentColumns,
		c.Network, c.Name, c.ContractID, c.WasmHash, maxGen+1, string(c.Change),
		continuity, c.ArtifactHash, int64(c.VerifiedLedger), now))
	if err != nil {
		return registry.Activation{}, mapError(err)
	}
	act.Deployment = nd

	var newRev int64
	if err := r.q.QueryRow(ctx, `UPDATE registry_revisions SET revision = revision + 1 WHERE id = 1 RETURNING revision`).Scan(&newRev); err != nil {
		return registry.Activation{}, mapError(err)
	}
	act.NewRevision = newRev
	return act, nil
}

// LoadActive implements storage.DeploymentRepo. One statement, so the revision
// and the rows come from the same snapshot.
func (r *deploymentRepo) LoadActive(ctx context.Context) (registry.View, error) {
	rows, err := r.q.Query(ctx, `
		SELECT r.revision, d.id, d.network, d.name, d.contract_id, d.wasm_hash, d.generation, d.change_kind,
		       d.state_continuity, d.status, d.artifact_hash, d.verified_ledger, d.activated_at, d.superseded_at
		FROM registry_revisions r
		LEFT JOIN deployments d ON d.status = 'ACTIVE'
		WHERE r.id = 1`)
	if err != nil {
		return registry.View{}, mapError(err)
	}
	defer rows.Close()

	view := registry.View{Deployments: map[registry.Key]registry.Deployment{}}
	for rows.Next() {
		var (
			revision     int64
			id           *string
			network      *string
			name         *string
			contractID   *string
			wasmHash     *string
			generation   *int64
			change       *string
			continuity   *bool
			status       *string
			artifactHash *string
			ledger       *int64
			activatedAt  *time.Time
			supersededAt *time.Time
		)
		if err := rows.Scan(&revision, &id, &network, &name, &contractID, &wasmHash, &generation, &change,
			&continuity, &status, &artifactHash, &ledger, &activatedAt, &supersededAt); err != nil {
			return registry.View{}, err
		}
		view.Revision = revision
		if id == nil {
			continue // revision row with no active deployments
		}
		d := registry.Deployment{
			ID: *id, Network: *network, Name: *name, ContractID: *contractID, WasmHash: *wasmHash,
			Generation: *generation, Change: registry.ChangeKind(*change), StateContinuity: *continuity,
			Status: registry.DeploymentStatus(*status), ArtifactHash: *artifactHash,
			VerifiedLedger: uint32(*ledger), ActivatedAt: *activatedAt, SupersededAt: supersededAt,
		}
		view.Deployments[registry.Key{Network: d.Network, Name: d.Name}] = d
	}
	if err := rows.Err(); err != nil {
		return registry.View{}, mapError(err)
	}
	return view, nil
}

// CurrentRevision implements storage.DeploymentRepo.
func (r *deploymentRepo) CurrentRevision(ctx context.Context) (int64, error) {
	var rev int64
	if err := r.q.QueryRow(ctx, `SELECT revision FROM registry_revisions WHERE id = 1`).Scan(&rev); err != nil {
		return 0, mapError(err)
	}
	return rev, nil
}

// History implements storage.DeploymentRepo.
func (r *deploymentRepo) History(ctx context.Context, network, name string) ([]registry.Deployment, error) {
	rows, err := r.q.Query(ctx, `SELECT `+deploymentColumns+` FROM deployments
		WHERE network = $1 AND name = $2 ORDER BY generation DESC`, network, name)
	if err != nil {
		return nil, mapError(err)
	}
	defer rows.Close()
	var out []registry.Deployment
	for rows.Next() {
		d, err := scanDeployment(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, mapError(rows.Err())
}

var _ storage.DeploymentRepo = (*deploymentRepo)(nil)
