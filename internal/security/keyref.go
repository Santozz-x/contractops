// Package security holds small types shared by the API, policies and signer.
package security

import (
	"errors"
	"regexp"
)

// KeyRef is the LOGICAL name of a signing key (for example "service"). It never
// carries key material: only the signer implementation can turn it into a key.
type KeyRef string

var keyRefShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)

// ErrInvalidKeyRef is returned for names that are not safe logical key names.
var ErrInvalidKeyRef = errors.New("security: invalid key reference")

// Validate checks the shape. A seed ("S...") or an address ("G...") must never be
// accepted here: both start with an uppercase letter, which the shape rejects.
func (k KeyRef) Validate() error {
	if !keyRefShape.MatchString(string(k)) {
		return ErrInvalidKeyRef
	}
	return nil
}

// String implements fmt.Stringer.
func (k KeyRef) String() string { return string(k) }
