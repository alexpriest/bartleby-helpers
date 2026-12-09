package main

import (
	"context"
	"path/filepath"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

// 2026-12-08, Alex: his WhatsApp message to Miranda was missing from her chat. WhatsApp sent his
// message under her phone number and her reply under her privacy ID ("…@lid"); the helper stored
// each under the JID WhatsApp used, so one person became two chats and Bartleby showed one.
const (
	lidPerson = "17682447466536@lid"
	pnPerson  = "17209390696@s.whatsapp.net"
	ownJID    = "15125550100@s.whatsapp.net"
)

func text(s string) *waE2E.Message { return &waE2E.Message{Conversation: proto.String(s)} }

func chatsOf(t *testing.T, s *MessageStore) map[string]int {
	t.Helper()
	rows, err := s.db.Query(`SELECT chat_jid, COUNT(*) FROM message GROUP BY chat_jid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]int{}
	for rows.Next() {
		var jid string
		var n int
		if err := rows.Scan(&jid, &n); err != nil {
			t.Fatal(err)
		}
		got[jid] = n
	}
	return got
}

func TestAReplyUnderAPrivacyIDJoinsThePhoneNumberChat(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(pnPerson, ownJID, "MINE", 1000, true, text("testing")))
	if err := s.PutLID(ctx, lidPerson, pnPerson); err != nil {
		t.Fatal(err)
	}
	m, _, _ := h.record(ctx, liveEvent(lidPerson, lidPerson, "HERS", 2000, false, text("I got it!")))
	if m.ChatJID != pnPerson {
		t.Errorf("announced under %q, want %q", m.ChatJID, pnPerson)
	}
	if got := chatsOf(t, s); len(got) != 1 || got[pnPerson] != 2 {
		t.Errorf("chats: %v", got)
	}
}

func TestASendUnderAPhoneNumberJoinsAnExistingPrivacyIDChat(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(lidPerson, lidPerson, "HERS", 1000, false, text("hi")))
	if err := s.PutLID(ctx, lidPerson, pnPerson); err != nil {
		t.Fatal(err)
	}
	h.record(ctx, liveEvent(pnPerson, ownJID, "MINE", 2000, true, text("hello")))
	if got := chatsOf(t, s); len(got) != 1 || got[lidPerson] != 2 {
		t.Errorf("chats: %v", got)
	}
}

// A store that split before this fix merges into the phone-number chat once the mapping is
// known, keeping the newest activity and the furthest read point.
func TestSplitChatsMergeWhenTheMappingArrives(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(pnPerson, ownJID, "MINE", 1000, true, text("testing")))
	h.record(ctx, liveEvent(lidPerson, lidPerson, "HERS", 2000, false, text("I got it!")))
	if _, err := s.db.Exec(`UPDATE chat SET read_through = 2000 WHERE jid = ?`, lidPerson); err != nil {
		t.Fatal(err)
	}
	if err := s.PutLID(ctx, lidPerson, pnPerson); err != nil {
		t.Fatal(err)
	}
	if got := chatsOf(t, s); len(got) != 1 || got[pnPerson] != 2 {
		t.Errorf("chats: %v", got)
	}
	var chats, last, read int64
	if err := s.db.QueryRow(`SELECT COUNT(*), MAX(last_message_at), MAX(read_through) FROM chat`).Scan(&chats, &last, &read); err != nil {
		t.Fatal(err)
	}
	if chats != 1 || last != 2000 || read != 2000 {
		t.Errorf("chat rows %d, last %d, read %d", chats, last, read)
	}
}

func TestSplitChatsMergeWhenTheStoreOpens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, m := range []Message{
		{ChatJID: pnPerson, ID: "MINE", FromMe: true, Timestamp: 1000, Kind: "text", Text: "testing"},
		{ChatJID: lidPerson, ID: "HERS", SenderJID: lidPerson, Timestamp: 2000, Kind: "text", Text: "I got it!"},
	} {
		if _, err := s.Put(ctx, m, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO lid_map (lid, pn) VALUES (?, ?)`, lidPerson, pnPerson); err != nil {
		t.Fatal(err)
	}
	_ = s.db.Close()
	s, err = OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	if got := chatsOf(t, s); len(got) != 1 || got[pnPerson] != 2 {
		t.Errorf("chats: %v", got)
	}
}

// A privacy-ID chat with no phone-number twin keeps its JID, so Bartleby's state for it stays.
func TestALonePrivacyIDChatKeepsItsJID(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(lidPerson, lidPerson, "HERS", 1000, false, text("hi")))
	if err := s.PutLID(ctx, lidPerson, pnPerson); err != nil {
		t.Fatal(err)
	}
	if got := chatsOf(t, s); len(got) != 1 || got[lidPerson] != 1 {
		t.Errorf("chats: %v", got)
	}
}
