package api

import (
	"encoding/json"
	"time"

	"contractops/internal/contracts/registry"
	"contractops/internal/storage"
)

type deploymentView struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	Network         string     `json:"network"`
	ContractID      string     `json:"contract_id"`
	WasmHash        string     `json:"wasm_hash"`
	Generation      int64      `json:"generation"`
	Change          string     `json:"change"`
	StateContinuity bool       `json:"state_continuity"`
	Status          string     `json:"status"`
	ArtifactHash    string     `json:"artifact_hash,omitempty"`
	VerifiedLedger  uint32     `json:"verified_ledger,omitempty"`
	ActivatedAt     time.Time  `json:"activated_at"`
	SupersededAt    *time.Time `json:"superseded_at,omitempty"`
}

func toDeploymentView(d registry.Deployment) deploymentView {
	return deploymentView{ID: d.ID, Name: d.Name, Network: d.Network, ContractID: d.ContractID, WasmHash: d.WasmHash,
		Generation: d.Generation, Change: string(d.Change), StateContinuity: d.StateContinuity, Status: string(d.Status),
		ArtifactHash: d.ArtifactHash, VerifiedLedger: d.VerifiedLedger, ActivatedAt: d.ActivatedAt, SupersededAt: d.SupersededAt}
}

type contractView struct {
	deploymentView
	// AllowedMethods are the methods the calling client may invoke.
	AllowedMethods []string `json:"allowed_methods"`
}

type pinnedView struct {
	DeploymentID string `json:"deployment_id"`
	ContractID   string `json:"contract_id"`
	WasmHash     string `json:"wasm_hash"`
}

type transactionView struct {
	Hash          string     `json:"hash"`
	SourceAccount string     `json:"source_account"`
	Sequence      int64      `json:"sequence"`
	MaxTime       int64      `json:"max_time"`
	SendOutcome   string     `json:"send_outcome,omitempty"`
	SendCount     int        `json:"send_count"`
	LastSentAt    *time.Time `json:"last_sent_at,omitempty"`
}

type errorView struct {
	Code   string `json:"code"`
	Detail string `json:"detail,omitempty"`
}

type linksView struct {
	Self   string `json:"self"`
	Events string `json:"events"`
}

type operationView struct {
	ID          string           `json:"id"`
	State       string           `json:"state"`
	Terminal    bool             `json:"terminal"`
	Network     string           `json:"network"`
	Contract    string           `json:"contract"`
	Method      string           `json:"method"`
	Args        json.RawMessage  `json:"args"`
	Attempt     int              `json:"attempt"`
	Pinned      *pinnedView      `json:"pinned,omitempty"`
	Transaction *transactionView `json:"transaction,omitempty"`
	ResultXDR   string           `json:"result_xdr,omitempty"`
	Error       *errorView       `json:"error,omitempty"`
	CreatedAt   time.Time        `json:"created_at"`
	UpdatedAt   time.Time        `json:"updated_at"`
	CompletedAt *time.Time       `json:"completed_at,omitempty"`
	Links       linksView        `json:"links"`
}

func toOperationView(o storage.Operation) operationView {
	v := operationView{
		ID: o.ID, State: string(o.State), Terminal: o.State.Terminal(), Network: o.Network, Contract: o.ContractName,
		Method: o.Method, Args: o.Args, Attempt: o.Attempt, ResultXDR: o.ResultXDR,
		CreatedAt: o.CreatedAt, UpdatedAt: o.UpdatedAt, CompletedAt: o.CompletedAt,
		Links: linksView{Self: BasePath + "/operations/" + o.ID, Events: BasePath + "/operations/" + o.ID + "/events"},
	}
	if len(v.Args) == 0 {
		v.Args = json.RawMessage("[]")
	}
	if o.Pinned() {
		v.Pinned = &pinnedView{DeploymentID: o.DeploymentID, ContractID: o.ContractID, WasmHash: o.WasmHash}
	}
	if o.TxHash != "" {
		v.Transaction = &transactionView{Hash: o.TxHash, SourceAccount: o.SourceAccount, Sequence: o.Sequence, MaxTime: o.MaxTime,
			SendOutcome: o.SendOutcome, SendCount: o.SendCount, LastSentAt: o.LastSentAt}
	}
	if o.ErrorCode != "" {
		v.Error = &errorView{Code: o.ErrorCode, Detail: o.ErrorDetail}
	}
	return v
}

type eventView struct {
	From       string    `json:"from,omitempty"`
	To         string    `json:"to"`
	Attempt    int       `json:"attempt"`
	ReasonCode string    `json:"reason_code"`
	Detail     string    `json:"detail,omitempty"`
	Actor      string    `json:"actor"`
	OccurredAt time.Time `json:"occurred_at"`
}

func toEventView(e storage.OperationEvent) eventView {
	return eventView{From: string(e.From), To: string(e.To), Attempt: e.Attempt, ReasonCode: e.ReasonCode,
		Detail: e.Detail, Actor: e.Actor, OccurredAt: e.OccurredAt}
}
