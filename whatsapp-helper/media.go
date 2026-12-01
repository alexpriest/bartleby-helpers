package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waMmsRetry"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// Photos, videos and voice notes are fetched from WhatsApp's own media servers, the way the phone and every
// other linked device fetch them: the message carries a URL and a key, the bytes come back encrypted, and the
// helper decrypts them with that key. The request names the file and nothing about the person.
// It is part of the one WhatsApp connection CLAUDE.md sanctions, not a sixth network call.

// MaxVideoBytes is the largest video queued for download on its own. WhatsApp's own apps
// download videos automatically too; a longer one keeps its label rather than spending minutes
// and memory on a file the person may never open.
const MaxVideoBytes = 100 * 1024 * 1024

// keepMedia stores a photo's, video's or voice note's download details on the row record just
// wrote, and wakes the downloader when it is recent enough (and, for a video, small enough) to
// queue. A voice note is a few hundred kilobytes of Ogg Opus, which macOS plays and transcribes
// as it is.
func (h *Helper) keepMedia(ctx context.Context, m Message, content *waE2E.Message) {
	var media proto.Message
	var mime string
	queue := time.Since(time.UnixMilli(m.Timestamp)) < MediaQueueWindow
	switch {
	case content.GetImageMessage() != nil:
		img := content.GetImageMessage()
		media, mime = img, img.GetMimetype()
	case content.GetVideoMessage() != nil:
		video := content.GetVideoMessage()
		media, mime = video, videoMime(video.GetMimetype())
		queue = queue && video.GetFileLength() <= MaxVideoBytes
	case content.GetAudioMessage() != nil:
		audio := content.GetAudioMessage()
		media, mime = audio, audioMime(audio.GetMimetype())
	default:
		return
	}
	raw, err := proto.Marshal(media)
	if err != nil {
		return
	}
	if err := h.messages.PutMedia(ctx, m.ChatJID, m.ID, raw, mime, queue); err != nil {
		h.out.Error("", "store media: "+err.Error())
		return
	}
	if queue {
		h.wakeMedia()
	}
}

func (h *Helper) wakeMedia() {
	select {
	case h.mediaWake <- struct{}{}:
	default:
	}
}

// videoMime keeps a video's stored MIME type a video one, so the fetch and the retry read its
// details back as a VideoMessage even when the sender's phone left the type out.
func videoMime(mime string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(mime)), "video/") {
		return mime
	}
	return "video/mp4"
}

func isVideoMime(mime string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mime)), "video/")
}

// audioMime keeps a voice note's stored MIME type an audio one, so it reads back as an
// AudioMessage. WhatsApp's own voice notes are Ogg Opus; that is the type a phone that left it
// out meant.
func audioMime(mime string) string {
	if isAudioMime(mime) {
		return mime
	}
	return "audio/ogg; codecs=opus"
}

func isAudioMime(mime string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(mime)), "audio/")
}

// mediaMessage reads stored download details back as the message kind they came from: a
// VideoMessage for a video, an AudioMessage for a voice note, an ImageMessage for everything else
// (every row stored before videos were kept is a photo).
func mediaMessage(raw []byte, mime string) (downloadableMedia, error) {
	var m downloadableMedia
	switch {
	case isVideoMime(mime):
		m = &waE2E.VideoMessage{}
	case isAudioMime(mime):
		m = &waE2E.AudioMessage{}
	default:
		m = &waE2E.ImageMessage{}
	}
	if err := proto.Unmarshal(raw, m); err != nil {
		return nil, err
	}
	return m, nil
}

// downloadableMedia is what the fetch and the re-upload request need from a photo or a video.
type downloadableMedia interface {
	whatsmeow.DownloadableMessage
	proto.Message
	GetMediaKey() []byte
}

// withDirectPath returns the details with a re-uploaded file's new path.
func withDirectPath(m downloadableMedia, path string) {
	switch v := m.(type) {
	case *waE2E.VideoMessage:
		v.DirectPath = proto.String(path)
	case *waE2E.ImageMessage:
		v.DirectPath = proto.String(path)
	case *waE2E.AudioMessage:
		v.DirectPath = proto.String(path)
	}
}

// downloadMedia fetches queued photos and videos one at a time, newest first, for as long as the helper
// serves. Each landed photo is announced as a message event, so Bartleby redraws that bubble
// with the picture in place of its label.
func (h *Helper) downloadMedia(ctx context.Context) {
	select {
	case <-ctx.Done():
		return
	case <-h.ready:
	}
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	for {
		for h.downloadBatch(ctx) {
		}
		select {
		case <-ctx.Done():
			return
		case <-h.mediaWake:
		case <-retry.C:
		}
	}
}

// downloadBatch reports whether it fetched anything, so the loop keeps going while the queue
// moves and waits once it doesn't.
func (h *Helper) downloadBatch(ctx context.Context) bool {
	if !h.client.IsConnected() {
		return false
	}
	pending, err := h.messages.PendingMedia(ctx, 20)
	if err != nil || len(pending) == 0 {
		return false
	}
	progressed := false
	for _, p := range pending {
		if ctx.Err() != nil {
			return false
		}
		path, err := h.fetch(ctx, p)
		if err != nil {
			if expiredMediaError(err) && h.askReupload(ctx, p.ChatJID, p.ID) {
				continue
			}
			_ = h.messages.MediaFailed(ctx, p.ChatJID, p.ID, permanentMediaError(err))
			h.out.Emit(map[string]any{"event": "media_failed", "chat": p.ChatJID, "id": p.ID, "error": err.Error()})
			continue
		}
		if err := h.messages.MediaDone(ctx, p.ChatJID, p.ID, path); err != nil {
			continue
		}
		progressed = true
		h.out.Emit(map[string]any{"event": "message", "message": map[string]any{"chat": p.ChatJID, "id": p.ID}})
	}
	return progressed
}

func (h *Helper) fetch(ctx context.Context, p PendingMedia) (string, error) {
	media, err := mediaMessage(p.Proto, p.Mime)
	if err != nil {
		return "", err
	}
	data, err := h.client.Download(ctx, media)
	if err != nil {
		return "", err
	}
	return writeMedia(h.mediaDir, p.ChatJID, p.ID, p.Mime, data)
}

// writeMedia saves a photo under a name derived from its chat and ID, never from anything a
// sender chose, and renames it into place so Bartleby never reads half a file.
func writeMedia(dir, chat, id, mime string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(chat + "/" + id))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+mediaExtension(mime))
	tmp, err := os.CreateTemp(dir, ".partial-*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	return path, nil
}

func mediaExtension(mime string) string {
	switch strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0])) {
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/heic":
		return ".heic"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "video/3gpp":
		return ".3gp"
	case "video/webm":
		return ".webm"
	case "audio/mp4", "audio/x-m4a":
		return ".m4a"
	case "audio/mpeg":
		return ".mp3"
	case "audio/aac":
		return ".aac"
	default:
		if isVideoMime(mime) {
			return ".mp4"
		}
		if isAudioMime(mime) {
			return ".ogg"
		}
		return ".jpg"
	}
}

// permanentMediaError is true when WhatsApp says the file is gone, or the message never carried
// a way to fetch it. Retrying either only fails again.
func permanentMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410) ||
		errors.Is(err, whatsmeow.ErrNoURLPresent) ||
		errors.Is(err, whatsmeow.ErrFileLengthMismatch) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaHMAC) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaEncSHA256) ||
		errors.Is(err, whatsmeow.ErrInvalidMediaSHA256)
}

// expiredMediaError is true when WhatsApp's servers no longer hold the file. The sender's phone
// usually still has it and can upload it again. 403 is how WhatsApp answers an expired download
// address, and whatsmeow stops on it like 404 and 410; until build 138 the helper counted it as a
// passing failure and never asked for the re-upload.
func expiredMediaError(err error) bool {
	return errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith403) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith404) ||
		errors.Is(err, whatsmeow.ErrMediaDownloadFailedWith410)
}

// askReupload asks for an expired photo to be uploaded again: the same request WhatsApp's own
// apps send when you tap a photo that has expired. It goes to the sender's phone (or the
// person's own, for a photo they sent) and names only the message. It is asked once per photo,
// ever, and reports whether it was sent.
func (h *Helper) askReupload(ctx context.Context, chatJID, id string) bool {
	c, ok, err := h.messages.MarkMediaRetrying(ctx, chatJID, id)
	if err != nil || !ok {
		return false
	}
	media, err := mediaMessage(c.Proto, c.Mime)
	if err != nil || len(media.GetMediaKey()) == 0 {
		_ = h.messages.MediaFailed(ctx, chatJID, id, true)
		return true
	}
	chat, err := types.ParseJID(chatJID)
	if err != nil {
		_ = h.messages.MediaFailed(ctx, chatJID, id, true)
		return true
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: c.FromMe, IsGroup: chat.Server == types.GroupServer},
		ID:            id,
	}
	if sender, err := types.ParseJID(c.SenderJID); err == nil {
		info.Sender = sender
	}
	if err := h.client.SendMediaRetryReceipt(ctx, info, media.GetMediaKey()); err != nil {
		_ = h.messages.MediaFailed(ctx, chatJID, id, true)
	}
	return true
}

// fetchOnView is the fetch_media command: Bartleby asks for the photos a chat shows without a
// file when the chat is opened. Photos with download details are queued now; for photos with
// none, the phone is asked once per chat per serve for that chat's history (a message to the
// person's own phone, never to anyone else), in the background so other commands aren't held.
func (h *Helper) fetchOnView(ctx context.Context, id, chat string, ids []string) map[string]any {
	queued, bare, err := h.messages.FetchOnView(ctx, chat, ids)
	if err != nil {
		return map[string]any{"event": "result", "id": id, "ok": false, "error": err.Error()}
	}
	if len(queued) > 0 {
		h.wakeMedia()
	}
	if len(bare) > 0 && h.claimHistoryRequest(chat) {
		go func() {
			newest, err := h.messages.NewestTimestamp(ctx, chat, bare)
			if err != nil || newest == 0 {
				return
			}
			if anchor, found, err := h.messages.MessageAfter(ctx, chat, newest); err == nil && found {
				h.requestHistory(ctx, anchor)
			}
		}()
	}
	return map[string]any{"event": "result", "id": id, "ok": true, "queued": len(queued), "asked": len(bare)}
}

// claimHistoryRequest reports whether this chat's history may be asked for now, and records it.
func (h *Helper) claimHistoryRequest(chat string) bool {
	h.historyAskedMu.Lock()
	defer h.historyAskedMu.Unlock()
	if h.historyAsked == nil {
		h.historyAsked = map[string]bool{}
	}
	if h.historyAsked[chat] {
		return false
	}
	h.historyAsked[chat] = true
	return true
}

// mediaRetried handles the answer to askReupload: a new path to download from, or a refusal.
func (h *Helper) mediaRetried(ctx context.Context, evt *events.MediaRetry) {
	chat := evt.ChatID.ToNonAD().String()
	raw, mime, err := h.messages.MediaProto(ctx, chat, evt.MessageID)
	if err != nil || len(raw) == 0 {
		return
	}
	media, err := mediaMessage(raw, mime)
	if err != nil {
		return
	}
	notif, err := whatsmeow.DecryptMediaRetryNotification(evt, media.GetMediaKey())
	if err != nil || notif.GetResult() != waMmsRetry.MediaRetryNotification_SUCCESS || notif.GetDirectPath() == "" {
		_ = h.messages.MediaFailed(ctx, chat, evt.MessageID, true)
		return
	}
	withDirectPath(media, notif.GetDirectPath())
	updated, err := proto.Marshal(media)
	if err != nil {
		return
	}
	if err := h.messages.Requeue(ctx, chat, evt.MessageID, updated); err == nil {
		h.wakeMedia()
	}
}

// Backfill. Photos stored before the helper kept download details have none, and nothing on
// this Mac can recover them. The phone can: an on-demand history request (a message to the
// person's own phone, never to anyone else) makes it send a chat's messages again, with each
// photo's details, and record stores them like any history sync.

const (
	backfillPage   = 50
	backfillRounds = 8
	backfillWait   = 45 * time.Second
)

// backfillPhotos runs once per serve, after the offline catch-up, and walks each chat with
// missing photos back from its newest one, a page at a time, until the window is covered or a
// page brings nothing new.
func (h *Helper) backfillPhotos(ctx context.Context) {
	// Wait for the offline catch-up, so the backfill doesn't compete with it. If WhatsApp never
	// says it caught up, start a minute after connecting anyway.
	select {
	case <-ctx.Done():
		return
	case <-h.ready:
	}
	select {
	case <-ctx.Done():
		return
	case <-h.caughtUp:
	case <-time.After(time.Minute):
	}
	since := time.Now().Add(-MediaQueueWindow).UnixMilli()
	missing, err := h.messages.MissingPhotos(ctx, since)
	if err != nil || len(missing) == 0 {
		return
	}
	chats := []string{}
	seen := map[string]bool{}
	for _, m := range missing {
		if !seen[m.ChatJID] {
			seen[m.ChatJID] = true
			chats = append(chats, m.ChatJID)
		}
	}
	h.out.Emit(map[string]any{"event": "photo_backfill", "chats": len(chats), "photos": len(missing)})
	for _, chat := range chats {
		before := -1
		for round := 0; round < backfillRounds && ctx.Err() == nil; round++ {
			left := missingIn(ctx, h.messages, chat, since)
			if len(left) == 0 || len(left) == before {
				break
			}
			before = len(left)
			anchor, found, err := h.messages.MessageAfter(ctx, chat, left[0].Timestamp)
			if err != nil || !found {
				// The newest missing photo is the chat's newest message: there is nothing after
				// it to ask from. It fills in once anything newer arrives.
				break
			}
			if !h.requestHistory(ctx, anchor) {
				break
			}
		}
	}
}

func missingIn(ctx context.Context, s *MessageStore, chat string, since int64) []MissingPhoto {
	all, _ := s.MissingPhotos(ctx, since)
	var out []MissingPhoto
	for _, m := range all {
		if m.ChatJID == chat {
			out = append(out, m)
		}
	}
	return out
}

// requestHistory asks the phone for the page before anchor and waits for its answer.
func (h *Helper) requestHistory(ctx context.Context, anchor Message) bool {
	chat, err := types.ParseJID(anchor.ChatJID)
	if err != nil {
		return false
	}
	info := &types.MessageInfo{
		MessageSource: types.MessageSource{Chat: chat, IsFromMe: anchor.FromMe},
		ID:            anchor.ID,
		Timestamp:     time.UnixMilli(anchor.Timestamp),
	}
	// Drain a stale answer before asking.
	select {
	case <-h.onDemand:
	default:
	}
	if _, err := h.client.SendPeerMessage(ctx, h.client.BuildHistorySyncRequest(info, backfillPage)); err != nil {
		h.out.Error("", fmt.Sprintf("history request for %s: %v", anchor.ChatJID, err))
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-h.onDemand:
		return true
	case <-time.After(backfillWait):
		return false
	}
}
