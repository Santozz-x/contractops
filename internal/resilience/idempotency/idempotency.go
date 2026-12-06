// Package idempotency guards request-level idempotency: the same
// (principal, key) with the same request returns the same operation, and the
// same key with a different request is refused. It is backed by PostgreSQL
// (UNIQUE (principal, idempotency_key)), never by Redis.
//
// It does not protect the transaction itself. That is the persisted
// transaction hash plus the per-account lease (docs/interfaces.md 9.2).
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Status of a record.
type Status string

const (
	Pending   Status = "PENDING"
	Completed Status = "COMPLETED"
)

// Record is one stored idempotency key.
type Record struct {
	Principal   string
	Key         string
	Fingerprint string
	// OperationID is empty until Attach.
	OperationID string
	Status      Status
	// ResponseStatus and ResponseBody are the stored response snapshot (Completed only).
	ResponseStatus int
	ResponseBody   json.RawMessage
	CreatedAt      time.Time
	ExpiresAt      time.Time
}

// Errors.
var (
	// ErrFingerprintMismatch: the key was already used with a different request.
	ErrFingerprintMismatch = errors.New("idempotency: key reused with a different request")
	// ErrNotFound: no record for the key (or it expired).
	ErrNotFound = errors.New("idempotency: no such key")
	// ErrAlreadyAttached: the record already points at an operation.
	ErrAlreadyAttached = errors.New("idempotency: record already attached to an operation")
)

// Store persists records. Implementations must make Begin atomic.
type Store interface {
	// Begin atomically creates the record, or returns the existing one with
	// created == false. An existing record whose fingerprint differs yields
	// ErrFingerprintMismatch. An expired record is replaced.
	Begin(ctx context.Context, principal, key, fingerprint string) (rec Record, created bool, err error)
	// Attach links the record to the operation created for it. Call it in the
	// same database transaction as the operation insert. Write-once.
	Attach(ctx context.Context, principal, key, operationID string) error
	// Complete stores the response snapshot. Immutable afterwards.
	Complete(ctx context.Context, principal, key string, status int, body json.RawMessage) error
	// Get returns the record, or ErrNotFound.
	Get(ctx context.Context, principal, key string) (Record, error)
	// Purge deletes expired records and returns how many.
	Purge(ctx context.Context) (int, error)
}

// Fingerprint is the hex SHA-256 over the canonical form of the request. Two
// requests that mean the same thing (same JSON up to key order and whitespace)
// have the same fingerprint; anything that changes the effect changes it.
func Fingerprint(network, contract, method string, args json.RawMessage, keyRef string) (string, error) {
	var canonArgs any
	if len(bytes.TrimSpace(args)) == 0 {
		canonArgs = []any{}
	} else {
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.UseNumber()
		if err := dec.Decode(&canonArgs); err != nil {
			return "", fmt.Errorf("idempotency: args are not JSON: %w", err)
		}
		if dec.More() {
			return "", errors.New("idempotency: args hold more than one JSON value")
		}
	}
	// A struct, not a map: field order is fixed; nested map keys are sorted by encoding/json.
	raw, err := json.Marshal(struct {
		Network  string `json:"network"`
		Contract string `json:"contract"`
		Method   string `json:"method"`
		Args     any    `json:"args"`
		KeyRef   string `json:"key_ref"`
	}{network, contract, method, canonArgs, keyRef})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
