package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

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
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS request_inviter (chat_jid TEXT NOT NULL, user_id TEXT NOT NULL, PRIMARY KEY(chat_jid,user_id))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`UPDATE meta SET value=? WHERE key='schema_version'`, SchemaVersion); err != nil {
		return err
	}
	return tx.Commit()
}
func (s *MessageStore) SetMessageRequest(ctx context.Context, chat string, request bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat SET message_request = ? AND request_accepted=0 AND NOT EXISTS(SELECT 1 FROM message WHERE chat_jid=chat.jid AND from_me=1) WHERE jid=?`, request, chat)
	return err
}
func (s *MessageStore) acceptRequest(ctx context.Context, chat string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE chat SET message_request=0,request_accepted=1 WHERE jid=?`, chat)
	return err
}
func (s *MessageStore) removeChat(ctx context.Context, chat string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{`DELETE FROM message WHERE chat_jid=?`, `DELETE FROM request_inviter WHERE chat_jid=?`, `DELETE FROM chat WHERE jid=?`} {
		if _, err = tx.ExecContext(ctx, q, chat); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Reads connector-owned metadata only. Missing SourceIsContact means false upstream.
func (a *Adapter) telegramContact(ctx context.Context, user string) (bool, error) {
	if a.isContact != nil {
		return a.isContact(ctx, user)
	}
	if a.br == nil || user == "" {
		return false, nil
	}
	ghost, err := a.br.DB.Ghost.GetByID(ctx, networkid.UserID(user))
	if err != nil || ghost == nil {
		return false, err
	}
	raw, err := json.Marshal(ghost.Metadata)
	if err != nil {
		return false, err
	}
	var meta struct {
		SourceIsContact bool `json:"source_is_contact"`
	}
	err = json.Unmarshal(raw, &meta)
	return meta.SourceIsContact, err
}
func (a *Adapter) refreshTelegramRequest(ctx context.Context, chat string) error {
	var group bool
	var other string
	var accepted, own bool
	err := a.store.db.QueryRowContext(ctx, `SELECT is_group,other_user,request_accepted,EXISTS(SELECT 1 FROM message WHERE chat_jid=chat.jid AND from_me=1) FROM chat WHERE jid=?`, chat).Scan(&group, &other, &accepted, &own)
	if err != nil {
		return err
	}
	request := !accepted && !own
	if request && !group {
		// Old stores can lack other_user until their next bridge-info update.
		if other == "" {
			other = strings.TrimPrefix(strings.SplitN(chat, "/", 2)[0], "user:")
		}
		contact, err := a.telegramContact(ctx, other)
		if err != nil {
			return err
		}
		request = other != "777000" && !contact
	} else if request {
		rows, err := a.store.db.QueryContext(ctx, `SELECT sender_jid FROM message WHERE chat_jid=? AND from_me=0 UNION SELECT user_id FROM request_inviter WHERE chat_jid=?`, chat, chat)
		if err != nil {
			return err
		}
		var users []string
		for rows.Next() {
			var user string
			if err = rows.Scan(&user); err != nil {
				rows.Close()
				return err
			}
			users = append(users, user)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, user := range users {
			contact, err := a.telegramContact(ctx, user)
			if err != nil {
				return err
			}
			if contact {
				request = false
				break
			}
		}
	}
	return a.store.SetMessageRequest(ctx, chat, request)
}
func (a *Adapter) recordRequestInviter(ctx context.Context, chat, user string) error {
	if _, err := a.store.db.ExecContext(ctx, `INSERT OR IGNORE INTO request_inviter VALUES (?,?)`, chat, user); err != nil {
		return err
	}
	return a.refreshTelegramRequest(ctx, chat)
}
func (h *Helper) acceptRequest(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	var remoteErr string
	if _, ok := login.Client.(bridgev2.MessageRequestAcceptingNetworkAPI); ok {
		res, _ := h.queue(ctx, portal, event.BeeperAcceptMessageRequest, &event.BeeperAcceptMessageRequestEventContent{})
		if !res.ok {
			remoteErr = firstNonEmpty(res.err, "accept failed")
		}
	}
	chat := chatJID(portal.PortalKey)
	// Accept is also a local inbox decision, even if the remote accept fails.
	if err := h.store.acceptRequest(ctx, chat); err != nil {
		return failure(cmd.ID, err.Error())
	}
	h.adapter.emitChat(ctx, chat)
	if remoteErr != "" {
		return failure(cmd.ID, remoteErr)
	}
	r := result(cmd.ID, true)
	r["chat"] = chat
	return r
}
func (h *Helper) reportSpam(ctx context.Context, login *bridgev2.UserLogin, portal *bridgev2.Portal, cmd Command) map[string]any {
	if h.network.Name == "telegram" && strings.HasPrefix(string(portal.ID), "channel:") && strings.Count(string(portal.ID), ":") > 1 {
		return failure(cmd.ID, "telegram does not support report_spam for topic chats; its leave path leaves the entire group")
	}
	kind := "DM"
	if portal.RoomType != database.RoomTypeDM {
		kind = "group"
	}
	refuse := func() map[string]any {
		return failure(cmd.ID, fmt.Sprintf("%s does not support report_spam for %s chats", h.network.Name, kind))
	}
	action := "report_and_block"
	if kind == "DM" {
		caps := login.Client.GetCapabilities(ctx, portal)
		if _, ok := login.Client.(bridgev2.UserBlockingNetworkAPI); !ok || caps == nil || !caps.ReportSpam {
			return refuse()
		}
		res, _ := h.queue(ctx, portal, event.BeeperBlockUser, &event.BeeperBlockUserEventContent{Block: true, ReportSpam: true})
		if !res.ok {
			return failure(cmd.ID, firstNonEmpty(res.err, "report spam failed"))
		}
	} else {
		api, ok := login.Client.(bridgev2.MembershipHandlingNetworkAPI)
		if !ok {
			return refuse()
		}
		// X's membership interface supports invites only; it is not a leave path.
		if h.network.Name == "twitter" || h.network.Name == "x" {
			return refuse()
		}
		_, err := api.HandleMatrixMembership(ctx, &bridgev2.MatrixMembershipChange{
			MatrixRoomMeta: bridgev2.MatrixRoomMeta[*event.MemberEventContent]{MatrixEventBase: bridgev2.MatrixEventBase[*event.MemberEventContent]{Event: &event.Event{ID: randomEventID(), RoomID: portal.MXID, Sender: localUserMXID, Type: event.StateMember, Timestamp: time.Now().UnixMilli()}, Portal: portal, Content: &event.MemberEventContent{Membership: event.MembershipLeave}}}, Target: login, Type: bridgev2.Leave,
		})
		if err != nil {
			return failure(cmd.ID, fmt.Sprintf("%s %s leave failed: %v", h.network.Name, kind, err))
		}
		action = "leave"
	}
	chat := chatJID(portal.PortalKey)
	if err := h.store.removeChat(ctx, chat); err != nil {
		return failure(cmd.ID, "network action succeeded, but removing local chat failed: "+err.Error())
	}
	r := result(cmd.ID, true)
	r["chat"] = chat
	r["action"] = action
	return r
}

// Existing portals do not recreate rooms on startup, so seed their flags locally.
func (a *Adapter) syncRequestSnapshot(ctx context.Context) error {
	portals, err := a.br.DB.Portal.GetAllWithMXID(ctx)
	if err != nil {
		return err
	}
	chats, err := a.store.Chats(ctx, 1<<30)
	if err != nil {
		return err
	}
	existing := make(map[string]bool, len(chats))
	for _, c := range chats {
		existing[c.JID] = true
	}
	for _, p := range portals {
		chat := chatJID(p.PortalKey)
		if !existing[chat] {
			continue
		}
		if err = a.store.UpsertChat(ctx, ChatInfo{JID: chat, IsGroup: p.RoomType != database.RoomTypeDM, OtherUser: string(p.OtherUserID)}); err != nil {
			return err
		}
		if err = a.store.SetMessageRequest(ctx, chat, p.MessageRequest); err != nil {
			return err
		}
	}
	if a.store.network == "telegram" {
		for _, c := range chats {
			if err = a.refreshTelegramRequest(ctx, c.JID); err != nil {
				return err
			}
		}
	}
	return nil
}
