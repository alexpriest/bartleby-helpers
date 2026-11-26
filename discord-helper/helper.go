package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/coder/websocket"
)

// Backfill bounds, from the contract: the last 50 messages of the 100 most recent DM channels.
const (
	BackfillChannels = 100
	BackfillMessages = 50
)

// Exit codes beyond 0/1/2, matching bartleby-wa's: 3 means the account needs a new login.
const exitBadCredentials = 3

// Helper owns one Discord account on this Mac: its session file, its gateway connection, and its
// message store.
type Helper struct {
	env   Env
	dir   string
	out   *Emitter
	store *MessageStore

	mu      sync.Mutex
	sess    *Session
	dg      *discordgo.Session
	selfID  string
	closing bool
	// loginCancel stops a QR login in progress; awaitingToken is a token form on screen.
	loginCancel   context.CancelFunc
	awaitingToken bool
	// connected is true between READY (or RESUMED) and the next disconnect.
	connected bool

	ctx       context.Context
	done      chan int
	doneOnce  sync.Once
	mediaWake chan struct{}
	backfill  sync.Mutex
	storeOnce sync.Once
}

// Open checks the two-database rule and opens the store. A nil Helper comes with the exit code.
func Open(ctx context.Context, dir string, out *Emitter, env Env) (*Helper, int) {
	sess, err := LoadSession(dir)
	if err != nil {
		out.Error("", err.Error())
		return nil, 1
	}
	if msg, err := CheckStores(dir, sess); err != nil {
		if errors.Is(err, errStoreMismatch) {
			out.ErrorCode("", "store_mismatch", msg)
		} else {
			out.Error("", err.Error())
		}
		return nil, 1
	}
	store, err := OpenMessageStore(filepath.Join(dir, MessagesFileName))
	if err != nil {
		out.Error("", err.Error())
		return nil, 1
	}
	h := &Helper{
		env: env, dir: dir, out: out, store: store, sess: sess, ctx: ctx,
		done: make(chan int, 1), mediaWake: make(chan struct{}, 1),
	}
	if sess != nil {
		h.selfID = sess.UserID
	}
	return h, 0
}

func (h *Helper) Close() {
	h.mu.Lock()
	h.closing = true
	dg := h.dg
	if h.loginCancel != nil {
		h.loginCancel()
	}
	h.mu.Unlock()
	if dg != nil {
		_ = dg.Close()
	}
	h.closeStore()
}

func (h *Helper) closeStore() {
	h.storeOnce.Do(func() { _ = h.store.Close() })
}

func (h *Helper) finish(code int) {
	h.doneOnce.Do(func() { h.done <- code })
}

// Serve connects if there is a token, offers the login flows if not, persists everything that
// arrives, and runs commands from stdin until stdin closes (exit 0) or the account needs a new
// login (exit 3).
func (h *Helper) Serve(ctx context.Context, stdin io.Reader) int {
	h.ctx = ctx
	go h.readCommands(ctx, stdin)
	go h.downloadMedia(ctx)
	h.mu.Lock()
	loggedIn := h.sess.LoggedIn()
	h.mu.Unlock()
	if loggedIn {
		go h.connect(ctx)
	} else {
		h.emitLoginFlows()
	}
	select {
	case <-ctx.Done():
		return 0
	case code := <-h.done:
		return code
	}
}

func (h *Helper) emitLoginFlows() {
	h.out.Emit(map[string]any{"event": "login_flows", "flows": LoginFlows})
}

func (h *Helper) bridgeState(state, code, message string) {
	evt := map[string]any{"event": "bridge_state", "state_event": state}
	if code != "" {
		evt["error"] = code
	}
	if message != "" {
		evt["message"] = message
	}
	h.out.Emit(evt)
}

// newSession is a user-account discordgo session with the fork's defaults, routed through env.
func (h *Helper) newSession(token string) (*discordgo.Session, error) {
	if strings.HasPrefix(token, "Bot ") || strings.HasPrefix(token, "Bearer ") {
		return nil, errors.New("that is a bot or app token; Bartleby signs in as the person")
	}
	dg, err := discordgo.New(token)
	if err != nil {
		return nil, err
	}
	if h.env.HTTP != nil {
		dg.Client = h.env.HTTP
	}
	if h.env.GatewayHTTP != nil {
		dg.GatewayHTTPClient = h.env.GatewayHTTP
	}
	// discordgo's own logging goes to stderr, never stdout, and never at debug level: the debug
	// log prints the identify payload, which carries the token.
	dg.LogLevel = discordgo.LogWarning
	dg.Logger = func(level, _ int, format string, a ...any) {
		if level <= discordgo.LogWarning {
			log.Printf("discordgo: "+strings.TrimSpace(format), a...)
		}
	}
	return dg, nil
}

// CheckToken asks Discord who a token belongs to. A rejected token is errBadToken.
func (h *Helper) CheckToken(token string) (*discordgo.User, *discordgo.Session, error) {
	dg, err := h.newSession(token)
	if err != nil {
		return nil, nil, err
	}
	u, err := dg.User("@me")
	if err != nil {
		if isUnauthorized(err) {
			return nil, nil, errBadToken
		}
		return nil, nil, err
	}
	if u == nil || u.ID == "" {
		return nil, nil, errors.New("Discord did not say whose token this is")
	}
	if u.Bot {
		return nil, nil, errors.New("that is a bot's token; Bartleby signs in as the person")
	}
	return u, dg, nil
}

var errBadToken = errors.New("Discord did not accept the token")

func isUnauthorized(err error) bool {
	var re *discordgo.RESTError
	if errors.As(err, &re) && re.Response != nil && re.Response.StatusCode == http.StatusUnauthorized {
		return true
	}
	return errors.Is(err, discordgo.ErrUnauthorized)
}

// connect checks the stored token, then opens the gateway, retrying a network failure with
// backoff until ctx ends. A rejected token is BAD_CREDENTIALS and exit 3.
func (h *Helper) connect(ctx context.Context) {
	h.mu.Lock()
	token := h.sess.Token
	h.mu.Unlock()
	wait := 2 * time.Second
	sleep := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		if wait < 5*time.Minute {
			wait *= 2
		}
		return true
	}
	var (
		u   *discordgo.User
		dg  *discordgo.Session
		err error
	)
	for {
		u, dg, err = h.CheckToken(token)
		if errors.Is(err, errBadToken) {
			h.badCredentials("Discord no longer accepts this sign-in")
			return
		}
		if err == nil {
			break
		}
		h.bridgeState("TRANSIENT_DISCONNECT", "dc-http-error", err.Error())
		if !sleep() {
			return
		}
	}
	h.mu.Lock()
	h.selfID = u.ID
	if name := DisplayName(u); name != "" && h.sess.Username != name {
		h.sess.Username = name
		_ = SaveSession(h.dir, h.sess)
	}
	h.mu.Unlock()

	dg.EventHandler = h.onEvent
	if h.env.GatewayURL != "" {
		dg.SetGatewayURL(h.env.GatewayURL)
	} else if h.env.LoadMainPage {
		if err := dg.LoadMainPage(ctx); err != nil {
			log.Printf("load discord.com: %v (continuing with the fork's defaults)", err)
		}
	}
	h.mu.Lock()
	if h.closing {
		h.mu.Unlock()
		return
	}
	h.dg = dg
	h.mu.Unlock()
	for {
		err := dg.Open()
		if err == nil || errors.Is(err, discordgo.ErrWSAlreadyOpen) {
			return
		}
		if websocket.CloseStatus(err) == 4004 {
			h.badCredentials("Discord closed the connection: authentication failed")
			return
		}
		h.bridgeState("TRANSIENT_DISCONNECT", "dc-websocket-error", err.Error())
		if !sleep() {
			return
		}
	}
}

// badCredentials forgets the token (keeping whose it was, for the two-database rule), says so,
// and ends serve with exit 3. The next serve offers the login flows.
func (h *Helper) badCredentials(message string) {
	h.mu.Lock()
	if h.sess != nil && h.sess.Token != "" {
		h.sess.Token = ""
		if err := SaveSession(h.dir, h.sess); err != nil {
			h.out.Error("", "forget rejected token: "+err.Error())
		}
	}
	h.closing = true
	h.mu.Unlock()
	h.bridgeState("BAD_CREDENTIALS", "dc-bad-credentials", message)
	h.out.Emit(map[string]any{"event": "logged_out", "reason": "bad_credentials"})
	h.finish(exitBadCredentials)
}

func (h *Helper) self() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.selfID
}

func (h *Helper) session() *discordgo.Session {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.dg
}

// onEvent is the fork's single event callback. It runs on the gateway's reader goroutine (and,
// for READY, inside Open), so anything slow goes to a goroutine of its own.
func (h *Helper) onEvent(raw any) {
	ctx := h.ctx
	switch evt := raw.(type) {
	case *discordgo.Ready:
		h.onReady(ctx, evt)
	case *discordgo.Resumed:
		h.setConnected(true)
		h.bridgeState("CONNECTED", "", "")
		h.out.Emit(map[string]any{"event": "connected", "remote_id": h.self(), "resumed": true})
	case *discordgo.Disconnect:
		h.mu.Lock()
		closing := h.closing
		h.connected = false
		h.mu.Unlock()
		if !closing {
			h.bridgeState("TRANSIENT_DISCONNECT", "dc-websocket-disconnected", "")
			h.out.Emit(map[string]any{"event": "disconnected"})
		}
	case *discordgo.InvalidAuth:
		h.badCredentials("Discord closed the connection: authentication failed")
	case *discordgo.ChannelCreate:
		h.recordChannel(ctx, evt.Channel, true)
	case *discordgo.ChannelUpdate:
		h.recordChannel(ctx, evt.Channel, true)
	case *discordgo.MessageCreate:
		if evt.Message != nil && evt.GuildID == "" {
			h.storeMessage(ctx, evt.Message, true)
		}
	case *discordgo.MessageUpdate:
		if evt.Message != nil && evt.GuildID == "" {
			h.onMessageUpdate(ctx, evt.Message)
		}
	case *discordgo.MessageDelete:
		if evt.Message != nil && evt.GuildID == "" && h.store.HasChat(ctx, evt.ChannelID) {
			if ok, err := h.store.MarkDeleted(ctx, evt.ChannelID, evt.ID); err != nil {
				h.out.Error("", "store delete: "+err.Error())
			} else if ok {
				h.out.Emit(map[string]any{"event": "delete", "chat": evt.ChannelID, "id": evt.ID})
			}
		}
	case *discordgo.MessageReactionAdd:
		if r := evt.MessageReaction; r != nil && r.GuildID == "" {
			h.onReactionAdd(ctx, r)
		}
	case *discordgo.MessageReactionRemove:
		if r := evt.MessageReaction; r != nil && r.GuildID == "" && h.store.HasChat(ctx, r.ChannelID) {
			if ok, _ := h.store.RemoveReaction(ctx, r.ChannelID, r.MessageID, r.UserID, EmojiText(r.Emoji)); ok {
				h.emitReaction(r.ChannelID, r.MessageID, r.UserID, true)
			}
		}
	case *discordgo.MessageReactionRemoveAll:
		if r := evt.MessageReaction; r != nil && r.GuildID == "" && h.store.HasChat(ctx, r.ChannelID) {
			if n, _ := h.store.RemoveAllReactions(ctx, r.ChannelID, r.MessageID, ""); n > 0 {
				h.emitReaction(r.ChannelID, r.MessageID, "", true)
			}
		}
	case *discordgo.MessageReactionRemoveEmoji:
		if r := evt.MessageReaction; r != nil && r.GuildID == "" && h.store.HasChat(ctx, r.ChannelID) {
			if n, _ := h.store.RemoveAllReactions(ctx, r.ChannelID, r.MessageID, EmojiText(r.Emoji)); n > 0 {
				h.emitReaction(r.ChannelID, r.MessageID, "", true)
			}
		}
	case *discordgo.MessageAck:
		// The person read a DM in another Discord client. Recorded; nothing is sent.
		if h.store.HasChat(ctx, evt.ChannelID) {
			h.recordReadThrough(ctx, evt.ChannelID, evt.MessageID)
		}
	}
}

func (h *Helper) onReady(ctx context.Context, evt *discordgo.Ready) {
	if evt.User != nil && evt.User.ID != "" {
		h.mu.Lock()
		h.selfID = evt.User.ID
		h.mu.Unlock()
	}
	var private []*discordgo.Channel
	for _, ch := range evt.PrivateChannels {
		if ch != nil && IsPrivate(ch.Type) {
			private = append(private, ch)
			h.recordChannel(ctx, ch, false)
		}
	}
	if evt.ReadState != nil {
		for _, rs := range evt.ReadState.Entries {
			if rs != nil && h.store.HasChat(ctx, rs.ID) {
				h.recordReadThrough(ctx, rs.ID, string(rs.LastMessageID))
			}
		}
	}
	h.setConnected(true)
	h.bridgeState("CONNECTED", "", "")
	h.out.Emit(map[string]any{"event": "connected", "remote_id": h.self()})
	go h.runBackfill(ctx, private)
}

func (h *Helper) setConnected(v bool) {
	h.mu.Lock()
	h.connected = v
	h.mu.Unlock()
}

// recordChannel stores a private channel's chat row and its members' names, and queues their
// pictures. A guild channel is ignored.
func (h *Helper) recordChannel(ctx context.Context, ch *discordgo.Channel, announce bool) {
	if ch == nil || !IsPrivate(ch.Type) {
		return
	}
	self := h.self()
	for _, u := range ch.Recipients {
		if u != nil {
			_ = h.store.SetContact(ctx, u.ID, DisplayName(u))
			h.queueAvatar(ctx, u)
		}
	}
	c := ChatFromChannel(ch, self)
	changed, err := h.store.UpsertChat(ctx, c)
	if err != nil {
		h.out.Error("", "store chat: "+err.Error())
		return
	}
	h.queueChatIcon(ctx, ch)
	if changed && announce {
		h.announceChat(ctx, ch.ID)
	}
}

func (h *Helper) announceChat(ctx context.Context, jid string) {
	if c, found, err := h.store.Chat(ctx, jid); err == nil && found {
		h.out.Emit(map[string]any{"event": "chat", "chat": c})
	}
}

// ensureChat makes sure a message's channel has a chat row, asking Discord about a channel it
// has not seen yet (the first message of a new DM). It reports whether the channel is private.
func (h *Helper) ensureChat(ctx context.Context, channelID string) (Chat, bool) {
	if c, found, err := h.store.Chat(ctx, channelID); err == nil && found {
		return c, true
	}
	dg := h.session()
	var ch *discordgo.Channel
	if dg != nil && dg.State != nil {
		ch, _ = dg.State.Channel(channelID)
	}
	if ch == nil && dg != nil {
		ch, _ = dg.Channel(channelID, discordgo.WithContext(ctx))
	}
	if ch == nil || !IsPrivate(ch.Type) {
		return Chat{}, false
	}
	h.recordChannel(ctx, ch, true)
	c, found, _ := h.store.Chat(ctx, channelID)
	return c, found
}

// storeMessage writes a message's rows. A live message that is new is announced; a backfilled
// one is counted by the caller. It returns the rows stored.
func (h *Helper) storeMessage(ctx context.Context, m *discordgo.Message, live bool, adjust ...func(*Message)) []Message {
	chat, ok := h.ensureChat(ctx, m.ChannelID)
	if !ok {
		return nil
	}
	self := h.self()
	if m.Author != nil && m.Author.ID != self {
		_ = h.store.SetContact(ctx, m.Author.ID, DisplayName(m.Author))
	}
	if m.Type == discordgo.MessageTypeChannelNameChange && strings.TrimSpace(m.Content) != "" {
		if changed, _ := h.store.UpsertChat(ctx, Chat{JID: chat.JID, Name: m.Content, IsGroup: chat.IsGroup}); changed && live {
			h.announceChat(ctx, chat.JID)
		}
	}
	rows := MessageRows(m, self)
	var stored []Message
	for _, row := range rows {
		for _, f := range adjust {
			f(&row)
		}
		isNew, err := h.store.Put(ctx, row, chat.IsGroup)
		if err != nil {
			h.out.Error("", "store message: "+err.Error())
			continue
		}
		stored = append(stored, row)
		if live && isNew {
			h.out.Emit(map[string]any{"event": "message", "message": row})
		}
	}
	// A fetched message says only whether the person's own account reacted, not who else did,
	// so a backfill keeps the person's own reactions.
	if !live {
		for _, r := range m.Reactions {
			if r != nil && r.Me && r.Emoji != nil && self != "" {
				_, _ = h.store.Put(ctx, ReactionRow(m.ChannelID, m.ID, self, self, EmojiText(*r.Emoji), millis(m.Timestamp)), chat.IsGroup)
			}
		}
	}
	h.wakeMedia()
	return stored
}

func (h *Helper) onMessageUpdate(ctx context.Context, m *discordgo.Message) {
	// An update without an edit time is Discord resolving a link preview, not the person
	// changing what they said.
	if m.EditedTimestamp == nil || !h.store.HasChat(ctx, m.ChannelID) {
		return
	}
	if _, found, _ := h.store.Get(ctx, m.ChannelID, m.ID); !found {
		h.storeMessage(ctx, m, true)
		return
	}
	if len(h.storeMessage(ctx, m, false)) > 0 {
		h.out.Emit(map[string]any{"event": "edit", "chat": m.ChannelID, "id": m.ID})
	}
}

func (h *Helper) onReactionAdd(ctx context.Context, r *discordgo.MessageReaction) {
	chat, found, err := h.store.Chat(ctx, r.ChannelID)
	if err != nil || !found {
		return
	}
	row := ReactionRow(r.ChannelID, r.MessageID, r.UserID, h.self(), EmojiText(r.Emoji), time.Now().UnixMilli())
	if prev, found, _ := h.store.Get(ctx, row.ChatJID, row.ID); found {
		row.Timestamp = prev.Timestamp
		if prev.Text == row.Text {
			return // the gateway's echo of the person's own react
		}
	}
	if _, err := h.store.Put(ctx, row, chat.IsGroup); err != nil {
		h.out.Error("", "store reaction: "+err.Error())
		return
	}
	h.emitReaction(r.ChannelID, r.MessageID, r.UserID, false)
}

func (h *Helper) emitReaction(chat, target, sender string, removed bool) {
	evt := map[string]any{"event": "reaction", "chat": chat, "target": target, "removed": removed}
	if sender != "" {
		evt["id"] = ReactionID(target, sender)
	} else {
		evt["id"] = target
	}
	h.out.Emit(evt)
}

func (h *Helper) recordReadThrough(ctx context.Context, chat, messageID string) {
	ts, err := discordgo.SnowflakeTimestamp(messageID)
	if err != nil || messageID == "" || messageID == "0" {
		return
	}
	if moved, err := h.store.SetReadThrough(ctx, chat, ts.UnixMilli()); err == nil && moved {
		c, _, _ := h.store.Chat(ctx, chat)
		h.out.Emit(map[string]any{"event": "read_state", "read_state": map[string]any{
			"chat": chat, "read_through_ms": c.ReadThrough, "marked_unread": false,
		}})
	}
}

// runBackfill fetches history. On the first login it takes the last BackfillMessages messages of
// the BackfillChannels most recent DM channels. On every later connect it fetches only what
// arrived while the helper was away, for the channels whose newest message is newer than the
// newest one stored.
func (h *Helper) runBackfill(ctx context.Context, channels []*discordgo.Channel) {
	h.backfill.Lock()
	defer h.backfill.Unlock()
	dg := h.session()
	if dg == nil {
		return
	}
	first := h.store.Meta(ctx, metaBackfilled) != "1"
	sort.SliceStable(channels, func(i, j int) bool {
		return snowflakeLess(channels[j].LastMessageID, channels[i].LastMessageID)
	})
	if len(channels) > BackfillChannels {
		channels = channels[:BackfillChannels]
	}
	fetched := 0
	for _, ch := range channels {
		if ctx.Err() != nil {
			return
		}
		if ch.LastMessageID == "" {
			continue
		}
		after := ""
		if !first {
			newest, err := h.store.NewestMessageID(ctx, ch.ID)
			if err != nil || (newest != "" && !snowflakeLess(newest, ch.LastMessageID)) {
				continue
			}
			after = newest
		}
		if fetched > 0 && h.env.BackfillPause > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(h.env.BackfillPause):
			}
		}
		fetched++
		msgs, err := dg.ChannelMessages(ch.ID, BackfillMessages, "", after, "", discordgo.WithContext(ctx))
		if err != nil {
			if isUnauthorized(err) {
				h.badCredentials("Discord no longer accepts this sign-in")
				return
			}
			h.out.Error("", fmt.Sprintf("backfill %s: %v", ch.ID, err))
			continue
		}
		count := 0
		for _, m := range msgs {
			if m != nil {
				count += len(h.storeMessage(ctx, m, false))
			}
		}
		h.out.Emit(map[string]any{"event": "backfill", "chat": ch.ID, "count": count})
	}
	if first {
		_ = h.store.SetMeta(ctx, metaBackfilled, "1")
	}
}

// snowflakeLess compares two Discord IDs as the 64-bit numbers they are.
func snowflakeLess(a, b string) bool {
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func init() {
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags)
}
