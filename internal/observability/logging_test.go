package observability_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"contractops/internal/observability"
)

const (
	seed  = "SBZVMB74Z76QZ3ZOY7UTDFYKMEGKW5XFJEB6PFKBF4UYSSWHG4EDH7PY"
	token = "ctk_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
	dsn   = "postgres://ops:hunter2@db.internal:5432/contractops"
)

func TestLoggerRedactsByKeyAndByShape(t *testing.T) {
	var buf bytes.Buffer
	log := observability.NewLogger(&buf, "info", "json")
	log.Info("message "+seed,
		"authorization", "Bearer "+token,
		"note", "the token is "+token+" and the key "+seed,
		"database_url", dsn,
		"err", errors.New("dial "+dsn+" failed"),
		"password", "hunter2",
		"harmless", "payment_vault",
		"count", 3,
	)
	out := buf.String()
	for _, secret := range []string{seed[5:30], token[4:20], "hunter2", "db.internal"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log leaks %q: %s", secret, out)
		}
	}
	for _, keep := range []string{"payment_vault", `"count":3`, "dial", "failed"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("log lost %q: %s", keep, out)
		}
	}
}

func TestLoggerLevelsAndFormats(t *testing.T) {
	var buf bytes.Buffer
	log := observability.NewLogger(&buf, "warn", "text")
	log.Info("quiet")
	log.Warn("loud")
	if strings.Contains(buf.String(), "quiet") || !strings.Contains(buf.String(), "loud") {
		t.Fatalf("out = %q", buf.String())
	}
}

func TestScrubKeepsOrdinaryText(t *testing.T) {
	for _, s := range []string{"GDSP2OSU7X2RTGHC3SVAD7YMDUPUMLPA5BL5NMOADC3KR4Q3N5MGKXRX", "CC76B5FM3HLFV7OSTK6EDJ5U4X54T3WLPGNB4GHTVFQBGJPESS4X7T4O", "3299ff3f16f43873313e8ba7daa0423817b2d66f046a22ae68eebfffba8c3469", "operation moved to CONFIRMED"} {
		if observability.Scrub(s) != s {
			t.Errorf("Scrub changed public data %q -> %q", s, observability.Scrub(s))
		}
	}
}
