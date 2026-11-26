package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
)

// MaxMediaBytes is the contract's cap on one downloaded file: 50 MB. A bigger attachment stays a
// labelled row (media_state 'failed') and is never fetched.
const MaxMediaBytes = 50 << 20

var errTooLarge = errors.New("larger than the 50 MB cap")

func (h *Helper) wakeMedia() {
	select {
	case h.mediaWake <- struct{}{}:
	default:
	}
}

// downloadMedia fetches queued attachments from Discord's CDN, newest first, into
// media/<chat>/, and re-announces each row as a `message` event once its file is there.
func (h *Helper) downloadMedia(ctx context.Context) {
	for {
		pending, err := h.store.PendingMedia(ctx, 20)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			pending = nil
		}
		for _, p := range pending {
			if ctx.Err() != nil {
				return
			}
			rel, mt, err := h.fetchAttachment(ctx, p)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				_ = h.store.MediaFailed(ctx, p.ChatJID, p.ID)
				h.out.Emit(map[string]any{"event": "media_failed", "chat": p.ChatJID, "id": p.ID, "error": err.Error()})
				continue
			}
			if err := h.store.MediaDone(ctx, p.ChatJID, p.ID, rel, mt); err != nil {
				continue
			}
			if row, found, _ := h.store.Get(ctx, p.ChatJID, p.ID); found {
				h.out.Emit(map[string]any{"event": "message", "message": row})
			}
		}
		if len(pending) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-h.mediaWake:
		case <-time.After(time.Minute):
		}
	}
}

// mediaRel is where a row's file goes, relative to the network directory.
func mediaRel(chat, id, name, mt string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if ext == "" || len(ext) > 6 {
		if exts, _ := mime.ExtensionsByType(mt); len(exts) > 0 {
			ext = exts[0]
		}
	}
	return filepath.Join("media", safeName(chat), safeName(id)+ext)
}

func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '.', r == '-', r == '_':
			return r
		}
		return '_'
	}, s)
}

func (h *Helper) fetchAttachment(ctx context.Context, p Message) (string, string, error) {
	if p.MediaSize > MaxMediaBytes {
		return "", "", errTooLarge
	}
	name := p.MediaURL
	if i := strings.IndexByte(name, '?'); i >= 0 {
		name = name[:i]
	}
	rel := mediaRel(p.ChatJID, p.ID, name, p.MediaMime)
	mt, err := h.download(ctx, p.MediaURL, rel, MaxMediaBytes)
	if err != nil {
		return "", "", err
	}
	if mt == "" {
		mt = p.MediaMime
	}
	return rel, mt, nil
}

// download GETs a CDN URL into rel (under the network dir), refusing more than limit bytes. It
// returns the response's media type.
func (h *Helper) download(ctx context.Context, url, rel string, limit int64) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	for k, v := range discordgo.DroidDownloadHeaders {
		req.Header.Set(k, v)
	}
	client := h.env.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return "", errTooLarge
	}
	abs := filepath.Join(h.dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(abs), ".download-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if n > limit {
		return "", errTooLarge
	}
	if err := os.Rename(tmp.Name(), abs); err != nil {
		return "", err
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return mt, nil
}

// keepLocalCopy files a copy of a file the person just sent, where the row's download would have
// gone, and returns that path relative to the network dir.
func (h *Helper) keepLocalCopy(chat, id, path, mt string) (string, error) {
	rel := mediaRel(chat, id, path, mt)
	abs := filepath.Join(h.dir, rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return "", err
	}
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(dst, io.LimitReader(src, MaxMediaBytes))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(abs)
		return "", err
	}
	return rel, nil
}

// queueAvatar fetches a user's picture into media/avatars/ when it is new, and records it on the
// contact and on their DM. The hash is in the file name, so an unchanged picture is never fetched
// twice.
func (h *Helper) queueAvatar(ctx context.Context, u *discordgo.User) {
	if u == nil || u.ID == "" || u.Avatar == "" {
		return
	}
	rel := filepath.Join("media", "avatars", safeName(u.ID)+"-"+safeName(u.Avatar)+".png")
	if h.store.ContactAvatar(ctx, u.ID) == rel {
		return
	}
	url := discordgo.EndpointUserAvatar(u.ID, u.Avatar)
	go h.fetchPicture(ctx, url, rel, func() {
		_ = h.store.SetContactAvatar(ctx, u.ID, rel)
		h.setDMAvatars(ctx, u.ID, rel)
	})
}

// queueChatIcon fetches a group DM's own picture.
func (h *Helper) queueChatIcon(ctx context.Context, ch *discordgo.Channel) {
	if ch.Type != discordgo.ChannelTypeGroupDM || ch.Icon == "" {
		return
	}
	rel := filepath.Join("media", "avatars", "group-"+safeName(ch.ID)+"-"+safeName(ch.Icon)+".png")
	if c, found, _ := h.store.Chat(ctx, ch.ID); found && c.AvatarPath == rel {
		return
	}
	go h.fetchPicture(ctx, discordgo.EndpointGroupIcon(ch.ID, ch.Icon), rel, func() {
		_ = h.store.SetChatAvatar(ctx, ch.ID, rel)
	})
}

func (h *Helper) setDMAvatars(ctx context.Context, userID, rel string) {
	chats, err := h.store.Chats(ctx, 1<<20)
	if err != nil {
		return
	}
	for _, c := range chats {
		if !c.IsGroup && c.OtherUser == userID && c.AvatarPath != rel {
			_ = h.store.SetChatAvatar(ctx, c.JID, rel)
		}
	}
}

// pictureLimit caps an avatar download well below the media cap.
const pictureLimit = 8 << 20

// pictureSlots bounds concurrent picture downloads, so a READY naming hundreds of people is not
// hundreds of simultaneous CDN requests.
var pictureSlots = make(chan struct{}, 3)

func (h *Helper) fetchPicture(ctx context.Context, url, rel string, done func()) {
	if _, err := os.Stat(filepath.Join(h.dir, rel)); err == nil {
		done()
		return
	}
	select {
	case pictureSlots <- struct{}{}:
	case <-ctx.Done():
		return
	}
	defer func() { <-pictureSlots }()
	if _, err := h.download(ctx, url, rel, pictureLimit); err == nil {
		done()
	}
}
