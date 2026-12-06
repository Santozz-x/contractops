package api

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"contractops/internal/security"
)

// TokenPrefix marks ContractOps API tokens so that they are easy to spot in
// secret scanners. The token is random; the prefix carries no information.
const TokenPrefix = "ctk_"

const maxTokenLen = 256

var (
	clientIDShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	methodShape   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)
	contractShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	hex64         = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Allow lets a client call some methods of one contract.
type Allow struct {
	Contract string   `json:"contract"`
	Methods  []string `json:"methods"`
}

// Client is one authorised API client. KeyRef is the logical signing key the
// worker will use for this client's operations: it is decided here, by the
// operator, never by the request.
type Client struct {
	ID          string          `json:"id"`
	TokenSHA256 string          `json:"token_sha256"`
	KeyRef      security.KeyRef `json:"key_ref"`
	Allow       []Allow         `json:"allow"`
	// RatePerMinute and Burst feed the per-client token bucket.
	RatePerMinute int `json:"rate_per_minute"`
	Burst         int `json:"burst"`
	// Admin clients may read /system/status. They get no extra power over operations.
	Admin bool `json:"admin"`

	allowed map[string]map[string]struct{}
	hash    [32]byte
}

// Allows reports whether the client may call method on contract.
func (c *Client) Allows(contract, method string) bool {
	m, ok := c.allowed[contract]
	if !ok {
		return false
	}
	_, ok = m[method]
	return ok
}

// AllowedMethods returns the methods the client may call on contract (sorted by the file order).
func (c *Client) AllowedMethods(contract string) []string {
	for _, a := range c.Allow {
		if a.Contract == contract {
			return append([]string(nil), a.Methods...)
		}
	}
	return []string{}
}

// ClientStore holds the authorised clients. It never holds a raw token.
type ClientStore struct{ clients []*Client }

// ErrClientsFile wraps every problem with the clients file. Messages name the
// field and client index, never a value.
var ErrClientsFile = errors.New("api: invalid clients file")

type clientsFile struct {
	Clients []*Client `json:"clients"`
}

// LoadClients reads and validates the clients file.
func LoadClients(path string) (*ClientStore, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open %s", ErrClientsFile, path)
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s", ErrClientsFile, path)
	}
	return ParseClients(raw)
}

// ParseClients validates the JSON form of the clients file.
func ParseClients(raw []byte) (*ClientStore, error) {
	var cf clientsFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a raw "token" field is refused, not silently ignored
	if err := dec.Decode(&cf); err != nil {
		return nil, fmt.Errorf("%w: not valid JSON of the expected shape (%s)", ErrClientsFile, shortJSONError(err))
	}
	if dec.More() {
		return nil, fmt.Errorf("%w: trailing data after the JSON document", ErrClientsFile)
	}
	if len(cf.Clients) == 0 {
		return nil, fmt.Errorf("%w: no clients defined", ErrClientsFile)
	}
	ids := map[string]bool{}
	hashes := map[string]bool{}
	for i, c := range cf.Clients {
		where := fmt.Sprintf("clients[%d]", i)
		if c == nil || !clientIDShape.MatchString(c.ID) {
			return nil, fmt.Errorf("%w: %s.id must be 1-64 characters of lowercase letters, digits, '.', '_', '-'", ErrClientsFile, where)
		}
		if ids[c.ID] {
			return nil, fmt.Errorf("%w: %s.id is not unique", ErrClientsFile, where)
		}
		ids[c.ID] = true
		if !hex64.MatchString(c.TokenSHA256) {
			return nil, fmt.Errorf("%w: %s.token_sha256 must be 64 lowercase hex characters (the SHA-256 of the token, never the token)", ErrClientsFile, where)
		}
		if hashes[c.TokenSHA256] {
			return nil, fmt.Errorf("%w: %s.token_sha256 is shared with another client", ErrClientsFile, where)
		}
		hashes[c.TokenSHA256] = true
		b, _ := hex.DecodeString(c.TokenSHA256)
		copy(c.hash[:], b)
		if err := c.KeyRef.Validate(); err != nil {
			return nil, fmt.Errorf("%w: %s.key_ref is not a logical key name", ErrClientsFile, where)
		}
		if len(c.Allow) == 0 {
			return nil, fmt.Errorf("%w: %s.allow must list at least one contract and method (deny by default)", ErrClientsFile, where)
		}
		c.allowed = map[string]map[string]struct{}{}
		for j, a := range c.Allow {
			aw := fmt.Sprintf("%s.allow[%d]", where, j)
			if !contractShape.MatchString(a.Contract) {
				return nil, fmt.Errorf("%w: %s.contract is not a valid contract name", ErrClientsFile, aw)
			}
			if len(a.Methods) == 0 {
				return nil, fmt.Errorf("%w: %s.methods must not be empty", ErrClientsFile, aw)
			}
			if c.allowed[a.Contract] == nil {
				c.allowed[a.Contract] = map[string]struct{}{}
			}
			for _, m := range a.Methods {
				if !methodShape.MatchString(m) {
					return nil, fmt.Errorf("%w: %s has a method that is not a valid contract function name", ErrClientsFile, aw)
				}
				c.allowed[a.Contract][m] = struct{}{}
			}
		}
		if c.RatePerMinute == 0 {
			c.RatePerMinute = 60
		}
		if c.Burst == 0 {
			c.Burst = 10
		}
		if c.RatePerMinute < 1 || c.RatePerMinute > 6000 || c.Burst < 1 || c.Burst > 1000 {
			return nil, fmt.Errorf("%w: %s rate_per_minute must be 1-6000 and burst 1-1000", ErrClientsFile, where)
		}
	}
	return &ClientStore{clients: cf.Clients}, nil
}

func shortJSONError(err error) string {
	msg := err.Error()
	// Decoder errors name fields and types, never values; still cap the length.
	if len(msg) > 120 {
		msg = msg[:120]
	}
	return msg
}

// Authenticate finds the client for a bearer token. It compares against every
// client and does not stop at the first match, so the time taken does not
// reveal which client (or how many) matched.
func (s *ClientStore) Authenticate(token string) (*Client, bool) {
	if token == "" || len(token) > maxTokenLen {
		return nil, false
	}
	sum := sha256.Sum256([]byte(token))
	var found *Client
	for _, c := range s.clients {
		if subtle.ConstantTimeCompare(sum[:], c.hash[:]) == 1 {
			found = c
		}
	}
	return found, found != nil
}

// IDs lists the client ids (for logs).
func (s *ClientStore) IDs() []string {
	out := make([]string, len(s.clients))
	for i, c := range s.clients {
		out[i] = c.ID
	}
	return out
}

// NewToken returns a fresh random token and the value to put in the clients file.
func NewToken() (token, sha256Hex string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", err
	}
	token = TokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	return token, HashToken(token), nil
}

// HashToken is the hex SHA-256 stored in the clients file.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return hex.EncodeToString(sum[:])
}
