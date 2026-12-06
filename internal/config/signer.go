package config

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// SignerSource says WHERE the signing secret lives. It never contains the
// secret itself, so it is safe to print and to keep in Config.
//
// Exactly one of KeyFile or KeyEnv is set:
//   - KeyFile: path of a file holding the secret (mounted secret, mode 0600 or
//     stricter). Preferred.
//   - KeyEnv: NAME of an environment variable holding the secret. The name is
//     stored, not the value.
type SignerSource struct {
	KeyFile string
	KeyEnv  string
	// KeyRef is the logical name the key is registered under (default "service").
	KeyRef string
}

// IsSet reports whether a source is configured.
func (s SignerSource) IsSet() bool { return s.KeyFile != "" || s.KeyEnv != "" }

// String describes the source without touching it.
func (s SignerSource) String() string {
	switch {
	case s.KeyFile != "":
		return "file:" + s.KeyFile
	case s.KeyEnv != "":
		return "env:" + s.KeyEnv
	default:
		return "<unset>"
	}
}

// maxSecretFile bounds what Load will read; a Stellar secret seed is 56 bytes.
const maxSecretFile = 4096

// Load reads the secret from its source. lookupEnv is os.LookupEnv in
// production. Errors name the source and the problem, never the content.
func (s SignerSource) Load(lookupEnv func(string) (string, bool)) (Secret, error) {
	switch {
	case s.KeyFile != "":
		fi, err := os.Stat(s.KeyFile)
		if err != nil {
			return Secret{}, fmt.Errorf("config: signer key file %q: %s", s.KeyFile, pathProblem(err))
		}
		if !fi.Mode().IsRegular() {
			return Secret{}, fmt.Errorf("config: signer key file %q is not a regular file", s.KeyFile)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return Secret{}, fmt.Errorf("config: signer key file %q is accessible by group or others (mode %04o); use 0600", s.KeyFile, fi.Mode().Perm())
		}
		if fi.Size() > maxSecretFile {
			return Secret{}, fmt.Errorf("config: signer key file %q is larger than %d bytes", s.KeyFile, maxSecretFile)
		}
		b, err := os.ReadFile(s.KeyFile)
		if err != nil {
			return Secret{}, fmt.Errorf("config: signer key file %q: %s", s.KeyFile, pathProblem(err))
		}
		return newSecret(b, "file "+s.KeyFile)
	case s.KeyEnv != "":
		v, ok := lookupEnv(s.KeyEnv)
		if !ok {
			return Secret{}, fmt.Errorf("config: signer key variable %s is not set", s.KeyEnv)
		}
		return newSecret([]byte(v), "variable "+s.KeyEnv)
	default:
		return Secret{}, errors.New("config: no signer key source configured")
	}
}

func newSecret(b []byte, where string) (Secret, error) {
	trimmed := []byte(strings.TrimSpace(string(b)))
	for i := range b {
		b[i] = 0
	}
	if len(trimmed) == 0 {
		return Secret{}, fmt.Errorf("config: signer key in %s is empty", where)
	}
	return Secret{b: trimmed}, nil
}

// pathProblem reduces a filesystem error to a fixed phrase (the error text of
// *PathError would repeat the path, which we already print).
func pathProblem(err error) string {
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "does not exist"
	case errors.Is(err, os.ErrPermission):
		return "permission denied"
	default:
		return "cannot be read"
	}
}
