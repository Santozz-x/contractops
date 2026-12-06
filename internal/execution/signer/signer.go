// Package signer is the only place that holds key material. It never trusts
// its caller: every request is re-validated against a signing policy and the
// transaction hash is recomputed before anything is signed.
package signer

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stellar/go-stellar-sdk/keypair"
	"github.com/stellar/go-stellar-sdk/txnbuild"
	"github.com/stellar/go-stellar-sdk/xdr"

	"contractops/internal/clock"
	"contractops/internal/config"
	"contractops/internal/security"
	"contractops/internal/storage"
)

// Request is what the executor asks the signer to sign.
type Request struct {
	Key               security.KeyRef
	NetworkPassphrase string
	EnvelopeXDR       string // unsigned envelope, base64
	TxHash            string // expected hash, hex
	OperationID       string // for audit only
}

// Signer signs a transaction hash for a logical key.
type Signer interface {
	// PublicKey returns the G... address of the key (the transaction source account).
	PublicKey(ctx context.Context, ref security.KeyRef) (string, error)
	// Sign independently re-validates req and refuses if anything is off.
	Sign(ctx context.Context, req Request) (xdr.DecoratedSignature, error)
}

// Errors.
var (
	// ErrPolicyRefused: the request violates the signing policy. Permanent.
	ErrPolicyRefused = errors.New("signer: request refused by signing policy")
	// ErrUnknownKey: no key is configured for the reference. Permanent.
	ErrUnknownKey = errors.New("signer: unknown key reference")
)

// Policy is the independent rule set applied right before signing.
type Policy struct {
	// MaxFee caps the total fee (inclusion + resource) in stroops. Required.
	MaxFee int64
	// MaxTTL caps how far in the future the transaction's max time may be. Required.
	MaxTTL time.Duration
	// AllowContract says whether the signer may sign calls to a contract id.
	// Deny by default: nil refuses everything.
	AllowContract func(contractID string) bool
}

// key hides key material from fmt, logs and JSON.
type key struct{ kp *keypair.Full }

func (key) String() string               { return "[REDACTED KEY]" }
func (key) GoString() string             { return "[REDACTED KEY]" }
func (key) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte("[REDACTED KEY]")) }
func (key) MarshalJSON() ([]byte, error) { return []byte(`"[REDACTED KEY]"`), nil }

// FileSigner holds keys loaded at start from a mounted secret file or an
// environment variable (never from request data). Intended for dev/testnet;
// a KMS/HSM adapter would implement the same Signer interface.
type FileSigner struct {
	passphrase string
	policy     Policy
	clk        clock.Clock
	audit      storage.AuditRepo
	keys       map[security.KeyRef]key
}

var _ Signer = (*FileSigner)(nil)

// NewFileSigner returns a signer with no keys. audit is required: a signer that
// cannot record what it signs refuses to sign.
func NewFileSigner(passphrase string, policy Policy, clk clock.Clock, audit storage.AuditRepo) (*FileSigner, error) {
	if passphrase == "" || policy.MaxFee <= 0 || policy.MaxTTL <= 0 || audit == nil || clk == nil {
		return nil, errors.New("signer: passphrase, policy limits, clock and audit are required")
	}
	return &FileSigner{passphrase: passphrase, policy: policy, clk: clk, audit: audit, keys: map[security.KeyRef]key{}}, nil
}

// AddKey registers the secret seed under a logical name and wipes the secret.
func (s *FileSigner) AddKey(ref security.KeyRef, seed config.Secret) error {
	defer seed.Zero()
	if err := ref.Validate(); err != nil {
		return err
	}
	kp, err := keypair.ParseFull(string(seed.Reveal()))
	if err != nil {
		return errors.New("signer: secret is not a valid Stellar seed")
	}
	s.keys[ref] = key{kp: kp}
	return nil
}

// PublicKey implements Signer.
func (s *FileSigner) PublicKey(_ context.Context, ref security.KeyRef) (string, error) {
	k, ok := s.keys[ref]
	if !ok {
		return "", ErrUnknownKey
	}
	return k.kp.Address(), nil
}

func refuse(code string) error { return fmt.Errorf("%w: %s", ErrPolicyRefused, code) }

// Sign implements Signer.
func (s *FileSigner) Sign(ctx context.Context, req Request) (xdr.DecoratedSignature, error) {
	k, ok := s.keys[req.Key]
	if !ok {
		return xdr.DecoratedSignature{}, ErrUnknownKey
	}
	details, err := s.check(k, req)
	if err != nil {
		s.record(ctx, "sign.refused", req, details, err)
		return xdr.DecoratedSignature{}, err
	}
	// Fail closed: no audit record, no signature.
	if aerr := s.record(ctx, "sign.request", req, details, nil); aerr != nil {
		return xdr.DecoratedSignature{}, fmt.Errorf("%w: audit unavailable", ErrPolicyRefused)
	}
	raw, err := hexTo32(req.TxHash)
	if err != nil {
		return xdr.DecoratedSignature{}, refuse("BAD_HASH")
	}
	sig, err := k.kp.SignDecorated(raw[:])
	if err != nil {
		return xdr.DecoratedSignature{}, errors.New("signer: signing failed")
	}
	return sig, nil
}

// check re-validates everything from the envelope itself. It returns audit
// details (never secrets) even when it refuses.
func (s *FileSigner) check(k key, req Request) (map[string]any, error) {
	details := map[string]any{"key": string(req.Key), "tx_hash": req.TxHash}
	if req.NetworkPassphrase != s.passphrase {
		return details, refuse("WRONG_NETWORK")
	}
	g, err := txnbuild.TransactionFromXDR(req.EnvelopeXDR)
	if err != nil {
		return details, refuse("UNDECODABLE_ENVELOPE")
	}
	tx, ok := g.Transaction()
	if !ok {
		return details, refuse("FEE_BUMP_NOT_ALLOWED")
	}
	if len(tx.Signatures()) != 0 {
		return details, refuse("ALREADY_SIGNED")
	}
	if tx.SourceAccount().AccountID != k.kp.Address() {
		return details, refuse("SOURCE_NOT_SIGNING_KEY")
	}
	ops := tx.Operations()
	if len(ops) != 1 {
		return details, refuse("EXPECTED_ONE_OPERATION")
	}
	inv, ok := ops[0].(*txnbuild.InvokeHostFunction)
	if !ok || inv.HostFunction.Type != xdr.HostFunctionTypeHostFunctionTypeInvokeContract || inv.HostFunction.InvokeContract == nil {
		return details, refuse("ONLY_CONTRACT_INVOCATION")
	}
	if op := inv.SourceAccount; op != "" && op != k.kp.Address() {
		return details, refuse("OPERATION_SOURCE_DIFFERS")
	}
	ic := inv.HostFunction.InvokeContract
	contractID, err := ic.ContractAddress.String()
	if err != nil || ic.ContractAddress.Type != xdr.ScAddressTypeScAddressTypeContract {
		return details, refuse("BAD_CONTRACT_ADDRESS")
	}
	details["contract_id"], details["function"] = contractID, string(ic.FunctionName)
	if s.policy.AllowContract == nil || !s.policy.AllowContract(contractID) {
		return details, refuse("CONTRACT_NOT_ALLOWED")
	}
	for _, a := range inv.Auth {
		if a.Credentials.Type != xdr.SorobanCredentialsTypeSorobanCredentialsSourceAccount {
			return details, refuse("EXTRA_SIGNER_AUTH")
		}
	}
	if fee := tx.MaxFee(); fee <= 0 || fee > s.policy.MaxFee {
		return details, refuse("FEE_ABOVE_CAP")
	}
	tb := tx.Timebounds()
	now := s.clk.Now()
	if tb.MaxTime == 0 || tb.MaxTime <= now.Unix() || time.Unix(tb.MaxTime, 0).After(now.Add(s.policy.MaxTTL)) {
		return details, refuse("TIME_BOUNDS_OUT_OF_POLICY")
	}
	hash, err := tx.HashHex(s.passphrase)
	if err != nil || hash != req.TxHash {
		return details, refuse("HASH_MISMATCH")
	}
	return details, nil
}

func (s *FileSigner) record(ctx context.Context, action string, req Request, details map[string]any, cause error) error {
	if cause != nil {
		details["refusal"] = cause.Error()
	}
	return s.audit.Append(ctx, storage.AuditEvent{
		Actor: "signer", Action: action, EntityType: "transaction", EntityID: req.TxHash,
		OperationID: req.OperationID, Details: details,
	})
}

func hexTo32(h string) ([32]byte, error) {
	var out [32]byte
	if len(h) != 64 {
		return out, errors.New("bad length")
	}
	for i := 0; i < 32; i++ {
		var v byte
		for _, c := range h[i*2 : i*2+2] {
			v <<= 4
			switch {
			case c >= '0' && c <= '9':
				v |= byte(c - '0')
			case c >= 'a' && c <= 'f':
				v |= byte(c-'a') + 10
			default:
				return out, errors.New("bad hex")
			}
		}
		out[i] = v
	}
	return out, nil
}
