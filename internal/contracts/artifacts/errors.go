package artifacts

import (
	"errors"
	"fmt"
	"strings"
)

// Sentinel errors. Every error returned by Parse is a *ParseError whose Kind
// is one of these values, so callers can use errors.Is for classification and
// errors.As to reach the field path.
var (
	// ErrEmptyInput means the input was empty or only whitespace. A file that
	// is being written in place can look like this for a moment.
	ErrEmptyInput = errors.New("artifacts: empty input")

	// ErrTooLarge means the input exceeds MaxSize.
	ErrTooLarge = errors.New("artifacts: input too large")

	// ErrMalformedJSON means the input is not syntactically valid JSON, or has
	// trailing data after the top-level value.
	ErrMalformedJSON = errors.New("artifacts: malformed JSON")

	// ErrTruncated is a more specific ErrMalformedJSON: the input ended in the
	// middle of a value. This is the signature of a half-written file.
	ErrTruncated = fmt.Errorf("%w: unexpected end of input", ErrMalformedJSON)

	// ErrTooDeep means the JSON nesting exceeds MaxDepth.
	ErrTooDeep = errors.New("artifacts: nesting too deep")

	// ErrDuplicateKey means an object contains the same key twice.
	// encoding/json silently keeps the last one; we refuse to guess.
	ErrDuplicateKey = errors.New("artifacts: duplicate key")

	// ErrMissingField means a required field is absent.
	ErrMissingField = errors.New("artifacts: missing required field")

	// ErrWrongType means a field has the wrong JSON type.
	ErrWrongType = errors.New("artifacts: wrong field type")

	// ErrUnsupportedVersion means "version" is not 1 or 2.
	ErrUnsupportedVersion = errors.New("artifacts: unsupported schema version")

	// ErrNoNetworks means "networks" is present but has no entries.
	ErrNoNetworks = errors.New("artifacts: no networks")

	// ErrInvalidContractID means a contractId is not a well-formed Soroban
	// contract strkey ('C' + 55 base32 characters).
	ErrInvalidContractID = errors.New("artifacts: invalid contract id")

	// ErrContractIDChecksum is a more specific ErrInvalidContractID: the shape
	// is right but the strkey checksum (or payload) does not verify.
	ErrContractIDChecksum = fmt.Errorf("%w: strkey checksum", ErrInvalidContractID)

	// ErrInvalidWasmHash means a wasmHash is not 64 lowercase hex characters.
	ErrInvalidWasmHash = errors.New("artifacts: invalid wasm hash")

	// ErrInvalidTimestamp means a timestamp is not RFC 3339.
	ErrInvalidTimestamp = errors.New("artifacts: invalid timestamp")

	// ErrInvalidEnum means a field holds a value outside its allowed set.
	ErrInvalidEnum = errors.New("artifacts: invalid enum value")

	// ErrInvalidValue means a field has the right type but an unacceptable
	// value (for example an empty string or a non-primitive deploy argument).
	ErrInvalidValue = errors.New("artifacts: invalid value")

	// ErrNetworkNotFound is returned by Snapshot lookups when the requested
	// network is not present in the artifact.
	ErrNetworkNotFound = errors.New("artifacts: network not found")

	// ErrContractNotFound is returned by Snapshot lookups when the requested
	// contract is not present in the network.
	ErrContractNotFound = errors.New("artifacts: contract not found")
)

// ParseError is the typed error returned by Parse.
//
// It never contains values taken from the input. Path holds JSON field names
// (including dynamic keys such as network and contract names, sanitized and
// length-capped); Detail is a fixed string chosen by this package.
type ParseError struct {
	// Kind is one of the package sentinels. errors.Is(err, Kind) is true.
	Kind error
	// Path is the dotted location of the offending field, for example
	// "networks.testnet.contracts.vault.contractId". Empty for whole-input
	// problems.
	Path string
	// Detail is a fixed, content-free explanation.
	Detail string
	// Offset is the byte offset for syntax errors; -1 when not applicable.
	Offset int64
	// Version is set only for ErrUnsupportedVersion: the version number found.
	// It is deliberately not part of Error().
	Version int64
}

// Error implements error. It contains field names and fixed text only.
func (e *ParseError) Error() string {
	var b strings.Builder
	b.WriteString(e.Kind.Error())
	if e.Path != "" {
		b.WriteString(" at ")
		b.WriteString(e.Path)
	}
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	if e.Offset >= 0 {
		fmt.Fprintf(&b, " (byte offset %d)", e.Offset)
	}
	return b.String()
}

// Unwrap lets errors.Is / errors.As see the Kind chain.
func (e *ParseError) Unwrap() error { return e.Kind }

// IsRetryable reports whether err looks like a transient read of a file that
// is still being written (empty, truncated or syntactically broken input).
// A watcher should retry these after a debounce instead of treating them as
// a permanent rejection. Schema violations are never retryable.
func IsRetryable(err error) bool {
	return errors.Is(err, ErrEmptyInput) || errors.Is(err, ErrMalformedJSON)
}

// sanitizeKey makes a dynamic JSON key safe to put in an error path: only a
// conservative character set survives, and the length is capped. This keeps
// log lines single-line and bounded no matter what the file contains.
func sanitizeKey(k string) string {
	const maxLen = 64
	var b strings.Builder
	n := 0
	for _, r := range k {
		if n >= maxLen {
			b.WriteString("...")
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '_', r == '-', r == '.', r == ':':
			b.WriteRune(r)
		default:
			b.WriteByte('?')
		}
		n++
	}
	return b.String()
}

func joinPath(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ".")
}
