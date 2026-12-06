package args

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/stellar/go-stellar-sdk/xdr"
)

const (
	acct     = "GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX"
	acct2    = "GBYAORSPDFAYBJC4HIQOUAUF34JPCEEWCG7TO4EFYJTQYUVSPJTO67QI"
	contract = "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O"
)

func parse(t *testing.T, s string) []xdr.ScVal {
	t.Helper()
	v, err := ParseArgs(json.RawMessage(s))
	if err != nil {
		t.Fatalf("ParseArgs(%s): %v", s, err)
	}
	return v
}

func mustFail(t *testing.T, s string) {
	t.Helper()
	_, err := ParseArgs(json.RawMessage(s))
	if err == nil {
		t.Fatalf("ParseArgs(%s) accepted", s)
	}
	if !errors.Is(err, ErrInvalidArgs) {
		t.Fatalf("error does not wrap ErrInvalidArgs: %v", err)
	}
}

func TestParseScalarArguments(t *testing.T) {
	v := parse(t, `[{"type":"u32","value":7},{"type":"i32","value":"-5"},{"type":"u64","value":"18446744073709551615"},
		{"type":"i64","value":"-9223372036854775808"},{"type":"bool","value":true},{"type":"symbol","value":"deposit_1"},
		{"type":"string","value":"hello"},{"type":"bytes","value":"00ff10"},{"type":"void"}]`)
	if len(v) != 9 {
		t.Fatalf("len = %d", len(v))
	}
	if *v[0].U32 != 7 || *v[1].I32 != -5 || *v[2].U64 != math.MaxUint64 || *v[3].I64 != math.MinInt64 || !*v[4].B {
		t.Fatalf("scalars wrong: %+v", v[:5])
	}
	if *v[5].Sym != "deposit_1" || *v[6].Str != "hello" || string(*v[7].Bytes) != "\x00\xff\x10" || v[8].Type != xdr.ScValTypeScvVoid {
		t.Fatalf("others wrong")
	}
}

func TestParseI128AndU128Vectors(t *testing.T) {
	cases := []struct {
		in     string
		hi     int64
		lo     uint64
		isU128 bool
	}{
		{`"0"`, 0, 0, false},
		{`"1000000"`, 0, 1000000, false},
		{`1000000`, 0, 1000000, false}, // JSON integer accepted
		{`"-1"`, -1, math.MaxUint64, false},
		{`"-1000000"`, -1, math.MaxUint64 - 999999, false},
		{`"18446744073709551616"`, 1, 0, false}, // 2^64
		{`"170141183460469231731687303715884105727"`, math.MaxInt64, math.MaxUint64, false}, // i128 max
		{`"-170141183460469231731687303715884105728"`, math.MinInt64, 0, false},             // i128 min
	}
	for _, c := range cases {
		v := parse(t, `[{"type":"i128","value":`+c.in+`}]`)[0]
		if int64(v.I128.Hi) != c.hi || uint64(v.I128.Lo) != c.lo {
			t.Errorf("i128 %s = (%d,%d), want (%d,%d)", c.in, v.I128.Hi, v.I128.Lo, c.hi, c.lo)
		}
	}
	u := parse(t, `[{"type":"u128","value":"340282366920938463463374607431768211455"}]`)[0]
	if uint64(u.U128.Hi) != math.MaxUint64 || uint64(u.U128.Lo) != math.MaxUint64 {
		t.Fatalf("u128 max = %+v", u.U128)
	}
}

func TestParseAddressesVecMapAndOption(t *testing.T) {
	v := parse(t, `[{"type":"address","value":"`+acct+`"},{"type":"address","value":"`+contract+`"},
		{"type":"vec","value":[{"type":"u32","value":1},{"type":"u32","value":2}]},
		{"type":"map","value":[{"key":{"type":"symbol","value":"a"},"value":{"type":"bool","value":false}}]}]`)
	if s, _ := v[0].Address.String(); s != acct || v[0].Address.Type != xdr.ScAddressTypeScAddressTypeAccount {
		t.Fatalf("account address wrong: %q", s)
	}
	if s, _ := v[1].Address.String(); s != contract || v[1].Address.Type != xdr.ScAddressTypeScAddressTypeContract {
		t.Fatalf("contract address wrong: %q", s)
	}
	if vec := **v[2].Vec; len(vec) != 2 || *vec[1].U32 != 2 {
		t.Fatalf("vec wrong")
	}
	if m := **v[3].Map; len(m) != 1 || *m[0].Key.Sym != "a" {
		t.Fatalf("map wrong")
	}
}

func TestParseRejectsBadInput(t *testing.T) {
	bad := []string{
		`{"type":"u32","value":1}`,                // not an array
		`[{"type":"u32"}]`,                        // missing value
		`[{"type":"mystery","value":1}]`,          // unknown type
		`[{"type":"u32","value":1,"extra":true}]`, // unknown field
		`[{"type":"u32","value":"4294967296"}]`,   // overflow
		`[{"type":"u32","value":"-1"}]`,
		`[{"type":"u32","value":"007"}]`, // leading zero
		`[{"type":"u32","value":"1e3"}]`,
		`[{"type":"u32","value":1.5}]`,
		`[{"type":"i128","value":"170141183460469231731687303715884105728"}]`,  // 2^127
		`[{"type":"i128","value":"-170141183460469231731687303715884105729"}]`, // -2^127-1
		`[{"type":"u128","value":"340282366920938463463374607431768211456"}]`,
		`[{"type":"u64","value":"18446744073709551616"}]`,
		`[{"type":"bool","value":"true"}]`,
		`[{"type":"void","value":1}]`,
		`[{"type":"symbol","value":"has space"}]`,
		`[{"type":"symbol","value":""}]`,
		`[{"type":"symbol","value":"` + strings.Repeat("a", 33) + `"}]`,
		`[{"type":"string","value":"` + strings.Repeat("a", MaxStringLen+1) + `"}]`,
		`[{"type":"bytes","value":"zz"}]`,
		`[{"type":"bytes","value":"abc"}]`,                                                        // odd length
		`[{"type":"address","value":"SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY"}]`, // a seed!
		`[{"type":"address","value":"GAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"}]`, // bad checksum
		`[{"type":"address","value":"hello"}]`,
		`[{"type":"vec","value":"x"}]`,
		`[{"type":"map","value":[{"key":{"type":"u32","value":1}}]}]`,
		`[] []`,
	}
	for _, s := range bad {
		mustFail(t, s)
	}
	// size limits
	many := "[" + strings.Repeat(`{"type":"void"},`, MaxArgs) + `{"type":"void"}]`
	mustFail(t, many)
	deep := `{"type":"u32","value":1}`
	for i := 0; i < MaxDepth+1; i++ {
		deep = `{"type":"vec","value":[` + deep + `]}`
	}
	mustFail(t, "["+deep+"]")
	wide := `{"type":"vec","value":[` + strings.TrimSuffix(strings.Repeat(`{"type":"void"},`, MaxNodes+1), ",") + `]}`
	mustFail(t, "["+wide+"]")
}

func TestParseErrorsNeverEchoValues(t *testing.T) {
	secret := "SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY"
	_, err := ParseArgs(json.RawMessage(`[{"type":"address","value":"` + secret + `"}]`))
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks the value: %v", err)
	}
	if v, err := ParseArgs(nil); err != nil || v != nil {
		t.Fatalf("empty args = %v, %v", v, err)
	}
}
