package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/bridgev2/simplevent"
)

const waitDeadline = 15 * time.Second

var (
	alice = bridgev2.EventSender{Sender: "alice"}
	self  = bridgev2.EventSender{IsFromMe: true, Sender: "self"}
)

// harness runs `serve` in-process against the fake network and reads its NDJSON.
type harness struct {
	t    *testing.T
	dir  string
	in   *io.PipeWriter
	code chan int

	mu     sync.Mutex
	events []map[string]any
	cond   *sync.Cond
	seq    int
	stderr *lockedBuffer
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func serve(t *testing.T, dir string, fake func() *fakeConnector) *harness {
	t.Helper()
	fakeMu.Lock()
	if fake == nil {
		fake = func() *fakeConnector { return &fakeConnector{} }
	}
	fakeNext = fake
	fakeMu.Unlock()

	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	h := &harness{t: t, dir: dir, in: stdinW, code: make(chan int, 1), stderr: &lockedBuffer{}}
	h.cond = sync.NewCond(&h.mu)
	go func() {
		code := run([]string{"--network", testNetworkName, "--dir", dir, "serve"}, stdinR, stdoutW, h.stderr)
		_ = stdoutW.Close()
		h.code <- code
	}()
	go func() {
		sc := bufio.NewScanner(stdoutR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var ev map[string]any
			if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
				t.Errorf("stdout line is not JSON: %q", sc.Text())
				continue
			}
			h.mu.Lock()
			h.events = append(h.events, ev)
			h.cond.Broadcast()
			h.mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = h.in.Close()
		select {
		case <-h.code:
		case <-time.After(waitDeadline):
			t.Errorf("helper did not exit after stdin closed")
		}
		if t.Failed() {
			t.Logf("events:\n%s", h.dump())
			t.Logf("stderr:\n%s", h.stderr.String())
		}
	})
	return h
}

func (h *harness) dump() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var b strings.Builder
	for _, ev := range h.events {
		raw, _ := json.Marshal(ev)
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}

// waitFor returns the first event at or after index from that matches, and its index.
func (h *harness) waitFor(from int, match func(map[string]any) bool) (map[string]any, int) {
	h.t.Helper()
	deadline := time.Now().Add(waitDeadline)
	timer := time.AfterFunc(waitDeadline, func() {
		h.mu.Lock()
		h.cond.Broadcast()
		h.mu.Unlock()
	})
	defer timer.Stop()
	h.mu.Lock()
	for {
		for i := from; i < len(h.events); i++ {
			if match(h.events[i]) {
				ev := h.events[i]
				h.mu.Unlock()
				return ev, i
			}
		}
		if time.Now().After(deadline) {
			h.mu.Unlock()
			h.t.Fatalf("no matching event within %s", waitDeadline)
			return nil, -1
		}
		h.cond.Wait()
	}
}

func (h *harness) next(event string) map[string]any {
	h.t.Helper()
	ev, _ := h.waitFor(0, func(e map[string]any) bool { return e["event"] == event })
	return ev
}

func (h *harness) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.events)
}

// command sends one command and waits for its result.
func (h *harness) command(cmd map[string]any) map[string]any {
	h.t.Helper()
	h.mu.Lock()
	h.seq++
	id := fmt.Sprintf("c%d", h.seq)
	h.mu.Unlock()
	cmd["id"] = id
	raw, _ := json.Marshal(cmd)
	if _, err := h.in.Write(append(raw, '\n')); err != nil {
		h.t.Fatalf("write command: %v", err)
	}
	ev, _ := h.waitFor(0, func(e map[string]any) bool {
		return (e["event"] == "result" || e["event"] == "status") && e["id"] == id
	})
	return ev
}

// loginPhone runs the fake phone flow to completion and waits for the connection.
func (h *harness) loginPhone() {
	h.t.Helper()
	h.next("login_flows")
	if r := h.command(map[string]any{"cmd": "login_start", "flow": "phone"}); r["ok"] != true {
		h.t.Fatalf("login_start: %v", r)
	}
	if r := h.command(map[string]any{"cmd": "login_submit", "step_id": "fake.phone", "fields": map[string]string{"phone": "+15125550100"}}); r["ok"] != true {
		h.t.Fatalf("submit phone: %v", r)
	}
	if r := h.command(map[string]any{"cmd": "login_submit", "step_id": "fake.code", "fields": map[string]string{"code": "12345"}}); r["ok"] != true {
		h.t.Fatalf("submit code: %v", r)
	}
	h.next("login_complete")
	h.next("connected")
}

func (h *harness) login() *bridgev2.UserLogin {
	h.t.Helper()
	ul := currentFake().br.GetCachedUserLoginByID("me1")
	if ul == nil {
		h.t.Fatal("no login me1")
	}
	return ul
}

// remote sends an event in from the network and waits for bridgev2 to finish handling it.
func (h *harness) remote(evt bridgev2.RemoteEvent) {
	h.t.Helper()
	res := h.login().QueueRemoteEvent(evt)
	if res.Error != nil {
		h.t.Fatalf("remote event %T: %v", evt, res.Error)
	}
}

// store opens messages.sqlite read-only, the way Bartleby does.
func (h *harness) store() *sql.DB {
	h.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, "messages.sqlite")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = db.Close() })
	return db
}

func row(t *testing.T, db *sql.DB, chat, id string) (text, kind string, fromMe, deleted bool, edited int64, ok bool) {
	t.Helper()
	var fm, del int
	err := db.QueryRow(`SELECT text, kind, from_me, deleted, edited_at FROM message WHERE chat_jid = ? AND id = ?`, chat, id).
		Scan(&text, &kind, &fm, &del, &edited)
	if err == sql.ErrNoRows {
		return "", "", false, false, 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return text, kind, fm != 0, del != 0, edited, true
}

func isMessage(id string) func(map[string]any) bool {
	return func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == id
	}
}

func isEvent(name string, kv ...string) func(map[string]any) bool {
	return func(e map[string]any) bool {
		if e["event"] != name {
			return false
		}
		for i := 0; i+1 < len(kv); i += 2 {
			if fmt.Sprint(e[kv[i]]) != kv[i+1] {
				return false
			}
		}
		return true
	}
}

func TestVersionListsNetworks(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"version"}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var v map[string]any
	if err := json.Unmarshal(out.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v["event"] != "version" || v["protocol"] != float64(Protocol) {
		t.Fatalf("version: %v", v)
	}
	for _, n := range v["networks"].([]any) {
		if n == testNetworkName {
			t.Fatalf("the test network must not be listed: %v", v["networks"])
		}
	}
}

func TestUnknownNetworkRefused(t *testing.T) {
	var out bytes.Buffer
	if code := run([]string{"--network", "nope", "--dir", t.TempDir(), "status"}, strings.NewReader(""), &out, io.Discard); code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, out.String())
	}
}

func TestPhoneLoginStepsAndSubmit(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	flows := h.next("login_flows")
	if got := len(flows["flows"].([]any)); got != 2 {
		t.Fatalf("flows: %v", flows)
	}
	r := h.command(map[string]any{"cmd": "login_start", "flow": "phone"})
	if r["ok"] != true || r["step_id"] != "fake.phone" {
		t.Fatalf("login_start: %v", r)
	}
	step, _ := h.waitFor(0, isEvent("login_step", "step_id", "fake.phone"))
	if step["type"] != "user_input" {
		t.Fatalf("step: %v", step)
	}
	// A wrong step ID is refused without touching the login.
	if r := h.command(map[string]any{"cmd": "login_submit", "step_id": "fake.code", "fields": map[string]string{"code": "1"}}); r["ok"] != false {
		t.Fatalf("stale step accepted: %v", r)
	}
	r = h.command(map[string]any{"cmd": "login_submit", "step_id": "fake.phone", "fields": map[string]string{"phone": "+15125550100"}})
	if r["ok"] != true || r["step_id"] != "fake.code" {
		t.Fatalf("submit phone: %v", r)
	}
	h.waitFor(0, isEvent("login_step", "step_id", "fake.code"))
	r = h.command(map[string]any{"cmd": "login_submit", "step_id": "fake.code", "fields": map[string]string{"code": "12345"}})
	if r["ok"] != true {
		t.Fatalf("submit code: %v", r)
	}
	done := h.next("login_complete")
	if done["remote_id"] != "me1" || done["remote_name"] != "Test Person" {
		t.Fatalf("login_complete: %v", done)
	}
	h.next("connected")
	st := h.command(map[string]any{"cmd": "status"})
	if st["logged_in"] != true || st["remote_id"] != "me1" || st["connected"] != true {
		t.Fatalf("status: %v", st)
	}
}

func TestQRLoginWaitsForScan(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.next("login_flows")
	if r := h.command(map[string]any{"cmd": "login_start", "flow": "qr"}); r["ok"] != true {
		t.Fatalf("login_start: %v", r)
	}
	step, _ := h.waitFor(0, isEvent("login_step", "step_id", "fake.qr"))
	params, _ := step["display_and_wait"].(map[string]any)
	if step["type"] != "display_and_wait" || params["data"] != "fake://qr/1" {
		t.Fatalf("qr step: %v", step)
	}
	h.next("login_complete")
}

func TestWrongCodeFailsLogin(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.next("login_flows")
	h.command(map[string]any{"cmd": "login_start", "flow": "phone"})
	h.command(map[string]any{"cmd": "login_submit", "fields": map[string]string{"phone": "+15125550100"}})
	if r := h.command(map[string]any{"cmd": "login_submit", "fields": map[string]string{"code": "99999"}}); r["ok"] != false {
		t.Fatalf("wrong code accepted: %v", r)
	}
	h.next("login_failed")
	if r := h.command(map[string]any{"cmd": "login_submit", "fields": map[string]string{"code": "12345"}}); r["ok"] != false {
		t.Fatalf("submit after failure accepted: %v", r)
	}
}

func TestIncomingMessageEditDeleteReaction(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	db := h.store()

	h.remote(remoteText("dm-alice", alice, "m1", "hello there", 1_700_000_000_000))
	chat, _ := h.waitFor(0, isEvent("chat"))
	c := chat["chat"].(map[string]any)
	if c["jid"] != "dm-alice" || c["is_group"] != false || c["other_user"] != "alice" {
		t.Fatalf("chat event: %v", chat)
	}
	msg, _ := h.waitFor(0, func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == "m1"
	})
	m := msg["message"].(map[string]any)
	if m["text"] != "hello there" || m["from_me"] != false || m["sender"] != "alice" || m["timestamp_ms"] != float64(1_700_000_000_000) {
		t.Fatalf("message event: %v", msg)
	}
	if text, kind, fromMe, _, _, ok := row(t, db, "dm-alice", "m1"); !ok || text != "hello there" || kind != "text" || fromMe {
		t.Fatalf("row: %q %q %v %v", text, kind, fromMe, ok)
	}
	var name, otherUser string
	var group int
	if err := db.QueryRow(`SELECT name, is_group, other_user FROM chat WHERE jid = 'dm-alice'`).Scan(&name, &group, &otherUser); err != nil {
		t.Fatal(err)
	}
	if group != 0 || otherUser != "alice" {
		t.Fatalf("chat row: %q %d %q", name, group, otherUser)
	}
	var contact, ident string
	if err := db.QueryRow(`SELECT push_name, identifier FROM contact WHERE jid = 'alice'`).Scan(&contact, &ident); err != nil {
		t.Fatal(err)
	}
	if contact != "Alice Liddell" || ident != "+15125550111" {
		t.Fatalf("contact: %q %q", contact, ident)
	}

	h.remote(remoteEdit("dm-alice", alice, "m1", "hello, edited", 1_700_000_001_000))
	h.waitFor(0, isEvent("edit", "chat", "dm-alice", "id", "m1"))
	if text, _, _, _, edited, _ := row(t, db, "dm-alice", "m1"); text != "hello, edited" || edited == 0 {
		t.Fatalf("after edit: %q %d", text, edited)
	}

	h.remote(&simplevent.Reaction{
		EventMeta:     simplevent.EventMeta{Type: bridgev2.RemoteEventReaction, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice, Timestamp: time.UnixMilli(1_700_000_002_000)},
		TargetMessage: "m1", Emoji: "👍",
	})
	reactID := reactionRowID("m1", "alice")
	h.waitFor(0, isEvent("reaction", "chat", "dm-alice", "id", reactID, "target", "m1"))
	if text, kind, _, _, _, ok := row(t, db, "dm-alice", reactID); !ok || kind != "reaction" || strings.TrimSuffix(text, "️") != "👍" {
		t.Fatalf("reaction row: %q %q %v", text, kind, ok)
	}
	var target string
	_ = db.QueryRow(`SELECT target_id FROM message WHERE id = ?`, reactID).Scan(&target)
	if target != "m1" {
		t.Fatalf("reaction target: %q", target)
	}

	h.remote(&simplevent.Reaction{
		EventMeta:     simplevent.EventMeta{Type: bridgev2.RemoteEventReactionRemove, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice, Timestamp: time.UnixMilli(1_700_000_003_000)},
		TargetMessage: "m1", Emoji: "👍",
	})
	h.waitFor(0, isEvent("reaction", "chat", "dm-alice", "id", reactID, "removed", "true"))
	if _, _, _, _, _, ok := row(t, db, "dm-alice", reactID); ok {
		t.Fatal("removed reaction still has a row")
	}

	h.remote(&simplevent.MessageRemove{
		EventMeta:     simplevent.EventMeta{Type: bridgev2.RemoteEventMessageRemove, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice, Timestamp: time.UnixMilli(1_700_000_004_000)},
		TargetMessage: "m1",
	})
	h.waitFor(0, isEvent("delete", "chat", "dm-alice", "id", "m1"))
	if text, _, _, deleted, _, ok := row(t, db, "dm-alice", "m1"); !ok || !deleted || text != "" {
		t.Fatalf("after delete: %q deleted=%v ok=%v", text, deleted, ok)
	}
}

func TestOwnSendWritesRowBeforeResult(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	db := h.store()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))

	r := h.command(map[string]any{"cmd": "send", "chat": "dm-alice", "text": "on my way", "reply_to": "m1"})
	// The moment the result is read, the row must already be there.
	text, kind, fromMe, _, _, ok := row(t, db, "dm-alice", fmt.Sprint(r["message_id"]))
	if r["ok"] != true || r["message_id"] != "sent-1" || r["chat"] != "dm-alice" || r["timestamp_ms"] != float64(1_700_000_100_001) {
		t.Fatalf("send result: %v", r)
	}
	if !ok || text != "on my way" || kind != "text" || !fromMe {
		t.Fatalf("own row at result time: %q %q %v %v", text, kind, fromMe, ok)
	}
	var reply string
	_ = db.QueryRow(`SELECT reply_to FROM message WHERE id = 'sent-1'`).Scan(&reply)
	if reply != "m1" {
		t.Fatalf("reply_to: %q", reply)
	}
	if got := currentFake().sent; len(got) != 1 || got[0] != "on my way" {
		t.Fatalf("network got %v", got)
	}

	// A file goes through UploadMedia, and the network downloads it back from the adapter.
	path := filepath.Join(t.TempDir(), "photo.png")
	if err := os.WriteFile(path, []byte("not really a png"), 0o600); err != nil {
		t.Fatal(err)
	}
	r = h.command(map[string]any{"cmd": "send_file", "chat": "dm-alice", "path": path, "caption": "look"})
	if r["ok"] != true {
		t.Fatalf("send_file: %v", r)
	}
	var mediaPath, mediaState string
	if err := db.QueryRow(`SELECT kind, media_path, media_state FROM message WHERE id = ?`, r["message_id"]).Scan(&kind, &mediaPath, &mediaState); err != nil {
		t.Fatal(err)
	}
	if kind != "image" || mediaState != "done" || !strings.HasPrefix(mediaPath, "media/") {
		t.Fatalf("file row: %q %q %q", kind, mediaPath, mediaState)
	}
	if data, err := os.ReadFile(filepath.Join(h.dir, mediaPath)); err != nil || string(data) != "not really a png" {
		t.Fatalf("stored media: %q %v", data, err)
	}
	if got := currentFake().sent; len(got) != 2 || got[1] != "photo.png (16 bytes)" {
		t.Fatalf("network got %v", got)
	}

	// React, edit and unsend own messages.
	r = h.command(map[string]any{"cmd": "react", "chat": "dm-alice", "target": "m1", "emoji": "❤️"})
	if r["ok"] != true {
		t.Fatalf("react: %v", r)
	}
	if text, kind, fromMe, _, _, ok := row(t, db, "dm-alice", fmt.Sprint(r["message_id"])); !ok || kind != "reaction" || text != "❤️" || !fromMe {
		t.Fatalf("own reaction row: %q %q %v %v (%v)", text, kind, fromMe, ok, r)
	}
	// An empty emoji takes the person's reaction back (it answered "no emoji given" until 2026-11-30,
	// so a tapback could be set on Signal or Telegram and never removed).
	own := fmt.Sprint(r["message_id"])
	if r := h.command(map[string]any{"cmd": "react", "chat": "dm-alice", "target": "m1", "emoji": ""}); r["ok"] != true {
		t.Fatalf("unreact: %v", r)
	}
	if got := currentFake().unreacts.Load(); got != 1 {
		t.Fatalf("network got %d reaction removals", got)
	}
	if text, kind, fromMe, _, _, ok := row(t, db, "dm-alice", own); !ok || kind != "reaction" || text != "" || !fromMe {
		t.Fatalf("removed reaction row: %q %q %v %v", text, kind, fromMe, ok)
	}
	if r := h.command(map[string]any{"cmd": "react", "chat": "dm-alice", "target": "m1", "emoji": ""}); r["ok"] != false {
		t.Fatalf("a second removal: %v", r)
	}
	if r := h.command(map[string]any{"cmd": "edit", "chat": "dm-alice", "target": "sent-1", "text": "running late"}); r["ok"] != true {
		t.Fatalf("edit: %v", r)
	}
	if text, _, _, _, edited, _ := row(t, db, "dm-alice", "sent-1"); text != "running late" || edited == 0 {
		t.Fatalf("own edit: %q %d", text, edited)
	}
	if r := h.command(map[string]any{"cmd": "unsend", "chat": "dm-alice", "target": "sent-1"}); r["ok"] != true {
		t.Fatalf("unsend: %v", r)
	}
	if _, _, _, deleted, _, _ := row(t, db, "dm-alice", "sent-1"); !deleted {
		t.Fatal("own unsend not recorded")
	}

	if r := h.command(map[string]any{"cmd": "send", "chat": "no-such-chat", "text": "x"}); r["ok"] != false {
		t.Fatalf("send to unknown chat: %v", r)
	}
}

// The fake connector asks for implicit read receipts. If the helper let that through, every
// send, reaction and edit above would call the network's read-receipt handler.
func TestImplicitReadReceiptsForcedOff(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))
	for _, cmd := range []map[string]any{
		{"cmd": "send", "chat": "dm-alice", "text": "one"},
		{"cmd": "react", "chat": "dm-alice", "target": "m1", "emoji": "👍"},
		{"cmd": "edit", "chat": "dm-alice", "target": "sent-1", "text": "two"},
	} {
		if r := h.command(cmd); r["ok"] != true {
			t.Fatalf("%v: %v", cmd["cmd"], r)
		}
	}
	if n := currentFake().readRecs.Load(); n != 0 {
		t.Errorf("the network was asked to send %d read receipts", n)
	}
	if currentFake().br.Network.GetCapabilities().ImplicitReadReceipts {
		t.Error("bridge sees ImplicitReadReceipts true")
	}
}

func TestBatchSendBackfill(t *testing.T) {
	h := serve(t, t.TempDir(), func() *fakeConnector {
		f := &fakeConnector{history: map[networkid.PortalID][]*bridgev2.BackfillMessage{}}
		var hist []*bridgev2.BackfillMessage
		for i := 1; i <= 3; i++ {
			sender := alice
			if i == 2 {
				sender = self
			}
			hist = append(hist, &bridgev2.BackfillMessage{
				ConvertedMessage: textPart(fmt.Sprintf("old %d", i)), Sender: sender,
				ID: networkid.MessageID(fmt.Sprintf("h%d", i)), Timestamp: time.UnixMilli(1_600_000_000_000 + int64(i)*1000),
			})
		}
		hist[2].Reactions = []*bridgev2.BackfillReaction{{Sender: self, Emoji: "😂", Timestamp: time.UnixMilli(1_600_000_003_500)}}
		f.history["book-club"] = hist
		return f
	})
	h.loginPhone()
	db := h.store()
	h.remote(remoteText("book-club", alice, "live1", "new message", 1_700_000_000_000))
	bf, _ := h.waitFor(0, isEvent("backfill", "chat", "book-club"))
	if bf["count"] != float64(4) {
		t.Fatalf("backfill: %v", bf)
	}
	h.waitFor(0, func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == "live1"
	})
	for i, want := range []struct {
		id, text string
		fromMe   bool
	}{{"h1", "old 1", false}, {"h2", "old 2", true}, {"h3", "old 3", false}, {"live1", "new message", false}} {
		text, _, fromMe, _, _, ok := row(t, db, "book-club", want.id)
		if !ok || text != want.text || fromMe != want.fromMe {
			t.Fatalf("row %d (%s): %q fromMe=%v ok=%v", i, want.id, text, fromMe, ok)
		}
	}
	reactID := reactionRowID("h3", "self")
	if text, kind, fromMe, _, _, ok := row(t, db, "book-club", reactID); !ok || kind != "reaction" || text != "😂" || !fromMe {
		t.Fatalf("backfilled reaction: %q %q %v %v", text, kind, fromMe, ok)
	}
	var name string
	var group int
	_ = db.QueryRow(`SELECT name, is_group FROM chat WHERE jid = 'book-club'`).Scan(&name, &group)
	if name != "Book club" || group != 1 {
		t.Fatalf("group chat row: %q %d", name, group)
	}
}

func TestReadReceiptFromOwnDeviceMarksRead(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	db := h.store()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	// Wait for the room before the next event: bridgev2 v0.33 itself races portal.MXID between
	// room creation and QueueRemoteEvent (go test -race, space.go:33 vs portal.go:5678).
	h.waitFor(0, isMessage("m1"))
	h.remote(remoteText("dm-alice", alice, "m2", "you there?", 1_700_000_005_000))
	h.waitFor(0, func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == "m2"
	})
	h.remote(&simplevent.Receipt{
		EventMeta:  simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: self, Timestamp: time.UnixMilli(1_700_000_006_000)},
		LastTarget: "m2",
	})
	ev, _ := h.waitFor(0, isEvent("read_state"))
	state := ev["read_state"].(map[string]any)
	if state["chat"] != "dm-alice" || state["read_through_ms"].(float64) < 1_700_000_005_000 {
		t.Fatalf("read_state: %v", ev)
	}
	var through int64
	_ = db.QueryRow(`SELECT read_through FROM chat WHERE jid = 'dm-alice'`).Scan(&through)
	if through < 1_700_000_005_000 {
		t.Fatalf("read_through %d", through)
	}
	// Someone else reading is a receipt, not a change to the person's read state.
	before := h.count()
	h.remote(&simplevent.Receipt{
		EventMeta:  simplevent.EventMeta{Type: bridgev2.RemoteEventReadReceipt, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice, Timestamp: time.UnixMilli(1_700_000_007_000)},
		LastTarget: "m2",
	})
	h.waitFor(before, isEvent("receipt", "chat", "dm-alice"))
}

// Someone typing reaches Bartleby as a `typing` event, and stopping as typing=false. The person's
// own typing on another device is not passed on.
func TestRemoteTypingIsPassedOn(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))
	before := h.count()
	h.remote(&simplevent.Typing{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventTyping, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice},
		Timeout:   6 * time.Second,
	})
	ev, _ := h.waitFor(before, isEvent("typing", "chat", "dm-alice"))
	if ev["typing"] != true || ev["timeout_ms"].(float64) != 6000 || ev["kind"] != "text" || ev["sender"] == "" {
		t.Fatalf("typing: %v", ev)
	}
	before = h.count()
	h.remote(&simplevent.Typing{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventTyping, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: self},
		Timeout:   6 * time.Second,
	})
	h.remote(&simplevent.Typing{
		EventMeta: simplevent.EventMeta{Type: bridgev2.RemoteEventTyping, PortalKey: networkid.PortalKey{ID: "dm-alice"}, Sender: alice},
		Timeout:   0,
	})
	ev, idx := h.waitFor(before, isEvent("typing", "chat", "dm-alice"))
	if ev["typing"] != false {
		t.Fatalf("the person's own typing was passed on, or stop was lost: %v (at %d)", ev, idx)
	}
}

// mark_read goes to the connector's own read-receipt handler, reaching back to the start of what
// the bridge holds the first time and from the last mark after that; the chat then reads as read.
func TestMarkReadUsesTheConnectorsReadReceipt(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	db := h.store()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))
	h.remote(remoteText("dm-alice", alice, "m2", "you there?", 1_700_000_005_000))
	h.waitFor(0, isMessage("m2"))

	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_read: %v", r)
	}
	got := currentFake().lastRead.Load()
	if got == nil || got.ExactMessage == nil || got.ExactMessage.ID != "m2" {
		t.Fatalf("receipt: %+v", got)
	}
	if !got.ReadUpTo.Equal(time.UnixMilli(1_700_000_005_000)) || !got.LastRead.Before(time.UnixMilli(1_700_000_000_000)) {
		t.Fatalf("first mark reads %v..%v, want from before m1 to m2", got.LastRead, got.ReadUpTo)
	}
	var through int64
	var unread int
	_ = db.QueryRow(`SELECT read_through, marked_unread FROM chat WHERE jid = 'dm-alice'`).Scan(&through, &unread)
	if through < 1_700_000_005_000 || unread != 0 {
		t.Fatalf("read_through %d marked_unread %d", through, unread)
	}

	h.remote(remoteText("dm-alice", alice, "m3", "hello?", 1_700_000_009_000))
	h.waitFor(0, isMessage("m3"))
	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("second mark_read: %v", r)
	}
	got = currentFake().lastRead.Load()
	if !got.LastRead.Equal(time.UnixMilli(1_700_000_005_000)) || got.ExactMessage.ID != "m3" {
		t.Fatalf("second mark reads %v..%v (%s), want from m2 to m3", got.LastRead, got.ReadUpTo, got.ExactMessage.ID)
	}
	// Marking read again with nothing new still reaches the network rather than being a no-op.
	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("third mark_read: %v", r)
	}
	if got = currentFake().lastRead.Load(); !got.ReadUpTo.After(got.LastRead) {
		t.Fatalf("repeat mark is a no-op for Signal and Meta: %v..%v", got.LastRead, got.ReadUpTo)
	}
	if n := currentFake().readRecs.Load(); n != 3 {
		t.Fatalf("network got %d read receipts, want 3", n)
	}
	// No connector here takes "mark as unread"; it answers unsupported rather than pretending.
	if r := h.command(map[string]any{"cmd": "mark_unread", "chat": "dm-alice"}); r["ok"] != false || r["error"] != "unsupported" {
		t.Fatalf("mark_unread: %v", r)
	}
}

func TestUnsupportedVerbsAnswerUnsupported(t *testing.T) {
	h := serve(t, t.TempDir(), func() *fakeConnector { return &fakeConnector{minimal: true} })
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))
	path := filepath.Join(t.TempDir(), "a.pdf")
	_ = os.WriteFile(path, []byte("%PDF"), 0o600)
	for _, cmd := range []map[string]any{
		{"cmd": "react", "chat": "dm-alice", "target": "m1", "emoji": "👍"},
		{"cmd": "edit", "chat": "dm-alice", "target": "m1", "text": "x"},
		{"cmd": "unsend", "chat": "dm-alice", "target": "m1"},
		{"cmd": "send", "chat": "dm-alice", "text": "x", "reply_to": "m1"},
		{"cmd": "send_file", "chat": "dm-alice", "path": path},
		{"cmd": "mark_read", "chat": "dm-alice"},
	} {
		r := h.command(cmd)
		if r["ok"] != false || r["error"] != "unsupported" {
			t.Fatalf("%v: %v", cmd["cmd"], r)
		}
	}
	// A plain send still works.
	if r := h.command(map[string]any{"cmd": "send", "chat": "dm-alice", "text": "plain"}); r["ok"] != true {
		t.Fatalf("plain send: %v", r)
	}
}

func TestTwoDatabaseRule(t *testing.T) {
	for _, only := range []string{"bridge.db", "messages.sqlite"} {
		t.Run(only, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, only), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, verb := range []string{"status", "serve"} {
				var out bytes.Buffer
				code := run([]string{"--network", testNetworkName, "--dir", dir, verb}, strings.NewReader(""), &out, io.Discard)
				if code != 1 || !strings.Contains(out.String(), `"code":"store_mismatch"`) {
					t.Fatalf("%s with only %s: exit %d, %s", verb, only, code, out.String())
				}
			}
			// Logout clears the mismatched pair.
			var out bytes.Buffer
			if code := run([]string{"--network", testNetworkName, "--dir", dir, "logout"}, strings.NewReader(""), &out, io.Discard); code != 0 {
				t.Fatalf("logout: exit %d %s", code, out.String())
			}
			if _, err := os.Stat(filepath.Join(dir, only)); !os.IsNotExist(err) {
				t.Fatalf("%s survived logout", only)
			}
		})
	}
}

func TestLoginPersistsAndLogoutWipes(t *testing.T) {
	dir := t.TempDir()
	h := serve(t, dir, nil)
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))
	_ = h.in.Close()
	if code := <-h.code; code != 0 {
		t.Fatalf("serve exit %d", code)
	}
	h.code <- 0 // for the cleanup

	var out bytes.Buffer
	if code := run([]string{"--network", testNetworkName, "--dir", dir, "status"}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("status exit %d", code)
	}
	if !strings.Contains(out.String(), `"logged_in":true`) {
		t.Fatalf("status after restart: %s", out.String())
	}
	out.Reset()
	if code := run([]string{"--network", testNetworkName, "--dir", dir, "chats"}, strings.NewReader(""), &out, io.Discard); code != 0 || !strings.Contains(out.String(), `"jid":"dm-alice"`) {
		t.Fatalf("chats: exit %d %s", code, out.String())
	}
	out.Reset()
	if code := run([]string{"--network", testNetworkName, "--dir", dir, "logout"}, strings.NewReader(""), &out, io.Discard); code != 0 {
		t.Fatalf("logout exit %d %s", code, out.String())
	}
	for _, name := range []string{"bridge.db", "messages.sqlite"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s survived logout", name)
		}
	}
}

func TestStoreRefusesAnotherNetwork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if s, err := OpenMessageStore(path, "signal"); err == nil {
		_ = s.Close()
		t.Fatal("a telegram store opened as signal")
	}
}

func TestStorePutKeepsEditsAndDeletes(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), "fake")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	base := Message{ChatJID: "c", ID: "1", SenderJID: "a", Timestamp: 10, Kind: "text", Text: "orig"}
	if isNew, err := s.Put(ctx, base); err != nil || !isNew {
		t.Fatalf("put: %v %v", isNew, err)
	}
	if _, err := s.Edit(ctx, "c", "1", "edited", "", 20); err != nil {
		t.Fatal(err)
	}
	if isNew, _ := s.Put(ctx, base); isNew {
		t.Fatal("replay reported as new")
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.Text != "edited" || m.EditedAt != 20 {
		t.Fatalf("replay undid the edit: %+v", m)
	}
	if _, err := s.Delete(ctx, "c", "1"); err != nil {
		t.Fatal(err)
	}
	_, _ = s.Put(ctx, base)
	if m, _, _ := s.Get(ctx, "c", "1"); !m.Deleted || m.Text != "" {
		t.Fatalf("replay undid the delete: %+v", m)
	}
	// A reaction never moves the chat's last_message_at.
	_, _ = s.Put(ctx, Message{ChatJID: "c", ID: "r", Timestamp: 99, Kind: "reaction", Text: "x", TargetID: "1"})
	chats, _ := s.Chats(ctx, 10)
	if len(chats) != 1 || chats[0].LastMessageAt != 10 {
		t.Fatalf("chats: %+v", chats)
	}
}

// Every compiled-in connector accepts the helper's configuration and survives Init and Start
// inside a real bridge (`status` opens one). No login exists, so nothing connects: each
// connector's Start only upgrades its own tables.
func TestCompiledConnectorsOpen(t *testing.T) {
	t.Setenv("BARTLEBY_TELEGRAM_API_ID", "")
	t.Setenv("BARTLEBY_TELEGRAM_API_HASH", "")
	secretsFile := filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(secretsFile, []byte(`{"api_id": 12345, "api_hash": "0123456789abcdef0123456789abcdef"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range compiledNetworks() {
		t.Run(name, func(t *testing.T) {
			n := networks[name]
			unavailable, err := configureConnector(n, n.New(), Secrets{})
			if err != nil {
				t.Fatalf("configure: %v", err)
			}
			args := []string{"--network", name, "--dir", t.TempDir(), "status"}
			if name == "telegram" {
				if unavailable == "" {
					t.Fatal("telegram without api_id/api_hash must report login unavailable")
				}
				var out bytes.Buffer
				if code := run(args, strings.NewReader(""), &out, io.Discard); code != 0 || !strings.Contains(out.String(), `"login_unavailable"`) {
					t.Fatalf("telegram status without secrets: exit %d %s", code, out.String())
				}
				args = append([]string{"--config", secretsFile}, args...)
				args[len(args)-2] = t.TempDir()
			} else if unavailable != "" {
				t.Fatalf("unavailable: %s", unavailable)
			}
			var out bytes.Buffer
			if code := run(args, strings.NewReader(""), &out, io.Discard); code != 0 ||
				!strings.Contains(out.String(), `"logged_in":false`) || strings.Contains(out.String(), "login_unavailable") {
				t.Fatalf("status: exit %d %s", code, out.String())
			}
		})
	}
}

func TestStatusIsPassive(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	if code := run([]string{"--network", testNetworkName, "--dir", dir, "status"}, strings.NewReader(""), &out, io.Discard); code != 0 ||
		!strings.Contains(out.String(), `"logged_in":false`) {
		t.Fatalf("status in empty dir: exit %d %s", code, out.String())
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := []string{}
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("status created files in an empty directory: %v", names)
	}

	// Status runs beside a serving helper, which holds the lock.
	h := serve(t, dir, nil)
	h.loginPhone()
	out.Reset()
	if code := run([]string{"--network", testNetworkName, "--dir", dir, "status"}, strings.NewReader(""), &out, io.Discard); code != 0 ||
		!strings.Contains(out.String(), `"logged_in":true`) {
		t.Fatalf("status beside serve: exit %d %s", code, out.String())
	}
}

// Each real network offers exactly one sign-in, and the connector still has it under that ID: an
// upgrade that renames a flow fails here instead of leaving an empty Connect sheet.
func TestEachNetworkOffersOneSignIn(t *testing.T) {
	for _, name := range compiledNetworks() {
		n := networks[name]
		if name == testNetworkName {
			continue
		}
		offered := n.offeredFlows(n.New().GetLoginFlows())
		if len(offered) != 1 || len(n.LoginFlows) != 1 || offered[0].ID != n.LoginFlows[0] {
			t.Errorf("%s offers %v, want exactly %v", name, offered, n.LoginFlows)
		}
	}
}

func TestLeaveGroupUsesOwnMembership(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	for _, chat := range []string{"dm-alice", "book-club", "refused-group"} {
		h.remote(remoteText(networkid.PortalID(chat), alice, "msg-"+chat, "fixture", 1_700_000_000_000))
		h.waitFor(0, isMessage("msg-"+chat))
	}
	if r := h.command(map[string]any{"cmd": "leave_group", "chat": "dm-alice"}); r["ok"] != false {
		t.Fatal(r)
	}
	if r := h.command(map[string]any{"cmd": "leave_group", "chat": "refused-group"}); r["ok"] != false || r["error"] != "provider refused leave" {
		t.Fatal(r)
	}
	var failedMarkers int
	if err := h.store().QueryRow("SELECT count(*) FROM left_group").Scan(&failedMarkers); err != nil || failedMarkers != 0 {
		t.Fatalf("failed leave modified local membership: %d %v", failedMarkers, err)
	}
	if r := h.command(map[string]any{"cmd": "leave_group", "chat": "book-club"}); r["ok"] != true || r["chat"] != "book-club" {
		t.Fatal(r)
	}
	var count int
	if err := h.store().QueryRow("SELECT count(*) FROM left_group WHERE jid = 'book-club'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("membership marker %d: %v", count, err)
	}
}

func TestTelegramLeaveRejectsTopicsAndDirectMessages(t *testing.T) {
	for _, id := range []networkid.PortalID{"chat:13", "channel:42"} {
		if !telegramGroupPortal(id) {
			t.Fatal(id)
		}
	}
	for _, id := range []networkid.PortalID{"user:13", "channel:1:5", "channel:1:-1", "chat:-2", "chat:1/99", "channel:", "channel:0"} {
		if telegramGroupPortal(id) {
			t.Fatal(id)
		}
	}
}
