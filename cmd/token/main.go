// Command token creates an API token and the clients-file entry that
// authorises it. The token is printed once, on stdout; only its SHA-256 goes
// into the clients file.
//
//	token --id agent-1 --contract payment_vault --methods deposit,withdraw [--key-ref service] [--rate 60] [--burst 10] [--admin]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"contractops/internal/api"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("token", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "", "client id (lowercase letters, digits, . _ -)")
	keyRef := fs.String("key-ref", "service", "logical name of the signing key this client's operations use")
	contract := fs.String("contract", "", "logical contract name the client may call")
	methods := fs.String("methods", "", "comma-separated methods the client may call")
	rate := fs.Int("rate", 60, "requests per minute")
	burst := fs.Int("burst", 10, "burst size")
	admin := fs.Bool("admin", false, "allow reading /system/status")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *id == "" || *contract == "" || *methods == "" {
		fmt.Fprintln(stderr, "--id, --contract and --methods are required")
		return 2
	}
	tok, hash, err := api.NewToken()
	if err != nil {
		fmt.Fprintln(stderr, "cannot generate a token:", err)
		return 1
	}
	entry := map[string]any{
		"id": *id, "token_sha256": hash, "key_ref": *keyRef,
		"allow":           []api.Allow{{Contract: *contract, Methods: splitList(*methods)}},
		"rate_per_minute": *rate, "burst": *burst,
	}
	if *admin {
		entry["admin"] = true
	}
	body, _ := json.MarshalIndent(entry, "", "  ")
	// Validate with the same code the API uses at start-up, before showing anything.
	if _, err := api.ParseClients([]byte(`{"clients":[` + string(body) + `]}`)); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintln(stderr, "Put this entry in the clients file (it contains no secret):")
	fmt.Fprintln(stderr, string(body))
	fmt.Fprintln(stderr, "\nThe token follows on stdout. It is shown once and cannot be recovered:")
	fmt.Fprintln(stdout, tok)
	return 0
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
