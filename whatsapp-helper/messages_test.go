package main

import (
	"context"
	"database/sql"
	"flag"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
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
		{"HD copy of a photo already shown", hdChild(waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}), "", "", false},
		{"HD copy of a video already shown", hdChild(waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD, &waE2E.Message{VideoMessage: &waE2E.VideoMessage{}}), "", "", false},
		{"album photo", hdChild(waE2E.MessageAssociation_MEDIA_ALBUM, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("beach")}}), "image", "beach", true},
		{"comment", &waE2E.Message{CommentMessage: &waE2E.CommentMessage{Message: &waE2E.Message{Conversation: proto.String("nice")}}}, "text", "nice", true},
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
	if err := s.db.QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil || version != "6" {
		t.Fatalf("schema_version = %q err=%v", version, err)
	}
}

// hdChild is what WhatsApp sends one second after a photo sent in HD: the HD copy, wrapped as an
// associated child that names the photo it upgrades. An album's photos arrive the same way.
func hdChild(kind waE2E.MessageAssociation_AssociationType, inner *waE2E.Message) *waE2E.Message {
	inner.MessageContextInfo = &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
		AssociationType:  kind.Enum(),
		ParentMessageKey: &waCommon.MessageKey{ID: proto.String("PARENT")},
	}}
	return &waE2E.Message{AssociatedChildMessage: &waE2E.FutureProofMessage{Message: inner}}
}

func TestUnwrapContentReachesTheAlbumPhoto(t *testing.T) {
	child := hdChild(waE2E.MessageAssociation_MEDIA_ALBUM, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Mimetype: proto.String("image/jpeg")}})
	if UnwrapContent(child).GetImageMessage() == nil {
		t.Fatal("an album photo must reach keepMedia as its ImageMessage, or it never downloads")
	}
}

// Rows stored before schema 5 kept no proto, so an HD copy can't be told from an album photo by its
// content. Every one on Alex's Mac followed a photo or video from the same sender within 11 s:
// they are HD copies of a photo already shown, and they showed as "A message Bartleby can't show
// yet" under it.
func TestSchemaFiveHidesStoredAssociatedChildren(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	chat := "120363000000000000@g.us"
	mustPut(t, s, Message{ChatJID: chat, ID: "child", Timestamp: 2000, Kind: "unsupported:associatedChildMessage"})
	mustPut(t, s, Message{ChatJID: chat, ID: "new", Timestamp: 3000, Kind: "unsupported:stickerPackMessage"})
	_, _ = s.db.Exec(`UPDATE meta SET value = '4' WHERE key = 'schema_version'`)
	_ = s.Close()
	s, err = OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	kinds := map[string]string{}
	rows, err := s.db.Query(`SELECT id, kind FROM message`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, kind string
		_ = rows.Scan(&id, &kind)
		kinds[id] = kind
	}
	_ = rows.Close()
	if kinds["child"] != "unsupported" || kinds["new"] != "unsupported:stickerPackMessage" {
		t.Fatalf("kinds = %v; want the child bare (hidden) and the other unknown kind untouched", kinds)
	}
}

func TestLIDMapKeepsOnlyAPrivacyIDAndANumber(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	lid, pn := "57397959725161@lid", "15125550100@s.whatsapp.net"
	if _, err := s.Put(ctx, Message{ChatJID: "120363000000000000@g.us", ID: "A1", SenderJID: lid, Timestamp: 1, Kind: "text"}, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UnmappedLIDs(ctx); len(got) != 1 || got[0] != lid {
		t.Fatalf("unmapped before: %v", got)
	}
	_ = s.PutLID(ctx, pn, lid) // backwards: ignored
	_ = s.PutLID(ctx, lid, "120363000000000000@g.us")
	if got, _ := s.UnmappedLIDs(ctx); len(got) != 1 {
		t.Fatalf("a malformed pair was stored: %v", got)
	}
	if err := s.PutLID(ctx, lid, pn); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.UnmappedLIDs(ctx); len(got) != 0 {
		t.Fatalf("unmapped after: %v", got)
	}
	var stored string
	if err := s.db.QueryRow(`SELECT pn FROM lid_map WHERE lid = ?`, lid).Scan(&stored); err != nil || stored != pn {
		t.Fatalf("lid_map: %q %v", stored, err)
	}
}

func TestGroupNameArrivesAfterLiveMessages(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	group := "120363000000000000@g.us"
	if _, err := s.Put(ctx, Message{ChatJID: group, ID: "A1", SenderJID: "1@lid", Timestamp: 5, Kind: "text"}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetChatName(ctx, group, "Book club", true); err != nil {
		t.Fatal(err)
	}
	chats, err := s.Chats(ctx, 10)
	if err != nil || len(chats) != 1 || chats[0].Name != "Book club" || chats[0].LastMessageAt != 5 {
		t.Fatalf("chats: %+v %v", chats, err)
	}
}

func TestRememberLIDTakesEitherOrder(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	h := &Helper{messages: s}
	lid := types.NewJID("57397959725161", types.HiddenUserServer)
	pn := types.NewJID("15125550100", types.DefaultUserServer)
	h.rememberLID(ctx, pn, lid)
	h.rememberLID(ctx, lid, types.EmptyJID)
	var stored string
	if err := s.db.QueryRow(`SELECT pn FROM lid_map WHERE lid = ?`, lid.String()).Scan(&stored); err != nil || stored != pn.String() {
		t.Fatalf("lid_map: %q %v", stored, err)
	}
}

// Break caught: a picture link is whatever WhatsApp's reply says, so the helper checks it.
func TestAvatarLinksStayOnWhatsAppServers(t *testing.T) {
	for link, want := range map[string]bool{
		"https://pps.whatsapp.net/v/t61/abc.jpg?oh=1": true,
		"https://mmg.whatsapp.net/x":                  true,
		"http://pps.whatsapp.net/x":                   false,
		"https://pps.whatsapp.net.example.com/x":      false,
		"https://example.com/pps.whatsapp.net":        false,
		"https://user@pps.whatsapp.net/x":             false,
		"file:///etc/passwd":                          false,
		"":                                            false,
	} {
		if got := avatarURLAllowed(link); got != want {
			t.Errorf("avatarURLAllowed(%q) = %v, want %v", link, got, want)
		}
	}
	if _, err := fetchAvatar(context.Background(), "https://example.com/a.jpg"); err == nil {
		t.Error("fetchAvatar took a link that is not WhatsApp's")
	}
}

func TestChatAvatarIsKeptAndCleared(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	const jid = "120363000000000001@g.us"
	if got := s.ChatAvatarID(ctx, jid); got != "" {
		t.Fatalf("a chat with no picture has ID %q", got)
	}
	if err := s.SetChatAvatar(ctx, jid, "1700000001", "/tmp/a.jpg"); err != nil {
		t.Fatal(err)
	}
	// A later name must not disturb the picture, nor the picture the name.
	if err := s.SetChatName(ctx, jid, "Lisbon trip", true); err != nil {
		t.Fatal(err)
	}
	var name, path string
	if err := s.db.QueryRow(`SELECT name, avatar_path FROM chat WHERE jid = ?`, jid).Scan(&name, &path); err != nil {
		t.Fatal(err)
	}
	if s.ChatAvatarID(ctx, jid) != "1700000001" || path != "/tmp/a.jpg" || name != "Lisbon trip" {
		t.Errorf("kept id %q path %q name %q", s.ChatAvatarID(ctx, jid), path, name)
	}
	if err := s.SetChatAvatar(ctx, jid, "", ""); err != nil {
		t.Fatal(err)
	}
	if s.ChatAvatarID(ctx, jid) != "" {
		t.Error("a removed picture kept its ID")
	}
}
