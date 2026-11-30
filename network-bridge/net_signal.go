//go:build bridge_signal

package main

import (
	"go.mau.fi/mautrix-signal/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// Signal needs cgo and libsignal_ffi (Rust); README.md has the Mac build.
func init() {
	registerNetwork(&Network{
		Name:       "signal",
		LoginFlows: []string{"qr"},
		New:        func() bridgev2.NetworkConnector { return &connector.SignalConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, "Bartleby", "device_name")
			setPath(cfg, "", "note_to_self_avatar")
			setPath(cfg, `{{or .ContactName .ProfileName .PhoneNumber .Username "Unknown user"}}`, "displayname_template")
		},
	})
}
