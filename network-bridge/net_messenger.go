//go:build bridge_messenger

package main

import (
	"go.mau.fi/mautrix-meta/pkg/connector"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/metaid"
	"maunium.net/go/mautrix/bridgev2"
)

// Messenger is mautrix-meta's Facebook/Messenger connector. Pure Go.
//
// It signs in with the connector's "facebook" cookie flow, not "messenger": Meta retired
// messenger.com and redirects it to facebook.com, so the messenger.com flow waited for a page and
// cookies that never came (build 137). The same Messenger chats live at facebook.com/messages.
func init() {
	registerNetwork(&Network{
		Name:       "messenger",
		LoginFlows: []string{"facebook"},
		New:        func() bridgev2.NetworkConnector { return &connector.MetaConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, false, "send_presence_on_typing")
			setPath(cfg, false, "marketplace_space")
			setPath(cfg, false, "e2ee_backfill")
		},
		ChatLabel: messengerChatLabel,
	})
}

// messengerChatLabel marks Facebook Marketplace threads (Meta thread type 5), so the app can tag
// and filter them. Alex, 2026-12-16: Marketplace buying and selling is "a huge use case".
func messengerChatLabel(metadata any) string {
	if meta, ok := metadata.(*metaid.PortalMetadata); ok && meta.ThreadType == table.MARKETPLACE {
		return "marketplace"
	}
	return ""
}
