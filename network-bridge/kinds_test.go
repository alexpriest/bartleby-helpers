package main

import (
	"context"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func TestNamedMatrixKinds(t *testing.T) {
	store, err := OpenMessageStore(t.TempDir()+"/messages.sqlite", "test")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	a := &Adapter{store: store}
	cases := []struct{ typ, msgtype, body, kind, text string }{
		{"m.room.message", "m.notice", "Hello", "text", "Hello"},
		{"m.room.message", "m.emote", "waves", "text", "* Alice waves"},
		{"m.room.message", "m.location", "Park", "location", "Park"},
		{"m.room.message", "m.server_notice", "Alert", "notice", "Alert"},
		{"m.poll", "", "Question", "poll", "Question"},
		{"org.matrix.msc3381.poll.start", "", "Question", "poll", "Question"},
		{"m.call.invite", "", "", "call", "Incoming call"},
		{"m.call.answer", "", "", "call", "Answered call"},
		{"m.call.hangup", "", "", "call", "Call ended"},
		{"m.call.reject", "", "", "call", "Declined call"},
		{"m.call.candidates", "", "", "unsupported", ""},
		{"com.beeper.transcription", "", "Words", "transcription", "Words"},
		{"com.beeper.view_limited", "", "", "view_once", ""},
		{"com.beeper.message_send_status", "", "", "unsupported", ""},
		{"m.sticker", "m.sticker", "", "sticker", ""},
		{"m.room.message", "dm.filament.gallery", "Trip", "album", "Trip"},
	}
	for _, c := range cases {
		t.Run(c.typ+"/"+c.msgtype, func(t *testing.T) {
			content := &event.Content{Parsed: &event.MessageEventContent{MsgType: event.MessageType(c.msgtype), Body: c.body}}
			meta := &database.Message{ID: networkid.MessageID("1"), SenderID: networkid.UserID("alice"), Timestamp: time.Unix(1, 0)}
			if err := store.SetContactName(context.Background(), "alice", "Alice"); err != nil {
				t.Fatal(err)
			}
			row := a.messageRow(context.Background(), networkid.PortalKey{}, event.Type{Type: c.typ, Class: event.MessageEventType}, content, meta, true, false)
			if row.Kind != c.kind || row.Text != c.text {
				t.Errorf("got (%q, %q), want (%q, %q)", row.Kind, row.Text, c.kind, c.text)
			}
		})
	}
}

func TestRawMatrixSummaries(t *testing.T) {
	for _, c := range []struct {
		typ        string
		raw        map[string]any
		kind, text string
	}{
		{"org.matrix.msc3381.poll.start", map[string]any{"org.matrix.msc3381.poll.start": map[string]any{"question": map[string]any{"org.matrix.msc1767.text": "Dinner?"}}}, "poll", "Dinner?"},
		{"m.poll", map[string]any{"m.poll": map[string]any{"question": map[string]any{"m.text": "Lunch?"}}}, "poll", "Lunch?"},
		{"m.call.hangup", map[string]any{"reason": "invite_timeout"}, "call", "Missed call"},
		{"com.beeper.transcription", map[string]any{"text": "Hello"}, "transcription", "Hello"},
		{"m.poll.end", nil, "poll_update", ""},
		{"m.location", map[string]any{"body": "Park"}, "location", "Park"},
	} {
		t.Run(c.typ, func(t *testing.T) {
			var row Message
			if !summarizeMatrixEvent(&row, c.typ, &event.Content{Raw: c.raw}) || row.Kind != c.kind || row.Text != c.text {
				t.Errorf("got (%q,%q), want (%q,%q)", row.Kind, row.Text, c.kind, c.text)
			}
		})
	}
}
