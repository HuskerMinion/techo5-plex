package redact

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// A token never reaches the log: not as a registered value, not in a query string, not in an error.
func TestTokensAreRedacted(t *testing.T) {
	var b bytes.Buffer
	l := slog.New(Handler(slog.NewTextHandler(&b, nil)))
	Secret("registered-secret-value")
	l.Info("got registered-secret-value", "url", "http://x/?a=1&X-Plex-Token=abcdef123&b=2",
		"err", errors.New(`Get "http://x/?token=zzz9999": refused`), "plain", "registered-secret-value")
	out := b.String()
	for _, bad := range []string{"registered-secret-value", "abcdef123", "zzz9999"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q is in the log: %s", bad, out)
		}
	}
	if !strings.Contains(out, "a=1") || !strings.Contains(out, "b=2") {
		t.Errorf("too much went: %s", out)
	}
}

func TestSecretSetIsBoundedAndKeepsPinned(t *testing.T) {
	Pin("pinned-account-secret")
	tooLong := strings.Repeat("x", maxSecretLen+1)
	Secret(tooLong)
	if String(tooLong) != tooLong {
		t.Fatal("overly long secret was registered")
	}
	for i := range maxSecrets + 20 {
		Secret(fmt.Sprintf("transient-secret-%03d", i))
	}
	mu.RLock()
	n := len(secrets)
	mu.RUnlock()
	if n > maxSecrets {
		t.Fatalf("kept %d secrets, max %d", n, maxSecrets)
	}
	if got := String("has pinned-account-secret and transient-secret-083"); strings.Contains(got, "pinned-account-secret") || strings.Contains(got, "transient-secret-083") {
		t.Fatalf("expected pinned and newest transient redacted: %s", got)
	}
}

// The account's server tokens are kept apart: casts on the network can't push them out.
func TestKeptTokensSurviveAFloodOfCasts(t *testing.T) {
	Keep("server-token-abcdef")
	for i := 0; i < 3*maxSecrets; i++ {
		Secret(fmt.Sprintf("cast-token-%08d", i))
	}
	if got := String("x server-token-abcdef y"); got != "x <token> y" {
		t.Fatalf("server token after a flood: %q", got)
	}
	for i := 0; i < 2*maxKept; i++ {
		Keep(fmt.Sprintf("kept-token-%08d", i))
	}
	if len(kept) > maxKept {
		t.Fatalf("kept %d", len(kept))
	}
}
