package main

import (
	"context"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// secretOpener is the part of whatsmeow's client that opens "message secret" envelopes. WhatsApp
// encrypts some updates a second time with a key derived from the original message's secret:
// edits (MESSAGE_EDIT, and event and poll edits), reactions in some groups and communities, and
// comments. whatsmeow keeps every incoming message's secret, so the helper can open an update to a
// message it saw. Tests supply a fake.
type secretOpener interface {
	DecryptSecretEncryptedMessage(ctx context.Context, evt *events.Message) (*waE2E.Message, error)
	DecryptReaction(ctx context.Context, evt *events.Message) (*waE2E.ReactionMessage, error)
	DecryptComment(ctx context.Context, evt *events.Message) (*waE2E.Message, error)
}

func (h *Helper) secretOpener() secretOpener {
	if h.secrets != nil {
		return h.secrets
	}
	if h.client != nil {
		return h.client
	}
	return nil
}

// openSecret returns the message `record` should store in place of a secret-encrypted envelope,
// or false when there is nothing to store. Until 2026-12-02 the helper stored the envelope itself,
// and Bartleby drew an "Encrypted update" bubble under the message that had been edited.
//
//   - A secret-encrypted edit becomes the protocol edit it stands for, so the original row takes
//     the new text and nothing new appears. The target comes from the envelope, which is what the
//     key was derived from; a sender other than the original's can't produce one that opens.
//   - An encrypted reaction becomes a plain reaction on its target.
//   - An encrypted comment becomes the comment.
//   - Anything that can't be opened (the original arrived before this device linked, so its
//     secret was never seen), and any secret type that isn't an edit, is dropped: ciphertext is
//     never a message.
func (h *Helper) openSecret(ctx context.Context, evt *events.Message) (*waE2E.Message, bool) {
	msg := evt.Message
	switch {
	case msg.GetSecretEncryptedMessage() != nil:
		envelope := msg.GetSecretEncryptedMessage()
		switch envelope.GetSecretEncType() {
		case waE2E.SecretEncryptedMessage_MESSAGE_EDIT, waE2E.SecretEncryptedMessage_EVENT_EDIT,
			waE2E.SecretEncryptedMessage_POLL_EDIT:
		default:
			// Poll options and scheduled messages: neither has a row to change here.
			return nil, false
		}
		target := envelope.GetTargetMessageKey().GetID()
		opener := h.secretOpener()
		if target == "" || opener == nil {
			return nil, false
		}
		plain, err := opener.DecryptSecretEncryptedMessage(ctx, evt)
		if err != nil {
			h.out.Error("", "open encrypted edit "+evt.Info.ID+": "+err.Error())
			return nil, false
		}
		opened := (&events.Message{Info: evt.Info, RawMessage: plain}).UnwrapRaw()
		edited := opened.Message
		if p := edited.GetProtocolMessage(); p.GetType() == waE2E.ProtocolMessage_MESSAGE_EDIT && p.GetEditedMessage() != nil {
			edited = p.GetEditedMessage()
		}
		if edited == nil {
			return nil, false
		}
		return &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{
			Type:          waE2E.ProtocolMessage_MESSAGE_EDIT.Enum(),
			Key:           &waCommon.MessageKey{ID: proto.String(target)},
			EditedMessage: edited,
		}}, true
	case msg.GetEncReactionMessage() != nil:
		opener := h.secretOpener()
		if opener == nil {
			return nil, false
		}
		reaction, err := opener.DecryptReaction(ctx, evt)
		if err != nil {
			h.out.Error("", "open encrypted reaction "+evt.Info.ID+": "+err.Error())
			return nil, false
		}
		reaction.Key = msg.GetEncReactionMessage().GetTargetMessageKey()
		return &waE2E.Message{ReactionMessage: reaction, MessageContextInfo: msg.GetMessageContextInfo()}, true
	case msg.GetEncCommentMessage() != nil:
		opener := h.secretOpener()
		if opener == nil {
			return nil, false
		}
		comment, err := opener.DecryptComment(ctx, evt)
		if err != nil {
			h.out.Error("", "open encrypted comment "+evt.Info.ID+": "+err.Error())
			return nil, false
		}
		return comment, true
	}
	return msg, true
}
