package main

import (
	"context"
	"slices"
	"sync"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
)

// A network whose connector has no HandleMarkedUnread can still take `U` through its own hook
// (Telegram's, net_telegram.go), and reading clears it the same way.
func TestMarkUnreadUsesTheNetworksHook(t *testing.T) {
	var mu sync.Mutex
	var calls []bool
	n := networks[testNetworkName]
	n.MarkUnread = func(ctx context.Context, client bridgev2.NetworkAPI, portal *bridgev2.Portal, unread bool) error {
		mu.Lock()
		defer mu.Unlock()
		if string(portal.ID) != "dm-alice" {
			t.Errorf("hook got portal %q", portal.ID)
		}
		calls = append(calls, unread)
		return nil
	}
	defer func() { n.MarkUnread = nil }()

	h := serve(t, t.TempDir(), nil)
	h.loginPhone()
	db := h.store()
	h.remote(remoteText("dm-alice", alice, "m1", "hi", 1_700_000_000_000))
	h.waitFor(0, isMessage("m1"))

	if r := h.command(map[string]any{"cmd": "mark_unread", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_unread: %v", r)
	}
	var unread int
	_ = db.QueryRow(`SELECT marked_unread FROM chat WHERE jid = 'dm-alice'`).Scan(&unread)
	if unread != 1 {
		t.Fatalf("marked_unread %d after mark_unread", unread)
	}
	if r := h.command(map[string]any{"cmd": "mark_read", "chat": "dm-alice"}); r["ok"] != true {
		t.Fatalf("mark_read: %v", r)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(calls, []bool{true, false}) {
		t.Fatalf("hook calls %v, want [true false]", calls)
	}
}
