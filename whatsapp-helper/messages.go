package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// MessageStore is the helper-owned copy of the person's WhatsApp history.
//
// It plays the part chat.db plays for iMessage: the helper is its only writer, and Bartleby
// reads it read-only. WhatsApp keeps no history on a linked device beyond what the phone
// sends at pairing time and what arrives afterwards, so if this file is lost the history in
// it is lost too, until the next history sync.
type MessageStore struct {
	db *sql.DB
}

const messageSchema = `
CREATE TABLE IF NOT EXISTS left_group (
	jid TEXT PRIMARY KEY,
	left_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS chat (
	jid             TEXT PRIMARY KEY,
	name            TEXT NOT NULL DEFAULT '',
	is_group        INTEGER NOT NULL DEFAULT 0,
	last_message_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS message (
	chat_jid   TEXT NOT NULL,
	id         TEXT NOT NULL,
	sender_jid TEXT NOT NULL DEFAULT '',
	from_me    INTEGER NOT NULL DEFAULT 0,
	timestamp  INTEGER NOT NULL,
	kind       TEXT NOT NULL,
	text       TEXT NOT NULL DEFAULT '',
	push_name  TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (chat_jid, id)
);
CREATE INDEX IF NOT EXISTS message_chat_time ON message (chat_jid, timestamp);
CREATE INDEX IF NOT EXISTS message_chat_from_me_time ON message (chat_jid, from_me, timestamp);
CREATE TABLE IF NOT EXISTS contact (
	jid       TEXT PRIMARY KEY,
	push_name TEXT NOT NULL DEFAULT ''
);
-- lid_map pairs a WhatsApp privacy ID ("…@lid") with the phone-number JID it stands for, so
-- Bartleby can name a group member or a sender that WhatsApp addressed by LID. Rows only come
-- from WhatsApp itself: a message's alternate sender, a group's member list, whatsmeow's own map.
CREATE TABLE IF NOT EXISTS lid_map (
	lid TEXT PRIMARY KEY,
	pn  TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
INSERT OR IGNORE INTO meta (key, value) VALUES ('schema_version', '1');
`

func OpenMessageStore(path string) (*MessageStore, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open message store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(messageSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create message schema: %w", err)
	}
	if err := migrateAvatars(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate message store: %w", err)
	}
	if err := migrateReadState(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add read state: %w", err)
	}
	if err := migrateReactionTargets(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add reaction targets: %w", err)
	}
	if err := migrateMedia(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add media columns: %w", err)
	}
	if err := migrateAssociatedChildren(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("hide associated children: %w", err)
	}
	if err := migrateEditsAndReplies(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("add edits and replies: %w", err)
	}
	if err := migrateRequests(db); err != nil {
		db.Close()
		return nil, err
	}
	store := &MessageStore{db: db}
	if err := store.mergeSplitChats(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("merge split chats: %w", err)
	}
	if err := store.refreshRequests(context.Background()); err != nil {
		db.Close()
		return nil, err
	}
	return store, nil
}

// migrateReadState adds schema 2's read-state columns to a store made by schema 1.
//
// read_through is the newest instant (ms) the person has read the chat through, on any of their
// devices. marked_unread is WhatsApp's "Mark as unread" flag: it keeps a chat unread even when
// read_through covers its newest message. Both are the person's own state; neither is a read
// receipt, and nothing here is ever sent to the people in the chat.
func migrateReadState(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('chat')`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	_ = rows.Close()
	for _, col := range []string{"read_through", "marked_unread"} {
		if have[col] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE chat ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = db.Exec(`UPDATE meta SET value = '2' WHERE key = 'schema_version'`)
	return err
}

// migrateReactionTargets adds schema 3's target_id: for a reaction row, the ID of the message it
// reacts to, so Bartleby can show it on that message instead of as a bubble of its own (ANT-1168).
// Reaction rows stored by schema 2 have no target and stay hidden; nothing can recover one.
func migrateReactionTargets(db *sql.DB) error {
	var have int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM pragma_table_info('message') WHERE name = 'target_id'`).Scan(&have); err != nil {
		return err
	}
	if have == 0 {
		if _, err := db.Exec(`ALTER TABLE message ADD COLUMN target_id TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS message_chat_target ON message (chat_jid, target_id)`); err != nil {
		return err
	}
	_, err := db.Exec(`UPDATE meta SET value = '3' WHERE key = 'schema_version'`)
	return err
}

// migrateMedia adds schema 4's media columns. media_proto is the photo's ImageMessage as WhatsApp
// sent it: the URL, key and hashes the download needs, and nothing else. media_state is empty for a
// row with no media, 'pending' while it waits for the downloader, 'stored' for a photo kept but
// not fetched (too old to queue), 'done' once media_path names the file, and 'failed' when
// WhatsApp no longer has it or three tries failed. Photos stored by schema 3 kept no proto, so
// they stay labels; nothing can recover one but a fresh history sync.
func migrateMedia(db *sql.DB) error {
	have := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('message')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	_ = rows.Close()
	columns := []struct{ name, decl string }{
		{"media_proto", "BLOB"},
		{"media_mime", "TEXT NOT NULL DEFAULT ''"},
		{"media_path", "TEXT NOT NULL DEFAULT ''"},
		{"media_state", "TEXT NOT NULL DEFAULT ''"},
		{"media_attempts", "INTEGER NOT NULL DEFAULT 0"},
		{"media_retried", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, c := range columns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE message ADD COLUMN ` + c.name + ` ` + c.decl); err != nil {
			return err
		}
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS message_media_state ON message (media_state, timestamp)`); err != nil {
		return err
	}
	_, err = db.Exec(`UPDATE meta SET value = '4' WHERE key = 'schema_version'`)
	return err
}

// migrateAssociatedChildren is schema 5. Helpers before it stored every associated child as
// "unsupported:associatedChildMessage" and kept no proto, so Bartleby drew "A message Bartleby
// can't show yet" under photos sent in HD. Each stored one on Alex's Mac (35, 2026-11-26) followed
// a photo or video from the same sender within 11 s: an HD copy of a picture already drawn. With
// nothing left to unwrap, they become bare "unsupported", which Bartleby never draws.
func migrateAssociatedChildren(db *sql.DB) error {
	// Idempotent, like the migrations before it, which restamp the version on every open.
	if _, err := db.Exec(`UPDATE message SET kind = 'unsupported' WHERE kind = 'unsupported:associatedChildMessage'`); err != nil {
		return err
	}
	_, err := db.Exec(`UPDATE meta SET value = '5' WHERE key = 'schema_version'`)
	return err
}

// MediaQueueWindow is how far back a photo is queued for download. WhatsApp's servers drop media
// after a few weeks, so an older photo from a history sync would only fail, and the first link
// would spend its time on them.
const MediaQueueWindow = 90 * 24 * time.Hour

// PutMedia keeps a photo's download details. A photo already downloaded keeps its file; an edit
// that replays the row does not queue it again.
func (s *MessageStore) PutMedia(ctx context.Context, chat, id string, proto []byte, mime string, queue bool) error {
	state := "stored"
	if queue {
		state = "pending"
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE message SET media_proto = ?, media_mime = ?,
			media_state = CASE WHEN media_state IN ('done', 'failed', 'retrying') THEN media_state ELSE ? END
		WHERE chat_jid = ? AND id = ?`, proto, mime, state, chat, id)
	return err
}

// PendingMedia is one photo waiting for the downloader, newest first, so what the person is
// looking at lands before the backlog.
type PendingMedia struct {
	ChatJID  string
	ID       string
	Proto    []byte
	Mime     string
	Attempts int
}

func (s *MessageStore) PendingMedia(ctx context.Context, limit int) ([]PendingMedia, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_jid, id, media_proto, media_mime, media_attempts FROM message
		WHERE media_state = 'pending' ORDER BY timestamp DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingMedia
	for rows.Next() {
		var p PendingMedia
		if err := rows.Scan(&p.ChatJID, &p.ID, &p.Proto, &p.Mime, &p.Attempts); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// MediaDone records the file a photo was saved to.
func (s *MessageStore) MediaDone(ctx context.Context, chat, id, path string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE message SET media_path = ?, media_state = 'done' WHERE chat_jid = ? AND id = ?`,
		path, chat, id)
	return err
}

// MediaFailed counts a failed try. A permanent failure (WhatsApp no longer has the file) and the
// third failure of any kind stop the retries.
func (s *MessageStore) MediaFailed(ctx context.Context, chat, id string, permanent bool) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE message SET media_attempts = media_attempts + 1,
			media_state = CASE WHEN ? OR media_attempts + 1 >= 3 THEN 'failed' ELSE media_state END
		WHERE chat_jid = ? AND id = ?`, permanent, chat, id)
	return err
}

// MissingPhoto is a photo row stored without download details: one written before schema 4, or
// one whose history sync carried none. A backfill asks the phone to send its history again.
type MissingPhoto struct {
	ChatJID   string
	ID        string
	Timestamp int64
}

// MissingPhotos lists photos with no download details at or after since, newest first.
func (s *MessageStore) MissingPhotos(ctx context.Context, since int64) ([]MissingPhoto, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_jid, id, timestamp FROM message
		WHERE kind = 'image' AND media_proto IS NULL AND timestamp >= ?
		ORDER BY timestamp DESC`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MissingPhoto
	for rows.Next() {
		var m MissingPhoto
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.Timestamp); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MessageAfter is the oldest stored message in a chat newer than the instant: the anchor a
// history request names, since the phone sends what came before it.
func (s *MessageStore) MessageAfter(ctx context.Context, chat string, after int64) (Message, bool, error) {
	var m Message
	var fromMe int
	err := s.db.QueryRowContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, timestamp FROM message
		WHERE chat_jid = ? AND timestamp > ? ORDER BY timestamp ASC LIMIT 1`, chat, after).
		Scan(&m.ChatJID, &m.ID, &m.SenderJID, &fromMe, &m.Timestamp)
	if err == sql.ErrNoRows {
		return Message{}, false, nil
	}
	m.FromMe = fromMe != 0
	return m, err == nil, err
}

// RetryCandidate is a photo WhatsApp no longer has, with what a re-upload request needs.
type RetryCandidate struct {
	ChatJID   string
	ID        string
	SenderJID string
	FromMe    bool
	Proto     []byte
	Mime      string
}

// MarkMediaRetrying records that a re-upload was asked for, once per photo, ever.
func (s *MessageStore) MarkMediaRetrying(ctx context.Context, chat, id string) (RetryCandidate, bool, error) {
	var c RetryCandidate
	var fromMe, retried int
	err := s.db.QueryRowContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, media_proto, media_mime, media_retried FROM message
		WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&c.ChatJID, &c.ID, &c.SenderJID, &fromMe, &c.Proto, &c.Mime, &retried)
	if err != nil || retried != 0 || len(c.Proto) == 0 {
		return c, false, err
	}
	c.FromMe = fromMe != 0
	_, err = s.db.ExecContext(ctx, `
		UPDATE message SET media_retried = 1, media_state = 'retrying' WHERE chat_jid = ? AND id = ?`, chat, id)
	return c, err == nil, err
}

// FetchOnView is what opening a chat asks for its photos that have no file yet (build 137: photos
// older than the queue window were kept but never fetched, and a failed one was never asked
// again). A photo kept but not queued, or one that failed without a re-upload ever being asked,
// goes back in the queue with a fresh count. A photo with no download details is returned in
// bare, for a history request to the phone. A photo already downloaded, queued, waiting on a
// re-upload, or refused after one stays as it is.
func (s *MessageStore) FetchOnView(ctx context.Context, chat string, ids []string) (queued, bare []string, err error) {
	for _, id := range ids {
		var state string
		var retried int
		var hasProto bool
		err := s.db.QueryRowContext(ctx, `
			SELECT media_state, media_retried, media_proto IS NOT NULL FROM message
			WHERE chat_jid = ? AND id = ? AND kind IN ('image', 'video', 'audio')`, chat, id).
			Scan(&state, &retried, &hasProto)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return queued, bare, err
		}
		switch {
		case !hasProto && (state == "" || state == "stored"):
			bare = append(bare, id)
		case state == "stored" || (state == "failed" && retried == 0):
			if _, err := s.db.ExecContext(ctx, `
				UPDATE message SET media_state = 'pending', media_attempts = 0
				WHERE chat_jid = ? AND id = ?`, chat, id); err != nil {
				return queued, bare, err
			}
			queued = append(queued, id)
		}
	}
	return queued, bare, nil
}

// NewestTimestamp is the newest of these messages' timestamps in a chat, or 0 when none is stored.
func (s *MessageStore) NewestTimestamp(ctx context.Context, chat string, ids []string) (int64, error) {
	var newest int64
	for _, id := range ids {
		var ts int64
		err := s.db.QueryRowContext(ctx,
			`SELECT timestamp FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&ts)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, err
		}
		if ts > newest {
			newest = ts
		}
	}
	return newest, nil
}

// MediaProto is a row's stored download details and the MIME type that says which kind they are.
func (s *MessageStore) MediaProto(ctx context.Context, chat, id string) ([]byte, string, error) {
	var raw []byte
	var mime string
	err := s.db.QueryRowContext(ctx,
		`SELECT media_proto, media_mime FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&raw, &mime)
	return raw, mime, err
}

// Requeue stores refreshed download details (a re-uploaded photo's new path) and queues it again
// with a fresh count of tries.
func (s *MessageStore) Requeue(ctx context.Context, chat, id string, proto []byte) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE message SET media_proto = ?, media_state = 'pending', media_attempts = 0
		WHERE chat_jid = ? AND id = ?`, proto, chat, id)
	return err
}

// MediaState is a row's media state and file, for tests and the read verbs.
func (s *MessageStore) MediaState(ctx context.Context, chat, id string) (state, path string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT media_state, media_path FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&state, &path)
	return state, path, err
}

// ReadState is a chat's read state as the person's own devices agree on it.
type ReadState struct {
	ChatJID      string `json:"chat"`
	ReadThrough  int64  `json:"read_through_ms"`
	MarkedUnread bool   `json:"marked_unread"`
}

// MarkRead records that the chat was read through the given instant. read_through only moves
// forward, and reading a chat clears "Mark as unread", as it does on the phone.
func (s *MessageStore) MarkRead(ctx context.Context, chat string, through int64) (ReadState, error) {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, read_through, marked_unread) VALUES (?, ?, 0)
		ON CONFLICT (jid) DO UPDATE SET
			read_through = MAX(chat.read_through, excluded.read_through), marked_unread = 0`,
		chat, through); err != nil {
		return ReadState{}, err
	}
	return s.ReadState(ctx, chat)
}

// MarkUnread records the phone's "Mark as unread". read_through stays where it was.
func (s *MessageStore) MarkUnread(ctx context.Context, chat string) (ReadState, error) {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, marked_unread) VALUES (?, 1)
		ON CONFLICT (jid) DO UPDATE SET marked_unread = 1`, chat); err != nil {
		return ReadState{}, err
	}
	return s.ReadState(ctx, chat)
}

func (s *MessageStore) ReadState(ctx context.Context, chat string) (ReadState, error) {
	r := ReadState{ChatJID: chat}
	var unread int
	err := s.db.QueryRowContext(ctx,
		`SELECT read_through, marked_unread FROM chat WHERE jid = ?`, chat).Scan(&r.ReadThrough, &unread)
	r.MarkedUnread = unread != 0
	return r, err
}

// LatestMessage is the newest stored message in a chat: what a mark-read names as the point it
// read through.
func (s *MessageStore) LatestMessage(ctx context.Context, chat string) (Message, bool, error) {
	rows, err := s.Messages(ctx, chat, 1)
	if err != nil || len(rows) == 0 {
		return Message{}, false, err
	}
	return rows[0], true, nil
}

// MessageTime is a stored message's instant, for a receipt that names messages by ID.
func (s *MessageStore) MessageTime(ctx context.Context, chat, id string) (int64, bool) {
	var t int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT timestamp FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&t); err != nil {
		return 0, false
	}
	return t, true
}

func (s *MessageStore) Close() error { return s.db.Close() }

// Message is one row as the helper stores it and as it reports it on stdout.
type Message struct {
	ChatJID   string `json:"chat"`
	ID        string `json:"id"`
	SenderJID string `json:"sender"`
	FromMe    bool   `json:"from_me"`
	Timestamp int64  `json:"timestamp_ms"`
	Kind      string `json:"kind"`
	Text      string `json:"text"`
	PushName  string `json:"push_name,omitempty"`
	// TargetID is the message a reaction reacts to. Empty for every other kind.
	TargetID string `json:"target_id,omitempty"`
	// EditedAt is when the text was last edited (ms), 0 for a message never edited.
	EditedAt int64 `json:"edited_at_ms,omitempty"`
	// Deleted marks a message its sender deleted for everyone. The row stays, without its text.
	Deleted bool `json:"deleted,omitempty"`
	// ReplyTo is the ID of the message this one quotes. Empty when it quotes nothing.
	ReplyTo string `json:"reply_to,omitempty"`
}

// Put inserts or replaces a message and moves its chat's last_message_at forward, never back.
// It reports whether the row was new, so a history sync replaying a message already seen live
// does not announce it twice.
func (s *MessageStore) Put(ctx context.Context, m Message, isGroup bool) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM message WHERE chat_jid = ? AND id = ?`, m.ChatJID, m.ID,
	).Scan(&exists); err != nil {
		return false, err
	}
	// A history sync replays the original of a message edited or deleted since: the edit and
	// the deletion win, the way they do in the network bridge's store.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message (chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name, target_id,
			edited_at, deleted, reply_to)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat_jid, id) DO UPDATE SET
			kind = CASE WHEN message.deleted != 0 THEN message.kind ELSE excluded.kind END,
			text = CASE
				WHEN message.deleted != 0 THEN message.text
				WHEN message.edited_at > 0 AND excluded.edited_at = 0 THEN message.text
				ELSE excluded.text END,
			edited_at = MAX(message.edited_at, excluded.edited_at),
			target_id = excluded.target_id,
			reply_to = CASE WHEN excluded.reply_to = '' THEN message.reply_to ELSE excluded.reply_to END,
			push_name = CASE WHEN excluded.push_name = '' THEN message.push_name ELSE excluded.push_name END`,
		m.ChatJID, m.ID, m.SenderJID, boolInt(m.FromMe), m.Timestamp, m.Kind, m.Text, m.PushName, m.TargetID,
		m.EditedAt, boolInt(m.Deleted), m.ReplyTo,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat (jid, is_group, last_message_at) VALUES (?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET
			is_group = excluded.is_group,
			last_message_at = MAX(chat.last_message_at, excluded.last_message_at)`,
		m.ChatJID, boolInt(isGroup), m.Timestamp,
	); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if err := s.refreshRequests(ctx, m.ChatJID); err != nil {
		return false, err
	}
	return exists == 0, nil
}

// SetChatName records a name the phone or a history sync gave the chat. An empty name never
// overwrites a known one.
func (s *MessageStore) SetChatName(ctx context.Context, jid, name string, isGroup bool) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, name, is_group) VALUES (?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET name = excluded.name, is_group = excluded.is_group`,
		jid, name, boolInt(isGroup))
	return err
}

// SetPushName records the name a person chose for themselves in WhatsApp. It is the fallback
// name for a one-to-one chat; Bartleby prefers the person's card in Contacts when it has one.
func (s *MessageStore) SetPushName(ctx context.Context, jid, name string) error {
	if strings.TrimSpace(name) == "" || jid == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, push_name) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET push_name = excluded.push_name`, jid, name)
	return err
}

// ChatFor names the chat a one-to-one message belongs in. WhatsApp addresses a person by
// phone number at one moment and by privacy ID ("…@lid") at another, and storing each message
// under the JID it came with split one person into two chats (Miranda, 2026-12-08: Alex's send
// under her number, her reply under her privacy ID). Once lid_map pairs the two, a message joins
// whichever of the pair already has a chat, the phone number when both do. A chat that exists
// under one JID only keeps it, so Bartleby's state for that chat (keyed by JID) survives.
func (s *MessageStore) ChatFor(ctx context.Context, chat string) string {
	var twin string
	switch {
	case strings.HasSuffix(chat, "@lid"):
		err := s.db.QueryRowContext(ctx,
			`SELECT m.pn FROM lid_map m JOIN chat c ON c.jid = m.pn WHERE m.lid = ?`, chat).Scan(&twin)
		if err == nil && twin != "" {
			return twin
		}
	case strings.HasSuffix(chat, "@s.whatsapp.net"):
		err := s.db.QueryRowContext(ctx, `
			SELECT m.lid FROM lid_map m JOIN chat c ON c.jid = m.lid
			WHERE m.pn = ? AND NOT EXISTS (SELECT 1 FROM chat WHERE jid = ?)`, chat, chat).Scan(&twin)
		if err == nil && twin != "" {
			return twin
		}
	}
	return chat
}

// mergeSplitChats folds every privacy-ID chat whose phone-number twin also has a chat into
// the twin: its messages (a duplicate ID keeps the twin's row), the newest activity, the
// furthest read point and an unread mark. Idempotent; runs at open and whenever a new pairing
// arrives.
func (s *MessageStore) mergeSplitChats(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		SELECT m.lid, m.pn FROM lid_map m
		JOIN chat l ON l.jid = m.lid JOIN chat p ON p.jid = m.pn`)
	if err != nil {
		return err
	}
	var pairs [][2]string
	for rows.Next() {
		var lid, pn string
		if err := rows.Scan(&lid, &pn); err != nil {
			_ = rows.Close()
			return err
		}
		pairs = append(pairs, [2]string{lid, pn})
	}
	_ = rows.Close()
	for _, pair := range pairs {
		lid, pn := pair[0], pair[1]
		for _, statement := range []string{
			`UPDATE OR IGNORE message SET chat_jid = ?2 WHERE chat_jid = ?1`,
			`DELETE FROM message WHERE chat_jid = ?1`,
			`UPDATE chat SET
				last_message_at = MAX(last_message_at, (SELECT last_message_at FROM chat WHERE jid = ?1)),
				read_through = MAX(read_through, (SELECT read_through FROM chat WHERE jid = ?1)),
				marked_unread = MAX(marked_unread, (SELECT marked_unread FROM chat WHERE jid = ?1)),
				request_accepted = MAX(request_accepted, (SELECT request_accepted FROM chat WHERE jid = ?1)),
				name = CASE WHEN name = '' THEN (SELECT name FROM chat WHERE jid = ?1) ELSE name END
			 WHERE jid = ?2`,
			`DELETE FROM chat WHERE jid = ?1`,
		} {
			if _, err := tx.ExecContext(ctx, statement, lid, pn); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// PutLID records that a privacy ID stands for a phone-number JID. Both must be bare user JIDs:
// a LID on "lid", a phone number on "s.whatsapp.net". Anything else is ignored.
func (s *MessageStore) PutLID(ctx context.Context, lid, pn string) error {
	if !strings.HasSuffix(lid, "@lid") || !strings.HasSuffix(pn, "@s.whatsapp.net") {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO lid_map (lid, pn) VALUES (?, ?)
		ON CONFLICT (lid) DO UPDATE SET pn = excluded.pn`, lid, pn)
	if err != nil {
		return err
	}
	if err := s.mergeSplitChats(ctx); err != nil {
		return err
	}
	return s.refreshRequests(ctx, lid)
}

// UnmappedLIDs lists the privacy IDs the store holds, as senders or as chats, that lid_map
// cannot yet turn into a phone number.
func (s *MessageStore) UnmappedLIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT jid FROM (
			SELECT DISTINCT sender_jid AS jid FROM message WHERE sender_jid LIKE '%@lid'
			UNION SELECT jid FROM chat WHERE jid LIKE '%@lid'
			UNION SELECT jid FROM contact WHERE jid LIKE '%@lid'
		) WHERE jid NOT IN (SELECT lid FROM lid_map)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lids []string
	for rows.Next() {
		var lid string
		if err := rows.Scan(&lid); err != nil {
			return nil, err
		}
		lids = append(lids, lid)
	}
	return lids, rows.Err()
}

// Chat is one row of the chat list, newest first.
type Chat struct {
	JID            string `json:"jid"`
	Name           string `json:"name"`
	IsGroup        bool   `json:"is_group"`
	LastMessageAt  int64  `json:"last_message_at_ms"`
	MessageRequest bool   `json:"message_request"`
}

func (s *MessageStore) Chats(ctx context.Context, limit int) ([]Chat, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT chat.jid, COALESCE(NULLIF(chat.name, ''), contact.push_name, ''), chat.is_group, chat.last_message_at, chat.message_request
		 FROM chat LEFT JOIN contact ON contact.jid = chat.jid
		 WHERE NOT EXISTS (SELECT 1 FROM left_group WHERE left_group.jid = chat.jid)
		ORDER BY chat.last_message_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []Chat
	for rows.Next() {
		var c Chat
		var group int
		if err := rows.Scan(&c.JID, &c.Name, &group, &c.LastMessageAt, &c.MessageRequest); err != nil {
			return nil, err
		}
		c.IsGroup = group != 0
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

func (s *MessageStore) Messages(ctx context.Context, chat string, limit int) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name FROM message
		WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?`, chat, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var fromMe int
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.SenderJID, &fromMe, &m.Timestamp, &m.Kind, &m.Text, &m.PushName); err != nil {
			return nil, err
		}
		m.FromMe = fromMe != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// Summarize names readable content and recovers display text. Unknown future protobuf fields
// retain their name. Transport bookkeeping, album headers and updates handled on the original
// row return ok=false. A view-once message is a summary, never downloadable media.
func Summarize(msg *waE2E.Message) (kind, text string, ok bool) {
	if msg == nil {
		return "", "", false
	}
	msg = UnwrapContent(msg)
	if replacesShownMedia(msg) {
		return "", "", false
	}
	if kind, text, ok := specialSummary(msg); ok {
		return kind, text, true
	}
	switch {
	case msg.GetConversation() != "":
		return "text", msg.GetConversation(), true
	case msg.GetExtendedTextMessage() != nil:
		return "text", msg.GetExtendedTextMessage().GetText(), true
	case msg.GetImageMessage() != nil:
		return "image", msg.GetImageMessage().GetCaption(), true
	case msg.GetVideoMessage() != nil:
		return "video", msg.GetVideoMessage().GetCaption(), true
	case msg.GetAudioMessage() != nil:
		return "audio", "", true
	case msg.GetDocumentMessage() != nil:
		return "document", msg.GetDocumentMessage().GetFileName(), true
	case msg.GetStickerMessage() != nil:
		return "sticker", "", true
	case msg.GetContactMessage() != nil:
		return "contact", msg.GetContactMessage().GetDisplayName(), true
	case msg.GetLocationMessage() != nil:
		return "location", msg.GetLocationMessage().GetName(), true
	case msg.GetReactionMessage() != nil:
		return "reaction", msg.GetReactionMessage().GetText(), true
	case msg.GetPollCreationMessage() != nil:
		return "poll", msg.GetPollCreationMessage().GetName(), true
	case msg.GetPollCreationMessageV2() != nil:
		return "poll", msg.GetPollCreationMessageV2().GetName(), true
	case msg.GetPollCreationMessageV3() != nil:
		return "poll", msg.GetPollCreationMessageV3().GetName(), true
	case msg.GetPollCreationMessageV5() != nil:
		return "poll", msg.GetPollCreationMessageV5().GetName(), true
	case msg.GetPollCreationMessageV6() != nil:
		return "poll", msg.GetPollCreationMessageV6().GetName(), true
	case msg.GetEventMessage() != nil:
		return "event", msg.GetEventMessage().GetName(), true
	case msg.GetGroupInviteMessage() != nil:
		return "invite", msg.GetGroupInviteMessage().GetGroupName(), true
	}
	if name, found := firstContentField(msg); found {
		if hiddenFields[name] {
			return "", "", false
		}
		return "unsupported:" + name, "", true
	}
	// Nothing but context info: a history sync's system stub ("joined using this group's invite
	// link") arrives this way. WhatsApp draws those as a grey line, never as a person's bubble.
	return "", "", false
}

// hiddenFields are transport bookkeeping or updates folded into an existing message.
var hiddenFields = map[string]bool{
	"protocolMessage": true, "senderKeyDistributionMessage": true,
	"pollUpdateMessage": true, "encReactionMessage": true,
	"editedMessage": true, "fastRatchetKeySenderKeyDistributionMessage": true,
	"albumMessage": true, "messageHistoryBundle": true, "messageHistoryNotice": true,

	"placeholderMessage": true, "botTaskMessage": true, "groupRootKeyShare": true,
	"rootSecretDistributeMessage": true, "statusLinkPreviewMetadata": true, "chat": true,
	"deviceSentMessage": true, "ephemeralMessage": true, "documentWithCaptionMessage": true,
	"commentMessage": true, "associatedChildMessage": true, "statusMentionMessage": true,
	"stickerSyncRmrMessage": true, "limitSharingMessage": true, "acp2SettingMessage": true,
	"botPlatformRegistrationSuccessMessage": true, "botGroupParticipantMessage": true,
	// Secret-encrypted edits, reactions and comments. `openSecret` replaces each with what it
	// carries before Summarize runs; reaching here means it couldn't be opened, and ciphertext is
	// never a message (it showed as an "Encrypted update" bubble until 2026-12-02).
	"secretEncryptedMessage": true, "encCommentMessage": true,
	// An RSVP to an event. WhatsApp counts it on the event's card; it is never a message in the
	// chat, and its content is encrypted to the event's secret besides.
	"encEventResponseMessage": true,
}

// firstContentField names the first populated field of the message other than its context info.
func firstContentField(msg *waE2E.Message) (string, bool) {
	var name string
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.Kind() != protoreflect.MessageKind || fd.Name() == "messageContextInfo" {
			return true
		}
		name = string(fd.Name())
		return false
	})
	return name, name != ""
}

// UnwrapContent opens the wrappers whatsmeow's UnwrapRaw leaves closed. An associated child is a
// photo or video tied to another message: the HD copy of a photo already sent, or one photo of an
// album. A comment is a reply under a channel or community post. Either way the content a person
// reads is the message inside. The wrapper's context info carries over when the inner message has
// none, as UnwrapRaw does, so the association survives.
func UnwrapContent(msg *waE2E.Message) *waE2E.Message {
	for range 16 {
		var inner *waE2E.Message
		switch {
		case msg.GetDeviceSentMessage().GetMessage() != nil:
			inner = msg.GetDeviceSentMessage().GetMessage()
		case msg.GetEphemeralMessage().GetMessage() != nil:
			inner = msg.GetEphemeralMessage().GetMessage()
		case msg.GetDocumentWithCaptionMessage().GetMessage() != nil:
			inner = msg.GetDocumentWithCaptionMessage().GetMessage()
		case msg.GetAssociatedChildMessage().GetMessage() != nil:
			inner = msg.GetAssociatedChildMessage().GetMessage()
		case msg.GetCommentMessage().GetMessage() != nil:
			inner = msg.GetCommentMessage().GetMessage()
		default:
			name, _ := firstContentField(msg)
			switch name {
			case "groupMentionedMessage", "lottieStickerMessage", "botInvokeMessage", "eventCoverImage",
				"pollCreationOptionImageMessage", "groupStatusMentionMessage", "pollCreationMessageV4",
				"groupStatusMessage", "groupStatusMessageV2", "botForwardedMessage", "spoilerMessage",
				"newsletterScheduledMessage", "audioStickerMessage":
				f := msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name))
				wrapper := msg.ProtoReflect().Get(f).Message()
				child := wrapper.Descriptor().Fields().ByName("message")
				if child != nil && wrapper.Has(child) {
					inner, _ = wrapper.Get(child).Message().Interface().(*waE2E.Message)
				}
				if inner == nil {
					return &waE2E.Message{}
				}
			default:
				return msg
			}
		}
		if inner.GetMessageContextInfo() == nil && msg.GetMessageContextInfo() != nil {
			inner.MessageContextInfo = msg.GetMessageContextInfo()
		}
		msg = inner
	}
	return msg
}

// replacesShownMedia reports a second upload of a photo or video already in the chat. WhatsApp
// sends a photo in HD as two messages a second apart, the standard one and then the HD copy
// naming it as its parent; its own apps draw one picture.
func replacesShownMedia(msg *waE2E.Message) bool {
	switch msg.GetMessageContextInfo().GetMessageAssociation().GetAssociationType() {
	case waE2E.MessageAssociation_HD_IMAGE_DUAL_UPLOAD, waE2E.MessageAssociation_HD_VIDEO_DUAL_UPLOAD,
		waE2E.MessageAssociation_HEVC_VIDEO_DUAL_UPLOAD, waE2E.MessageAssociation_AV1_VIDEO_DUAL_UPLOAD,
		waE2E.MessageAssociation_STREAMED_HD_VIDEO_DUAL_UPLOAD, waE2E.MessageAssociation_MOTION_PHOTO:
		return true
	}
	return false
}

// ReactionTarget is the ID of the message a reaction reacts to, or "" for anything else.
func ReactionTarget(msg *waE2E.Message) string {
	return msg.GetReactionMessage().GetKey().GetID()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func millis(t time.Time) int64 { return t.UnixMilli() }

// sqliteDSN opens a file with foreign keys, WAL, and a busy timeout, in modernc's pragma syntax.
// WAL is what lets Bartleby read while the helper writes.
func sqliteDSN(path string) string {
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}

// migrateEditsAndReplies is schema 6, the columns the network bridge's store already has:
// edited_at (ms of the latest edit), deleted (deleted for everyone) and reply_to (the quoted
// message's ID). Rows stored before it read as never edited, present, and quoting nothing.
func migrateEditsAndReplies(db *sql.DB) error {
	have := map[string]bool{}
	rows, err := db.Query(`SELECT name FROM pragma_table_info('message')`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	_ = rows.Close()
	columns := []struct{ name, decl string }{
		{"edited_at", "INTEGER NOT NULL DEFAULT 0"},
		{"deleted", "INTEGER NOT NULL DEFAULT 0"},
		{"reply_to", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, c := range columns {
		if have[c.name] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE message ADD COLUMN ` + c.name + ` ` + c.decl); err != nil {
			return err
		}
	}
	_, err = db.Exec(`UPDATE meta SET value = '6' WHERE key = 'schema_version'`)
	return err
}

// Get reads one stored message.
func (s *MessageStore) Get(ctx context.Context, chat, id string) (Message, bool, error) {
	var m Message
	var fromMe, deleted int
	err := s.db.QueryRowContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name, target_id,
			edited_at, deleted, reply_to
		FROM message WHERE chat_jid = ? AND id = ?`, chat, id,
	).Scan(&m.ChatJID, &m.ID, &m.SenderJID, &fromMe, &m.Timestamp, &m.Kind, &m.Text, &m.PushName,
		&m.TargetID, &m.EditedAt, &deleted, &m.ReplyTo)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	m.FromMe, m.Deleted = fromMe != 0, deleted != 0
	return m, true, nil
}

// Edit replaces a stored message's text and stamps when. It reports whether the row existed.
// A deleted message stays deleted.
func (s *MessageStore) Edit(ctx context.Context, chat, id, text string, at int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET text = ?, edited_at = MAX(edited_at, ?)
		WHERE chat_jid = ? AND id = ? AND deleted = 0`, text, at, chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Delete marks a message deleted for everyone: its text goes and the row stays, so the transcript
// can say it was deleted. A downloaded file stays on disk until the chat is unlinked; Bartleby no
// longer draws it. It reports whether the row existed.
func (s *MessageStore) Delete(ctx context.Context, chat, id string, at int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET deleted = 1, text = '', edited_at = MAX(edited_at, ?)
		WHERE chat_jid = ? AND id = ?`, at, chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ContextInfo is the context a message carries: what it quotes, who it mentions. Only the kinds
// a person can quote from have one.
func ContextInfo(msg *waE2E.Message) *waE2E.ContextInfo {
	switch {
	case msg.GetExtendedTextMessage() != nil:
		return msg.GetExtendedTextMessage().GetContextInfo()
	case msg.GetImageMessage() != nil:
		return msg.GetImageMessage().GetContextInfo()
	case msg.GetVideoMessage() != nil:
		return msg.GetVideoMessage().GetContextInfo()
	case msg.GetPtvMessage() != nil:
		return msg.GetPtvMessage().GetContextInfo()
	case msg.GetAudioMessage() != nil:
		return msg.GetAudioMessage().GetContextInfo()
	case msg.GetDocumentMessage() != nil:
		return msg.GetDocumentMessage().GetContextInfo()
	case msg.GetStickerMessage() != nil:
		return msg.GetStickerMessage().GetContextInfo()
	case msg.GetContactMessage() != nil:
		return msg.GetContactMessage().GetContextInfo()
	case msg.GetLocationMessage() != nil:
		return msg.GetLocationMessage().GetContextInfo()
	}
	return nil
}

// QuotedID is the ID of the message this one replies to, or "".
func QuotedID(msg *waE2E.Message) string {
	return ContextInfo(msg).GetStanzaID()
}

func (s *MessageStore) groupMembership(ctx context.Context, jid string) (group, left bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT is_group, EXISTS (SELECT 1 FROM left_group WHERE jid = chat.jid)
		FROM chat WHERE jid = ?`, jid).Scan(&group, &left)
	return
}

func (s *MessageStore) recordGroupLeave(ctx context.Context, jid string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO left_group(jid, left_at) VALUES (?, ?)`, jid, at.UnixMilli())
	return err
}

func (s *MessageStore) recordGroupJoin(ctx context.Context, jid string, at time.Time) (bool, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM left_group WHERE jid = ? AND left_at < ?`, jid, at.UnixMilli())
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	return changed != 0, err
}
