package artifacts

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/stellar/go-stellar-sdk/strkey"
)

var (
	contractIDShape = regexp.MustCompile(`^C[A-Z2-7]{55}$`)
	wasmHashShape   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ContentHash returns the lowercase hex SHA-256 of data. It works on any
// bytes, including input that Parse rejects, so a watcher can remember "I
// already rejected this exact content" without re-parsing.
func ContentHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Parse strictly validates the bytes of a caatinga.artifacts.json file and
// returns a typed Snapshot. On failure the error is always a *ParseError.
//
// Policy (see doc.go for the reasoning):
//   - structural violations are rejected: bad JSON, duplicate keys, wrong
//     types, missing required fields, bad strkeys/hashes/timestamps/enums,
//     unsupported version;
//   - unknown fields are tolerated and reported in Snapshot.UnknownFields;
//   - explicit JSON null on an optional field is treated as absent.
func Parse(data []byte) (*Snapshot, error) {
	if len(data) > MaxSize {
		return nil, &ParseError{Kind: ErrTooLarge, Detail: "input exceeds size limit", Offset: -1}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, &ParseError{Kind: ErrEmptyInput, Offset: -1}
	}
	if err := checkStructure(data); err != nil {
		return nil, err
	}
	// Belt and braces: the streaming pass above is what classifies errors,
	// this guarantees encoding/json will accept what we hand it below.
	if !json.Valid(data) {
		return nil, &ParseError{Kind: ErrMalformedJSON, Detail: "invalid JSON", Offset: -1}
	}

	p := &parser{}
	snap, err := p.parseRoot(data)
	if err != nil {
		return nil, err
	}
	snap.ContentHash = ContentHash(data)
	sort.Strings(p.unknown)
	snap.UnknownFields = p.unknown
	return snap, nil
}

// ---------------------------------------------------------------------------
// Pass 1: syntax, nesting depth, duplicate keys.
// ---------------------------------------------------------------------------

type frame struct {
	isObject  bool
	expectKey bool
	curKey    string
	keys      map[string]struct{}
}

func checkStructure(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	var stack []*frame
	started := false

	pathOf := func() string {
		var parts []string
		for _, f := range stack {
			if f.isObject && f.curKey != "" {
				parts = append(parts, sanitizeKey(f.curKey))
			}
		}
		return joinPath(parts...)
	}
	// valueDone is called when a complete value (scalar or closed container)
	// has been consumed inside the current top frame.
	valueDone := func() {
		if n := len(stack); n > 0 && stack[n-1].isObject {
			stack[n-1].expectKey = true
		}
	}

	for {
		tok, err := dec.Token()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				if len(stack) > 0 || !started {
					return &ParseError{Kind: ErrTruncated, Offset: dec.InputOffset()}
				}
				break
			}
			var se *json.SyntaxError
			if errors.As(err, &se) {
				return &ParseError{Kind: ErrMalformedJSON, Detail: "syntax error", Offset: se.Offset}
			}
			return &ParseError{Kind: ErrMalformedJSON, Detail: "invalid JSON", Offset: dec.InputOffset()}
		}
		if len(stack) == 0 && started {
			return &ParseError{Kind: ErrMalformedJSON, Detail: "trailing data after top-level value", Offset: dec.InputOffset()}
		}
		started = true

		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				if len(stack) >= MaxDepth {
					return &ParseError{Kind: ErrTooDeep, Path: pathOf(), Offset: dec.InputOffset()}
				}
				stack = append(stack, &frame{isObject: t == '{', expectKey: t == '{', keys: map[string]struct{}{}})
			case '}', ']':
				stack = stack[:len(stack)-1]
				valueDone()
			}
		case string:
			if n := len(stack); n > 0 && stack[n-1].isObject && stack[n-1].expectKey {
				f := stack[n-1]
				if _, dup := f.keys[t]; dup {
					f.curKey = t
					return &ParseError{Kind: ErrDuplicateKey, Path: pathOf(), Detail: "object contains the same key more than once", Offset: dec.InputOffset()}
				}
				f.keys[t] = struct{}{}
				f.curKey = t
				f.expectKey = false
			} else {
				valueDone()
			}
		default:
			valueDone()
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Pass 2: semantic validation.
// ---------------------------------------------------------------------------

type parser struct {
	unknown []string
}

type rawObject map[string]json.RawMessage

func fail(kind error, path, detail string) *ParseError {
	return &ParseError{Kind: kind, Path: path, Detail: detail, Offset: -1}
}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

func asObject(raw json.RawMessage, path string) (rawObject, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '{' {
		return nil, fail(ErrWrongType, path, "expected an object")
	}
	var o rawObject
	if err := json.Unmarshal(t, &o); err != nil {
		return nil, fail(ErrWrongType, path, "expected an object")
	}
	return o, nil
}

func asString(raw json.RawMessage, path string) (string, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '"' {
		return "", fail(ErrWrongType, path, "expected a string")
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return "", fail(ErrWrongType, path, "expected a string")
	}
	return s, nil
}

// reqString reads a required string field.
func reqString(o rawObject, key, parent string) (string, error) {
	path := joinPath(parent, key)
	raw, ok := o[key]
	if !ok {
		return "", fail(ErrMissingField, path, "")
	}
	return asString(raw, path)
}

// optString reads an optional string field; null counts as absent.
func optString(o rawObject, key, parent string) (s string, present bool, err error) {
	raw, ok := o[key]
	if !ok || isNull(raw) {
		return "", false, nil
	}
	s, err = asString(raw, joinPath(parent, key))
	return s, err == nil, err
}

func (p *parser) noteUnknown(o rawObject, known map[string]struct{}, parent string) {
	for k := range o {
		if _, ok := known[k]; !ok {
			p.unknown = append(p.unknown, joinPath(parent, sanitizeKey(k)))
		}
	}
}

func set(keys ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		m[k] = struct{}{}
	}
	return m
}

var (
	rootKeys     = set("project", "version", "networks")
	networkKeys  = set("dependencyGraph", "contracts")
	contractKeys = set("contractId", "wasmHash", "deployedAt", "sourcePath", "wasmPath",
		"dependencies", "resolvedDeployArgs", "upgradeStrategy", "history", "metadata")
	historyKeys = set("contractId", "wasmHash", "deployedAt", "supersededAt", "reason", "upgradeType", "metadata")
)

func (p *parser) parseRoot(data []byte) (*Snapshot, error) {
	root, err := asObject(data, "")
	if err != nil {
		return nil, err
	}

	// Version first: an unsupported version must be reported as such, not as
	// whatever other differences a newer schema happens to have.
	version, err := parseVersion(root)
	if err != nil {
		return nil, err
	}

	project, err := reqString(root, "project", "")
	if err != nil {
		return nil, err
	}
	if project == "" {
		return nil, fail(ErrInvalidValue, "project", "must not be empty")
	}

	rawNets, ok := root["networks"]
	if !ok {
		return nil, fail(ErrMissingField, "networks", "")
	}
	nets, err := asObject(rawNets, "networks")
	if err != nil {
		return nil, err
	}
	if len(nets) == 0 {
		return nil, fail(ErrNoNetworks, "networks", "at least one network is required")
	}

	p.noteUnknown(root, rootKeys, "")

	snap := &Snapshot{Project: project, Version: int(version), Networks: make(map[string]Network, len(nets))}
	for _, name := range sortedKeys(nets) {
		n, err := p.parseNetwork(name, nets[name])
		if err != nil {
			return nil, err
		}
		snap.Networks[name] = n
	}
	return snap, nil
}

func parseVersion(root rawObject) (int64, error) {
	raw, ok := root["version"]
	if !ok {
		return 0, fail(ErrMissingField, "version", "")
	}
	lit := string(bytes.TrimSpace(raw))
	if len(lit) == 0 || (lit[0] != '-' && (lit[0] < '0' || lit[0] > '9')) {
		return 0, fail(ErrWrongType, "version", "expected an integer")
	}
	v, err := strconv.ParseInt(lit, 10, 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			// Integer literal beyond int64: certainly not a supported version.
			pe := fail(ErrUnsupportedVersion, "version", "version is not 1 or 2")
			pe.Version = math.MaxInt64
			return 0, pe
		}
		return 0, fail(ErrWrongType, "version", "expected an integer")
	}
	if v < MinSupportedVersion || v > MaxSupportedVersion {
		pe := fail(ErrUnsupportedVersion, "version", "version is not 1 or 2")
		pe.Version = v
		return 0, pe
	}
	return v, nil
}

func (p *parser) parseNetwork(name string, raw json.RawMessage) (Network, error) {
	path := joinPath("networks", sanitizeKey(name))
	if name == "" {
		return Network{}, fail(ErrInvalidValue, "networks", "network name must not be empty")
	}
	o, err := asObject(raw, path)
	if err != nil {
		return Network{}, err
	}
	p.noteUnknown(o, networkKeys, path)

	n := Network{Name: name}

	if g, ok := o["dependencyGraph"]; ok && !isNull(g) {
		t := bytes.TrimSpace(g)
		if t[0] != '{' && t[0] != '[' {
			return Network{}, fail(ErrWrongType, joinPath(path, "dependencyGraph"), "expected an object or array")
		}
		n.DependencyGraph = append(json.RawMessage(nil), t...)
	}

	rawContracts, ok := o["contracts"]
	if !ok {
		return Network{}, fail(ErrMissingField, joinPath(path, "contracts"), "")
	}
	contracts, err := asObject(rawContracts, joinPath(path, "contracts"))
	if err != nil {
		return Network{}, err
	}
	n.Contracts = make(map[string]Contract, len(contracts))
	for _, cname := range sortedKeys(contracts) {
		c, err := p.parseContract(path, cname, contracts[cname])
		if err != nil {
			return Network{}, err
		}
		n.Contracts[cname] = c
	}
	return n, nil
}

func (p *parser) parseContract(netPath, name string, raw json.RawMessage) (Contract, error) {
	path := joinPath(netPath, "contracts", sanitizeKey(name))
	if name == "" {
		return Contract{}, fail(ErrInvalidValue, joinPath(netPath, "contracts"), "contract name must not be empty")
	}
	o, err := asObject(raw, path)
	if err != nil {
		return Contract{}, err
	}
	p.noteUnknown(o, contractKeys, path)

	c := Contract{Name: name}

	if c.ContractID, err = reqContractID(o, "contractId", path); err != nil {
		return Contract{}, err
	}
	if c.WasmHash, err = reqWasmHash(o, "wasmHash", path); err != nil {
		return Contract{}, err
	}
	if c.DeployedAt, err = reqTime(o, "deployedAt", path); err != nil {
		return Contract{}, err
	}

	if c.SourcePath, _, err = optString(o, "sourcePath", path); err != nil {
		return Contract{}, err
	}
	if c.WasmPath, _, err = optString(o, "wasmPath", path); err != nil {
		return Contract{}, err
	}

	if raw, ok := o["dependencies"]; ok && !isNull(raw) {
		if c.Dependencies, err = parseStringArray(raw, joinPath(path, "dependencies")); err != nil {
			return Contract{}, err
		}
	}
	if raw, ok := o["resolvedDeployArgs"]; ok && !isNull(raw) {
		if c.ResolvedDeployArgs, err = parsePrimitiveMap(raw, joinPath(path, "resolvedDeployArgs")); err != nil {
			return Contract{}, err
		}
	}
	if s, present, err := optString(o, "upgradeStrategy", path); err != nil {
		return Contract{}, err
	} else if present {
		switch UpgradeStrategy(s) {
		case UpgradeStrategyInPlace, UpgradeStrategyRedeploy:
			c.UpgradeStrategy = UpgradeStrategy(s)
		default:
			return Contract{}, fail(ErrInvalidEnum, joinPath(path, "upgradeStrategy"), "expected in-place or redeploy")
		}
	}
	if raw, ok := o["metadata"]; ok && !isNull(raw) {
		if c.Metadata, err = parseFreeObject(raw, joinPath(path, "metadata")); err != nil {
			return Contract{}, err
		}
	}
	if raw, ok := o["history"]; ok && !isNull(raw) {
		if c.History, err = p.parseHistory(raw, joinPath(path, "history")); err != nil {
			return Contract{}, err
		}
	}
	return c, nil
}

func (p *parser) parseHistory(raw json.RawMessage, path string) ([]HistoryEntry, error) {
	t := bytes.TrimSpace(raw)
	if t[0] != '[' {
		return nil, fail(ErrWrongType, path, "expected an array")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(t, &items); err != nil {
		return nil, fail(ErrWrongType, path, "expected an array")
	}
	out := make([]HistoryEntry, 0, len(items))
	for i, item := range items {
		ipath := path + "[" + strconv.Itoa(i) + "]"
		o, err := asObject(item, ipath)
		if err != nil {
			return nil, err
		}
		p.noteUnknown(o, historyKeys, ipath)

		var h HistoryEntry
		if h.ContractID, err = reqContractID(o, "contractId", ipath); err != nil {
			return nil, err
		}
		if h.WasmHash, err = reqWasmHash(o, "wasmHash", ipath); err != nil {
			return nil, err
		}
		if h.DeployedAt, err = optTime(o, "deployedAt", ipath); err != nil {
			return nil, err
		}
		if h.SupersededAt, err = optTime(o, "supersededAt", ipath); err != nil {
			return nil, err
		}
		if s, present, err := optString(o, "reason", ipath); err != nil {
			return nil, err
		} else if present {
			switch HistoryReason(s) {
			case ReasonUpgrade, ReasonRollback, ReasonForceRedeploy:
				h.Reason = HistoryReason(s)
			default:
				return nil, fail(ErrInvalidEnum, joinPath(ipath, "reason"), "expected upgrade, rollback or force-redeploy")
			}
		}
		if s, present, err := optString(o, "upgradeType", ipath); err != nil {
			return nil, err
		} else if present {
			switch HistoryUpgradeType(s) {
			case UpgradeTypeInPlace, UpgradeTypeNewContract:
				h.UpgradeType = HistoryUpgradeType(s)
			default:
				return nil, fail(ErrInvalidEnum, joinPath(ipath, "upgradeType"), "expected in-place or new-contract")
			}
		}
		if raw, ok := o["metadata"]; ok && !isNull(raw) {
			if h.Metadata, err = parseFreeObject(raw, joinPath(ipath, "metadata")); err != nil {
				return nil, err
			}
		}
		out = append(out, h)
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Field validators.
// ---------------------------------------------------------------------------

// ValidContractID reports whether s is a well-formed Soroban contract strkey
// (shape and checksum). Exposed so other packages apply the same rule.
func ValidContractID(s string) error {
	if !contractIDShape.MatchString(s) {
		return fail(ErrInvalidContractID, "", "expected 'C' followed by 55 base32 characters (A-Z, 2-7)")
	}
	if _, err := strkey.Decode(strkey.VersionByteContract, s); err != nil {
		return fail(ErrContractIDChecksum, "", "strkey checksum or payload does not verify")
	}
	return nil
}

// ValidWasmHash reports whether s is 64 lowercase hex characters.
func ValidWasmHash(s string) error {
	if !wasmHashShape.MatchString(s) {
		return fail(ErrInvalidWasmHash, "", "expected 64 lowercase hex characters")
	}
	return nil
}

func reqContractID(o rawObject, key, parent string) (string, error) {
	s, err := reqString(o, key, parent)
	if err != nil {
		return "", err
	}
	if verr := ValidContractID(s); verr != nil {
		pe := verr.(*ParseError)
		pe.Path = joinPath(parent, key)
		return "", pe
	}
	return s, nil
}

func reqWasmHash(o rawObject, key, parent string) (string, error) {
	s, err := reqString(o, key, parent)
	if err != nil {
		return "", err
	}
	if verr := ValidWasmHash(s); verr != nil {
		pe := verr.(*ParseError)
		pe.Path = joinPath(parent, key)
		return "", pe
	}
	return s, nil
}

func parseTime(s, path string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fail(ErrInvalidTimestamp, path, "expected RFC 3339")
	}
	return t.UTC(), nil
}

func reqTime(o rawObject, key, parent string) (time.Time, error) {
	s, err := reqString(o, key, parent)
	if err != nil {
		return time.Time{}, err
	}
	return parseTime(s, joinPath(parent, key))
}

func optTime(o rawObject, key, parent string) (*time.Time, error) {
	s, present, err := optString(o, key, parent)
	if err != nil || !present {
		return nil, err
	}
	t, err := parseTime(s, joinPath(parent, key))
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func parseStringArray(raw json.RawMessage, path string) ([]string, error) {
	t := bytes.TrimSpace(raw)
	if t[0] != '[' {
		return nil, fail(ErrWrongType, path, "expected an array of strings")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(t, &items); err != nil {
		return nil, fail(ErrWrongType, path, "expected an array of strings")
	}
	out := make([]string, 0, len(items))
	for i, it := range items {
		s, err := asString(it, path+"["+strconv.Itoa(i)+"]")
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

// parsePrimitiveMap accepts string, number, bool and null values only.
func parsePrimitiveMap(raw json.RawMessage, path string) (map[string]any, error) {
	o, err := asObject(raw, path)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(o))
	for _, k := range sortedKeys(o) {
		v := bytes.TrimSpace(o[k])
		vpath := joinPath(path, sanitizeKey(k))
		switch v[0] {
		case '{', '[':
			return nil, fail(ErrInvalidValue, vpath, "deploy argument must be a primitive")
		case '"':
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				return nil, fail(ErrWrongType, vpath, "expected a string")
			}
			out[k] = s
		case 't':
			out[k] = true
		case 'f':
			out[k] = false
		case 'n':
			out[k] = nil
		default:
			out[k] = json.Number(string(v))
		}
	}
	return out, nil
}

// parseFreeObject decodes a free-form object (metadata). Numbers stay
// json.Number so no precision is lost.
func parseFreeObject(raw json.RawMessage, path string) (map[string]any, error) {
	t := bytes.TrimSpace(raw)
	if t[0] != '{' {
		return nil, fail(ErrWrongType, path, "expected an object")
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, fail(ErrWrongType, path, "expected an object")
	}
	return m, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
