package whatsapp

import (
	"cmp"
	"database/sql"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store"
)

// isGroupChat returns true if the chat represents a group conversation.
// A chat is a group if group_type > 0 OR if the JID server is "g.us".
// Some groups (e.g. WhatsApp Communities and their sub-groups) have
// group_type = 0 despite being groups; the JID server is the
// definitive signal.
func isGroupChat(chat waChat) bool {
	return chat.GroupType > 0 || chat.Server == "g.us"
}

// mapConversation maps a WhatsApp chat to a msgvault conversation.
// Returns the source_conversation_id, conversation_type, and title.
func mapConversation(chat waChat) (sourceConvID, convType, title string) {
	sourceConvID = chat.RawString

	if isGroupChat(chat) {
		convType = "group_chat"
		if chat.Subject.Valid {
			title = chat.Subject.String
		}
	} else {
		convType = "direct_chat"
		// No title for direct chats (resolved via participant lookup)
	}

	return sourceConvID, convType, title
}

const (
	partTextData      = "text_data"
	partMediaCaption  = "media_caption"
	partTranscription = "transcription"
	partVCard         = "vcard"
	partLocName       = "loc_name"
	partLocAddress    = "loc_address"
	partLocURL        = "loc_url"
	partLocCoords     = "loc_coords"
	partTplContent    = "tpl_content"
	partTplFooter     = "tpl_footer"
	partTplButtons    = "tpl_buttons"
	partUI            = "ui"
)

func joinUniqueTrimmed(sep string, values ...string) string {
	var out []string
	for _, s := range values {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return strings.Join(out, sep)
}

func extractAndroidBodyParts(
	waMsg waMessage,
	media waMedia,
	hasMedia bool,
	tpl [3]string,
	uiText, vcardText string,
	loc [4]string,
) map[string]string {
	parts := make(map[string]string)
	set := func(k, v string) {
		if v != "" {
			parts[k] = v
		}
	}
	if waMsg.TextData.Valid {
		set(partTextData, waMsg.TextData.String)
	}
	if hasMedia {
		if media.MediaCaption.Valid {
			set(partMediaCaption, media.MediaCaption.String)
		}
		if media.RawTranscriptionText.Valid {
			set(partTranscription, strings.TrimSpace(media.RawTranscriptionText.String))
		}
	}
	set(partVCard, strings.TrimSpace(vcardText))
	set(partLocName, loc[0])
	set(partLocAddress, loc[1])
	set(partLocURL, loc[2])
	set(partLocCoords, loc[3])
	set(partTplContent, tpl[0])
	set(partTplFooter, tpl[1])
	set(partTplButtons, tpl[2])
	set(partUI, strings.TrimSpace(uiText))
	if len(parts) == 0 {
		return nil
	}
	return parts
}

func composeAndroidBodyParts(parts map[string]string) sql.NullString {
	if len(parts) == 0 {
		return sql.NullString{}
	}
	var blocks []string
	add := func(s string) {
		if s != "" && !slices.Contains(blocks, s) {
			blocks = append(blocks, s)
		}
	}
	add(parts[partTextData])
	add(parts[partMediaCaption])
	add(strings.TrimSpace(parts[partTranscription]))
	add(strings.TrimSpace(parts[partVCard]))
	add(joinUniqueTrimmed("\n", parts[partLocName], parts[partLocAddress], parts[partLocURL], parts[partLocCoords]))
	if strings.TrimSpace(parts[partTextData]) == "" {
		tplLines := []string{parts[partTplContent], parts[partTplFooter]}
		if parts[partTplButtons] != "" {
			tplLines = append(tplLines, strings.Split(parts[partTplButtons], "\n")...)
		}
		add(joinUniqueTrimmed("\n", tplLines...))
		add(strings.TrimSpace(parts[partUI]))
	}
	if len(blocks) == 0 {
		return sql.NullString{}
	}
	return sql.NullString{String: strings.Join(blocks, "\n\n"), Valid: true}
}

func mergeAndroidBodyParts(saved, incoming map[string]string) map[string]string {
	out := make(map[string]string, len(saved)+len(incoming))
	for k, v := range saved {
		if v != "" {
			out[k] = v
		}
	}
	for k, v := range incoming {
		if v != "" {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// fillAndroidPartsFromAlias adds non-empty alias fields into dst only where dst
// lacks them. Alias text_data is only added when dst has no text of any kind
// (so alias fallback text cannot hide a primary template or UI message or
// overwrite an archived caption), and alias template/UI fields are skipped when
// dst already has text_data.
func fillAndroidPartsFromAlias(dst, alias map[string]string) map[string]string {
	if len(alias) == 0 {
		return dst
	}
	out := make(map[string]string, len(dst)+len(alias))
	for k, v := range dst {
		if v != "" {
			out[k] = v
		}
	}
	dstHasText := len(out) > 0
	dstHasTextData := out[partTextData] != ""
	for k, v := range alias {
		if v == "" || out[k] != "" {
			continue
		}
		if k == partTextData && dstHasText {
			continue
		}
		if (k == partTplContent || k == partTplFooter || k == partTplButtons || k == partUI) && dstHasTextData {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func androidLegacyMainFieldPresent(incoming map[string]string) bool {
	return incoming[partTextData] != "" ||
		incoming[partMediaCaption] != "" ||
		incoming[partLocAddress] != "" ||
		incoming[partTplContent] != "" ||
		incoming[partUI] != "" ||
		incoming[partVCard] != "" ||
		incoming[partTranscription] != ""
}

// mapMessage maps a WhatsApp message to a msgvault Message struct.
// The conversationID and sourceID must be resolved before calling.
func mapMessage(msg waMessage, bodyText sql.NullString, conversationID, sourceID int64, senderID sql.NullInt64) store.Message {
	sentAt := sql.NullTime{}
	if msg.Timestamp > 0 {
		// WhatsApp timestamps are in milliseconds since epoch.
		// .UTC() to match how every other importer normalizes stored
		// message dates; without it SentAt carries the local zone and
		// Parquet year-partitioning / calendar-day reads are off by one
		// near boundaries east of UTC.
		sentAt = sql.NullTime{
			Time:  time.Unix(msg.Timestamp/1000, (msg.Timestamp%1000)*1e6).UTC(),
			Valid: true,
		}
	}

	snippetText := cmp.Or(msg.TextData.String, bodyText.String)
	snippet := sql.NullString{String: textcut.PrefixRunes(snippetText, 100), Valid: snippetText != ""}

	return store.Message{
		ConversationID:          conversationID,
		SourceID:                sourceID,
		SourceMessageID:         msg.KeyID,
		MessageType:             "whatsapp",
		SentAt:                  sentAt,
		SenderID:                senderID,
		IsFromMe:                msg.FromMe == 1,
		Snippet:                 snippet,
		PreserveAttachmentStats: true,
		ArchivedAt:              time.Now(),
	}
}

// mapMediaType maps an Android WhatsApp message_type integer to a media type string.
// Returns empty string for non-media types.
func mapMediaType(waMessageType int) string {
	switch waMessageType {
	case 1:
		return "image"
	case 2: // includes voice notes
		return "audio"
	case 3:
		return "video"
	case 9:
		return "document"
	case 13:
		return "gif"
	case 20:
		return "sticker"
	default:
		return ""
	}
}

// skippedTypes are the message types that the import does not archive.
var skippedTypes = []int{
	7,   // system message
	10,  // missed call
	11,  // status/story
	15,  // deleted message
	36,  // disappearing-message timer change
	56,  // disappearing-message timer change
	64,  // deleted message
	66,  // poll
	87,  // hidden/empty protocol row
	90,  // call
	99,  // album
	112, // advanced chat privacy notice
	116, // hidden/empty protocol row
}

// isSkippedType returns true if the message type should be skipped during import.
func isSkippedType(waMessageType int) bool {
	return slices.Contains(skippedTypes, waMessageType)
}

// lidServer is the WhatsApp JID server value for Linked Device IDs (LIDs).
const lidServer = "lid"

// NormalizePhone normalizes a WhatsApp JID user+server to an E.164 phone number.
// Input: user="447700900000", server="s.whatsapp.net"
// Output: "+447700900000"
// Returns empty string for non-phone JIDs (e.g., lid:..., status@broadcast).
func NormalizePhone(user, server string) string {
	if user == "" || server == lidServer {
		return ""
	}

	// Strip the @server suffix if present in user.
	user = strings.TrimSuffix(user, "@"+server)

	// Already in E.164 format?
	if strings.HasPrefix(user, "+") {
		return user
	}

	// Reject non-numeric JID users (e.g., "lid:123", "status", broadcast addresses).
	// Valid phone numbers contain only digits.
	for _, c := range user {
		if c < '0' || c > '9' {
			return ""
		}
	}

	// Must be at least a few digits to be a plausible phone number,
	// and no more than 15 (E.164 max) to prevent data pollution.
	if len(user) < 4 || len(user) > 15 {
		return ""
	}

	// Prepend + for E.164.
	return "+" + user
}

// resolveLidSender resolves a "lid" JID sender to a phone number via the
// jid_map lookup table. Only activates when the sender's server is "lid".
// Returns a normalised E.164 phone number, or empty string if unresolvable.
func resolveLidSender(jidRowID sql.NullInt64, server string, lidMap map[int64]waLidMapping) string {
	if server != lidServer || !jidRowID.Valid {
		return ""
	}
	mapping, ok := lidMap[jidRowID.Int64]
	if !ok {
		return ""
	}
	return NormalizePhone(mapping.PhoneUser, mapping.PhoneServer)
}

// resolveLidConversationID returns the phone-based WhatsApp JID for a mapped
// "lid" direct chat (e.g., "447700900000@s.whatsapp.net"), or empty string if
// the lid does not map to a valid phone JID.
func resolveLidConversationID(jidRowID int64, lidMap map[int64]waLidMapping) string {
	mapping, ok := lidMap[jidRowID]
	if !ok {
		return ""
	}
	phone := NormalizePhone(mapping.PhoneUser, mapping.PhoneServer)
	if phone == "" {
		return ""
	}
	if mapping.PhoneRawString != "" {
		return mapping.PhoneRawString
	}
	server := mapping.PhoneServer
	if server == "" {
		server = "s.whatsapp.net"
	}
	return strings.TrimPrefix(phone, "+") + "@" + server
}

// reactionTypeEmoji is the only reaction_type WhatsApp exports; every
// reaction is an emoji.
const reactionTypeEmoji = "emoji"

// mapReaction returns the reaction_value for a WhatsApp reaction. The
// reaction_type is always reactionTypeEmoji, so callers supply it directly.
func mapReaction(r waReaction) (reactionValue string) {
	if r.ReactionValue.Valid && r.ReactionValue.String != "" {
		return r.ReactionValue.String
	}
	return ""
}

// mapGroupRole maps a WhatsApp admin level to a conversation participant role.
func mapGroupRole(admin int) string {
	switch admin {
	case 1:
		return "admin"
	case 2:
		return "admin" // superadmin → admin (msgvault doesn't distinguish)
	default:
		return "member"
	}
}

// chatTitle returns a display title for a chat for progress reporting.
func chatTitle(chat waChat) string {
	if chat.Subject.Valid && chat.Subject.String != "" {
		return chat.Subject.String
	}
	if chat.User != "" && chat.Server != lidServer {
		return NormalizePhone(chat.User, chat.Server)
	}
	return chat.RawString
}
