// Package observability builds the process logger. Logs are the one output
// that is easy to leak secrets through, so the handler redacts by key name
// and by value shape, on top of the types that already redact themselves.
package observability

import (
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
)

// Redacted replaces a removed value.
const Redacted = "[REDACTED]"

var (
	sensitiveKeys = []string{"authorization", "password", "passwd", "secret", "seed", "token", "api_key", "apikey", "private", "credential", "cookie", "database_url", "dsn"}
	// Value shapes that must never be printed, whatever the key is called.
	valueShapes = []struct {
		re   *regexp.Regexp
		with string
	}{
		{regexp.MustCompile(`\bS[A-Z2-7]{55}\b`), "[REDACTED_SEED]"},
		{regexp.MustCompile(`\bctk_[A-Za-z0-9_-]{16,}`), "[REDACTED_TOKEN]"},
		{regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`), "Bearer [REDACTED]"},
		{regexp.MustCompile(`(?i)\b(postgres|postgresql|redis|rediss)://[^\s"']+`), "[REDACTED_URL]"},
	}
)

// Scrub removes secret-shaped content from a string.
func Scrub(s string) string {
	for _, v := range valueShapes {
		s = v.re.ReplaceAllString(s, v.with)
	}
	return s
}

func sensitiveKey(k string) bool {
	k = strings.ToLower(k)
	for _, s := range sensitiveKeys {
		if strings.Contains(k, s) {
			return true
		}
	}
	return false
}

// NewLogger returns a slog logger writing to w. level is debug|info|warn|error,
// format is json|text.
func NewLogger(w io.Writer, level, format string) *slog.Logger {
	var lv slog.Level
	switch level {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: lv, ReplaceAttr: replaceAttr}
	if format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func replaceAttr(groups []string, a slog.Attr) slog.Attr {
	if a.Key == slog.TimeKey || a.Key == slog.LevelKey {
		return a
	}
	if sensitiveKey(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Scrub(a.Value.String()))
	case slog.KindAny:
		switch v := a.Value.Any().(type) {
		case error:
			return slog.String(a.Key, Scrub(v.Error()))
		case fmt.Stringer:
			return slog.String(a.Key, Scrub(v.String()))
		}
	case slog.KindLogValuer:
		return replaceAttr(groups, slog.Attr{Key: a.Key, Value: a.Value.Resolve()})
	}
	return a
}
