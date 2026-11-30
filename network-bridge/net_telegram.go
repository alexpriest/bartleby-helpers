//go:build bridge_telegram

package main

import (
	"go.mau.fi/mautrix-telegram/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// Telegram needs cgo (go.mau.fi/webp) and an api_id/api_hash pair from my.telegram.org, supplied
// with --config or BARTLEBY_TELEGRAM_API_ID / BARTLEBY_TELEGRAM_API_HASH. Without them the
// connector's own ValidateConfig fails and the helper reports login unavailable.
func init() {
	registerNetwork(&Network{
		Name:       "telegram",
		LoginFlows: []string{"qr"},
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
