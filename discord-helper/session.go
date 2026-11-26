package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// SessionFileName is the helper's own state, the part docs/network-bridge-spec.md calls
// bridge.db for the bridgev2 networks: the token and whose it is. It is the only file that holds
// the credential, and it is written 0600.
const SessionFileName = "session.json"

// MessagesFileName is the history Bartleby reads.
const MessagesFileName = "messages.sqlite"

// Session is what session.json holds.
//
// Token is empty after Discord rejects it (BAD_CREDENTIALS): the account it belonged to is kept,
// so the history in messages.sqlite stays tied to it and a fresh login to the same account picks
// up where it left off, while a login to a different account is refused (store_mismatch).
type Session struct {
	Token    string `json:"token"`
	UserID   string `json:"user_id"`
	Username string `json:"username"`
}

// LoggedIn reports whether the session has a token to connect with.
func (s *Session) LoggedIn() bool { return s != nil && s.Token != "" }

// LoadSession reads session.json. A missing file is (nil, nil): never logged in on this Mac.
func LoadSession(dir string) (*Session, error) {
	raw, err := os.ReadFile(filepath.Join(dir, SessionFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read session: %w", err)
	}
	var s Session
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, fmt.Errorf("read session: %w", err)
	}
	return &s, nil
}

// SaveSession writes session.json atomically, 0600 from the first byte: the temporary file is
// created with that mode, so the token is never readable by anyone else even for an instant.
func SaveSession(dir string, s *Session) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".session-*.json")
	if err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write session: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write session: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write session: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	if err := os.Rename(name, filepath.Join(dir, SessionFileName)); err != nil {
		return fmt.Errorf("write session: %w", err)
	}
	return nil
}

// errStoreMismatch is the two-database rule's refusal (docs/network-bridge-spec.md).
var errStoreMismatch = errors.New("store_mismatch")

// CheckStores enforces the two-database rule before serve opens anything. The session and the
// history belong together:
//
//   - session.json without messages.sqlite means the history was lost while the helper still
//     thinks it backfilled it. Serving would leave the person with an empty inbox that never
//     fills, so it refuses.
//   - messages.sqlite that belongs to an account (meta remote_id) without session.json means the
//     session was lost. A new login could be another account, and its messages would land in
//     this one's history, so it refuses too.
//
// A messages.sqlite with no account in it (serve ran, nobody logged in yet) is not a mismatch.
// `logout` deletes both and is the way out of either refusal.
func CheckStores(dir string, sess *Session) (string, error) {
	_, err := os.Stat(filepath.Join(dir, MessagesFileName))
	haveMessages := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	switch {
	case sess != nil && !haveMessages:
		return "session.json exists but messages.sqlite does not: the history is gone and would never come back. Log out to start again.", errStoreMismatch
	case sess == nil && haveMessages:
		owner, err := storeOwner(filepath.Join(dir, MessagesFileName))
		if err != nil {
			return "", err
		}
		if owner != "" {
			return "messages.sqlite holds an account's history but session.json is gone. Log out to start again.", errStoreMismatch
		}
	}
	return "", nil
}

func storeOwner(path string) (string, error) {
	s, err := OpenMessageStore(path)
	if err != nil {
		return "", err
	}
	defer s.Close()
	return s.Meta(bgctx(), metaRemoteID), nil
}

// RemoveStores deletes everything the helper keeps for the account, together, as the
// two-database rule requires: the session, the history and its WAL, and downloaded media.
func RemoveStores(dir string) error {
	var errs []error
	for _, name := range []string{SessionFileName, MessagesFileName, MessagesFileName + "-wal", MessagesFileName + "-shm"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "media")); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
