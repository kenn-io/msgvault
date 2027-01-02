// Package imessage reads from macOS's iMessage chat.db and imports
// messages into the msgvault store.
package imessage

import "time"

// UnreadableMessage identifies a message whose current text could not be read.
type UnreadableMessage struct {
	RowID    int64
	ChatName string
	Date     time.Time
}

// messageRow holds a row from the iMessage chat.db message table
// joined with chat and handle info.
type messageRow struct {
	AssocGUID       *string
	AssocType       *int64
	AssocEmoji      *string
	OriginatorGUID  string
	ROWID           int64
	GUID            string
	Text            *string // nullable - some messages only have attributedBody
	AttributedBody  []byte  // NSKeyedArchiver blob; fallback when Text is nil (macOS Ventura+)
	Date            int64   // Apple epoch timestamp (seconds or nanoseconds)
	DateEdited      int64
	DateRetracted   int64
	SummaryInfo     []byte
	IsFromMe        int
	Service         *string // "iMessage", "RCS", "SMS", or NULL for system messages
	HasAttachments  int
	HandleID        *string // handle.id (phone or email), NULL for is_from_me
	HandleCountry   string  // handle.country (ISO alpha-2, e.g. "gb"), empty when absent
	ChatROWID       *int64  // chat.ROWID for participant lookup
	ChatGUID        *string // chat.guid, used as conversation/thread ID
	ChatDisplayName *string // chat.display_name (set for group chats)
	ChatIdentifier  *string // chat.chat_identifier
}

// ImportSummary holds statistics from a completed import run.
type ImportSummary struct {
	FirstROWID            int64
	FirstGUID             string
	LastROWID             int64
	LastGUID              string
	MessagesAdded         int
	MessagesUpdated       int
	MessagesImported      int
	ConversationsImported int
	ParticipantsResolved  int
	// DatesCleared counts existing archived dates removed for invalid source timestamps.
	DatesCleared int
	Skipped      int
	// TapbacksDropped counts skipped tapbacks without blocking cursor progress.
	TapbacksDropped int
	// AttachmentFailures counts imported messages whose attachment capture failed.
	AttachmentFailures int
	// AttachmentsUnavailable counts attachments whose file could not be read locally.
	AttachmentsUnavailable int
	// AttachmentsSkipped counts attachments left out by the media policy.
	AttachmentsSkipped int
	// BodiesUndecoded counts messages whose current text could not be read.
	// Their archived text, if any, is kept.
	BodiesUndecoded      int
	Unreadable           []UnreadableMessage
	unreadableAlsoFailed int
	// ArchiveMatched counts overlapping chat.db rows whose archived payload carried the same GUID.
	ArchiveMatched int
	// CheckedDigest and ArchiveRevision describe the identity check
	// that passed, for the caller to save as evidence.
	CheckedDigest        string
	ArchiveRevision      int64
	ArchiveRevisionKnown bool
}

// Errors counts affected messages once, even when a message has multiple failures.
func (s ImportSummary) Errors() int {
	return s.Skipped + s.AttachmentFailures + s.BodiesUndecoded - s.unreadableAlsoFailed
}
