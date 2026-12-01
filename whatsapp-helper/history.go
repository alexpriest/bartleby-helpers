package main

import (
	"flag"
	"io"
	"time"
)

// HistoryLimit is how much history WhatsApp brings in, Bartleby's per-network import choice
// (Alex, 2026-11-30). Bartleby resolves the choice to a date when the person connects and passes
// it on every launch.
//
// WhatsApp history comes from the phone at pairing (and later on demand). Two levers:
//   - the companion's HistorySyncConfig.RecentSyncDaysLimit asks the phone for no more than that
//     many days, which saves the transfer; the phone treats it as a guide, not a promise;
//   - SinceMS drops anything older when a history sync is recorded, so a phone that sends more
//     still never leaves an older row.
type HistoryLimit struct {
	SinceMS  int64
	Backfill bool
}

var everythingHistory = HistoryLimit{Backfill: true}

// syncDays is what to ask the phone for, or nil to leave its default.
func (l HistoryLimit) syncDays(now time.Time) *uint32 {
	if !l.Backfill {
		one := uint32(1)
		return &one
	}
	if l.SinceMS <= 0 {
		return nil
	}
	span := now.Sub(time.UnixMilli(l.SinceMS))
	days := uint32(span.Hours()/24) + 1
	return &days
}

// keeps says whether a history message at ms survives the cutoff.
func (l HistoryLimit) keeps(ms int64) bool {
	return l.SinceMS <= 0 || ms <= 0 || ms >= l.SinceMS
}

func addHistoryFlags(fs *flag.FlagSet) (since *int64, backfill *bool) {
	since = fs.Int64("history-since", 0, "drop history older than this unix time in milliseconds (0 keeps everything)")
	backfill = fs.Bool("history-backfill", true, "ask the phone for its history when pairing")
	return since, backfill
}

func parseHistoryFlags(args []string) (HistoryLimit, error) {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	since, backfill := addHistoryFlags(fs)
	if err := fs.Parse(args); err != nil {
		return HistoryLimit{}, err
	}
	return HistoryLimit{SinceMS: *since, Backfill: *backfill}, nil
}
