# bartleby-wa

Bartleby's WhatsApp helper: an on-device WhatsApp linked device. Spec and wire contract:
[`docs/whatsapp-spec.md`](../../docs/whatsapp-spec.md).

```sh
go test ./...
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bartleby-wa .
```

Built on [whatsmeow](https://github.com/tulir/whatsmeow) (MPL-2.0), pinned in `go.mod`.
