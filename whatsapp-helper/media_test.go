package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/proto"
)

func putPhoto(t *testing.T, s *MessageStore, id string, ts int64) Message {
	t.Helper()
	m := Message{ChatJID: "15125550100@s.whatsapp.net", ID: id, Timestamp: ts, Kind: "image"}
	if _, err := s.Put(context.Background(), m, false); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAQueuedPhotoIsPendingNewestFirst(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	old := putPhoto(t, s, "OLD", 1000)
	recent := putPhoto(t, s, "NEW", 2000)
	for _, m := range []Message{old, recent} {
		if err := s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", true); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := s.PendingMedia(ctx, 10)
	if err != nil || len(pending) != 2 || pending[0].ID != "NEW" {
		t.Fatalf("pending = %+v, err = %v", pending, err)
	}
}

func TestAnOldPhotoIsKeptButNotQueued(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := putPhoto(t, s, "P", 1000)
	if err := s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", false); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingMedia(ctx, 10); len(pending) != 0 {
		t.Fatalf("pending = %+v", pending)
	}
	if state, _, _ := s.MediaState(ctx, m.ChatJID, m.ID); state != "stored" {
		t.Fatalf("state = %q", state)
	}
}

func TestADownloadedPhotoIsNotQueuedAgainByAReplay(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := putPhoto(t, s, "P", 1000)
	_ = s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", true)
	if err := s.MediaDone(ctx, m.ChatJID, m.ID, "/tmp/x.jpg"); err != nil {
		t.Fatal(err)
	}
	// A history sync replays the message: the row and its details come again.
	putPhoto(t, s, "P", 1000)
	_ = s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", true)
	state, path, _ := s.MediaState(ctx, m.ChatJID, m.ID)
	if state != "done" || path != "/tmp/x.jpg" {
		t.Fatalf("state = %q path = %q", state, path)
	}
}

func TestFailuresStopAfterThreeOrAtOnceWhenPermanent(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	flaky := putPhoto(t, s, "FLAKY", 1000)
	gone := putPhoto(t, s, "GONE", 2000)
	_ = s.PutMedia(ctx, flaky.ChatJID, flaky.ID, []byte{1}, "image/jpeg", true)
	_ = s.PutMedia(ctx, gone.ChatJID, gone.ID, []byte{1}, "image/jpeg", true)

	_ = s.MediaFailed(ctx, gone.ChatJID, gone.ID, permanentMediaError(whatsmeow.ErrMediaDownloadFailedWith410))
	if state, _, _ := s.MediaState(ctx, gone.ChatJID, gone.ID); state != "failed" {
		t.Fatalf("410 state = %q", state)
	}
	for i := 0; i < 2; i++ {
		_ = s.MediaFailed(ctx, flaky.ChatJID, flaky.ID, permanentMediaError(errors.New("timeout")))
	}
	if state, _, _ := s.MediaState(ctx, flaky.ChatJID, flaky.ID); state != "pending" {
		t.Fatalf("after two tries state = %q", state)
	}
	_ = s.MediaFailed(ctx, flaky.ChatJID, flaky.ID, false)
	if state, _, _ := s.MediaState(ctx, flaky.ChatJID, flaky.ID); state != "failed" {
		t.Fatalf("after three tries state = %q", state)
	}
}

func TestMediaIsNamedByChatAndIDNeverBySender(t *testing.T) {
	dir := t.TempDir()
	path, err := writeMedia(dir, "15125550100@s.whatsapp.net", "../../evil", "image/png", []byte("png"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != dir || !strings.HasSuffix(path, ".png") {
		t.Fatalf("path = %q", path)
	}
	if data, _ := os.ReadFile(path); string(data) != "png" {
		t.Fatalf("data = %q", data)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left a partial file: %v", entries)
	}
}

func TestMediaMigratesASchemaThreeStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "messages.sqlite")
	s, err := OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	putPhoto(t, s, "P", 1000)
	if _, err := s.db.Exec(`DROP INDEX message_media_state`); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"media_proto", "media_mime", "media_path", "media_state", "media_attempts"} {
		if _, err := s.db.Exec(`ALTER TABLE message DROP COLUMN ` + col); err != nil {
			t.Fatal(err)
		}
	}
	_ = s.Close()
	s, err = OpenMessageStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	state, _, err := s.MediaState(context.Background(), "15125550100@s.whatsapp.net", "P")
	if err != nil || state != "" {
		t.Fatalf("state = %q err = %v", state, err)
	}
}

func TestMissingPhotosAreThoseWithNoDetailsInTheWindow(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	putPhoto(t, s, "OLD", 1000)
	putPhoto(t, s, "BARE", 5000)
	kept := putPhoto(t, s, "KEPT", 6000)
	_ = s.PutMedia(ctx, kept.ChatJID, kept.ID, []byte{1}, "image/jpeg", true)
	missing, err := s.MissingPhotos(ctx, 2000)
	if err != nil || len(missing) != 1 || missing[0].ID != "BARE" {
		t.Fatalf("missing = %+v err = %v", missing, err)
	}
}

func TestTheHistoryAnchorIsTheFirstMessageAfterThePhoto(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	putPhoto(t, s, "P", 1000)
	for _, m := range []Message{{ID: "LATER", Timestamp: 3000}, {ID: "NEXT", Timestamp: 2000}} {
		m.ChatJID, m.Kind = "15125550100@s.whatsapp.net", "text"
		_, _ = s.Put(ctx, m, false)
	}
	anchor, found, err := s.MessageAfter(ctx, "15125550100@s.whatsapp.net", 1000)
	if err != nil || !found || anchor.ID != "NEXT" {
		t.Fatalf("anchor = %+v found = %v err = %v", anchor, found, err)
	}
	if _, found, _ := s.MessageAfter(ctx, "15125550100@s.whatsapp.net", 3000); found {
		t.Fatal("nothing comes after the newest message")
	}
}

func TestAReuploadIsAskedOnceAndItsAnswerRequeues(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := putPhoto(t, s, "P", 1000)
	_ = s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", true)
	if _, ok, err := s.MarkMediaRetrying(ctx, m.ChatJID, m.ID); err != nil || !ok {
		t.Fatalf("first ask ok=%v err=%v", ok, err)
	}
	if pending, _ := s.PendingMedia(ctx, 10); len(pending) != 0 {
		t.Fatal("a photo waiting on a re-upload is not downloaded meanwhile")
	}
	// A replay of the message must not knock it out of waiting.
	_ = s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "image/jpeg", true)
	if state, _, _ := s.MediaState(ctx, m.ChatJID, m.ID); state != "retrying" {
		t.Fatalf("state = %q", state)
	}
	if err := s.Requeue(ctx, m.ChatJID, m.ID, []byte{2}); err != nil {
		t.Fatal(err)
	}
	if pending, _ := s.PendingMedia(ctx, 10); len(pending) != 1 || pending[0].Proto[0] != 2 {
		t.Fatalf("pending = %+v", pending)
	}
	if _, ok, _ := s.MarkMediaRetrying(ctx, m.ChatJID, m.ID); ok {
		t.Fatal("a second re-upload is never asked")
	}
}

func TestAVideoReadsBackAsAVideoAndAPhotoAsAPhoto(t *testing.T) {
	video, err := proto.Marshal(&waE2E.VideoMessage{MediaKey: []byte("vk"), DirectPath: proto.String("/v")})
	if err != nil {
		t.Fatal(err)
	}
	m, err := mediaMessage(video, "video/mp4")
	if err != nil {
		t.Fatal(err)
	}
	v, ok := m.(*waE2E.VideoMessage)
	if !ok || string(v.GetMediaKey()) != "vk" || v.GetDirectPath() != "/v" {
		t.Fatalf("video read back as %T %+v", m, m)
	}
	withDirectPath(m, "/new")
	if v.GetDirectPath() != "/new" {
		t.Fatalf("direct path = %q", v.GetDirectPath())
	}

	photo, _ := proto.Marshal(&waE2E.ImageMessage{MediaKey: []byte("ik")})
	// A row stored before videos were kept has an image MIME type, or none at all.
	for _, mime := range []string{"image/jpeg", ""} {
		m, err := mediaMessage(photo, mime)
		if _, ok := m.(*waE2E.ImageMessage); !ok || err != nil || string(m.GetMediaKey()) != "ik" {
			t.Fatalf("%q read back as %T err = %v", mime, m, err)
		}
	}
}

func TestAVideoIsSavedWithAVideoExtension(t *testing.T) {
	for mime, ext := range map[string]string{
		"video/mp4": ".mp4", "video/mp4; codecs=avc1": ".mp4", "video/quicktime": ".mov",
		"video/x-unknown": ".mp4", "image/jpeg": ".jpg",
	} {
		if got := mediaExtension(mime); got != ext {
			t.Fatalf("%q -> %q, want %q", mime, got, ext)
		}
	}
	if videoMime("") != "video/mp4" || videoMime("video/quicktime") != "video/quicktime" {
		t.Fatal("a video's MIME type must stay a video one")
	}
}

func TestAVideosDetailsAndTypeComeBackForARetry(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	m := Message{ChatJID: "15125550100@s.whatsapp.net", ID: "V", Timestamp: 1000, Kind: "video"}
	if _, err := s.Put(ctx, m, false); err != nil {
		t.Fatal(err)
	}
	if err := s.PutMedia(ctx, m.ChatJID, m.ID, []byte{1}, "video/mp4", true); err != nil {
		t.Fatal(err)
	}
	raw, mime, err := s.MediaProto(ctx, m.ChatJID, m.ID)
	if err != nil || len(raw) != 1 || mime != "video/mp4" {
		t.Fatalf("raw = %v mime = %q err = %v", raw, mime, err)
	}
	c, ok, err := s.MarkMediaRetrying(ctx, m.ChatJID, m.ID)
	if err != nil || !ok || c.Mime != "video/mp4" {
		t.Fatalf("candidate = %+v ok = %v err = %v", c, ok, err)
	}
}

// A voice note is kept and downloaded like a photo: without this it stays the label "Voice
// message", can't play and can't be transcribed (ANT-1188).
func TestAVoiceNoteIsQueuedForDownloadAsAudio(t *testing.T) {
	h, s := testHelper(t)
	h.mediaWake = make(chan struct{}, 1)
	ctx := context.Background()
	m := Message{ChatJID: "15125550100@s.whatsapp.net", ID: "PTT", Timestamp: millisNow(), Kind: "audio"}
	if _, err := s.Put(ctx, m, false); err != nil {
		t.Fatal(err)
	}
	h.keepMedia(ctx, m, &waE2E.Message{AudioMessage: &waE2E.AudioMessage{
		Mimetype: proto.String("audio/ogg; codecs=opus"), PTT: proto.Bool(true), MediaKey: []byte("ak"),
	}})
	pending, err := s.PendingMedia(ctx, 10)
	if err != nil || len(pending) != 1 || pending[0].ID != "PTT" {
		t.Fatalf("pending = %+v, err = %v", pending, err)
	}
	if !strings.HasPrefix(pending[0].Mime, "audio/") {
		t.Fatalf("mime = %q, want an audio type so it reads back as audio", pending[0].Mime)
	}
	got, err := mediaMessage(pending[0].Proto, pending[0].Mime)
	if a, ok := got.(*waE2E.AudioMessage); err != nil || !ok || string(a.GetMediaKey()) != "ak" {
		t.Fatalf("voice note read back as %T err = %v", got, err)
	}
	withDirectPath(got, "/new")
	if got.(*waE2E.AudioMessage).GetDirectPath() != "/new" {
		t.Fatal("a re-uploaded voice note must take its new path")
	}
}

func TestAVoiceNoteWithNoTypeIsStillAudio(t *testing.T) {
	if audioMime("") != "audio/ogg; codecs=opus" || audioMime("audio/mp4") != "audio/mp4" {
		t.Fatal("a voice note's MIME type must stay an audio one")
	}
	for mime, ext := range map[string]string{
		"audio/ogg; codecs=opus": ".ogg", "audio/ogg": ".ogg", "audio/mp4": ".m4a",
		"audio/mpeg": ".mp3", "audio/aac": ".aac", "audio/x-unknown": ".ogg",
	} {
		if got := mediaExtension(mime); got != ext {
			t.Fatalf("%q -> %q, want %q", mime, got, ext)
		}
	}
}

func millisNow() int64 { return time.Now().UnixMilli() }

// Build 137 (Alex, 2026-11-30, "bunch of whatsapp photos not coming through"): WhatsApp answers an
// expired download address with 403, and whatsmeow stops on it like 404 and 410. The helper
// counted 403 as a passing failure, tried it three times, marked it failed and never asked the
// sender's phone to upload it again (50 rows on Alex's Mac: media_attempts 3, media_retried 0).
// Red check: drop 403 from expiredMediaError.
func TestA403IsAnExpiredPhotoThatAsksForAReupload(t *testing.T) {
	if !expiredMediaError(whatsmeow.ErrMediaDownloadFailedWith403) {
		t.Fatal("403 is not treated as expired, so no re-upload is asked for")
	}
	if !permanentMediaError(whatsmeow.ErrMediaDownloadFailedWith403) {
		t.Fatal("403 is retried as a passing failure")
	}
}

// Opening a chat asks for its photos that have no file: a photo kept but never queued (older than
// the queue window), and one that failed without ever asking for a re-upload, go back in the
// queue with a fresh count. One already re-uploaded and refused stays failed. One with no download
// details asks the phone for that chat's history. Red check: make FetchOnView a no-op.
func TestOpeningAChatQueuesItsMissingPhotos(t *testing.T) {
	s, ctx := openTestStore(t), context.Background()
	chat := "15125550100@s.whatsapp.net"
	stored := putPhoto(t, s, "STORED", 1000)
	_ = s.PutMedia(ctx, chat, stored.ID, []byte{1}, "image/jpeg", false)
	failed := putPhoto(t, s, "FAILED", 2000)
	_ = s.PutMedia(ctx, chat, failed.ID, []byte{1}, "image/jpeg", true)
	for i := 0; i < 3; i++ {
		_ = s.MediaFailed(ctx, chat, failed.ID, false)
	}
	refused := putPhoto(t, s, "REFUSED", 3000)
	_ = s.PutMedia(ctx, chat, refused.ID, []byte{1}, "image/jpeg", true)
	if _, ok, _ := s.MarkMediaRetrying(ctx, chat, refused.ID); !ok {
		t.Fatal("setup: could not mark the retry")
	}
	_ = s.MediaFailed(ctx, chat, refused.ID, true)
	bare := putPhoto(t, s, "BARE", 4000)
	done := putPhoto(t, s, "DONE", 5000)
	_ = s.PutMedia(ctx, chat, done.ID, []byte{1}, "image/jpeg", true)
	_ = s.MediaDone(ctx, chat, done.ID, "/tmp/d.jpg")

	queued, bareIDs, err := s.FetchOnView(ctx, chat, []string{"STORED", "FAILED", "REFUSED", "BARE", "DONE", "UNKNOWN"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(queued, ",") != "STORED,FAILED" && strings.Join(queued, ",") != "FAILED,STORED" {
		t.Fatalf("queued = %v, want STORED and FAILED", queued)
	}
	if len(bareIDs) != 1 || bareIDs[0] != bare.ID {
		t.Fatalf("bare = %v, want [BARE]", bareIDs)
	}
	pending, _ := s.PendingMedia(ctx, 10)
	if len(pending) != 2 {
		t.Fatalf("pending = %+v", pending)
	}
	for _, p := range pending {
		if p.Attempts != 0 {
			t.Fatalf("%s kept %d attempts", p.ID, p.Attempts)
		}
	}
	if state, _, _ := s.MediaState(ctx, chat, refused.ID); state != "failed" {
		t.Fatalf("a refused re-upload was queued again: %q", state)
	}
	if state, _, _ := s.MediaState(ctx, chat, done.ID); state != "done" {
		t.Fatalf("a downloaded photo changed: %q", state)
	}
}
