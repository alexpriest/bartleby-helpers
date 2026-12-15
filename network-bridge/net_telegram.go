//go:build bridge_telegram

package main

import (
	"context"
	"errors"
	"reflect"
	"unsafe"

	"go.mau.fi/mautrix-telegram/pkg/connector"
	"go.mau.fi/mautrix-telegram/pkg/connector/ids"
	"go.mau.fi/mautrix-telegram/pkg/gotd/telegram"
	"go.mau.fi/mautrix-telegram/pkg/gotd/tg"
	"maunium.net/go/mautrix/bridgev2"
)

// Telegram needs cgo (go.mau.fi/webp) and an api_id/api_hash pair from my.telegram.org, supplied
// with --config or BARTLEBY_TELEGRAM_API_ID / BARTLEBY_TELEGRAM_API_HASH. Without them the
// connector's own ValidateConfig fails and the helper reports login unavailable.
func init() {
	registerNetwork(&Network{
		Name:       "telegram",
		LoginFlows: []string{"qr"},
		MarkUnread: telegramMarkUnread,
		New:        func() bridgev2.NetworkConnector { return &connector.TelegramConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, s.TelegramAPIID, "api_id")
			setPath(cfg, s.TelegramAPIHash, "api_hash")
			setPath(cfg, "Bartleby", "device_info", "device_model")
			setPath(cfg, "macOS", "device_info", "system_version")
			setPath(cfg, Version, "device_info", "app_version")
			setPath(cfg, BackfillChats, "sync", "update_limit")
			setPath(cfg, BackfillChats, "sync", "create_limit")
			setPath(cfg, BackfillChats, "sync", "login_sync_limit")
			setPath(cfg, false, "bridge_communities")
			setPath(cfg, "", "saved_message_avatar")
			setPath(cfg, "{{ if .Deleted }}Deleted account{{ else }}{{ .FullName }}{{ end }}", "displayname_template")
		},
	})
}

// telegramMarkUnread is Telegram's "Mark as unread", messages.markDialogUnread: a flag on the
// person's own account that their other devices show and nobody in the chat sees. The connector
// has no HandleMarkedUnread, so `U` in Bartleby never reached Telegram (Alex, 2026-12-14).
func telegramMarkUnread(ctx context.Context, client bridgev2.NetworkAPI, portal *bridgev2.Portal, unread bool) error {
	tc, ok := client.(*connector.TelegramClient)
	if !ok {
		return errors.New(errUnsupported)
	}
	api, found := telegramAPIClient(tc)
	if !found {
		// Upstream renamed or retyped the field: say so rather than guess.
		return errors.New(errUnsupported)
	}
	if api == nil {
		return errors.New("telegram is not connected")
	}
	peerType, id, topicID, err := ids.ParsePortalID(portal.ID)
	if err != nil {
		return err
	}
	// A forum topic has no dialog-level flag of its own, and marking the whole group is wrong.
	if topicID != 0 {
		return errors.New("telegram cannot mark a single forum topic unread")
	}
	var peer tg.InputPeerClass
	switch peerType {
	case ids.PeerTypeUser:
		hash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeUser, id)
		if err != nil {
			return err
		}
		peer = &tg.InputPeerUser{UserID: id, AccessHash: hash}
	case ids.PeerTypeChat:
		peer = &tg.InputPeerChat{ChatID: id}
	case ids.PeerTypeChannel:
		hash, err := tc.ScopedStore.GetAccessHash(ctx, ids.PeerTypeChannel, id)
		if err != nil {
			return err
		}
		peer = &tg.InputPeerChannel{ChannelID: id, AccessHash: hash}
	default:
		return errors.New("unknown telegram peer type " + string(peerType))
	}
	_, err = api.API().MessagesMarkDialogUnread(ctx, &tg.MessagesMarkDialogUnreadRequest{
		Unread: unread,
		Peer:   &tg.InputDialogPeer{Peer: peer},
	})
	return err
}

// telegramAPIClient reads the connector's MTProto client, which it keeps unexported; the call is
// the same messages.* API the connector's own read receipts use. found is false when the field is
// gone or has another type, so an upstream change answers unsupported instead of crashing.
func telegramAPIClient(tc *connector.TelegramClient) (client *telegram.Client, found bool) {
	if tc == nil {
		return nil, false
	}
	field := reflect.ValueOf(tc).Elem().FieldByName("client")
	if !field.IsValid() || field.Type() != reflect.TypeOf((*telegram.Client)(nil)) {
		return nil, false
	}
	return *(**telegram.Client)(unsafe.Pointer(field.UnsafeAddr())), true
}
