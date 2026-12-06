package security

import "testing"

func TestKeyRefValidate(t *testing.T) {
	ok := []string{"service", "cops-service", "k1", "a.b_c-d"}
	bad := []string{"", "Service", "SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY",
		"GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX", "-x", "a b", "a/b",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, s := range ok {
		if err := KeyRef(s).Validate(); err != nil {
			t.Errorf("%q rejected: %v", s, err)
		}
	}
	for _, s := range bad {
		if err := KeyRef(s).Validate(); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}
