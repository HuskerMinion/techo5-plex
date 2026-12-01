// Package state keeps what the add-on must remember across restarts: the client identifier Plex knows
// the device by, and the linked accounts (each its token and name). One JSON file, mode 0600, written whole
// to a temporary file and renamed over the old one, so a power cut leaves the old file or the new one.
package state

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// State is the file's content.
type State struct {
	// ClientID is the X-Plex-Client-Identifier: made once and kept, because plex.tv binds the
	// account's token to it and every controller dedupes players on it.
	ClientID string `json:"clientIdentifier"`
	// Accounts are the linked Plex accounts, the first linked first. Every one lists the player in
	// its own apps (a Plex Home member's apps only see players linked to their account); voice uses
	// the first.
	Accounts []Account `json:"accounts,omitempty"`

	// Token, User and UserID are the one account of a file from before 0.4.0: read into Accounts by
	// Open, and written as the first account, so an older add-on put back still finds it linked.
	Token  string `json:"token,omitempty"`
	User   string `json:"user,omitempty"`
	UserID string `json:"userID,omitempty"`
}

// Account is one linked Plex account.
type Account struct {
	Token  string `json:"token"`
	User   string `json:"user,omitempty"`
	UserID string `json:"userID,omitempty"`
}

// MaxAccounts bounds the accounts linked at once (a Plex Home has at most 15 members).
const MaxAccounts = 15

// ErrTooManyAccounts is a link past MaxAccounts.
var ErrTooManyAccounts = fmt.Errorf("at most %d accounts can be linked", MaxAccounts)

// Linked is whether an account is linked.
func (s State) Linked() bool { return len(s.Accounts) > 0 }

// Primary is the first linked account, the one voice uses; empty when none is.
func (s State) Primary() Account {
	if len(s.Accounts) == 0 {
		return Account{}
	}
	return s.Accounts[0]
}

// Tokens are the linked accounts' tokens, the first first.
func (s State) Tokens() []string {
	out := make([]string, 0, len(s.Accounts))
	for _, a := range s.Accounts {
		out = append(out, a.Token)
	}
	return out
}

// Add links an account, or replaces the one of the same user (a link again gives a new token); a new
// one past MaxAccounts is refused.
func (s *State) Add(a Account) error {
	// A new slice every time: the store's copy shares the old one until the update is written.
	accts := append([]Account(nil), s.Accounts...)
	for i, old := range accts {
		if (a.UserID != "" && old.UserID == a.UserID) || old.Token == a.Token {
			accts[i] = a
			s.Accounts = accts
			return nil
		}
	}
	if len(accts) >= MaxAccounts {
		return ErrTooManyAccounts
	}
	s.Accounts = append(accts, a)
	return nil
}

// Remove unlinks the account of userID (or, for an account whose user id was never read, of that
// token), and answers it; ok is false when there is none.
func (s *State) Remove(userID string) (Account, bool) {
	for i, a := range s.Accounts {
		if (userID != "" && a.UserID == userID) || (a.UserID == "" && a.Token == userID) {
			s.Accounts = append(append([]Account(nil), s.Accounts[:i]...), s.Accounts[i+1:]...)
			return a, true
		}
	}
	return Account{}, false
}

// Store is the file and a copy of it in memory.
type Store struct {
	path string
	mu   sync.Mutex
	s    State
}

// FileName is the file in the data directory.
const FileName = "state.json"

// Open reads the state in dir, making dir (0700) and a client identifier if there are none yet.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	st := &Store{path: filepath.Join(dir, FileName)}
	b, err := os.ReadFile(st.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &st.s); err != nil {
			return nil, fmt.Errorf("%s is not readable: %w", st.path, err)
		}
	}
	changed := false
	if st.s.ClientID == "" {
		st.s.ClientID, changed = NewUUID(), true
	}
	// A file from before 0.4.0: its one account becomes the first of the list.
	if st.s.Token != "" && len(st.s.Accounts) == 0 {
		st.s.Accounts = []Account{{Token: st.s.Token, User: st.s.User, UserID: st.s.UserID}}
		changed = true
	}
	if changed {
		if err := st.writeLocked(); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// Get is a copy of the state.
func (st *Store) Get() State {
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.s
	s.Accounts = append([]Account(nil), s.Accounts...)
	return s
}

// Update changes the state and writes it. The client identifier cannot be cleared.
func (st *Store) Update(fn func(*State)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	next := st.s
	fn(&next)
	if next.ClientID == "" {
		next.ClientID = st.s.ClientID
	}
	prev := st.s
	st.s = next
	if err := st.writeLocked(); err != nil {
		st.s = prev
		return err
	}
	return nil
}

func (st *Store) writeLocked() error {
	// The first account in the old fields too, for an add-on from before 0.4.0.
	p := st.s.Primary()
	st.s.Token, st.s.User, st.s.UserID = p.Token, p.User, p.UserID
	b, err := json.MarshalIndent(st.s, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(st.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), st.path)
}

// NewUUID is a random (version 4) UUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
