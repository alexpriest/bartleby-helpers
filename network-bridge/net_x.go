//go:build bridge_x

package main

import (
	"go.mau.fi/mautrix-twitter/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// X is mautrix-twitter: cookies from x.com, then the XChat passcode. Pure Go. It is a paid
// feature in Bartleby; the entitlement check lives in the app, not here.
func init() {
	registerNetwork(&Network{
		Name:       "x",
		LoginFlows: []string{"cookies"},
		New:        func() bridgev2.NetworkConnector { return &connector.TwitterConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, true, "x")
			setPath(cfg, BackfillChats, "conversation_sync_limit")
			setPath(cfg, "{{ .DisplayName }}", "displayname_template")
		},
	})
}
