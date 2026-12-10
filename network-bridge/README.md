# bartleby-bridge

Bartleby's helper for Telegram, Signal, Messenger, Instagram, LinkedIn and X. One process per
network account (`--network NAME`). It embeds that network's mautrix bridgev2 connector, with a
local adapter (`adapter.go`) where a Matrix homeserver would be. It speaks NDJSON on
stdin/stdout like `bartleby-wa` and writes `messages.sqlite`, which Bartleby reads read-only.

The contract is `docs/network-bridge-spec.md`. Read it before you change anything here.

## Files

| File | What it holds |
| --- | --- |
| `main.go` | Flags, verbs, the directory lock, `--config` secrets, the NDJSON emitter. |
| `bridge.go` | The bridge: config, login flows, `serve` commands, the two-database rule, logout. |
| `adapter.go` | The local `MatrixConnector` / `MatrixAPI`: rows, events, media, the double puppet. |
| `store.go` | `messages.sqlite` (schema `bridge-4`: `message.html` keeps the connector's formatting, `message.caption` a document's caption). |
| `networks.go` | The network registry, connector config, and `privateNetwork` (forces `ImplicitReadReceipts` off). |
| `net_*.go` | One network per file, each behind its build tag. |
| `fake_test.go`, `bridge_test.go` | An in-memory fake connector and the end-to-end tests. |

## Build tags

| Tag | Network | cgo |
| --- | --- | --- |
| `bridge_telegram` | Telegram (mautrix-telegram) | yes (`go.mau.fi/webp`) |
| `bridge_signal` | Signal (mautrix-signal) | yes (`libsignal_ffi`, Rust) |
| `bridge_messenger` | Messenger (mautrix-meta `connector`) | no |
| `bridge_instagram` | Instagram (mautrix-meta `igconnector`) | no |
| `bridge_linkedin` | LinkedIn (mautrix-linkedin) | no |
| `bridge_x` | X (mautrix-twitter) | no |

`bartleby-bridge version` lists the networks a binary carries.

Go 1.26 is required. With an older local Go, `GOTOOLCHAIN=auto` fetches it.

## Build

The four pure-Go networks cross-compile from anywhere:

```sh
cd tools/network-bridge
GOTOOLCHAIN=auto GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 \
  go build -tags "bridge_messenger bridge_instagram bridge_linkedin bridge_x" -o bartleby-bridge .
```

### On the Mac, with Telegram and Signal

Telegram needs cgo, so it builds on the Mac with the Xcode command line tools. Signal also needs
`libsignal_ffi.a`, a Rust static library, at the exact version mautrix-signal pins. For
mautrix-signal v0.2611.0 that version is libsignal **v0.106.1**
(`go.mau.fi/mautrix-signal/pkg/libsignalgo/signalversion`).

1. Install Rust (`rustup`) and `protoc` (`brew install protobuf`). libsignal also needs `cmake`
   and clang, both in the Xcode tools.
2. Build libsignal-ffi for both architectures:

   ```sh
   git clone --depth 1 --branch v0.106.1 https://github.com/signalapp/libsignal.git ~/tmp/libsignal
   cd ~/tmp/libsignal
   rustup target add aarch64-apple-darwin x86_64-apple-darwin
   for t in aarch64-apple-darwin x86_64-apple-darwin; do
     MACOSX_DEPLOYMENT_TARGET=14.0 RUSTFLAGS="-Ctarget-feature=-crt-static" RUSTC_WRAPPER="" \
       cargo build -p libsignal-ffi --profile=release --target "$t"
   done
   ```

3. Build each architecture with cgo, then join them:

   ```sh
   cd tools/network-bridge
   TAGS="bridge_telegram bridge_signal bridge_messenger bridge_instagram bridge_linkedin bridge_x"
   for arch in arm64 amd64; do
     t=$([ $arch = arm64 ] && echo aarch64-apple-darwin || echo x86_64-apple-darwin)
     MACOSX_DEPLOYMENT_TARGET=14.0 CGO_ENABLED=1 GOOS=darwin GOARCH=$arch \
       CGO_LDFLAGS="-L$HOME/tmp/libsignal/target/$t/release" \
       GOTOOLCHAIN=auto go build -tags "$TAGS" -o bartleby-bridge-$arch .
   done
   lipo -create -output bartleby-bridge bartleby-bridge-arm64 bartleby-bridge-amd64
   ./bartleby-bridge version
   ```

⚠️ These Mac steps have not been run yet; the helper was written on Linux. What has been checked
there: Telegram builds and its tests pass with cgo, and `bridge_signal` compiles and passes
`go vet`. Its link fails only with `cannot find -lsignal_ffi`. Leave a tag out and its network is
left out of the binary.

## Telegram's api_id and api_hash

Telegram needs an app ID from my.telegram.org. Pass it as `--config FILE`, a JSON file:

```json
{"api_id": 12345, "api_hash": "0123456789abcdef0123456789abcdef"}
```

`telegram_api_id` / `telegram_api_hash` are also accepted, and the environment variables
`BARTLEBY_TELEGRAM_API_ID` / `BARTLEBY_TELEGRAM_API_HASH` override the file. Without them, the
helper does not crash. `status` reports `login_unavailable`, `serve` sends `login_flows` with no
flows and an `unavailable` reason, and `login_start` and every send answer `ok:false`.

## Test

```sh
cd tools/network-bridge
GOTOOLCHAIN=auto CGO_ENABLED=0 go test -count=1 -tags "bridge_messenger bridge_instagram bridge_linkedin bridge_x" ./...
GOTOOLCHAIN=auto CGO_ENABLED=1 go test -count=1 -race -tags "bridge_telegram bridge_messenger bridge_instagram bridge_linkedin bridge_x" ./...
```

The tests never touch a real network. `fake_test.go` registers an in-memory connector named
`fake`, which `version` hides. The tests run `serve` in-process against it and read its NDJSON.
`TestCompiledConnectorsOpen` opens each real compiled-in connector. It has no login, so the
connector only upgrades its own tables and nothing connects.

## Licence

Every connector is AGPL-3.0, mautrix-go is MPL-2.0, and libsignal is AGPL-3.0. So
`bartleby-bridge` is AGPL-3.0 and must ship with its source offered. Bartleby talks to it only
over stdin/stdout and files, and never links it.

## Message requests

The chat schema is `bridge-2` or later. `chat.message_request` is an integer boolean exposed as
`message_request` in chat events and chat-list output. Existing stores gain the column with
`ALTER TABLE`; messages and chat state remain intact. `request_accepted` records an explicit
local acceptance so future messages, state updates, and restarts cannot undo that decision.
Sending also clears the flag. Existing bridgev2 portal flags are copied on startup, and
`m.bridge` / `uk.half-shot.bridge` channel state updates keep them current.

Telegram uses only data the connector already stores. For a DM, the other user's
`GhostMetadata.SourceIsContact` must be false (an absent value means false), the user must not
be service account `777000`, and the chat must contain no `from_me` message. Bots are included.
For a group or supergroup, there must be no `from_me` message and no sender seen in its stored
messages may be a contact. When a ghost's membership/invite event adds the local user, its sender
is kept as inviter evidence and must also not be a contact. Contact messages and own messages
clear the flag. A join without an identified inviter supplies no inviter evidence. These are
local heuristics, not Telegram's own request or spam status: an old group containing only
noncontacts and no own messages can qualify. No peer-settings fetch, age test, or new API call
is used. Service actions converted upstream into membership changes use the same inviter path;
the adapter does not receive raw Telegram service-action objects.

Commands on `serve` stdin:

```json
{"id":"accept-1","cmd":"accept","chat":"<chat id>"}
{"id":"report-1","cmd":"report_spam","chat":"<chat id>"}
```

`accept` dispatches `BeeperAcceptMessageRequest` when the connector implements the interface;
otherwise it accepts locally. Local acceptance is saved even if the network returns an error,
and that error is returned as `ok:false`. It emits an updated chat event.

`report_spam` is an explicit action. Successful DM reporting also blocks the user through the
connector's block-user event with `ReportSpam:true`. A successful group action leaves through
`HandleMatrixMembership` with `Leave` and the logged-in user as target; it does not report spam.
Success removes the chat and its message rows from this helper's local message store and returns
`action:"report_and_block"` or `action:"leave"` along with `chat` and `ok:true`. It keeps
bridgev2's portal and message metadata. An error retains the local chat; a remote report may
have partially succeeded (Telegram blocks before reporting). There is no automatic retry.

| Network | Accept | `report_spam` on DM | `report_spam` on group |
| --- | --- | --- | --- |
| Signal | Remote + local | Report and block, when eligible received-message GUIDs exist | Leave only |
| Telegram | Local | Report and block, subject to connector capabilities | Leave only, including supergroups/channels |
| Messenger | Remote + local | Refuse | Leave only |
| Instagram | Remote + local | Refuse | Leave only |
| LinkedIn | Local | Refuse | Leave only |
| X (`x`) | Remote + local | Refuse | Refuse; its membership handler supports invites only |
| Bluesky | Local | Refuse | Refuse; no leave interface |

Telegram forum topics refuse: the upstream membership handler would leave the entire parent
group. Self chats and bot logins can also refuse a DM report when the connector's per-chat
`ReportSpam` capability is false. Signal's reporter returns an error when no eligible received
messages have server GUIDs. No connector in this table implements a block-only fallback for
`report_spam`. Discord uses a separate helper and was outside this change.

WhatsApp uses schema `7` in `tools/whatsapp-helper`: DMs only, no address-book full/first name
for the JID or its mapped PN, and no own message. Push names are not contact evidence. Its
local contact snapshot, LID mappings, incoming/outgoing messages and contact sync update the
flag. `accept` is local and persistent; `report_spam` refuses for every chat kind.
