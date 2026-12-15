package main

import (
	"slices"
	"testing"
)

// Reading a chat in Bartleby clears a "mark as unread" it set, the way Telegram's and LinkedIn's
// own apps clear the flag on open; a read receipt alone leaves it on the person's other devices
// (Alex, 2026-12-14). A chat that isn't marked sends no extra call.
func TestMarkReadClearsAMarkedUnreadTheConnectorTakes(t *testing.T) {
	h := serve(t, t.TempDir(), func() *fakeConnector { return &fakeConnector{takesMarkedUnread: true} })
	h.loginPhone()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))

	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_read: %v", r)
	}
	if got := currentFake().markedUnreadCalls(); len(got) != 0 {
		t.Fatalf("a chat that wasn't marked unread got %v", got)
	}
	if r := h.command(map[string]any{"cmd": "mark_unread", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_unread: %v", r)
	}
	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_read after mark_unread: %v", r)
	}
	if got := currentFake().markedUnreadCalls(); !slices.Equal(got, []bool{true, false}) {
		t.Fatalf("marked-unread calls %v, want [true false]: reading here left the flag on the other devices", got)
	}
}
