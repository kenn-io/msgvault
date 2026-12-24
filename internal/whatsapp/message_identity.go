package whatsapp

import (
	"database/sql"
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
// another one.
func ReusedMessageID(id, chat, sender string, fromMe bool) string {
	if fromMe {
		sender = "me"
	}
	return id + "@" + chat + "/" + sender
}
