package main

import (
	"fmt"
	"mime"
	"path/filepath"
	"strings"

	"github.com/bwmarrin/discordgo"
)

// messageFlagVoice is Discord's IS_VOICE_MESSAGE flag (1 << 13), which discordgo does not name.
const messageFlagVoice discordgo.MessageFlags = 1 << 13

// IsPrivate reports whether a channel is in scope: a DM or a group DM. Guild channels are out of
// scope for this first cut and never stored.
func IsPrivate(t discordgo.ChannelType) bool {
	return t == discordgo.ChannelTypeDM || t == discordgo.ChannelTypeGroupDM
}

// DisplayName is the name Discord's own clients show for a user: the global display name when
// they set one, else the username.
func DisplayName(u *discordgo.User) string {
	if u == nil {
		return ""
	}
	if strings.TrimSpace(u.GlobalName) != "" {
		return u.GlobalName
	}
	return u.Username
}

// ChatFromChannel is a private channel's chat row. A DM is named for the other person; an
// unnamed group DM for its members, the way Discord lists it.
func ChatFromChannel(ch *discordgo.Channel, selfID string) Chat {
	c := Chat{JID: ch.ID, IsGroup: ch.Type == discordgo.ChannelTypeGroupDM}
	if !IsPrivate(ch.Type) {
		return c
	}
	if ts, err := discordgo.SnowflakeTimestamp(ch.LastMessageID); err == nil && ch.LastMessageID != "" {
		c.LastMessageAt = ts.UnixMilli()
	}
	var others []*discordgo.User
	for _, u := range ch.Recipients {
		if u != nil && u.ID != selfID {
			others = append(others, u)
		}
	}
	if !c.IsGroup {
		if len(others) > 0 {
			c.OtherUser = others[0].ID
			c.Name = DisplayName(others[0])
		}
		return c
	}
	c.Name = strings.TrimSpace(ch.Name)
	if c.Name == "" {
		names := make([]string, 0, len(others))
		for _, u := range others {
			names = append(names, DisplayName(u))
		}
		c.Name = strings.Join(names, ", ")
	}
	return c
}

// MessageRows maps one Discord message to the rows it stores, first row first.
//
// A message's first row has the message's own ID. Text with no attachment is one text row. Each
// attachment is a row of its own; the first carries the text as its caption, and the rest take
// IDs "<id>.1", "<id>.2", … (the contract's ".<part>"). Discord's system messages (a call, a
// member added, a rename) keep a row as kind "unsupported:<what>", so nothing a chat shows is
// silently dropped. It returns nil for a message with nothing a person reads.
func MessageRows(m *discordgo.Message, selfID string) []Message {
	if m == nil || m.ID == "" || m.ChannelID == "" {
		return nil
	}
	base := Message{
		ChatJID: m.ChannelID, ID: m.ID, Timestamp: millis(m.Timestamp),
	}
	if base.Timestamp == 0 {
		if ts, err := discordgo.SnowflakeTimestamp(m.ID); err == nil {
			base.Timestamp = ts.UnixMilli()
		}
	}
	if m.Author != nil {
		base.SenderJID = m.Author.ID
		base.FromMe = m.Author.ID == selfID && selfID != ""
		base.PushName = DisplayName(m.Author)
	}
	if m.EditedTimestamp != nil {
		base.EditedAt = millis(*m.EditedTimestamp)
	}
	if ref := m.MessageReference; ref != nil && ref.MessageID != "" && m.Type == discordgo.MessageTypeReply {
		base.ReplyTo = ref.MessageID
		base.TargetID = ref.MessageID
	}

	switch m.Type {
	case discordgo.MessageTypeDefault, discordgo.MessageTypeReply,
		discordgo.MessageTypeChatInputCommand, discordgo.MessageTypeContextMenuCommand:
	default:
		base.Kind = "unsupported:" + systemKind(m.Type)
		base.Text = m.Content
		return []Message{base}
	}

	content, attachments, stickers := m.Content, m.Attachments, m.StickerItems
	// A forward carries what it forwards in a snapshot and nothing of its own.
	if content == "" && len(attachments) == 0 && len(m.MessageSnapshots) > 0 && m.MessageSnapshots[0].Message != nil {
		snap := m.MessageSnapshots[0].Message
		content, attachments, stickers = snap.Content, snap.Attachments, snap.StickerItems
	}

	var rows []Message
	for i, a := range attachments {
		if a == nil {
			continue
		}
		row := base
		if i > 0 {
			row.ID = fmt.Sprintf("%s.%d", m.ID, i)
			row.ReplyTo, row.TargetID = "", ""
		}
		row.Kind = AttachmentKind(a, m.Flags)
		row.MediaMime = attachmentMime(a)
		row.MediaURL = a.URL
		row.MediaSize = int64(a.Size)
		if len(rows) == 0 && content != "" {
			row.Text = content
		} else if row.Kind == "document" {
			row.Text = a.Filename
		}
		rows = append(rows, row)
	}
	if len(rows) > 0 {
		return rows
	}
	switch {
	case content != "":
		base.Kind, base.Text = "text", content
	case len(stickers) > 0 && stickers[0] != nil:
		base.Kind, base.Text = "sticker", stickers[0].Name
	case m.Poll != nil:
		base.Kind, base.Text = "unsupported:poll", m.Poll.Question.Text
	case len(m.Embeds) > 0 && m.Embeds[0] != nil:
		e := m.Embeds[0]
		base.Kind, base.Text = "unsupported:embed", firstNonEmpty(e.Title, e.URL, e.Description)
	default:
		return nil
	}
	return []Message{base}
}

// AttachmentKind is the contract's kind for an attachment.
func AttachmentKind(a *discordgo.MessageAttachment, flags discordgo.MessageFlags) string {
	if flags&messageFlagVoice != 0 {
		return "audio"
	}
	switch mt := attachmentMime(a); {
	case strings.HasPrefix(mt, "image/"):
		return "image"
	case strings.HasPrefix(mt, "video/"):
		return "video"
	case strings.HasPrefix(mt, "audio/"):
		return "audio"
	}
	return "document"
}

func attachmentMime(a *discordgo.MessageAttachment) string {
	if a.ContentType != "" {
		mt, _, err := mime.ParseMediaType(a.ContentType)
		if err == nil {
			return mt
		}
		return a.ContentType
	}
	return mimeForName(a.Filename)
}

// mediaTypes covers the attachment types Discord most often sends without a content type, so the
// answer does not depend on which mime.types file the Mac happens to have.
var mediaTypes = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif",
	".webp": "image/webp", ".heic": "image/heic", ".avif": "image/avif",
	".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm", ".m4v": "video/x-m4v",
	".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".wav": "audio/wav", ".flac": "audio/flac",
	".pdf": "application/pdf", ".txt": "text/plain", ".zip": "application/zip",
}

func mimeForName(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	if mt, ok := mediaTypes[ext]; ok {
		return mt
	}
	if t := mime.TypeByExtension(ext); t != "" {
		mt, _, _ := mime.ParseMediaType(t)
		return mt
	}
	return ""
}

func systemKind(t discordgo.MessageType) string {
	switch t {
	case discordgo.MessageTypeRecipientAdd:
		return "recipient_add"
	case discordgo.MessageTypeRecipientRemove:
		return "recipient_remove"
	case discordgo.MessageTypeCall:
		return "call"
	case discordgo.MessageTypeChannelNameChange:
		return "channel_name_change"
	case discordgo.MessageTypeChannelIconChange:
		return "channel_icon_change"
	case discordgo.MessageTypeChannelPinnedMessage:
		return "pinned_message"
	}
	return fmt.Sprintf("type_%d", int(t))
}

// EmojiText is how a reaction's emoji is stored: the character itself for a standard emoji, and
// Discord's own markup for a custom one, which has no character: "<:name:id>", or "<a:name:id>"
// when it is animated. The markup is what a reader needs to fetch its image, and what a later
// removal needs to name it to Discord.
func EmojiText(e discordgo.Emoji) string {
	if e.ID != "" {
		prefix := "<:"
		if e.Animated {
			prefix = "<a:"
		}
		return prefix + e.Name + ":" + e.ID + ">"
	}
	return e.Name
}

// EmojiAPIName is how the REST API names a stored emoji: the character, or "name:id".
func EmojiAPIName(text string) string {
	if strings.HasPrefix(text, "<") && strings.HasSuffix(text, ">") {
		inner := strings.TrimSuffix(text[1:], ">")
		inner = strings.TrimPrefix(inner, "a")
		inner = strings.TrimPrefix(inner, ":")
		if name, id, ok := strings.Cut(inner, ":"); ok && name != "" && id != "" {
			return name + ":" + id
		}
	}
	return text
}

// ReactionRow is the row for one person's reaction.
func ReactionRow(chat, target, sender, selfID, emoji string, at int64) Message {
	return Message{
		ChatJID: chat, ID: ReactionID(target, sender), SenderJID: sender,
		FromMe: sender == selfID && selfID != "", Timestamp: at, Kind: "reaction",
		Text: emoji, TargetID: target,
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
