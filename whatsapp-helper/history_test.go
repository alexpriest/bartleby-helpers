package main

import (
	"testing"
	"time"
)

// Red check: return nil from syncDays, or keep everything in keeps.
func TestHistoryLimitAsksThePhoneForLessAndDropsOlder(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	if d := (HistoryLimit{Backfill: false}).syncDays(now); d == nil || *d != 1 {
		t.Fatalf("only new messages asks for %v days, want 1", d)
	}
	month := HistoryLimit{SinceMS: now.Add(-30 * 24 * time.Hour).UnixMilli(), Backfill: true}
	if d := month.syncDays(now); d == nil || *d != 31 {
		t.Fatalf("the last month asks for %v days, want 31", d)
	}
	if everythingHistory.syncDays(now) != nil {
		t.Fatal("everything should leave the phone's default")
	}
	if month.keeps(month.SinceMS - 1) {
		t.Fatal("a message older than the cutoff was kept")
	}
	if !month.keeps(month.SinceMS) || !everythingHistory.keeps(1) {
		t.Fatal("a message at or after the cutoff was dropped")
	}
	limit, err := parseHistoryFlags([]string{"--history-since", "5", "--history-backfill=false"})
	if err != nil || limit.SinceMS != 5 || limit.Backfill {
		t.Fatalf("flags parsed to %+v, %v", limit, err)
	}
}
