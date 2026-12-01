package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const dm = "15125550100@s.whatsapp.net"

func liveEvent(chat, sender, id string, at int64, fromMe bool, msg *waE2E.Message) *events.Message {
	chatJID, _ := types.ParseJID(chat)
	senderJID, _ := types.ParseJID(sender)
	return &events.Message{
		Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chatJID, Sender: senderJID, IsFromMe: fromMe},
			ID:            id, Timestamp: time.UnixMilli(at),
		},
		Message: msg,
	}
}

func testHelper(t *testing.T) (*Helper, *MessageStore) {
	s := openTestStore(t)
	null, _ := os.Open(os.DevNull)
	t.Cleanup(func() { _ = null.Close() })
	return &Helper{messages: s, out: NewEmitter(null)}, s
}

// Break caught: an edit from the phone was stored, but `record` reported "not new" and the live
// stream never announced it, so Bartleby kept the old text until something else refreshed.
func TestALiveEditReplacesTheTextStampsItAndIsAnnounced(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(dm, dm, "M1", 1000, false, &waE2E.Message{Conversation: proto.String("helo")}))
	edit := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
		Key:           &waCommon.MessageKey{ID: proto.String("M1")},
		EditedMessage: &waE2E.Message{Conversation: proto.String("hello")},
		TimestampMS:   proto.Int64(5000),
	}}
	m, changed, isNew := h.record(ctx, liveEvent(dm, dm, "EDIT1", 5000, false, edit))
	if !changed || isNew || m.ID != "M1" {
		t.Fatalf("edit: changed=%v new=%v id=%q", changed, isNew, m.ID)
	}
	got, _, _ := s.Get(ctx, dm, "M1")
	if got.Text != "hello" || got.EditedAt != 5000 || got.Timestamp != 1000 {
		t.Fatalf("after edit: %+v", got)
	}
	// A history sync replaying the original must not undo the edit.
	mustPut(t, s, Message{ChatJID: dm, ID: "M1", Timestamp: 1000, Kind: "text", Text: "helo"})
	if got, _, _ := s.Get(ctx, dm, "M1"); got.Text != "hello" {
		t.Fatalf("replay undid the edit: %q", got.Text)
	}
}

// Break caught: "Delete for everyone" was a protocol message the helper dropped as bookkeeping,
// so the deleted text stayed on this Mac for good.
func TestARevokeEmptiesTheRowAndKeepsIt(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	h.record(ctx, liveEvent(dm, dm, "M1", 1000, false, &waE2E.Message{Conversation: proto.String("oops")}))
	revoke := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(),
		Key:  &waCommon.MessageKey{ID: proto.String("M1")},
	}}
	if m, changed, _ := h.record(ctx, liveEvent(dm, dm, "REV1", 3000, false, revoke)); !changed || m.ID != "M1" {
		t.Fatalf("revoke: changed=%v id=%q", changed, m.ID)
	}
	got, found, _ := s.Get(ctx, dm, "M1")
	if !found || !got.Deleted || got.Text != "" {
		t.Fatalf("after revoke: %+v found=%v", got, found)
	}
	mustPut(t, s, Message{ChatJID: dm, ID: "M1", Timestamp: 1000, Kind: "text", Text: "oops"})
	if got, _, _ := s.Get(ctx, dm, "M1"); !got.Deleted || got.Text != "" {
		t.Fatalf("replay brought it back: %+v", got)
	}
	// A revoke for a message this Mac never stored changes nothing and announces nothing.
	other := &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
		Type: waE2E.ProtocolMessage_REVOKE.Enum(), Key: &waCommon.MessageKey{ID: proto.String("NOPE")},
	}}
	if _, changed, _ := h.record(ctx, liveEvent(dm, dm, "REV2", 3000, false, other)); changed {
		t.Fatal("a revoke of an unknown message was announced")
	}
}

func TestAReplyKeepsTheQuotedID(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	reply := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text:        proto.String("yes"),
		ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("Q1")},
	}}
	h.record(ctx, liveEvent(dm, dm, "M2", 2000, false, reply))
	if got, _, _ := s.Get(ctx, dm, "M2"); got.ReplyTo != "Q1" || got.Text != "yes" {
		t.Fatalf("reply: %+v", got)
	}
	photo := &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		Caption: proto.String("this"), ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("Q2")},
	}}
	if QuotedID(photo) != "Q2" {
		t.Fatal("a photo's quote was lost")
	}
}

func TestSchemaFiveStoreGainsEditsAndReplies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	mustPut(t, s, Message{ChatJID: dm, ID: "OLD", Timestamp: 1, Kind: "text", Text: "kept"})
	for _, col := range []string{"edited_at", "deleted", "reply_to"} {
		if _, err := s.db.Exec(`ALTER TABLE message DROP COLUMN ` + col); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s, err = OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, found, err := s.Get(context.Background(), dm, "OLD")
	if err != nil || !found || got.Text != "kept" || got.Deleted || got.EditedAt != 0 || got.ReplyTo != "" {
		t.Fatalf("migrated row: %+v found=%v err=%v", got, found, err)
	}
}

func TestEditAndUnsendFollowWhatsAppsRules(t *testing.T) {
	now := time.UnixMilli(10_000_000)
	own := Message{FromMe: true, Kind: "text", Timestamp: now.Add(-time.Minute).UnixMilli()}
	if err := editable(own, now); err != nil {
		t.Fatalf("a fresh own text: %v", err)
	}
	theirs := own
	theirs.FromMe = false
	if editable(theirs, now) == nil || revocable(theirs, now) == nil {
		t.Fatal("someone else's message was editable or unsendable")
	}
	stale := own
	stale.Timestamp = now.Add(-time.Hour).UnixMilli()
	if editable(stale, now) == nil {
		t.Fatal("an hour-old message was editable")
	}
	if revocable(stale, now) != nil {
		t.Fatal("an hour-old message couldn't be unsent")
	}
	photo := own
	photo.Kind = "image"
	if editable(photo, now) == nil {
		t.Fatal("a photo was editable")
	}
	old := own
	old.Timestamp = now.Add(-49 * time.Hour).UnixMilli()
	if revocable(old, now) == nil {
		t.Fatal("a three-day-old message could be unsent")
	}
	gone := own
	gone.Deleted = true
	if revocable(gone, now) == nil || editable(gone, now) == nil {
		t.Fatal("a deleted message could be acted on")
	}
}

func TestFilesGoAsWhatWhatsAppDrawsInline(t *testing.T) {
	cases := map[string]string{
		"photo.jpg": "image", "screen.png": "image", "clip.mp4": "video", "clip.mov": "video",
		"song.mp3": "audio", "notes.pdf": "document", "photo.heic": "document", "archive.zip": "document",
	}
	for name, want := range cases {
		kind, _ := fileKind(fileMime(name, []byte("x")))
		if kind != want {
			t.Errorf("%s: %s, want %s", name, kind, want)
		}
	}
}
