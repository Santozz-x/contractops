package config

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
)

const redacted = "[REDACTED]"

// SecretURL holds a URL that may carry credentials or API keys (database URL,
// Redis URL, RPC URL). Every way of printing it (%v %+v %#v %s, String,
// json.Marshal, encoding.TextMarshaler, slog) yields a redacted form that
// keeps only scheme and host. The raw value is available only through Reveal,
// which callers use at the one place that dials the service.
type SecretURL struct{ raw string }

// NewSecretURL wraps raw.
func NewSecretURL(raw string) SecretURL { return SecretURL{raw: raw} }

// Reveal returns the raw URL. Never log the result.
func (u SecretURL) Reveal() string { return u.raw }

// IsSet reports whether a value is present.
func (u SecretURL) IsSet() bool { return u.raw != "" }

// String returns scheme://host[:port], plus "/[REDACTED]" when the URL has
// userinfo, a path or a query (any of which may hold a secret).
func (u SecretURL) String() string {
	if u.raw == "" {
		return "<unset>"
	}
	p, err := url.Parse(u.raw)
	if err != nil || p.Scheme == "" {
		return redacted
	}
	out := p.Scheme + "://" + p.Host
	if p.User != nil || (p.Path != "" && p.Path != "/") || p.RawQuery != "" || p.Fragment != "" {
		out += "/" + redacted
	}
	return out
}

// Format implements fmt.Formatter so that no verb can reach the raw value.
func (u SecretURL) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(u.String())) }

// GoString implements fmt.GoStringer.
func (u SecretURL) GoString() string { return u.String() }

// MarshalJSON implements json.Marshaler.
func (u SecretURL) MarshalJSON() ([]byte, error) { return json.Marshal(u.String()) }

// MarshalText implements encoding.TextMarshaler.
func (u SecretURL) MarshalText() ([]byte, error) { return []byte(u.String()), nil }

// LogValue implements slog.LogValuer.
func (u SecretURL) LogValue() slog.Value { return slog.StringValue(u.String()) }

// Secret holds secret bytes (a signing key read from its source). It is only
// created by SignerSource.Load. All printing is redacted.
type Secret struct{ b []byte }

// Reveal returns the secret bytes. The caller must not retain or log them and
// should call Zero when done.
func (s Secret) Reveal() []byte { return s.b }

// Len returns the secret length (safe to log).
func (s Secret) Len() int { return len(s.b) }

// Zero overwrites the secret bytes.
func (s Secret) Zero() {
	for i := range s.b {
		s.b[i] = 0
	}
}

// String implements fmt.Stringer.
func (s Secret) String() string { return redacted }

// Format implements fmt.Formatter.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(redacted)) }

// GoString implements fmt.GoStringer.
func (s Secret) GoString() string { return redacted }

// MarshalJSON implements json.Marshaler.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// MarshalText implements encoding.TextMarshaler.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }
