package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"

	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/id"
)

// The adapter stands in for a homeserver that does not exist. Every Matrix identifier bridgev2
// asks for is minted here, on a server name nothing resolves, and never leaves this process.
const serverName = "bartleby.local"

var (
	localUserMXID = id.UserID("@me:" + serverName)
	botMXID       = id.UserID("@bridgebot:" + serverName)
)

const ghostPrefix = "@g_"

var b64 = base64.RawURLEncoding

func ghostMXID(user networkid.UserID) id.UserID {
	return id.UserID(ghostPrefix + b64.EncodeToString([]byte(user)) + ":" + serverName)
}

func parseGhostMXID(mxid id.UserID) (networkid.UserID, bool) {
	s := string(mxid)
	if !strings.HasPrefix(s, ghostPrefix) || !strings.HasSuffix(s, ":"+serverName) {
		return "", false
	}
	raw, err := b64.DecodeString(strings.TrimSuffix(strings.TrimPrefix(s, ghostPrefix), ":"+serverName))
	if err != nil {
		return "", false
	}
	return networkid.UserID(raw), true
}

// roomIDFor is the portal's room ID. It encodes the portal key, so any room ID bridgev2 hands
// back can be turned into the chat it belongs to without a lookup.
func roomIDFor(key networkid.PortalKey) id.RoomID {
	return id.RoomID("!" + b64.EncodeToString([]byte(key.ID)) + "." + b64.EncodeToString([]byte(key.Receiver)) + ":" + serverName)
}

func portalKeyFromRoom(room id.RoomID) (networkid.PortalKey, bool) {
	s := string(room)
	if !strings.HasPrefix(s, "!") || !strings.HasSuffix(s, ":"+serverName) {
		return networkid.PortalKey{}, false
	}
	body := strings.TrimSuffix(strings.TrimPrefix(s, "!"), ":"+serverName)
	idPart, recvPart, ok := strings.Cut(body, ".")
	if !ok {
		return networkid.PortalKey{}, false
	}
	pid, err1 := b64.DecodeString(idPart)
	recv, err2 := b64.DecodeString(recvPart)
	if err1 != nil || err2 != nil {
		return networkid.PortalKey{}, false
	}
	return networkid.PortalKey{ID: networkid.PortalID(pid), Receiver: networkid.UserLoginID(recv)}, true
}

// chatJID is the chat's ID in messages.sqlite: the string form of its portal key.
func chatJID(key networkid.PortalKey) string { return key.String() }

// rowID is a message part's ID in messages.sqlite: the network's message ID, plus ".<part>" for a
// part after the first.
func rowID(msg networkid.MessageID, part networkid.PartID, partIndex int, first bool) string {
	if first {
		return string(msg)
	}
	if part == "" {
		return string(msg) + "." + strconv.Itoa(partIndex)
	}
	return string(msg) + "." + string(part)
}

// reactionRowID is a reaction's row: one per sender and target.
func reactionRowID(target, sender string) string {
	return "reaction:" + target + ":" + sender
}

func randomEventID() id.EventID {
	var b [18]byte
	_, _ = rand.Read(b[:])
	return id.EventID("$" + b64.EncodeToString(b[:]) + ":" + serverName)
}

func hashEventID(parts ...string) id.EventID {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return id.EventID("$" + b64.EncodeToString(h.Sum(nil)[:21]) + ":" + serverName)
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
