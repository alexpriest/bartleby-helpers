//go:build bridge_linkedin

package main

import (
	"go.mau.fi/mautrix-linkedin/pkg/connector"
	"maunium.net/go/mautrix/bridgev2"
)

// LinkedIn is mautrix-linkedin, cookie login, the way Beeper does it. Pure Go.
func init() {
	registerNetwork(&Network{
		Name:       "linkedin",
		LoginFlows: []string{"cookies"},
		New:        func() bridgev2.NetworkConnector { return &connector.LinkedInConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, BackfillChats, "sync", "create_limit")
			setPath(cfg, "{{ with .Organization }}{{ . }}{{ else }}{{ .FirstName }} {{ .LastName }}{{ end }}", "displayname_template")
		},
	})
}
