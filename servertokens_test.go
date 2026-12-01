package main

import (
	"fmt"
	"testing"
	"time"
)

// Server tokens found for casts are kept a minute (misses too), and the cache stays bounded.
func TestServerTokensAreKeptAMinute(t *testing.T) {
	c := &serverTokens{m: map[string]serverToken{}}
	c.put("m|h", "access")
	c.put("m|other", "")
	if a, ok := c.get("m|h"); !ok || a != "access" {
		t.Fatalf("hit: %q %v", a, ok)
	}
	if a, ok := c.get("m|other"); !ok || a != "" {
		t.Fatalf("a kept miss: %q %v", a, ok)
	}
	c.m["m|h"] = serverToken{access: "access", at: time.Now().Add(-2 * serverTokenFor)}
	if _, ok := c.get("m|h"); ok {
		t.Fatal("a stale entry was used")
	}
	for i := 0; i < 200; i++ {
		c.put(fmt.Sprintf("m%d|h", i), "x")
	}
	if len(c.m) > 64 {
		t.Fatalf("cache grew to %d", len(c.m))
	}
}
