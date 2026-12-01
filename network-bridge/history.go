package main

import (
	"flag"
	"io"

	"maunium.net/go/mautrix/bridgev2/bridgeconfig"
)

// addHistoryFlags registers --history-since (unix milliseconds; 0 keeps everything) and
// --history-backfill (false asks for no initial history) on fs.
func addHistoryFlags(fs *flag.FlagSet) (since *int64, backfill *bool) {
	since = fs.Int64("history-since", 0, "drop messages older than this unix time in milliseconds (0 keeps everything)")
	backfill = fs.Bool("history-backfill", true, "fetch initial history when a chat first appears")
	return since, backfill
}

// parseHistoryFlags reads just the history flags, for tests.
func parseHistoryFlags(args []string) (HistoryLimit, error) {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	since, backfill := addHistoryFlags(fs)
	if err := fs.Parse(args); err != nil {
		return HistoryLimit{}, err
	}
	return HistoryLimit{SinceMS: *since, Backfill: *backfill}, nil
}

// HistoryLimit is how much history a network brings in, Bartleby's per-network import choice
// ("Only new messages", "The last month", ... "Everything"; Alex, 2026-11-30). Bartleby resolves
// the choice to a date once, when the person connects, and passes it on every launch, so the
// window never slides.
//
// bridgev2 has no date cutoff for backfill, only message counts (bridgeconfig.BackfillConfig), so
// the two halves work differently:
//   - Backfill false asks the connector for no initial history at all, which saves the fetch.
//     Catch-up after a reconnect still runs: those are messages that arrived while the helper was
//     away, so they are new.
//   - SinceMS drops anything older than the date at the one place every message is written
//     (MessageStore.Put), so a connector that backfills by count still never leaves an older row.
type HistoryLimit struct {
	SinceMS  int64
	Backfill bool
}

// everythingHistory is the helper's behaviour with no history flags: the counts it always used.
var everythingHistory = HistoryLimit{Backfill: true}

func (l HistoryLimit) backfillConfig() bridgeconfig.BackfillConfig {
	initial := BackfillMessagesPerChat
	if !l.Backfill {
		initial = 0
	}
	return bridgeconfig.BackfillConfig{
		Enabled:              true,
		MaxInitialMessages:   initial,
		MaxCatchupMessages:   BackfillMessagesPerChat,
		UnreadHoursThreshold: 720,
		Threads:              bridgeconfig.BackfillThreadsConfig{MaxInitialMessages: 0},
		Queue:                bridgeconfig.BackfillQueueConfig{Enabled: false, Manual: false},
	}
}
