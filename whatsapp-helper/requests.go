package main

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

const SchemaVersion = "7"

func migrateRequests(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, col := range []string{"message_request", "request_accepted"} {
		var n int
		if err = tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('chat') WHERE name=?`, col).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err = tx.Exec(`ALTER TABLE chat ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS request_contact (jid TEXT PRIMARY KEY, has_name INTEGER NOT NULL DEFAULT 0)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE meta SET value=? WHERE key='schema_version'`, SchemaVersion); err != nil {
		return err
	}
	return tx.Commit()
}

// Address-book names are distinct from push names. This snapshot comes only from
// whatsmeow's local contact store or its contact-sync events, never a network lookup.
func (s *MessageStore) SetAddressBookName(ctx context.Context, jid string, hasName bool) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO request_contact VALUES (?,?) ON CONFLICT(jid) DO UPDATE SET has_name=excluded.has_name`, jid, hasName); err != nil {
		return err
	}
	return s.refreshRequests(ctx, jid)
}

// The PN and its LIDs share contact, outgoing-message and local-accept evidence.
const requestAliases = `WITH aliases AS (
 SELECT chat.jid AS jid UNION SELECT pn FROM lid_map WHERE lid=chat.jid
 UNION SELECT lid FROM lid_map WHERE pn=chat.jid
 UNION SELECT b.lid FROM lid_map a JOIN lid_map b ON b.pn=a.pn WHERE a.lid=chat.jid
)`

func (s *MessageStore) refreshRequests(ctx context.Context, chats ...string) error {
	var args []any
	var where string
	if len(chats) > 0 {
		where = ` WHERE jid IN (SELECT ? UNION SELECT pn FROM lid_map WHERE lid=? UNION SELECT lid FROM lid_map WHERE pn=COALESCE((SELECT pn FROM lid_map WHERE lid=?),?))`
		for range 4 {
			args = append(args, chats[0])
		}
	}
	query := `UPDATE chat SET message_request =
 is_group=0 AND (jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@lid')
 AND NOT EXISTS (` + requestAliases + ` SELECT 1 FROM chat c JOIN aliases a ON a.jid=c.jid WHERE c.request_accepted=1)
 AND NOT EXISTS (` + requestAliases + ` SELECT 1 FROM message m JOIN aliases a ON a.jid=m.chat_jid WHERE m.from_me=1)
 AND NOT EXISTS (` + requestAliases + ` SELECT 1 FROM request_contact c JOIN aliases a ON a.jid=c.jid WHERE c.has_name=1)`
	_, err := s.db.ExecContext(ctx, query+where, args...)
	return err
}
func (h *Helper) requestCommand(ctx context.Context, id, cmd, chat string) map[string]any {
	r := map[string]any{"event": "result", "id": id, "ok": false}
	to, err := ParseChat(chat)
	if err != nil {
		return failed(r, err)
	}
	if cmd == "report_spam" {
		return failed(r, errors.New("WhatsApp does not support report_spam"))
	}
	if to.User == "" || to.Server == "" {
		return failed(r, errors.New("invalid WhatsApp chat"))
	}
	res, err := h.messages.db.ExecContext(ctx, `UPDATE chat SET request_accepted=1,message_request=0 WHERE jid=?`, to.String())
	if err != nil {
		return failed(r, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return failed(r, err)
	}
	if n == 0 {
		return failed(r, errors.New("unknown WhatsApp chat"))
	}
	if err = h.messages.refreshRequests(ctx, to.String()); err != nil {
		return failed(r, err)
	}
	h.out.Emit(map[string]any{"event": "names"})
	r["ok"] = true
	r["chat"] = to.String()
	return r
}
func hasAddressBookName(full, first string) bool {
	return strings.TrimSpace(full) != "" || strings.TrimSpace(first) != ""
}
