package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
	"maunium.net/go/mautrix/bridgev2/commands"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/status"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

// Backfill bounds (docs/network-bridge-spec.md): what the helper fetches unprompted.
const (
	BackfillMessagesPerChat = 50
	BackfillChats           = 200
)

// SendTimeout is how long a command waits for the network to answer before reporting failure.
var SendTimeout = 2 * time.Minute

// errStoreMismatch is the two-database rule: bridge.db remembers what it already bridged, so a
// bridge.db without its messages.sqlite would never bring that history back, and a
// messages.sqlite without its bridge.db would be orphaned rows the network can no longer touch.
var errStoreMismatch = errors.New("exactly one of bridge.db and messages.sqlite exists; refusing to start so history is not lost (log out to reset)")

// Helper owns one network account: bridgev2 with its connector, the adapter that stands in for
// Matrix, and messages.sqlite.
type Helper struct {
	network     *Network
	dir         string
	out         *Emitter
	store       *MessageStore
	adapter     *Adapter
	br          *bridgev2.Bridge
	conn        bridgev2.NetworkConnector
	bridgeDB    *sql.DB
	user        *bridgev2.User
	unavailable string
	started     bool

	loginMu     sync.Mutex
	loginProc   bridgev2.LoginProcess
	loginStep   *bridgev2.LoginStep
	loginCtx    context.Context
	loginCancel context.CancelFunc
	wipe        bool // logout asked for both databases to go

	connected  atomic.Bool
	loggingOut atomic.Bool
	done       chan int
	doneOnce   sync.Once
}

// storeFiles reports which of the two databases exist.
func storeFiles(dir string) (bridgeDB, messages bool) {
	_, err1 := os.Stat(filepath.Join(dir, "bridge.db"))
	_, err2 := os.Stat(filepath.Join(dir, "messages.sqlite"))
	return err1 == nil, err2 == nil
}

func checkStores(dir string) error {
	b, m := storeFiles(dir)
	if b != m {
		return errStoreMismatch
	}
	return nil
}

func bridgeConfig(history HistoryLimit) *bridgeconfig.BridgeConfig {
	return &bridgeconfig.BridgeConfig{
		// No message Bartleby sends can be mistaken for a bridge command.
		CommandPrefix:                 commandPrefix,
		PersonalFilteringSpaces:       false,
		PrivateChatPortalMeta:         true,
		BridgeMatrixLeave:             true,
		BridgeNotices:                 false,
		BridgeStatusNotices:           "none",
		PortalEventBuffer:             64,
		UnknownErrorMaxAutoReconnects: 10,
		TagOnlyOnCreate:               true,
		MuteOnlyOnCreate:              false,
		PhoneNumbersInProfile:         true,
		PortalCreateFilter:            bridgeconfig.PortalCreateFilter{Mode: bridgeconfig.PortalCreateFilterModeDeny},
		Permissions: bridgeconfig.PermissionConfig{
			string(localUserMXID): &adminPermissions,
		},
		Backfill: history.backfillConfig(),
	}
}

var adminPermissions = bridgeconfig.PermissionLevelAdmin

// commandPrefix can never begin a message Bartleby sends: sendContent refuses one that does. Bartleby
// has no management room, so nothing reaches bridgev2's command processor.
const commandPrefix = "\x00bartleby-no-commands"

// newCommands is bridgev2's own command processor, never invoked. It is not a no-op stub
// because the Telegram, Signal and Meta connectors type-assert *commands.Processor in Init to add
// their handlers, and panic on anything else.
func newCommands(br *bridgev2.Bridge) bridgev2.CommandProcessor { return commands.NewProcessor(br) }

// Open makes the bridge for one network directory. It does not connect to anything.
func Open(ctx context.Context, n *Network, dir string, secrets Secrets, history HistoryLimit, out *Emitter, log zerolog.Logger) (*Helper, error) {
	if err := checkStores(dir); err != nil {
		return nil, err
	}
	conn := n.New()
	unavailable, err := configureConnector(n, conn, secrets)
	if err != nil {
		return nil, err
	}
	rawDB, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "bridge.db")))
	if err != nil {
		return nil, fmt.Errorf("open bridge.db: %w", err)
	}
	rawDB.SetMaxOpenConns(5)
	db, err := dbutil.NewWithDB(rawDB, "sqlite3")
	if err != nil {
		_ = rawDB.Close()
		return nil, err
	}
	store, err := OpenMessageStore(filepath.Join(dir, "messages.sqlite"), n.Name)
	if err != nil {
		_ = rawDB.Close()
		return nil, err
	}
	store.SetHistorySince(history.SinceMS)
	h := &Helper{
		network: n, dir: dir, out: out, store: store, conn: conn, bridgeDB: rawDB,
		unavailable: unavailable, done: make(chan int, 1),
	}
	h.adapter = NewAdapter(dir, store, out)
	h.adapter.onBridgeState = h.onBridgeState
	h.br = bridgev2.NewBridge(networkid.BridgeID("bartleby-"+n.Name), db, log, bridgeConfig(history), h.adapter,
		privateNetwork{conn}, newCommands)
	// After NewBridge, which runs the connector's Init: Instagram's setter writes into a message
	// converter Init makes, and panics before it. mautrix's own Matrix connector calls it at the
	// same point, from Start.
	if sizer, ok := conn.(bridgev2.MaxFileSizeingNetwork); ok {
		sizer.SetMaxFileSize(MaxMediaBytes)
	}
	if unavailable != "" {
		// Without its secrets the connector cannot work; the databases are made so the
		// two-database rule holds, and nothing else starts.
		if err := h.br.DB.Upgrade(ctx); err != nil {
			h.Close()
			return nil, err
		}
		return h, nil
	}
	if err := h.br.StartConnectors(ctx); err != nil {
		h.Close()
		return nil, err
	}
	h.started = true
	if err := h.adapter.syncRequestSnapshot(ctx); err != nil {
		h.Close()
		return nil, err
	}
	if err := h.adapter.syncLabels(ctx); err != nil {
		h.Close()
		return nil, err
	}

	h.user, err = h.br.GetUserByMXID(ctx, localUserMXID)
	if err != nil {
		h.Close()
		return nil, err
	}
	return h, nil
}

func (h *Helper) Close() {
	if h.started {
		h.br.StopWithTimeout(5 * time.Second)
	}
	_ = h.store.Close()
	_ = h.bridgeDB.Close()
}

func (h *Helper) finish(code int) {
	h.doneOnce.Do(func() { h.done <- code })
}

func (h *Helper) login() *bridgev2.UserLogin {
	if h.user == nil {
		return nil
	}
	return h.user.GetDefaultLogin()
}

func (h *Helper) Status() map[string]any {
	st := map[string]any{"event": "status", "network": h.network.Name, "version": Version, "logged_in": false}
	if h.unavailable != "" {
		st["login_unavailable"] = h.unavailable
	}
	if l := h.login(); l != nil {
		st["logged_in"] = true
		st["remote_id"] = string(l.ID)
		st["remote_name"] = l.RemoteName
	}
	return st
}

func (h *Helper) loginFlows() map[string]any {
	flows := []map[string]string{}
	for _, f := range h.network.offeredFlows(h.br.Network.GetLoginFlows()) {
		flows = append(flows, map[string]string{"id": f.ID, "name": f.Name, "description": f.Description})
	}
	ev := map[string]any{"event": "login_flows", "flows": flows}
	if h.unavailable != "" {
		ev["flows"] = []map[string]string{}
		ev["unavailable"] = h.unavailable
	}
	return ev
}

func (h *Helper) onBridgeState(s *status.BridgeState) {
	ev := map[string]any{"event": "bridge_state", "state_event": string(s.StateEvent)}
	if s.Error != "" {
		ev["error"] = string(s.Error)
	}
	if s.Message != "" {
		ev["message"] = s.Message
	}
	if s.Reason != "" {
		ev["reason"] = s.Reason
	}
	if s.RemoteID != "" {
		ev["remote_id"] = string(s.RemoteID)
		ev["remote_name"] = s.RemoteName
	}
	h.out.Emit(ev)
	switch s.StateEvent {
	case status.StateConnected, status.StateBackfilling:
		if !h.connected.Swap(true) {
			h.out.Emit(map[string]any{"event": "connected", "remote_id": string(s.RemoteID), "remote_name": s.RemoteName})
		}
	case status.StateTransientDisconnect, status.StateUnknownError, status.StateBadCredentials, status.StateConnecting:
		if h.connected.Swap(false) {
			h.out.Emit(map[string]any{"event": "disconnected", "state_event": string(s.StateEvent)})
		}
	case status.StateLoggedOut:
		h.connected.Store(false)
		if !h.loggingOut.Load() {
			h.out.Emit(map[string]any{"event": "logged_out", "reason": firstNonEmpty(s.Reason, string(s.Error), "logged out")})
			h.finish(3)
		}
	}
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// Serve connects, stores what arrives, and runs commands from stdin until stdin closes.
func (h *Helper) Serve(ctx context.Context, stdin io.Reader) int {
	if h.started {
		if err := h.br.StartLogins(ctx); err != nil {
			h.out.Error("", err.Error())
			return 1
		}
	}
	if h.login() == nil {
		h.out.Emit(h.loginFlows())
	}
	go h.readCommands(ctx, stdin)
	select {
	case <-ctx.Done():
		return 0
	case code := <-h.done:
		return code
	}
}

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
	Emoji   string            `json:"emoji,omitempty"`
	Path    string            `json:"path,omitempty"`
	Caption string            `json:"caption,omitempty"`
}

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
			h.finish(h.Logout(ctx, cmd.ID))
			return
		}
		// Each command runs on its own, so a slow send never holds up a login step.
		go h.out.Emit(h.run(ctx, cmd))
	}
	h.finish(0)
}

func result(id string, ok bool) map[string]any {
	return map[string]any{"event": "result", "id": id, "ok": ok}
}

func failure(id, msg string) map[string]any {
	r := result(id, false)
	r["error"] = msg
	return r
}

const errUnsupported = "unsupported"

func (h *Helper) run(ctx context.Context, cmd Command) map[string]any {
	ctx = h.br.Log.WithContext(ctx)
	switch cmd.Cmd {
	case "status":
		st := h.Status()
		st["id"] = cmd.ID
		st["connected"] = h.connected.Load()
		return st
	case "login_start":
		return h.loginStart(ctx, cmd)
	case "login_submit":
		return h.loginSubmit(ctx, cmd)
	case "login_cancel":
		h.cancelLogin()
		return result(cmd.ID, true)
	case "gallery":
		return h.gallery(ctx, cmd)
	case "send", "send_file", "react", "edit", "unsend", "mark_read", "mark_unread", "accept", "report_spam", "leave_group":
		if h.unavailable != "" {
			return failure(cmd.ID, "login unavailable: "+h.unavailable)
		}
		login := h.login()
		if login == nil {
			return failure(cmd.ID, "not logged in")
		}
		portal, err := h.portalFor(ctx, login, cmd.Chat)
		if err != nil {
			return failure(cmd.ID, err.Error())
		}
		switch cmd.Cmd {
		case "accept":
			return h.acceptRequest(ctx, login, portal, cmd)
		case "report_spam":
			return h.reportSpam(ctx, login, portal, cmd)
		case "leave_group":
			return h.leaveGroup(ctx, login, portal, cmd)
		case "send":
			return h.send(ctx, login, portal, cmd)
		case "send_file":
			return h.sendFile(ctx, login, portal, cmd)
		case "react":
			return h.react(ctx, login, portal, cmd)
		case "edit":
			return h.edit(ctx, login, portal, cmd)
		case "unsend":
			return h.unsend(ctx, login, portal, cmd)
		case "mark_read":
			return h.markRead(ctx, login, portal, cmd)
		case "mark_unread":
			return h.markUnread(ctx, login, portal, cmd)
		}
	}
	return failure(cmd.ID, "unknown command: "+cmd.Cmd)
}

// Login.

func (h *Helper) cancelLogin() {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()
	h.clearLoginLocked(true)
}

func (h *Helper) clearLoginLocked(cancel bool) {
	if h.loginCancel != nil {
		h.loginCancel()
	}
	if cancel && h.loginProc != nil {
		h.loginProc.Cancel()
	}
	h.loginProc, h.loginStep, h.loginCtx, h.loginCancel = nil, nil, nil, nil
}

func (h *Helper) loginStart(ctx context.Context, cmd Command) map[string]any {
	if h.unavailable != "" {
		return failure(cmd.ID, "login unavailable: "+h.unavailable)
	}
	offered := h.network.offeredFlows(h.br.Network.GetLoginFlows())
	flow := cmd.Flow
	if flow == "" && len(offered) == 1 {
		flow = offered[0].ID
	}
	if !slices.ContainsFunc(offered, func(f bridgev2.LoginFlow) bool { return f.ID == flow }) {
		return failure(cmd.ID, "Bartleby doesn't offer that sign-in for "+h.network.Name)
	}
	h.loginMu.Lock()
	h.clearLoginLocked(true)
	proc, err := h.br.Network.CreateLogin(ctx, h.user, flow)
	if err != nil {
		h.loginMu.Unlock()
		return failure(cmd.ID, err.Error())
	}
	loginCtx, cancel := context.WithCancel(h.br.Log.WithContext(context.Background()))
	h.loginProc, h.loginCtx, h.loginCancel = proc, loginCtx, cancel
	h.loginMu.Unlock()

	var step *bridgev2.LoginStep
	if p, ok := proc.(bridgev2.LoginProcessWithParams); ok {
		step, err = p.StartWithParams(loginCtx, bridgev2.LoginStartParams{Override: h.login()})
	} else if p, ok := proc.(bridgev2.LoginProcessWithOverride); ok && h.login() != nil {
		step, err = p.StartWithOverride(loginCtx, h.login())
	} else {
		step, err = proc.Start(loginCtx)
	}
	if err != nil {
		h.loginFailed(proc, err)
		return failure(cmd.ID, err.Error())
	}
	h.advance(proc, step)
	r := result(cmd.ID, true)
	r["step_id"] = step.StepID
	return r
}

func (h *Helper) loginFailed(proc bridgev2.LoginProcess, err error) {
	h.loginMu.Lock()
	if h.loginProc == proc {
		h.clearLoginLocked(true)
	}
	h.loginMu.Unlock()
	h.out.Emit(map[string]any{"event": "login_failed", "reason": err.Error()})
}

// advance reports a step and, for one that waits on the network (a QR code being scanned),
// waits for the next one in the background.
func (h *Helper) advance(proc bridgev2.LoginProcess, step *bridgev2.LoginStep) {
	h.loginMu.Lock()
	if h.loginProc != proc {
		h.loginMu.Unlock()
		return
	}
	h.loginStep = step
	waitCtx := h.loginCtx
	h.loginMu.Unlock()

	ev := map[string]any{}
	raw, _ := json.Marshal(step)
	_ = json.Unmarshal(raw, &ev)
	ev["event"] = "login_step"
	h.out.Emit(ev)

	switch step.Type {
	case bridgev2.LoginStepTypeComplete:
		h.loginMu.Lock()
		if h.loginProc == proc {
			h.clearLoginLocked(false)
		}
		h.loginMu.Unlock()
		done := map[string]any{"event": "login_complete"}
		if step.CompleteParams != nil {
			done["remote_id"] = string(step.CompleteParams.UserLoginID)
			ul := step.CompleteParams.UserLogin
			if ul == nil {
				ul, _ = h.br.GetExistingUserLoginByID(waitCtx, step.CompleteParams.UserLoginID)
			}
			if ul != nil {
				done["remote_name"] = ul.RemoteName
			}
		}
		h.out.Emit(done)
	case bridgev2.LoginStepTypeDisplayAndWait:
		waiter, ok := proc.(bridgev2.LoginProcessDisplayAndWait)
		if !ok {
			h.loginFailed(proc, errors.New("login step cannot be waited on"))
			return
		}
		go func() {
			next, err := waiter.Wait(waitCtx)
			if err != nil {
				if waitCtx.Err() == nil {
					h.loginFailed(proc, err)
				}
				return
			}
			h.advance(proc, next)
		}()
	case bridgev2.LoginStepTypeClientHTTP, bridgev2.LoginStepTypeWebAuthn:
		h.loginFailed(proc, fmt.Errorf("login step %q is not supported here; choose another flow", step.Type))
	}
}

func (h *Helper) loginSubmit(ctx context.Context, cmd Command) map[string]any {
	h.loginMu.Lock()
	proc, step := h.loginProc, h.loginStep
	h.loginMu.Unlock()
	if proc == nil || step == nil {
		return failure(cmd.ID, "no login in progress")
	}
	if cmd.StepID != "" && cmd.StepID != step.StepID {
		return failure(cmd.ID, "stale step: the current step is "+step.StepID)
	}
	ctx = h.br.Log.WithContext(context.Background())
	var next *bridgev2.LoginStep
	var err error
	switch step.Type {
	case bridgev2.LoginStepTypeUserInput:
		input, ok := proc.(bridgev2.LoginProcessUserInput)
		if !ok || step.UserInputParams == nil {
			return failure(cmd.ID, errUnsupported)
		}
		values := map[string]string{}
		for _, f := range step.UserInputParams.Fields {
			f.FillDefaultValidate()
			v, verr := f.Validate(cmd.Fields[f.ID])
			if verr != nil {
				return failure(cmd.ID, fmt.Sprintf("%s: %v", f.ID, verr))
			}
			values[f.ID] = v
		}
		next, err = input.SubmitUserInput(ctx, values)
	case bridgev2.LoginStepTypeCookies:
		c, ok := proc.(bridgev2.LoginProcessCookies)
		if !ok {
			return failure(cmd.ID, errUnsupported)
		}
		next, err = c.SubmitCookies(ctx, cmd.Cookies)
	default:
		return failure(cmd.ID, fmt.Sprintf("step %s takes no input", step.StepID))
	}
	if err != nil {
		h.loginFailed(proc, err)
		return failure(cmd.ID, err.Error())
	}
	h.advance(proc, next)
	r := result(cmd.ID, true)
	r["step_id"] = next.StepID
	return r
}

// Sending.

// portalFor finds a chat Bartleby named. The chat ID is the portal key's string form, which for
// a network with per-login portals ends in "/<login id>".
func (h *Helper) portalFor(ctx context.Context, login *bridgev2.UserLogin, chat string) (*bridgev2.Portal, error) {
	if strings.TrimSpace(chat) == "" {
		return nil, errors.New("no chat given")
	}
	keys := []networkid.PortalKey{{ID: networkid.PortalID(chat)}}
	if base, ok := strings.CutSuffix(chat, "/"+string(login.ID)); ok {
		keys = append([]networkid.PortalKey{{ID: networkid.PortalID(base), Receiver: login.ID}}, keys...)
	}
	// A chat event goes out while bridgev2 is still creating the portal's room, so a portal that
	// exists without a room yet gets a moment to finish.
	deadline := time.Now().Add(5 * time.Second)
	for {
		pending := false
		for _, key := range keys {
			portal, err := h.br.GetExistingPortalByKey(ctx, key)
			if err != nil {
				return nil, err
			}
			if portal != nil && portal.MXID != "" {
				return portal, nil
			}
			pending = pending || portal != nil
		}
		if !pending || time.Now().After(deadline) {
			return nil, fmt.Errorf("unknown chat %q", chat)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// targetPart finds the stored message part a row ID names.
func (h *Helper) targetPart(ctx context.Context, portal *bridgev2.Portal, row string) (*database.Message, error) {
	if row == "" {
		return nil, errors.New("no target given")
	}
	// The message event goes out from inside bridgev2's send, a moment before bridgev2 records
	// the part, so a row messages.sqlite already holds gets that moment.
	deadline := time.Now().Add(5 * time.Second)
	for {
		part, err := h.findPart(ctx, portal, row)
		if err != nil || part != nil {
			return part, err
		}
		if !h.store.HasRow(ctx, chatJID(portal.PortalKey), row) || time.Now().After(deadline) {
			return nil, fmt.Errorf("unknown message %q", row)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (h *Helper) findPart(ctx context.Context, portal *bridgev2.Portal, row string) (*database.Message, error) {
	part, err := h.br.DB.Message.GetFirstPartByID(ctx, portal.Receiver, networkid.MessageID(row))
	if err != nil || part != nil {
		return part, err
	}
	if i := strings.LastIndex(row, "."); i > 0 {
		return h.br.DB.Message.GetPartByID(ctx, portal.Receiver, networkid.MessageID(row[:i]), networkid.PartID(row[i+1:]))
	}
	return nil, nil
}

// queue hands bridgev2 an event from the person, as a Matrix client would, and waits for its
// outcome. The event never leaves this process; bridgev2 turns it into the network's request.
func (h *Helper) queue(ctx context.Context, portal *bridgev2.Portal, evtType event.Type, content any) (statusResult, *event.Event) {
	evt := &event.Event{
		ID:        randomEventID(),
		Sender:    localUserMXID,
		RoomID:    portal.MXID,
		Type:      evtType,
		Timestamp: time.Now().UnixMilli(),
		Content:   event.Content{Parsed: content},
	}
	return h.queueEvent(ctx, evt), evt
}

func (h *Helper) queueEvent(ctx context.Context, evt *event.Event) statusResult {
	ch := h.adapter.expect(evt.ID)
	res := h.br.QueueMatrixEvent(ctx, evt)
	if !res.Queued && !res.Success && res.Error != nil {
		select {
		case r := <-ch:
			return r
		default:
			h.adapter.forget(evt.ID)
			return statusResult{err: res.Error.Error()}
		}
	}
	select {
	case r := <-ch:
		return r
	case <-time.After(SendTimeout):
		h.adapter.forget(evt.ID)
		return statusResult{err: "timed out waiting for the network"}
	case <-ctx.Done():
		h.adapter.forget(evt.ID)
		return statusResult{err: ctx.Err().Error()}
	}
}

func (h *Helper) send(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	if strings.TrimSpace(cmd.Text) == "" {
		return failure(cmd.ID, "empty message")
	}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: cmd.Text}
	return h.sendContent(ctx, login, portal, cmd, content, Message{Kind: "text", Text: cmd.Text})
}

func (h *Helper) sendFile(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	if !filepath.IsAbs(cmd.Path) {
		return failure(cmd.ID, "path must be absolute")
	}
	f, err := os.Open(cmd.Path)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return failure(cmd.ID, "not a file")
	}
	if info.Size() > MaxMediaBytes {
		return failure(cmd.ID, errTooLarge.Error())
	}
	name := filepath.Base(cmd.Path)
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if i := strings.Index(mimeType, ";"); i > 0 {
		mimeType = mimeType[:i]
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	msgType, kind := event.MsgFile, "document"
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		msgType, kind = event.MsgImage, "image"
	case strings.HasPrefix(mimeType, "video/"):
		msgType, kind = event.MsgVideo, "video"
	case strings.HasPrefix(mimeType, "audio/"):
		msgType, kind = event.MsgAudio, "audio"
	}
	caps := login.Client.GetCapabilities(ctx, portal)
	if caps == nil || caps.File[event.CapabilityMsgType(msgType)] == nil {
		return failure(cmd.ID, errUnsupported)
	}
	uri, err := h.adapter.storeMedia(f, name, mimeType)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	body := name
	if cmd.Caption != "" {
		body = cmd.Caption
	}
	content := &event.MessageEventContent{
		MsgType: msgType, Body: body, FileName: name, URL: uri,
		Info: &event.FileInfo{MimeType: mimeType, Size: int(info.Size())},
	}
	path, _ := h.adapter.mediaPath(uri)
	row := Message{Kind: kind, Text: cmd.Caption, MediaPath: path, MediaMime: mimeType, MediaState: "done"}
	if kind == "document" {
		row.Text, row.Caption = name, cmd.Caption
	}
	return h.sendContent(ctx, login, portal, cmd, content, row)
}

func (h *Helper) sendContent(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command, content *event.MessageEventContent, row Message) map[string]any {
	if strings.HasPrefix(content.Body, commandPrefix) {
		return failure(cmd.ID, "message begins with a reserved prefix")
	}
	if cmd.ReplyTo != "" {
		caps := login.Client.GetCapabilities(ctx, portal)
		if caps == nil || !caps.Reply.Partial() {
			return failure(cmd.ID, errUnsupported)
		}
		target, err := h.targetPart(ctx, portal, cmd.ReplyTo)
		if err != nil {
			return failure(cmd.ID, err.Error())
		}
		content.RelatesTo = (&event.RelatesTo{}).SetReplyTo(target.MXID)
		row.ReplyTo, row.TargetID = cmd.ReplyTo, cmd.ReplyTo
	}
	res, evt := h.queue(ctx, portal, event.EventMessage, content)
	if !res.ok {
		return failure(cmd.ID, firstNonEmpty(res.err, "send failed"))
	}
	part := h.partFor(ctx, res.eventID, evt.ID)
	chat := chatJID(portal.PortalKey)
	row.ChatJID, row.FromMe = chat, true
	row.Timestamp = evt.Timestamp
	if part != nil {
		row.ID = rowID(part.ID, part.PartID, 0, true)
		row.SenderJID = string(part.SenderID)
		if !part.Timestamp.IsZero() {
			row.Timestamp = part.Timestamp.UnixMilli()
		}
	} else {
		return failure(cmd.ID, "sent, but the network returned no message ID")
	}
	// The row is written before the result, so Bartleby can read it the moment it hears back.
	if _, err := h.store.Put(ctx, row); err != nil {
		h.out.Error(cmd.ID, "sent, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["message_id"] = row.ID
	r["timestamp_ms"] = row.Timestamp
	r["chat"] = chat
	return r
}

// markRead marks the chat read on the person's own account through the connector's own
// read-receipt handler, which is what opening the chat in the network's app does (Alex,
// 2026-11-30, "Build it for Dec 1"). Signal and Instagram honour the account's read-receipt
// setting; Telegram and Messenger have no such setting, so the sender sees it. bridgev2 keeps the
// person's last read point per chat (user_portal.last_read); this reads from there to the
// chat's newest message, the way bridgev2's own receipt path does.
func (h *Helper) markRead(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	rr, ok := login.Client.(bridgev2.ReadReceiptHandlingNetworkAPI)
	if !ok {
		return failure(cmd.ID, errUnsupported)
	}
	chat := chatJID(portal.PortalKey)
	last, err := h.br.DB.Message.GetLastNonFakePartAtOrBeforeTime(ctx, portal.PortalKey, time.Now().Add(time.Minute))
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	// The newest row Bartleby holds may be a moment ahead of bridgev2's own record of it.
	newestID, newestAt, hasNewest := h.store.NewestMessage(ctx, chat)
	if hasNewest && (last == nil || newestAt > last.Timestamp.UnixMilli()) {
		if part, err := h.targetPart(ctx, portal, newestID); err == nil && part != nil {
			last = part
		}
	}
	if last == nil {
		return failure(cmd.ID, "nothing to mark read")
	}
	up, err := h.br.DB.UserPortal.GetOrCreate(ctx, login.UserLogin, portal.PortalKey)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	evt := &bridgev2.MatrixReadReceipt{
		Portal: portal, EventID: last.MXID, ExactMessage: last,
		ReadUpTo: last.Timestamp, LastRead: up.LastRead,
		Receipt: event.ReadReceipt{Timestamp: time.Now()},
	}
	// Signal and Meta read only what lies after LastRead, and treat a zero LastRead as five
	// seconds before the newest message. A chat this account never read here starts from the
	// oldest message the bridge holds, and a chat marked unread since starts just before the
	// newest one, so the mark is never a silent no-op.
	switch {
	case evt.LastRead.IsZero():
		evt.LastRead = last.Timestamp.Add(-readBackLimit)
	case !evt.ReadUpTo.After(evt.LastRead):
		evt.LastRead = evt.ReadUpTo.Add(-time.Millisecond)
	}
	if err := rr.HandleMatrixReadReceipt(ctx, evt); err != nil {
		return failure(cmd.ID, err.Error())
	}
	// A read receipt doesn't clear "mark as unread" on Telegram or LinkedIn; their apps clear the
	// flag themselves when the chat is opened, so this does too, for a chat it knows is marked.
	if rs, err := h.store.ReadState(ctx, chat); err == nil && rs.MarkedUnread {
		if set, ok := h.markedUnreadSetter(login); ok {
			if err := set(ctx, portal, false); err != nil {
				h.out.Error(cmd.ID, "marked read, but still marked unread there: "+err.Error())
			}
		}
	}
	up.LastRead = evt.ReadUpTo
	if err := h.br.DB.UserPortal.Put(ctx, up); err != nil {
		h.out.Error(cmd.ID, "marked read, but not recorded: "+err.Error())
	}
	through := last.Timestamp.UnixMilli()
	if hasNewest && newestAt > through {
		through = newestAt
	}
	if state, err := h.store.MarkRead(ctx, chat, through); err == nil {
		h.out.Emit(map[string]any{"event": "read_state", "read_state": state})
	}
	r := result(cmd.ID, true)
	r["chat"] = chat
	return r
}

// markedUnreadSetter is how this login sets or clears "mark as unread", if it can.
func (h *Helper) markedUnreadSetter(login *bridgev2.UserLogin) (func(context.Context, *bridgev2.Portal, bool) error, bool) {
	if mu, ok := login.Client.(bridgev2.MarkedUnreadHandlingNetworkAPI); ok {
		return func(ctx context.Context, portal *bridgev2.Portal, unread bool) error {
			return mu.HandleMarkedUnread(ctx, &bridgev2.MatrixMarkedUnread{
				MatrixEventBase: bridgev2.MatrixEventBase[*event.MarkedUnreadEventContent]{
					Portal: portal, Content: &event.MarkedUnreadEventContent{Unread: unread},
				},
			})
		}, true
	}
	if h.network != nil && h.network.MarkUnread != nil {
		return func(ctx context.Context, portal *bridgev2.Portal, unread bool) error {
			return h.network.MarkUnread(ctx, login.Client, portal, unread)
		}, true
	}
	return nil, false
}

// readBackLimit bounds how far back a first mark reaches.
const readBackLimit = 30 * 24 * time.Hour

// markUnread sets "mark as unread" on the person's own account, which the people in the chat
// never see. LinkedIn's connector takes it itself and Telegram's through the network's own hook
// (net_telegram.go); the rest answer unsupported.
func (h *Helper) markUnread(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	set, ok := h.markedUnreadSetter(login)
	if !ok {
		return failure(cmd.ID, errUnsupported)
	}
	if err := set(ctx, portal, true); err != nil {
		return failure(cmd.ID, err.Error())
	}
	chat := chatJID(portal.PortalKey)
	if state, err := h.store.SetMarkedUnread(ctx, chat, true); err == nil {
		h.out.Emit(map[string]any{"event": "read_state", "read_state": state})
	}
	r := result(cmd.ID, true)
	r["chat"] = chat
	return r
}

func (h *Helper) partFor(ctx context.Context, ids ...id.EventID) *database.Message {
	for _, mxid := range ids {
		if mxid == "" {
			continue
		}
		if part, err := h.br.DB.Message.GetPartByMXID(ctx, mxid); err == nil && part != nil {
			return part
		}
	}
	return nil
}

func (h *Helper) react(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	if _, ok := login.Client.(bridgev2.ReactionHandlingNetworkAPI); !ok {
		return failure(cmd.ID, errUnsupported)
	}
	target, err := h.targetPart(ctx, portal, cmd.Target)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	if cmd.Emoji == "" {
		return h.unreact(ctx, login, portal, cmd, target)
	}
	content := &event.ReactionEventContent{RelatesTo: event.RelatesTo{Type: event.RelAnnotation, EventID: target.MXID, Key: cmd.Emoji}}
	res, evt := h.queue(ctx, portal, event.EventReaction, content)
	if !res.ok {
		return failure(cmd.ID, firstNonEmpty(res.err, "reaction failed"))
	}
	key := portal.PortalKey
	targetRow := h.adapter.rowForPart(ctx, key, target.ID, target.PartID)
	sender := ""
	for _, mxid := range []id.EventID{res.eventID, evt.ID} {
		if r, err := h.br.DB.Reaction.GetByMXID(ctx, mxid); err == nil && r != nil {
			sender = string(r.SenderID)
			break
		}
	}
	if sender == "" {
		sender = string(login.ID)
	}
	row := Message{
		ChatJID: chatJID(key), ID: reactionRowID(targetRow, sender), SenderJID: sender, FromMe: true,
		Timestamp: evt.Timestamp, Kind: "reaction", Text: cmd.Emoji, TargetID: targetRow,
	}
	if _, err := h.store.Put(ctx, row); err != nil {
		h.out.Error(cmd.ID, "reacted, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["message_id"] = row.ID
	r["chat"] = row.ChatJID
	return r
}

// unreact takes the person's own reaction off a message, the way a Matrix client does: it redacts
// the reaction event, and bridgev2 asks the network to remove it. An empty emoji means this,
// matching bartleby-discord and bartleby-wa.
func (h *Helper) unreact(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command, target *database.Message) map[string]any {
	key := portal.PortalKey
	chat := chatJID(key)
	targetRow := h.adapter.rowForPart(ctx, key, target.ID, target.PartID)
	own := map[networkid.UserID]bool{networkid.UserID(login.ID): true}
	if stored, err := h.store.query(ctx, `WHERE chat_jid = ? AND kind = 'reaction' AND target_id = ? AND from_me = 1`, chat, targetRow); err == nil {
		for _, r := range stored {
			own[networkid.UserID(r.SenderJID)] = true
		}
	}
	reactions, err := h.br.DB.Reaction.GetAllToMessagePart(ctx, key.Receiver, target.ID, target.PartID)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	removed, sender := 0, ""
	for _, r := range reactions {
		if r.MXID == "" || !(r.SenderMXID == localUserMXID || own[r.SenderID]) {
			continue
		}
		res, _ := h.queue(ctx, portal, event.EventRedaction, &event.RedactionEventContent{Redacts: r.MXID})
		if !res.ok {
			return failure(cmd.ID, firstNonEmpty(res.err, "removing the reaction failed"))
		}
		removed++
		sender = string(r.SenderID)
	}
	if removed == 0 {
		return failure(cmd.ID, "you haven't reacted to that message")
	}
	row := Message{
		ChatJID: chat, ID: reactionRowID(targetRow, sender), SenderJID: sender, FromMe: true,
		Timestamp: time.Now().UnixMilli(), Kind: "reaction", Text: "", TargetID: targetRow,
	}
	if _, err := h.store.Put(ctx, row); err != nil {
		h.out.Error(cmd.ID, "removed, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["message_id"] = row.ID
	r["chat"] = chat
	return r
}

func (h *Helper) edit(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	caps := login.Client.GetCapabilities(ctx, portal)
	if _, ok := login.Client.(bridgev2.EditHandlingNetworkAPI); !ok || caps == nil || !caps.Edit.Partial() {
		return failure(cmd.ID, errUnsupported)
	}
	if strings.TrimSpace(cmd.Text) == "" {
		return failure(cmd.ID, "empty message")
	}
	target, err := h.targetPart(ctx, portal, cmd.Target)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	newContent := &event.MessageEventContent{MsgType: event.MsgText, Body: cmd.Text}
	content := &event.MessageEventContent{MsgType: event.MsgText, Body: "* " + cmd.Text, NewContent: newContent}
	content.RelatesTo = (&event.RelatesTo{}).SetReplace(target.MXID)
	res, evt := h.queue(ctx, portal, event.EventMessage, content)
	if !res.ok {
		return failure(cmd.ID, firstNonEmpty(res.err, "edit failed"))
	}
	row := h.adapter.rowForPart(ctx, portal.PortalKey, target.ID, target.PartID)
	if _, err := h.store.Edit(ctx, chatJID(portal.PortalKey), row, cmd.Text, "", evt.Timestamp); err != nil {
		h.out.Error(cmd.ID, "edited, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["message_id"] = row
	r["chat"] = chatJID(portal.PortalKey)
	return r
}

func (h *Helper) unsend(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	caps := login.Client.GetCapabilities(ctx, portal)
	if _, ok := login.Client.(bridgev2.RedactionHandlingNetworkAPI); !ok || caps == nil || !caps.Delete.Partial() {
		return failure(cmd.ID, errUnsupported)
	}
	target, err := h.targetPart(ctx, portal, cmd.Target)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	res, _ := h.queue(ctx, portal, event.EventRedaction, &event.RedactionEventContent{Redacts: target.MXID})
	if !res.ok {
		return failure(cmd.ID, firstNonEmpty(res.err, "unsend failed"))
	}
	row := h.adapter.rowForPart(ctx, portal.PortalKey, target.ID, target.PartID)
	if _, err := h.store.Delete(ctx, chatJID(portal.PortalKey), row); err != nil {
		h.out.Error(cmd.ID, "unsent, but not stored: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["message_id"] = row
	r["chat"] = chatJID(portal.PortalKey)
	return r
}

// Logout logs out on the network and deletes both databases together, so the two-database rule
// holds afterwards: a fresh login starts from nothing and backfills again.
func (h *Helper) Logout(ctx context.Context, cmdID string) int {
	h.loggingOut.Store(true)
	h.cancelLogin()
	if l := h.login(); l != nil {
		l.Logout(h.br.Log.WithContext(ctx))
	}
	h.wipe = true
	if cmdID != "" {
		h.out.Emit(result(cmdID, true))
	}
	h.out.Emit(map[string]any{"event": "logged_out", "reason": "requested"})
	return 0
}

// removeStores deletes bridge.db and messages.sqlite (with their WAL files) and media/.
func removeStores(dir string) error {
	var errs []error
	for _, name := range []string{"bridge.db", "messages.sqlite"} {
		for _, suffix := range []string{"", "-wal", "-shm"} {
			if err := os.Remove(filepath.Join(dir, name+suffix)); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	if err := os.RemoveAll(filepath.Join(dir, "media")); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// PassiveStatus answers `status` without making a bridge: no connector starts, nothing connects,
// and an empty directory stays empty. A logged-in account is read from bridge.db's user_login
// table, opened read-only.
func PassiveStatus(n *Network, dir string, secrets Secrets) (map[string]any, error) {
	st := map[string]any{"event": "status", "network": n.Name, "version": Version, "logged_in": false}
	unavailable, err := configureConnector(n, n.New(), secrets)
	if err != nil {
		return nil, err
	}
	if unavailable != "" {
		st["login_unavailable"] = unavailable
	}
	if b, _ := storeFiles(dir); !b {
		return st, nil
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "bridge.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var remoteID, remoteName string
	err = db.QueryRow(`SELECT id, remote_name FROM user_login WHERE bridge_id = ? AND user_mxid = ? ORDER BY id LIMIT 1`,
		"bartleby-"+n.Name, string(localUserMXID)).Scan(&remoteID, &remoteName)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil && strings.Contains(err.Error(), "no such table"):
		// A bridge.db the bridge never migrated has no login in it.
	case err != nil:
		return nil, err
	default:
		st["logged_in"] = true
		st["remote_id"] = remoteID
		st["remote_name"] = remoteName
	}
	return st, nil
}

func telegramGroupPortal(id networkid.PortalID) bool {
	kind, number, ok := strings.Cut(string(id), ":")
	value, err := strconv.ParseInt(number, 10, 64)
	return ok && (kind == "chat" || kind == "channel") && err == nil && value > 0 && strconv.FormatInt(value, 10) == number
}

func (h *Helper) leaveGroup(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	if _, ok := login.Client.(bridgev2.MembershipHandlingNetworkAPI); !ok {
		return failure(cmd.ID, errUnsupported)
	}
	if login != h.login() || !login.Client.IsLoggedIn() {
		return failure(cmd.ID, "account disconnected")
	}
	if (portal.RoomType != database.RoomTypeDefault && portal.RoomType != database.RoomTypeGroupDM) ||
		(portal.Receiver != "" && portal.Receiver != login.ID) || chatJID(portal.PortalKey) != cmd.Chat ||
		(h.network.Name == "telegram" && !telegramGroupPortal(portal.ID)) {
		return failure(cmd.ID, "not a group on this account")
	}
	group, left, err := h.store.groupMembership(ctx, cmd.Chat)
	if err != nil || !group {
		return failure(cmd.ID, "not a stored group on this account")
	}
	r := result(cmd.ID, true)
	r["chat"] = cmd.Chat
	if left {
		return r
	}
	ctx, cancel := context.WithTimeout(ctx, SendTimeout)
	defer cancel()
	self := localUserMXID.String()
	res := h.queueEvent(ctx, &event.Event{
		ID: randomEventID(), Sender: localUserMXID, RoomID: portal.MXID,
		Type: event.StateMember, StateKey: &self, Timestamp: time.Now().UnixMilli(),
		Content:  event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipLeave}},
		Unsigned: event.Unsigned{PrevContent: &event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipJoin}}},
	})
	if !res.ok {
		return failure(cmd.ID, firstNonEmpty(res.err, "leaving group failed"))
	}
	if err = h.store.recordGroupLeave(context.WithoutCancel(ctx), cmd.Chat, time.Now()); err != nil {
		return failure(cmd.ID, "Left group, but couldn't save the membership change: "+err.Error())
	}
	return r
}
