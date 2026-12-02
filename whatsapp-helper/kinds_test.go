package main

import (
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestNamedKinds(t *testing.T) {
	cases := []struct{ field, body, kind, text string }{
		{"templateMessage", `{"hydratedTemplate":{"hydratedContentText":"Your code is 123456","hydratedButtons":[{"quickReplyButton":{"displayText":"Copy code"}}]}}`, "text", "Your code is 123456\nCopy code"},
		{"templateMessage", `{"hydratedFourRowTemplate":{"hydratedContentText":"123456"}}`, "text", "123456"},
		{"templateMessage", `{"fourRowTemplate":{"content":{"params":["123456"]},"buttons":[{"quickReplyButton":{"displayText":{"params":["Copy"]}}}]}}`, "text", "123456\nCopy"},
		{"highlyStructuredMessage", `{"params":["123456"]}`, "text", "123456"},
		{"interactiveMessage", `{"body":{"text":"Code 123456"},"nativeFlowMessage":{"buttons":[{"buttonParamsJSON":"{\"display_text\":\"Copy\"}"}]}}`, "text", "Code 123456\nCopy"},
		{"buttonsMessage", `{"contentText":"123456","buttons":[{"buttonText":{"displayText":"Copy"}}]}`, "text", "123456\nCopy"},
		{"listMessage", `{"description":"Choose","sections":[{"rows":[{"title":"First"}]}]}`, "text", "Choose\nFirst"},
		{"interactiveResponseMessage", `{"body":{"text":"Yes"}}`, "text", "Yes"},
		{"buttonsResponseMessage", `{"selectedDisplayText":"Yes"}`, "text", "Yes"},
		{"listResponseMessage", `{"title":"Yes"}`, "text", "Yes"},
		{"templateButtonReplyMessage", `{"selectedDisplayText":"Yes"}`, "text", "Yes"},
		{"contactsArrayMessage", `{"contacts":[{},{}]}`, "contacts", "2 contacts"},
		{"liveLocationMessage", `{}`, "live_location", ""},
		{"ptvMessage", `{}`, "video_note", ""},
		{"stickerPackMessage", `{}`, "sticker_pack", ""},
		{"pinInChatMessage", `{}`, "pin", ""},
		{"keepInChatMessage", `{}`, "keep", ""},
		{"encEventResponseMessage", `{}`, "event_response", ""},
		{"secretEncryptedMessage", `{}`, "encrypted_update", ""},
		{"callLogMesssage", `{"isVideo":true,"callOutcome":"MISSED"}`, "call", "Missed video call"},
		{"call", `{}`, "call", "Call"},
		{"newsletterAdminInviteMessage", `{}`, "channel_invite", ""},
		{"orderMessage", `{"orderTitle":"Lunch"}`, "order", "Lunch"},
		{"productMessage", `{"product":{"title":"Coffee"}}`, "product", "Coffee"},
		{"paymentInviteMessage", `{}`, "payment_invite", ""},
		{"requestPaymentMessage", `{}`, "payment_request", ""},
		{"sendPaymentMessage", `{}`, "payment", ""},
		{"viewOnceMessage", `{"message":{"imageMessage":{"caption":"private"}}}`, "view_once", "photo"},
		{"viewOnceMessageV2", `{"message":{"videoMessage":{}}}`, "view_once", "video"},
		{"viewOnceMessageV2Extension", `{"message":{"audioMessage":{}}}`, "view_once", "voice message"},
		{"declinePaymentRequestMessage", `{}`, "payment_declined", ""},
		{"cancelPaymentRequestMessage", `{}`, "payment_cancelled", ""},
		{"invoiceMessage", `{}`, "invoice", ""},
		{"scheduledCallCreationMessage", `{}`, "scheduled_call", ""},
		{"scheduledCallEditMessage", `{}`, "scheduled_call", ""},
		{"requestPhoneNumberMessage", `{}`, "phone_request", ""},
		{"pollResultSnapshotMessage", `{}`, "poll_update", ""},
		{"pollResultSnapshotMessageV3", `{}`, "poll_update", ""},
		{"pollAddOptionMessage", `{}`, "poll_update", ""},
		{"eventInviteMessage", `{}`, "event", ""},
		{"questionMessage", `{}`, "question", ""},
		{"questionReplyMessage", `{}`, "answer", ""},
		{"questionResponseMessage", `{}`, "answer", ""},
		{"statusQuestionAnswerMessage", `{}`, "answer", ""},
		{"statusQuotedMessage", `{}`, "status", ""},
		{"statusStickerInteractionMessage", `{}`, "status", ""},
		{"statusNotificationMessage", `{}`, "status", ""},
		{"statusAddYours", `{}`, "status", ""},
		{"musicMessage", `{}`, "music", ""},
		{"requestLocationMessage", `{}`, "location_request", ""},
		{"requestLocationUpdateMessage", `{}`, "location_request", ""},
		{"conditionalRevealMessage", `{}`, "view_once", ""},
		{"instantImageMessage", `{}`, "view_once", ""},
		{"newsletterAdminProfileMessage", `{}`, "contact", ""},
		{"newsletterAdminProfileStatusMessage", `{}`, "status", ""},
		{"bcallMessage", `{}`, "call", "Call"},
		{"newsletterFollowerInviteMessageV2", `{}`, "channel_invite", ""},
		{"encCommentMessage", `{}`, "encrypted_update", ""},
		{"paymentReminderMessage", `{}`, "payment_request", ""},
		{"splitPaymentMessage", `{}`, "payment_request", ""},
		{"splitPaymentUpdateMessage", `{}`, "payment", ""},
		{"richResponseMessage", `{}`, "text", "Interactive message"},
		{"questionMessage", `{"message":{"conversation":"When?"}}`, "question", "When?"},
		{"pollCreationMessage", `{"name":"Dinner?"}`, "poll", "Dinner?"},
		{"pollCreationMessageV2", `{"name":"Dinner?"}`, "poll", "Dinner?"},
		{"pollCreationMessageV3", `{"name":"Dinner?"}`, "poll", "Dinner?"},
		{"pollCreationMessageV4", `{"message":{"pollCreationMessage":{"name":"Dinner?"}}}`, "poll", "Dinner?"},
		{"pollCreationMessageV5", `{"name":"Dinner?"}`, "poll", "Dinner?"},
		{"pollCreationMessageV6", `{"name":"Dinner?"}`, "poll", "Dinner?"},

		{"albumMessage", `{}`, "", ""},
		{"editedMessage", `{"message":{"conversation":"edit"}}`, "", ""},
	}
	for _, c := range cases {
		t.Run(c.field+"/"+c.body, func(t *testing.T) {
			var m waE2E.Message
			if err := protojson.Unmarshal([]byte(`{"`+c.field+`":`+c.body+`}`), &m); err != nil {
				t.Fatal(err)
			}
			kind, text, ok := Summarize(&m)
			if kind != c.kind || text != c.text || ok != (c.kind != "") {
				t.Errorf("got (%q, %q, %v), want (%q, %q, %v)", kind, text, ok, c.kind, c.text, c.kind != "")
			}
		})
	}
}

// Each field in the pinned schema must be explicitly classified, including bookkeeping.
func TestEveryProtoFieldClassified(t *testing.T) {
	var empty waE2E.Message
	m := empty.ProtoReflect()
	fields := m.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if f.Message() == nil || string(f.Name()) == "messageContextInfo" {
			continue
		}
		t.Run(string(f.Name()), func(t *testing.T) {
			row := m.New()
			row.Set(f, row.NewField(f))
			kind, _, _ := Summarize(row.Interface().(*waE2E.Message))
			if strings.HasPrefix(kind, "unsupported:") {
				t.Errorf("unclassified field: %s", f.Name())
			}
		})
	}
}

func TestViewOnceEventNeverKeepsMedia(t *testing.T) {
	h, s := testHelper(t)
	evt := liveEvent(dm, dm, "private", 1000, false, &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}})
	evt.IsViewOnce = true
	row, changed, _ := h.record(t.Context(), evt)
	if !changed || row.Kind != "view_once" || row.Text != "photo" {
		t.Fatalf("view-once row: %+v, changed=%v", row, changed)
	}
	var count int
	if err := s.db.QueryRow(`SELECT count(*) FROM message WHERE id='private' AND (media_proto IS NOT NULL OR media_state!='')`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatal("view-once media was retained")
	}
}

func TestUnwrappedEditUpdatesOriginal(t *testing.T) {
	h, s := testHelper(t)
	ctx := t.Context()
	h.record(ctx, liveEvent(dm, dm, "original", 1000, false, &waE2E.Message{Conversation: proto.String("old")}))
	evt := liveEvent(dm, dm, "original", 2000, false, &waE2E.Message{Conversation: proto.String("new")})
	evt.IsEdit = true
	row, changed, isNew := h.record(ctx, evt)
	if !changed || isNew || row.Text != "new" || row.EditedAt != 2000 || row.Timestamp != 1000 {
		t.Fatalf("edit: %+v changed=%v new=%v", row, changed, isNew)
	}
	rows, err := s.Messages(ctx, dm, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows: %+v err=%v", rows, err)
	}
}
