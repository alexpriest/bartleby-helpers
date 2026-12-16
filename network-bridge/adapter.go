package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// MaxMediaBytes caps every file the helper keeps: an incoming attachment, an avatar, or a file
// Bartleby asks it to send (docs/network-bridge-spec.md: 50 MB per file).
const MaxMediaBytes = 50 * 1024 * 1024

var errTooLarge = errors.New("file is larger than 50 MB")

// Adapter is bridgev2's Matrix side, with no Matrix behind it.
//
// bridgev2 was written to sit between a chat network and a Matrix homeserver. Here the
// homeserver is replaced by messages.sqlite: every event bridgev2 would send to a room becomes a
// row, every profile it would set becomes a contact, and every upload becomes a file in media/.
// Nothing in this file opens a socket. It implements bridgev2.MatrixConnector, and each intent
// below implements bridgev2.MatrixAPI.
type Adapter struct {
	isContact func(context.Context, string) (bool, error)
	br        *bridgev2.Bridge
	store     *MessageStore
	out       *Emitter
	dir       string // the network directory; media paths are relative to it

	bot  *localIntent
	user *localIntent

	waitMu  sync.Mutex
	waiters map[id.EventID]chan statusResult

	// onBridgeState receives every bridge state bridgev2 reports.
	onBridgeState func(*status.BridgeState)
}

type statusResult struct {
	ok      bool
	err     string
	eventID id.EventID
}

func NewAdapter(dir string, store *MessageStore, out *Emitter) *Adapter {
	a := &Adapter{store: store, out: out, dir: dir, waiters: map[id.EventID]chan statusResult{}}
	a.bot = &localIntent{a: a, mxid: botMXID, kind: intentBot}
	if store.network == "telegram" {
		store.refreshRequest = a.refreshTelegramRequest
	}
	a.user = &localIntent{a: a, mxid: localUserMXID, kind: intentUser}
	return a
}

var (
	_ bridgev2.MatrixConnector = (*Adapter)(nil)
	_ bridgev2.MatrixAPI       = (*localIntent)(nil)
)

func (a *Adapter) Init(br *bridgev2.Bridge)        { a.br = br }
func (a *Adapter) Start(ctx context.Context) error { return nil }
func (a *Adapter) PreStop()                        {}
func (a *Adapter) Stop()                           {}
func (a *Adapter) BotIntent() bridgev2.MatrixAPI   { return a.bot }
func (a *Adapter) ServerName() string              { return serverName }

func (a *Adapter) GetCapabilities() *bridgev2.MatrixCapabilities {
	return &bridgev2.MatrixCapabilities{
		AutoJoinInvites:  true,
		BatchSending:     true,
		ExtraProfileMeta: true,
	}
}

func (a *Adapter) ParseGhostMXID(userID id.UserID) (networkid.UserID, bool) {
	return parseGhostMXID(userID)
}
func (a *Adapter) FormatGhostMXID(userID networkid.UserID) id.UserID { return ghostMXID(userID) }

func (a *Adapter) GhostIntent(userID networkid.UserID) bridgev2.MatrixAPI {
	return &localIntent{a: a, mxid: ghostMXID(userID), kind: intentGhost, ghost: userID}
}

// NewUserIntent is the double puppet: the person's own account. It is what makes a message the
// person sent from their phone arrive as from_me, and what carries their own read marks.
func (a *Adapter) NewUserIntent(ctx context.Context, userID id.UserID, accessToken string) (bridgev2.MatrixAPI, string, error) {
	if userID != localUserMXID {
		return nil, "", fmt.Errorf("no such local user %s", userID)
	}
	return a.user, "local", nil
}

func (a *Adapter) SendBridgeStatus(ctx context.Context, state *status.BridgeState) error {
	if a.onBridgeState != nil {
		a.onBridgeState(state)
	}
	return nil
}

// SendMessageStatus is how bridgev2 reports the outcome of something Bartleby asked it to do.
func (a *Adapter) SendMessageStatus(ctx context.Context, ms *bridgev2.MessageStatus, info *bridgev2.MessageStatusEventInfo) {
	if info == nil || ms == nil || ms.Status == event.MessageStatusPending {
		return
	}
	a.waitMu.Lock()
	ch := a.waiters[info.SourceEventID]
	delete(a.waiters, info.SourceEventID)
	a.waitMu.Unlock()
	if ch == nil {
		return
	}
	res := statusResult{ok: ms.Status == event.MessageStatusSuccess, eventID: info.SourceEventID}
	if info.NewEventID != "" {
		res.eventID = info.NewEventID
	}
	if !res.ok {
		res.err = ms.Message
		if res.err == "" && ms.InternalError != nil {
			res.err = ms.InternalError.Error()
		}
		if res.err == "" {
			res.err = string(ms.ErrorReason)
		}
	}
	ch <- res
}

func (a *Adapter) expect(evtID id.EventID) chan statusResult {
	ch := make(chan statusResult, 1)
	a.waitMu.Lock()
	a.waiters[evtID] = ch
	a.waitMu.Unlock()
	return ch
}

func (a *Adapter) forget(evtID id.EventID) {
	a.waitMu.Lock()
	delete(a.waiters, evtID)
	a.waitMu.Unlock()
}

func (a *Adapter) GenerateContentURI(ctx context.Context, mediaID networkid.MediaID) (id.ContentURIString, error) {
	return "", errors.New("direct media is not used")
}

func (a *Adapter) ParseContentURI(ctx context.Context, contentURI id.ContentURIString) (networkid.MediaID, error) {
	return nil, errors.New("direct media is not used")
}

func (a *Adapter) GetPowerLevels(ctx context.Context, roomID id.RoomID) (*event.PowerLevelsEventContent, error) {
	return &event.PowerLevelsEventContent{}, nil
}

func (a *Adapter) GetMembers(ctx context.Context, roomID id.RoomID) (map[id.UserID]*event.MemberEventContent, error) {
	return map[id.UserID]*event.MemberEventContent{}, nil
}

func (a *Adapter) GetMemberInfo(ctx context.Context, roomID id.RoomID, userID id.UserID) (*event.MemberEventContent, error) {
	return nil, nil
}

func (a *Adapter) GenerateDeterministicRoomID(key networkid.PortalKey) id.RoomID {
	return roomIDFor(key)
}

func (a *Adapter) GenerateDeterministicEventID(roomID id.RoomID, key networkid.PortalKey, msg networkid.MessageID, part networkid.PartID) id.EventID {
	return hashEventID("m", key.String(), string(msg), string(part))
}

func (a *Adapter) GenerateReactionEventID(roomID id.RoomID, target *database.Message, sender networkid.UserID, emoji networkid.EmojiID) id.EventID {
	if target == nil {
		return randomEventID()
	}
	return hashEventID("r", target.Room.String(), string(target.ID), string(target.PartID), string(sender), string(emoji))
}

// BatchSend is backfill: a chat's history arriving in one batch, oldest first.
func (a *Adapter) BatchSend(ctx context.Context, roomID id.RoomID, req *mautrix.ReqBeeperBatchSend, extras []*bridgev2.MatrixSendExtra) (*mautrix.RespBeeperBatchSend, error) {
	key, ok := portalKeyFromRoom(roomID)
	if !ok {
		return nil, fmt.Errorf("not a portal room: %s", roomID)
	}
	chat := chatJID(key)
	resp := &mautrix.RespBeeperBatchSend{EventIDs: make([]id.EventID, len(req.Events))}
	stored := 0
	var newest int64
	for i, evt := range req.Events {
		resp.EventIDs[i] = evt.ID
		var extra *bridgev2.MatrixSendExtra
		if i < len(extras) {
			extra = extras[i]
		}
		if extra == nil {
			continue
		}
		fromMe := evt.Sender == localUserMXID
		var (
			isNew bool
			err   error
		)
		switch {
		case extra.MessageMeta != nil:
			if hiddenMatrixEvent(evt.Type.Type) {
				continue
			}
			m := a.messageRow(ctx, key, evt.Type, &evt.Content, extra.MessageMeta, extra.PartIndex == 0, fromMe)
			isNew, err = a.store.Put(ctx, m)
			if err == nil {
				a.keepGallery(m.ChatJID, m.ID, m.gallery)
			}
			if m.Timestamp > newest {
				newest = m.Timestamp
			}
		case extra.ReactionMeta != nil:
			m := a.reactionRow(ctx, key, &evt.Content, extra.ReactionMeta, fromMe)
			isNew, err = a.store.Put(ctx, m)
		}
		if err != nil {
			a.out.Error("", "store backfill: "+err.Error())
		} else if isNew {
			stored++
		}
	}
	if req.MarkReadBy == localUserMXID && newest > 0 {
		if state, err := a.store.MarkRead(ctx, chat, newest); err == nil {
			a.out.Emit(map[string]any{"event": "read_state", "read_state": state})
		}
	}
	a.out.Emit(map[string]any{"event": "backfill", "chat": chat, "count": stored})
	return resp, nil
}

// rowForPart finds the row a stored message part lives in: the message's own ID for its first
// part, "<id>.<part>" for any later one.
func (a *Adapter) rowForPart(ctx context.Context, key networkid.PortalKey, msg networkid.MessageID, part networkid.PartID) string {
	if a.br != nil {
		if first, err := a.br.DB.Message.GetFirstPartByID(ctx, key.Receiver, msg); err == nil && first != nil && first.PartID != part {
			return rowID(msg, part, 1, false)
		}
	}
	return string(msg)
}

func (a *Adapter) rowForOptionalPart(ctx context.Context, key networkid.PortalKey, ref *networkid.MessageOptionalPartID) string {
	if ref == nil || ref.MessageID == "" {
		return ""
	}
	if ref.PartID == nil {
		return string(ref.MessageID)
	}
	return a.rowForPart(ctx, key, ref.MessageID, *ref.PartID)
}

// messageRow turns one part of a converted message into its row.
func (a *Adapter) messageRow(ctx context.Context, key networkid.PortalKey, evtType event.Type, content *event.Content, meta *database.Message, first, fromMe bool) Message {
	m := Message{
		ChatJID:   chatJID(key),
		ID:        rowID(meta.ID, meta.PartID, 1, first),
		SenderJID: string(meta.SenderID),
		FromMe:    fromMe || meta.IsDoublePuppeted || meta.SenderMXID == localUserMXID,
		Timestamp: meta.Timestamp.UnixMilli(),
	}
	if m.Timestamp <= 0 {
		m.Timestamp = time.Now().UnixMilli()
	}
	if c, ok := a.store.GetContact(ctx, m.SenderJID); ok {
		m.PushName = c.PushName
	}
	if reply := a.rowForOptionalPart(ctx, key, &meta.ReplyTo); reply != "" {
		m.ReplyTo, m.TargetID = reply, reply
	}
	if summarizeMatrixEvent(&m, evtType.Type, content) {
		return m
	}
	if content == nil {
		m.Kind = "unsupported:" + evtType.Type
		return m
	}
	switch parsed := content.Parsed.(type) {
	case *event.MessageEventContent:
		a.summarizeInto(&m, evtType, parsed)
		m.gallery = galleryFrom(content)
	case *event.PollStartEventContent:
		m.Kind, m.Text = "poll", parsed.PollStart.Question.GetText()
	default:
		m.Kind = "unsupported:" + evtType.Type
	}
	return m
}

// words is what a person wrote in the message: a document's caption, anything else's text.
func (m *Message) words() string {
	if m.Kind == "document" {
		return m.Caption
	}
	return m.Text
}

// formattedBody is the connector's HTML for a text, notice or caption whose plain body is what
// m's words are, so the two always describe the same words. Anything else stores none.
func formattedBody(m *Message, c *event.MessageEventContent, caption string) string {
	if c.Format != event.FormatHTML || c.FormattedBody == "" || c.MsgType == event.MsgEmote {
		return ""
	}
	if words := m.words(); words == "" || (words != c.Body && words != caption) {
		return ""
	}
	return c.FormattedBody
}

func (a *Adapter) summarizeInto(m *Message, evtType event.Type, c *event.MessageEventContent) {
	if c.BeeperViewLimited != nil {
		m.Kind, m.Text = "view_once", ""
		return
	}
	caption := ""
	if c.FileName != "" && c.Body != c.FileName {
		caption = c.Body
	}
	media := false
	switch {
	case evtType == event.EventSticker || c.MsgType == event.MessageType(event.CapMsgSticker):
		m.Kind, media = "sticker", true
	case c.MsgType == event.MsgEmote:
		name := m.PushName
		if name == "" {
			name = m.SenderJID
		}
		if name == "" {
			name = "Someone"
		}
		m.Kind, m.Text = "text", "* "+name+" "+c.Body
	case c.MsgType == "m.server_notice":
		m.Kind, m.Text = "notice", c.Body
	case c.MsgType == event.MsgUnstableGallery:
		m.Kind, m.Text = "album", c.Body
	case c.MsgType == event.MsgVerificationRequest:
		m.Kind, m.Text = "notice", "Verification request"
	case c.MsgType == event.MsgText || c.MsgType == event.MsgNotice || c.MsgType == "":
		m.Kind, m.Text = "text", c.Body
	case c.MsgType == event.MsgImage:
		m.Kind, m.Text, media = "image", caption, true
	case c.MsgType == event.MsgVideo:
		m.Kind, m.Text, media = "video", caption, true
	case c.MsgType == event.MsgAudio:
		m.Kind, m.Text, media = "audio", caption, true
	case c.MsgType == event.MsgFile:
		m.Kind, media = "document", true
		m.Text = c.FileName
		if m.Text == "" {
			m.Text = c.Body
		}
		m.Caption = caption
	case c.MsgType == event.MsgLocation:
		m.Kind, m.Text = "location", c.Body
		if m.Text == "" {
			m.Text = c.GeoURI
		}
	default:
		m.Kind, m.Text = "unsupported:"+strings.TrimPrefix(string(c.MsgType), "m."), c.Body
	}
	m.HTML = formattedBody(m, c, caption)
	if !media {
		return
	}
	if c.Info != nil {
		m.MediaMime = c.Info.MimeType
	}
	uri := c.URL
	if uri == "" && c.File != nil {
		uri = c.File.URL
	}
	if path, ok := a.mediaPath(uri); ok {
		m.MediaPath, m.MediaState = path, "done"
	} else {
		m.MediaState = "failed"
	}
}

func (a *Adapter) reactionRow(ctx context.Context, key networkid.PortalKey, content *event.Content, meta *database.Reaction, fromMe bool) Message {
	target := a.rowForPart(ctx, key, meta.MessageID, meta.MessagePartID)
	emoji := meta.Emoji
	if rc, ok := content.Parsed.(*event.ReactionEventContent); ok && rc.RelatesTo.Key != "" {
		emoji = rc.RelatesTo.Key
	}
	m := Message{
		ChatJID:   chatJID(key),
		ID:        reactionRowID(target, string(meta.SenderID)),
		SenderJID: string(meta.SenderID),
		FromMe:    fromMe || meta.SenderMXID == localUserMXID,
		Timestamp: meta.Timestamp.UnixMilli(),
		Kind:      "reaction",
		Text:      emoji,
		TargetID:  target,
	}
	if m.Timestamp <= 0 {
		m.Timestamp = time.Now().UnixMilli()
	}
	if c, ok := a.store.GetContact(ctx, m.SenderJID); ok {
		m.PushName = c.PushName
	}
	return m
}

// handleSend is every room event bridgev2 would have sent to the homeserver.
func (a *Adapter) handleSend(ctx context.Context, in *localIntent, roomID id.RoomID, evtType event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (id.EventID, error) {
	key, ok := portalKeyFromRoom(roomID)
	if !ok {
		return "", fmt.Errorf("%w: not a portal room", mautrix.MForbidden)
	}
	chat := chatJID(key)
	if extra == nil {
		extra = &bridgev2.MatrixSendExtra{}
	}
	fromMe := in.kind == intentUser
	switch evtType {
	case event.EventRedaction:
		a.handleRedaction(ctx, key, content, extra)
		return randomEventID(), nil
	case event.EventReaction:
		if extra.ReactionMeta == nil {
			return randomEventID(), nil
		}
		m := a.reactionRow(ctx, key, content, extra.ReactionMeta, fromMe)
		if _, err := a.store.Put(ctx, m); err != nil {
			return "", err
		}
		a.out.Emit(map[string]any{"event": "reaction", "chat": chat, "id": m.ID, "target": m.TargetID})
		return randomEventID(), nil
	}
	if extra.MessageMeta == nil {
		// A notice from the bridge bot or anything else with no message behind it: nothing a
		// person sent, so no row.
		return randomEventID(), nil
	}
	if mc, ok := content.Parsed.(*event.MessageEventContent); ok && mc.RelatesTo.GetReplaceID() != "" {
		row := a.rowForPart(ctx, key, extra.MessageMeta.ID, extra.MessageMeta.PartID)
		newContent := mc.NewContent
		if newContent == nil {
			newContent = mc
		}
		probe := Message{SenderJID: string(extra.MessageMeta.SenderID)}
		if contact, ok := a.store.GetContact(ctx, probe.SenderJID); ok {
			probe.PushName = contact.PushName
		}
		a.summarizeInto(&probe, evtType, newContent)
		at := extra.Timestamp.UnixMilli()
		if at <= 0 {
			at = time.Now().UnixMilli()
		}
		if found, err := a.store.Edit(ctx, chat, row, probe.words(), probe.HTML, at); err != nil {
			return "", err
		} else if found {
			a.out.Emit(map[string]any{"event": "edit", "chat": chat, "id": row})
		}
		return randomEventID(), nil
	}
	if hiddenMatrixEvent(evtType.Type) {
		return randomEventID(), nil
	}
	m := a.messageRow(ctx, key, evtType, content, extra.MessageMeta, extra.PartIndex == 0, fromMe)
	isNew, err := a.store.Put(ctx, m)
	if err != nil {
		return "", err
	}
	if isNew {
		if a.refreshLabel(ctx, key) {
			a.emitChat(ctx, chat)
		}
		a.out.Emit(map[string]any{"event": "message", "message": m})
	}
	a.keepGallery(m.ChatJID, m.ID, m.gallery)
	return a.GenerateDeterministicEventID(roomID, key, extra.MessageMeta.ID, extra.MessageMeta.PartID), nil
}

func (a *Adapter) handleRedaction(ctx context.Context, key networkid.PortalKey, content *event.Content, extra *bridgev2.MatrixSendExtra) {
	chat := chatJID(key)
	msgMeta, reactMeta := extra.MessageMeta, extra.ReactionMeta
	if msgMeta == nil && reactMeta == nil && a.br != nil {
		if rc, ok := content.Parsed.(*event.RedactionEventContent); ok && rc.Redacts != "" {
			if part, err := a.br.DB.Message.GetPartByMXID(ctx, rc.Redacts); err == nil && part != nil {
				msgMeta = part
			} else if r, err := a.br.DB.Reaction.GetByMXID(ctx, rc.Redacts); err == nil && r != nil {
				reactMeta = r
			}
		}
	}
	switch {
	case msgMeta != nil:
		row := a.rowForPart(ctx, key, msgMeta.ID, msgMeta.PartID)
		if found, err := a.store.Delete(ctx, chat, row); err != nil {
			a.out.Error("", "store delete: "+err.Error())
		} else if found {
			a.out.Emit(map[string]any{"event": "delete", "chat": chat, "id": row})
		}
	case reactMeta != nil:
		target := a.rowForPart(ctx, key, reactMeta.MessageID, reactMeta.MessagePartID)
		row := reactionRowID(target, string(reactMeta.SenderID))
		if found, err := a.store.RemoveRow(ctx, chat, row); err != nil {
			a.out.Error("", "store reaction removal: "+err.Error())
		} else if found {
			a.out.Emit(map[string]any{"event": "reaction", "chat": chat, "id": row, "target": target, "removed": true})
		}
	}
}

// createRoom is a new portal: a chat row.
func (a *Adapter) createRoom(ctx context.Context, req *mautrix.ReqCreateRoom) (id.RoomID, error) {
	if req.BeeperLocalRoomID == "" {
		return "", fmt.Errorf("%w: only portal rooms exist here", mautrix.MForbidden)
	}
	key, ok := portalKeyFromRoom(req.BeeperLocalRoomID)
	if !ok {
		return "", fmt.Errorf("%w: not a portal room", mautrix.MForbidden)
	}
	if t, _ := req.CreationContent["type"].(event.RoomType); t == event.RoomTypeSpace {
		// A space (a Telegram folder, a community) groups chats; it is not a chat.
		return req.BeeperLocalRoomID, nil
	}
	info := ChatInfo{JID: chatJID(key), IsGroup: !req.IsDirect}
	var avatar id.ContentURIString
	var request bool
	var label string
	for _, st := range req.InitialState {
		switch c := st.Content.Parsed.(type) {
		case *event.BridgeEventContent:
			request = c.Channel.MessageRequest
		case *event.RoomNameEventContent:
			info.Name = c.Name
		case *event.RoomAvatarEventContent:
			avatar = c.URL
		}
	}
	if a.br != nil {
		if portal, err := a.br.GetExistingPortalByKey(ctx, key); err == nil && portal != nil {
			info.IsGroup = portal.RoomType != database.RoomTypeDM
			info.OtherUser = string(portal.OtherUserID)
			request = portal.MessageRequest
			label = chatLabelFor(a.store.network, portal.Metadata)
			if info.Name == "" {
				info.Name = portal.Name
			}
		}
	}
	if err := a.store.UpsertChat(ctx, info); err != nil {
		return "", err
	}
	if _, err := a.store.SetChatLabel(ctx, info.JID, label); err != nil {
		return "", err
	}
	if err := a.store.SetMessageRequest(ctx, info.JID, request); err != nil {
		return "", err
	}
	if a.store.refreshRequest != nil {
		if err := a.store.refreshRequest(ctx, info.JID); err != nil {
			return "", err
		}
	}
	if path, ok := a.mediaPath(avatar); ok {
		_ = a.store.SetChatAvatar(ctx, info.JID, path)
	}
	a.emitChat(ctx, info.JID)
	return req.BeeperLocalRoomID, nil
}

func (a *Adapter) emitChat(ctx context.Context, jid string) {
	chats, err := a.store.Chats(ctx, 1<<30)
	if err != nil {
		return
	}
	for _, c := range chats {
		if c.JID == jid {
			a.out.Emit(map[string]any{"event": "chat", "chat": c})
			return
		}
	}
}

func (a *Adapter) handleState(ctx context.Context, roomID id.RoomID, evtType event.Type, content *event.Content) {
	key, ok := portalKeyFromRoom(roomID)
	if !ok {
		return
	}
	jid := chatJID(key)
	if a.refreshLabel(ctx, key) {
		a.emitChat(ctx, jid)
	}
	switch c := content.Parsed.(type) {
	case *event.BridgeEventContent:
		if evtType == event.StateBridge || evtType == event.StateHalfShotBridge {
			_ = a.store.SetMessageRequest(ctx, jid, c.Channel.MessageRequest)
			if a.store.refreshRequest != nil {
				_ = a.store.refreshRequest(ctx, jid)
			}
			a.emitChat(ctx, jid)
		}
	case *event.RoomNameEventContent:
		if evtType == event.StateRoomName && c.Name != "" {
			_ = a.store.SetChatName(ctx, jid, c.Name)
			a.emitChat(ctx, jid)
		}
	case *event.RoomAvatarEventContent:
		if evtType == event.StateRoomAvatar {
			path, _ := a.mediaPath(c.URL)
			_ = a.store.SetChatAvatar(ctx, jid, path)
			a.emitChat(ctx, jid)
		}
	}
}

// Media. Every file lives in media/ under a random name; its mxc:// URI names that file and
// nothing else, and resolves only inside this process.

func mxcFor(name string) id.ContentURIString {
	return id.ContentURIString("mxc://" + serverName + "/" + name)
}

// mediaPath turns a URI this adapter minted into the file's path relative to the network
// directory. Anything else (a real homeserver's URI a connector hard-codes) has no file.
func (a *Adapter) mediaPath(uri id.ContentURIString) (string, bool) {
	name, ok := strings.CutPrefix(string(uri), "mxc://"+serverName+"/")
	if !ok || name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return "", false
	}
	return filepath.Join("media", name), true
}

func (a *Adapter) mediaFile(uri id.ContentURIString) (string, error) {
	rel, ok := a.mediaPath(uri)
	if !ok {
		return "", fmt.Errorf("%w: %s is not a local file", mautrix.MNotFound, uri)
	}
	return filepath.Join(a.dir, rel), nil
}

func extensionFor(fileName, mimeType string) string {
	if ext := filepath.Ext(fileName); ext != "" && len(ext) <= 8 && !strings.ContainsAny(ext, `/\`) {
		return strings.ToLower(ext)
	}
	if mimeType != "" {
		if exts, _ := mime.ExtensionsByType(mimeType); len(exts) > 0 {
			return exts[0]
		}
	}
	return ""
}

// storeMedia copies a file into media/, refusing anything over the cap.
func (a *Adapter) storeMedia(r io.Reader, fileName, mimeType string) (id.ContentURIString, error) {
	mediaDir := filepath.Join(a.dir, "media")
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		return "", err
	}
	name := randomHex(16) + extensionFor(fileName, mimeType)
	tmp, err := os.CreateTemp(mediaDir, ".upload-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, io.LimitReader(r, MaxMediaBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n > MaxMediaBytes {
		return "", errTooLarge
	}
	if err := os.Rename(tmp.Name(), filepath.Join(mediaDir, name)); err != nil {
		return "", err
	}
	return mxcFor(name), nil
}

type intentKind int

const (
	intentBot intentKind = iota
	intentUser
	intentGhost
)

// localIntent is one Matrix user as bridgev2 sees it: the bridge bot, the person (the double
// puppet), or a ghost standing for someone on the network.
type localIntent struct {
	a     *Adapter
	mxid  id.UserID
	kind  intentKind
	ghost networkid.UserID
}

func (i *localIntent) GetMXID() id.UserID   { return i.mxid }
func (i *localIntent) IsDoublePuppet() bool { return i.kind == intentUser }

func (i *localIntent) SendMessage(ctx context.Context, roomID id.RoomID, eventType event.Type, content *event.Content, extra *bridgev2.MatrixSendExtra) (*mautrix.RespSendEvent, error) {
	evtID, err := i.a.handleSend(ctx, i, roomID, eventType, content, extra)
	if err != nil {
		return nil, err
	}
	return &mautrix.RespSendEvent{EventID: evtID}, nil
}

func (i *localIntent) SendState(ctx context.Context, roomID id.RoomID, eventType event.Type, stateKey string, content *event.Content, ts time.Time) (*mautrix.RespSendEvent, error) {
	if eventType == event.StateMember && stateKey == string(localUserMXID) && i.a.store.network == "telegram" {
		if c, ok := content.Parsed.(*event.MemberEventContent); ok && (c.Membership == event.MembershipJoin || c.Membership == event.MembershipInvite) {
			if key, ok := portalKeyFromRoom(roomID); ok && i.kind == intentGhost {
				if err := i.a.recordRequestInviter(ctx, chatJID(key), string(i.ghost)); err != nil {
					return nil, err
				}
			}
		}
	}
	if eventType == event.StateMember && stateKey == string(localUserMXID) {
		if member, ok := content.Parsed.(*event.MemberEventContent); ok && member.Membership == event.MembershipJoin && !ts.IsZero() {
			if key, ok := portalKeyFromRoom(roomID); ok {
				jid := chatJID(key)
				changed, err := i.a.store.recordGroupJoin(ctx, jid, ts)
				if err != nil {
					return nil, err
				}
				if changed {
					i.a.emitChat(ctx, jid)
				}
			}
		}
	}
	i.a.handleState(ctx, roomID, eventType, content)
	return &mautrix.RespSendEvent{EventID: randomEventID()}, nil
}

// MarkRead from the double puppet is the person reading the chat on another of their devices.
// From a ghost it is someone else's read receipt for the person's messages.
func (i *localIntent) MarkRead(ctx context.Context, roomID id.RoomID, eventID id.EventID, ts time.Time) error {
	key, ok := portalKeyFromRoom(roomID)
	if !ok {
		return nil
	}
	chat := chatJID(key)
	row, at := "", ts.UnixMilli()
	if i.a.br != nil && eventID != "" {
		if part, err := i.a.br.DB.Message.GetPartByMXID(ctx, eventID); err == nil && part != nil {
			row = i.a.rowForPart(ctx, key, part.ID, part.PartID)
			if t, ok := i.a.store.MessageTime(ctx, chat, row); ok && t > at {
				at = t
			}
		}
	}
	if at <= 0 {
		at = time.Now().UnixMilli()
	}
	switch i.kind {
	case intentUser:
		state, err := i.a.store.MarkRead(ctx, chat, at)
		if err != nil {
			return err
		}
		i.a.out.Emit(map[string]any{"event": "read_state", "read_state": state})
	case intentGhost:
		if row != "" {
			i.a.out.Emit(map[string]any{"event": "receipt", "chat": chat, "ids": []string{row},
				"type": "read", "sender": string(i.ghost), "timestamp_ms": ts.UnixMilli()})
		}
	}
	return nil
}

func (i *localIntent) MarkUnread(ctx context.Context, roomID id.RoomID, unread bool) error {
	key, ok := portalKeyFromRoom(roomID)
	if !ok || i.kind != intentUser {
		return nil
	}
	state, err := i.a.store.SetMarkedUnread(ctx, chatJID(key), unread)
	if err != nil {
		return err
	}
	i.a.out.Emit(map[string]any{"event": "read_state", "read_state": state})
	return nil
}

// MarkTyping from a ghost is someone on the network typing in a chat (or stopping: timeout 0).
// It is passed to Bartleby as a `typing` event and stored nowhere. Nothing here ever sends the
// person's own typing to the network: the adapter never queues a Matrix typing event, so bridgev2
// has nothing to forward. The double puppet's typing (the person on another device) is dropped.
func (i *localIntent) MarkTyping(ctx context.Context, roomID id.RoomID, typingType bridgev2.TypingType, timeout time.Duration) error {
	key, ok := portalKeyFromRoom(roomID)
	if !ok || i.kind != intentGhost {
		return nil
	}
	i.a.out.Emit(map[string]any{
		"event":      "typing",
		"chat":       chatJID(key),
		"sender":     string(i.ghost),
		"typing":     timeout > 0,
		"timeout_ms": timeout.Milliseconds(),
		"kind":       typingKind(typingType),
	})
	return nil
}

func typingKind(t bridgev2.TypingType) string {
	switch t {
	case bridgev2.TypingTypeUploadingMedia:
		return "media"
	case bridgev2.TypingTypeRecordingMedia:
		return "recording"
	default:
		return "text"
	}
}

func (i *localIntent) DownloadMedia(ctx context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo) ([]byte, error) {
	path, err := i.a.mediaFile(uri)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func (i *localIntent) DownloadMediaToFile(ctx context.Context, uri id.ContentURIString, file *event.EncryptedFileInfo, writable bool, callback func(*os.File) error) error {
	path, err := i.a.mediaFile(uri)
	if err != nil {
		return err
	}
	if !writable {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		return callback(f)
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp("", "bartleby-bridge-*")
	if err != nil {
		return err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, src); err != nil {
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	return callback(tmp)
}

func (i *localIntent) UploadMedia(ctx context.Context, roomID id.RoomID, data []byte, fileName, mimeType string) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	uri, err := i.a.storeMedia(bytes.NewReader(data), fileName, mimeType)
	return uri, nil, err
}

func (i *localIntent) UploadMediaStream(ctx context.Context, roomID id.RoomID, size int64, requireFile bool, cb bridgev2.FileStreamCallback) (id.ContentURIString, *event.EncryptedFileInfo, error) {
	if size > MaxMediaBytes {
		return "", nil, errTooLarge
	}
	mediaDir := filepath.Join(i.a.dir, "media")
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		return "", nil, err
	}
	tmp, err := os.CreateTemp(mediaDir, ".stream-*")
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = tmp.Close(); _ = os.Remove(tmp.Name()) }()
	res, err := cb(tmp)
	if err != nil {
		return "", nil, err
	}
	src := tmp.Name()
	if res.ReplacementFile != "" {
		src = res.ReplacementFile
		defer func() { _ = os.Remove(res.ReplacementFile) }()
	}
	f, err := os.Open(src)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	uri, err := i.a.storeMedia(f, res.FileName, res.MimeType)
	return uri, nil, err
}

func (i *localIntent) SetDisplayName(ctx context.Context, name string) error {
	if i.kind == intentGhost {
		return i.a.store.SetContactName(ctx, string(i.ghost), name)
	}
	return nil
}

func (i *localIntent) SetAvatarURL(ctx context.Context, uri id.ContentURIString) error {
	if i.kind != intentGhost {
		return nil
	}
	path, _ := i.a.mediaPath(uri)
	return i.a.store.SetContactAvatar(ctx, string(i.ghost), path)
}

// SetExtraProfileMeta carries the identifiers a network gives for a person: "tel:+1512…" from
// Telegram and Signal. That is what Bartleby matches against Contacts.
func (i *localIntent) SetExtraProfileMeta(ctx context.Context, data any) error {
	if i.kind != intentGhost {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var extra event.BeeperProfileExtra
	if err := json.Unmarshal(raw, &extra); err != nil {
		return err
	}
	return i.a.store.SetContactIdentifier(ctx, string(i.ghost), pickIdentifier(extra.Identifiers))
}

func (i *localIntent) SetProfile(ctx context.Context, data any) error {
	if i.kind != intentGhost {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	var profile struct {
		Name   string              `json:"displayname"`
		Avatar id.ContentURIString `json:"avatar_url"`
		event.BeeperProfileExtra
	}
	if err := json.Unmarshal(raw, &profile); err != nil {
		return err
	}
	_ = i.SetDisplayName(ctx, profile.Name)
	if profile.Avatar != "" {
		_ = i.SetAvatarURL(ctx, profile.Avatar)
	}
	return i.a.store.SetContactIdentifier(ctx, string(i.ghost), pickIdentifier(profile.Identifiers))
}

// pickIdentifier prefers a phone number, then an email. It never derives one from a user ID.
func pickIdentifier(ids []string) string {
	for _, s := range ids {
		if phone, ok := strings.CutPrefix(s, "tel:"); ok && phone != "" {
			return phone
		}
	}
	for _, s := range ids {
		for _, prefix := range []string{"mailto:", "email:"} {
			if email, ok := strings.CutPrefix(s, prefix); ok && strings.Contains(email, "@") {
				return email
			}
		}
	}
	return ""
}

func (i *localIntent) CreateRoom(ctx context.Context, req *mautrix.ReqCreateRoom) (id.RoomID, error) {
	return i.a.createRoom(ctx, req)
}

func (i *localIntent) DeleteRoom(ctx context.Context, roomID id.RoomID, puppetsOnly bool) error {
	return nil
}

func (i *localIntent) EnsureJoined(ctx context.Context, roomID id.RoomID, params ...bridgev2.EnsureJoinedParams) error {
	return nil
}

func (i *localIntent) EnsureInvited(ctx context.Context, roomID id.RoomID, userID id.UserID) error {
	return nil
}

func (i *localIntent) TagRoom(ctx context.Context, roomID id.RoomID, tag event.RoomTag, isTagged bool) error {
	return nil
}

func (i *localIntent) MuteRoom(ctx context.Context, roomID id.RoomID, until time.Time) error {
	key, ok := portalKeyFromRoom(roomID)
	if !ok || i.kind != intentUser {
		return nil
	}
	ms := int64(0)
	if !until.IsZero() && until.After(time.Now()) {
		ms = until.UnixMilli()
		if until.Year() > 9000 || ms < 0 {
			ms = 1<<62 - 1
		}
	}
	state, err := i.a.store.SetMutedUntil(ctx, chatJID(key), ms)
	if err != nil {
		return err
	}
	i.a.out.Emit(map[string]any{"event": "read_state", "read_state": state})
	return nil
}

func (i *localIntent) GetEvent(ctx context.Context, roomID id.RoomID, eventID id.EventID) (*event.Event, error) {
	return nil, mautrix.MNotFound
}
