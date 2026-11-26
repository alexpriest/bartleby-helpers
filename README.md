# Bartleby helpers

The source of the helper programs that ship inside Bartleby.app (`Contents/Helpers/`). Each one is a
separate program. The Mac app starts it as a child process and talks to it only over stdin/stdout
(NDJSON) and the SQLite files it writes. The app itself is not part of this repository.

| Helper | What it does | Licence |
| --- | --- | --- |
| `network-bridge/` (`bartleby-bridge`) | Telegram, Signal, Messenger, Instagram, LinkedIn and X, built on the mautrix bridgev2 connectors | AGPL-3.0 |
| `whatsapp-helper/` (`bartleby-wa`) | WhatsApp as a linked device, built on whatsmeow | GPL-3.0 (via go.mau.fi/libsignal) |
| `discord-helper/` (`bartleby-discord`) | Discord DMs, built on beeper/discordgo | not yet chosen; its dependencies are BSD/MIT |

## Building

Each directory is its own Go module (Go 1.26). See the README in each one. For the bridge, pick the
networks with build tags, for example:

```sh
cd network-bridge
go build -tags bridge_telegram,bridge_messenger,bridge_instagram,bridge_linkedin,bridge_x -o bartleby-bridge .
```

Telegram needs cgo. Signal needs cgo and a `libsignal_ffi.a` built from libsignal (steps in
`network-bridge/README.md`).

## Where this comes from

This is a copy of `tools/` in the Bartleby app repository. The module paths still name that
repository, which is why they don't match this one. Each release of Bartleby names the commit of
this repository that its helpers were built from.

## Upstream licences

The mautrix connectors (telegram, meta, linkedin, signal, twitter) and libsignal are AGPL-3.0.
mautrix-go is MPL-2.0. whatsmeow is MPL-2.0. gotd is MIT. discordgo is BSD-3-Clause. Their source is
fetched by `go mod download` at the versions pinned in each `go.sum`.
