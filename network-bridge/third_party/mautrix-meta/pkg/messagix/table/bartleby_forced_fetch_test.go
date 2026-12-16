package table

import "testing"

// Facebook names the procedure in "sp"; without a table entry the decoder skipped it ("Skipping
// dependency with no reference") and new Marketplace threads were never fetched (2026-12-16).
func TestLazyThreadForcedFetchIsKnown(t *testing.T) {
	deps := SPToDepMap([]string{"lazyThreadForcedFetch"})
	if deps["lazyThreadForcedFetch"] != "LSLazyThreadForcedFetch" {
		t.Fatalf("lazyThreadForcedFetch maps to %q", deps["lazyThreadForcedFetch"])
	}
}
