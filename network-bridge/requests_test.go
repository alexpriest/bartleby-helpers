package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func requestStore(t *testing.T, network string) *MessageStore {
	t.Helper()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "m.sqlite"), network)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
func requestFlag(t *testing.T, s *MessageStore, chat string, want bool) {
	t.Helper()
	var got bool
	if err := s.db.QueryRow(`SELECT message_request FROM chat WHERE jid=?`, chat).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("request(%s)=%v want %v", chat, got, want)
	}
}
func TestTelegramRequests(t *testing.T) {
	ctx := context.Background()
	s := requestStore(t, "telegram")
	a := NewAdapter(t.TempDir(), s, NewEmitter(io.Discard))
	a.isContact = func(_ context.Context, user string) (bool, error) { return user == "friend", nil }
	for _, tt := range []struct {
		chat, other string
		group, want bool
	}{{"user:9", "9", false, true}, {"user:777000", "777000", false, false}, {"user:8", "friend", false, false}, {"channel:1", "", true, true}} {
		s.UpsertChat(ctx, ChatInfo{JID: tt.chat, OtherUser: tt.other, IsGroup: tt.group})
		if err := a.refreshTelegramRequest(ctx, tt.chat); err != nil {
			t.Fatal(err)
		}
		requestFlag(t, s, tt.chat, tt.want)
	}
	s.Put(ctx, Message{ChatJID: "channel:1", ID: "in", SenderJID: "friend", Kind: "text", Timestamp: 1})
	a.refreshTelegramRequest(ctx, "channel:1")
	requestFlag(t, s, "channel:1", false)
	s.Put(ctx, Message{ChatJID: "user:9", ID: "out", FromMe: true, Kind: "text", Timestamp: 1})
	requestFlag(t, s, "user:9", false)
	s.UpsertChat(ctx, ChatInfo{JID: "channel:2", IsGroup: true})
	if err := a.recordRequestInviter(ctx, "channel:2", "friend"); err != nil {
		t.Fatal(err)
	}
	requestFlag(t, s, "channel:2", false)
}
func TestBridgeRequestStateAndSend(t *testing.T) {
	ctx := context.Background()
	s := requestStore(t, "signal")
	a := NewAdapter(t.TempDir(), s, NewEmitter(io.Discard))
	key := networkid.PortalKey{ID: "dm", Receiver: "me"}
	room := roomIDFor(key)
	chat := chatJID(key)
	c := &event.BridgeEventContent{Channel: event.BridgeInfoSection{MessageRequest: true}}
	_, err := a.createRoom(ctx, &mautrix.ReqCreateRoom{BeeperLocalRoomID: room, IsDirect: true, InitialState: []*event.Event{{Type: event.StateBridge, Content: event.Content{Parsed: c}}}})
	if err != nil {
		t.Fatal(err)
	}
	requestFlag(t, s, chat, true)
	c.Channel.MessageRequest = false
	a.handleState(ctx, room, event.StateBridge, &event.Content{Parsed: c})
	requestFlag(t, s, chat, false)
	c.Channel.MessageRequest = true
	a.handleState(ctx, room, event.StateBridge, &event.Content{Parsed: c})
	requestFlag(t, s, chat, true)
	s.Put(ctx, Message{ChatJID: chat, ID: "out", FromMe: true, Kind: "text", Timestamp: 1})
	requestFlag(t, s, chat, false)
}
func TestRequestMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.sqlite")
	s, err := OpenMessageStore(path, "signal")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertChat(context.Background(), ChatInfo{JID: "legacy", Name: "Kept"}); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`ALTER TABLE chat DROP COLUMN message_request`, `ALTER TABLE chat DROP COLUMN request_accepted`, `UPDATE meta SET value='bridge-1' WHERE key='schema_version'`} {
		if _, err = s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for range 2 {
		s, err = OpenMessageStore(path, "signal")
		if err != nil {
			t.Fatal(err)
		}
		var version, name string
		if err = s.db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version != SchemaVersion {
			t.Fatalf("schema=%s", version)
		}
		if err = s.db.QueryRow(`SELECT name FROM chat WHERE jid='legacy'`).Scan(&name); err != nil || name != "Kept" {
			t.Fatalf("legacy name=%s err=%v", name, err)
		}
		requestFlag(t, s, "legacy", false)
		s.Close()
	}
}

type requestClient struct {
	*fullClient
	accepts, blocks, leaves int
	fail                    bool
}

func (c *requestClient) GetCapabilities(ctx context.Context, p *bridgev2.Portal) *event.RoomFeatures {
	caps := c.fullClient.GetCapabilities(ctx, p)
	caps.ReportSpam = true
	return caps
}
func (c *requestClient) HandleMatrixAcceptMessageRequest(ctx context.Context, m *bridgev2.MatrixAcceptMessageRequest) error {
	c.accepts++
	if c.fail {
		return errors.New("remote failed")
	}
	return nil
}
func (c *requestClient) HandleMatrixBlockUser(ctx context.Context, m *bridgev2.MatrixBlockUser) error {
	if !m.Content.Block || !m.Content.ReportSpam {
		return errors.New("missing report/block flags")
	}
	c.blocks++
	if c.fail {
		return errors.New("remote failed")
	}
	return nil
}
func (c *requestClient) HandleMatrixMembership(ctx context.Context, m *bridgev2.MatrixMembershipChange) (*bridgev2.MatrixMembershipResult, error) {
	if m.Type != bridgev2.Leave || m.Target == nil {
		return nil, errors.New("missing leave/target")
	}
	c.leaves++
	if c.fail {
		return nil, errors.New("remote failed")
	}
	return nil, nil
}
func TestRequestCommands(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	ctx := context.Background()
	login := h.login()
	client := &requestClient{fullClient: login.Client.(*fullClient)}
	login.Client = client
	a := currentFake().br.Matrix.(*Adapter)
	s := a.store
	for _, tt := range []struct {
		chat, cmd   string
		group, fail bool
	}{{"accept", "accept", false, false}, {"spam", "report_spam", false, false}, {"group", "report_spam", true, false}, {"bad-accept", "accept", false, true}, {"bad-report", "report_spam", false, true}, {"bad-leave", "report_spam", true, true}} {
		t.Run(tt.chat, func(t *testing.T) {
			key := networkid.PortalKey{ID: networkid.PortalID(tt.chat), Receiver: login.ID}
			p, err := currentFake().br.GetPortalByKey(ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			p.MXID = roomIDFor(key)
			p.RoomType = database.RoomTypeDM
			if tt.group {
				p.RoomType = database.RoomTypeDefault
			}
			if err = p.Save(ctx); err != nil {
				t.Fatal(err)
			}
			chat := chatJID(key)
			if err = s.UpsertChat(ctx, ChatInfo{JID: chat, IsGroup: tt.group}); err != nil {
				t.Fatal(err)
			}
			if _, err = s.Put(ctx, Message{ChatJID: chat, ID: "incoming", Kind: "text", Timestamp: 1}); err != nil {
				t.Fatal(err)
			}
			if err = s.SetMessageRequest(ctx, chat, true); err != nil {
				t.Fatal(err)
			}
			client.fail = tt.fail
			r := h.command(map[string]any{"cmd": tt.cmd, "chat": chat})
			if r["ok"] != !tt.fail {
				t.Fatalf("%s: %v", tt.chat, r)
			}
			if tt.cmd == "accept" {
				requestFlag(t, s, chat, false)
			} else {
				var n int
				s.db.QueryRow(`SELECT COUNT(*) FROM chat WHERE jid=?`, chat).Scan(&n)
				var messages int
				s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE chat_jid=?`, chat).Scan(&messages)
				if (messages == 0) == tt.fail {
					t.Fatalf("remaining messages=%d", messages)
				}
				if (n == 0) == tt.fail {
					t.Fatalf("%s: remaining chats=%d", chat, n)
				}
			}
		})
	}
	if client.accepts != 2 || client.blocks != 2 || client.leaves != 2 {
		t.Fatalf("calls=%d,%d,%d", client.accepts, client.blocks, client.leaves)
	}
}
func TestRequestCommandsWithoutOptionalAPI(t *testing.T) {
	h := serve(t, t.TempDir(), func() *fakeConnector { return &fakeConnector{minimal: true} })
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "incoming", "hi", 1000))
	h.next("message")
	a := currentFake().br.Matrix.(*Adapter)
	chat := "dm-alice"
	if err := a.store.SetMessageRequest(context.Background(), chat, true); err != nil {
		t.Fatal(err)
	}
	r := h.command(map[string]any{"cmd": "accept", "chat": chat})
	if r["ok"] != true {
		t.Fatalf("local accept: %v", r)
	}
	requestFlag(t, a.store, chat, false)
	r = h.command(map[string]any{"cmd": "report_spam", "chat": chat})
	if r["ok"] != false || !strings.Contains(fmt.Sprint(r["error"]), testNetworkName) {
		t.Fatalf("unsupported report: %v", r)
	}
}

func TestRequestSnapshotAndContactMetadata(t *testing.T) {
	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	ctx := context.Background()
	br := currentFake().br
	a := br.Matrix.(*Adapter)
	key := networkid.PortalKey{ID: "stored", Receiver: h.login().ID}
	p, err := br.GetPortalByKey(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	p.MXID = roomIDFor(key)
	p.RoomType = database.RoomTypeDM
	p.OtherUserID = "42"
	p.MessageRequest = true
	if err = p.Save(ctx); err != nil {
		t.Fatal(err)
	}
	chat := chatJID(key)
	if err = a.store.UpsertChat(ctx, ChatInfo{JID: chat}); err != nil {
		t.Fatal(err)
	}
	if err = a.syncRequestSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	requestFlag(t, a.store, chat, true)
	if err = br.DB.Ghost.Insert(ctx, &database.Ghost{ID: "42", Metadata: map[string]any{"source_is_contact": true}}); err != nil {
		t.Fatal(err)
	}
	contact, err := a.telegramContact(ctx, "42")
	if err != nil || !contact {
		t.Fatalf("contact=%v err=%v", contact, err)
	}
	contact, err = a.telegramContact(ctx, "missing")
	if err != nil || contact {
		t.Fatalf("absent contact=%v err=%v", contact, err)
	}
}
func TestTelegramInviteState(t *testing.T) {
	ctx := context.Background()
	s := requestStore(t, "telegram")
	a := NewAdapter(t.TempDir(), s, NewEmitter(io.Discard))
	a.isContact = func(_ context.Context, user string) (bool, error) { return user == "friend", nil }
	key := networkid.PortalKey{ID: "channel:7", Receiver: "me"}
	chat := chatJID(key)
	s.UpsertChat(ctx, ChatInfo{JID: chat, IsGroup: true})
	a.refreshTelegramRequest(ctx, chat)
	requestFlag(t, s, chat, true)
	_, err := a.GhostIntent("friend").SendState(ctx, roomIDFor(key), event.StateMember, string(localUserMXID), &event.Content{Parsed: &event.MemberEventContent{Membership: event.MembershipInvite}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	requestFlag(t, s, chat, false)
}
func TestXGroupReportRefused(t *testing.T) {
	h := &Helper{network: &Network{Name: "x"}}
	c := &requestClient{fail: true}
	login := &bridgev2.UserLogin{Client: c}
	portal := &bridgev2.Portal{Portal: &database.Portal{RoomType: database.RoomTypeDefault}}
	r := h.reportSpam(context.Background(), login, portal, Command{ID: "x", Cmd: "report_spam"})
	if r["ok"] != false || !strings.Contains(fmt.Sprint(r["error"]), "x") || !strings.Contains(fmt.Sprint(r["error"]), "group") {
		t.Fatalf("refusal: %v", r)
	}
	if c.leaves != 0 {
		t.Fatal("X leave was attempted")
	}
}

func TestTelegramTopicReportRefused(t *testing.T) {
	h := &Helper{network: &Network{Name: "telegram"}}
	c := &requestClient{fail: true}
	login := &bridgev2.UserLogin{Client: c}
	portal := &bridgev2.Portal{Portal: &database.Portal{PortalKey: networkid.PortalKey{ID: "channel:123:456"}, RoomType: database.RoomTypeDefault}}
	r := h.reportSpam(context.Background(), login, portal, Command{ID: "topic", Cmd: "report_spam"})
	if r["ok"] != false || !strings.Contains(fmt.Sprint(r["error"]), "telegram") || !strings.Contains(fmt.Sprint(r["error"]), "topic") || c.leaves != 0 {
		t.Fatalf("topic refusal=%v leave calls=%d", r, c.leaves)
	}
}
