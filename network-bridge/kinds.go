package main

import (
	"encoding/json"
	"strings"

	"maunium.net/go/mautrix/event"
)

// Matrix signalling and Beeper bookkeeping aren't messages. Keep the old bare unsupported
// sentinel hidden in both readers; don't manufacture a visible bubble for every ICE candidate.
func hiddenMatrixEvent(typ string) bool {
	switch typ {
	case "m.call.candidates", "m.call.select_answer", "m.call.negotiate",
		"m.poll.response", "org.matrix.msc3381.poll.response",
		"com.beeper.message_send_status", "com.beeper.send_state", "com.beeper.delete_chat",
		"com.beeper.accept_message_request", "com.beeper.block_user":
		return true
	}
	return false
}

func summarizeMatrixEvent(m *Message, typ string, content *event.Content) bool {
	if hiddenMatrixEvent(typ) {
		m.Kind = "unsupported"
		return true
	}
	switch typ {
	case "m.call.invite":
		m.Kind, m.Text = "call", "Incoming call"
	case "m.call.answer":
		m.Kind, m.Text = "call", "Answered call"
	case "m.call.hangup":
		m.Kind, m.Text = "call", "Call ended"
	case "m.call.reject":
		m.Kind, m.Text = "call", "Declined call"
	case "m.poll", "m.poll.start", "org.matrix.msc3381.poll.start":
		m.Kind = "poll"
	case "m.poll.end", "org.matrix.msc3381.poll.end":
		m.Kind = "poll_update"
	case "m.location":
		m.Kind = "location"
	case "m.server_notice":
		m.Kind = "notice"
	case "com.beeper.transcription":
		m.Kind = "transcription"
	case "com.beeper.view_limited":
		m.Kind = "view_once"
	default:
		return false
	}
	if content == nil {
		return true
	}
	raw, _ := json.Marshal(content)
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	if m.Text == "" {
		if c, ok := content.Parsed.(*event.MessageEventContent); ok {
			m.Text = c.Body
		}
		if m.Text == "" {
			m.Text = matrixDisplayText(obj)
		}
	}
	if m.Kind == "call" && typ == "m.call.hangup" && obj["reason"] == "invite_timeout" {
		m.Text = "Missed call"
	}
	return true
}

// Read only display text, never SDP, ICE credentials, IDs or transcription metadata.
func matrixDisplayText(obj map[string]any) string {
	for _, key := range []string{"org.matrix.msc3381.poll.start", "m.poll.start", "m.poll", "question"} {
		if child, ok := obj[key].(map[string]any); ok {
			if text := matrixDisplayText(child); text != "" {
				return text
			}
		}
	}
	for _, key := range []string{"org.matrix.msc1767.text", "m.text", "body", "text", "transcription"} {
		if text, ok := obj[key].(string); ok && strings.TrimSpace(text) != "" {
			return text
		}
	}
	for _, key := range []string{"org.matrix.msc1767.message", "m.text"} {
		if items, ok := obj[key].([]any); ok {
			for _, item := range items {
				if child, ok := item.(map[string]any); ok {
					if text := matrixDisplayText(child); text != "" {
						return text
					}
				}
			}
		}
	}
	return ""
}
