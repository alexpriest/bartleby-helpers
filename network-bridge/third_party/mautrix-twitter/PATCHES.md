# Bartleby patches to mautrix-twitter v0.2609.0

The bridge module selects this source tree through its local replacement in `go.mod`. The upstream licence and licence exceptions are included.

1. In `pkg/connector/client.go` and `xchat_reconnect.go`, report connected after authentication. An uncached session uses the messages page. A cached session uses the first successful inbox page, including a resumed page. The existing background import continues. Transient import errors after authentication leave the connection status intact.
2. In `pkg/twittermeow/rate_limit.go`, `client.go`, and `http.go`, share the longest outstanding reset deadline across a login's HTTP transports. Accept a Unix timestamp in `X-Rate-Limit-Reset` and either seconds or an HTTP date in `Retry-After`. Use 15 minutes when neither header supplies a deadline. Waiting requests respect cancellation.
3. In `pkg/twittermeow/websocket.go`, apply the same limit to the socket upgrade. When handoff catch-up receives HTTP 429, keep the socket and keepalives running and retry on that connection after reset. Live frame processing follows catch-up, preserving upstream event order.
4. In `pkg/connector/xchat_reconnect.go` and `pkg/twittermeow/xchat_send.go`, compare inbox event sequence IDs with the checkpoint at the start of the run. Up to two inbox items are processed at once. The first 429 disables further gap requests for that run, including later pages. Deferred gaps hold the persisted cursor and sequence so a future run can revisit them. Fresh imports continue to use upstream backfill for older history.

Run these commands from `tools/network-bridge`. Go treats the vendored connector as a separate module, so the second command names its patched packages explicitly.

```sh
go test ./...
go test -count=1 -tags bridge_x ./... go.mau.fi/mautrix-twitter/pkg/connector go.mau.fi/mautrix-twitter/pkg/twittermeow
go build -tags bridge_x -o /dev/null .
```
