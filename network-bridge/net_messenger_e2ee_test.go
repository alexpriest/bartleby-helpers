//go:build bridge_messenger || bridge_instagram

package main

import (
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/endpoints"
)

// Meta removed /v2/fb_icdc_fetch on Dec 3, 2026; it answers 404 on every host. mautrix-meta
// v0.2611.0 fetched it before every e2ee device registration, so Messenger's encrypted chats
// never connected and the helper retried forever (Alex's Mac, builds 153 and 154, 92 failures in
// five hours). Upstream 0896a5760a registers without the fetch; third_party/mautrix-meta carries
// that patch. Red check: drop the mautrix-meta replace in go.mod.
func TestMetaE2EERegistrationNeverFetchesICDC(t *testing.T) {
	tables := map[string]map[string]string{
		"facebook":             endpoints.FacebookEndpoints,
		"messenger":            endpoints.MessengerEndpoints,
		"messenger-lite-ios":   endpoints.MessengerLiteIOSEndpoints,
		"messenger-lite-droid": endpoints.MessengerLiteAndroidEndpoints,
		"instagram":            endpoints.InstagramEndpoints,
	}
	for name, table := range tables {
		if url, ok := table["icdc_fetch"]; ok {
			t.Errorf("%s still routes icdc_fetch to %s, which Meta retired", name, url)
		}
		if table["icdc_register"] == "" {
			t.Errorf("%s has no icdc_register endpoint", name)
		}
	}
}
