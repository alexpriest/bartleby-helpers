package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Bartleby's unread count and its "who spoke last" reads ask for one chat's newest message from
// one side. Without an index that leads with chat_jid and from_me, SQLite walks every message in
// the chat to answer them, once per chat in the index query.
var perChatSideQueries = []string{
	`SELECT MAX(timestamp) FROM message WHERE chat_jid = ? AND from_me = 1`,
	`SELECT MAX(timestamp) FROM message WHERE chat_jid = ? AND from_me = 0 AND kind NOT IN ('reaction', 'unsupported')`,
	`SELECT COUNT(*) FROM message WHERE chat_jid = ? AND from_me = 0 AND timestamp > ?`,
}

func queryPlan(t *testing.T, s *MessageStore, query string) string {
	t.Helper()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN `+query, "chat", int64(0))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	return strings.Join(plan, "; ")
}

func TestPerChatSideReadsUseTheSenderIndex(t *testing.T) {
	s := requestStore(t, "telegram")
	for _, q := range perChatSideQueries {
		if plan := queryPlan(t, s, q); !strings.Contains(plan, "message_chat_from_me_time") {
			t.Errorf("%s\nplan: %s", q, plan)
		}
	}
}

func TestAnExistingStoreGainsTheSenderIndexOnOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP INDEX IF EXISTS message_chat_from_me_time`); err != nil {
		t.Fatal(err)
	}
	_ = s.db.Close()
	s, err = OpenMessageStore(path, "telegram")
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'message_chat_from_me_time'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("index missing after reopen")
	}
}
