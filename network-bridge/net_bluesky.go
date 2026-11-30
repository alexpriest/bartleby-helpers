//go:build bridge_bluesky

package main

import (
	"go.mau.fi/mautrix-bluesky/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// Bluesky is mautrix-bluesky: direct messages through Bluesky's own chat API
// (chat.bsky.convo.*), signed in with a handle and an app password. Pure Go.
func init() {
	registerNetwork(&Network{
		Name:       "bluesky",
		LoginFlows: []string{"password"},
		New:        func() bridgev2.NetworkConnector { return &connector.BlueskyConnector{} },
	})
}
