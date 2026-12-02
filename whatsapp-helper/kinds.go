package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Explicit classifications for the pinned WhatsApp schema. Unknown future fields retain
// unsupported:<field>; encrypted updates never pretend their ciphertext is readable text.
var summaryKinds = map[string]string{
	"templateMessage": "text", "highlyStructuredMessage": "text",
	"interactiveMessage": "text", "buttonsMessage": "text", "listMessage": "text",
	"interactiveResponseMessage": "text", "buttonsResponseMessage": "text",
	"listResponseMessage": "text", "templateButtonReplyMessage": "text",
	"pinInChatMessage": "pin", "keepInChatMessage": "keep",
	"encEventResponseMessage": "event_response",
	"secretEncryptedMessage":  "encrypted_update", "encCommentMessage": "encrypted_update",
	"call": "call", "bcallMessage": "call", "callLogMesssage": "call",
	"scheduledCallCreationMessage": "scheduled_call", "scheduledCallEditMessage": "scheduled_call",
	"newsletterAdminInviteMessage": "channel_invite", "newsletterFollowerInviteMessageV2": "channel_invite",
	"orderMessage": "order", "productMessage": "product", "invoiceMessage": "invoice",
	"paymentInviteMessage": "payment_invite", "requestPaymentMessage": "payment_request",
	"sendPaymentMessage": "payment", "declinePaymentRequestMessage": "payment_declined",
	"cancelPaymentRequestMessage": "payment_cancelled", "paymentReminderMessage": "payment_request",
	"splitPaymentMessage": "payment_request", "splitPaymentUpdateMessage": "payment",
	"stickerPackMessage": "sticker_pack", "requestPhoneNumberMessage": "phone_request",
	"pollResultSnapshotMessage": "poll_update", "pollResultSnapshotMessageV3": "poll_update",
	"pollAddOptionMessage": "poll_update", "eventInviteMessage": "event",
	"richResponseMessage": "text", "questionMessage": "question", "questionReplyMessage": "answer",
	"questionResponseMessage": "answer", "statusQuestionAnswerMessage": "answer",
	"statusQuotedMessage": "status", "statusStickerInteractionMessage": "status",
	"statusNotificationMessage": "status", "statusAddYours": "status", "musicMessage": "music",
	"requestLocationMessage": "location_request", "requestLocationUpdateMessage": "location_request",
	"conditionalRevealMessage": "view_once", "instantImageMessage": "view_once",
	"newsletterAdminProfileMessage": "contact", "newsletterAdminProfileStatusMessage": "status",
}

func viewOnceSummary(msg *waE2E.Message) string {
	switch {
	case msg.GetImageMessage() != nil:
		return "photo"
	case msg.GetVideoMessage() != nil || msg.GetPtvMessage() != nil:
		return "video"
	case msg.GetAudioMessage() != nil:
		return "voice message"
	default:
		return "message"
	}
}

func specialSummary(msg *waE2E.Message) (string, string, bool) {
	for _, wrapper := range []*waE2E.FutureProofMessage{msg.GetViewOnceMessage(), msg.GetViewOnceMessageV2(), msg.GetViewOnceMessageV2Extension()} {
		if wrapper != nil {
			return "view_once", viewOnceSummary(wrapper.GetMessage()), true
		}
	}
	if c := msg.GetContactsArrayMessage(); c != nil {
		return "contacts", fmt.Sprintf("%d contacts", len(c.GetContacts())), true
	}
	if msg.GetLiveLocationMessage() != nil {
		return "live_location", recoverText(msg.GetLiveLocationMessage().ProtoReflect()), true
	}
	if msg.GetPtvMessage() != nil {
		return "video_note", "", true
	}
	name, found := firstContentField(msg)
	if !found {
		return "", "", false
	}
	kind, known := summaryKinds[name]
	if !known {
		return "", "", false
	}
	field := msg.ProtoReflect().Descriptor().Fields().ByName(protoreflect.Name(name))
	text := recoverText(msg.ProtoReflect().Get(field).Message())
	if template := msg.GetTemplateMessage(); template != nil {
		switch {
		case template.GetHydratedTemplate() != nil:
			text = recoverText(template.GetHydratedTemplate().ProtoReflect())
		case template.GetHydratedFourRowTemplate() != nil:
			text = recoverText(template.GetHydratedFourRowTemplate().ProtoReflect())
		}
	}
	if kind == "view_once" {
		text = ""
	}
	if kind == "call" {
		text = "Call"
		if bcall := msg.GetBcallMessage(); bcall != nil {
			switch bcall.GetMediaType() {
			case waE2E.BCallMessage_AUDIO:
				text = "Voice call"
			case waE2E.BCallMessage_VIDEO:
				text = "Video call"
			}
		}
		if log := msg.GetCallLogMesssage(); log != nil {
			medium := "voice"
			if log.GetIsVideo() {
				medium = "video"
			}
			prefix := ""
			switch log.GetCallOutcome() {
			case waE2E.CallLogMessage_MISSED:
				prefix = "Missed "
			case waE2E.CallLogMessage_FAILED:
				prefix = "Failed "
			case waE2E.CallLogMessage_REJECTED:
				prefix = "Declined "
			}
			text = prefix + medium + " call"
			text = strings.ToUpper(text[:1]) + text[1:]
		}
	}
	// A known interactive envelope with no recoverable body still has a readable summary.
	if kind == "text" && strings.TrimSpace(text) == "" {
		text = "Interactive message"
	}
	return kind, text, true
}

// Only display-bearing fields are read. Never include IDs, URLs, tokens, encrypted payloads,
// quoted messages or context metadata. Descriptor order preserves body/button ordering.
func recoverText(m protoreflect.Message) string {
	return recoverTextAt(m, 0)
}

func recoverTextAt(m protoreflect.Message, depth int) string {
	if !m.IsValid() || depth > 16 {
		return ""
	}
	var lines []string
	fields := m.Descriptor().Fields()
	ordered := make([]protoreflect.FieldDescriptor, fields.Len())
	for i := range ordered {
		ordered[i] = fields.Get(i)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Number() < ordered[j].Number() })
	for _, f := range ordered {
		if !m.Has(f) {
			continue
		}
		name := string(f.Name())
		if name == "contextInfo" || name == "messageContextInfo" || name == "quotedMessage" ||
			name == "productImage" || name == "catalogImage" || strings.HasSuffix(name, "MessageKey") {
			continue
		}
		add := func(v protoreflect.Value) {
			if f.Kind() == protoreflect.MessageKind {
				value := recoverTextAt(v.Message(), depth+1)
				if value != "" {
					lines = append(lines, value)
				}
			} else if f.Kind() == protoreflect.StringKind {
				switch name {
				case "conversation", "text", "body", "contentText", "footerText", "hydratedTitleText", "hydratedContentText", "hydratedFooterText",
					"displayText", "selectedDisplayText", "title", "subtitle", "description", "name", "caption", "orderTitle", "message",
					"params", "default", "displayName":
					// Native-flow 'name' is an internal verb, not a label.
					if name == "name" && strings.Contains(string(m.Descriptor().Name()), "NativeFlow") {
						return
					}
					if value := strings.TrimSpace(v.String()); value != "" {
						lines = append(lines, value)
					}
				case "buttonParamsJSON", "paramsJSON":
					var obj map[string]any
					if json.Unmarshal([]byte(v.String()), &obj) == nil {
						for _, key := range []string{"display_text", "title", "text", "code", "copy_code"} {
							if value, ok := obj[key].(string); ok && strings.TrimSpace(value) != "" {
								lines = append(lines, value)
							}
						}
					}
				}
			}
		}
		if f.IsList() {
			list := m.Get(f).List()
			for j := 0; j < list.Len(); j++ {
				add(list.Get(j))
			}
		} else if !f.IsMap() {
			add(m.Get(f))
		}
	}
	return strings.Join(lines, "\n")
}
