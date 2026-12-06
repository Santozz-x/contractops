package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"contractops/internal/api"
)

func TestTokenCLIProducesAValidEntryAndKeepsTheSecretOnStdout(t *testing.T) {
	var out, errb bytes.Buffer
	code := run([]string{"--id", "ci", "--contract", "payment_vault", "--methods", "deposit, withdraw", "--rate", "30", "--burst", "5"}, &out, &errb)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	tok := strings.TrimSpace(out.String())
	if !strings.HasPrefix(tok, api.TokenPrefix) {
		t.Fatalf("stdout should be the token only, got %q", tok)
	}
	if strings.Contains(errb.String(), tok) {
		t.Fatal("stderr (the part that gets pasted into a file) contains the token")
	}
	i, j := strings.Index(errb.String(), "{"), strings.LastIndex(errb.String(), "}")
	var entry map[string]any
	if err := json.Unmarshal([]byte(errb.String()[i:j+1]), &entry); err != nil {
		t.Fatalf("entry is not JSON: %v", err)
	}
	set, err := api.ParseClients([]byte(`{"clients":[` + errb.String()[i:j+1] + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := set.Authenticate(tok); !ok {
		t.Fatal("the generated token does not authenticate against the generated entry")
	}
}

func TestTokenCLIRequiresArguments(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"--id", "ci"}, &out, &errb); code != 2 || out.Len() != 0 {
		t.Fatalf("code=%d stdout=%q", code, out.String())
	}
}
