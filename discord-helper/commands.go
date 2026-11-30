package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// LoginFlow is one entry of login_flows.
type LoginFlow struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// LoginFlows is what Bartleby offers at Connect, in order.
// LoginFlows is what the Connect sheet offers: the QR code only (Alex, 2026-11-30: "as simple and
// rock solid as possible"). The "token" flow still works for login_start, unadvertised, as a
// fallback someone can be walked through.
var LoginFlows = []LoginFlow{
	{ID: "qr", Name: "QR code", Description: "Scan a QR code with the Discord app on your phone."},
}

// Login step IDs.
const (
	stepQR      = "discord.qr"
	stepScanned = "discord.qr.scanned"
	stepToken   = "discord.token"
)

// Command is one line of stdin in serve mode.
type Command struct {
	ID      string            `json:"id"`
	Cmd     string            `json:"cmd"`
	Flow    string            `json:"flow,omitempty"`
	StepID  string            `json:"step_id,omitempty"`
	Fields  map[string]string `json:"fields,omitempty"`
	Cookies map[string]string `json:"cookies,omitempty"`
	Chat    string            `json:"chat,omitempty"`
	Text    string            `json:"text,omitempty"`
	ReplyTo string            `json:"reply_to,omitempty"`
	Target  string            `json:"target,omitempty"`
	Emoji   *string           `json:"emoji,omitempty"`
	Path    string            `json:"path,omitempty"`
	Caption string            `json:"caption,omitempty"`
}

// sendTimeout bounds one REST call made for a command.
const sendTimeout = 90 * time.Second

func (h *Helper) readCommands(ctx context.Context, stdin io.Reader) {
	scanner := bufio.NewScanner(stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var cmd Command
		if err := json.Unmarshal([]byte(line), &cmd); err != nil {
			h.out.Error("", "unreadable command: "+err.Error())
			continue
		}
		if cmd.Cmd == "logout" {
			h.finish(h.logout(ctx, cmd.ID))
			return
		}
		h.out.Emit(h.handle(ctx, cmd))
	}
	// stdin closed: Bartleby quit or relaunched.
	h.finish(0)
}

func result(id string, ok bool) map[string]any {
	return map[string]any{"event": "result", "id": id, "ok": ok}
}

func failure(id, message string) map[string]any {
	r := result(id, false)
	r["error"] = message
	return r
}

// handle runs one command and returns its result.
func (h *Helper) handle(ctx context.Context, cmd Command) map[string]any {
	switch cmd.Cmd {
	case "login_start":
		return h.loginStart(ctx, cmd)
	case "login_submit":
		return h.loginSubmit(ctx, cmd)
	case "login_cancel":
		h.mu.Lock()
		if h.loginCancel != nil {
			h.loginCancel()
			h.loginCancel = nil
		}
		h.awaitingToken = false
		h.mu.Unlock()
		return result(cmd.ID, true)
	case "status":
		r := result(cmd.ID, true)
		h.mu.Lock()
		r["logged_in"] = h.sess.LoggedIn()
		if h.sess != nil {
			r["remote_id"], r["remote_name"] = h.sess.UserID, h.sess.Username
		}
		r["connected"] = h.connected
		h.mu.Unlock()
		r["network"] = NetworkName
		r["version"] = Version
		return r
	case "send", "react", "edit", "unsend", "send_file":
	default:
		// mark_read and anything else the contract or a later Bartleby names. Never a silent
		// no-op.
		r := failure(cmd.ID, "unsupported")
		r["cmd"] = cmd.Cmd
		return r
	}

	dg := h.session()
	if dg == nil {
		return failure(cmd.ID, "not logged in to Discord")
	}
	if strings.TrimSpace(cmd.Chat) == "" {
		return failure(cmd.ID, "no chat given")
	}
	// Only the person's own DMs, which the helper has seen. This is also what keeps every send
	// out of guild channels.
	chat, found, err := h.store.Chat(ctx, cmd.Chat)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	if !found {
		return failure(cmd.ID, "not a Discord DM on this Mac")
	}
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	switch cmd.Cmd {
	case "send":
		return h.send(ctx, dg, chat, cmd)
	case "send_file":
		return h.sendFile(ctx, dg, chat, cmd)
	case "react":
		return h.react(ctx, dg, chat, cmd)
	case "edit":
		return h.edit(ctx, dg, chat, cmd)
	default:
		return h.unsend(ctx, dg, chat, cmd)
	}
}

// nonce is what Discord's own client sends with a message: a snowflake for now. Discord echoes
// it on the gateway, and it makes a retried request idempotent.
func nonce() string {
	ms := time.Now().UnixMilli() - 1420070400000
	return strconv.FormatInt(ms<<22, 10)
}

// sent stores what Discord returned for a send and writes the result. The rows are in
// messages.sqlite before the result is returned, as the contract requires.
func (h *Helper) sent(ctx context.Context, id string, msg *discordgo.Message, adjust ...func(*Message)) map[string]any {
	if msg == nil || msg.ID == "" {
		return failure(id, "Discord did not return the sent message")
	}
	if msg.Author == nil {
		msg.Author = &discordgo.User{ID: h.self()}
	}
	rows := h.storeMessage(context.WithoutCancel(ctx), msg, false, adjust...)
	r := result(id, true)
	r["chat"] = msg.ChannelID
	r["message_id"] = msg.ID
	r["timestamp_ms"] = millis(msg.Timestamp)
	if len(rows) == 0 {
		h.out.Error(id, "sent, but not stored")
	} else {
		r["timestamp_ms"] = rows[0].Timestamp
	}
	return r
}

func (h *Helper) send(ctx context.Context, dg *discordgo.Session, chat Chat, cmd Command) map[string]any {
	if strings.TrimSpace(cmd.Text) == "" {
		return failure(cmd.ID, "empty message")
	}
	data := &discordgo.MessageSend{Content: cmd.Text, Nonce: nonce()}
	if cmd.ReplyTo != "" {
		data.Reference = &discordgo.MessageReference{MessageID: cmd.ReplyTo, ChannelID: chat.JID}
	}
	msg, err := dg.ChannelMessageSendComplex(chat.JID, data, discordgo.WithContext(ctx))
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	return h.sent(ctx, cmd.ID, msg)
}

func (h *Helper) sendFile(ctx context.Context, dg *discordgo.Session, chat Chat, cmd Command) map[string]any {
	if !filepath.IsAbs(cmd.Path) {
		return failure(cmd.ID, "path must be absolute")
	}
	info, err := os.Stat(cmd.Path)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	if !info.Mode().IsRegular() {
		return failure(cmd.ID, "not a file")
	}
	f, err := os.Open(cmd.Path)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	defer f.Close()
	name := filepath.Base(cmd.Path)
	contentType := mimeForName(name)
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	data := &discordgo.MessageSend{
		Content: cmd.Caption, Nonce: nonce(),
		Files: []*discordgo.File{{Name: name, ContentType: contentType, Reader: f}},
	}
	msg, err := dg.ChannelMessageSendComplex(chat.JID, data, discordgo.WithContext(ctx))
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	// The person's own file is already on this Mac: the sent row keeps a copy of it, filed before
	// the row is stored, so the downloader never fetches it back.
	return h.sent(ctx, cmd.ID, msg, func(row *Message) {
		if row.ID == msg.ID && row.MediaURL != "" && info.Size() <= MaxMediaBytes {
			if rel, err := h.keepLocalCopy(row.ChatJID, row.ID, cmd.Path, row.MediaMime); err == nil {
				row.MediaState, row.MediaPath = "done", rel
			}
		}
	})
}

// react sets the person's reaction on a message. The contract keeps one reaction per sender, so
// a new emoji replaces the old one on Discord too; an empty emoji removes it.
func (h *Helper) react(ctx context.Context, dg *discordgo.Session, chat Chat, cmd Command) map[string]any {
	if cmd.Target == "" {
		return failure(cmd.ID, "no target message given")
	}
	if cmd.Emoji == nil {
		return failure(cmd.ID, "no emoji given")
	}
	self := h.self()
	emoji := strings.TrimSpace(*cmd.Emoji)
	id := ReactionID(cmd.Target, self)
	prev, hadPrev, err := h.store.Get(ctx, chat.JID, id)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	if hadPrev && prev.Text == emoji {
		r := result(cmd.ID, true)
		r["chat"], r["reaction_id"] = chat.JID, id
		return r
	}
	if hadPrev {
		if err := dg.MessageReactionRemoveUser("", chat.JID, cmd.Target, EmojiAPIName(prev.Text), "@me", discordgo.WithContext(ctx)); err != nil {
			return failure(cmd.ID, err.Error())
		}
		_, _ = h.store.RemoveReaction(ctx, chat.JID, cmd.Target, self, "")
	}
	if emoji != "" {
		if err := dg.MessageReactionAddUser("", chat.JID, cmd.Target, EmojiAPIName(emoji), discordgo.WithContext(ctx)); err != nil {
			return failure(cmd.ID, err.Error())
		}
		row := ReactionRow(chat.JID, cmd.Target, self, self, emoji, time.Now().UnixMilli())
		if _, err := h.store.Put(ctx, row, chat.IsGroup); err != nil {
			h.out.Error(cmd.ID, "reacted, but not stored: "+err.Error())
		}
	}
	r := result(cmd.ID, true)
	r["chat"], r["reaction_id"] = chat.JID, id
	return r
}

func (h *Helper) edit(ctx context.Context, dg *discordgo.Session, chat Chat, cmd Command) map[string]any {
	if cmd.Target == "" {
		return failure(cmd.ID, "no target message given")
	}
	if strings.TrimSpace(cmd.Text) == "" {
		return failure(cmd.ID, "empty message")
	}
	msg, err := dg.ChannelMessageEdit(chat.JID, cmd.Target, cmd.Text, discordgo.WithContext(ctx))
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	editedAt := time.Now().UnixMilli()
	if msg != nil {
		if msg.EditedTimestamp == nil {
			now := time.Now()
			msg.EditedTimestamp = &now
		}
		h.storeMessage(context.WithoutCancel(ctx), msg, false)
		editedAt = millis(*msg.EditedTimestamp)
	} else {
		_, _ = h.store.Edit(ctx, chat.JID, cmd.Target, cmd.Text, editedAt)
	}
	r := result(cmd.ID, true)
	r["chat"], r["message_id"], r["edited_at_ms"] = chat.JID, cmd.Target, editedAt
	return r
}

func (h *Helper) unsend(ctx context.Context, dg *discordgo.Session, chat Chat, cmd Command) map[string]any {
	if cmd.Target == "" {
		return failure(cmd.ID, "no target message given")
	}
	if err := dg.ChannelMessageDelete(chat.JID, cmd.Target, discordgo.WithContext(ctx)); err != nil {
		return failure(cmd.ID, err.Error())
	}
	if _, err := h.store.MarkDeleted(ctx, chat.JID, cmd.Target); err != nil {
		h.out.Error(cmd.ID, "unsent, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["chat"], r["message_id"] = chat.JID, cmd.Target
	return r
}

func (h *Helper) loginStart(ctx context.Context, cmd Command) map[string]any {
	h.mu.Lock()
	loggedIn := h.sess.LoggedIn()
	if h.loginCancel != nil {
		h.loginCancel()
		h.loginCancel = nil
	}
	h.awaitingToken = false
	h.mu.Unlock()
	if loggedIn {
		return failure(cmd.ID, "already logged in")
	}
	switch cmd.Flow {
	case "qr":
		attempt, cancel := context.WithCancel(ctx)
		h.mu.Lock()
		h.loginCancel = cancel
		h.mu.Unlock()
		go h.runQRLogin(attempt, cancel)
		return result(cmd.ID, true)
	case "token":
		h.mu.Lock()
		h.awaitingToken = true
		h.mu.Unlock()
		h.out.Emit(map[string]any{
			"event": "login_step", "step_id": stepToken, "type": "user_input",
			"instructions": "Paste your Discord token. Discord's own apps keep it; it signs Bartleby in as you.",
			"user_input": map[string]any{"fields": []map[string]any{{
				"type": "token", "id": "token", "name": "Discord token",
				"description": "Stored only on this Mac, readable by you alone.",
			}}},
		})
		return result(cmd.ID, true)
	}
	return failure(cmd.ID, "unknown login flow: "+cmd.Flow)
}

func (h *Helper) runQRLogin(ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	ra := &RemoteAuth{
		URL: h.env.RemoteAuthURL, HTTP: h.env.GatewayHTTP, API: h.env.HTTP,
		OnQR: func(url string) {
			h.out.Emit(map[string]any{
				"event": "login_step", "step_id": stepQR, "type": "display_and_wait",
				"instructions":     "Open Discord on your phone, go to Settings, tap Scan QR Code, and scan this code.",
				"display_and_wait": map[string]any{"type": "qr", "data": url},
			})
		},
		OnScanned: func(u RemoteAuthUser) {
			h.out.Emit(map[string]any{
				"event": "login_step", "step_id": stepScanned, "type": "display_and_wait",
				"instructions":     "Confirm the login on your phone, as " + u.Username + ".",
				"display_and_wait": map[string]any{"type": "nothing"},
			})
		},
	}
	res, err := ra.Run(ctx)
	if err != nil {
		reason := err.Error()
		if errors.Is(err, context.Canceled) {
			reason = "cancelled"
		}
		if h.ctx.Err() == nil {
			h.out.Emit(map[string]any{"event": "login_failed", "reason": reason})
		}
		return
	}
	if err := h.completeLogin(ctx, res.Token); err != nil {
		h.out.Emit(map[string]any{"event": "login_failed", "reason": err.Error()})
	}
}

func (h *Helper) loginSubmit(ctx context.Context, cmd Command) map[string]any {
	h.mu.Lock()
	awaiting := h.awaitingToken
	h.mu.Unlock()
	if cmd.StepID != stepToken || !awaiting {
		return failure(cmd.ID, "no login step is waiting for that")
	}
	token := strings.Trim(strings.TrimSpace(cmd.Fields["token"]), `"'`)
	if token == "" {
		return failure(cmd.ID, "no token given")
	}
	if err := h.completeLogin(ctx, token); err != nil {
		h.out.Emit(map[string]any{"event": "login_failed", "reason": err.Error()})
		return failure(cmd.ID, err.Error())
	}
	return result(cmd.ID, true)
}

// completeLogin checks the token with Discord, refuses one that belongs to a different account
// than the stored history, then saves it 0600 and connects.
func (h *Helper) completeLogin(ctx context.Context, token string) error {
	u, _, err := h.CheckToken(token)
	if err != nil {
		return err
	}
	owner := h.store.Meta(ctx, metaRemoteID)
	h.mu.Lock()
	if h.sess != nil && h.sess.UserID != "" && owner == "" {
		owner = h.sess.UserID
	}
	if owner != "" && owner != u.ID {
		h.mu.Unlock()
		h.out.ErrorCode("", "store_mismatch", "this Mac holds another Discord account's history; log out first")
		return errors.New("store_mismatch")
	}
	sess := &Session{Token: token, UserID: u.ID, Username: DisplayName(u)}
	if err := SaveSession(h.dir, sess); err != nil {
		h.mu.Unlock()
		return err
	}
	h.sess, h.selfID, h.awaitingToken = sess, u.ID, false
	h.mu.Unlock()
	if err := h.store.SetMeta(ctx, metaRemoteID, u.ID); err != nil {
		return err
	}
	h.out.Emit(map[string]any{"event": "login_complete", "remote_id": u.ID, "remote_name": sess.Username})
	go h.connect(h.ctx)
	return nil
}

// logout ends the session with Discord (best effort), then deletes the session, the history and
// the media together.
func (h *Helper) logout(ctx context.Context, id string) int {
	h.mu.Lock()
	h.closing = true
	dg, sess := h.dg, h.sess
	h.dg = nil
	h.mu.Unlock()
	if dg != nil {
		_ = dg.Close()
	}
	h.closeStore()
	code := logoutVerb(ctx, h.out, h.dir, sess, h.env)
	if id != "" {
		h.out.Emit(result(id, code == 0))
	}
	return code
}

// logoutVerb is `logout`: tell Discord the token is done with, if there is one, then delete the
// session and the history together, as the two-database rule requires.
func logoutVerb(ctx context.Context, out *Emitter, dir string, sess *Session, env Env) int {
	if sess.LoggedIn() {
		h := &Helper{env: env}
		if dg, err := h.newSession(sess.Token); err == nil {
			ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, err := dg.RequestWithBucketID("POST", discordgo.EndpointLogout,
				map[string]any{"provider": nil, "voip_provider": nil}, discordgo.EndpointLogout, discordgo.WithContext(ctx))
			cancel()
			if err != nil {
				out.Error("", "Discord logout: "+err.Error()+" (deleting this Mac's copy anyway)")
			}
		}
	}
	if err := RemoveStores(dir); err != nil {
		out.Error("", err.Error())
		return 1
	}
	out.Emit(map[string]any{"event": "logged_out", "reason": "requested"})
	return 0
}
