// Package args turns a typed JSON argument list into Soroban values. It is pure
// validation and conversion (no network, no keys), so the API can reject bad
// requests with the exact same rules the worker applies later.
package args

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strings"

	"github.com/stellar/go-stellar-sdk/strkey"
	"github.com/stellar/go-stellar-sdk/xdr"
)

// Limits on caller-supplied arguments.
const (
	MaxArgs      = 16
	MaxDepth     = 4
	MaxNodes     = 256
	MaxStringLen = 1024
	MaxBytesLen  = 4096
)

// ErrInvalidArgs wraps every argument problem. Messages never echo values.
var ErrInvalidArgs = errors.New("args: invalid arguments")

func argErr(path, msg string) error {
	return fmt.Errorf("%w: %s: %s", ErrInvalidArgs, path, msg)
}

type typedValue struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

type mapEntry struct {
	Key   json.RawMessage `json:"key"`
	Value json.RawMessage `json:"value"`
}

var symbolShape = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// ParseArgs converts the typed JSON argument list into ScVals.
//
// Each element is {"type": T, "value": V}:
//
//	void                       (no value; also Option::None)
//	bool                       true | false
//	u32 i32 u64 i64 u128 i128  decimal string (preferred) or JSON integer
//	symbol                     up to 32 characters of [A-Za-z0-9_]
//	string                     text, up to 1024 bytes
//	bytes                      hex, up to 4096 bytes (also BytesN)
//	address                    G... account or C... contract
//	vec                        array of typed values
//	map                        array of {"key": typed, "value": typed}
//
// An Option::Some(x) is just x. Unknown types and unknown fields are refused.
func ParseArgs(raw json.RawMessage) ([]xdr.ScVal, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var items []json.RawMessage
	if err := strictUnmarshal(raw, &items); err != nil {
		return nil, argErr("args", "must be a JSON array")
	}
	if len(items) > MaxArgs {
		return nil, argErr("args", fmt.Sprintf("more than %d arguments", MaxArgs))
	}
	nodes := 0
	out := make([]xdr.ScVal, 0, len(items))
	for i, it := range items {
		v, err := parseValue(it, fmt.Sprintf("args[%d]", i), 1, &nodes)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func strictUnmarshal(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func parseValue(raw json.RawMessage, path string, depth int, nodes *int) (xdr.ScVal, error) {
	if depth > MaxDepth {
		return xdr.ScVal{}, argErr(path, "nested too deeply")
	}
	*nodes++
	if *nodes > MaxNodes {
		return xdr.ScVal{}, argErr(path, "too many values")
	}
	var tv typedValue
	if err := strictUnmarshal(raw, &tv); err != nil {
		return xdr.ScVal{}, argErr(path, `must be {"type": ..., "value": ...}`)
	}
	switch tv.Type {
	case "void":
		if hasValue(tv.Value) {
			return xdr.ScVal{}, argErr(path, "void takes no value")
		}
		return xdr.ScVal{Type: xdr.ScValTypeScvVoid}, nil
	case "bool":
		var b bool
		if err := strictUnmarshal(tv.Value, &b); err != nil {
			return xdr.ScVal{}, argErr(path, "bool needs true or false")
		}
		return xdr.ScVal{Type: xdr.ScValTypeScvBool, B: &b}, nil
	case "u32", "i32", "u64", "i64", "u128", "i128":
		return parseInt(tv.Type, tv.Value, path)
	case "symbol":
		s, err := jsonString(tv.Value)
		if err != nil || !symbolShape.MatchString(s) {
			return xdr.ScVal{}, argErr(path, "symbol must be 1-32 characters of A-Z a-z 0-9 _")
		}
		sym := xdr.ScSymbol(s)
		return xdr.ScVal{Type: xdr.ScValTypeScvSymbol, Sym: &sym}, nil
	case "string":
		s, err := jsonString(tv.Value)
		if err != nil || len(s) > MaxStringLen {
			return xdr.ScVal{}, argErr(path, fmt.Sprintf("string must be text of at most %d bytes", MaxStringLen))
		}
		str := xdr.ScString(s)
		return xdr.ScVal{Type: xdr.ScValTypeScvString, Str: &str}, nil
	case "bytes":
		s, err := jsonString(tv.Value)
		if err != nil {
			return xdr.ScVal{}, argErr(path, "bytes must be a hex string")
		}
		b, err := hex.DecodeString(s)
		if err != nil || len(b) > MaxBytesLen {
			return xdr.ScVal{}, argErr(path, fmt.Sprintf("bytes must be valid hex of at most %d bytes", MaxBytesLen))
		}
		sb := xdr.ScBytes(b)
		return xdr.ScVal{Type: xdr.ScValTypeScvBytes, Bytes: &sb}, nil
	case "address":
		s, err := jsonString(tv.Value)
		if err != nil {
			return xdr.ScVal{}, argErr(path, "address must be a string")
		}
		addr, err := ParseAddress(s)
		if err != nil {
			return xdr.ScVal{}, argErr(path, "address is not a valid G... or C... strkey")
		}
		return xdr.ScVal{Type: xdr.ScValTypeScvAddress, Address: &addr}, nil
	case "vec":
		var items []json.RawMessage
		if err := strictUnmarshal(tv.Value, &items); err != nil {
			return xdr.ScVal{}, argErr(path, "vec must be an array of typed values")
		}
		vec := make(xdr.ScVec, 0, len(items))
		for i, it := range items {
			v, err := parseValue(it, fmt.Sprintf("%s.value[%d]", path, i), depth+1, nodes)
			if err != nil {
				return xdr.ScVal{}, err
			}
			vec = append(vec, v)
		}
		vp := &vec
		return xdr.ScVal{Type: xdr.ScValTypeScvVec, Vec: &vp}, nil
	case "map":
		var entries []mapEntry
		if err := strictUnmarshal(tv.Value, &entries); err != nil {
			return xdr.ScVal{}, argErr(path, `map must be an array of {"key": ..., "value": ...}`)
		}
		m := make(xdr.ScMap, 0, len(entries))
		for i, e := range entries {
			k, err := parseValue(e.Key, fmt.Sprintf("%s.value[%d].key", path, i), depth+1, nodes)
			if err != nil {
				return xdr.ScVal{}, err
			}
			v, err := parseValue(e.Value, fmt.Sprintf("%s.value[%d].value", path, i), depth+1, nodes)
			if err != nil {
				return xdr.ScVal{}, err
			}
			m = append(m, xdr.ScMapEntry{Key: k, Val: v})
		}
		mp := &m
		return xdr.ScVal{Type: xdr.ScValTypeScvMap, Map: &mp}, nil
	default:
		return xdr.ScVal{}, argErr(path, "unknown type")
	}
}

func hasValue(raw json.RawMessage) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && string(t) != "null"
}

func jsonString(raw json.RawMessage) (string, error) {
	var s string
	if err := strictUnmarshal(raw, &s); err != nil {
		return "", err
	}
	return s, nil
}

// ParseAddress parses a G... account or C... contract strkey.
func ParseAddress(s string) (xdr.ScAddress, error) {
	switch {
	case strings.HasPrefix(s, "G"):
		id, err := xdr.AddressToAccountId(s)
		if err != nil {
			return xdr.ScAddress{}, err
		}
		return xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeAccount, AccountId: &id}, nil
	case strings.HasPrefix(s, "C"):
		raw, err := strkey.Decode(strkey.VersionByteContract, s)
		if err != nil {
			return xdr.ScAddress{}, err
		}
		var cid xdr.ContractId
		if len(raw) != len(cid) {
			return xdr.ScAddress{}, errors.New("wrong length")
		}
		copy(cid[:], raw)
		return xdr.ScAddress{Type: xdr.ScAddressTypeScAddressTypeContract, ContractId: &cid}, nil
	default:
		return xdr.ScAddress{}, errors.New("not a G or C address")
	}
}

var (
	two64  = new(big.Int).Lsh(big.NewInt(1), 64)
	two127 = new(big.Int).Lsh(big.NewInt(1), 127)
	two128 = new(big.Int).Lsh(big.NewInt(1), 128)
)

func parseInt(typ string, raw json.RawMessage, path string) (xdr.ScVal, error) {
	n, ok := parseDecimal(raw)
	if !ok {
		return xdr.ScVal{}, argErr(path, typ+" needs a decimal integer (a string is preferred)")
	}
	inRange := func(lo, hi *big.Int) bool { return n.Cmp(lo) >= 0 && n.Cmp(hi) < 0 }
	switch typ {
	case "u32":
		if !inRange(big.NewInt(0), new(big.Int).Lsh(big.NewInt(1), 32)) {
			return xdr.ScVal{}, argErr(path, "u32 out of range")
		}
		v := xdr.Uint32(n.Uint64())
		return xdr.ScVal{Type: xdr.ScValTypeScvU32, U32: &v}, nil
	case "i32":
		if !inRange(big.NewInt(-1<<31), big.NewInt(1<<31)) {
			return xdr.ScVal{}, argErr(path, "i32 out of range")
		}
		v := xdr.Int32(n.Int64())
		return xdr.ScVal{Type: xdr.ScValTypeScvI32, I32: &v}, nil
	case "u64":
		if !inRange(big.NewInt(0), two64) {
			return xdr.ScVal{}, argErr(path, "u64 out of range")
		}
		v := xdr.Uint64(n.Uint64())
		return xdr.ScVal{Type: xdr.ScValTypeScvU64, U64: &v}, nil
	case "i64":
		if n.Cmp(big.NewInt(-1<<63)) < 0 || n.Cmp(new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 63), big.NewInt(1))) > 0 {
			return xdr.ScVal{}, argErr(path, "i64 out of range")
		}
		v := xdr.Int64(n.Int64())
		return xdr.ScVal{Type: xdr.ScValTypeScvI64, I64: &v}, nil
	case "u128":
		if !inRange(big.NewInt(0), two128) {
			return xdr.ScVal{}, argErr(path, "u128 out of range")
		}
		hi, lo := new(big.Int).QuoRem(n, two64, new(big.Int))
		return xdr.ScVal{Type: xdr.ScValTypeScvU128, U128: &xdr.UInt128Parts{Hi: xdr.Uint64(hi.Uint64()), Lo: xdr.Uint64(lo.Uint64())}}, nil
	default: // i128
		if n.Cmp(new(big.Int).Neg(two127)) < 0 || n.Cmp(two127) >= 0 {
			return xdr.ScVal{}, argErr(path, "i128 out of range")
		}
		// two's complement over 128 bits
		u := new(big.Int).Set(n)
		if u.Sign() < 0 {
			u.Add(u, two128)
		}
		hiU, lo := new(big.Int).QuoRem(u, two64, new(big.Int))
		hi := new(big.Int).Set(hiU)
		if hi.Cmp(new(big.Int).Lsh(big.NewInt(1), 63)) >= 0 {
			hi.Sub(hi, two64)
		}
		return xdr.ScVal{Type: xdr.ScValTypeScvI128, I128: &xdr.Int128Parts{Hi: xdr.Int64(hi.Int64()), Lo: xdr.Uint64(lo.Uint64())}}, nil
	}
}

// parseDecimal accepts a JSON string of digits (optional leading '-') or a JSON integer.
func parseDecimal(raw json.RawMessage) (*big.Int, bool) {
	t := bytes.TrimSpace(raw)
	var s string
	if len(t) > 0 && t[0] == '"' {
		if err := json.Unmarshal(t, &s); err != nil {
			return nil, false
		}
	} else {
		s = string(t)
	}
	if s == "" || len(s) > 45 {
		return nil, false
	}
	body := strings.TrimPrefix(s, "-")
	if body == "" || (len(body) > 1 && body[0] == '0') {
		return nil, false
	}
	for _, c := range body {
		if c < '0' || c > '9' {
			return nil, false
		}
	}
	n, ok := new(big.Int).SetString(s, 10)
	return n, ok
}
