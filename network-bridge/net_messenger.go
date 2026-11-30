//go:build bridge_messenger

package main

import (
	"go.mau.fi/mautrix-meta/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// Messenger is mautrix-meta's Facebook/Messenger connector. Pure Go.
func init() {
	registerNetwork(&Network{
		Name:       "messenger",
		LoginFlows: []string{"messenger"},
		New:        func() bridgev2.NetworkConnector { return &connector.MetaConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, false, "send_presence_on_typing")
			setPath(cfg, false, "marketplace_space")
			setPath(cfg, false, "e2ee_backfill")
		},
	})
}
