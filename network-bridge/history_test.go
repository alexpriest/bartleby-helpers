package main

import (
	"context"
	"path/filepath"
	"testing"
)

// "Only new messages" asks the connector for no initial history; catch-up still runs, because
// what arrives while the helper is away is new. Red check: ignore Backfill in backfillConfig.
func TestOnlyNewMessagesAsksForNoInitialHistory(t *testing.T) {
	cfg := HistoryLimit{Backfill: false}.backfillConfig()
	if cfg.MaxInitialMessages != 0 {
		t.Fatalf("MaxInitialMessages = %d, want 0", cfg.MaxInitialMessages)
	}
	if cfg.MaxCatchupMessages != BackfillMessagesPerChat {
		t.Fatalf("MaxCatchupMessages = %d, want %d", cfg.MaxCatchupMessages, BackfillMessagesPerChat)
	}
	if got := everythingHistory.backfillConfig().MaxInitialMessages; got != BackfillMessagesPerChat {
		t.Fatalf("with no limit MaxInitialMessages = %d, want %d", got, BackfillMessagesPerChat)
	}
	if bridgeConfig(everythingHistory).Backfill.MaxInitialMessages != BackfillMessagesPerChat {
		t.Fatal("bridgeConfig does not carry the history limit")
	}
}

// A date cutoff drops older rows where every message is written. Red check: remove the check in Put.
func TestStoreDropsMessagesOlderThanTheCutoff(t *testing.T) {
	store, err := OpenMessageStore(filepath.Join(t.TempDir(), "messages.sqlite"), testNetworkName)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetHistorySince(2_000)
	ctx := context.Background()
	older := Message{ChatJID: "dm-alice", ID: "old", SenderJID: "alice", Timestamp: 1_999, Kind: "text", Text: "x"}
	newer := Message{ChatJID: "dm-alice", ID: "new", SenderJID: "alice", Timestamp: 2_000, Kind: "text", Text: "y"}
	if isNew, err := store.Put(ctx, older); err != nil || isNew {
		t.Fatalf("an older message was stored: isNew=%v err=%v", isNew, err)
	}
	if isNew, err := store.Put(ctx, newer); err != nil || !isNew {
		t.Fatalf("a message at the cutoff was dropped: isNew=%v err=%v", isNew, err)
	}
	if store.HasRow(ctx, "dm-alice", "old") {
		t.Fatal("the older row exists")
	}
}

// The flags Bartleby passes reach the helper. Red check: drop the flags from run.
func TestHistoryFlagsParse(t *testing.T) {
	limit, err := parseHistoryFlags([]string{"--history-since", "1700000000000", "--history-backfill=false"})
	if err != nil {
		t.Fatal(err)
	}
	if limit.SinceMS != 1_700_000_000_000 || limit.Backfill {
		t.Fatalf("got %+v", limit)
	}
	none, err := parseHistoryFlags(nil)
	if err != nil || none != everythingHistory {
		t.Fatalf("no flags gave %+v, %v; want %+v", none, err, everythingHistory)
	}
}
