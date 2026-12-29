// Package mediadelivery describes archived media and the operations that deliver it to Docbank.
package mediadelivery

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	RetentionPending           = "pending"
	RetentionRetained          = "retained"
	RetentionBlocked           = "blocked"
	RetentionSourceUnavailable = "source_unavailable"
	RetentionRevoked           = "revoked"

	OperationRetain   = "retain"
	OperationArtifact = "artifact"
	OperationProcess  = "process"
	OperationStatus   = "status"

	RetryDelay = 5 * time.Minute
	PollDelay  = time.Minute
)

// Candidate is the current archive evidence for a stored attachment
// to inspect for audio. The source tuple, rather than AttachmentID, is stable.
type Candidate struct {
	AttachmentID            int64
	MessageID               int64
	SentAt                  sql.NullTime
	ConversationID          int64
	SourceID                int64
	SourceType              string
	SourceIdentifier        string
	SourceConversationID    string
	SourceMessageID         string
	OriginalSourceMessageID string
	RawSourceMessageID      string
	SourceAttachmentID      string
	SourcePartKey           string
	Filename                string
	MIMEType                string
	MediaType               string
	Role                    string
	ContentHash             string
	ByteLength              int64
	AttachmentState         string
	AttachmentMetadata      string
}

// Mapping is one occurrence row together with the optional shared
// processing row. Text and bytes stay in their existing archive owners.
type Mapping struct {
	DestinationKey       string
	OccurrenceRef        string
	Revision             string
	SourceType           string
	SourceIdentifier     string
	SourceConversationID string
	SourceMessageID      string
	SourceAttachmentID   string
	SourcePartKey        string
	LocalSourceID        int64
	MessageID            int64
	AttachmentID         int64
	SourceSHA256         string
	ByteLength           int64
	RawHash              string
	TranscriptSHA256     string
	Language             string
	OccurrenceJSON       string
	Filename             string
	MIMEType             string
	RetentionOperationID string
	RetentionState       string
	NextActionAt         time.Time
	ErrorCode            string

	VaultUID            string
	DocbankSourceID     string
	SourceVersionID     string
	ContentVersionID    string
	DocbankOccurrenceID string
	CoverageState       string
	ProcessingKey       string

	ProcessingPhase       string
	ProcessingOperationID string
	DonorOccurrenceID     string
	SuppliedInputID       string
	JobID                 string
	OperationState        string
	ProcessingCoverage    string
	ProcessingProvider    string
	ProcessingProfile     string
}

// Operation is the one remote action selected by a bounded pass.
// FrozenRequestJSON holds the saved nonsecret request for replay.
type Operation struct {
	Kind                string
	PreparedReplay      bool
	DestinationKey      string
	OccurrenceRef       string
	Revision            string
	ProcessingKey       string
	ProcessingProvider  string
	ProcessingProfile   string
	OperationID         string
	FrozenRequestJSON   string
	SourceSHA256        string
	ByteLength          int64
	Filename            string
	MIMEType            string
	TranscriptSHA256    string
	Language            string
	MessageID           int64
	AttachmentID        int64
	VaultUID            string // expected receipt destination, carried only in memory
	DocbankSourceID     string
	SourceVersionID     string
	ContentVersionID    string
	DocbankOccurrenceID string
	SuppliedInputID     string
	JobID               string
	NextActionAt        time.Time
}

// Result contains only receipt identity and stable error state.
// Raw response bodies never cross this boundary.
type Result struct {
	VaultUID            string
	DocbankSourceID     string
	SourceVersionID     string
	ContentVersionID    string
	DocbankOccurrenceID string
	SuppliedInputID     string
	JobID               string
	OperationState      string
	CoverageState       string
	Terminal            bool
	ErrorCode           string
	Retry               bool
	SourceUnavailable   bool
	Revoked             bool
}

// Scan is a namespaced rolling scan checkpoint. BaselineSequence
// ties a pass to the journal registration it can complete.
type Scan struct {
	DestinationKey    string    `json:"destination_key"`
	Generation        string    `json:"generation,omitempty"`
	AfterAttachmentID int64     `json:"after_attachment_id"`
	PassHighWater     int64     `json:"pass_high_water"`
	BaselineSequence  int64     `json:"baseline_sequence"`
	NextFullScanAt    time.Time `json:"next_full_scan_at,omitzero"`
}

// Reconcile merges local evidence into a saved row and reports whether it needs
// writing. A receipt restores a revoked revision and survives a gap in evidence.
func Reconcile(existing, current Mapping) (Mapping, bool) {
	next := existing
	next.SourceIdentifier, next.SourceConversationID = current.SourceIdentifier, current.SourceConversationID
	next.SourceMessageID, next.SourceAttachmentID = current.SourceMessageID, current.SourceAttachmentID
	next.SourcePartKey, next.LocalSourceID = current.SourcePartKey, current.LocalSourceID
	next.MessageID, next.AttachmentID, next.RawHash = current.MessageID, current.AttachmentID, current.RawHash
	next.ProcessingKey = current.ProcessingKey
	next.ProcessingProvider, next.ProcessingProfile = current.ProcessingProvider, current.ProcessingProfile
	switch {
	case existing.DocbankSourceID != "":
		next.RetentionState = RetentionRetained
	case current.RetentionState == RetentionBlocked:
		next.RetentionState, next.ErrorCode, next.NextActionAt = RetentionBlocked, current.ErrorCode, time.Time{}
	case existing.RetentionState == RetentionRevoked,
		existing.RetentionState == RetentionBlocked && existing.RetentionOperationID == "":
		next.RetentionState, next.ErrorCode, next.NextActionAt = RetentionPending, "", time.Now().UTC()
		if next.RetentionOperationID == "" {
			next.RetentionOperationID = NewOperationID()
		}
	}
	return next, !sameOccurrence(existing, next)
}

func sameOccurrence(a, b Mapping) bool {
	return a.SourceIdentifier == b.SourceIdentifier && a.SourceConversationID == b.SourceConversationID &&
		a.SourceMessageID == b.SourceMessageID && a.SourceAttachmentID == b.SourceAttachmentID &&
		a.SourcePartKey == b.SourcePartKey && a.LocalSourceID == b.LocalSourceID &&
		a.MessageID == b.MessageID && a.AttachmentID == b.AttachmentID && a.RawHash == b.RawHash &&
		a.RetentionState == b.RetentionState && a.RetentionOperationID == b.RetentionOperationID &&
		a.ErrorCode == b.ErrorCode && a.ProcessingKey == b.ProcessingKey && a.NextActionAt.Equal(b.NextActionAt)
}

func (mapping Mapping) DeliveryProfile() (string, string) {
	return strings.TrimSpace(mapping.ProcessingProvider), strings.TrimSpace(mapping.ProcessingProfile)
}

func (scan Scan) Validate(destination string) error {
	if destination == "" || scan.DestinationKey != destination || scan.AfterAttachmentID < 0 ||
		scan.PassHighWater < 0 || scan.BaselineSequence < 0 {
		return errors.New("invalid beeper media scan checkpoint")
	}
	return nil
}

func (operation Operation) Validate() error {
	if operation.DestinationKey == "" {
		return errors.New("beeper media operation destination is required")
	}
	switch operation.Kind {
	case OperationRetain:
		if operation.OccurrenceRef == "" || operation.Revision == "" {
			return errors.New("beeper media retention operation identity is required")
		}
	case OperationArtifact, OperationProcess, OperationStatus:
		if operation.ProcessingKey == "" {
			return errors.New("beeper media processing key is required")
		}
	default:
		return errors.New("beeper media operation kind is invalid")
	}
	if operation.OperationID != "" {
		id, err := uuid.Parse(operation.OperationID)
		if err != nil || id.Version() != 4 || id.Variant() != uuid.RFC4122 {
			return errors.New("beeper media operation ID must be UUIDv4")
		}
	}
	return nil
}

func NewOperationID() string {
	return uuid.New().String()
}
