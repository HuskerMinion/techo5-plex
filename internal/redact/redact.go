// Package redact keeps Plex tokens out of the log. Every token the add-on handles is registered with
// Secret, and the log handler replaces each registered value, and anything that looks like a token in
// a query string, before a line is written. The callers already avoid logging URLs that carry a token;
// this is the net under them.
package redact

import (
	"context"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	maxSecretLen = 512
	maxSecrets   = 64
	maxKept      = 32
)

var (
	mu      sync.RWMutex
	pinned  []string // the linked accounts' own tokens
	ring    []string
	next    int
	secrets = map[string]struct{}{}
	kept    []string // the account's server and transient tokens: Keep's, apart from LAN casts'
)

// maxPinned bounds the pinned tokens: the linked accounts', a few more for relinks.
const maxPinned = 32

// Pin registers a linked account's own token so a flood of transient or cast tokens never evicts it.
// An unlinked account's token stays pinned: it was the account's, and may still be in use until it
// is revoked.
func Pin(s string) {
	if len(s) < 8 || len(s) > maxSecretLen {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if slices.Contains(pinned, s) {
		return
	}
	if len(pinned) >= maxPinned {
		pinned = pinned[1:]
	}
	pinned = append(pinned, s)
}

func isPinned(s string) bool { return slices.Contains(pinned, s) }

// Keep registers one of the account's own server or transient tokens. They are kept apart from
// Secret's, so a flood of casts on the network can't push them out; at most maxKept are kept, the
// oldest going first, and a library read registers the ones in use again.
func Keep(s string) {
	if len(s) < 8 || len(s) > maxSecretLen {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if isPinned(s) {
		return
	}
	for i, k := range kept {
		if k == s {
			kept = append(append(kept[:i:i], kept[i+1:]...), s) // newest again
			return
		}
	}
	if len(kept) >= maxKept {
		kept = kept[1:]
	}
	kept = append(kept, s)
}

// Secret registers a value that must never be written to the log. Short values are ignored (they
// would replace ordinary words), as are overly long ones, and at most maxSecrets recent values are
// kept so unauthenticated LAN requests cannot grow the set without bound.
func Secret(s string) {
	if len(s) < 8 || len(s) > maxSecretLen {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if isPinned(s) {
		return
	}
	if _, ok := secrets[s]; ok {
		return
	}
	if len(ring) < maxSecrets {
		ring = append(ring, s)
		secrets[s] = struct{}{}
		return
	}
	delete(secrets, ring[next])
	ring[next] = s
	secrets[s] = struct{}{}
	next = (next + 1) % maxSecrets
}

// queryToken is a token in a query string or a header-like dump: X-Plex-Token=..., token=...,
// X-Plex-Token: ...
var queryToken = regexp.MustCompile(`(?i)((?:x-plex-token|token|authToken)["']?\s*[=:]\s*["']?)[^&\s"'<>]+`)

// String is s with every secret and token-looking value replaced.
func String(s string) string {
	mu.RLock()
	for _, p := range pinned {
		if strings.Contains(s, p) {
			s = strings.ReplaceAll(s, p, "<token>")
		}
	}
	for sec := range secrets {
		if strings.Contains(s, sec) {
			s = strings.ReplaceAll(s, sec, "<token>")
		}
	}
	for _, k := range kept {
		if strings.Contains(s, k) {
			s = strings.ReplaceAll(s, k, "<token>")
		}
	}
	mu.RUnlock()
	return queryToken.ReplaceAllString(s, "${1}<token>")
}

// Handler wraps h so every attribute and message is passed through String.
func Handler(h slog.Handler) slog.Handler { return handler{h} }

type handler struct{ h slog.Handler }

func (r handler) Enabled(ctx context.Context, l slog.Level) bool { return r.h.Enabled(ctx, l) }

func (r handler) Handle(ctx context.Context, rec slog.Record) error {
	out := slog.NewRecord(rec.Time, rec.Level, String(rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(attr(a))
		return true
	})
	return r.h.Handle(ctx, out)
}

func (r handler) WithAttrs(as []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(as))
	for i, a := range as {
		clean[i] = attr(a)
	}
	return handler{r.h.WithAttrs(clean)}
}

func (r handler) WithGroup(name string) slog.Handler { return handler{r.h.WithGroup(name)} }

func attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, String(v.String()))
	case slog.KindGroup:
		g := v.Group()
		clean := make([]any, len(g))
		for i, ga := range g {
			clean[i] = attr(ga)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, String(x.Error()))
		case interface{ String() string }:
			return slog.String(a.Key, String(x.String()))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}
