package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// MessageStore is the helper-owned copy of the person's history on one network.
//
// It plays the part chat.db plays for iMessage and messages.sqlite plays for bartleby-wa: the
// helper is its only writer, and Bartleby reads it read-only. The schema is a superset of
// bartleby-wa's schema 4, so one Swift reader serves both (docs/network-bridge-spec.md).
type MessageStore struct {
	db             *sql.DB
	network        string
	refreshRequest func(context.Context, string) error
	// historySince, when set, is the person's import cutoff in milliseconds (HistoryLimit):
	// nothing older becomes a row.
	historySince int64
}

// SetHistorySince sets the import cutoff; 0 keeps everything.
func (s *MessageStore) SetHistorySince(ms int64) { s.historySince = ms }

// SchemaVersion is what meta.schema_version says. Bartleby refuses a store it does not know.
const SchemaVersion = "bridge-4"

const bridgeSchema = `
CREATE TABLE IF NOT EXISTS left_group (
	jid TEXT PRIMARY KEY,
	left_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS chat (
	jid             TEXT PRIMARY KEY,
	name            TEXT NOT NULL DEFAULT '',
	is_group        INTEGER NOT NULL DEFAULT 0,
	last_message_at INTEGER NOT NULL DEFAULT 0,
	read_through    INTEGER NOT NULL DEFAULT 0,
	marked_unread   INTEGER NOT NULL DEFAULT 0,
	muted_until     INTEGER NOT NULL DEFAULT 0,
	avatar_path     TEXT NOT NULL DEFAULT '',
	other_user      TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS message (
	chat_jid    TEXT NOT NULL,
	id          TEXT NOT NULL,
	sender_jid  TEXT NOT NULL DEFAULT '',
	from_me     INTEGER NOT NULL DEFAULT 0,
	timestamp   INTEGER NOT NULL,
	kind        TEXT NOT NULL,
	text        TEXT NOT NULL DEFAULT '',
	push_name   TEXT NOT NULL DEFAULT '',
	target_id   TEXT NOT NULL DEFAULT '',
	media_state TEXT NOT NULL DEFAULT '',
	media_path  TEXT NOT NULL DEFAULT '',
	media_mime  TEXT NOT NULL DEFAULT '',
	edited_at   INTEGER NOT NULL DEFAULT 0,
	deleted     INTEGER NOT NULL DEFAULT 0,
	reply_to    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (chat_jid, id)
);
CREATE INDEX IF NOT EXISTS message_chat_time ON message (chat_jid, timestamp);
CREATE INDEX IF NOT EXISTS message_chat_from_me_time ON message (chat_jid, from_me, timestamp);
CREATE INDEX IF NOT EXISTS message_chat_target ON message (chat_jid, target_id);
CREATE TABLE IF NOT EXISTS contact (
	jid         TEXT PRIMARY KEY,
	push_name   TEXT NOT NULL DEFAULT '',
	avatar_path TEXT NOT NULL DEFAULT '',
	identifier  TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

func OpenMessageStore(path, network string) (*MessageStore, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open message store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(bridgeSchema + gallerySchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("create message schema: %w", err)
	}
	var have string
	err = db.QueryRow(`SELECT value FROM meta WHERE key = 'network'`).Scan(&have)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = db.Exec(`INSERT INTO meta (key, value) VALUES ('schema_version', ?), ('network', ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, SchemaVersion, network)
	case err == nil && have != network:
		err = fmt.Errorf("this store belongs to %q, not %q", have, network)
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("message store meta: %w", err)
	}
	for _, column := range []string{"html", "caption"} {
		if err := addMessageColumn(db, column); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := migrateRequests(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := migrateLabel(db); err != nil {
		db.Close()
		return nil, err
	}
	return &MessageStore{db: db, network: network}, nil
}

func (s *MessageStore) Close() error { return s.db.Close() }

// Message is one row as the helper stores it and as it reports it on stdout.
type Message struct {
	ChatJID    string `json:"chat"`
	ID         string `json:"id"`
	SenderJID  string `json:"sender"`
	FromMe     bool   `json:"from_me"`
	Timestamp  int64  `json:"timestamp_ms"`
	Kind       string `json:"kind"`
	Text       string `json:"text"`
	PushName   string `json:"push_name,omitempty"`
	TargetID   string `json:"target_id,omitempty"`
	MediaState string `json:"media_state,omitempty"`
	MediaPath  string `json:"media_path,omitempty"`
	MediaMime  string `json:"media_mime,omitempty"`
	EditedAt   int64  `json:"edited_at_ms,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
	ReplyTo    string `json:"reply_to,omitempty"`
	// HTML is the network's formatting as the connector rendered it (Matrix formatted_body), kept
	// beside the plain Text. Empty when the message had none. Bartleby draws it through a strict
	// allowlist; the plain Text stays what previews, search and replies read.
	HTML string `json:"html,omitempty"`
	// Caption is what was written with a document, whose Text is its file name. Every other
	// kind's caption is its Text.
	Caption string `json:"caption,omitempty"`
	// gallery is a shared carousel's items, downloaded after the row is stored (gallery.go).
	gallery []GalleryRef
}

// Put inserts or replaces a message and moves its chat's last_message_at forward, never back.
// It reports whether the row was new, so a backfill replaying a message already seen live does
// not announce it twice. A replay never undoes an edit or a deletion already recorded.
func (s *MessageStore) Put(ctx context.Context, m Message) (bool, error) {
	if s.historySince > 0 && m.Timestamp > 0 && m.Timestamp < s.historySince {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var exists int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM message WHERE chat_jid = ? AND id = ?`, m.ChatJID, m.ID).Scan(&exists); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message (chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name, target_id,
			media_state, media_path, media_mime, edited_at, deleted, reply_to, html, caption)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat_jid, id) DO UPDATE SET
			kind = excluded.kind,
			text = CASE WHEN message.deleted != 0 OR message.edited_at > 0 THEN message.text ELSE excluded.text END,
			html = CASE WHEN message.deleted != 0 OR message.edited_at > 0 THEN message.html ELSE excluded.html END,
			caption = CASE WHEN message.deleted != 0 OR message.edited_at > 0 THEN message.caption ELSE excluded.caption END,
			target_id = excluded.target_id, reply_to = excluded.reply_to,
			media_state = CASE WHEN excluded.media_state = '' THEN message.media_state ELSE excluded.media_state END,
			media_path = CASE WHEN excluded.media_path = '' THEN message.media_path ELSE excluded.media_path END,
			media_mime = CASE WHEN excluded.media_mime = '' THEN message.media_mime ELSE excluded.media_mime END,
			push_name = CASE WHEN excluded.push_name = '' THEN message.push_name ELSE excluded.push_name END`,
		m.ChatJID, m.ID, m.SenderJID, boolInt(m.FromMe), m.Timestamp, m.Kind, m.Text, m.PushName, m.TargetID,
		m.MediaState, m.MediaPath, m.MediaMime, m.EditedAt, boolInt(m.Deleted), m.ReplyTo, m.HTML, m.Caption,
	); err != nil {
		return false, err
	}
	if m.Kind != "reaction" {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO chat (jid, last_message_at) VALUES (?, ?)
			ON CONFLICT (jid) DO UPDATE SET last_message_at = MAX(chat.last_message_at, excluded.last_message_at)`,
			m.ChatJID, m.Timestamp); err != nil {
			return false, err
		}
	} else if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chat (jid) VALUES (?)`, m.ChatJID); err != nil {
		return false, err
	}
	if m.FromMe {
		if _, err := tx.ExecContext(ctx, `UPDATE chat SET message_request=0, request_accepted=1 WHERE jid=?`, m.ChatJID); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if s.refreshRequest != nil {
		if err := s.refreshRequest(ctx, m.ChatJID); err != nil {
			return false, err
		}
	}
	return exists == 0, nil
}

// Edit stores a message's new words, their formatting, and when they changed. A document's words
// are its caption; its text stays the file name. It reports whether the row exists.
func (s *MessageStore) Edit(ctx context.Context, chat, id, text, html string, at int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET text = CASE WHEN kind = 'document' THEN text ELSE ? END,
			caption = CASE WHEN kind = 'document' THEN ? ELSE caption END,
			html = ?, edited_at = MAX(edited_at, ?) WHERE chat_jid = ? AND id = ? AND deleted = 0`,
		text, text, html, at, chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// Delete records an unsend or delete-for-everyone. The row stays, so the transcript can say a
// message was here; its text and media are blanked. It reports whether the row exists.
func (s *MessageStore) Delete(ctx context.Context, chat, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET deleted = 1, text = '', html = '', caption = '', media_path = '', media_state = '' WHERE chat_jid = ? AND id = ?`,
		chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RemoveRow deletes a row outright: how a reaction is taken back.
func (s *MessageStore) RemoveRow(ctx context.Context, chat, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM message WHERE chat_jid = ? AND id = ?`, chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// HasRow reports whether a message row exists.
func (s *MessageStore) HasRow(ctx context.Context, chat, id string) bool {
	var n int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&n)
	return n > 0
}

// Get returns one row.
func (s *MessageStore) Get(ctx context.Context, chat, id string) (Message, bool, error) {
	rows, err := s.query(ctx, `WHERE chat_jid = ? AND id = ?`, chat, id)
	if err != nil || len(rows) == 0 {
		return Message{}, false, err
	}
	return rows[0], true, nil
}

// MessageTime is a stored message's instant.
// NewestMessage is the newest message row in a chat a person could read: not a reaction, not an
// "unsupported" placeholder. Its ID and time.
func (s *MessageStore) NewestMessage(ctx context.Context, chat string) (string, int64, bool) {
	var id string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT id, timestamp FROM message
		WHERE chat_jid = ? AND kind != 'reaction' AND kind != 'unsupported'
		ORDER BY timestamp DESC LIMIT 1`, chat).Scan(&id, &at)
	return id, at, err == nil
}

func (s *MessageStore) MessageTime(ctx context.Context, chat, id string) (int64, bool) {
	var t int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT timestamp FROM message WHERE chat_jid = ? AND id = ?`, chat, id).Scan(&t); err != nil {
		return 0, false
	}
	return t, true
}

// ChatInfo is what the helper knows about a chat when its portal is made or changes.
type ChatInfo struct {
	JID       string
	Name      string
	IsGroup   bool
	OtherUser string
}

// UpsertChat records a chat. An empty name or other_user never overwrites a known one.
func (s *MessageStore) UpsertChat(ctx context.Context, c ChatInfo) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, name, is_group, other_user) VALUES (?, ?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET
			name = CASE WHEN excluded.name = '' THEN chat.name ELSE excluded.name END,
			is_group = excluded.is_group,
			other_user = CASE WHEN excluded.other_user = '' THEN chat.other_user ELSE excluded.other_user END`,
		c.JID, strings.TrimSpace(c.Name), boolInt(c.IsGroup), c.OtherUser)
	return err
}

// SetChatName records a rename. An empty name never overwrites a known one.
func (s *MessageStore) SetChatName(ctx context.Context, jid, name string) error {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, name) VALUES (?, ?) ON CONFLICT (jid) DO UPDATE SET name = excluded.name`,
		jid, strings.TrimSpace(name))
	return err
}

func (s *MessageStore) SetChatAvatar(ctx context.Context, jid, path string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, avatar_path) VALUES (?, ?) ON CONFLICT (jid) DO UPDATE SET avatar_path = excluded.avatar_path`,
		jid, path)
	return err
}

// SetContactName records the name a network gives a person. Empty never overwrites.
func (s *MessageStore) SetContactName(ctx context.Context, jid, name string) error {
	if strings.TrimSpace(name) == "" || jid == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, push_name) VALUES (?, ?) ON CONFLICT (jid) DO UPDATE SET push_name = excluded.push_name`,
		jid, strings.TrimSpace(name))
	return err
}

func (s *MessageStore) SetContactAvatar(ctx context.Context, jid, path string) error {
	if jid == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, avatar_path) VALUES (?, ?) ON CONFLICT (jid) DO UPDATE SET avatar_path = excluded.avatar_path`,
		jid, path)
	return err
}

// SetContactIdentifier records a phone number or email the network itself gave. Empty never
// overwrites: an identifier is never guessed, and never forgotten because one event lacked it.
func (s *MessageStore) SetContactIdentifier(ctx context.Context, jid, identifier string) error {
	if identifier == "" || jid == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, identifier) VALUES (?, ?) ON CONFLICT (jid) DO UPDATE SET identifier = excluded.identifier`,
		jid, identifier)
	return err
}

// Contact is one contact row.
type Contact struct {
	JID        string `json:"jid"`
	PushName   string `json:"push_name"`
	AvatarPath string `json:"avatar_path,omitempty"`
	Identifier string `json:"identifier,omitempty"`
}

func (s *MessageStore) GetContact(ctx context.Context, jid string) (Contact, bool) {
	c := Contact{JID: jid}
	err := s.db.QueryRowContext(ctx, `SELECT push_name, avatar_path, identifier FROM contact WHERE jid = ?`, jid).
		Scan(&c.PushName, &c.AvatarPath, &c.Identifier)
	return c, err == nil
}

// ReadState is a chat's read state as the person's own devices agree on it.
type ReadState struct {
	ChatJID      string `json:"chat"`
	ReadThrough  int64  `json:"read_through_ms"`
	MarkedUnread bool   `json:"marked_unread"`
	MutedUntil   int64  `json:"muted_until_ms"`
}

// MarkRead records that the chat was read through the given instant on another of the person's
// devices. read_through only moves forward, and reading a chat clears "mark as unread".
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

func (s *MessageStore) SetMarkedUnread(ctx context.Context, chat string, unread bool) (ReadState, error) {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, marked_unread) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET marked_unread = excluded.marked_unread`, chat, boolInt(unread)); err != nil {
		return ReadState{}, err
	}
	return s.ReadState(ctx, chat)
}

func (s *MessageStore) SetMutedUntil(ctx context.Context, chat string, until int64) (ReadState, error) {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, muted_until) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET muted_until = excluded.muted_until`, chat, until); err != nil {
		return ReadState{}, err
	}
	return s.ReadState(ctx, chat)
}

func (s *MessageStore) ReadState(ctx context.Context, chat string) (ReadState, error) {
	r := ReadState{ChatJID: chat}
	var unread int
	err := s.db.QueryRowContext(ctx,
		`SELECT read_through, marked_unread, muted_until FROM chat WHERE jid = ?`, chat).Scan(&r.ReadThrough, &unread, &r.MutedUntil)
	r.MarkedUnread = unread != 0
	return r, err
}

// Chat is one row of the chat list, newest first.
type Chat struct {
	JID            string `json:"jid"`
	Name           string `json:"name"`
	IsGroup        bool   `json:"is_group"`
	LastMessageAt  int64  `json:"last_message_at_ms"`
	ReadThrough    int64  `json:"read_through_ms"`
	MarkedUnread   bool   `json:"marked_unread"`
	MutedUntil     int64  `json:"muted_until_ms"`
	AvatarPath     string `json:"avatar_path,omitempty"`
	OtherUser      string `json:"other_user,omitempty"`
	MessageRequest bool   `json:"message_request"`
	// Label is the chat's kind, "marketplace" for a Facebook Marketplace thread, or "".
	Label string `json:"label,omitempty"`
}

// Chats lists chats newest first. A one-to-one chat with no name of its own falls back to the
// other person's name.
func (s *MessageStore) Chats(ctx context.Context, limit int) ([]Chat, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat.jid, COALESCE(NULLIF(chat.name, ''), contact.push_name, ''), chat.is_group, chat.last_message_at,
			chat.read_through, chat.marked_unread, chat.muted_until, chat.avatar_path, chat.other_user, chat.message_request, chat.label
		FROM chat LEFT JOIN contact ON contact.jid = chat.other_user AND chat.other_user != ''
		WHERE NOT EXISTS (SELECT 1 FROM left_group WHERE left_group.jid = chat.jid)
		ORDER BY chat.last_message_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Chat
	for rows.Next() {
		var c Chat
		var group, unread int
		if err := rows.Scan(&c.JID, &c.Name, &group, &c.LastMessageAt, &c.ReadThrough, &unread, &c.MutedUntil,
			&c.AvatarPath, &c.OtherUser, &c.MessageRequest, &c.Label); err != nil {
			return nil, err
		}
		c.IsGroup, c.MarkedUnread = group != 0, unread != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// Messages lists a chat's rows newest first.
func (s *MessageStore) Messages(ctx context.Context, chat string, limit int) ([]Message, error) {
	return s.query(ctx, `WHERE chat_jid = ? ORDER BY timestamp DESC LIMIT ?`, chat, limit)
}

func (s *MessageStore) query(ctx context.Context, where string, args ...any) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name, target_id,
			media_state, media_path, media_mime, edited_at, deleted, reply_to, html, caption FROM message `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var fromMe, deleted int
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.SenderJID, &fromMe, &m.Timestamp, &m.Kind, &m.Text, &m.PushName,
			&m.TargetID, &m.MediaState, &m.MediaPath, &m.MediaMime, &m.EditedAt, &deleted, &m.ReplyTo, &m.HTML, &m.Caption); err != nil {
			return nil, err
		}
		m.FromMe, m.Deleted = fromMe != 0, deleted != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// sqliteDSN opens a file with foreign keys, WAL, a busy timeout and immediate write
// transactions, in modernc's pragma syntax. WAL is what lets Bartleby read while the helper
// writes; immediate transactions keep two writers from deadlocking on an upgrade.
func sqliteDSN(path string) string {
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_txlock=immediate"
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

// addMessageColumn adds a text column an older store lacks (bridge-3: html, bridge-4: caption),
// forward only: rows already stored keep it empty and draw as they always have.
func addMessageColumn(db *sql.DB, name string) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('message') WHERE name = ?`, name).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(`ALTER TABLE message ADD COLUMN ` + name + ` TEXT NOT NULL DEFAULT ''`)
	return err
}
