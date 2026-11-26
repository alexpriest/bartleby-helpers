package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func openTestStore(t *testing.T) *MessageStore {
	t.Helper()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), MessagesFileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func columns(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?) ORDER BY cid`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

// The schema is the contract's (docs/network-bridge-spec.md, "messages.sqlite (schema 1 of the
// bridge family)"), column for column and in order, so one Swift reader serves every network.
func TestStoreSchemaIsTheBridgeContract(t *testing.T) {
	s := openTestStore(t)
	want := map[string][]string{
		"chat": {"jid", "name", "is_group", "last_message_at", "read_through", "marked_unread",
			"muted_until", "avatar_path", "other_user"},
		// The contract's fifteen, then the two helper-private download columns.
		"message": {"chat_jid", "id", "sender_jid", "from_me", "timestamp", "kind", "text", "push_name",
			"target_id", "media_state", "media_path", "media_mime", "edited_at", "deleted", "reply_to",
			"media_url", "media_size"},
		"contact": {"jid", "push_name", "avatar_path", "identifier"},
		"meta":    {"key", "value"},
	}
	for table, cols := range want {
		if got := columns(t, s.db, table); !reflect.DeepEqual(got, cols) {
			t.Errorf("%s columns = %v, want %v", table, got, cols)
		}
	}
	ctx := context.Background()
	if v := s.Meta(ctx, "schema_version"); v != "bridge-1" {
		t.Errorf("schema_version = %q, want bridge-1", v)
	}
	if v := s.Meta(ctx, "network"); v != "discord" {
		t.Errorf("network = %q, want discord", v)
	}
	var pk int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('message') WHERE pk > 0`).Scan(&pk); err != nil || pk != 2 {
		t.Errorf("message primary key has %d columns (err %v), want (chat_jid, id)", pk, err)
	}
}

func TestStoreRefusesAnotherNetworksHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), MessagesFileName)
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.SetMeta(context.Background(), "network", "telegram")
	_ = s.Close()
	if _, err := OpenMessageStore(path); err == nil {
		t.Fatal("opened a telegram store as Discord's")
	}
}

func TestPutReportsNewOnceAndNeverMovesTheChatBack(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := Message{ChatJID: "c1", ID: "2", Timestamp: 5000, Kind: "text", Text: "hi"}
	if isNew, err := s.Put(ctx, m, false); err != nil || !isNew {
		t.Fatalf("first put new=%v err=%v", isNew, err)
	}
	if isNew, _ := s.Put(ctx, m, false); isNew {
		t.Fatal("a replay was announced as new")
	}
	_, _ = s.Put(ctx, Message{ChatJID: "c1", ID: "1", Timestamp: 1000, Kind: "text"}, false)
	c, _, _ := s.Chat(ctx, "c1")
	if c.LastMessageAt != 5000 {
		t.Fatalf("last_message_at = %d, want 5000", c.LastMessageAt)
	}
}

func TestEditDeleteAndReactionRows(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	mustPut := func(m Message) {
		t.Helper()
		if _, err := s.Put(ctx, m, true); err != nil {
			t.Fatal(err)
		}
	}
	mustPut(Message{ChatJID: "c", ID: "10", Timestamp: 1000, Kind: "image", Text: "look", MediaURL: "u1"})
	mustPut(Message{ChatJID: "c", ID: "10.1", Timestamp: 1000, Kind: "image", MediaURL: "u2"})
	mustPut(ReactionRow("c", "10", "u-alice", "me", "👍", 2000))

	// An edit changes the text and stamps the time; it never moves the message.
	if ok, err := s.Edit(ctx, "c", "10", "look again", 3000); err != nil || !ok {
		t.Fatalf("edit ok=%v err=%v", ok, err)
	}
	m, _, _ := s.Get(ctx, "c", "10")
	if m.Text != "look again" || m.EditedAt != 3000 || m.Timestamp != 1000 {
		t.Fatalf("after edit: %+v", m)
	}

	// One reaction row per sender and target: a second emoji replaces the first.
	mustPut(ReactionRow("c", "10", "u-alice", "me", "❤️", 2500))
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE kind = 'reaction'`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d reaction rows, want 1", n)
	}
	// Removing an emoji that is no longer the stored one leaves the row.
	if ok, _ := s.RemoveReaction(ctx, "c", "10", "u-alice", "👍"); ok {
		t.Fatal("removed a reaction by an emoji it no longer has")
	}
	if ok, _ := s.RemoveReaction(ctx, "c", "10", "u-alice", "❤️"); !ok {
		t.Fatal("did not remove the current reaction")
	}
	mustPut(ReactionRow("c", "10", "u-bob", "me", "😂", 2600))

	// A delete keeps every part's row, blanks it, and takes the reactions with it.
	if ok, err := s.MarkDeleted(ctx, "c", "10"); err != nil || !ok {
		t.Fatalf("delete ok=%v err=%v", ok, err)
	}
	for _, id := range []string{"10", "10.1"} {
		m, found, _ := s.Get(ctx, "c", id)
		if !found || !m.Deleted || m.Text != "" {
			t.Fatalf("%s after delete: found=%v %+v", id, found, m)
		}
	}
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE kind = 'reaction'`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d reaction rows survived the delete", n)
	}
	// A late replay of the message does not bring it back.
	mustPut(Message{ChatJID: "c", ID: "10", Timestamp: 1000, Kind: "image", Text: "look"})
	if m, _, _ := s.Get(ctx, "c", "10"); !m.Deleted || m.Text != "" {
		t.Fatalf("replay undeleted the row: %+v", m)
	}
	// Edits of a deleted message are refused.
	if ok, _ := s.Edit(ctx, "c", "10", "zombie", 4000); ok {
		t.Fatal("edited a deleted message")
	}
}

func TestDeletePrefixIsNotAWildcard(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	_, _ = s.Put(ctx, Message{ChatJID: "c", ID: "1_", Timestamp: 1, Kind: "text", Text: "a"}, false)
	_, _ = s.Put(ctx, Message{ChatJID: "c", ID: "12.1", Timestamp: 1, Kind: "text", Text: "b"}, false)
	_, _ = s.MarkDeleted(ctx, "c", "1_")
	if m, _, _ := s.Get(ctx, "c", "12.1"); m.Deleted {
		t.Fatal("deleting 1_ deleted 12.1: LIKE was not escaped")
	}
}

func TestReadThroughOnlyMovesForward(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	_, _ = s.UpsertChat(ctx, Chat{JID: "c"})
	if moved, _ := s.SetReadThrough(ctx, "c", 2000); !moved {
		t.Fatal("did not record a read")
	}
	if moved, _ := s.SetReadThrough(ctx, "c", 1000); moved {
		t.Fatal("read state moved back")
	}
}

func TestUpsertChatKeepsKnownNameAndOtherUser(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	if changed, _ := s.UpsertChat(ctx, Chat{JID: "c", Name: "Alice", OtherUser: "u1"}); !changed {
		t.Fatal("new chat not reported as changed")
	}
	if changed, _ := s.UpsertChat(ctx, Chat{JID: "c", Name: " "}); changed {
		t.Fatal("an empty name changed the row")
	}
	c, _, _ := s.Chat(ctx, "c")
	if c.Name != "Alice" || c.OtherUser != "u1" {
		t.Fatalf("chat = %+v", c)
	}
}

func TestSessionFileIsPrivate(t *testing.T) {
	dir := t.TempDir()
	if err := SaveSession(dir, &Session{Token: "secret", UserID: "1"}); err != nil {
		t.Fatal(err)
	}
	if mode := fileMode(t, filepath.Join(dir, SessionFileName)); mode != 0o600 {
		t.Fatalf("session.json mode %o, want 600", mode)
	}
	got, err := LoadSession(dir)
	if err != nil || got.Token != "secret" {
		t.Fatalf("load = %+v err=%v", got, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left temporary files behind: %v", entries)
	}
}

// The two-database rule (docs/network-bridge-spec.md): the session and the history live and die
// together, and serve refuses when only one of them is left.
func TestCheckStoresTwoDatabaseRule(t *testing.T) {
	t.Run("session without history", func(t *testing.T) {
		dir := t.TempDir()
		_ = SaveSession(dir, &Session{Token: "t", UserID: "1"})
		sess, _ := LoadSession(dir)
		if _, err := CheckStores(dir, sess); err != errStoreMismatch {
			t.Fatalf("err = %v, want store_mismatch", err)
		}
	})
	t.Run("an account's history without its session", func(t *testing.T) {
		dir := t.TempDir()
		s, _ := OpenMessageStore(filepath.Join(dir, MessagesFileName))
		_ = s.SetMeta(context.Background(), metaRemoteID, "1")
		_ = s.Close()
		if _, err := CheckStores(dir, nil); err != errStoreMismatch {
			t.Fatalf("err = %v, want store_mismatch", err)
		}
	})
	t.Run("a store nobody logged in to", func(t *testing.T) {
		dir := t.TempDir()
		s, _ := OpenMessageStore(filepath.Join(dir, MessagesFileName))
		_ = s.Close()
		if _, err := CheckStores(dir, nil); err != nil {
			t.Fatalf("err = %v, want none", err)
		}
	})
	t.Run("both", func(t *testing.T) {
		dir := t.TempDir()
		seedLoggedIn(t, dir, "t", "1")
		sess, _ := LoadSession(dir)
		if _, err := CheckStores(dir, sess); err != nil {
			t.Fatalf("err = %v, want none", err)
		}
	})
}
