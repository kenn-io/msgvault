package parquettest

import "testing"

// Standard creates a Builder with the standard test data set:
// 1 source, 4 participants, 5 messages, 3 labels, and 3 attachments.
func Standard(t *testing.T) *Builder {
	t.Helper()
	b := NewBuilder(t)

	// Source
	b.AddSource("test@gmail.com")

	// Participants: alice(1), bob(2), carol(3), dan(4)
	b.AddParticipant("alice@example.com", "example.com", "Alice")
	b.AddParticipant("bob@company.org", "company.org", "Bob")
	b.AddParticipant("carol@example.com", "example.com", "Carol")
	b.AddParticipant("dan@other.net", "other.net", "Dan")

	// Messages
	convAB := int64(101) // shared conversation for msg1+msg2
	msg1 := b.AddMessage(MessageOpt{Subject: "Hello World", SentAt: Date(1, 15), SizeEstimate: 1000, ConversationID: convAB})
	msg2 := b.AddMessage(MessageOpt{Subject: "Re: Hello", SentAt: Date(1, 16), SizeEstimate: 2000, HasAttachments: true, ConversationID: convAB})
	msg3 := b.AddMessage(MessageOpt{Subject: "Follow up", SentAt: Date(2, 1), SizeEstimate: 1500, ConversationID: 102})
	msg4 := b.AddMessage(MessageOpt{Subject: "Question", SentAt: Date(2, 15), SizeEstimate: 3000, HasAttachments: true, ConversationID: 103})
	msg5 := b.AddMessage(MessageOpt{Subject: "Final", SentAt: Date(3, 1), SizeEstimate: 500, ConversationID: 104})

	// Recipients
	b.AddFrom(msg1, 1, "Alice")
	b.AddTo(msg1, 2, "Bob")
	b.AddTo(msg1, 3, "Carol")
	b.AddFrom(msg2, 1, "Alice")
	b.AddTo(msg2, 2, "Bob")
	b.AddCc(msg2, 4, "Dan")
	b.AddFrom(msg3, 1, "Alice")
	b.AddTo(msg3, 2, "Bob")
	b.AddFrom(msg4, 2, "Bob")
	b.AddTo(msg4, 1, "Alice")
	b.AddFrom(msg5, 2, "Bob")
	b.AddTo(msg5, 1, "Alice")

	// Labels: INBOX(1), Work(2), IMPORTANT(3)
	inbox := b.AddLabel("INBOX")
	work := b.AddLabel("Work")
	important := b.AddLabel("IMPORTANT")

	// Message labels
	b.AddMessageLabel(msg1, inbox)
	b.AddMessageLabel(msg1, work)
	b.AddMessageLabel(msg2, inbox)
	b.AddMessageLabel(msg2, important)
	b.AddMessageLabel(msg3, inbox)
	b.AddMessageLabel(msg4, inbox)
	b.AddMessageLabel(msg4, work)
	b.AddMessageLabel(msg5, inbox)

	// Attachments
	b.AddAttachment(msg2, 10000, "document.pdf")
	b.AddAttachment(msg2, 5000, "image.png")
	b.AddAttachment(msg4, 20000, "report.xlsx")

	return b
}
