package main

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"go.mau.fi/mautrix-signal/pkg/msgconv/signalfmt"
	"go.mau.fi/mautrix-signal/pkg/signalmeow/protobuf/signalpb"
	"go.mau.fi/mautrix-telegram/pkg/connector/telegramfmt"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"maunium.net/go/mautrix/event"
)

// The connectors' own formatters produce these. Telegram and Signal send bold as an entity or a
// body range beside plain text, so the plain body never carries markup; without the HTML the
// formatting is lost (Alex, build 166). The Swift side's fixtures are these strings.
func telegramBold() *event.MessageEventContent {
	return telegramfmt.Parse(context.Background(), "ship it **now** and bold\nnext line",
		[]tg.MessageEntityClass{&tg.MessageEntityItalic{Offset: 0, Length: 4}, &tg.MessageEntityBold{Offset: 20, Length: 4}},
		telegramfmt.FormatParams{})
}

func signalBold() *event.MessageEventContent {
	start, length := uint32(0), uint32(4)
	return signalfmt.Parse(context.Background(), "bold & <plain>", []*signalpb.BodyRange{{
		Start: &start, Length: &length,
		AssociatedValue: &signalpb.BodyRange_Style_{Style: signalpb.BodyRange_BOLD},
	}}, &signalfmt.FormatParams{})
}

func TestConnectorFormattingIsStoredBesideThePlainBody(t *testing.T) {
	tgContent, sigContent := telegramBold(), signalBold()
	if tgContent.Body != "ship it **now** and bold\nnext line" || sigContent.Body != "bold & <plain>" {
		t.Fatalf("plain bodies changed: %q %q", tgContent.Body, sigContent.Body)
	}
	const tgHTML = "<em>ship</em> it **now** and <strong>bold</strong><br/>next line"
	const sigHTML = "<strong>bold</strong> &amp; &lt;plain&gt;"
	if tgContent.FormattedBody != tgHTML || sigContent.FormattedBody != sigHTML {
		t.Fatalf("connector html: %q %q", tgContent.FormattedBody, sigContent.FormattedBody)
	}

	a := &Adapter{}
	var tgRow, sigRow Message
	a.summarizeInto(&tgRow, event.EventMessage, tgContent)
	a.summarizeInto(&sigRow, event.EventMessage, sigContent)
	if tgRow.HTML != tgHTML || sigRow.HTML != sigHTML {
		t.Fatalf("summarized html: %q %q", tgRow.HTML, sigRow.HTML)
	}
	// Unformatted text stores none.
	var plain Message
	a.summarizeInto(&plain, event.EventMessage, &event.MessageEventContent{MsgType: event.MsgText, Body: "hi"})
	if plain.HTML != "" {
		t.Fatalf("plain html: %q", plain.HTML)
	}

	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), "telegram")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tgRow.ChatJID, tgRow.ID, tgRow.Timestamp = "c", "1", 10
	if _, err := s.Put(ctx, tgRow); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.HTML != tgHTML || m.Text != tgContent.Body {
		t.Fatalf("stored: %+v", m)
	}
	if _, err := s.Edit(ctx, "c", "1", "plain now", "", 20); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.HTML != "" || m.Text != "plain now" {
		t.Fatalf("edit kept stale html: %+v", m)
	}
	if _, err := s.Delete(ctx, "c", "1"); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.HTML != "" {
		t.Fatalf("delete kept html: %+v", m)
	}
}

// ANT-1223: a document keeps its file name and what was written with it. Red check: without the
// caption column the words are nowhere in the store, and an edit replaces the file name.
func TestADocumentKeepsItsNameAndItsCaption(t *testing.T) {
	a := &Adapter{}
	var row, bare Message
	a.summarizeInto(&row, event.EventMessage, &event.MessageEventContent{
		MsgType: event.MsgFile, FileName: "Invitation.pdf", Body: "see you there",
		Format: event.FormatHTML, FormattedBody: "see <strong>you</strong> there",
	})
	if row.Text != "Invitation.pdf" || row.Caption != "see you there" || row.HTML != "see <strong>you</strong> there" {
		t.Fatalf("captioned document: %+v", row)
	}
	// LinkedIn puts the name in the body and sets no file name.
	a.summarizeInto(&bare, event.EventMessage, &event.MessageEventContent{MsgType: event.MsgFile, Body: "Invitation.pdf"})
	if bare.Text != "Invitation.pdf" || bare.Caption != "" {
		t.Fatalf("bare document: %+v", bare)
	}

	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), "telegram")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	row.ChatJID, row.ID, row.Timestamp = "c", "1", 10
	if _, err := s.Put(ctx, row); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Edit(ctx, "c", "1", "see you Friday", "", 20); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.Text != "Invitation.pdf" || m.Caption != "see you Friday" || m.HTML != "" {
		t.Fatalf("edited document: %+v", m)
	}
	if _, err := s.Delete(ctx, "c", "1"); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := s.Get(ctx, "c", "1"); m.Text != "" || m.Caption != "" {
		t.Fatalf("delete kept the words: %+v", m)
	}
}

// A bridge-2 store gains the column on open and keeps its rows.
func TestHTMLColumnMigratesABridge2Store(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path, "signal")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Put(context.Background(), Message{ChatJID: "c", ID: "1", Timestamp: 1, Kind: "text", Text: "old"}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`ALTER TABLE message DROP COLUMN html`, `ALTER TABLE message DROP COLUMN caption`, `UPDATE meta SET value='bridge-2' WHERE key='schema_version'`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err = OpenMessageStore(path, "signal")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, ok, err := s.Get(context.Background(), "c", "1")
	if err != nil || !ok || m.Text != "old" || m.HTML != "" {
		t.Fatalf("after migration: %+v %v %v", m, ok, err)
	}
	var version string
	_ = s.db.QueryRow(`SELECT value FROM meta WHERE key='schema_version'`).Scan(&version)
	if version != "bridge-4" {
		t.Fatalf("schema %q", version)
	}
}
