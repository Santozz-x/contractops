package api_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"contractops/internal/api"
)

func client(extra string) string {
	return `{"clients":[{"id":"a","token_sha256":"` + strings.Repeat("a", 64) + `","key_ref":"service","allow":[{"contract":"payment_vault","methods":["deposit"]}]` + extra + `}]}`
}

func TestParseClientsRejectsUnsafeOrAmbiguousFiles(t *testing.T) {
	sha := strings.Repeat("b", 64)
	cases := map[string]string{
		"raw token field":      client(`,"token":"ctk_rawsecretvalue"`),
		"unknown field":        client(`,"role":"root"`),
		"not json":             `nope`,
		"two documents":        client("") + client(""),
		"no clients":           `{"clients":[]}`,
		"bad id":               strings.Replace(client(""), `"id":"a"`, `"id":"A B"`, 1),
		"duplicate id":         `{"clients":[{"id":"a","token_sha256":"` + strings.Repeat("a", 64) + `","key_ref":"s","allow":[{"contract":"c","methods":["m"]}]},{"id":"a","token_sha256":"` + sha + `","key_ref":"s","allow":[{"contract":"c","methods":["m"]}]}]}`,
		"duplicate token hash": `{"clients":[{"id":"a","token_sha256":"` + sha + `","key_ref":"s","allow":[{"contract":"c","methods":["m"]}]},{"id":"b","token_sha256":"` + sha + `","key_ref":"s","allow":[{"contract":"c","methods":["m"]}]}]}`,
		"hash not hex":         strings.Replace(client(""), strings.Repeat("a", 64), strings.Repeat("z", 64), 1),
		"hash too short":       strings.Replace(client(""), strings.Repeat("a", 64), "abcd", 1),
		"key ref is a seed":    strings.Replace(client(""), `"service"`, `"`+seed+`"`, 1),
		"empty allow":          strings.Replace(client(""), `"allow":[{"contract":"payment_vault","methods":["deposit"]}]`, `"allow":[]`, 1),
		"empty methods":        strings.Replace(client(""), `["deposit"]`, `[]`, 1),
		"bad method name":      strings.Replace(client(""), `["deposit"]`, `["dep osit"]`, 1),
		"bad contract name":    strings.Replace(client(""), `"payment_vault"`, `"../x"`, 1),
		"rate out of range":    client(`,"rate_per_minute":999999`),
		"burst out of range":   client(`,"burst":-1`),
	}
	for name, body := range cases {
		_, err := api.ParseClients([]byte(body))
		if !errors.Is(err, api.ErrClientsFile) {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		for _, secret := range []string{"ctk_rawsecretvalue", seed} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%s: the error echoes a secret value: %v", name, err)
			}
		}
	}
	if cs, err := api.ParseClients([]byte(client(""))); err != nil || len(cs.IDs()) != 1 {
		t.Fatalf("valid file rejected: %v", err)
	}
}

func TestClientDefaultsAndAllowlist(t *testing.T) {
	cs, err := api.ParseClients([]byte(client("")))
	if err != nil {
		t.Fatal(err)
	}
	tok, h, _ := api.NewToken()
	if !strings.HasPrefix(tok, api.TokenPrefix) || len(tok) < 40 || h != api.HashToken(tok) || h != api.HashToken(" "+tok+"\n") {
		t.Fatalf("token = %q hash = %q", tok, h)
	}
	other, _, _ := api.NewToken()
	if tok == other {
		t.Fatal("tokens are not random")
	}
	cs2, _ := api.ParseClients([]byte(strings.Replace(client(""), strings.Repeat("a", 64), h, 1)))
	c, ok := cs2.Authenticate(tok)
	if !ok || c.ID != "a" || c.RatePerMinute != 60 || c.Burst != 10 {
		t.Fatalf("client = %+v ok=%v", c, ok)
	}
	if _, ok := cs2.Authenticate(other); ok {
		t.Fatal("another token authenticated")
	}
	if _, ok := cs2.Authenticate(""); ok {
		t.Fatal("empty token authenticated")
	}
	if _, ok := cs2.Authenticate(strings.Repeat("x", 5000)); ok {
		t.Fatal("oversized token authenticated")
	}
	if !c.Allows("payment_vault", "deposit") || c.Allows("payment_vault", "withdraw") || c.Allows("other", "deposit") {
		t.Fatal("allowlist is not deny-by-default")
	}
	if len(c.AllowedMethods("nope")) != 0 {
		t.Fatal("methods for a contract that is not allowed")
	}
	_ = cs
}

func TestLoadClientsFromFile(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "clients.json")
	if err := os.WriteFile(good, []byte(client("")), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := api.LoadClients(good); err != nil {
		t.Fatal(err)
	}
	if _, err := api.LoadClients(filepath.Join(dir, "missing.json")); !errors.Is(err, api.ErrClientsFile) {
		t.Fatalf("err = %v", err)
	}
}
