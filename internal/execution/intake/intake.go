// Package intake turns an API request into exactly one operation, however many
// times the request is sent. It is the only writer of RECEIVED operations.
package intake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"contractops/internal/execution/builder"
	"contractops/internal/resilience/idempotency"
	"contractops/internal/security"
	"contractops/internal/storage"
)

// Request is a validated-by-the-caller request. Everything in it is decided
// server-side (principal from authentication, KeyRef from policy), never by the model.
type Request struct {
	Principal      string
	IdempotencyKey string
	Network        string
	ContractName   string
	Method         string
	Args           json.RawMessage
	KeyRef         security.KeyRef
	// Actor is recorded on the creation event. Default "api".
	Actor string
}

// Result of Submit.
type Result struct {
	Operation storage.Operation
	// Created is false when the request was a replay of an earlier one.
	Created bool
}

// ErrInvalid wraps a request that can never become an operation.
var ErrInvalid = errors.New("intake: invalid request")

// Service creates operations idempotently.
type Service struct{ uow storage.UnitOfWork }

// New returns a Service.
func New(uow storage.UnitOfWork) *Service { return &Service{uow: uow} }

// Submit creates the operation, or returns the one created by an earlier
// identical request (same principal, key and fingerprint). The same key with a
// different request returns idempotency.ErrFingerprintMismatch. The record and
// the operation are written in one database transaction: a failed creation
// leaves no record behind, so the caller can fix the request and reuse the key.
func (s *Service) Submit(ctx context.Context, req Request) (Result, error) {
	if req.Principal == "" || req.IdempotencyKey == "" || len(req.IdempotencyKey) > 255 || len(req.Principal) > 255 {
		return Result{}, fmt.Errorf("%w: principal and an idempotency key (1-255 characters) are required", ErrInvalid)
	}
	if req.Network == "" || req.ContractName == "" || req.Method == "" {
		return Result{}, fmt.Errorf("%w: network, contract and method are required", ErrInvalid)
	}
	if err := req.KeyRef.Validate(); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	if _, err := builder.ParseArgs(req.Args); err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	fp, err := idempotency.Fingerprint(req.Network, req.ContractName, req.Method, req.Args, string(req.KeyRef))
	if err != nil {
		return Result{}, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	actor := req.Actor
	if actor == "" {
		actor = "api"
	}

	var res Result
	err = s.uow.WithTx(ctx, func(ctx context.Context, r storage.Repos) error {
		rec, created, err := r.Idempotency().Begin(ctx, req.Principal, req.IdempotencyKey, fp)
		if err != nil {
			return err
		}
		if !created {
			if rec.OperationID == "" {
				return errors.New("intake: idempotency record has no operation") // cannot happen: written in one transaction
			}
			op, err := r.Operations().Get(ctx, rec.OperationID)
			if err != nil {
				return err
			}
			res = Result{Operation: op}
			return nil
		}
		op, err := r.Operations().Create(ctx, storage.NewOperation{
			Principal: req.Principal, IdempotencyKey: req.IdempotencyKey, Network: req.Network,
			ContractName: req.ContractName, Method: req.Method, Args: req.Args, KeyRef: req.KeyRef, Actor: actor})
		if err != nil {
			return err
		}
		if err := r.Idempotency().Attach(ctx, req.Principal, req.IdempotencyKey, op.ID); err != nil {
			return err
		}
		res = Result{Operation: op, Created: true}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}
