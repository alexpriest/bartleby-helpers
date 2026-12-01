//go:build bridge_messenger

package main

import (
	"go.mau.fi/mautrix-meta/pkg/connector"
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
	})
}
