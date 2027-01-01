// Package gmail provides a Gmail API client with rate limiting and retry logic.
package gmail

import (
	"context"
	"errors"
)

// AccountReader provides read access to account-level Gmail data.
type AccountReader interface {
	// GetProfile returns the authenticated user's profile.
	GetProfile(ctx context.Context) (*Profile, error)

	// ListLabels returns all labels for the account.
	ListLabels(ctx context.Context) ([]*Label, error)
}

// MessageReader provides read access to Gmail messages and history.
type MessageReader interface {
	// ListMessages returns message IDs matching the query.
	// Use pageToken for pagination. Returns next page token if more results exist.
	ListMessages(ctx context.Context, query string, pageToken string) (*MessageListResponse, error)

	// GetMessageRaw fetches a single message with raw MIME data.
	GetMessageRaw(ctx context.Context, messageID string) (*RawMessage, error)

	// GetMessagesRawBatch fetches multiple messages in parallel with rate limiting.
	// Returns results in the same order as input IDs. Failed fetches return nil.
	GetMessagesRawBatch(ctx context.Context, messageIDs []string) ([]*RawMessage, error)

	// ListHistory returns changes since the given history ID.
	ListHistory(ctx context.Context, startHistoryID uint64, pageToken string) (*HistoryResponse, error)
}

// CompleteMessageSnapshotReader lists every message still present in Gmail,
// including messages in Spam and Trash. The returned IDs are suitable for
// source-presence reconciliation only after every page has been consumed.
type CompleteMessageSnapshotReader interface {
	ListCompleteMessageSnapshot(ctx context.Context, pageToken string) (*MessageListResponse, error)
}

// SpamTrashExcludingLister lists messages matching a query outside Spam and
// Trash.
type SpamTrashExcludingLister interface {
	ListMessagesExcludingSpamTrash(ctx context.Context, query, pageToken string) (*MessageListResponse, error)
}

// ErrBatchUnsupported tells the executor to delete messages individually.
var ErrBatchUnsupported = errors.New("batch deletion is unsupported")

// MessageDeleter provides write operations for deleting source messages.
type MessageDeleter interface {
	// TrashMessage moves a message to trash (recoverable for 30 days).
	TrashMessage(ctx context.Context, messageID string) error

	// DeleteMessage permanently deletes a message.
	DeleteMessage(ctx context.Context, messageID string) error

	// BatchDeleteMessages permanently deletes multiple messages (max 1000).
	// Clients without batch deletion return ErrBatchUnsupported.
	BatchDeleteMessages(ctx context.Context, messageIDs []string) error
}

// DraftAPI provides Gmail-native draft operations. It is separate from API
// because IMAP clients implement the archive sync surface but cannot create a
// Gmail draft.
type DraftAPI interface {
	CreateDraft(ctx context.Context, raw []byte, threadID string) (*Draft, error)
	GetDraft(ctx context.Context, draftID string) (*Draft, error)
	UpdateDraft(ctx context.Context, draftID string, raw []byte, threadID string) (*Draft, error)
	DeleteDraft(ctx context.Context, draftID string) error
	ListSendAs(ctx context.Context) ([]SendAs, error)
	Close() error
}

// Draft is the Gmail draft receipt. Gmail keeps ID stable while replacing the
// enclosed message.
type Draft struct {
	ID      string
	Message RawMessage
}

// SendAs is one provider-listed sender identity.
type SendAs struct {
	Email              string
	DisplayName        string
	VerificationStatus string
	Primary            bool
	Default            bool
}

const (
	DraftStateRejected      = "rejected"
	DraftStateRemoteUnknown = "remote_unknown"
	DraftStateCancelled     = "cancelled"
)

// DraftWriteError carries a stable client-facing result for a draft mutation.
type DraftWriteError struct {
	State string
	Code  string
	Err   error
}

func (e *DraftWriteError) Error() string {
	if e.Code != "" {
		return e.Code
	}
	return e.State
}

func (e *DraftWriteError) Unwrap() error { return e.Err }

// StatusError is a typed HTTP failure from Gmail. Its text matches the
// pre-existing client errors so callers that still match text keep working.
type StatusError struct {
	StatusCode int
	msg        string
}

func (e *StatusError) Error() string { return e.msg }

// API defines the interface for Gmail operations.
// This interface enables mocking for tests without hitting the real API.
type API interface {
	AccountReader
	MessageReader
	MessageDeleter

	// Close releases any resources held by the client.
	Close() error
}

// Profile represents a Gmail user profile.
type Profile struct {
	EmailAddress  string
	MessagesTotal int64
	ThreadsTotal  int64
	HistoryID     uint64
}

// Label represents a Gmail label.
type Label struct {
	ID                    string
	Name                  string
	Type                  string // "system" or "user"
	SystemRole            string
	MessagesTotal         int64
	MessagesUnread        int64
	MessageListVisibility string
	LabelListVisibility   string
}

// MessageListResponse contains a page of message IDs.
type MessageListResponse struct {
	Messages           []MessageID
	NextPageToken      string
	ResultSizeEstimate int64
}

// MessageID represents a message reference from list operations.
type MessageID struct {
	ID       string
	ThreadID string
}

// RawMessage contains the raw MIME data for a message.
type RawMessage struct {
	ID           string
	ThreadID     string
	LabelIDs     []string
	Snippet      string
	HistoryID    uint64
	InternalDate int64 // Unix milliseconds
	SizeEstimate int64
	Raw          []byte // Decoded from base64url
	// SharedMessageID is the Message-ID of an IMAP email, without angle brackets,
	// if this run already met it on one that is not known to have the same bytes.
	SharedMessageID string
}

// RawMessageBatchResult is one per-message result from a batch raw fetch.
// Message is nil when the fetch failed; Err preserves the per-message cause.
type RawMessageBatchResult struct {
	ID      string
	Message *RawMessage
	Err     error
}

// ErrMessageGone reports that a message listed earlier in the run was gone from
// the mailbox when the run tried to fetch it. It is an ordinary race with the
// mail server, not a failure: the message was moved or deleted, and deletion
// detection retires it. A batch result carrying this error is handled, not
// failed.
var ErrMessageGone = errors.New("message no longer present in the mailbox")

// MessageLabelsBatchResult is one per-message result from a batch label fetch.
// LabelIDs is nil when the fetch failed; Err preserves the per-message cause.
type MessageLabelsBatchResult struct {
	ID              string
	LabelIDs        []string
	RFC822MessageID string
	Err             error
}

// HistoryResponse contains changes since a history ID.
type HistoryResponse struct {
	History       []HistoryRecord
	NextPageToken string
	HistoryID     uint64
}

// HistoryRecord represents a single history change.
type HistoryRecord struct {
	ID              uint64
	MessagesAdded   []HistoryMessage
	MessagesDeleted []HistoryMessage
	LabelsAdded     []HistoryLabelChange
	LabelsRemoved   []HistoryLabelChange
}

// HistoryMessage represents a message in history.
type HistoryMessage struct {
	Message MessageID
}

// HistoryLabelChange represents a label change in history.
type HistoryLabelChange struct {
	Message  MessageID
	LabelIDs []string
}

// MessageRelocationTarget retains the archived identity selected for adopting
// a fetched snapshot after its previous IMAP location disappears.
type MessageRelocationTarget struct {
	InternalID         int64
	SourceID           int64
	SourceMessageID    string // Expected old archived composite ID.
	RFC822MessageID    string
	NewSourceMessageID string
}
