// Package opfix builds operations in a throwaway PostgreSQL database for the
// tests of the execution packages. Test code only.
package opfix

import (
	"context"
	"testing"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/execution/operation"
	"contractops/internal/storage"
	"contractops/internal/storage/postgres"
	"contractops/internal/testutil/pgtest"
)

// Values used by the fixtures.
const (
	ContractID = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
	WasmV1     = "3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469"
	WasmV2     = "07b53bef0b81aabb9eb6adf186acc069851825798ac54252f1346c35313c54d7"
	Artifact1  = "1111111111111111111111111111111111111111111111111111111111111111"
	Artifact2  = "2222222222222222222222222222222222222222222222222222222222222222"
)

// Fixture is a migrated database with one ACTIVE deployment (payment_vault on testnet).
type Fixture struct {
	DB         *postgres.DB
	Deployment registry.Deployment
}

// New creates the database (skips the test when no server is configured).
func New(t testing.TB) *Fixture {
	t.Helper()
	db := pgtest.New(t)
	f := &Fixture{DB: db}
	f.Deployment = f.Activate(t, registry.ChangeInitial, ContractID, WasmV1, Artifact1, 0)
	return f
}

// Activate inserts a deployment through the repository.
func (f *Fixture) Activate(t testing.TB, change registry.ChangeKind, cid, wasm, art string, base int64) registry.Deployment {
	t.Helper()
	var act registry.Activation
	err := f.DB.WithTx(context.Background(), func(ctx context.Context, r storage.Repos) error {
		var err error
		act, err = r.Deployments().Activate(ctx, registry.Candidate{Network: "testnet", Name: "payment_vault", ContractID: cid,
			WasmHash: wasm, ArtifactHash: art, Change: change, VerifiedLedger: 100, BaseRevision: base}, time.Now())
		return err
	})
	if err != nil {
		t.Fatalf("opfix: activate: %v", err)
	}
	return act.Deployment
}

// Ops returns the operation repository.
func (f *Fixture) Ops() storage.OperationRepo { return f.DB.Repos().Operations() }

// Create inserts a RECEIVED operation calling deposit.
func (f *Fixture) Create(t testing.TB, key string) storage.Operation {
	t.Helper()
	return f.CreateOp(t, storage.NewOperation{IdempotencyKey: key})
}

// CreateOp inserts a RECEIVED operation; empty fields of n get deposit defaults.
func (f *Fixture) CreateOp(t testing.TB, n storage.NewOperation) storage.Operation {
	t.Helper()
	def := func(dst *string, v string) {
		if *dst == "" {
			*dst = v
		}
	}
	def(&n.Principal, "agent-1")
	def(&n.Network, "testnet")
	def(&n.ContractName, "payment_vault")
	def(&n.Method, "deposit")
	def(&n.Actor, "test")
	if n.KeyRef == "" {
		n.KeyRef = "service"
	}
	if len(n.Args) == 0 {
		n.Args = []byte(`[{"type":"address","value":"GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"},{"type":"i128","value":"5"}]`)
	}
	op, err := f.Ops().Create(context.Background(), n)
	if err != nil {
		t.Fatalf("opfix: create: %v", err)
	}
	return op
}

// Move applies a transition and fails the test on error.
func (f *Fixture) Move(t testing.TB, id string, from, to operation.State, d operation.Data) {
	t.Helper()
	if err := f.Ops().Transition(context.Background(), id, from, to, d); err != nil {
		t.Fatalf("opfix: %s -> %s: %v", from, to, err)
	}
}

// Tx describes the transaction written by the send commit.
type Tx struct {
	Hash           string
	Account        string
	MaxTime        int64
	MaxLedger      uint32
	SubmittedAfter uint32
}

// ToSubmitted drives a new operation to SUBMITTED and records the send outcome
// ("" leaves it as never sent).
func (f *Fixture) ToSubmitted(t testing.TB, key string, tx Tx, outcome string) storage.Operation {
	t.Helper()
	op := f.Create(t, key)
	f.Move(t, op.ID, operation.Received, operation.Validating, operation.Data{Actor: "w", ReasonCode: "CLAIMED"})
	f.Move(t, op.ID, operation.Validating, operation.Simulating, operation.Data{Actor: "w", ReasonCode: "VALIDATED",
		DeploymentID: f.Deployment.ID, ContractID: f.Deployment.ContractID, WasmHash: f.Deployment.WasmHash, SourceAccount: tx.Account})
	f.Move(t, op.ID, operation.Simulating, operation.Signing, operation.Data{Actor: "w", ReasonCode: "SIMULATED"})
	f.Move(t, op.ID, operation.Signing, operation.Submitted, operation.Data{Actor: "w", ReasonCode: "SIGNED", TxHash: tx.Hash,
		SignedEnvelopeXDR: "AAAA", Sequence: 10, MaxTime: tx.MaxTime, MaxLedger: tx.MaxLedger, SubmittedAfterLedger: tx.SubmittedAfter})
	if outcome != "" {
		if err := f.Ops().RecordSend(context.Background(), op.ID, 1, storage.SendRecord{Outcome: outcome, At: time.Now()}); err != nil {
			t.Fatalf("opfix: record send: %v", err)
		}
	}
	got, err := f.Ops().Get(context.Background(), op.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}
