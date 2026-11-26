package main

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// MessageStore is the helper-owned copy of the person's Discord DMs: messages.sqlite, schema
// "bridge-1" of docs/network-bridge-spec.md. The helper is its only writer; Bartleby reads it
// read-only, the way it reads chat.db.
//
// The Discord token never goes in here. It lives in session.json beside it (Session), so this
// file can be read by anything that reads history without carrying a credential.
type MessageStore struct {
	db *sql.DB
}

// SchemaVersion is the bridge family's schema. Bartleby's one BridgeRepository reads every
// network's messages.sqlite by it.
const SchemaVersion = "bridge-1"

// NetworkName is this helper's --network, written into meta so a reader can check it.
const NetworkName = "discord"

// The schema is the contract's, column for column, plus two helper-private columns at the end of
// message (media_url, media_size): the CDN address and size of an attachment still to download.
// A reader of the contract never needs them; the downloader does, so a download interrupted by a
// quit resumes on the next start.
const messageSchema = `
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
	media_url   TEXT NOT NULL DEFAULT '',
	media_size  INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_jid, id)
);
CREATE INDEX IF NOT EXISTS message_chat_time ON message (chat_jid, timestamp);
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
INSERT OR IGNORE INTO meta (key, value) VALUES ('schema_version', 'bridge-1');
INSERT OR IGNORE INTO meta (key, value) VALUES ('network', 'discord');
`

// Meta keys the helper keeps for itself.
const (
	metaRemoteID   = "remote_id"  // the Discord user whose history this is
	metaBackfilled = "backfilled" // '1' once the first login's backfill finished
)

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
	var network string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'network'`).Scan(&network); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("read store network: %w", err)
	}
	if network != NetworkName {
		_ = db.Close()
		return nil, fmt.Errorf("%s holds %s history, not Discord", path, network)
	}
	return &MessageStore{db: db}, nil
}

func (s *MessageStore) Close() error { return s.db.Close() }

// Message is one row of the message table, and what a `message` event carries.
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

	// The attachment still to download. Helper-private; never on the wire.
	MediaURL  string `json:"-"`
	MediaSize int64  `json:"-"`
}

// Put inserts or updates a message and moves its chat's last_message_at forward, never back. It
// reports whether the row was new, so a gateway echo of a message the helper already stored (its
// own send, or a backfill that overlapped a live message) is not announced twice.
//
// An update never un-deletes a row, never moves its timestamp, and never forgets a downloaded
// file: an edit or a replay changes what the message says, not what already happened to it.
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
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message (chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name,
			target_id, media_state, media_path, media_mime, edited_at, deleted, reply_to, media_url, media_size)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (chat_jid, id) DO UPDATE SET
			kind = CASE WHEN message.deleted = 1 THEN message.kind ELSE excluded.kind END,
			text = CASE WHEN message.deleted = 1 THEN '' ELSE excluded.text END,
			target_id = excluded.target_id,
			reply_to = excluded.reply_to,
			edited_at = MAX(message.edited_at, excluded.edited_at),
			media_mime = CASE WHEN excluded.media_mime = '' THEN message.media_mime ELSE excluded.media_mime END,
			media_url = CASE WHEN excluded.media_url = '' THEN message.media_url ELSE excluded.media_url END,
			media_size = CASE WHEN excluded.media_size = 0 THEN message.media_size ELSE excluded.media_size END,
			media_state = CASE WHEN excluded.media_state = 'done' THEN 'done'
				WHEN message.media_state IN ('done', 'failed') THEN message.media_state ELSE excluded.media_state END,
			media_path = CASE WHEN excluded.media_state = 'done' THEN excluded.media_path
				WHEN message.media_path <> '' THEN message.media_path ELSE excluded.media_path END,
			push_name = CASE WHEN excluded.push_name = '' THEN message.push_name ELSE excluded.push_name END`,
		m.ChatJID, m.ID, m.SenderJID, boolInt(m.FromMe), m.Timestamp, m.Kind, m.Text, m.PushName,
		m.TargetID, m.MediaState, m.MediaPath, m.MediaMime, m.EditedAt, boolInt(m.Deleted), m.ReplyTo,
		m.MediaURL, m.MediaSize,
	); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chat (jid, is_group, last_message_at) VALUES (?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET
			is_group = MAX(chat.is_group, excluded.is_group),
			last_message_at = MAX(chat.last_message_at, excluded.last_message_at)`,
		m.ChatJID, boolInt(isGroup), m.Timestamp,
	); err != nil {
		return false, err
	}
	return exists == 0, tx.Commit()
}

// Get reads one row, for the helper's own bookkeeping and for tests.
func (s *MessageStore) Get(ctx context.Context, chat, id string) (Message, bool, error) {
	rows, err := s.query(ctx, `WHERE chat_jid = ? AND id = ?`, chat, id)
	if err != nil || len(rows) == 0 {
		return Message{}, false, err
	}
	return rows[0], true, nil
}

// Edit replaces a message's text and records when. Only the message's first row carries its
// text, so only that row changes. It reports whether the row exists.
func (s *MessageStore) Edit(ctx context.Context, chat, id, text string, editedAt int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET text = ?, edited_at = MAX(edited_at, ?)
		WHERE chat_jid = ? AND id = ? AND deleted = 0`, text, editedAt, chat, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MarkDeleted keeps a deleted message's rows, every part of it, and blanks their text. Its
// reactions go with it. It reports whether anything was stored for the message.
func (s *MessageStore) MarkDeleted(ctx context.Context, chat, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE message SET deleted = 1, text = ''
		WHERE chat_jid = ? AND (id = ? OR id LIKE ? ESCAPE '\') AND kind <> 'reaction'`,
		chat, id, likePrefix(id)+".%")
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM message WHERE chat_jid = ? AND kind = 'reaction' AND target_id = ?`, chat, id); err != nil {
		return n > 0, err
	}
	return n > 0, nil
}

// ReactionID is a reaction row's ID: one row per sender and target, as the contract says.
func ReactionID(target, sender string) string {
	return "reaction:" + target + ":" + sender
}

// RemoveReaction deletes a sender's reaction on a target if it is still the given emoji, or
// whatever it is when emoji is empty. It reports whether a row went.
//
// Discord lets one person put several emoji on one message; the contract keeps one per sender
// (the newest). Removing an emoji that is no longer the stored one leaves the row alone.
func (s *MessageStore) RemoveReaction(ctx context.Context, chat, target, sender, emoji string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM message WHERE chat_jid = ? AND id = ? AND kind = 'reaction' AND (? = '' OR text = ?)`,
		chat, ReactionID(target, sender), emoji, emoji)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RemoveAllReactions deletes every reaction on a target, or every reaction with one emoji.
func (s *MessageStore) RemoveAllReactions(ctx context.Context, chat, target, emoji string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM message WHERE chat_jid = ? AND kind = 'reaction' AND target_id = ? AND (? = '' OR text = ?)`,
		chat, target, emoji, emoji)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Chat is a chat row as the helper learns it from Discord.
type Chat struct {
	JID           string `json:"jid"`
	Name          string `json:"name"`
	IsGroup       bool   `json:"is_group"`
	LastMessageAt int64  `json:"last_message_at_ms"`
	ReadThrough   int64  `json:"read_through_ms"`
	AvatarPath    string `json:"avatar_path,omitempty"`
	OtherUser     string `json:"other_user,omitempty"`
}

// UpsertChat records a chat's name, kind and, for a DM, the other person. An empty name or
// other_user never overwrites a known one. It reports whether the row changed.
func (s *MessageStore) UpsertChat(ctx context.Context, c Chat) (bool, error) {
	before, found, err := s.Chat(ctx, c.JID)
	if err != nil {
		return false, err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, name, is_group, last_message_at, other_user) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET
			name = CASE WHEN TRIM(excluded.name) = '' THEN chat.name ELSE excluded.name END,
			is_group = excluded.is_group,
			last_message_at = MAX(chat.last_message_at, excluded.last_message_at),
			other_user = CASE WHEN excluded.other_user = '' THEN chat.other_user ELSE excluded.other_user END`,
		c.JID, strings.TrimSpace(c.Name), boolInt(c.IsGroup), c.LastMessageAt, c.OtherUser); err != nil {
		return false, err
	}
	after, _, err := s.Chat(ctx, c.JID)
	if err != nil {
		return false, err
	}
	return !found || before != after, nil
}

// HasChat reports whether a chat is one of the person's DMs the helper knows about.
func (s *MessageStore) HasChat(ctx context.Context, jid string) bool {
	_, found, err := s.Chat(ctx, jid)
	return err == nil && found
}

func (s *MessageStore) Chat(ctx context.Context, jid string) (Chat, bool, error) {
	var c Chat
	var group int
	err := s.db.QueryRowContext(ctx, `
		SELECT jid, name, is_group, last_message_at, read_through, avatar_path, other_user
		FROM chat WHERE jid = ?`, jid).
		Scan(&c.JID, &c.Name, &group, &c.LastMessageAt, &c.ReadThrough, &c.AvatarPath, &c.OtherUser)
	if err == sql.ErrNoRows {
		return Chat{}, false, nil
	}
	c.IsGroup = group != 0
	return c, err == nil, err
}

// SetChatAvatar records the file a chat's picture was saved to, relative to the network dir.
func (s *MessageStore) SetChatAvatar(ctx context.Context, jid, path string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat SET avatar_path = ? WHERE jid = ?`, path, jid)
	return err
}

// SetReadThrough records the person's own read mark, from another of their Discord clients. It
// only moves forward. Nothing is ever sent for it.
func (s *MessageStore) SetReadThrough(ctx context.Context, jid string, through int64) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE chat SET read_through = ? WHERE jid = ? AND read_through < ?`, through, jid, through)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SetContact records a Discord user's display name. contact.identifier stays empty: Discord never
// gives another person's phone number or email, and the contract forbids guessing one.
func (s *MessageStore) SetContact(ctx context.Context, jid, name string) error {
	if jid == "" || strings.TrimSpace(name) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, push_name) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET push_name = excluded.push_name`, jid, name)
	return err
}

func (s *MessageStore) SetContactAvatar(ctx context.Context, jid, path string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO contact (jid, avatar_path) VALUES (?, ?)
		ON CONFLICT (jid) DO UPDATE SET avatar_path = excluded.avatar_path`, jid, path)
	return err
}

// ContactAvatar is the file a contact's picture was saved to, or "".
func (s *MessageStore) ContactAvatar(ctx context.Context, jid string) string {
	var path string
	_ = s.db.QueryRowContext(ctx, `SELECT avatar_path FROM contact WHERE jid = ?`, jid).Scan(&path)
	return path
}

// NewestMessageID is the Discord ID of the newest message stored for a chat (parts and reactions
// aside): where a catch-up after a reconnect starts.
func (s *MessageStore) NewestMessageID(ctx context.Context, chat string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `
		SELECT id FROM message WHERE chat_jid = ? AND kind <> 'reaction' AND id NOT LIKE '%.%'
		ORDER BY timestamp DESC, LENGTH(id) DESC, id DESC LIMIT 1`, chat).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return id, err
}

// PendingMedia lists attachments still to download, newest first.
func (s *MessageStore) PendingMedia(ctx context.Context, limit int) ([]Message, error) {
	return s.query(ctx, `WHERE media_url <> '' AND media_state = '' AND deleted = 0
		ORDER BY timestamp DESC LIMIT ?`, limit)
}

// MediaDone records the file an attachment was saved to, relative to the network dir.
func (s *MessageStore) MediaDone(ctx context.Context, chat, id, path, mime string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE message SET media_state = 'done', media_path = ?,
			media_mime = CASE WHEN ? = '' THEN media_mime ELSE ? END
		WHERE chat_jid = ? AND id = ?`, path, mime, mime, chat, id)
	return err
}

// MediaFailed stops the downloader trying an attachment: over the size cap, gone from the CDN,
// or refused.
func (s *MessageStore) MediaFailed(ctx context.Context, chat, id string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE message SET media_state = 'failed' WHERE chat_jid = ? AND id = ?`, chat, id)
	return err
}

func (s *MessageStore) Meta(ctx context.Context, key string) string {
	var v string
	_ = s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	return v
}

func (s *MessageStore) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// Chats is the chat list, newest first, for the `chats` verb. A DM with no name of its own takes
// the other person's.
func (s *MessageStore) Chats(ctx context.Context, limit int) ([]Chat, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat.jid, COALESCE(NULLIF(chat.name, ''), contact.push_name, ''), chat.is_group,
			chat.last_message_at, chat.read_through, chat.avatar_path, chat.other_user
		FROM chat LEFT JOIN contact ON contact.jid = chat.other_user
		ORDER BY chat.last_message_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []Chat
	for rows.Next() {
		var c Chat
		var group int
		if err := rows.Scan(&c.JID, &c.Name, &group, &c.LastMessageAt, &c.ReadThrough, &c.AvatarPath, &c.OtherUser); err != nil {
			return nil, err
		}
		c.IsGroup = group != 0
		chats = append(chats, c)
	}
	return chats, rows.Err()
}

// Messages is a chat's rows, newest first, for the `messages` verb.
func (s *MessageStore) Messages(ctx context.Context, chat string, limit int) ([]Message, error) {
	return s.query(ctx, `WHERE chat_jid = ? ORDER BY timestamp DESC, id DESC LIMIT ?`, chat, limit)
}

func (s *MessageStore) query(ctx context.Context, where string, args ...any) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT chat_jid, id, sender_jid, from_me, timestamp, kind, text, push_name, target_id,
			media_state, media_path, media_mime, edited_at, deleted, reply_to, media_url, media_size
		FROM message `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		var m Message
		var fromMe, deleted int
		if err := rows.Scan(&m.ChatJID, &m.ID, &m.SenderJID, &fromMe, &m.Timestamp, &m.Kind, &m.Text,
			&m.PushName, &m.TargetID, &m.MediaState, &m.MediaPath, &m.MediaMime, &m.EditedAt, &deleted,
			&m.ReplyTo, &m.MediaURL, &m.MediaSize); err != nil {
			return nil, err
		}
		m.FromMe, m.Deleted = fromMe != 0, deleted != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

func likePrefix(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func millis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

// sqliteDSN opens a file with WAL and a busy timeout, in modernc's pragma syntax. WAL is what lets
// Bartleby read while the helper writes.
func sqliteDSN(path string) string {
	return "file:" + path + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}
