package signalandroid

import (
	"cmp"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/google/uuid"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textimport"
	"go.kenn.io/msgvault/internal/textutil"
)

// Signal Android message type bits (MessageTypes in the Signal Android
// source). The low five bits hold the base type; flags sit above them.
const (
	baseTypeMask           int64 = 0x1F
	baseInboxType          int64 = 20
	baseOutboxType         int64 = 21
	baseSendingType        int64 = 22
	baseSentType           int64 = 23
	baseSentFailedType     int64 = 24
	baseSendingSkippedType int64 = 28

	keyExchangeMask       int64 = 0xFF00
	groupUpdateBit        int64 = 0x10000
	groupQuitBit          int64 = 0x20000
	expirationTimerBit    int64 = 0x40000
	endSessionBit         int64 = 0x400000
	pushMessageBit        int64 = 0x200000
	secureMessageBit      int64 = 0x800000
	specialTypesMask      int64 = 0xF00000000
	groupV2IDPrefix             = "__signal_group__v2__!"
	objectReplacementRune       = '\uFFFC'
	snippetRunes                = 100
)

// skipReason explains why a message row is not imported. Empty means the
// row is an ordinary Signal message.
func skipReason(m sigMessage) string {
	base := m.Type & baseTypeMask
	switch {
	case base != baseInboxType && base != baseOutboxType && base != baseSendingType &&
		base != baseSentType && base != baseSentFailedType && base != baseSendingSkippedType:
		// Calls, profile and number changes, safety-number and other
		// conversation events, and drafts.
		return "event"
	case m.Type&(pushMessageBit|secureMessageBit) == 0:
		// Plain SMS and MMS kept by Signal as the default SMS app.
		return "sms"
	case m.Type&(groupUpdateBit|groupQuitBit|expirationTimerBit|endSessionBit|keyExchangeMask) != 0:
		return "event"
	case m.Type&specialTypesMask != 0:
		// Payments, gift badges, story reactions, pins and similar.
		return "event"
	case m.StoryType != 0 || m.ParentStoryID > 0:
		return "story"
	case m.ScheduledDate > 0:
		return "scheduled"
	}
	return ""
}

// isOutgoing reports whether the message was sent by the account owner.
func isOutgoing(messageType int64) bool {
	switch messageType & baseTypeMask {
	case baseOutboxType, baseSendingType, baseSentType, baseSentFailedType, baseSendingSkippedType:
		return true
	}
	return false
}

// isSent reports whether a message left its sender: every received message,
// and an own message only once Signal marked it sent.
func isSent(messageType int64) bool {
	switch messageType & baseTypeMask {
	case baseOutboxType, baseSendingType, baseSentFailedType, baseSendingSkippedType:
		return false
	}
	return true
}

// normalizeACI returns the lower-case UUID of a Signal ACI, or "".
func normalizeACI(raw string) string {
	value := strings.TrimSpace(raw)
	value = strings.TrimPrefix(strings.TrimPrefix(value, "ACI:"), "aci:")
	return normalizeUUID(value)
}

// normalizePNI accepts both the bare UUID and the PNI-prefixed format.
func normalizePNI(raw string) string {
	value := strings.ToLower(strings.TrimSpace(raw))
	value = strings.TrimPrefix(value, "pni:")
	return normalizeUUID(value)
}

func normalizeUUID(value string) string {
	value = strings.ToLower(value)
	if len(value) != 36 || uuid.Validate(value) != nil || value == "00000000-0000-0000-0000-000000000000" {
		return ""
	}
	return value
}

// NormalizePhone returns the E.164 form of a phone number given with its
// country code, or "" for anything else. Import uses it for --phone.
func NormalizePhone(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, "+") {
		return ""
	}
	phone, err := textimport.NormalizePhone(raw)
	if err != nil {
		return ""
	}
	return phone
}

// messageID includes the stable chat identity, author, and original sent time.
func messageID(chatID, authorToken string, dateSent int64) string {
	return chatID + ":" + authorToken + ":" + strconv.FormatInt(dateSent, 10)
}

// messageIDs returns the message IDs for each of an author's tokens.
func messageIDs(chatID string, authorTokens []string, dateSent int64) []string {
	ids := make([]string, len(authorTokens))
	for i, token := range authorTokens {
		ids[i] = messageID(chatID, token, dateSent)
	}
	return ids
}

// recipientIDs returns r's ACI, PNI and phone number, each with its prefix,
// skipping those Signal has not recorded.
func recipientIDs(r sigRecipient, aciPrefix, pniPrefix, phonePrefix string) []string {
	var ids []string
	for _, id := range [][2]string{{aciPrefix, r.ACI}, {pniPrefix, r.PNI}, {phonePrefix, r.E164}} {
		if id[1] != "" {
			ids = append(ids, id[0]+id[1])
		}
	}
	return ids
}

// conversationIdentity maps a chat recipient to its source conversation ID
// and type. ok is false for chats the importer does not read: MMS groups,
// story distribution lists and call links.
func conversationIdentity(r sigRecipient, archived map[string]bool) (sourceConvID, convType string, ok bool) {
	if r.GroupID != "" {
		return groupIdentity(r.GroupID)
	}
	ids := recipientIDs(r, directACIPrefix, directPNIPrefix, directPhonePrefix)
	for _, id := range ids {
		if archived[id] {
			return id, "direct_chat", true
		}
	}
	if len(ids) > 0 {
		return ids[0], "direct_chat", true
	}
	return "", "", false
}

func groupIdentity(stored string) (string, string, bool) {
	if id, ok := groupIdentifier(stored, groupV2IDPrefix); ok {
		return groupPrefix + id, "group_chat", true
	}
	id, ok := groupIdentifier(stored, "__textsecure_group__!")
	if !ok {
		return "", "", false
	}
	return groupV1Prefix + id, "group_chat", true
}

// parseGroupMessageID splits a group source_message_id into its chat ID,
// author token (ACI, pni:<UUID>, or tel:<E.164>), and original sent timestamp.
func parseGroupMessageID(id string) (chatID, authorToken, dateSent string, ok bool) {
	var prefix string
	switch {
	case strings.HasPrefix(id, groupPrefix):
		prefix = groupPrefix
	case strings.HasPrefix(id, groupV1Prefix):
		prefix = groupV1Prefix
	default:
		return "", "", "", false
	}
	rest := id[len(prefix):]
	sep := strings.IndexByte(rest, ':')
	if sep <= 0 {
		return "", "", "", false
	}
	chatID = id[:len(prefix)+sep]
	tail := rest[sep+1:]
	last := strings.LastIndexByte(tail, ':')
	if last <= 0 || last+1 >= len(tail) {
		return "", "", "", false
	}
	return chatID, tail[:last], tail[last+1:], true
}

// groupIdentifier converts Signal's stored group ID with the given prefix
// to unpadded base64url of the raw bytes.
func groupIdentifier(stored, prefix string) (string, bool) {
	hexID, found := strings.CutPrefix(stored, prefix)
	if !found || hexID == "" {
		return "", false
	}
	raw, err := hex.DecodeString(hexID)
	if err != nil || len(raw) == 0 {
		return "", false
	}
	return base64.RawURLEncoding.EncodeToString(raw), true
}

// applyMentions replaces Signal's mention placeholders (U+FFFC) with
// "@name" at their recorded UTF-16 offsets.
func applyMentions(body string, mentions []sigMention, nameOf func(int64) string) string {
	if len(mentions) == 0 || !strings.ContainsRune(body, objectReplacementRune) {
		return body
	}
	var b strings.Builder
	next := 0
	var offset int64
	for _, r := range body {
		for next < len(mentions) && mentions[next].RangeStart < offset {
			next++
		}
		if r == objectReplacementRune && next < len(mentions) && mentions[next].RangeStart == offset {
			b.WriteString("@" + nameOf(mentions[next].RecipientID))
			next++
		} else {
			b.WriteRune(r)
		}
		offset += int64(utf16.RuneLen(r))
	}
	return b.String()
}

// contactCardText renders the contact cards shared in a message as text, one
// paragraph per card. Like Signal, it ignores malformed JSON.
func contactCardText(contacts string) string {
	if contacts == "" {
		return ""
	}
	var cards []struct {
		Name struct {
			// DisplayName is written only by older Signal versions.
			DisplayName string `json:"displayName"`
			Prefix      string `json:"prefix"`
			GivenName   string `json:"givenName"`
			MiddleName  string `json:"middleName"`
			FamilyName  string `json:"familyName"`
			Suffix      string `json:"suffix"`
			Nickname    string `json:"nickname"`
		} `json:"name"`
		Organization string `json:"organization"`
		PhoneNumbers []struct {
			Number string `json:"number"`
		} `json:"phoneNumbers"`
		Emails []struct {
			Email string `json:"email"`
		} `json:"emails"`
	}
	if json.Unmarshal([]byte(contacts), &cards) != nil {
		return ""
	}
	texts := make([]string, 0, len(cards))
	for _, card := range cards {
		n := card.Name
		structured := strings.Join(strings.Fields(strings.Join(
			[]string{n.Prefix, n.GivenName, n.MiddleName, n.FamilyName, n.Suffix}, " ")), " ")
		organization := strings.TrimSpace(card.Organization)
		name := cmp.Or(strings.TrimSpace(n.DisplayName), structured, strings.TrimSpace(n.Nickname), organization)
		text := "Contact card"
		addLine := func(label, value string) {
			if value = strings.TrimSpace(value); value != "" {
				text += label + value
			}
		}
		addLine(": ", name)
		if organization != name {
			addLine("\nOrganization: ", organization)
		}
		for _, phone := range card.PhoneNumbers {
			addLine("\nPhone: ", phone.Number)
		}
		for _, email := range card.Emails {
			addLine("\nEmail: ", email.Email)
		}
		texts = append(texts, text)
	}
	return textutil.ReplaceNUL(strings.Join(texts, "\n\n"))
}

// formatPollText appends a Signal poll's options below its question text.
func formatPollText(body string, poll *sigPoll) string {
	if poll == nil {
		return body
	}
	if body == "" && poll.Question != "" {
		body = "Poll: " + poll.Question
	}
	if len(poll.Options) == 0 {
		return body
	}
	parts := make([]string, 0, len(poll.Options)+1)
	if body != "" {
		parts = append(parts, body)
	}
	for _, option := range poll.Options {
		parts = append(parts, "- "+option)
	}
	return textutil.ReplaceNUL(strings.Join(parts, "\n"))
}

// attachmentMediaType classifies an attachment for msgvault's media views.
func attachmentMediaType(a sigAttachment) string {
	switch {
	case a.StickerPackID != "":
		return "sticker"
	case a.VoiceNote:
		return "voice_note"
	case a.VideoGIF:
		return "gif"
	}
	return attachmentpolicy.MediaType(strings.ToLower(a.ContentType))
}

// attachmentRole follows MessageTable's link-preview and shared-contact
// references. Signal ignores malformed reference JSON when reading a message.
func attachmentRole(id int64, previews, contacts string) store.AttachmentRole {
	type attachmentID struct {
		RowID int64 `json:"rowId"`
	}
	var links []struct {
		AttachmentID *attachmentID `json:"attachmentId"`
	}
	if json.Unmarshal([]byte(previews), &links) == nil {
		for _, link := range links {
			if link.AttachmentID != nil && link.AttachmentID.RowID == id {
				return store.AttachmentRolePreview
			}
		}
	}
	var shares []struct {
		Avatar *struct {
			AttachmentID *attachmentID `json:"attachmentId"`
		} `json:"avatar"`
	}
	if json.Unmarshal([]byte(contacts), &shares) == nil {
		for _, share := range shares {
			if share.Avatar != nil && share.Avatar.AttachmentID != nil && share.Avatar.AttachmentID.RowID == id {
				return store.AttachmentRoleAvatar
			}
		}
	}
	return store.AttachmentRoleStandalone
}
