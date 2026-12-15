//go:build bridge_telegram

package main

import (
	"context"
	"testing"

	"go.mau.fi/mautrix-telegram/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
)

// `U` reaches Telegram through the network's MarkUnread hook (Alex, 2026-12-14). Upstream's client
// has no HandleMarkedUnread, so the hook reads its MTProto client by reflection; this fails the
// tests the day upstream renames that field, instead of `U` quietly going nowhere.
func TestTelegramMarkUnreadFindsTheConnectorsClient(t *testing.T) {
	n := networks["telegram"]
	if n == nil || n.MarkUnread == nil {
		t.Fatal("Telegram registers no MarkUnread hook")
	}
	if _, found := telegramAPIClient(&connector.TelegramClient{}); !found {
		t.Fatal("TelegramClient has no `client *telegram.Client` field any more; telegramMarkUnread can't reach the API")
	}
	// Before it connects there is no client: an error, never a panic, and nothing is sent.
	portal := &bridgev2.Portal{Portal: &database.Portal{}}
	portal.ID = "user:42"
	if err := n.MarkUnread(context.Background(), &connector.TelegramClient{}, portal, true); err == nil || err.Error() != "telegram is not connected" {
		t.Fatalf("unconnected mark: %v", err)
	}
}
