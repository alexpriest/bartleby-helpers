package main

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// fakeOpener stands in for whatsmeow's message-secret decryption.
type fakeOpener struct {
	edit     *waE2E.Message
	reaction *waE2E.ReactionMessage
	comment  *waE2E.Message
	err      error
}

func (f fakeOpener) DecryptSecretEncryptedMessage(context.Context, *events.Message) (*waE2E.Message, error) {
	return f.edit, f.err
}
func (f fakeOpener) DecryptReaction(context.Context, *events.Message) (*waE2E.ReactionMessage, error) {
	return f.reaction, f.err
}
func (f fakeOpener) DecryptComment(context.Context, *events.Message) (*waE2E.Message, error) {
	return f.comment, f.err
}

const group = "120363000000000000@g.us"
const diana = "15125550123@s.whatsapp.net"

func secretEdit(target string, kind waE2E.SecretEncryptedMessage_SecretEncType) *waE2E.Message {
	return &waE2E.Message{SecretEncryptedMessage: &waE2E.SecretEncryptedMessage{
		TargetMessageKey: &waCommon.MessageKey{ID: proto.String(target)},
		EncPayload:       []byte{1, 2, 3}, EncIV: []byte{4, 5, 6},
		SecretEncType: kind.Enum(),
	}}
}

func countRows(t *testing.T, s *MessageStore) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM message`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Break caught 2026-12-02 in Alex's WhatsApp group: Diana edited "Big hud" and Bartleby drew an
// "Encrypted update" bubble under the message instead of changing it. The edit arrived as a
// secret-encrypted envelope and the helper stored the envelope as a message of its own.
func TestSecretEncryptedEditChangesTheOriginalAndAddsNoRow(t *testing.T) {
	for _, plain := range []*waE2E.Message{
		{Conversation: proto.String("Please do!!! Big hug to everyone!!!")},
		// The same edit as WhatsApp's own wrapper, a protocol edit inside editedMessage.
		{EditedMessage: &waE2E.FutureProofMessage{Message: &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type: waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(), Key: &waCommon.MessageKey{ID: proto.String("ORIG")},
			EditedMessage: &waE2E.Message{Conversation: proto.String("Please do!!! Big hug to everyone!!!")},
		}}}},
	} {
		h, s := testHelper(t)
		ctx := t.Context()
		h.record(ctx, liveEvent(group, diana, "ORIG", 1000, false, &waE2E.Message{Conversation: proto.String("Please do!!! Big hud to everyone!!!")}))
		h.secrets = fakeOpener{edit: plain}
		m, changed, isNew := h.record(ctx, liveEvent(group, diana, "SECRET", 5000, false, secretEdit("ORIG", waE2E.SecretEncryptedMessage_MESSAGE_EDIT)))
		if !changed || isNew || m.ID != "ORIG" || m.Text != "Please do!!! Big hug to everyone!!!" || m.EditedAt != 5000 || m.Timestamp != 1000 {
			t.Fatalf("edit: %+v changed=%v new=%v", m, changed, isNew)
		}
		if n := countRows(t, s); n != 1 {
			t.Fatalf("rows = %d, want 1", n)
		}
	}
}

// An envelope that can't be opened (the original came before this device linked) is dropped, as
// is a secret type that edits nothing here, and an envelope with no way to open it at all.
func TestUnopenableSecretsStoreNothing(t *testing.T) {
	cases := map[string]struct {
		opener secretOpener
		msg    *waE2E.Message
	}{
		"edit, secret unknown": {fakeOpener{err: errors.New("original message secret key not found")}, secretEdit("ORIG", waE2E.SecretEncryptedMessage_MESSAGE_EDIT)},
		"poll option":          {fakeOpener{edit: &waE2E.Message{Conversation: proto.String("x")}}, secretEdit("ORIG", waE2E.SecretEncryptedMessage_POLL_ADD_OPTION)},
		"no opener":            {nil, secretEdit("ORIG", waE2E.SecretEncryptedMessage_MESSAGE_EDIT)},
		"reaction, unknown":    {fakeOpener{err: errors.New("nope")}, &waE2E.Message{EncReactionMessage: &waE2E.EncReactionMessage{}}},
		"comment, unknown":     {fakeOpener{err: errors.New("nope")}, &waE2E.Message{EncCommentMessage: &waE2E.EncCommentMessage{}}},
		"event RSVP":           {nil, &waE2E.Message{EncEventResponseMessage: &waE2E.EncEventResponseMessage{}}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			h, s := testHelper(t)
			h.secrets = c.opener
			if _, changed, _ := h.record(t.Context(), liveEvent(group, diana, "SECRET", 5000, false, c.msg)); changed {
				t.Fatal("an unopenable secret was announced")
			}
			if n := countRows(t, s); n != 0 {
				t.Fatalf("rows = %d, want 0", n)
			}
		})
	}
}

func TestEncryptedReactionLandsOnItsTarget(t *testing.T) {
	h, s := testHelper(t)
	ctx := t.Context()
	h.record(ctx, liveEvent(group, diana, "ORIG", 1000, false, &waE2E.Message{Conversation: proto.String("hi")}))
	h.secrets = fakeOpener{reaction: &waE2E.ReactionMessage{Text: proto.String("❤️")}}
	enc := &waE2E.Message{EncReactionMessage: &waE2E.EncReactionMessage{TargetMessageKey: &waCommon.MessageKey{ID: proto.String("ORIG")}}}
	m, changed, _ := h.record(ctx, liveEvent(group, dm, "R1", 2000, false, enc))
	if !changed || m.Kind != "reaction" || m.Text != "❤️" || m.TargetID != "ORIG" {
		t.Fatalf("reaction: %+v changed=%v", m, changed)
	}
	if n := countRows(t, s); n != 2 {
		t.Fatalf("rows = %d", n)
	}
}

func TestEncryptedCommentIsTheComment(t *testing.T) {
	h, _ := testHelper(t)
	h.secrets = fakeOpener{comment: &waE2E.Message{Conversation: proto.String("Congrats!")}}
	m, changed, _ := h.record(t.Context(), liveEvent(group, diana, "C1", 2000, false, &waE2E.Message{EncCommentMessage: &waE2E.EncCommentMessage{}}))
	if !changed || m.Kind != "text" || m.Text != "Congrats!" {
		t.Fatalf("comment: %+v changed=%v", m, changed)
	}
}
