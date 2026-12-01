package main

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

// The person's own acts in a chat: a reply, a reaction, an edit, a deletion, a file. Each goes to
// WhatsApp exactly the way the phone sends it, and nothing else does: no receipt, no typing, no
// presence. Each answers with one `result` line carrying `chat` and `message_id`, the row Bartleby
// should refresh, and is stored before it answers, so the transcript shows it at once.

// MaxSendBytes is the largest file the helper reads into memory to send. WhatsApp's own limit is
// higher for documents; a file this large is better sent from the phone.
const MaxSendBytes = 100 * 1024 * 1024

func failed(result map[string]any, err error) map[string]any {
	result["error"] = err.Error()
	return result
}

func succeeded(result map[string]any, chat, messageID string, at int64) map[string]any {
	result["ok"] = true
	result["chat"] = chat
	result["message_id"] = messageID
	result["timestamp_ms"] = at
	return result
}

// target reads the stored message an act names. A message this Mac never stored can't be named
// to WhatsApp: its sender is part of the key.
func (h *Helper) target(ctx context.Context, chat types.JID, id string) (Message, error) {
	if id == "" {
		return Message{}, errors.New("no message given")
	}
	m, found, err := h.messages.Get(ctx, chat.String(), id)
	if err != nil {
		return Message{}, err
	}
	if !found {
		return Message{}, errors.New("that message isn't stored on this Mac")
	}
	return m, nil
}

// senderJID is the JID a message key names as the target's sender. Own messages are the person's
// own JID, which BuildMessageKey reads as from-me.
func (h *Helper) senderJID(chat types.JID, m Message) types.JID {
	if m.FromMe || m.SenderJID == "" {
		if own := h.device.ID; own != nil {
			return own.ToNonAD()
		}
		return types.EmptyJID
	}
	if jid, err := types.ParseJID(m.SenderJID); err == nil {
		return jid
	}
	return chat
}

// quote is the context a reply carries: the quoted message's ID, its sender, and its text, which
// WhatsApp's apps draw above the reply.
func (h *Helper) quote(ctx context.Context, chat types.JID, replyTo string) (*waE2E.ContextInfo, error) {
	if replyTo == "" {
		return nil, nil
	}
	quoted, err := h.target(ctx, chat, replyTo)
	if err != nil {
		return nil, err
	}
	text := quoted.Text
	if text == "" {
		text = " "
	}
	return &waE2E.ContextInfo{
		StanzaID:      proto.String(quoted.ID),
		Participant:   proto.String(h.senderJID(chat, quoted).String()),
		QuotedMessage: &waE2E.Message{Conversation: proto.String(text)},
	}, nil
}

func (h *Helper) send(ctx context.Context, id, chat, text, replyTo string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	if strings.TrimSpace(text) == "" {
		return failed(result, errors.New("empty message"))
	}
	quoted, err := h.quote(ctx, to, replyTo)
	if err != nil {
		return failed(result, err)
	}
	msg := &waE2E.Message{Conversation: proto.String(text)}
	if quoted != nil {
		msg = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String(text), ContextInfo: quoted,
		}}
	}
	resp, err := h.client.SendMessage(ctx, to, msg)
	if err != nil {
		return failed(result, err)
	}
	m := Message{
		ChatJID: to.String(), ID: resp.ID, SenderJID: h.ownJID(), FromMe: true,
		Timestamp: millis(resp.Timestamp), Kind: "text", Text: text, ReplyTo: replyTo,
	}
	if _, err := h.messages.Put(ctx, m, to.Server == types.GroupServer); err != nil {
		h.out.Error(id, "sent, but not stored: "+err.Error())
	}
	return succeeded(result, m.ChatJID, resp.ID, m.Timestamp)
}

// react sets the person's reaction on a message, replacing any they had. An empty emoji takes
// it back, which is how WhatsApp's own apps remove one. The reaction is stored as its own row
// naming the target, as one that arrived from the phone is; the result names the target.
func (h *Helper) react(ctx context.Context, id, chat, targetID, emoji string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	target, err := h.target(ctx, to, targetID)
	if err != nil {
		return failed(result, err)
	}
	if target.Kind == "reaction" {
		return failed(result, errors.New("a reaction can't be reacted to"))
	}
	resp, err := h.client.SendMessage(ctx, to, h.client.BuildReaction(to, h.senderJID(to, target), target.ID, emoji))
	if err != nil {
		return failed(result, err)
	}
	row := Message{
		ChatJID: to.String(), ID: resp.ID, SenderJID: h.ownJID(), FromMe: true,
		Timestamp: millis(resp.Timestamp), Kind: "reaction", Text: emoji, TargetID: target.ID,
	}
	if _, err := h.messages.Put(ctx, row, to.Server == types.GroupServer); err != nil {
		h.out.Error(id, "reacted, but not stored: "+err.Error())
	}
	return succeeded(result, to.String(), target.ID, row.Timestamp)
}

// edit replaces the text of one of the person's own text messages, inside WhatsApp's edit window.
func (h *Helper) edit(ctx context.Context, id, chat, targetID, text string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	if strings.TrimSpace(text) == "" {
		return failed(result, errors.New("empty message"))
	}
	target, err := h.target(ctx, to, targetID)
	if err != nil {
		return failed(result, err)
	}
	if err := editable(target, time.Now()); err != nil {
		return failed(result, err)
	}
	content := &waE2E.Message{Conversation: proto.String(text)}
	if target.ReplyTo != "" {
		if quoted, err := h.quote(ctx, to, target.ReplyTo); err == nil && quoted != nil {
			content = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String(text), ContextInfo: quoted,
			}}
		}
	}
	resp, err := h.client.SendMessage(ctx, to, h.client.BuildEdit(to, target.ID, content))
	if err != nil {
		return failed(result, err)
	}
	at := millis(resp.Timestamp)
	if _, err := h.messages.Edit(ctx, to.String(), target.ID, text, at); err != nil {
		h.out.Error(id, "edited, but not stored: "+err.Error())
	}
	return succeeded(result, to.String(), target.ID, at)
}

// editable is WhatsApp's own rule: the person's own text, not deleted, inside the edit window.
func editable(m Message, now time.Time) error {
	if !m.FromMe {
		return errors.New("you can only edit your own messages")
	}
	if m.Deleted {
		return errors.New("that message was deleted")
	}
	if m.Kind != "text" {
		return errors.New("only a text message can be edited")
	}
	if now.Sub(time.UnixMilli(m.Timestamp)) > whatsmeow.EditWindow {
		return fmt.Errorf("WhatsApp only allows editing for %d minutes after sending", int(whatsmeow.EditWindow.Minutes()))
	}
	return nil
}

// RevokeWindow is how long after sending WhatsApp lets a message be deleted for everyone.
const RevokeWindow = 48 * time.Hour

// unsend deletes one of the person's own messages for everyone.
func (h *Helper) unsend(ctx context.Context, id, chat, targetID string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	target, err := h.target(ctx, to, targetID)
	if err != nil {
		return failed(result, err)
	}
	if err := revocable(target, time.Now()); err != nil {
		return failed(result, err)
	}
	resp, err := h.client.SendMessage(ctx, to, h.client.BuildRevoke(to, types.EmptyJID, target.ID))
	if err != nil {
		return failed(result, err)
	}
	at := millis(resp.Timestamp)
	if _, err := h.messages.Delete(ctx, to.String(), target.ID, at); err != nil {
		h.out.Error(id, "deleted, but not stored: "+err.Error())
	}
	return succeeded(result, to.String(), target.ID, at)
}

func revocable(m Message, now time.Time) error {
	if !m.FromMe {
		return errors.New("you can only unsend your own messages")
	}
	if m.Deleted {
		return errors.New("that message is already unsent")
	}
	if m.Kind == "reaction" {
		return errors.New("a reaction is taken back, not unsent")
	}
	if now.Sub(time.UnixMilli(m.Timestamp)) > RevokeWindow {
		return errors.New("WhatsApp only allows unsending for 2 days after sending")
	}
	return nil
}

// fileKind is what WhatsApp sends a file as: a photo or video WhatsApp draws inline, a voice-less
// audio file, or a document for everything else, named as it is on disk.
func fileKind(mimeType string) (kind string, media whatsmeow.MediaType) {
	base := strings.ToLower(strings.TrimSpace(strings.SplitN(mimeType, ";", 2)[0]))
	switch base {
	case "image/jpeg", "image/png", "image/webp":
		return "image", whatsmeow.MediaImage
	case "video/mp4", "video/3gpp", "video/quicktime":
		return "video", whatsmeow.MediaVideo
	case "audio/mpeg", "audio/mp4", "audio/aac", "audio/ogg", "audio/amr", "audio/x-m4a":
		return "audio", whatsmeow.MediaAudio
	}
	return "document", whatsmeow.MediaDocument
}

// fileMime names a file's type by its extension, then by its bytes.
func fileMime(path string, data []byte) string {
	if byExt := mime.TypeByExtension(strings.ToLower(filepath.Ext(path))); byExt != "" {
		return strings.SplitN(byExt, ";", 2)[0]
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".heic":
		return "image/heic"
	case ".m4a":
		return "audio/mp4"
	case ".mov":
		return "video/quicktime"
	}
	return strings.SplitN(http.DetectContentType(data), ";", 2)[0]
}

// sendFile uploads one file to WhatsApp's media servers, encrypted with a fresh key as every
// WhatsApp client does, then sends the message that points at it. The file is kept in the media
// folder so the transcript draws it like a photo that arrived.
func (h *Helper) sendFile(ctx context.Context, id, chat, path, caption, replyTo string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return failed(result, fmt.Errorf("can't read that file: %w", err))
	}
	if info.IsDir() {
		return failed(result, errors.New("a folder can't be sent"))
	}
	if info.Size() > MaxSendBytes {
		return failed(result, fmt.Errorf("that file is over %d MB; send it from your phone", MaxSendBytes/1024/1024))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return failed(result, fmt.Errorf("can't read that file: %w", err))
	}
	quoted, err := h.quote(ctx, to, replyTo)
	if err != nil {
		return failed(result, err)
	}
	mimeType := fileMime(path, data)
	kind, mediaType := fileKind(mimeType)
	up, err := h.client.Upload(ctx, data, mediaType)
	if err != nil {
		return failed(result, fmt.Errorf("WhatsApp didn't take the file: %w", err))
	}
	name := filepath.Base(path)
	msg := fileMessage(kind, mimeType, name, caption, up, quoted)
	resp, err := h.client.SendMessage(ctx, to, msg)
	if err != nil {
		return failed(result, err)
	}
	text := caption
	if kind == "document" {
		text = name
	}
	m := Message{
		ChatJID: to.String(), ID: resp.ID, SenderJID: h.ownJID(), FromMe: true,
		Timestamp: millis(resp.Timestamp), Kind: kind, Text: text, ReplyTo: replyTo,
	}
	if _, err := h.messages.Put(ctx, m, to.Server == types.GroupServer); err != nil {
		h.out.Error(id, "sent, but not stored: "+err.Error())
		return succeeded(result, m.ChatJID, resp.ID, m.Timestamp)
	}
	if kind == "image" || kind == "video" {
		if raw, err := proto.Marshal(mediaProto(msg)); err == nil {
			_ = h.messages.PutMedia(ctx, m.ChatJID, m.ID, raw, mimeType, false)
		}
		if stored, err := writeMedia(h.mediaDir, m.ChatJID, m.ID, mimeType, data); err == nil {
			_ = h.messages.MediaDone(ctx, m.ChatJID, m.ID, stored)
		}
	}
	return succeeded(result, m.ChatJID, resp.ID, m.Timestamp)
}

func mediaProto(msg *waE2E.Message) proto.Message {
	if img := msg.GetImageMessage(); img != nil {
		return img
	}
	return msg.GetVideoMessage()
}

func fileMessage(kind, mimeType, name, caption string, up whatsmeow.UploadResponse, ci *waE2E.ContextInfo) *waE2E.Message {
	switch kind {
	case "image":
		return &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(mimeType), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength), Caption: optional(caption), ContextInfo: ci,
		}}
	case "video":
		return &waE2E.Message{VideoMessage: &waE2E.VideoMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(mimeType), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength), Caption: optional(caption), ContextInfo: ci,
		}}
	case "audio":
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
			URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
			Mimetype: proto.String(mimeType), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
			FileLength: proto.Uint64(up.FileLength), ContextInfo: ci,
		}}
	}
	return &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{
		URL: proto.String(up.URL), DirectPath: proto.String(up.DirectPath), MediaKey: up.MediaKey,
		Mimetype: proto.String(mimeType), FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256,
		FileLength: proto.Uint64(up.FileLength), FileName: proto.String(name), Title: proto.String(name),
		Caption: optional(caption), ContextInfo: ci,
	}}
}

func optional(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return proto.String(s)
}

// markUnread sets WhatsApp's "Mark as unread" on the person's own devices, the counterpart of
// markRead. Like it, it is app state, never a receipt: nobody in the chat sees anything.
func (h *Helper) markUnread(ctx context.Context, id, chat string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(result, err)
	}
	latest, found, err := h.messages.LatestMessage(ctx, to.String())
	if err != nil {
		return failed(result, err)
	}
	if !found {
		return failed(result, errors.New("no messages stored for this chat"))
	}
	key := &waCommon.MessageKey{
		RemoteJID: proto.String(to.String()), FromMe: proto.Bool(latest.FromMe), ID: proto.String(latest.ID),
	}
	if to.Server == types.GroupServer && !latest.FromMe && latest.SenderJID != "" {
		key.Participant = proto.String(latest.SenderJID)
	}
	patch := appstate.BuildMarkChatAsRead(to, false, time.UnixMilli(latest.Timestamp), key)
	if err := h.client.SendAppState(ctx, patch); err != nil {
		return failed(result, err)
	}
	state, err := h.messages.MarkUnread(ctx, to.String())
	if err != nil {
		h.out.Error(id, "marked unread, but not stored: "+err.Error())
	}
	result["read_state"] = state
	return succeeded(result, to.String(), latest.ID, latest.Timestamp)
}
