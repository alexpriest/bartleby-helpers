//go:build bridge_messenger

package main

import (
	"context"
	"path/filepath"
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/metaid"
)

// Marketplace threads are Meta thread type 5. Everything else is an ordinary chat.
// Red check: return "" from messengerChatLabel.
func TestMessengerLabelsMarketplaceThreads(t *testing.T) {
	cases := map[table.ThreadType]string{
		table.MARKETPLACE:         "marketplace",
		table.ONE_TO_ONE:          "",
		table.GROUP_THREAD:        "",
		table.UNKNOWN_THREAD_TYPE: "",
	}
	for threadType, want := range cases {
		if got := chatLabelFor("messenger", &metaid.PortalMetadata{ThreadType: threadType}); got != want {
			t.Errorf("thread type %d labelled %q, want %q", threadType, got, want)
		}
	}
	if got := chatLabelFor("messenger", nil); got != "" {
		t.Errorf("nil metadata labelled %q", got)
	}
}

// The label lands in messages.sqlite and comes back on the chat row the app and stdout read.
func TestChatLabelIsStoredAndListed(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), "messenger")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.UpsertChat(ctx, ChatInfo{JID: "1664273805427122", Name: "Hanna · Lovesac CitySac", IsGroup: true}); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.SetChatLabel(ctx, "1664273805427122", "marketplace"); err != nil || !changed {
		t.Fatalf("set label: changed %v, err %v", changed, err)
	}
	if changed, _ := s.SetChatLabel(ctx, "1664273805427122", "marketplace"); changed {
		t.Fatal("setting the same label again reported a change")
	}
	chats, err := s.Chats(ctx, 10)
	if err != nil || len(chats) != 1 {
		t.Fatalf("chats %v, err %v", chats, err)
	}
	if chats[0].Label != "marketplace" {
		t.Fatalf("label %q, want marketplace", chats[0].Label)
	}
}

// Facebook reports a Marketplace thread as type 5, then 2 or 0. Once labelled, a later ordinary
// reading must not clear it (Steven's stroller thread would have lost its tag at the next start).
// Red check: drop the empty-label guard in SetChatLabel.
func TestMarketplaceLabelIsSticky(t *testing.T) {
	ctx := context.Background()
	s, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), "messenger")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_ = s.UpsertChat(ctx, ChatInfo{JID: "2676381306119927", Name: "Steven · Stroller", IsGroup: true})
	if _, err := s.SetChatLabel(ctx, "2676381306119927", "marketplace"); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.SetChatLabel(ctx, "2676381306119927", chatLabelFor("messenger", &metaid.PortalMetadata{ThreadType: table.GROUP_THREAD})); err != nil || changed {
		t.Fatalf("a group reading changed the label (changed %v, err %v)", changed, err)
	}
	chats, _ := s.Chats(ctx, 10)
	if len(chats) != 1 || chats[0].Label != "marketplace" {
		t.Fatalf("label lost: %+v", chats)
	}
}
