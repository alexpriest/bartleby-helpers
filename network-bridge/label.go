package main

import (
	"context"
	"database/sql"

	"maunium.net/go/mautrix/bridgev2/networkid"
)

// migrateLabel adds chat.label: what kind of chat a row is ("marketplace", or "" for an ordinary
// chat). Added 2026-12-16 for Facebook Marketplace threads; an older app reads past the column.
func migrateLabel(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat') WHERE name='label'`).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	_, err := db.Exec(`ALTER TABLE chat ADD COLUMN label TEXT NOT NULL DEFAULT ''`)
	return err
}

// SetChatLabel records a chat's kind. It reports whether the stored value changed. A label is
// never cleared: Facebook reports a Marketplace thread as type 5, 2 or 0 from one update to the
// next (2026-12-16), so an empty reading means "not known now", not "no longer Marketplace".
func (s *MessageStore) SetChatLabel(ctx context.Context, chat, label string) (bool, error) {
	if label == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `UPDATE chat SET label = ? WHERE jid = ? AND label != ?`, label, chat, label)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// syncLabels brings every stored chat's label in line with its portal, at start: rows written
// before labels existed, and portals whose kind changed while the helper was not running.
func (a *Adapter) syncLabels(ctx context.Context) error {
	portals, err := a.br.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		return err
	}
	for _, p := range portals {
		if _, err = a.store.SetChatLabel(ctx, chatJID(p.PortalKey), chatLabelFor(a.store.network, p.Metadata)); err != nil {
			return err
		}
	}
	return nil
}

// refreshLabel re-reads a chat's kind from its portal and reports whether it changed. A thread's
// type can arrive after its room exists: a Marketplace inquiry first shows up as an ordinary
// group or an unknown thread, and its room was made before Facebook said it was Marketplace
// (the Debi chat, build 191, 2026-12-16). So the label follows the portal on every state change
// and every new message, not only when the room is made. Portals are cached in memory, so this
// is cheap.
func (a *Adapter) refreshLabel(ctx context.Context, key networkid.PortalKey) bool {
	if a.br == nil || networks[a.store.network] == nil || networks[a.store.network].ChatLabel == nil {
		return false
	}
	portal, err := a.br.GetExistingPortalByKey(ctx, key)
	if err != nil || portal == nil {
		return false
	}
	changed, err := a.store.SetChatLabel(ctx, chatJID(key), chatLabelFor(a.store.network, portal.Metadata))
	return err == nil && changed
}
