package whatsapp

import (
	"database/sql"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// SameMessage reports whether an archived row is the message that is imported
// now. The sender's app chooses the ID of a WhatsApp message, so another person
// can use the ID of a message that is already in the archive.
//
// Imports of the same message can disagree: a chat can get a new ID, and a sender
// can become known later. They agree on the time that the server gave it.
func SameMessage(stored store.StoredMessage, message *store.Message) bool {
	if stored.SourceIsFromMe.Valid && stored.SourceIsFromMe.Bool != message.IsFromMe {
		return false
	}
	if !stored.SentAt.Valid || !message.SentAt.Valid ||
		stored.SentAt.Time.Truncate(time.Second).Equal(message.SentAt.Time.Truncate(time.Second)) {
		return true
	}
	return stored.ConversationID == message.ConversationID &&
		stored.SenderID.Valid && stored.SenderID == message.SenderID
}

// storedIdentity is what SameMessage needs to know of a message that was saved.
func storedIdentity(id int64, message *store.Message) store.StoredMessage {
	return store.StoredMessage{
		ID: id, ConversationID: message.ConversationID, SenderID: message.SenderID, SentAt: message.SentAt,
		SourceIsFromMe: sql.NullBool{Bool: message.IsFromMe, Valid: true},
	}
}

// ReusedMessageID returns the archive ID of a message whose own ID belongs to
// another one. The time of a message is the same in every import.
func ReusedMessageID(id string, sentAt time.Time) string {
	return id + "@" + strconv.FormatInt(sentAt.Unix(), 10)
}

// messageKey identifies a WhatsApp message in one backup. The ID alone is not
// enough, because another person can use it too.
type messageKey struct {
	id     string
	fromMe bool
	second int64
}

func keyOf(message *store.Message) messageKey {
	return messageKey{id: message.SourceMessageID, fromMe: message.IsFromMe, second: message.SentAt.Time.Unix()}
}

// sameArchivedMessage is SameMessage for messages whose chat is in question. A
// row without a time could be any message with that ID.
func sameArchivedMessage(stored store.StoredMessage, message *store.Message) bool {
	return stored.SentAt.Valid && message.SentAt.Valid && SameMessage(stored, message)
}

// yieldArchiveIDs passes on a message under each ID that it can have in the
// archive. It reports whether to continue.
func yieldArchiveIDs(message store.Message, yield func(*store.Message, error) bool) bool {
	if !message.SentAt.Valid {
		return true
	}
	reused := message
	reused.SourceMessageID = ReusedMessageID(message.SourceMessageID, message.SentAt.Time)
	return yield(&message, nil) && yield(&reused, nil)
}

// sharedIDs has the messages that use the same ID, by that ID.
type sharedIDs map[string][]store.StoredMessage

func (s sharedIDs) add(id string, messages ...store.StoredMessage) {
	for _, message := range messages {
		if !slices.ContainsFunc(s[id], func(m store.StoredMessage) bool { return m.ID == message.ID }) {
			s[id] = append(s[id], message)
		}
	}
}

// target returns the message that a reply in the conversation quotes. It is 0 if
// that is not certain. ok is false if only one message has the ID.
func (s sharedIDs) target(id string, conversationID int64) (messageID int64, ok bool) {
	for _, message := range s[id] {
		if message.ConversationID != conversationID {
			continue
		}
		if messageID != 0 {
			return 0, true
		}
		messageID = message.ID
	}
	return messageID, len(s[id]) > 0
}
