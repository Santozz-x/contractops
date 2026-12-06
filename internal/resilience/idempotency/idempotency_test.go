package idempotency_test

import (
	"regexp"
	"testing"

	"contractops/internal/resilience/idempotency"
)

func fp(t *testing.T, network, contract, method, args, key string) string {
	t.Helper()
	f, err := idempotency.Fingerprint(network, contract, method, []byte(args), key)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestFingerprintIsStableAcrossFormattingAndKeyOrder(t *testing.T) {
	a := fp(t, "testnet", "payment_vault", "deposit", `[{"type":"i128","value":"5"}]`, "service")
	b := fp(t, "testnet", "payment_vault", "deposit", " [ { \"value\" : \"5\", \"type\" : \"i128\" } ]\n", "service")
	if a != b {
		t.Fatal("formatting changed the fingerprint")
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a) {
		t.Fatalf("not a sha-256 hex: %q", a)
	}
	if e1, e2 := fp(t, "n", "c", "m", ``, "k"), fp(t, "n", "c", "m", `[]`, "k"); e1 != e2 {
		t.Fatal("empty args and [] must be the same request")
	}
}

func TestFingerprintChangesWithEveryFieldThatChangesTheEffect(t *testing.T) {
	base := fp(t, "testnet", "payment_vault", "deposit", `[{"type":"i128","value":"5"}]`, "service")
	for name, other := range map[string]string{
		"network":  fp(t, "mainnet", "payment_vault", "deposit", `[{"type":"i128","value":"5"}]`, "service"),
		"contract": fp(t, "testnet", "other", "deposit", `[{"type":"i128","value":"5"}]`, "service"),
		"method":   fp(t, "testnet", "payment_vault", "withdraw", `[{"type":"i128","value":"5"}]`, "service"),
		"amount":   fp(t, "testnet", "payment_vault", "deposit", `[{"type":"i128","value":"6"}]`, "service"),
		"type":     fp(t, "testnet", "payment_vault", "deposit", `[{"type":"u128","value":"5"}]`, "service"),
		"key":      fp(t, "testnet", "payment_vault", "deposit", `[{"type":"i128","value":"5"}]`, "admin"),
	} {
		if other == base {
			t.Errorf("changing %s did not change the fingerprint", name)
		}
	}
	// Field boundaries cannot be shifted to collide ("ab"+"c" vs "a"+"bc").
	if fp(t, "ab", "c", "m", `[]`, "k") == fp(t, "a", "bc", "m", `[]`, "k") {
		t.Fatal("field boundary collision")
	}
}

func TestFingerprintRejectsNonJSONAndTrailingData(t *testing.T) {
	for _, bad := range []string{`{`, `[] []`, `nope`} {
		if _, err := idempotency.Fingerprint("n", "c", "m", []byte(bad), "k"); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
