// bartleby-wa is Bartleby's WhatsApp helper: an on-device WhatsApp linked device.
//
// It is to WhatsApp what the vendored imsg is to iMessage. It speaks newline-delimited JSON on
// stdout, one event per line, and takes newline-delimited JSON commands on stdin in `serve`
// mode. It writes everything it receives into messages.sqlite, which Bartleby reads read-only,
// the way it reads chat.db.
//
// What it never does: send a read receipt (blue ticks) or a typing indicator, announce "online"
// unless the person turned on Show me as online (the `presence` command, below), or send anything
// Bartleby did not explicitly ask it to send. The delivery receipts
// WhatsApp's protocol requires for an incoming message are the only traffic it originates on its
// own.
//
// Read state is the person's own, and syncs both ways (Alex, 2026-11-07): a chat read on the
// phone is recorded here, and `mark-read` sets WhatsApp's chat-level read flag, which only the
// person's own devices see. It is an app-state change, never a receipt to the people in the chat.
//
// Spec: docs/whatsapp-spec.md.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mdp/qrterminal/v3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	_ "modernc.org/sqlite"
)

// Version is the helper's own version. Bartleby's contract test asserts the bundled binary
// reports the version build-app.sh names, the same way HelperContractTests does for imessage-cli.
const Version = "0.1.0"

// LinkedDeviceName is what the phone shows under Settings → Linked devices.
const LinkedDeviceName = "Bartleby"

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout))
}

func run(args []string, stdin *os.File, stdout *os.File) int {
	fs := flag.NewFlagSet("bartleby-wa", flag.ContinueOnError)
	dir := fs.String("dir", defaultDir(), "directory holding session.sqlite and messages.sqlite")
	limit := fs.Int("limit", 50, "rows to print for chats and messages")
	historySince, historyBackfill := addHistoryFlags(fs)
	out := NewEmitter(stdout)
	rest, err := parseInterleaved(fs, args)
	if err != nil {
		return 2
	}
	if len(rest) == 0 {
		out.Error("", "usage: bartleby-wa [--dir DIR] version|status|serve|send CHAT TEXT|mark-read CHAT|chats|messages CHAT|logout")
		return 2
	}
	verb, verbArgs := rest[0], rest[1:]
	if verb == "version" {
		out.Emit(map[string]any{"event": "version", "version": Version})
		return 0
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		out.Error("", err.Error())
		return 1
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	switch verb {
	case "chats", "messages":
		// Reads touch only messages.sqlite: no session, no network, no lock.
		return readVerb(ctx, out, *dir, verb, verbArgs, *limit)
	}

	unlock, err := lockDir(*dir)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer unlock()

	h, err := Open(ctx, *dir, HistoryLimit{SinceMS: *historySince, Backfill: *historyBackfill}, out)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer h.Close()

	switch verb {
	case "status":
		out.Emit(h.Status())
		return 0
	case "serve", "pair":
		return h.Serve(ctx, stdin)
	case "send":
		if len(verbArgs) != 2 {
			out.Error("", "usage: bartleby-wa send CHAT TEXT")
			return 2
		}
		return h.SendOnce(ctx, verbArgs[0], verbArgs[1])
	case "mark-read":
		if len(verbArgs) != 1 {
			out.Error("", "usage: bartleby-wa mark-read CHAT")
			return 2
		}
		return h.MarkReadOnce(ctx, verbArgs[0])
	case "logout":
		return h.Logout(ctx)
	}
	out.Error("", "unknown verb: "+verb)
	return 2
}

// parseInterleaved accepts flags before or after the verb ("chats --limit 10" and
// "--limit 10 chats" mean the same). Everything after a bare "--" is positional, so a message
// text that starts with a dash can still be sent.
func parseInterleaved(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return positional, nil
		}
		if args[0] == "--" {
			return append(positional, args[1:]...), nil
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
}

func defaultDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, "Library", "Application Support", "Bartleby", "WhatsApp")
}

// Helper owns one linked device: its session keys, its connection, and its message store.
type Helper struct {
	// history is the person's import cutoff; older history-sync messages are not recorded.
	history   HistoryLimit
	out       *Emitter
	container *sqlstore.Container
	device    *store.Device
	client    *whatsmeow.Client
	messages  *MessageStore
	// secrets opens secret-encrypted edits, reactions and comments; nil uses client.
	secrets secretOpener

	ready     chan struct{}
	readyOnce sync.Once
	// wantsOnline is what the last `presence` command asked for; a reconnect repeats it.
	wantsOnline atomic.Bool
	// caughtUp closes once WhatsApp has delivered what arrived while this device was offline.
	caughtUp     chan struct{}
	caughtUpOnce sync.Once
	done         chan int
	doneOnce     sync.Once
	// mediaDir holds downloaded photos; mediaWake nudges the downloader when one is queued.
	mediaDir  string
	mediaWake chan struct{}
	// onDemand receives a signal when the phone answers a backfill's history request.
	onDemand chan struct{}
	// historyAsked holds the chats fetch_media has already asked the phone about this serve, so
	// scrolling a chat never sends a second request.
	historyAsked   map[string]bool
	historyAskedMu sync.Mutex
}

func Open(ctx context.Context, dir string, history HistoryLimit, out *Emitter) (*Helper, error) {
	store.SetOSInfo(LinkedDeviceName, [3]uint32{0, 1, 0})
	store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_DESKTOP.Enum()
	// Ask the phone for a modest backlog at pairing time, not years of it.
	store.DeviceProps.RequireFullSync = proto.Bool(false)
	// The person's import choice: ask for no more days than they wanted (HistoryLimit).
	if days := history.syncDays(time.Now()); days != nil && store.DeviceProps.HistorySyncConfig != nil {
		store.DeviceProps.HistorySyncConfig.RecentSyncDaysLimit = days
		store.DeviceProps.HistorySyncConfig.FullSyncDaysLimit = days
	}

	container, err := sqlstore.New(ctx, "sqlite", sqliteDSN(filepath.Join(dir, "session.sqlite")), nil)
	if err != nil {
		return nil, fmt.Errorf("open session store: %w", err)
	}
	device, err := container.GetFirstDevice(ctx)
	if err != nil {
		_ = container.Close()
		return nil, fmt.Errorf("load device: %w", err)
	}
	messages, err := OpenMessageStore(filepath.Join(dir, "messages.sqlite"))
	if err != nil {
		_ = container.Close()
		return nil, err
	}
	h := &Helper{
		out: out, container: container, device: device, messages: messages, history: history,
		ready: make(chan struct{}), caughtUp: make(chan struct{}), done: make(chan int, 1),
		mediaDir: filepath.Join(dir, "media"), mediaWake: make(chan struct{}, 1),
		onDemand: make(chan struct{}, 1),
	}
	h.client = whatsmeow.NewClient(device, nil)
	h.client.AddEventHandler(h.handle)
	// Hydrate request evidence from the existing local session before connecting.
	if device.Contacts != nil {
		h.copyContactNames(ctx)
	}
	if device.LIDs != nil {
		h.mapStoredLIDs(ctx)
	}
	return h, nil
}

func (h *Helper) Close() {
	h.client.Disconnect()
	_ = h.messages.Close()
	_ = h.container.Close()
}

func (h *Helper) Status() map[string]any {
	status := map[string]any{"event": "status", "paired": h.device.ID != nil, "version": Version}
	if h.device.ID != nil {
		status["jid"] = h.device.ID.ToNonAD().String()
		status["push_name"] = h.device.PushName
	}
	return status
}

func (h *Helper) finish(code int) {
	h.doneOnce.Do(func() { h.done <- code })
}

// Serve pairs if needed, connects, persists everything that arrives, and runs commands from
// stdin until stdin closes (Bartleby quit) or the session ends.
func (h *Helper) Serve(ctx context.Context, stdin *os.File) int {
	if err := h.connect(ctx); err != nil {
		h.out.Error("", err.Error())
		return 1
	}
	go h.readCommands(ctx, stdin)
	go h.downloadMedia(ctx)
	go h.backfillPhotos(ctx)
	select {
	case <-ctx.Done():
		return 0
	case code := <-h.done:
		return code
	}
}

func (h *Helper) connect(ctx context.Context) error {
	if h.device.ID != nil {
		return h.client.ConnectContext(ctx)
	}
	qr, err := h.client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	if err := h.client.ConnectContext(ctx); err != nil {
		return err
	}
	go func() {
		for item := range qr {
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				h.out.Emit(map[string]any{"event": "qr", "code": item.Code, "expires_in_s": int(item.Timeout.Seconds())})
				drawQR(item.Code)
			case whatsmeow.QRChannelSuccess.Event:
				// The paired event itself comes from events.PairSuccess.
			case whatsmeow.QRChannelEventError:
				h.out.Emit(map[string]any{"event": "pair_failed", "reason": errString(item.Error)})
				h.finish(1)
			default:
				h.out.Emit(map[string]any{"event": "pair_failed", "reason": item.Event})
				h.finish(1)
			}
		}
	}()
	return nil
}

// Command is one line of stdin in serve mode.
type Command struct {
	ID   string `json:"id"`
	Cmd  string `json:"cmd"`
	Chat string `json:"chat,omitempty"`
	Text string `json:"text,omitempty"`
	// ReplyTo quotes a stored message (send, send_file). Target names the message a react, edit
	// or unsend acts on. Emoji is a reaction; empty takes the person's own reaction back.
	ReplyTo string `json:"reply_to,omitempty"`
	Target  string `json:"target,omitempty"`
	Emoji   string `json:"emoji,omitempty"`
	// Path is a file to send; Caption goes with it.
	Path    string `json:"path,omitempty"`
	Caption string `json:"caption,omitempty"`
	// IDs are the messages fetch_media asks for: the photos a chat shows without a file.
	IDs []string `json:"ids,omitempty"`
	// Available is what `presence` sets: online (true) or not (false).
	Available bool `json:"available,omitempty"`
}

func (h *Helper) readCommands(ctx context.Context, stdin *os.File) {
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
		switch cmd.Cmd {
		case "accept", "report_spam":
			h.out.Emit(h.requestCommand(ctx, cmd.ID, cmd.Cmd, cmd.Chat))
		case "send":
			h.out.Emit(h.send(ctx, cmd.ID, cmd.Chat, cmd.Text, cmd.ReplyTo))
		case "react":
			h.out.Emit(h.react(ctx, cmd.ID, cmd.Chat, cmd.Target, cmd.Emoji))
		case "edit":
			h.out.Emit(h.edit(ctx, cmd.ID, cmd.Chat, cmd.Target, cmd.Text))
		case "leave_group":
			h.out.Emit(h.leaveGroup(ctx, cmd.ID, cmd.Chat, h.client.LeaveGroup))
		case "unsend":
			h.out.Emit(h.unsend(ctx, cmd.ID, cmd.Chat, cmd.Target))
		case "send_file":
			h.out.Emit(h.sendFile(ctx, cmd.ID, cmd.Chat, cmd.Path, cmd.Caption, cmd.ReplyTo))
		case "mark-read":
			h.out.Emit(h.markRead(ctx, cmd.ID, cmd.Chat))
		case "mark-unread":
			h.out.Emit(h.markUnread(ctx, cmd.ID, cmd.Chat))
		case "fetch_media":
			h.out.Emit(h.fetchOnView(ctx, cmd.ID, cmd.Chat, cmd.IDs))
		case "presence":
			h.out.Emit(h.setPresence(ctx, cmd.ID, cmd.Available))
		case "status":
			status := h.Status()
			status["id"] = cmd.ID
			status["connected"] = h.client.IsConnected()
			h.out.Emit(status)
		case "logout":
			h.finish(h.Logout(ctx))
			return
		default:
			h.out.Emit(map[string]any{"event": "result", "id": cmd.ID, "ok": false, "error": "unknown command: " + cmd.Cmd})
		}
	}
	// stdin closed: Bartleby quit or relaunched. Disconnect cleanly so the next process starts
	// from a session that was never cut off mid-write.
	h.finish(0)
}

// SendOnce is the one-shot verb, for testing from a terminal. It refuses while a serve process
// holds the lock, because two connections with one session kick each other off.
func (h *Helper) SendOnce(ctx context.Context, chat, text string) int {
	if h.device.ID == nil {
		h.out.Error("", "not paired: run serve first and scan the code")
		return 1
	}
	if err := h.client.ConnectContext(ctx); err != nil {
		h.out.Error("", err.Error())
		return 1
	}
	select {
	case <-h.ready:
	case <-time.After(30 * time.Second):
		h.out.Error("", "timed out waiting for WhatsApp to connect")
		return 1
	}
	result := h.send(ctx, "", chat, text, "")
	h.out.Emit(result)
	if ok, _ := result["ok"].(bool); ok {
		return 0
	}
	return 1
}

// MarkReadOnce is the one-shot mark-read verb, for testing from a terminal. It also reports the
// account's read-receipt privacy setting, which decides nothing here (no receipt is sent either
// way) but is what a live test needs to know.
func (h *Helper) MarkReadOnce(ctx context.Context, chat string) int {
	if h.device.ID == nil {
		h.out.Error("", "not paired: run serve first and scan the code")
		return 1
	}
	if err := h.client.ConnectContext(ctx); err != nil {
		h.out.Error("", err.Error())
		return 1
	}
	select {
	case <-h.ready:
	case <-time.After(30 * time.Second):
		h.out.Error("", "timed out waiting for WhatsApp to connect")
		return 1
	}
	// A session that was offline has backlog to receive first; marking before it lands would
	// mark read only through an older message.
	select {
	case <-h.caughtUp:
	case <-time.After(20 * time.Second):
	}
	result := h.markRead(ctx, "", chat)
	result["read_receipts_privacy"] = string(h.client.GetPrivacySettings(ctx).ReadReceipts)
	h.out.Emit(result)
	// Give the app-state patch a moment to be acknowledged before the connection closes.
	time.Sleep(2 * time.Second)
	if ok, _ := result["ok"].(bool); ok {
		return 0
	}
	return 1
}

// markRead sets WhatsApp's chat-level read flag through the chat's newest stored message. It is
// an app-state mutation that syncs to the person's own devices; it is not a read receipt, and the
// people in the chat see nothing.
func (h *Helper) markRead(ctx context.Context, id, chat string) map[string]any {
	result := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		result["error"] = err.Error()
		return result
	}
	latest, found, err := h.messages.LatestMessage(ctx, to.String())
	if err != nil {
		result["error"] = err.Error()
		return result
	}
	if !found {
		result["error"] = "no messages stored for this chat"
		return result
	}
	key := &waCommon.MessageKey{
		RemoteJID: proto.String(to.String()), FromMe: proto.Bool(latest.FromMe), ID: proto.String(latest.ID),
	}
	if to.Server == types.GroupServer && !latest.FromMe && latest.SenderJID != "" {
		key.Participant = proto.String(latest.SenderJID)
	}
	patch := appstate.BuildMarkChatAsRead(to, true, time.UnixMilli(latest.Timestamp), key)
	if err := h.client.SendAppState(ctx, patch); err != nil {
		result["error"] = err.Error()
		return result
	}
	state, err := h.messages.MarkRead(ctx, to.String(), latest.Timestamp)
	if err != nil {
		h.out.Error(id, "marked read, but not stored: "+err.Error())
	}
	result["ok"] = true
	result["chat"] = to.String()
	result["read_state"] = state
	return result
}

// recordRead stores a read that happened on another of the person's devices and tells Bartleby.
func (h *Helper) recordRead(ctx context.Context, chat string, through int64) {
	state, err := h.messages.MarkRead(ctx, chat, through)
	if err != nil {
		h.out.Error("", "store read state: "+err.Error())
		return
	}
	h.out.Emit(map[string]any{"event": "read_state", "read_state": state})
}

func (h *Helper) Logout(ctx context.Context) int {
	if h.device.ID == nil {
		h.out.Emit(map[string]any{"event": "logged_out", "reason": "not paired"})
		return 0
	}
	if !h.client.IsConnected() {
		if err := h.client.ConnectContext(ctx); err != nil {
			h.out.Error("", err.Error())
			return 1
		}
	}
	if err := h.client.Logout(ctx); err != nil {
		h.out.Error("", err.Error())
		return 1
	}
	h.out.Emit(map[string]any{"event": "logged_out", "reason": "requested"})
	return 0
}

func (h *Helper) ownJID() string {
	if h.device.ID == nil {
		return ""
	}
	return h.device.ID.ToNonAD().String()
}

func (h *Helper) handle(raw any) {
	ctx := context.Background()
	switch evt := raw.(type) {
	case *events.PairSuccess:
		h.out.Emit(map[string]any{"event": "paired", "jid": evt.ID.ToNonAD().String(), "platform": evt.Platform})
	case *events.Connected:
		h.readyOnce.Do(func() { close(h.ready) })
		h.out.Emit(map[string]any{"event": "connected", "jid": h.ownJID()})
		go h.syncNames(ctx)
		// A new connection starts offline; say online again only if the person asked for it.
		if h.wantsOnline.Load() {
			go func() { _ = h.client.SendPresence(ctx, types.PresenceAvailable) }()
		}
	case *events.OfflineSyncCompleted:
		h.caughtUpOnce.Do(func() { close(h.caughtUp) })
		h.out.Emit(map[string]any{"event": "caught_up", "count": evt.Count})
	case *events.Disconnected:
		h.out.Emit(map[string]any{"event": "disconnected"})
	case *events.KeepAliveTimeout:
		h.out.Emit(map[string]any{"event": "keepalive_timeout", "errors": evt.ErrorCount})
	case *events.LoggedOut:
		h.out.Emit(map[string]any{"event": "logged_out", "reason": fmt.Sprint(evt.Reason)})
		h.finish(3)
	case *events.StreamReplaced:
		h.out.Emit(map[string]any{"event": "stream_replaced"})
		h.finish(4)
	case *events.TemporaryBan:
		h.out.Emit(map[string]any{"event": "temporary_ban", "reason": evt.String()})
		h.finish(5)
	case *events.ClientOutdated:
		h.out.Emit(map[string]any{"event": "client_outdated"})
		h.finish(6)
	case *events.Contact:
		if err := h.messages.SetAddressBookName(ctx, evt.JID.ToNonAD().String(), hasAddressBookName(evt.Action.GetFullName(), evt.Action.GetFirstName())); err != nil {
			h.out.Error("", err.Error())
		}
		h.out.Emit(map[string]any{"event": "names"})
	case *events.PushName:
		h.rememberLID(ctx, evt.JID, evt.JIDAlt)
		_ = h.messages.SetPushName(ctx, evt.JID.ToNonAD().String(), evt.NewPushName)
		if !evt.JIDAlt.IsEmpty() {
			_ = h.messages.SetPushName(ctx, evt.JIDAlt.ToNonAD().String(), evt.NewPushName)
		}
	case *events.Message:
		if !evt.Info.IsFromMe {
			_ = h.messages.SetPushName(ctx, evt.Info.Sender.ToNonAD().String(), evt.Info.PushName)
			if !evt.Info.SenderAlt.IsEmpty() {
				_ = h.messages.SetPushName(ctx, evt.Info.SenderAlt.ToNonAD().String(), evt.Info.PushName)
			}
		}
		if m, changed, _ := h.record(ctx, evt); changed {
			h.out.Emit(map[string]any{"event": "message", "message": m})
		}
	case *events.ChatPresence:
		// Someone typing, or stopping. Passed to Bartleby, stored nowhere. Receiving these asks
		// nothing of WhatsApp: the helper still never sends presence, typing or "online". The
		// person's own typing from their phone is dropped.
		if evt.IsFromMe {
			return
		}
		typing := evt.State == types.ChatPresenceComposing
		kind := "text"
		if evt.Media == types.ChatPresenceMediaAudio {
			kind = "recording"
		}
		timeout := int64(0)
		if typing {
			// WhatsApp sends "paused" when they stop; this bounds a "paused" that never arrives.
			timeout = 15000
		}
		h.out.Emit(map[string]any{
			"event": "typing", "chat": h.messages.ChatFor(ctx, evt.Chat.ToNonAD().String()), "sender": evt.Sender.ToNonAD().String(),
			"typing": typing, "timeout_ms": timeout, "kind": kind,
		})
	case *events.HistorySync:
		h.recordHistory(ctx, evt)
		if evt.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			select {
			case h.onDemand <- struct{}{}:
			default:
			}
		}
	case *events.JoinedGroup:
		// JoinedGroup carries no event time. A replay cannot by itself clear a leave.
		// For a previously left group, check current membership with the account.
		if _, left, _ := h.messages.groupMembership(ctx, evt.JID.ToNonAD().String()); left {
			go h.syncNames(ctx)
		}
		h.recordGroup(ctx, &evt.GroupInfo)
		h.out.Emit(map[string]any{"event": "names"})
	case *events.GroupInfo:
		if evt.Name != nil {
			_ = h.messages.SetChatName(ctx, evt.JID.ToNonAD().String(), evt.Name.Name, true)
			h.out.Emit(map[string]any{"event": "names"})
		}
	case *events.Picture:
		// WhatsApp says a picture changed. Only a group's is kept here.
		if evt.JID.Server == types.GroupServer {
			go func() {
				if h.syncGroupAvatar(ctx, evt.JID) {
					h.out.Emit(map[string]any{"event": "names"})
				}
			}()
		}
	case *events.MediaRetry:
		h.mediaRetried(ctx, evt)
	case *events.MarkChatAsRead:
		chat := h.messages.ChatFor(ctx, evt.JID.ToNonAD().String())
		if evt.Action.GetRead() {
			through := evt.Action.GetMessageRange().GetLastMessageTimestamp() * 1000
			if through == 0 {
				through = millis(evt.Timestamp)
			}
			h.recordRead(ctx, chat, through)
		} else if state, err := h.messages.MarkUnread(ctx, chat); err == nil {
			h.out.Emit(map[string]any{"event": "read_state", "read_state": state})
		}
	case *events.Receipt:
		// A read receipt from the person's own account means they read these messages on
		// another of their devices.
		if evt.IsFromMe && (evt.Type == types.ReceiptTypeRead || evt.Type == types.ReceiptTypeReadSelf) {
			chat := h.messages.ChatFor(ctx, evt.Chat.ToNonAD().String())
			through := int64(0)
			for _, id := range evt.MessageIDs {
				if t, ok := h.messages.MessageTime(ctx, chat, id); ok && t > through {
					through = t
				}
			}
			if through == 0 {
				through = millis(evt.Timestamp)
			}
			h.recordRead(ctx, chat, through)
			return
		}
		if evt.Type == types.ReceiptTypeDelivered || evt.Type == types.ReceiptTypeRead {
			ids := make([]string, len(evt.MessageIDs))
			copy(ids, evt.MessageIDs)
			h.out.Emit(map[string]any{
				"event": "receipt", "chat": evt.Chat.String(), "ids": ids,
				"type": receiptName(evt.Type), "timestamp_ms": millis(evt.Timestamp),
			})
		}
	}
}

// syncNames runs once a connection is up. It fills in what a chat list needs to name things
// without showing an address: every group's own name (a group that has only had live messages
// since pairing has none until this runs), the phone numbers behind the privacy IDs ("…@lid")
// WhatsApp now uses for group members, and the names whatsmeow already knows. It reads; it sends
// nothing to anyone in a chat.
func (h *Helper) syncNames(ctx context.Context) {
	h.copyContactNames(ctx)
	snapshotAt := time.Now()
	if groups, err := h.client.GetJoinedGroups(ctx); err != nil {
		h.out.Error("", "read group names: "+err.Error())
	} else {
		for _, g := range groups {
			if _, err := h.messages.recordGroupJoin(ctx, g.JID.ToNonAD().String(), snapshotAt); err != nil {
				h.out.Error("", "record group membership: "+err.Error())
			}
			h.recordGroup(ctx, g)
		}
		h.mapStoredLIDs(ctx)
		h.out.Emit(map[string]any{"event": "names"})
		// Pictures last: the names are on screen before the first one is asked for.
		h.syncGroupAvatars(ctx, groups)
		return
	}
	h.mapStoredLIDs(ctx)
	h.out.Emit(map[string]any{"event": "names"})
}

// recordGroup stores a group's name and the phone number behind each member's privacy ID.
func (h *Helper) recordGroup(ctx context.Context, g *types.GroupInfo) {
	if g == nil {
		return
	}
	_ = h.messages.SetChatName(ctx, g.JID.ToNonAD().String(), g.Name, true)
	for _, p := range g.Participants {
		h.rememberLID(ctx, p.LID, p.PhoneNumber)
		h.rememberLID(ctx, p.JID, p.PhoneNumber)
	}
}

// rememberLID records a privacy ID and the phone number it stands for, whichever order the two
// arrive in. A pair that isn't one of each is ignored.
func (h *Helper) rememberLID(ctx context.Context, a, b types.JID) {
	if a.IsEmpty() || b.IsEmpty() {
		return
	}
	if a.Server == types.DefaultUserServer && b.Server == types.HiddenUserServer {
		a, b = b, a
	}
	if a.Server != types.HiddenUserServer || b.Server != types.DefaultUserServer {
		return
	}
	_ = h.messages.PutLID(ctx, a.ToNonAD().String(), b.ToNonAD().String())
}

// mapStoredLIDs asks whatsmeow's own map for every privacy ID the store holds without a number.
func (h *Helper) mapStoredLIDs(ctx context.Context) {
	lids, err := h.messages.UnmappedLIDs(ctx)
	if err != nil {
		return
	}
	for _, raw := range lids {
		lid, err := types.ParseJID(raw)
		if err != nil {
			continue
		}
		if pn, err := h.device.LIDs.GetPNForLID(ctx, lid); err == nil && !pn.IsEmpty() {
			h.rememberLID(ctx, lid, pn)
		}
	}
}

// copyContactNames copies the names whatsmeow already knows (the phone's address-book name,
// else the person's own WhatsApp name) into messages.sqlite, so a one-to-one chat has a name
// even when the history sync carried none for it.
func (h *Helper) copyContactNames(ctx context.Context) {
	contacts, err := h.device.Contacts.GetAllContacts(ctx)
	if err != nil {
		h.out.Error("", "read contact names: "+err.Error())
		return
	}
	for jid, c := range contacts {
		if err := h.messages.SetAddressBookName(ctx, jid.ToNonAD().String(), hasAddressBookName(c.FullName, c.FirstName)); err != nil {
			h.out.Error("", "store address-book name: "+err.Error())
			return
		}
		name := c.FullName
		if name == "" {
			name = c.PushName
		}
		_ = h.messages.SetPushName(ctx, jid.ToNonAD().String(), name)
	}
}

// record stores a live or replayed message. It reports whether the row changed (a new message,
// an edit or a deletion), which is what the live stream announces, and whether it was new, which
// is what a history sync counts.
func (h *Helper) record(ctx context.Context, evt *events.Message) (m Message, changed, isNew bool) {
	content, id := evt.Message, evt.Info.ID
	h.rememberLID(ctx, evt.Info.Sender, evt.Info.SenderAlt)
	chat := h.messages.ChatFor(ctx, evt.Info.Chat.ToNonAD().String())
	if h.device != nil && h.device.Contacts != nil && !evt.Info.IsGroup && !evt.Info.IsFromMe {
		if c, err := h.device.Contacts.GetContact(ctx, evt.Info.Chat.ToNonAD()); err == nil {
			_ = h.messages.SetAddressBookName(ctx, chat, hasAddressBookName(c.FullName, c.FirstName))
		}
	}
	at := millis(evt.Info.Timestamp)
	content, ok := h.openSecret(ctx, evt)
	if !ok {
		return Message{}, false, false
	}
	if p := content.GetProtocolMessage(); p != nil {
		switch p.GetType() {
		case waE2E.ProtocolMessage_MESSAGE_EDIT:
			if p.GetEditedMessage() == nil {
				return Message{}, false, false
			}
			// A live edit names the original. Store the new text over the original row and stamp
			// the edit; the row keeps its own timestamp, so an edit never moves a message.
			content, id = UnwrapContent(p.GetEditedMessage()), p.GetKey().GetID()
			kind, text, ok := Summarize(content)
			if !ok || id == "" {
				return Message{}, false, false
			}
			if p.GetTimestampMS() > 0 {
				at = p.GetTimestampMS()
			}
			if found, err := h.messages.Edit(ctx, chat, id, text, at); err != nil {
				h.out.Error("", "store edit: "+err.Error())
				return Message{}, false, false
			} else if found {
				stored, _, _ := h.messages.Get(ctx, chat, id)
				return stored, true, false
			}
			// The original never reached this Mac: keep the edited text under its ID.
			m = Message{
				ChatJID: chat, ID: id, SenderJID: evt.Info.Sender.ToNonAD().String(), FromMe: evt.Info.IsFromMe,
				Timestamp: millis(evt.Info.Timestamp), Kind: kind, Text: text, PushName: evt.Info.PushName,
				EditedAt: at, ReplyTo: QuotedID(content),
			}
			isNew, err := h.messages.Put(ctx, m, evt.Info.IsGroup)
			if err != nil {
				h.out.Error("", "store message: "+err.Error())
				return m, false, false
			}
			return m, true, isNew
		case waE2E.ProtocolMessage_REVOKE:
			// "Delete for everyone", by its sender or a group admin. The row stays, emptied.
			target := p.GetKey().GetID()
			if target == "" {
				return Message{}, false, false
			}
			found, err := h.messages.Delete(ctx, chat, target, at)
			if err != nil {
				h.out.Error("", "store deletion: "+err.Error())
				return Message{}, false, false
			}
			if !found {
				return Message{}, false, false
			}
			stored, _, _ := h.messages.Get(ctx, chat, target)
			return stored, true, false
		}
	}
	content = UnwrapContent(content)
	kind, text, ok := Summarize(content)
	if evt.IsViewOnce {
		kind, text, ok = "view_once", viewOnceSummary(content), true
	}
	if evt.IsEdit && content.GetProtocolMessage() == nil {
		// whatsmeow already unwrapped editedMessage. Its event ID is the original ID.
		if ok && id != "" {
			found, err := h.messages.Edit(ctx, chat, id, text, at)
			if err != nil {
				h.out.Error("", "store edit: "+err.Error())
				return Message{}, false, false
			}
			if found {
				stored, _, _ := h.messages.Get(ctx, chat, id)
				return stored, true, false
			}
		}
		return Message{}, false, false
	}
	if !ok || id == "" {
		return Message{}, false, false
	}
	m = Message{
		ChatJID: chat, ID: id,
		SenderJID: evt.Info.Sender.ToNonAD().String(), FromMe: evt.Info.IsFromMe,
		Timestamp: at, Kind: kind, Text: text, PushName: evt.Info.PushName,
		TargetID: ReactionTarget(content), ReplyTo: QuotedID(content),
	}
	isNew, err := h.messages.Put(ctx, m, evt.Info.IsGroup)
	if err != nil {
		h.out.Error("", "store message: "+err.Error())
		return m, false, false
	}
	if kind != "view_once" {
		h.keepMedia(ctx, m, content)
	}
	return m, isNew, isNew
}

func (h *Helper) recordHistory(ctx context.Context, evt *events.HistorySync) {
	conversations, stored := 0, 0
	for _, p := range evt.Data.GetPushnames() {
		if jid, err := types.ParseJID(p.GetID()); err == nil {
			_ = h.messages.SetPushName(ctx, jid.ToNonAD().String(), p.GetPushname())
		}
	}
	for _, conv := range evt.Data.GetConversations() {
		chat, err := types.ParseJID(conv.GetID())
		if err != nil {
			continue
		}
		conversations++
		_ = h.messages.SetChatName(ctx, h.messages.ChatFor(ctx, chat.ToNonAD().String()), conv.GetName(), chat.Server == types.GroupServer)
		for _, hm := range conv.GetMessages() {
			parsed, err := h.client.ParseWebMessage(chat, hm.GetMessage())
			if err != nil {
				continue
			}
			if !h.history.keeps(parsed.Info.Timestamp.UnixMilli()) {
				continue
			}
			if _, _, isNew := h.record(ctx, parsed); isNew {
				stored++
			}
		}
		// The phone says how many messages the person hasn't read. Zero means the chat is read
		// through its newest message; "Mark as unread" keeps it unread regardless.
		jid := h.messages.ChatFor(ctx, chat.ToNonAD().String())
		if evt.Data.GetSyncType() == waHistorySync.HistorySync_ON_DEMAND {
			// A backfill's answer is old messages, not the chat's state now: it carries no
			// unread count, and reading one as zero would mark the chat read.
			continue
		}
		if conv.GetMarkedAsUnread() {
			_, _ = h.messages.MarkUnread(ctx, jid)
		} else if conv.GetUnreadCount() == 0 {
			if latest, found, err := h.messages.LatestMessage(ctx, jid); err == nil && found {
				_, _ = h.messages.MarkRead(ctx, jid, latest.Timestamp)
			}
		}
	}
	h.mapStoredLIDs(ctx)
	h.out.Emit(map[string]any{
		"event": "history_sync", "sync_type": evt.Data.GetSyncType().String(),
		"conversations": conversations, "new_messages": stored, "progress": evt.Data.GetProgress(),
	})
}

func readVerb(ctx context.Context, out *Emitter, dir, verb string, args []string, limit int) int {
	messages, err := OpenMessageStore(filepath.Join(dir, "messages.sqlite"))
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	defer messages.Close()
	if verb == "chats" {
		chats, err := messages.Chats(ctx, limit)
		if err != nil {
			out.Error("", err.Error())
			return 1
		}
		for _, c := range chats {
			out.Emit(map[string]any{"event": "chat", "chat": c})
		}
		return 0
	}
	if len(args) != 1 {
		out.Error("", "usage: bartleby-wa messages CHAT")
		return 2
	}
	chat, err := ParseChat(args[0])
	if err != nil {
		out.Error("", err.Error())
		return 2
	}
	rows, err := messages.Messages(ctx, chat.String(), limit)
	if err != nil {
		out.Error("", err.Error())
		return 1
	}
	for _, m := range rows {
		out.Emit(map[string]any{"event": "message", "message": m})
	}
	return 0
}

// ParseChat accepts a full JID ("15125550100@s.whatsapp.net", "1203…@g.us") or a phone number
// in any common format ("+1 (512) 555-0100"), which becomes a one-to-one chat.
func ParseChat(chat string) (types.JID, error) {
	chat = strings.TrimSpace(chat)
	if chat == "" {
		return types.JID{}, errors.New("no chat given")
	}
	if strings.Contains(chat, "@") {
		jid, err := types.ParseJID(chat)
		if err != nil {
			return types.JID{}, fmt.Errorf("not a WhatsApp chat: %q", chat)
		}
		return jid.ToNonAD(), nil
	}
	var digits strings.Builder
	for _, r := range chat {
		switch {
		case r >= '0' && r <= '9':
			digits.WriteRune(r)
		case r == '+' || r == ' ' || r == '-' || r == '(' || r == ')' || r == '.':
		default:
			return types.JID{}, fmt.Errorf("not a phone number: %q", chat)
		}
	}
	if n := digits.Len(); n < 7 || n > 15 {
		return types.JID{}, fmt.Errorf("not a phone number: %q", chat)
	}
	return types.NewJID(digits.String(), types.DefaultUserServer), nil
}

func receiptName(t types.ReceiptType) string {
	if t == types.ReceiptTypeRead {
		return "read"
	}
	return "delivered"
}

// drawQR prints the pairing code as a scannable QR on stderr, but only when stderr is a
// terminal, so a person testing from Terminal can scan it directly. Bartleby reads stdout
// and renders its own.
func drawQR(code string) {
	if info, err := os.Stderr.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		qrterminal.GenerateHalfBlock(code, qrterminal.L, os.Stderr)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Emitter writes one JSON object per line. Event handlers run on whatsmeow's goroutines, so
// every write takes the lock.
type Emitter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func NewEmitter(f *os.File) *Emitter {
	enc := json.NewEncoder(f)
	enc.SetEscapeHTML(false)
	return &Emitter{enc: enc}
}

func (e *Emitter) Emit(v any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	_ = e.enc.Encode(v)
}

func (e *Emitter) Error(id, message string) {
	e.Emit(map[string]any{"event": "error", "id": id, "error": message})
}

// lockDir makes sure only one process holds a session at a time. A second connection with the
// same keys makes WhatsApp drop the first ("stream replaced").
func lockDir(dir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errors.New("another WhatsApp helper is already running for this account")
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// setPresence is Settings → Networks → WhatsApp → Show me as online (Alex, 2026-12-01). WhatsApp
// sends typing only to a device that says it is online, so this is the price of typing dots, and
// the person chooses it. Bartleby asks for available only while it is the front app and the
// switch is on, and for unavailable otherwise. Off, this is never sent and the helper stays as it
// always was: never online.
func (h *Helper) setPresence(ctx context.Context, id string, available bool) map[string]any {
	h.wantsOnline.Store(available)
	if h.client == nil || !h.client.IsConnected() {
		// Remembered; sent when the connection comes up.
		return map[string]any{"event": "result", "id": id, "ok": true}
	}
	state := types.PresenceUnavailable
	if available {
		state = types.PresenceAvailable
	}
	if err := h.client.SendPresence(ctx, state); err != nil {
		return map[string]any{"event": "result", "id": id, "ok": false, "error": err.Error()}
	}
	return map[string]any{"event": "result", "id": id, "ok": true}
}

func (h *Helper) leaveGroup(ctx context.Context, id, chat string, leave func(context.Context, types.JID) error) map[string]any {
	r := map[string]any{"event": "result", "id": id, "ok": false}
	jid, err := types.ParseJID(chat)
	if err != nil || jid.Server != types.GroupServer || jid.User == "" || jid.ToNonAD().String() != chat {
		r["error"] = "not a WhatsApp group"
		return r
	}
	group, left, err := h.messages.groupMembership(ctx, chat)
	if err != nil || !group {
		r["error"] = "not a stored group on this account"
		return r
	}
	if !left {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if err := leave(ctx, jid); err != nil {
			r["error"] = err.Error()
			return r
		}
		if err := h.messages.recordGroupLeave(context.WithoutCancel(ctx), chat, time.Now()); err != nil {
			r["error"] = "Left group, but couldn't save the membership change: " + err.Error()
			return r
		}
	}
	r["ok"], r["chat"] = true, chat
	return r
}
