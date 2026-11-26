package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

func parseMessage(t *testing.T, raw string) *discordgo.Message {
	t.Helper()
	var m discordgo.Message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func ms(t *testing.T, rfc3339 string) int64 {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, rfc3339)
	if err != nil {
		t.Fatal(err)
	}
	return ts.UnixMilli()
}

func TestMessageRowsText(t *testing.T) {
	rows := MessageRows(parseMessage(t, `{
		"id":"1300000000000000001","channel_id":"500","type":0,"content":"hello",
		"timestamp":"2026-11-20T10:00:00.123Z",
		"author":{"id":"222","username":"alice","global_name":"Alice"}}`), "111")
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	r := rows[0]
	want := Message{ChatJID: "500", ID: "1300000000000000001", SenderJID: "222", Timestamp: ms(t, "2026-11-20T10:00:00.123Z"),
		Kind: "text", Text: "hello", PushName: "Alice"}
	if r != want {
		t.Fatalf("row = %+v\nwant  %+v", r, want)
	}
}

func TestMessageRowsOwnReplyEdited(t *testing.T) {
	rows := MessageRows(parseMessage(t, `{
		"id":"9","channel_id":"500","type":19,"content":"yes",
		"timestamp":"2026-11-20T10:00:00Z","edited_timestamp":"2026-11-20T10:05:00Z",
		"message_reference":{"message_id":"8","channel_id":"500"},
		"author":{"id":"111","username":"me"}}`), "111")
	r := rows[0]
	if !r.FromMe || r.ReplyTo != "8" || r.TargetID != "8" || r.EditedAt != ms(t, "2026-11-20T10:05:00Z") || r.Kind != "text" {
		t.Fatalf("row = %+v", r)
	}
}

func TestMessageRowsAttachmentsAreParts(t *testing.T) {
	rows := MessageRows(parseMessage(t, `{
		"id":"7","channel_id":"500","type":0,"content":"trip",
		"timestamp":"2026-11-20T10:00:00Z","author":{"id":"222","username":"alice"},
		"attachments":[
			{"id":"a1","filename":"beach.jpg","content_type":"image/jpeg","size":1000,"url":"https://cdn.discordapp.com/attachments/500/a1/beach.jpg"},
			{"id":"a2","filename":"clip.mov","size":2000,"url":"https://cdn.discordapp.com/attachments/500/a2/clip.mov"},
			{"id":"a3","filename":"notes.pdf","content_type":"application/pdf","size":3,"url":"u3"}]}`), "111")
	if len(rows) != 3 {
		t.Fatalf("%d rows, want 3: %+v", len(rows), rows)
	}
	checks := []struct{ id, kind, text, mime string }{
		{"7", "image", "trip", "image/jpeg"},
		{"7.1", "video", "", "video/quicktime"},
		{"7.2", "document", "notes.pdf", "application/pdf"},
	}
	for i, c := range checks {
		r := rows[i]
		if r.ID != c.id || r.Kind != c.kind || r.Text != c.text || r.MediaMime != c.mime || r.MediaURL == "" || r.MediaState != "" {
			t.Errorf("row %d = %+v, want %+v", i, r, c)
		}
	}
	if rows[0].MediaSize != 1000 {
		t.Errorf("size = %d", rows[0].MediaSize)
	}
}

func TestMessageRowsVoiceStickerSystemForward(t *testing.T) {
	voice := MessageRows(parseMessage(t, `{"id":"1","channel_id":"5","type":0,"flags":8192,
		"timestamp":"2026-11-20T10:00:00Z","attachments":[{"id":"a","filename":"voice-message.ogg","content_type":"audio/ogg","url":"u"}]}`), "")
	if voice[0].Kind != "audio" {
		t.Errorf("voice kind = %q", voice[0].Kind)
	}
	sticker := MessageRows(parseMessage(t, `{"id":"2","channel_id":"5","type":0,"timestamp":"2026-11-20T10:00:00Z",
		"sticker_items":[{"id":"s","name":"Wave","format_type":1}]}`), "")
	if sticker[0].Kind != "sticker" || sticker[0].Text != "Wave" {
		t.Errorf("sticker = %+v", sticker[0])
	}
	call := MessageRows(parseMessage(t, `{"id":"3","channel_id":"5","type":3,"timestamp":"2026-11-20T10:00:00Z","content":""}`), "")
	if call[0].Kind != "unsupported:call" {
		t.Errorf("call kind = %q", call[0].Kind)
	}
	fwd := MessageRows(parseMessage(t, `{"id":"4","channel_id":"5","type":0,"timestamp":"2026-11-20T10:00:00Z","content":"",
		"message_snapshots":[{"message":{"content":"forwarded words","timestamp":"2026-11-19T10:00:00Z"}}]}`), "")
	if fwd[0].Kind != "text" || fwd[0].Text != "forwarded words" {
		t.Errorf("forward = %+v", fwd[0])
	}
	if rows := MessageRows(parseMessage(t, `{"id":"5","channel_id":"5","type":0,"timestamp":"2026-11-20T10:00:00Z"}`), ""); rows != nil {
		t.Errorf("an empty message stored rows: %+v", rows)
	}
}

func TestChatFromChannel(t *testing.T) {
	dm := ChatFromChannel(&discordgo.Channel{ID: "500", Type: discordgo.ChannelTypeDM,
		Recipients: []*discordgo.User{{ID: "222", Username: "alice", GlobalName: "Alice"}}}, "111")
	if dm.IsGroup || dm.OtherUser != "222" || dm.Name != "Alice" {
		t.Errorf("dm = %+v", dm)
	}
	group := ChatFromChannel(&discordgo.Channel{ID: "600", Type: discordgo.ChannelTypeGroupDM,
		Recipients: []*discordgo.User{{ID: "222", Username: "alice"}, {ID: "333", Username: "bob"}}}, "111")
	if !group.IsGroup || group.Name != "alice, bob" || group.OtherUser != "" {
		t.Errorf("group = %+v", group)
	}
	named := ChatFromChannel(&discordgo.Channel{ID: "601", Type: discordgo.ChannelTypeGroupDM, Name: "Trip"}, "111")
	if named.Name != "Trip" {
		t.Errorf("named = %+v", named)
	}
}

func TestEmojiTextRoundTrip(t *testing.T) {
	if got := EmojiText(discordgo.Emoji{Name: "👍"}); got != "👍" || EmojiAPIName(got) != "👍" {
		t.Errorf("standard = %q / %q", got, EmojiAPIName(got))
	}
	custom := EmojiText(discordgo.Emoji{Name: "party", ID: "42"})
	if custom != "<:party:42>" || EmojiAPIName(custom) != "party:42" {
		t.Errorf("custom = %q / %q", custom, EmojiAPIName(custom))
	}
	anim := EmojiText(discordgo.Emoji{Name: "alpaca", ID: "43", Animated: true})
	if anim != "<a:alpaca:43>" || EmojiAPIName(anim) != "alpaca:43" {
		t.Errorf("animated = %q / %q", anim, EmojiAPIName(anim))
	}
}

func TestSnowflakeLess(t *testing.T) {
	if !snowflakeLess("999", "1000") || snowflakeLess("1000", "999") || snowflakeLess("5", "5") {
		t.Fatal("snowflakes must compare as numbers")
	}
}
