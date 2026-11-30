package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// Group pictures (Alex, 2026-11-30: "figure out whatsapp, signal, telegram now").
//
// WhatsApp answers "what is this group's picture" over the linked-device connection with the
// picture's ID and a link to its file on WhatsApp's own servers. The helper keeps a small copy
// beside the media cache and records its path on the chat row, where Bartleby reads it. It asks
// when a connection comes up and when WhatsApp says a group's picture changed, never otherwise,
// and passes the ID it already holds so an unchanged picture costs one small exchange and no
// download. Nothing here is sent to anyone in a chat.

// maxAvatarBytes caps one picture. A preview is a few kilobytes; this is a ceiling, not a size.
const maxAvatarBytes = 1 << 20

// migrateAvatars adds the two picture columns to a store made before them.
func migrateAvatars(db *sql.DB) error {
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
	for _, col := range []string{"avatar_id", "avatar_path"} {
		if have[col] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE chat ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	return nil
}

// ChatAvatarID is the ID of the picture already kept for a chat, or "".
func (s *MessageStore) ChatAvatarID(ctx context.Context, jid string) string {
	var id string
	_ = s.db.QueryRowContext(ctx, `SELECT avatar_id FROM chat WHERE jid = ?`, jid).Scan(&id)
	return id
}

// SetChatAvatar records a chat's picture. Empty values clear it: the group removed its picture.
func (s *MessageStore) SetChatAvatar(ctx context.Context, jid, id, path string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat (jid, is_group, avatar_id, avatar_path) VALUES (?, 1, ?, ?)
		ON CONFLICT (jid) DO UPDATE SET avatar_id = excluded.avatar_id, avatar_path = excluded.avatar_path`,
		jid, id, path)
	return err
}

// avatarURLAllowed reports whether a picture link points at WhatsApp's own servers over https.
// The helper downloads nothing from anywhere else, whatever link it is handed.
func avatarURLAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "whatsapp.net" || strings.HasSuffix(host, ".whatsapp.net")
}

var avatarHTTP = &http.Client{
	Timeout: 20 * time.Second,
	// A redirect off WhatsApp's servers is refused like any other link.
	CheckRedirect: func(req *http.Request, _ []*http.Request) error {
		if !avatarURLAllowed(req.URL.String()) {
			return errors.New("picture link left WhatsApp's servers")
		}
		return nil
	},
}

// fetchAvatar downloads one picture, refusing a link that is not WhatsApp's or a file over the cap.
func fetchAvatar(ctx context.Context, link string) ([]byte, error) {
	if !avatarURLAllowed(link) {
		return nil, errors.New("picture link is not on WhatsApp's servers")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return nil, err
	}
	resp, err := avatarHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("picture download: " + resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAvatarBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxAvatarBytes {
		return nil, errors.New("picture is empty or over the size cap")
	}
	return data, nil
}

// syncGroupAvatar brings one group's picture up to date. It reports whether anything changed.
func (h *Helper) syncGroupAvatar(ctx context.Context, group types.JID) bool {
	jid := group.ToNonAD().String()
	have := h.messages.ChatAvatarID(ctx, jid)
	info, err := h.client.GetProfilePictureInfo(ctx, group, &whatsmeow.GetProfilePictureParams{
		Preview: true, ExistingID: have,
	})
	if errors.Is(err, whatsmeow.ErrProfilePictureNotSet) {
		if have == "" {
			return false
		}
		_ = h.messages.SetChatAvatar(ctx, jid, "", "")
		return true
	}
	if err != nil || info == nil || info.URL == "" || info.ID == have {
		// nil with no error is whatsmeow saying the picture is the one already held.
		return false
	}
	data, err := fetchAvatar(ctx, info.URL)
	if err != nil {
		return false
	}
	path, err := writeMedia(filepath.Join(h.mediaDir, "avatars"), jid, "avatar", "image/jpeg", data)
	if err != nil {
		return false
	}
	return h.messages.SetChatAvatar(ctx, jid, info.ID, path) == nil
}

// syncGroupAvatars runs once per connection, after the names, one group at a time.
func (h *Helper) syncGroupAvatars(ctx context.Context, groups []*types.GroupInfo) {
	changed := false
	for _, g := range groups {
		if g == nil || ctx.Err() != nil {
			continue
		}
		if h.syncGroupAvatar(ctx, g.JID) {
			changed = true
		}
	}
	if changed {
		h.out.Emit(map[string]any{"event": "names"})
	}
}
