# Bartleby patches to mautrix-meta v0.2611.0

The bridge module selects this source tree through its local replacement in `go.mod`. The upstream licence is included.

1. Upstream commit `0896a5760a` ("e2ee-register: register without fetching ICDC", mautrix/meta#718, 2026-12-04), applied unchanged. Meta removed `/v2/fb_icdc_fetch` on every host around 23:30 UTC on 2026-12-03 and it now answers 404, so every e2ee device registration failed with `failed to fetch ICDC metadata: unexpected status code 404` and retried forever. `RegisterE2EE` now posts `fb_register_v2` without the fetch and without the `icdc_list`, `icdc_ts`, `icdc_seq` and `ihash` fields, and the `icdc_fetch` endpoints are gone.

Taken as a patch rather than a version bump because the upstream commit after v0.2611.0 requires a newer `maunium.net/go/mautrix`, whose `l10n.Message` login fields break the Telegram, Signal and X connectors at their pinned versions. Drop this tree when every connector moves to a mautrix-meta release that includes the commit.

Run from `tools/network-bridge`:

```sh
go test -tags bridge_messenger -run TestMetaE2EERegistrationNeverFetchesICDC .
```

2. Bartleby's own (2026-12-09): `igconv.wrapXMACaption` keeps a shared reel's author. A reel share's XMA carries no `title_text`, only the author in `header_title_text`, and the caption dropped the header, so Bartleby could only say "Instagram reel". When the title is empty and the header is not, the header becomes the bold title line, the shape a shared post's title already has. Posts, which have a title, are unchanged.

```sh
go test go.mau.fi/mautrix-meta/pkg/msgconv/igconv
```

3. Bartleby's own (2026-12-16): a shared carousel post keeps its whole gallery. `fetchXMAMedia` already fetches the post, whose response lists every item, and used to keep only the shared one. `igconv.GalleryOf` lists them all, and the converted part carries them under `com.bartleby.gallery` (`igconv/gallery.go`). The bridge adapter downloads them beside the message. `igconv.FetchGallery` asks for a post by its shortcode, for shares that arrived before this patch. No extra request is made for a new share.

```sh
go test go.mau.fi/mautrix-meta/pkg/msgconv/igconv
```
