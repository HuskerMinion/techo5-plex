package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The state file is the owner's alone, keeps its client identifier, and comes back as it was saved.
func TestTheFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plex")
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := st.Get().ClientID
	if len(id) != 36 {
		t.Fatalf("client identifier %q", id)
	}
	if err := st.Update(func(s *State) { _ = s.Add(Account{Token: "tok", User: "kim", UserID: "1"}); s.ClientID = "" }); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v %v", fi.Mode(), err)
	}
	again, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if g := again.Get(); g.ClientID != id || g.Primary().Token != "tok" || g.Primary().User != "kim" || !g.Linked() {
		t.Errorf("read back %+v", g)
	}
}

// A file from before 0.4.0, with one account, opens as a list of one, and is written that way.
func TestTheOneAccountOfAnOldFileCarriesOver(t *testing.T) {
	dir := t.TempDir()
	old := `{"clientIdentifier":"11111111-2222-3333-4444-555555555555","token":"old-token","user":"kim","userID":"7"}`
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	g := st.Get()
	if len(g.Accounts) != 1 || g.Accounts[0] != (Account{Token: "old-token", User: "kim", UserID: "7"}) {
		t.Fatalf("carried over as %+v", g)
	}
	// Written with the list, and with the first account in the old fields for an older add-on.
	var onDisk struct {
		Token    string    `json:"token"`
		Accounts []Account `json:"accounts"`
	}
	b, _ := os.ReadFile(filepath.Join(dir, FileName))
	if err := json.Unmarshal(b, &onDisk); err != nil || len(onDisk.Accounts) != 1 || onDisk.Token != "old-token" {
		t.Fatalf("written as %s", b)
	}
	// The first account unlinked: the old fields follow the new first, and are empty with none.
	_ = st.Update(func(s *State) { _ = s.Add(Account{Token: "second", UserID: "8"}); s.Remove("7") })
	b, _ = os.ReadFile(filepath.Join(dir, FileName))
	_ = json.Unmarshal(b, &onDisk)
	if onDisk.Token != "second" {
		t.Fatalf("old fields after unlink: %s", b)
	}
	_ = st.Update(func(s *State) { s.Remove("8") })
	b, _ = os.ReadFile(filepath.Join(dir, FileName))
	if strings.Contains(string(b), "token") || strings.Contains(string(b), "second") {
		t.Fatalf("none linked: %s", b)
	}
}

// Accounts are added, a user linked again replaces their own, at most MaxAccounts, and one is removed.
func TestAccounts(t *testing.T) {
	var s State
	for i := 0; i < MaxAccounts; i++ {
		if err := s.Add(Account{Token: fmt.Sprintf("t%d", i), UserID: fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Add(Account{Token: "one-too-many", UserID: "x"}); err != ErrTooManyAccounts {
		t.Fatal("more than MaxAccounts")
	}
	if err := s.Add(Account{Token: "t0-new", UserID: "0", User: "kim"}); err != nil || s.Primary().Token != "t0-new" {
		t.Fatalf("relink: %v %+v", err, s.Primary())
	}
	if a, ok := s.Remove("3"); !ok || a.Token != "t3" || len(s.Accounts) != MaxAccounts-1 {
		t.Fatalf("remove: %v %+v", ok, a)
	}
	if _, ok := s.Remove("nobody"); ok {
		t.Fatal("removed nobody")
	}
}
