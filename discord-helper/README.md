# bartleby-discord

Bartleby's Discord helper: an on-device Discord client for the person's **DMs and group DMs**.
Guild (server) channels are out of scope for this first cut and are never stored.

It speaks the network bridge contract, [`docs/network-bridge-spec.md`](../../docs/network-bridge-spec.md):
the same verbs, NDJSON events and commands, directory layout, `flock` and `messages.sqlite`
schema (`bridge-1`) as `bartleby-bridge`. mautrix-discord is not a bridgev2 connector, so this is
a direct client on [Beeper's fork of discordgo](https://github.com/beeper/discordgo), which
carries user-account support.

```sh
go test ./...
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bartleby-discord .
GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bartleby-discord .
```

No cgo. The tests never reach a network: every request goes to a local fake (`fake_test.go`)
through a transport that refuses any host it does not know.

## Files

`~/Library/Application Support/Bartleby/Networks/discord/` (or `--dir`):

| File | What | Who reads it |
| --- | --- | --- |
| `session.json` | The token and whose it is. **0600**, written atomically. The only place the token lives. | The helper alone. |
| `messages.sqlite` | History, schema `bridge-1`. Never holds the token. | Bartleby, read-only. |
| `media/<chat>/<id>.<ext>` | Downloaded attachments, at most 50 MB each. | Bartleby. |
| `media/avatars/` | Profile and group pictures. | Bartleby. |
| `.lock` | `flock`: one process per account. | |

**Two-database rule.** `session.json` plays the part the contract gives `bridge.db`. `serve`
refuses (`error` with `"code":"store_mismatch"`, exit 1) when `session.json` exists without
`messages.sqlite`, or when a `messages.sqlite` that belongs to an account (`meta.remote_id`)
exists without `session.json`. A login as a different account than the stored history's is
refused the same way. `logout` deletes all of it together and is the way out.

A token Discord rejects is forgotten (the account ID stays in `session.json`), `bridge_state`
`BAD_CREDENTIALS` and `logged_out` are emitted, and the process exits **3**. The next `serve`
offers the login flows.

## Verbs and protocol

`version`, `status`, `chats`, `messages CHAT`, `serve`, `logout`, with `--network discord`
(the default; any other value is refused), `--dir`, and `--config` (accepted, unused: Discord
needs no secrets from Bartleby).

`serve` emits `login_flows` (`qr`, `token`) when not logged in, then `login_step` /
`login_complete` / `login_failed`; `bridge_state` (`CONNECTED`, `TRANSIENT_DISCONNECT`,
`BAD_CREDENTIALS`), plus `connected` / `disconnected` as `bartleby-wa` does; `message`, `chat`,
`backfill`, `edit`, `delete`, `reaction`, `read_state`, `media_failed`, `result`, `error`.

Commands: `login_start` (`qr` or `token`), `login_submit` (`step_id` `discord.token`,
`fields.token`), `login_cancel`, `send` (with `reply_to`), `react` (empty `emoji` removes),
`edit`, `unsend`, `send_file`, `status`, `logout`. Anything else, `mark_read` included, answers
`ok:false`, `"error":"unsupported"`. A send's row is in `messages.sqlite` before its `result` is
written. Sends go only to DMs the helper has stored, which also keeps every send out of guilds.

### Login

- **`qr`**: Discord's remote-auth gateway (`wss://remote-auth-gateway.discord.gg/?v=2`), written
  from the protocol in `remoteauth.go`: a fresh RSA-2048 key, the nonce proof, then
  `display_and_wait` `qr` with `https://discord.com/ra/<fingerprint>`, a second step when the
  phone scans it, and the ticket exchanged at `/api/v9/users/@me/remote-auth/login` for the
  token, encrypted to that key. The key never leaves memory.
- **`token`**: a `user_input` step with one field, `token`. Checked with `GET /users/@me` before
  it is saved. Bot and OAuth tokens are refused.

## What it sends, exactly

The gateway session is the fork's user-client default, unchanged. On `IDENTIFY`:

- `properties`: `os` Windows, `os_version` 10, `browser` Chrome, Chrome 144's user agent,
  `release_channel` stable, `system_locale` en-US, `client_build_number` (the fork's 497254, or
  the current one read from discord.com before connecting, as Discord's web client and
  mautrix-discord do), a random `client_launch_id`, a `launch_signature`, `client_app_state`
  focused, `has_client_mods` false, `is_fast_connect` false, `gateway_connect_reasons`
  AppSkeleton.
- `presence`: **`status` "invisible"**, `afk` true, no activities. This is the fork's default for a
  user token and the helper never changes it: there is no presence update anywhere in the code,
  and a test fails if the identify carries anything but `invisible`.
- `capabilities`, an empty `client_state`, `compress` false, no intents.

After `READY` the fork sends one `UPDATE_TIME_SPENT_SESSION_ID` (op 41) and then heartbeats as
op 40 with a `foregrounded` QoS, as the web client does. REST calls carry the matching browser
headers and `X-Super-Properties`.

Unprompted, the helper also: fetches `discord.com/channels/@me` and its main script once per
connect (build number and gateway); backfills on the first login the last 50 messages of the 100
most recent DM channels, 300 ms apart, and after that only what arrived while it was away;
downloads attachments (≤ 50 MB) and profile pictures from Discord's CDN; and fetches a channel it
has not seen when a new DM's first message arrives.

## What it never does

No typing indicator, no read acknowledgement, no presence or settings change, no telemetry.
`guard.go` enforces it in code: every HTTP request (REST, CDN and websocket handshakes) passes a
`Guard` transport that refuses non-Discord hosts, `…/typing`, `…/ack`, `/read-states`, writes to
`/users/@me/settings*`, and `/science` / `/metrics` / `/track`. The person's own reads in other
Discord clients (READY's `read_state`, `MESSAGE_ACK`) are recorded in `chat.read_through`; nothing
is sent for them.

## Mapping

| Discord | Row |
| --- | --- |
| channel ID | `chat.jid`; a DM's `other_user` is the other person's user ID |
| message | first row has the message ID; text-only is `kind` text |
| attachments | one row each; the first carries the text as its caption, the rest are `<id>.1`, `<id>.2` |
| reply | `reply_to` and `target_id` = the referenced message |
| edit | `text` replaced, `edited_at` set; the timestamp never moves |
| delete | every part kept with `deleted = 1` and blank text; its reactions removed |
| reaction | `kind` reaction, ID `reaction:<target>:<user>`, one per sender and target (newest wins); custom emoji as `<:name:id>` |
| sticker / poll / embed-only / system message | `sticker`, `unsupported:poll`, `unsupported:embed`, `unsupported:<call, recipient_add, …>` |
| user | `contact.push_name` = display name; `identifier` stays empty (Discord never gives another person's phone or email) |

Backfill can only see the person's **own** reactions on old messages (Discord's message list says
whether "me" reacted, not who else did); everyone's reactions are recorded live from then on.

`message` has two helper-private columns after the contract's: `media_url` and `media_size`, the
attachment still to download, so an interrupted download resumes on the next start.

## Licences

The helper's dependencies are all permissive: discordgo and Beeper's fork (BSD-3-Clause),
`coder/websocket` (ISC), `google/uuid` (BSD-3-Clause), `modernc.org/sqlite` and its runtime
(BSD-3-Clause, with MIT-licensed `go-humanize`, `go-isatty` and `go-strftime`). `go.mod` pins them.
Unlike `bartleby-bridge` and `bartleby-wa`, nothing in this binary is GPL or AGPL.
mautrix-discord's `remoteauth` package (AGPL-3.0) was read for the protocol's shape only; no code
was copied.
