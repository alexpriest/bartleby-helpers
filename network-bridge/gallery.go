package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/event"
)

// A shared Instagram carousel post: every photo and video in it, kept beside the message so the
// chat can step through them (2026-12-16, Alex: "if it's a gallery I can't click through or swipe
// in the chat"). The connector names the items' addresses when a share arrives (mautrix-meta
// patch 3); this file downloads them into media/ and records one share_gallery row per message.

// galleryExtraKey is igconv.GalleryExtraKey, repeated so this file builds without the connector.
const galleryExtraKey = "com.bartleby.gallery"

// GalleryRef is one item as the connector names it.
type GalleryRef struct {
	URL    string `json:"url"`
	Poster string `json:"poster,omitempty"`
	Video  bool   `json:"video,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Shared bool   `json:"shared,omitempty"`
}

// GalleryItem is one item as Bartleby reads it: files relative to the network directory.
type GalleryItem struct {
	Path       string `json:"path"`
	Mime       string `json:"mime,omitempty"`
	PosterPath string `json:"poster_path,omitempty"`
	Video      bool   `json:"video,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	Shared     bool   `json:"shared,omitempty"`
}

// Gallery states. "single" is a post asked about that turned out to have one item, so nobody
// asks again.
const (
	galleryDone   = "done"
	gallerySingle = "single"
	galleryFailed = "failed"
)

const gallerySchema = `
CREATE TABLE IF NOT EXISTS share_gallery (
	chat_jid   TEXT NOT NULL,
	message_id TEXT NOT NULL,
	state      TEXT NOT NULL,
	items      TEXT NOT NULL DEFAULT '[]',
	updated_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (chat_jid, message_id)
);`

func (s *MessageStore) PutGallery(ctx context.Context, chat, id, state string, items []GalleryItem) error {
	if items == nil {
		items = []GalleryItem{}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO share_gallery (chat_jid, message_id, state, items, updated_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (chat_jid, message_id) DO UPDATE SET
		state = excluded.state, items = excluded.items, updated_at = excluded.updated_at`,
		chat, id, state, string(raw), time.Now().UnixMilli())
	return err
}

func (s *MessageStore) GalleryState(ctx context.Context, chat, id string) (string, []GalleryItem, bool) {
	var state, raw string
	err := s.db.QueryRowContext(ctx, `SELECT state, items FROM share_gallery WHERE chat_jid = ? AND message_id = ?`,
		chat, id).Scan(&state, &raw)
	if errors.Is(err, sql.ErrNoRows) || err != nil {
		return "", nil, false
	}
	var items []GalleryItem
	_ = json.Unmarshal([]byte(raw), &items)
	return state, items, true
}

// galleryFrom reads the connector's items off a converted part's extra fields.
func galleryFrom(content *event.Content) []GalleryRef {
	if content == nil || content.Raw == nil {
		return nil
	}
	value, ok := content.Raw[galleryExtraKey]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var refs []GalleryRef
	if json.Unmarshal(raw, &refs) != nil || len(refs) < 2 {
		return nil
	}
	return refs
}

// galleryFetch downloads one address. Instagram's CDN addresses are signed and need no session.
// Tests replace it.
var galleryFetch = func(ctx context.Context, address string) (io.ReadCloser, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.0 Safari/605.1.15")
	resp, err := galleryHTTP.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, "", fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	return resp.Body, resp.Header.Get("Content-Type"), nil
}

var galleryHTTP = &http.Client{Timeout: 2 * time.Minute}

// galleriesInFlight keeps one download of a message's gallery at a time.
var galleriesInFlight sync.Map

// storeGallery downloads every item and records the gallery, then tells Bartleby the message
// changed. Items that fail are left out; fewer than two left is a failed gallery, and the share
// stays the one picture it was.
func (a *Adapter) storeGallery(ctx context.Context, chat, id string, refs []GalleryRef) (string, error) {
	key := chat + "\x00" + id
	if _, busy := galleriesInFlight.LoadOrStore(key, true); busy {
		return "", errors.New("gallery download already running")
	}
	defer galleriesInFlight.Delete(key)

	var items []GalleryItem
	for _, ref := range refs {
		item := GalleryItem{Video: ref.Video, Width: ref.Width, Height: ref.Height, Shared: ref.Shared}
		file, mimeType, err := a.downloadGalleryFile(ctx, ref.URL, ref.Video)
		if err != nil {
			a.out.Error("", "gallery item: "+err.Error())
			continue
		}
		item.Path, item.Mime = file, mimeType
		if ref.Poster != "" {
			if poster, _, err := a.downloadGalleryFile(ctx, ref.Poster, false); err == nil {
				item.PosterPath = poster
			}
		}
		items = append(items, item)
	}
	state := galleryDone
	if len(items) < 2 {
		state, items = galleryFailed, nil
	}
	if err := a.store.PutGallery(ctx, chat, id, state, items); err != nil {
		return "", err
	}
	a.out.Emit(map[string]any{"event": "gallery", "chat": chat, "id": id, "state": state, "count": len(items)})
	return state, nil
}

func (a *Adapter) downloadGalleryFile(ctx context.Context, address string, video bool) (string, string, error) {
	body, contentType, err := galleryFetch(ctx, address)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	mimeType, _, _ := mime.ParseMediaType(contentType)
	if mimeType == "" || mimeType == "application/octet-stream" {
		if video {
			mimeType = "video/mp4"
		} else {
			mimeType = "image/jpeg"
		}
	}
	name := ""
	if u, err := url.Parse(address); err == nil {
		name = path.Base(u.Path)
	}
	uri, err := a.storeMedia(body, name, mimeType)
	if err != nil {
		return "", "", err
	}
	rel, _ := a.mediaPath(uri)
	return rel, mimeType, nil
}

// keepGallery starts the download of a gallery that arrived with a message, off the event path:
// the message shows its first picture at once and gains the rest when they land.
func (a *Adapter) keepGallery(chat, id string, refs []GalleryRef) {
	if len(refs) < 2 {
		return
	}
	if state, _, ok := a.store.GalleryState(context.Background(), chat, id); ok && state == galleryDone {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if _, err := a.storeGallery(ctx, chat, id, refs); err != nil {
			a.out.Error("", "gallery: "+err.Error())
		}
	}()
}

// postShortcode is the shortcode of an Instagram post address, and the carousel child it was
// shared from, if any.
func postShortcode(address string) (shortcode, child string, ok bool) {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return "", "", false
	}
	host := strings.ToLower(u.Host)
	if host != "instagram.com" && !strings.HasSuffix(host, ".instagram.com") {
		return "", "", false
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	// /p/<code>/ or /<handle>/p/<code>/
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == "p" && parts[i+1] != "" {
			return parts[i+1], u.Query().Get("carousel_share_child_media_id"), true
		}
	}
	return "", "", false
}

// errNotGallery is what a network's FetchGallery answers for a post with one item.
var errNotGallery = errors.New("not a gallery")

// gallery is the "gallery" command: {"cmd":"gallery","chat":…,"target":<message row>,"text":<post
// address>}. It answers with the gallery's state once its files are in media/. A message whose
// gallery is already recorded answers from the record without asking the network.
func (h *Helper) gallery(ctx context.Context, cmd Command) map[string]any {
	if cmd.Chat == "" || cmd.Target == "" {
		return failure(cmd.ID, "gallery needs chat and target")
	}
	if state, items, ok := h.store.GalleryState(ctx, cmd.Chat, cmd.Target); ok && state != galleryFailed {
		r := result(cmd.ID, true)
		r["state"], r["count"] = state, len(items)
		return r
	}
	if h.network.FetchGallery == nil {
		return failure(cmd.ID, errUnsupported)
	}
	if h.unavailable != "" {
		return failure(cmd.ID, "login unavailable: "+h.unavailable)
	}
	login := h.login()
	if login == nil || login.Client == nil {
		return failure(cmd.ID, "not logged in")
	}
	if !h.store.HasRow(ctx, cmd.Chat, cmd.Target) {
		return failure(cmd.ID, "no such message")
	}
	refs, err := h.network.FetchGallery(ctx, login.Client, cmd.Text)
	if errors.Is(err, errNotGallery) {
		if err := h.store.PutGallery(ctx, cmd.Chat, cmd.Target, gallerySingle, nil); err != nil {
			return failure(cmd.ID, err.Error())
		}
		r := result(cmd.ID, true)
		r["state"], r["count"] = gallerySingle, 0
		return r
	} else if err != nil {
		return failure(cmd.ID, err.Error())
	}
	state, err := h.adapter.storeGallery(ctx, cmd.Chat, cmd.Target, refs)
	if err != nil {
		return failure(cmd.ID, err.Error())
	}
	r := result(cmd.ID, true)
	r["state"] = state
	return r
}
