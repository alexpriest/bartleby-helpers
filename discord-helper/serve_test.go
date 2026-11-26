package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	selfID   = "111"
	aliceID  = "222"
	bobID    = "333"
	dmID     = "500"
	groupID  = "600"
	guildCh  = "700"
	goodTok  = "tok-good"
	aliceMsg = "1300000000000000001"
)

// discordWithDMs is a fake account: a DM with Alice (two messages, one a photo), a group DM, and
// READY naming both plus a read mark.
func discordWithDMs(t *testing.T) *fakeDiscord {
	f := newFakeDiscord(t)
	f.tokens[goodTok] = fakeUser{ID: selfID, Username: "alex", GlobalName: "Alex"}
	f.cdn["/attachments/500/a1/beach.png"] = []byte("PNG!")
	f.history[dmID] = []map[string]any{
		{"id": "1300000000000000002", "channel_id": dmID, "type": 0, "content": "see you there",
			"timestamp": "2026-11-20T10:01:00Z", "author": map[string]any{"id": selfID, "username": "alex"},
			"reactions": []map[string]any{{"count": 1, "me": true, "emoji": map[string]any{"name": "👍"}}}},
		{"id": aliceMsg, "channel_id": dmID, "type": 0, "content": "beach?",
			"timestamp": "2026-11-20T10:00:00Z", "author": map[string]any{"id": aliceID, "username": "alice", "global_name": "Alice"},
			"attachments": []map[string]any{{"id": "a1", "filename": "beach.png", "content_type": "image/png", "size": 4,
				"url": "https://cdn.discordapp.com/attachments/500/a1/beach.png"}}},
	}
	f.history[groupID] = []map[string]any{
		{"id": "1300000000000000010", "channel_id": groupID, "type": 0, "content": "plans",
			"timestamp": "2026-11-19T10:00:00Z", "author": map[string]any{"id": bobID, "username": "bob"}},
	}
	f.ready = func(token string) map[string]any {
		return map[string]any{
			"v": 9, "session_id": "sess-1", "resume_gateway_url": "wss://gateway.discord.gg/",
			"user": map[string]any{"id": selfID, "username": "alex", "global_name": "Alex"},
			"users": []map[string]any{
				{"id": aliceID, "username": "alice", "global_name": "Alice", "avatar": "avhash"},
				{"id": bobID, "username": "bob"},
			},
			"private_channels": []map[string]any{
				{"id": dmID, "type": 1, "last_message_id": "1300000000000000002", "recipient_ids": []string{aliceID}},
				{"id": groupID, "type": 3, "last_message_id": "1300000000000000010", "recipient_ids": []string{aliceID, bobID}},
			},
			"read_state": map[string]any{"version": 1, "entries": []map[string]any{
				{"id": dmID, "last_message_id": aliceMsg, "mention_count": 0},
			}},
			"guilds": []any{},
		}
	}
	f.cdn["/avatars/222/avhash.png"] = []byte("AVATAR")
	return f
}

func TestVersionVerb(t *testing.T) {
	var out bytes.Buffer
	if code := run(context.Background(), []string{"--network", "discord", "version"}, nil, &out, Env{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var v map[string]any
	_ = json.Unmarshal(out.Bytes(), &v)
	if v["event"] != "version" || v["version"] != Version || v["protocol"] != float64(2) || v["network"] != "discord" {
		t.Fatalf("version = %v", v)
	}
}

func TestOtherNetworksAreRefused(t *testing.T) {
	var out bytes.Buffer
	if code := run(context.Background(), []string{"--network", "telegram", "version"}, nil, &out, Env{}); code != 2 {
		t.Fatalf("exit %d, want 2: %s", code, out.String())
	}
}

// A logged-in serve: identify as the fork's user client with presence untouched, backfill, store
// live messages, edits, deletes and reactions, and run every command.
func TestServeLoggedIn(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	s := startServe(t, dir, f.env())

	ident := <-f.identifies
	if ident["token"] != goodTok {
		t.Errorf("identify token = %v", ident["token"])
	}
	presence, _ := ident["presence"].(map[string]any)
	// The fork's default for a user token. The helper must never change it (no "online").
	if presence["status"] != "invisible" {
		t.Errorf("identify presence = %v, want the fork's invisible", presence)
	}
	props, _ := ident["properties"].(map[string]any)
	if props["os"] != "Windows" || props["browser"] != "Chrome" || props["release_channel"] != "stable" {
		t.Errorf("identify properties = %v, want the fork's desktop-browser defaults", props)
	}

	s.waitFor("CONNECTED", isState("CONNECTED"))
	s.waitFor("backfill of the DM", func(e map[string]any) bool { return e["event"] == "backfill" && e["chat"] == dmID })
	s.waitFor("backfill of the group", func(e map[string]any) bool { return e["event"] == "backfill" && e["chat"] == groupID })
	store := readStore(t, dir)
	ctx := context.Background()

	dm, _, _ := store.Chat(ctx, dmID)
	if dm.Name != "Alice" || dm.OtherUser != aliceID || dm.IsGroup || dm.ReadThrough == 0 {
		t.Errorf("dm chat = %+v", dm)
	}
	group, _, _ := store.Chat(ctx, groupID)
	if !group.IsGroup || group.Name != "Alice, bob" {
		t.Errorf("group chat = %+v", group)
	}
	if m, found, _ := store.Get(ctx, dmID, aliceMsg); !found || m.Kind != "image" || m.Text != "beach?" || m.PushName != "Alice" {
		t.Errorf("backfilled photo = %+v found=%v", m, found)
	}
	if r, found, _ := store.Get(ctx, dmID, ReactionID("1300000000000000002", selfID)); !found || r.Text != "👍" || !r.FromMe {
		t.Errorf("own backfilled reaction = %+v found=%v", r, found)
	}
	// The photo lands in media/ and is announced again.
	s.waitFor("photo download", func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == aliceMsg && m["media_state"] == "done"
	})
	photo, _, _ := store.Get(ctx, dmID, aliceMsg)
	if data, err := os.ReadFile(filepath.Join(dir, photo.MediaPath)); err != nil || string(data) != "PNG!" {
		t.Errorf("photo file %q: %q %v", photo.MediaPath, data, err)
	}

	// Live: a new message, then its edit, a reaction, its removal, and the delete.
	f.push("MESSAGE_CREATE", map[string]any{"id": "1300000000000000020", "channel_id": dmID, "type": 0,
		"content": "on my way", "timestamp": "2026-11-20T11:00:00Z",
		"author": map[string]any{"id": aliceID, "username": "alice", "global_name": "Alice"}})
	s.waitFor("live message", func(e map[string]any) bool {
		m, _ := e["message"].(map[string]any)
		return e["event"] == "message" && m["id"] == "1300000000000000020" && m["text"] == "on my way"
	})
	f.push("MESSAGE_UPDATE", map[string]any{"id": "1300000000000000020", "channel_id": dmID, "type": 0,
		"content": "on my way!!", "timestamp": "2026-11-20T11:00:00Z", "edited_timestamp": "2026-11-20T11:01:00Z",
		"author": map[string]any{"id": aliceID, "username": "alice"}})
	s.waitFor("edit", func(e map[string]any) bool { return e["event"] == "edit" && e["id"] == "1300000000000000020" })
	if m, _, _ := store.Get(ctx, dmID, "1300000000000000020"); m.Text != "on my way!!" || m.EditedAt == 0 ||
		m.Timestamp != mustMS(t, "2026-11-20T11:00:00Z") {
		t.Errorf("edited row = %+v", m)
	}
	f.push("MESSAGE_REACTION_ADD", map[string]any{"user_id": aliceID, "channel_id": dmID,
		"message_id": "1300000000000000002", "emoji": map[string]any{"name": "😂"}})
	s.waitFor("reaction", func(e map[string]any) bool { return e["event"] == "reaction" && e["removed"] == false })
	if r, found, _ := store.Get(ctx, dmID, ReactionID("1300000000000000002", aliceID)); !found || r.Text != "😂" || r.TargetID != "1300000000000000002" {
		t.Errorf("reaction row = %+v found=%v", r, found)
	}
	f.push("MESSAGE_REACTION_REMOVE", map[string]any{"user_id": aliceID, "channel_id": dmID,
		"message_id": "1300000000000000002", "emoji": map[string]any{"name": "😂"}})
	s.waitFor("reaction removed", func(e map[string]any) bool { return e["event"] == "reaction" && e["removed"] == true })
	if _, found, _ := store.Get(ctx, dmID, ReactionID("1300000000000000002", aliceID)); found {
		t.Error("removed reaction is still stored")
	}
	f.push("MESSAGE_DELETE", map[string]any{"id": "1300000000000000020", "channel_id": dmID})
	s.waitFor("delete", func(e map[string]any) bool { return e["event"] == "delete" && e["id"] == "1300000000000000020" })
	if m, _, _ := store.Get(ctx, dmID, "1300000000000000020"); !m.Deleted || m.Text != "" {
		t.Errorf("deleted row = %+v", m)
	}
	// A guild channel's message is out of scope and never stored.
	f.push("MESSAGE_CREATE", map[string]any{"id": "1300000000000000030", "channel_id": guildCh, "guild_id": "900",
		"type": 0, "content": "server chatter", "timestamp": "2026-11-20T11:02:00Z", "author": map[string]any{"id": bobID}})

	// send: the row is in messages.sqlite before the result line is written.
	s.send(map[string]any{"id": "s1", "cmd": "send", "chat": dmID, "text": "hello Alice", "reply_to": aliceMsg})
	res := s.waitFor("send result", isResult("s1"))
	if res["ok"] != true || res["message_id"] == "" || res["timestamp_ms"] == float64(0) {
		t.Fatalf("send result = %v", res)
	}
	sentID := res["message_id"].(string)
	if m, found, _ := store.Get(ctx, dmID, sentID); !found || !m.FromMe || m.Text != "hello Alice" || m.ReplyTo != aliceMsg {
		t.Errorf("sent row = %+v found=%v", m, found)
	}
	posts := f.requestsMatching("POST", "/api/v9/channels/500/messages")
	if len(posts) == 0 || !strings.Contains(posts[len(posts)-1].Body, `"message_id":"`+aliceMsg+`"`) ||
		!strings.Contains(posts[len(posts)-1].Body, `"nonce":"`) {
		t.Errorf("send body = %+v", posts)
	}

	s.send(map[string]any{"id": "r1", "cmd": "react", "chat": dmID, "target": aliceMsg, "emoji": "❤️"})
	if res := s.waitFor("react result", isResult("r1")); res["ok"] != true {
		t.Fatalf("react = %v", res)
	}
	if r, found, _ := store.Get(ctx, dmID, ReactionID(aliceMsg, selfID)); !found || r.Text != "❤️" {
		t.Errorf("own reaction = %+v found=%v", r, found)
	}
	// A second emoji replaces the first on Discord too: remove, then add.
	s.send(map[string]any{"id": "r2", "cmd": "react", "chat": dmID, "target": aliceMsg, "emoji": "👀"})
	s.waitFor("react 2", isResult("r2"))
	if del := f.requestsMatching("DELETE", "/api/v9/channels/500/messages/"+aliceMsg+"/reactions/❤️/@me"); len(del) != 1 {
		t.Errorf("old reaction not removed on Discord: %+v", f.allRequests())
	}
	s.send(map[string]any{"id": "r3", "cmd": "react", "chat": dmID, "target": aliceMsg, "emoji": ""})
	s.waitFor("unreact", isResult("r3"))
	if _, found, _ := store.Get(ctx, dmID, ReactionID(aliceMsg, selfID)); found {
		t.Error("empty emoji did not remove the reaction")
	}

	s.send(map[string]any{"id": "e1", "cmd": "edit", "chat": dmID, "target": sentID, "text": "hello, Alice"})
	if res := s.waitFor("edit result", isResult("e1")); res["ok"] != true {
		t.Fatalf("edit = %v", res)
	}
	if m, _, _ := store.Get(ctx, dmID, sentID); m.Text != "hello, Alice" || m.EditedAt == 0 {
		t.Errorf("edited own row = %+v", m)
	}
	s.send(map[string]any{"id": "u1", "cmd": "unsend", "chat": dmID, "target": sentID})
	if res := s.waitFor("unsend result", isResult("u1")); res["ok"] != true {
		t.Fatalf("unsend = %v", res)
	}
	if m, _, _ := store.Get(ctx, dmID, sentID); !m.Deleted {
		t.Errorf("unsent row = %+v", m)
	}

	file := filepath.Join(t.TempDir(), "pic.png")
	_ = os.WriteFile(file, []byte("PIC!"), 0o600)
	s.send(map[string]any{"id": "f1", "cmd": "send_file", "chat": dmID, "path": file, "caption": "look"})
	res = s.waitFor("send_file result", isResult("f1"))
	if res["ok"] != true {
		t.Fatalf("send_file = %v", res)
	}
	if m, _, _ := store.Get(ctx, dmID, res["message_id"].(string)); m.Kind != "image" || m.Text != "look" || m.MediaState != "done" {
		t.Errorf("sent file row = %+v", m)
	} else if data, _ := os.ReadFile(filepath.Join(dir, m.MediaPath)); string(data) != "PIC!" {
		t.Errorf("sent file copy = %q", data)
	}

	// Unsupported verbs answer, never a silent no-op.
	for _, cmd := range []string{"mark_read", "mark_unread", "typing", "set_presence"} {
		s.send(map[string]any{"id": "x-" + cmd, "cmd": cmd, "chat": dmID})
		if res := s.waitFor(cmd, isResult("x-"+cmd)); res["ok"] != false || res["error"] != "unsupported" {
			t.Errorf("%s = %v", cmd, res)
		}
	}
	// Only DMs the helper has seen: never a guild channel.
	s.send(map[string]any{"id": "g1", "cmd": "send", "chat": guildCh, "text": "hi"})
	if res := s.waitFor("guild send", isResult("g1")); res["ok"] != false {
		t.Errorf("send to a guild channel = %v", res)
	}
	s.send(map[string]any{"id": "st", "cmd": "status"})
	if res := s.waitFor("status", isResult("st")); res["logged_in"] != true || res["remote_id"] != selfID || res["connected"] != true {
		t.Errorf("status = %v", res)
	}

	if store.Meta(ctx, metaBackfilled) != "1" {
		t.Error("backfill not marked done")
	}
	if store.HasChat(ctx, guildCh) {
		t.Error("a guild channel was stored")
	}
	for _, r := range f.allRequests() {
		if reason := Forbidden(r.Method, "discord.com", r.Path); reason != "" {
			t.Errorf("the fake saw a forbidden request %s %s (%s)", r.Method, r.Path, reason)
		}
	}
	_ = s.stdin.Close()
	if code := s.waitExit(); code != 0 {
		t.Errorf("exit %d after stdin closed, want 0", code)
	}
}

func mustMS(t *testing.T, s string) int64 {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, s)
	if err != nil {
		t.Fatal(err)
	}
	return ts.UnixMilli()
}

// A dropped gateway is TRANSIENT_DISCONNECT, and the resumed session is CONNECTED again.
func TestServeTransientDisconnectResumes(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	s := startServe(t, dir, f.env())
	s.waitFor("CONNECTED", isState("CONNECTED"))
	f.gwClose <- websocket.StatusGoingAway
	s.waitFor("TRANSIENT_DISCONNECT", isState("TRANSIENT_DISCONNECT"))
	select {
	case <-f.resumed:
	case <-time.After(15 * time.Second):
		t.Fatal("the client never resumed")
	}
	s.waitFor("resumed connected", func(e map[string]any) bool { return e["event"] == "connected" && e["resumed"] == true })
}

func TestServeQRLogin(t *testing.T) {
	f := discordWithDMs(t)
	f.raToken, f.raFinger, f.raUser = goodTok, "fp-xyz", fakeUser{ID: selfID, Username: "alex"}
	dir := t.TempDir()
	s := startServe(t, dir, f.env())
	flows := s.waitFor("login_flows", isEvent("login_flows"))
	if raw, _ := json.Marshal(flows["flows"]); !strings.Contains(string(raw), `"id":"qr"`) || !strings.Contains(string(raw), `"id":"token"`) {
		t.Errorf("flows = %s", raw)
	}
	s.send(map[string]any{"id": "1", "cmd": "login_start", "flow": "qr"})
	s.waitFor("login_start result", isResult("1"))
	step := s.waitFor("qr step", func(e map[string]any) bool { return e["event"] == "login_step" && e["step_id"] == stepQR })
	dw, _ := step["display_and_wait"].(map[string]any)
	if step["type"] != "display_and_wait" || dw["type"] != "qr" || dw["data"] != "https://discord.com/ra/fp-xyz" {
		t.Errorf("qr step = %v", step)
	}
	s.waitFor("scanned step", func(e map[string]any) bool { return e["event"] == "login_step" && e["step_id"] == stepScanned })
	done := s.waitFor("login_complete", isEvent("login_complete"))
	if done["remote_id"] != selfID || done["remote_name"] != "Alex" {
		t.Errorf("login_complete = %v", done)
	}
	s.waitFor("CONNECTED", isState("CONNECTED"))

	// The token is in session.json, 0600, and nowhere in the history.
	if mode := fileMode(t, filepath.Join(dir, SessionFileName)); mode != 0o600 {
		t.Errorf("session.json mode %o", mode)
	}
	sess, _ := LoadSession(dir)
	if sess.Token != goodTok || sess.UserID != selfID {
		t.Errorf("session = %+v", sess)
	}
	s.waitFor("backfill", isEvent("backfill"))
	for _, name := range []string{MessagesFileName, MessagesFileName + "-wal"} {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err == nil && bytes.Contains(data, []byte(goodTok)) {
			t.Errorf("%s contains the token", name)
		}
	}
	if owner := readStore(t, dir).Meta(context.Background(), metaRemoteID); owner != selfID {
		t.Errorf("store owner = %q", owner)
	}
}

func TestServeTokenLogin(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	s := startServe(t, dir, f.env())
	s.waitFor("login_flows", isEvent("login_flows"))
	s.send(map[string]any{"id": "1", "cmd": "login_start", "flow": "token"})
	step := s.waitFor("token step", func(e map[string]any) bool { return e["event"] == "login_step" && e["step_id"] == stepToken })
	if raw, _ := json.Marshal(step["user_input"]); step["type"] != "user_input" || !strings.Contains(string(raw), `"id":"token"`) {
		t.Errorf("token step = %v", step)
	}
	s.send(map[string]any{"id": "2", "cmd": "login_submit", "step_id": stepToken, "fields": map[string]string{"token": "nope"}})
	if res := s.waitFor("bad token result", isResult("2")); res["ok"] != false {
		t.Errorf("bad token = %v", res)
	}
	s.waitFor("login_failed", isEvent("login_failed"))
	if sess, _ := LoadSession(dir); sess != nil {
		t.Errorf("a rejected token was saved: %+v", sess)
	}
	s.send(map[string]any{"id": "3", "cmd": "login_submit", "step_id": stepToken, "fields": map[string]string{"token": " " + goodTok + " "}})
	if res := s.waitFor("good token result", isResult("3")); res["ok"] != true {
		t.Fatalf("good token = %v", res)
	}
	s.waitFor("login_complete", isEvent("login_complete"))
	s.waitFor("CONNECTED", isState("CONNECTED"))
	if sess, _ := LoadSession(dir); sess == nil || sess.Token != goodTok {
		t.Errorf("session = %+v", sess)
	}
}

// A token Discord rejects at startup is BAD_CREDENTIALS and exit 3. The token is forgotten, the
// account is remembered, and the next serve offers the login flows.
func TestServeBadCredentialsExits3(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, "tok-revoked", selfID)
	s := startServe(t, dir, f.env())
	s.waitFor("BAD_CREDENTIALS", isState("BAD_CREDENTIALS"))
	if code := s.waitExit(); code != 3 {
		t.Fatalf("exit %d, want 3", code)
	}
	sess, _ := LoadSession(dir)
	if sess == nil || sess.Token != "" || sess.UserID != selfID {
		t.Fatalf("session after rejection = %+v", sess)
	}
	again := startServe(t, dir, f.env())
	again.waitFor("login_flows", isEvent("login_flows"))
	// Logging in again as someone else would mix two accounts' history: refused.
	f.addToken("tok-other", fakeUser{ID: "999", Username: "other"})
	again.send(map[string]any{"id": "1", "cmd": "login_start", "flow": "token"})
	again.waitFor("token step", isEvent("login_step"))
	again.send(map[string]any{"id": "2", "cmd": "login_submit", "step_id": stepToken, "fields": map[string]string{"token": "tok-other"}})
	if res := again.waitFor("other account", isResult("2")); res["ok"] != false || res["error"] != "store_mismatch" {
		t.Errorf("other account login = %v", res)
	}
}

// The gateway's own refusal (close 4004) is BAD_CREDENTIALS too.
func TestServeGatewayAuthFailedExits3(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	// REST accepts the token, the gateway does not.
	f.gatewayRejects = true
	s := startServe(t, dir, f.env())
	<-f.identifies
	s.waitFor("BAD_CREDENTIALS", isState("BAD_CREDENTIALS"))
	if code := s.waitExit(); code != 3 {
		t.Fatalf("exit %d, want 3", code)
	}
}

func TestServeRefusesAStoreMismatch(t *testing.T) {
	dir := t.TempDir()
	_ = SaveSession(dir, &Session{Token: goodTok, UserID: selfID})
	var out bytes.Buffer
	code := run(context.Background(), []string{"--dir", dir, "serve"}, strings.NewReader(""), &out, newFakeDiscord(t).env())
	if code != 1 || !strings.Contains(out.String(), `"code":"store_mismatch"`) {
		t.Fatalf("exit %d, out %s", code, out.String())
	}
	if _, err := os.Stat(filepath.Join(dir, MessagesFileName)); err == nil {
		t.Fatal("serve created a fresh messages.sqlite instead of refusing")
	}
}

func TestLogoutDeletesBothStores(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	_ = os.MkdirAll(filepath.Join(dir, "media", "500"), 0o700)
	var out bytes.Buffer
	if code := run(context.Background(), []string{"--dir", dir, "logout"}, nil, &out, f.env()); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	for _, name := range []string{SessionFileName, MessagesFileName, "media"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s survived logout", name)
		}
	}
	if len(f.requestsMatching("POST", "/api/v9/auth/logout")) != 1 {
		t.Error("Discord was not told about the logout")
	}
	if !strings.Contains(out.String(), `"event":"logged_out"`) {
		t.Errorf("out = %s", out.String())
	}
}

func TestReadVerbs(t *testing.T) {
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	s, _ := OpenMessageStore(filepath.Join(dir, MessagesFileName))
	ctx := context.Background()
	_, _ = s.UpsertChat(ctx, Chat{JID: dmID, OtherUser: aliceID})
	_ = s.SetContact(ctx, aliceID, "Alice")
	_, _ = s.Put(ctx, Message{ChatJID: dmID, ID: "1", Timestamp: 1, Kind: "text", Text: "hi"}, false)
	_ = s.Close()
	var out bytes.Buffer
	if code := run(ctx, []string{"chats", "--dir", dir}, nil, &out, Env{}); code != 0 || !strings.Contains(out.String(), `"name":"Alice"`) {
		t.Fatalf("chats exit %d: %s", code, out.String())
	}
	out.Reset()
	if code := run(ctx, []string{"--dir", dir, "messages", dmID}, nil, &out, Env{}); code != 0 || !strings.Contains(out.String(), `"text":"hi"`) {
		t.Fatalf("messages exit %d: %s", code, out.String())
	}
	out.Reset()
	if code := run(ctx, []string{"--dir", dir, "status"}, nil, &out, Env{}); code != 0 ||
		!strings.Contains(out.String(), `"logged_in":true`) || strings.Contains(out.String(), goodTok) {
		t.Fatalf("status exit %d: %s", code, out.String())
	}
}

func TestOneServePerAccount(t *testing.T) {
	f := discordWithDMs(t)
	dir := t.TempDir()
	seedLoggedIn(t, dir, goodTok, selfID)
	s := startServe(t, dir, f.env())
	s.waitFor("CONNECTED", isState("CONNECTED"))
	var out bytes.Buffer
	if code := run(context.Background(), []string{"--dir", dir, "serve"}, strings.NewReader(""), &out, f.env()); code != 1 ||
		!strings.Contains(out.String(), "already running") {
		t.Fatalf("second serve exit %d: %s", code, out.String())
	}
}
