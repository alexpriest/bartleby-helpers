//go:build bridge_messenger

package main

import "testing"

// Meta retired messenger.com: it redirects to facebook.com, so the "messenger" cookie flow waited
// for a messenger.com page and messenger.com cookies that never came, and sign-in stalled on
// Facebook (Alex, build 137, 2026-11-30). The "facebook" flow reads facebook.com's cookies and
// finishes on facebook.com. Red check: put the flow back to "messenger".
func TestMessengerSignsInThroughFacebook(t *testing.T) {
	n := networks["messenger"]
	if n == nil {
		t.Fatal("messenger is not registered")
	}
	if len(n.LoginFlows) != 1 || n.LoginFlows[0] != "facebook" {
		t.Fatalf("messenger offers %v, want [facebook]", n.LoginFlows)
	}
	offered := n.offeredFlows(n.New().GetLoginFlows())
	if len(offered) != 1 || offered[0].ID != "facebook" {
		t.Fatalf("the connector offers %v, want the facebook.com cookie flow", offered)
	}
}
