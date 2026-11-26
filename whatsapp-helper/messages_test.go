package main

import (
	"context"
	"database/sql"
	"flag"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func openTestStore(t *testing.T) *MessageStore {
	t.Helper()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestPutReportsNewOnlyOnce(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := Message{ChatJID: "15125550100@s.whatsapp.net", ID: "A1", Timestamp: 1000, Kind: "text", Text: "hi"}
	isNew, err := s.Put(ctx, m, false)
	if err != nil || !isNew {
		t.Fatalf("first put: new=%v err=%v", isNew, err)
	}
	// A history sync replaying a message already seen live must not announce it again.
	isNew, err = s.Put(ctx, m, false)
	if err != nil || isNew {
		t.Fatalf("replayed put: new=%v err=%v", isNew, err)
	}
}

func TestLastMessageAtNeverMovesBack(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "15125550100@s.whatsapp.net"
	mustPut(t, s, Message{ChatJID: chat, ID: "new", Timestamp: 5000, Kind: "text"})
	// History arrives after live messages, oldest last; the chat must not sink in the list.
	mustPut(t, s, Message{ChatJID: chat, ID: "old", Timestamp: 1000, Kind: "text"})
	chats, err := s.Chats(ctx, 10)
	if err != nil || len(chats) != 1 || chats[0].LastMessageAt != 5000 {
		t.Fatalf("chats = %+v err=%v, want last_message_at 5000", chats, err)
	}
}

func TestEmptyNameNeverOverwritesAKnownOne(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "120363000000000000@g.us"
	if err := s.SetChatName(ctx, chat, "Book club", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChatName(ctx, chat, "  ", true); err != nil {
		t.Fatal(err)
	}
	chats, _ := s.Chats(ctx, 10)
	if len(chats) != 1 || chats[0].Name != "Book club" || !chats[0].IsGroup {
		t.Fatalf("chats = %+v", chats)
	}
}

func TestMessagesNewestFirst(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "15125550100@s.whatsapp.net"
	mustPut(t, s, Message{ChatJID: chat, ID: "1", Timestamp: 1000, Kind: "text", Text: "first"})
	mustPut(t, s, Message{ChatJID: chat, ID: "2", Timestamp: 2000, Kind: "text", Text: "second", FromMe: true})
	rows, err := s.Messages(ctx, chat, 10)
	if err != nil || len(rows) != 2 || rows[0].Text != "second" || !rows[0].FromMe {
		t.Fatalf("rows = %+v err=%v", rows, err)
	}
}

func TestSummarize(t *testing.T) {
	cases := []struct {
		name     string
		msg      *waE2E.Message
		kind     string
		text     string
		isRecord bool
	}{
		{"plain", &waE2E.Message{Conversation: proto.String("hello")}, "text", "hello", true},
		{"extended", &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("link https://x.y")}}, "text", "link https://x.y", true},
		{"captioned photo", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("beach")}}, "image", "beach", true},
		{"reaction", &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String("👍")}}, "reaction", "👍", true},
		{"protocol traffic", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}, "", "", false},
		{"nil", nil, "", "", false},
		{"context info only (history stub)", &waE2E.Message{MessageContextInfo: &waE2E.MessageContextInfo{}}, "", "", false},
		{"empty", &waE2E.Message{}, "", "", false},
		{"poll vote", &waE2E.Message{PollUpdateMessage: &waE2E.PollUpdateMessage{}}, "", "", false},
		{"encrypted reaction", &waE2E.Message{EncReactionMessage: &waE2E.EncReactionMessage{}}, "", "", false},
		{"pin", &waE2E.Message{PinInChatMessage: &waE2E.PinInChatMessage{}}, "", "", false},
		{"event", &waE2E.Message{EventMessage: &waE2E.EventMessage{Name: proto.String("Dinner")}}, "event", "Dinner", true},
		{"something new names its field", &waE2E.Message{StickerPackMessage: &waE2E.StickerPackMessage{}}, "unsupported:stickerPackMessage", "", true},
	}
	for _, c := range cases {
		kind, text, ok := Summarize(c.msg)
		if kind != c.kind || text != c.text || ok != c.isRecord {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q, %v)", c.name, kind, text, ok, c.kind, c.text, c.isRecord)
		}
	}
}

func TestParseChat(t *testing.T) {
	good := map[string]string{
		"+1 (512) 555-0100":             "15125550100@s.whatsapp.net",
		"15125550100":                   "15125550100@s.whatsapp.net",
		"15125550100@s.whatsapp.net":    "15125550100@s.whatsapp.net",
		"15125550100:12@s.whatsapp.net": "15125550100@s.whatsapp.net",
		"120363000000000000@g.us":       "120363000000000000@g.us",
	}
	for in, want := range good {
		jid, err := ParseChat(in)
		if err != nil || jid.String() != want {
			t.Errorf("ParseChat(%q) = %v, %v; want %s", in, jid, err, want)
		}
	}
	for _, bad := range []string{"", "alex", "123", "+1 512 555 0100 ext 9"} {
		if _, err := ParseChat(bad); err == nil {
			t.Errorf("ParseChat(%q) succeeded, want an error", bad)
		}
	}
}

func mustPut(t *testing.T, s *MessageStore, m Message) {
	t.Helper()
	if _, err := s.Put(context.Background(), m, false); err != nil {
		t.Fatal(err)
	}
}

func TestOnlyOneHelperPerAccount(t *testing.T) {
	dir := t.TempDir()
	unlock, err := lockDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockDir(dir); err == nil {
		t.Fatal("a second helper got the lock; two connections on one session kick each other off")
	}
	unlock()
	again, err := lockDir(dir)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	again()
}

func TestOneToOneChatFallsBackToPushName(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	dm, group := "15125550100@s.whatsapp.net", "120363000000000000@g.us"
	mustPut(t, s, Message{ChatJID: dm, ID: "1", Timestamp: 2000, Kind: "text"})
	if _, err := s.Put(ctx, Message{ChatJID: group, ID: "2", Timestamp: 1000, Kind: "text"}, true); err != nil {
		t.Fatal(err)
	}
	_ = s.SetChatName(ctx, group, "Book club", true)
	_ = s.SetPushName(ctx, dm, "Sam")
	_ = s.SetPushName(ctx, group, "should not win over the group's own name")
	chats, err := s.Chats(ctx, 10)
	if err != nil || len(chats) != 2 || chats[0].Name != "Sam" || chats[1].Name != "Book club" {
		t.Fatalf("chats = %+v err=%v", chats, err)
	}
}

func TestFlagsMayFollowTheVerb(t *testing.T) {
	for _, args := range [][]string{{"chats", "--limit", "3"}, {"--limit", "3", "chats"}} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		limit := fs.Int("limit", 50, "")
		rest, err := parseInterleaved(fs, args)
		if err != nil || *limit != 3 || len(rest) != 1 || rest[0] != "chats" {
			t.Errorf("%v: limit=%d rest=%v err=%v", args, *limit, rest, err)
		}
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Int("limit", 50, "")
	rest, _ := parseInterleaved(fs, []string{"send", "15125550100", "--", "--help is just text"})
	if len(rest) != 3 || rest[2] != "--help is just text" {
		t.Errorf("text after -- was not kept as text: %v", rest)
	}
}

func TestReadThroughOnlyMovesForwardAndClearsMarkedUnread(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "15125550100@s.whatsapp.net"
	mustPut(t, s, Message{ChatJID: chat, ID: "m1", Timestamp: 5000, Kind: "text"})
	if _, err := s.MarkUnread(ctx, chat); err != nil {
		t.Fatal(err)
	}
	state, err := s.MarkRead(ctx, chat, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if state.ReadThrough != 5000 || state.MarkedUnread {
		t.Fatalf("after read: %+v", state)
	}
	// An older read arriving late (a receipt for an earlier message) must not undo a newer one.
	state, err = s.MarkRead(ctx, chat, 1000)
	if err != nil || state.ReadThrough != 5000 {
		t.Fatalf("older read moved read_through back: %+v err=%v", state, err)
	}
	state, err = s.MarkUnread(ctx, chat)
	if err != nil || !state.MarkedUnread || state.ReadThrough != 5000 {
		t.Fatalf("mark unread: %+v err=%v", state, err)
	}
}

func TestSchemaOneStoreGainsReadState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	// The spike's schema 1 chat table, with a row in it.
	if _, err := db.Exec(`CREATE TABLE chat (jid TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', is_group INTEGER NOT NULL DEFAULT 0, last_message_at INTEGER NOT NULL DEFAULT 0);
		INSERT INTO chat (jid, last_message_at) VALUES ('a@s.whatsapp.net', 7)`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state, err := s.ReadState(context.Background(), "a@s.whatsapp.net")
	if err != nil || state.ReadThrough != 0 || state.MarkedUnread {
		t.Fatalf("migrated row: %+v err=%v", state, err)
	}
	// Opening twice must not try to add the columns again.
	s2, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()
}

func TestReactionTargetIsStored(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "120363000000000000@g.us"
	reaction := &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{
		Text: proto.String("❤️"), Key: &waCommon.MessageKey{ID: proto.String("TARGET")},
	}}
	if got := ReactionTarget(reaction); got != "TARGET" {
		t.Fatalf("ReactionTarget = %q", got)
	}
	mustPut(t, s, Message{ChatJID: chat, ID: "R1", Timestamp: 2000, Kind: "reaction", Text: "❤️", TargetID: "TARGET"})
	var target string
	if err := s.db.QueryRowContext(ctx, `SELECT target_id FROM message WHERE id = 'R1'`).Scan(&target); err != nil || target != "TARGET" {
		t.Fatalf("target_id = %q err=%v", target, err)
	}
}

func TestReactionTargetMigratesASchemaTwoStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE message (chat_jid TEXT NOT NULL, id TEXT NOT NULL, sender_jid TEXT NOT NULL DEFAULT '',
		from_me INTEGER NOT NULL DEFAULT 0, timestamp INTEGER NOT NULL, kind TEXT NOT NULL, text TEXT NOT NULL DEFAULT '',
		push_name TEXT NOT NULL DEFAULT '', PRIMARY KEY (chat_jid, id));
		INSERT INTO message (chat_jid, id, timestamp, kind, text) VALUES ('c', 'old', 1, 'reaction', '👍')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var target, version string
	if err := s.db.QueryRow(`SELECT target_id FROM message WHERE id = 'old'`).Scan(&target); err != nil || target != "" {
		t.Fatalf("legacy target = %q err=%v", target, err)
	}
	if err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != "4" {
		t.Fatalf("schema_version = %q err=%v", version, err)
	}
}
