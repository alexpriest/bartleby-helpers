package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func waRequestFlag(t *testing.T, s *MessageStore, chat string, want bool) {
	t.Helper()
	var got bool
	if err := s.db.QueryRow(`SELECT message_request FROM chat WHERE jid=?`, chat).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("request(%s)=%v want %v", chat, got, want)
	}
}
func TestWARequests(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	for _, tt := range []struct {
		chat        string
		group, want bool
	}{{dm, false, true}, {"1@g.us", true, false}, {"5@lid", false, true}} {
		if _, err := s.Put(ctx, Message{ChatJID: tt.chat, ID: "in", Timestamp: 1, Kind: "text"}, tt.group); err != nil {
			t.Fatal(err)
		}
		waRequestFlag(t, s, tt.chat, tt.want)
	}
	s.SetPushName(ctx, dm, "Chosen name")
	waRequestFlag(t, s, dm, true)
	s.PutLID(ctx, "5@lid", dm)
	if err := s.SetAddressBookName(ctx, dm, true); err != nil {
		t.Fatal(err)
	}
	waRequestFlag(t, s, dm, false)
	// The pairing folded the privacy-ID chat into its phone-number twin (lidchats_test.go).
	var lidChats int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM chat WHERE jid = '5@lid'`).Scan(&lidChats); err != nil || lidChats != 0 {
		t.Fatalf("5@lid chats = %d, %v", lidChats, err)
	}
	s.SetAddressBookName(ctx, dm, false)
	waRequestFlag(t, s, dm, true)
	s.Put(ctx, Message{ChatJID: dm, ID: "out", Timestamp: 2, Kind: "text", FromMe: true}, false)
	waRequestFlag(t, s, dm, false)
}
func TestWARequestCommands(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	s.Put(ctx, Message{ChatJID: dm, ID: "in", Timestamp: 1, Kind: "text"}, false)
	r := h.requestCommand(ctx, "id", "accept", dm)
	if r["ok"] != true || r["id"] != "id" {
		t.Fatalf("accept: %v", r)
	}
	waRequestFlag(t, s, dm, false)
	s.Put(ctx, Message{ChatJID: dm, ID: "later", Timestamp: 2, Kind: "text"}, false)
	waRequestFlag(t, s, dm, false)
	r = h.requestCommand(ctx, "spam", "report_spam", dm)
	if r["ok"] != false {
		t.Fatalf("report: %v", r)
	}
	r = h.requestCommand(ctx, "bad", "accept", "bad@")
	if r["ok"] != false {
		t.Fatalf("bad: %v", r)
	}
}
func TestWAContactSyncRequests(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	s.Put(ctx, Message{ChatJID: dm, ID: "in", Timestamp: 1, Kind: "text"}, false)
	jid, _ := types.ParseJID(dm)
	h.handle(&events.Contact{JID: jid, Action: &waSyncAction.ContactAction{FullName: proto.String("Known")}})
	waRequestFlag(t, s, dm, false)
	h.handle(&events.Contact{JID: jid, Action: &waSyncAction.ContactAction{FirstName: proto.String("Known")}})
	waRequestFlag(t, s, dm, false)
	h.handle(&events.Contact{JID: jid, Action: &waSyncAction.ContactAction{}})
	waRequestFlag(t, s, dm, true)
}
func TestWARequestMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.sqlite")
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Put(context.Background(), Message{ChatJID: dm, ID: "legacy", Kind: "text", Timestamp: 1, FromMe: true}, false); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{`ALTER TABLE chat DROP COLUMN message_request`, `ALTER TABLE chat DROP COLUMN request_accepted`, `UPDATE meta SET value='6' WHERE key='schema_version'`} {
		if _, err = s.db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	for range 2 {
		s, err = OpenMessageStore(path)
		if err != nil {
			t.Fatal(err)
		}
		var version string
		var count int
		if err = s.db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
			t.Fatal(err)
		}
		if version != "7" {
			t.Fatalf("schema=%s", version)
		}
		if err = s.db.QueryRow(`SELECT COUNT(*) FROM message WHERE id='legacy'`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("legacy rows=%d err=%v", count, err)
		}
		waRequestFlag(t, s, dm, false)
		s.Close()
	}
}

func TestWARequestCommandStream(t *testing.T) {
	h, s := testHelper(t)
	ctx := context.Background()
	s.Put(ctx, Message{ChatJID: dm, ID: "in", Kind: "text", Timestamp: 1}, false)
	input, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	fmt.Fprintf(input, "{\"id\":\"accept\",\"cmd\":\"accept\",\"chat\":\"%s\"}\n{\"id\":\"spam\",\"cmd\":\"report_spam\",\"chat\":\"%s\"}\n", dm, dm)
	input.Seek(0, 0)
	h.out = NewEmitter(output)
	h.done = make(chan int, 1)
	h.readCommands(ctx, input)
	output.Seek(0, 0)
	dec := json.NewDecoder(output)
	results := map[string]map[string]any{}
	for {
		var r map[string]any
		if err = dec.Decode(&r); err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if r["event"] == "result" {
			results[fmt.Sprint(r["id"])] = r
		}
	}
	if results["accept"]["ok"] != true || results["spam"]["ok"] != false || !strings.Contains(fmt.Sprint(results["spam"]["error"]), "WhatsApp") {
		t.Fatalf("results=%v", results)
	}
}
