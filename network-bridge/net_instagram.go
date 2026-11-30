//go:build bridge_instagram

package main

import (
	"go.mau.fi/mautrix-meta/pkg/igconnector"
	"maunium.net/go/mautrix/bridgev2"
)

// Instagram is mautrix-meta's Instagram connector. Pure Go.
func init() {
	registerNetwork(&Network{
		Name:       "instagram",
		LoginFlows: []string{"instagram"},
		New:        func() bridgev2.NetworkConnector { return &igconnector.IGConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, false, "send_presence_on_typing")
		},
	})
}
