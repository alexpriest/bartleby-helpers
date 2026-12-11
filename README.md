# Bartleby helpers

The source of the helper programs that ship inside Bartleby.app (`Contents/Helpers/`), published
automatically with each release. This copy matches **Bartleby 0.8.1 (build 174)**, app commit
`22b9e9c9`.

Each helper is a separate program. The Mac app starts it as a child process and talks to it only
over stdin/stdout (NDJSON) and the SQLite files it writes. The app itself is not part of this
repository.

| Helper | What it does | Licence |
| --- | --- | --- |
| `network-bridge/` (`bartleby-bridge`) | Telegram, Signal, Bluesky, Messenger, Instagram, LinkedIn and X, built on the mautrix bridgev2 connectors | AGPL-3.0 |
| `whatsapp-helper/` (`bartleby-wa`) | WhatsApp as a linked device, built on whatsmeow | GPL-3.0 (via go.mau.fi/libsignal) |

## What the app itself promises

`app-trust/` is a slice of the Mac app's own source, published to be read: the list of every
place on your Mac the app touches (`ProtectedPaths`), the record of every network request it
makes (`NetworkLedger`), the promises on its first setup screen (`TrustClaims`), and the tests
that fail the build when the code stops matching them. It does not build by itself, and no licence
is granted for it. The rest of the app is not published.

## Building

Each directory is its own Go module. See the README in each one. For the bridge, pick the networks
with build tags, for example:

```sh
cd network-bridge
go build -tags bridge_telegram,bridge_messenger,bridge_instagram,bridge_linkedin,bridge_x,bridge_bluesky -o bartleby-bridge .
```

Telegram needs cgo and an api_id/api_hash pair of your own from my.telegram.org, supplied at build
time. Signal needs cgo and a `libsignal_ffi.a` built from libsignal (steps in
`network-bridge/README.md`).

## Upstream licences

The mautrix connectors and libsignal are AGPL-3.0. mautrix-go is MPL-2.0. whatsmeow is MPL-2.0.
gotd is MIT. Their source is fetched by `go mod download` at the versions pinned in each `go.sum`.
