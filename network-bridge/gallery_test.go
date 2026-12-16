package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
)

func TestSharedCarouselKeepsEveryItem(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := requestStore(t, "instagram")
	a := NewAdapter(dir, s, NewEmitter(io.Discard))
	fetched := make(chan string, 8)
	galleryFetch = func(_ context.Context, address string) (io.ReadCloser, string, error) {
		fetched <- address
		if strings.Contains(address, "broken") {
			return nil, "", errors.New("gone")
		}
		mime := "image/jpeg"
		if strings.HasSuffix(address, ".mp4") {
			mime = "video/mp4"
		}
		return io.NopCloser(strings.NewReader("bytes of " + address)), mime, nil
	}
	t.Cleanup(func() { galleryFetch = nil })

	key := networkid.PortalKey{ID: "dm", Receiver: "me"}
	content := &event.Content{
		Parsed: &event.MessageEventContent{MsgType: event.MsgImage, Body: "**kswansky caption**"},
		Raw: map[string]any{galleryExtraKey: []map[string]any{
			{"url": "https://cdn/1.jpg", "width": 1080, "height": 1350},
			{"url": "https://cdn/2.mp4", "poster": "https://cdn/2.jpg", "video": true, "shared": true},
			{"url": "https://cdn/broken.jpg"},
		}},
	}
	meta := &database.Message{ID: "m1", SenderID: "friend", Timestamp: time.UnixMilli(1000)}
	m := a.messageRow(ctx, key, event.EventMessage, content, meta, true, false)
	if len(m.gallery) != 3 {
		t.Fatalf("want 3 refs, got %d", len(m.gallery))
	}
	if _, err := s.Put(ctx, m); err != nil {
		t.Fatal(err)
	}
	state, err := a.storeGallery(ctx, m.ChatJID, m.ID, m.gallery)
	if err != nil || state != galleryDone {
		t.Fatalf("state %q err %v", state, err)
	}
	got, items, ok := s.GalleryState(ctx, m.ChatJID, m.ID)
	if !ok || got != galleryDone || len(items) != 2 {
		t.Fatalf("stored %q %d %v", got, len(items), ok)
	}
	if items[0].Mime != "image/jpeg" || items[0].Width != 1080 || items[0].Video {
		t.Fatalf("first item: %+v", items[0])
	}
	if !items[1].Video || !items[1].Shared || items[1].PosterPath == "" || items[1].Mime != "video/mp4" {
		t.Fatalf("video item: %+v", items[1])
	}
	for _, item := range items {
		if _, err := os.Stat(filepath.Join(dir, item.Path)); err != nil {
			t.Fatalf("file missing: %v", err)
		}
	}
}

func TestGalleryWithOneSurvivorFails(t *testing.T) {
	ctx := context.Background()
	s := requestStore(t, "instagram")
	a := NewAdapter(t.TempDir(), s, NewEmitter(io.Discard))
	galleryFetch = func(_ context.Context, address string) (io.ReadCloser, string, error) {
		if strings.Contains(address, "broken") {
			return nil, "", errors.New("gone")
		}
		return io.NopCloser(strings.NewReader("x")), "image/jpeg", nil
	}
	t.Cleanup(func() { galleryFetch = nil })
	state, err := a.storeGallery(ctx, "c", "m", []GalleryRef{{URL: "https://cdn/a.jpg"}, {URL: "https://cdn/broken.jpg"}})
	if err != nil || state != galleryFailed {
		t.Fatalf("state %q err %v", state, err)
	}
}

func TestNoGalleryWithoutTheExtra(t *testing.T) {
	if galleryFrom(&event.Content{Raw: map[string]any{"external_url": "x"}}) != nil {
		t.Fatal("no extra, no gallery")
	}
	if galleryFrom(&event.Content{Raw: map[string]any{galleryExtraKey: []map[string]any{{"url": "a"}}}}) != nil {
		t.Fatal("one item is no gallery")
	}
}

func TestPostShortcode(t *testing.T) {
	for address, want := range map[string][2]string{
		"https://www.instagram.com/p/Dcr9oVADuldT/?carousel_share_child_media_id=99&x=1": {"Dcr9oVADuldT", "99"},
		"https://instagram.com/kswansky/p/ABC/":                                          {"ABC", ""},
	} {
		code, child, ok := postShortcode(address)
		if !ok || code != want[0] || child != want[1] {
			t.Fatalf("%s: %q %q %v", address, code, child, ok)
		}
	}
	for _, address := range []string{"https://www.instagram.com/reel/abc/", "https://example.com/p/abc/", "nonsense"} {
		if _, _, ok := postShortcode(address); ok {
			t.Fatalf("%s should not be a post", address)
		}
	}
}
