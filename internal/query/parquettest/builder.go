// Package parquettest builds synthetic Parquet datasets for analytics tests.
package parquettest

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	_ "github.com/duckdb/duckdb-go/v2" // Register the DuckDB driver for synthetic Parquet writes.
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// ---------------------------------------------------------------------------
// Typed fixture structs
// ---------------------------------------------------------------------------

// MessageFixture defines a message row for Parquet test data.
type MessageFixture struct {
	ID                  int64
	SourceID            int64
	SourceMessageID     string
	ConversationID      int64
	Subject             string
	Snippet             string
	SentAt              time.Time
	SizeEstimate        int64
	HasAttachments      bool
	HiddenTextPresent   bool
	ArchiveOnly         bool
	AttachmentCount     int
	DeletedAt           *time.Time // nil = NULL
	InternalDeletedAt   *time.Time // nil = omitted from legacy fixtures / NULL in opted-in fixtures
	DeletedFromSourceAt *time.Time // nil = NULL
	SenderID            *int64     // nil = NULL (direct sender for WhatsApp/chat messages)
	OwnerParticipantID  *int64     // nil = NULL (message-relative owner identity)
	MessageType         string     // e.g. "email", "whatsapp"; "" defaults to "email"
	ListID              *string    // nil = NULL (RFC 2919 List-Id for email messages)
	// LegacyEmptyMessageType writes '' instead of the "email" default,
	// modeling rows imported before message_type existed.
	LegacyEmptyMessageType bool
	IsFromMe               bool
	Year                   int
	Month                  int
}

// ResolvedMessageType returns the message_type value written to Parquet:
// the explicit type, an empty string for legacy rows, or the "email" default.
func (m MessageFixture) ResolvedMessageType() string {
	if m.MessageType == "" && !m.LegacyEmptyMessageType {
		return "email"
	}
	return m.MessageType
}

// SourceFixture defines a source row for Parquet test data.
type SourceFixture struct {
	ID           int64
	AccountEmail string
	SourceType   string // "gmail", "whatsapp", etc. Defaults to "gmail".
	DisplayName  string
}

// ParticipantFixture defines a participant row for Parquet test data.
type ParticipantFixture struct {
	ID          int64
	Email       string
	Domain      string
	DisplayName string
	PhoneNumber string // E.164 phone number (for WhatsApp/chat participants)
}

// ParticipantIdentifierFixture defines explicit identity evidence for one
// durable participant. Multiple rows for the same participant do not create
// additional people.
type ParticipantIdentifierFixture struct {
	ParticipantID   int64
	IdentifierType  string
	IdentifierValue string
	DisplayValue    string
	IsPrimary       bool
}

// RecipientFixture defines a message_recipients row for Parquet test data.
type RecipientFixture struct {
	MessageID     int64
	ParticipantID int64
	Type          string // "from", "to", "cc", "bcc"
	DisplayName   string
	// EmailAddress is the header address recorded at email ingest. Empty
	// models rows where none was recorded (legacy ingests, non-email
	// writers): the shard then carries NULL in envelope_address and the
	// participant's current address in email_address, matching what the
	// exporter writes for cache schema v26.
	EmailAddress string
	IsRelayed    bool
}

// LabelFixture defines a label row for Parquet test data.
type LabelFixture struct {
	ID   int64
	Name string
}

// MessageLabelFixture defines a message_labels row for Parquet test data.
type MessageLabelFixture struct {
	MessageID int64
	LabelID   int64
}

// AttachmentFixture defines an attachment row for Parquet test data.
type AttachmentFixture struct {
	ID        int64
	MessageID int64
	Size      int64
	Filename  string
	MimeType  string
}

// ConversationFixture defines a conversation row for Parquet test data.
type ConversationFixture struct {
	ID                   int64
	SourceConversationID string
	Title                string // Group/chat name (for WhatsApp/chat conversations)
	ConversationType     string
}

// ConversationParticipantFixture defines durable conversation membership.
type ConversationParticipantFixture struct {
	ConversationID int64
	ParticipantID  int64
}

// OwnerParticipantFixture defines an owner_participants row for Parquet test
// data: a participant that resolves to a confirmed account identity.
type OwnerParticipantFixture struct {
	SourceID      int64
	ParticipantID int64
}

// ParticipantClusterFixture defines a participant_clusters row for Parquet
// test data: participant_id mapped to its canonical (smallest member)
// cluster ID.
type ParticipantClusterFixture struct {
	ParticipantID int64
	CanonicalID   int64
}

// ---------------------------------------------------------------------------
// Builder: typed builder that generates Parquet test data
// ---------------------------------------------------------------------------

// Builder accumulates typed fixture data and generates Parquet files.
type Builder struct {
	MailboxStates      []string
	PersonDisplayNames []string
	T                  testing.TB
	nextMsgID          int64
	nextSrcID          int64
	nextPartID         int64
	nextLabelID        int64
	nextConvID         int64
	nextAttID          int64

	Sources                  []SourceFixture
	Messages                 []MessageFixture
	Participants             []ParticipantFixture
	participantIdentifiers   []ParticipantIdentifierFixture
	Recipients               []RecipientFixture
	labels                   []LabelFixture
	msgLabels                []MessageLabelFixture
	Attachments              []AttachmentFixture
	Conversations            []ConversationFixture
	ConversationParticipants []ConversationParticipantFixture
	ownerParticipants        []OwnerParticipantFixture
	participantClusters      []ParticipantClusterFixture
	UnsentMessages           string
	MeetingGroups            string

	emptyAttachments bool // if true, write empty attachments file
	// legacyRecipientSchema writes message_recipients without the
	// email_address and envelope_address columns, modeling a pre-v17 cache.
	LegacyRecipientSchema bool
	relationshipIndex     bool
}

// WithRelationshipIndex builds every derived relationship dataset. Without it a
// fixture has only the activity dataset, and reading any other one fails.
func (b *Builder) WithRelationshipIndex() *Builder {
	b.relationshipIndex = true
	return b
}

// NewBuilder creates a new typed test data builder.
func NewBuilder(tb testing.TB) *Builder {
	tb.Helper()
	return &Builder{
		T:           tb,
		nextMsgID:   1,
		nextSrcID:   1,
		nextPartID:  1,
		nextLabelID: 1,
		nextConvID:  200,
		nextAttID:   1,
	}
}

// AddSource adds a source and returns its ID.
func (b *Builder) AddSource(email string) int64 {
	return b.AddSourceWithType(email, "gmail")
}

// AddSourceWithType adds a source with a specific type and returns its ID.
func (b *Builder) AddSourceWithType(email, sourceType string) int64 {
	return b.AddSourceWithDisplayName(email, sourceType, "")
}

// AddSourceWithDisplayName adds a source with a specific type and display name.
func (b *Builder) AddSourceWithDisplayName(email, sourceType, displayName string) int64 {
	id := b.nextSrcID
	b.nextSrcID++
	b.Sources = append(b.Sources, SourceFixture{
		ID: id, AccountEmail: email, SourceType: sourceType, DisplayName: displayName,
	})
	return id
}

// AddParticipant adds a participant and returns its ID.
func (b *Builder) AddParticipant(email, domain, displayName string) int64 {
	id := b.nextPartID
	b.nextPartID++
	b.Participants = append(b.Participants, ParticipantFixture{
		ID: id, Email: email, Domain: domain, DisplayName: displayName,
	})
	return id
}

// AddPhoneParticipant adds a phone-only participant (no email/domain) and
// returns its ID. Mirrors the iMessage/SMS shape: phone_number set,
// email_address NULL/empty.
func (b *Builder) AddPhoneParticipant(phone, displayName string) int64 {
	id := b.nextPartID
	b.nextPartID++
	b.Participants = append(b.Participants, ParticipantFixture{
		ID: id, DisplayName: displayName, PhoneNumber: phone,
	})
	return id
}

// AddLabel adds a label and returns its ID. Name must be non-empty.
func (b *Builder) AddLabel(name string) int64 {
	b.T.Helper()
	require.NotEmpty(b.T, name, "AddLabel: name is required")
	id := b.nextLabelID
	b.nextLabelID++
	b.labels = append(b.labels, LabelFixture{ID: id, Name: name})
	return id
}

// MessageOpt configures a message to add.
type MessageOpt struct {
	Subject             string
	Snippet             string
	SentAt              time.Time
	SizeEstimate        int64
	HasAttachments      bool
	HiddenTextPresent   bool
	ArchiveOnly         bool
	DeletedAt           *time.Time
	InternalDeletedAt   *time.Time
	DeletedFromSourceAt *time.Time
	SourceID            int64  // defaults to 1
	ConversationID      int64  // 0 = auto-assign
	MessageType         string // defaults to "email"
	// LegacyEmptyMessageType writes '' instead of the "email" default,
	// modeling rows imported before message_type existed.
	LegacyEmptyMessageType bool
	SenderID               *int64  // nil = NULL (direct sender for text/chat messages)
	OwnerParticipantID     *int64  // nil defaults to SenderID for outbound messages
	ListID                 *string // nil = NULL
	IsFromMe               bool
	ConversationType       string // defaults from MessageType
	ConversationTitle      string
}

// AddMessage adds a message and returns its ID.
func (b *Builder) AddMessage(opt MessageOpt) int64 {
	id := b.nextMsgID
	b.nextMsgID++

	srcID := opt.SourceID
	if srcID == 0 {
		require.NotEmpty(b.T, b.Sources, "AddMessage: no sources added; call AddSource before AddMessage or set SourceID explicitly")
		srcID = b.Sources[0].ID
	}
	convID := opt.ConversationID
	if convID == 0 {
		convID = b.nextConvID
		b.nextConvID++
	}
	sentAt := opt.SentAt
	if sentAt.IsZero() {
		sentAt = time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	}
	snippet := opt.Snippet
	if snippet == "" {
		snippet = fmt.Sprintf("Preview %d", id)
	}

	b.Messages = append(b.Messages, MessageFixture{
		ID:                     id,
		SourceID:               srcID,
		SourceMessageID:        fmt.Sprintf("msg%d", id),
		ConversationID:         convID,
		Subject:                opt.Subject,
		Snippet:                snippet,
		SentAt:                 sentAt,
		SizeEstimate:           opt.SizeEstimate,
		HasAttachments:         opt.HasAttachments,
		HiddenTextPresent:      opt.HiddenTextPresent,
		ArchiveOnly:            opt.ArchiveOnly,
		DeletedAt:              opt.DeletedAt,
		InternalDeletedAt:      opt.InternalDeletedAt,
		DeletedFromSourceAt:    opt.DeletedFromSourceAt,
		SenderID:               opt.SenderID,
		OwnerParticipantID:     opt.OwnerParticipantID,
		MessageType:            opt.MessageType,
		ListID:                 opt.ListID,
		LegacyEmptyMessageType: opt.LegacyEmptyMessageType,
		IsFromMe:               opt.IsFromMe,
		Year:                   sentAt.Year(),
		Month:                  int(sentAt.Month()),
	})

	// Track conversation if not already present
	convExists := false
	for _, c := range b.Conversations {
		if c.ID == convID {
			convExists = true
			break
		}
	}
	if !convExists {
		conversationType := opt.ConversationType
		if conversationType == "" {
			conversationType = "email"
		}
		b.Conversations = append(b.Conversations, ConversationFixture{
			ID:                   convID,
			SourceConversationID: fmt.Sprintf("thread%d", convID),
			Title:                opt.ConversationTitle,
			ConversationType:     conversationType,
		})
	}

	return id
}

// AddRecipient adds a message_recipients row without an envelope snapshot.
func (b *Builder) AddRecipient(messageID, participantID int64, recipientType, displayName string) {
	b.AddRecipientWithEnvelope(messageID, participantID, recipientType, displayName, "")
}

// AddRecipientWithEnvelope adds a message_recipients row carrying the
// envelope address as it appeared in the message.
func (b *Builder) AddRecipientWithEnvelope(messageID, participantID int64, recipientType, displayName, emailAddress string) {
	b.Recipients = append(b.Recipients, RecipientFixture{
		MessageID: messageID, ParticipantID: participantID,
		Type: recipientType, DisplayName: displayName, EmailAddress: emailAddress,
	})
}

// AddFrom is shorthand for AddRecipient with type "from".
func (b *Builder) AddFrom(messageID, participantID int64, displayName string) {
	b.AddRecipient(messageID, participantID, "from", displayName)
}

// AddTo is shorthand for AddRecipient with type "to".
func (b *Builder) AddTo(messageID, participantID int64, displayName string) {
	b.AddRecipient(messageID, participantID, "to", displayName)
}

// AddCc is shorthand for AddRecipient with type "cc".
func (b *Builder) AddCc(messageID, participantID int64, displayName string) {
	b.AddRecipient(messageID, participantID, "cc", displayName)
}

// AddConversationParticipant associates a participant with a conversation.
func (b *Builder) AddConversationParticipant(conversationID, participantID int64) {
	b.ConversationParticipants = append(b.ConversationParticipants, ConversationParticipantFixture{
		ConversationID: conversationID,
		ParticipantID:  participantID,
	})
}

// AddOwnerParticipant adds an owner_participants row: participantID resolves
// to a confirmed account identity for sourceID.
func (b *Builder) AddOwnerParticipant(sourceID, participantID int64) {
	b.ownerParticipants = append(b.ownerParticipants, OwnerParticipantFixture{
		SourceID: sourceID, ParticipantID: participantID,
	})
}

// LinkCluster adds participant_clusters rows mapping every given participant
// ID to the smallest ID among them (the canonical cluster ID), mirroring
// Store.ParticipantClusters. Requires at least two IDs.
func (b *Builder) LinkCluster(ids ...int64) {
	b.T.Helper()
	require.GreaterOrEqual(b.T, len(ids), 2, "LinkCluster: at least two participant IDs are required")
	canonical := slices.Min(ids)
	for _, id := range ids {
		b.participantClusters = append(b.participantClusters, ParticipantClusterFixture{
			ParticipantID: id, CanonicalID: canonical,
		})
	}
}

// AddParticipantIdentifier records explicit identity evidence for a participant.
func (b *Builder) AddParticipantIdentifier(participantID int64, identifierType, identifierValue, displayValue string, isPrimary bool) {
	b.participantIdentifiers = append(b.participantIdentifiers, ParticipantIdentifierFixture{
		ParticipantID: participantID, IdentifierType: identifierType,
		IdentifierValue: identifierValue, DisplayValue: displayValue, IsPrimary: isPrimary,
	})
}

// AddMessageLabel associates a message with a label.
func (b *Builder) AddMessageLabel(messageID, labelID int64) {
	b.msgLabels = append(b.msgLabels, MessageLabelFixture{
		MessageID: messageID, LabelID: labelID,
	})
}

// AddAttachment adds an attachment row and sets HasAttachments on the related message.
func (b *Builder) AddAttachment(messageID, size int64, filename string) {
	b.AddAttachmentWithMIME(b.nextAttID, messageID, size, filename, "application/octet-stream")
	b.nextAttID++
}

// AddAttachmentWithID adds an attachment with a chosen durable identity.
func (b *Builder) AddAttachmentWithID(id, messageID, size int64, filename string) {
	b.AddAttachmentWithMIME(id, messageID, size, filename, "application/octet-stream")
}

// AddAttachmentWithMIME adds an attachment with a chosen durable identity and MIME type.
func (b *Builder) AddAttachmentWithMIME(id, messageID, size int64, filename, mimeType string) {
	b.T.Helper()
	b.Attachments = append(b.Attachments, AttachmentFixture{
		ID: id, MessageID: messageID, Size: size, Filename: filename, MimeType: mimeType,
	})
	// Ensure the related message has HasAttachments set to true.
	for i := range b.Messages {
		if b.Messages[i].ID == messageID {
			b.Messages[i].HasAttachments = true
			b.Messages[i].AttachmentCount++
			return
		}
	}
	require.Failf(b.T, "AddAttachment: message not found",
		"message ID %d not found; add the message before attaching files", messageID)
}

// SetEmptyAttachments marks the attachments table as empty (schema only).
func (b *Builder) SetEmptyAttachments() {
	b.emptyAttachments = true
}

// SetLegacyRecipientSchema writes message_recipients without the
// email_address envelope column, modeling a pre-v17 cache.
func (b *Builder) SetLegacyRecipientSchema() {
	b.LegacyRecipientSchema = true
}

// ---------------------------------------------------------------------------
// SQL generation
// ---------------------------------------------------------------------------

func SQLStr(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// joinRows maps each item to a SQL row string and joins them with commas.
func joinRows[T any](items []T, format func(T) string) string {
	rows := make([]string, len(items))
	for i, item := range items {
		rows[i] = format(item)
	}
	return strings.Join(rows, ",\n")
}

// SQLValues returns the column values for one message fixture.
func (m MessageFixture) SQLValues() []string {
	deletedFromSourceAt := "NULL::TIMESTAMP"
	if m.DeletedFromSourceAt != nil {
		deletedFromSourceAt = fmt.Sprintf("TIMESTAMP '%s'", m.DeletedFromSourceAt.Format("2006-01-02 15:04:05"))
	} else if m.DeletedAt != nil {
		deletedFromSourceAt = fmt.Sprintf("TIMESTAMP '%s'", m.DeletedAt.Format("2006-01-02 15:04:05"))
	}
	senderID := "NULL::BIGINT"
	if m.SenderID != nil {
		senderID = fmt.Sprintf("%d::BIGINT", *m.SenderID)
	}
	ownerParticipantID := "NULL::BIGINT"
	if m.OwnerParticipantID != nil {
		ownerParticipantID = fmt.Sprintf("%d::BIGINT", *m.OwnerParticipantID)
	} else if m.IsFromMe && m.SenderID != nil {
		ownerParticipantID = senderID
	}
	msgType := m.ResolvedMessageType()
	listID := "NULL::VARCHAR"
	if m.ListID != nil {
		listID = SQLStr(*m.ListID)
	}
	return []string{
		fmt.Sprintf("%d::BIGINT", m.ID),
		fmt.Sprintf("%d::BIGINT", m.SourceID),
		SQLStr(m.SourceMessageID),
		fmt.Sprintf("%d::BIGINT", m.ConversationID),
		SQLStr(m.Subject),
		SQLStr(m.Snippet),
		fmt.Sprintf("TIMESTAMP '%s'", m.SentAt.Format("2006-01-02 15:04:05.999999")),
		fmt.Sprintf("%d::BIGINT", m.SizeEstimate),
		strconv.FormatBool(m.HasAttachments),
		strconv.FormatBool(m.HiddenTextPresent),
		strconv.Itoa(m.AttachmentCount),
		deletedFromSourceAt,
		senderID,
		ownerParticipantID,
		SQLStr(msgType),
		listID,
		strconv.FormatBool(m.IsFromMe),
		strconv.Itoa(m.Year),
		strconv.Itoa(m.Month),
	}
}

func (m MessageFixture) sqlValuesWithInternalDeletion() []string {
	internalDeletedAt := "NULL::TIMESTAMP"
	if m.InternalDeletedAt != nil {
		internalDeletedAt = fmt.Sprintf("TIMESTAMP '%s'", m.InternalDeletedAt.Format("2006-01-02 15:04:05"))
	}
	deletedFromSourceAt := "NULL::TIMESTAMP"
	if m.DeletedFromSourceAt != nil {
		deletedFromSourceAt = fmt.Sprintf("TIMESTAMP '%s'", m.DeletedFromSourceAt.Format("2006-01-02 15:04:05"))
	} else if m.DeletedAt != nil {
		deletedFromSourceAt = fmt.Sprintf("TIMESTAMP '%s'", m.DeletedAt.Format("2006-01-02 15:04:05"))
	}
	senderID := "NULL::BIGINT"
	if m.SenderID != nil {
		senderID = fmt.Sprintf("%d::BIGINT", *m.SenderID)
	}
	ownerParticipantID := "NULL::BIGINT"
	if m.OwnerParticipantID != nil {
		ownerParticipantID = fmt.Sprintf("%d::BIGINT", *m.OwnerParticipantID)
	} else if m.IsFromMe && m.SenderID != nil {
		ownerParticipantID = senderID
	}
	msgType := m.ResolvedMessageType()
	listID := "NULL::VARCHAR"
	if m.ListID != nil {
		listID = SQLStr(*m.ListID)
	}
	return []string{
		fmt.Sprintf("%d::BIGINT", m.ID),
		fmt.Sprintf("%d::BIGINT", m.SourceID),
		SQLStr(m.SourceMessageID),
		fmt.Sprintf("%d::BIGINT", m.ConversationID),
		SQLStr(m.Subject),
		SQLStr(m.Snippet),
		fmt.Sprintf("TIMESTAMP '%s'", m.SentAt.Format("2006-01-02 15:04:05.999999")),
		fmt.Sprintf("%d::BIGINT", m.SizeEstimate),
		strconv.FormatBool(m.HasAttachments),
		strconv.FormatBool(m.HiddenTextPresent),
		strconv.Itoa(m.AttachmentCount),
		internalDeletedAt,
		deletedFromSourceAt,
		senderID,
		ownerParticipantID,
		SQLStr(msgType),
		listID,
		strconv.FormatBool(m.IsFromMe),
		strconv.Itoa(m.Year),
		strconv.Itoa(m.Month),
	}
}

func (b *Builder) sourcesSQL() string {
	return joinRows(b.Sources, func(s SourceFixture) string {
		st := s.SourceType
		if st == "" {
			st = "gmail"
		}
		return fmt.Sprintf("(%d::BIGINT, %s, %s, %s)", s.ID, SQLStr(s.AccountEmail), SQLStr(st), SQLStr(s.DisplayName))
	})
}

func (b *Builder) participantsSQL() string {
	return joinRows(b.Participants, func(p ParticipantFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %s, %s, %s, %s)",
			p.ID, SQLStr(p.Email), SQLStr(p.Domain), SQLStr(p.DisplayName), SQLStr(p.PhoneNumber))
	})
}

func (b *Builder) participantIdentifiersSQL() string {
	return joinRows(b.participantIdentifiers, func(identifier ParticipantIdentifierFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %s, %s, %s, %v)", identifier.ParticipantID,
			SQLStr(identifier.IdentifierType), SQLStr(identifier.IdentifierValue),
			SQLStr(identifier.DisplayValue), identifier.IsPrimary)
	})
}

func (b *Builder) recipientsSQL() string {
	if b.LegacyRecipientSchema {
		return joinRows(b.Recipients, func(r RecipientFixture) string {
			return fmt.Sprintf("(%d::BIGINT, %d::BIGINT, %s, %s)",
				r.MessageID, r.ParticipantID, SQLStr(r.Type), SQLStr(r.DisplayName))
		})
	}
	return joinRows(b.Recipients, func(r RecipientFixture) string {
		// Mirror the exporter: envelope_address is the recorded header
		// address or NULL, and email_address resolves to the envelope when
		// present, else the participant's current address, else NULL.
		envelope := "NULL::VARCHAR"
		resolved := "NULL::VARCHAR"
		if r.EmailAddress != "" {
			envelope = SQLStr(r.EmailAddress)
			resolved = envelope
		} else if email := b.participantEmail(r.ParticipantID); email != "" {
			resolved = SQLStr(email)
		}
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT, %s, %s, %s, %s, %t)",
			r.MessageID, r.ParticipantID, SQLStr(r.Type), SQLStr(r.DisplayName),
			resolved, envelope, r.IsRelayed)
	})
}

// participantEmail returns the fixture participant's current email address,
// or an empty string when the participant is absent or carries none.
func (b *Builder) participantEmail(participantID int64) string {
	for _, p := range b.Participants {
		if p.ID == participantID {
			return p.Email
		}
	}
	return ""
}

func (b *Builder) labelsSQL() string {
	return joinRows(b.labels, func(l LabelFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %s)", l.ID, SQLStr(l.Name))
	})
}

func (b *Builder) messageLabelsSQL() string {
	return joinRows(b.msgLabels, func(ml MessageLabelFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT)", ml.MessageID, ml.LabelID)
	})
}

func (b *Builder) attachmentsSQL() string {
	return joinRows(b.Attachments, func(a AttachmentFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT, %d::BIGINT, %s, %s)",
			a.ID, a.MessageID, a.Size, SQLStr(a.Filename), SQLStr(a.MimeType))
	})
}

func (b *Builder) conversationsSQL() string {
	return joinRows(b.Conversations, func(c ConversationFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %s, %s, %s)",
			c.ID, SQLStr(c.SourceConversationID), SQLStr(c.Title), SQLStr(c.ConversationType))
	})
}

func (b *Builder) conversationParticipantsSQL() string {
	return joinRows(b.ConversationParticipants, func(cp ConversationParticipantFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT)", cp.ConversationID, cp.ParticipantID)
	})
}

func (b *Builder) ownerParticipantsSQL() string {
	return joinRows(b.ownerParticipants, func(op OwnerParticipantFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT)", op.SourceID, op.ParticipantID)
	})
}

func (b *Builder) participantClustersSQL() string {
	return joinRows(b.participantClusters, func(pc ParticipantClusterFixture) string {
		return fmt.Sprintf("(%d::BIGINT, %d::BIGINT)", pc.ParticipantID, pc.CanonicalID)
	})
}

// ---------------------------------------------------------------------------
// Build: generate Parquet files
// ---------------------------------------------------------------------------

// column definitions (coupled to SQL generation methods above).
const (
	MessagesCols               = "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, hidden_text_present, attachment_count, deleted_from_source_at, sender_id, owner_participant_id, message_type, list_id, is_from_me, year, month"
	messagesColsWithDeletedAt  = "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, hidden_text_present, attachment_count, deleted_at, deleted_from_source_at, sender_id, owner_participant_id, message_type, list_id, is_from_me, year, month"
	SourcesCols                = "id, account_email, source_type"
	sourcesColsWithDisplayName = "id, account_email, source_type, display_name"
	ParticipantsCols           = "id, email_address, domain, display_name, phone_number"
	participantIdentifiersCols = "participant_id, identifier_type, identifier_value, display_value, is_primary"
	MessageRecipientsCols      = "message_id, participant_id, recipient_type, display_name"
	// MessageRecipientsColsWithEnvelope adds the resolved recipient address
	// and the raw header address (cache schema v26). MessageRecipientsCols
	// stays for fixtures that model pre-v17 caches without either column.
	MessageRecipientsColsWithEnvelope = "message_id, participant_id, recipient_type, display_name, email_address, envelope_address, is_relayed"
	LabelsCols                        = "id, name"
	MessageLabelsCols                 = "message_id, label_id"
	AttachmentsCols                   = "attachment_id, message_id, size, filename, mime_type"
	ConversationsCols                 = "id, source_conversation_id, title, conversation_type"
	conversationParticipantsCols      = "conversation_id, participant_id"
	ownerParticipantsCols             = "source_id, participant_id"
	participantClustersCols           = "participant_id, canonical_id"
)

var (
	MessagesColumns              = strings.Split(MessagesCols, ", ")
	messagesColumnsWithDeletedAt = strings.Split(messagesColsWithDeletedAt, ", ")
)

func FormatMessageFixture(tb testing.TB, columns, values []string) string {
	tb.Helper()
	require.Lenf(tb, values, len(columns),
		"messages fixture has %d columns but %d values; update MessageFixture SQL generation",
		len(columns), len(values))
	return "(" + strings.Join(values, ", ") + ")"
}

// Build generates Parquet files from the accumulated data and returns the
// analytics directory path and a cleanup function.
func (b *Builder) Build() (string, func()) {
	b.T.Helper()

	pb := NewTableBuilder(b.T)
	pb.unsentMessages = b.UnsentMessages
	pb.meetingGroups = b.MeetingGroups
	pb.legacyRecipientSchema = b.LegacyRecipientSchema
	pb.RelationshipIndex = b.relationshipIndex
	b.AddMessageTables(pb)
	b.AddAuxiliaryTables(pb)
	b.AddAttachmentsTable(pb)

	return pb.Build()
}

// AddMessageTables partitions messages by year and adds each partition to the builder.
func (b *Builder) AddMessageTables(pb *TableBuilder) {
	if len(b.Messages) == 0 {
		pb.AddEmptyTable("messages", "messages/year=0", "empty.parquet", MessagesCols,
			FormatMessageFixture(b.T, MessagesColumns, MessageFixture{SentAt: time.Unix(0, 0).UTC(), MessageType: "email"}.SQLValues()))
		return
	}
	byYear := map[int][]MessageFixture{}
	for _, m := range b.Messages {
		byYear[m.Year] = append(byYear[m.Year], m)
	}
	for year, msgs := range byYear {
		cols := MessagesCols
		columns := MessagesColumns
		rowFormatter := func(message MessageFixture) string {
			return FormatMessageFixture(b.T, columns, message.SQLValues())
		}
		if slices.ContainsFunc(msgs, func(message MessageFixture) bool { return message.InternalDeletedAt != nil }) {
			cols = messagesColsWithDeletedAt
			columns = messagesColumnsWithDeletedAt
			rowFormatter = func(message MessageFixture) string {
				return FormatMessageFixture(b.T, columns, message.sqlValuesWithInternalDeletion())
			}
		}
		if slices.ContainsFunc(msgs, func(message MessageFixture) bool { return message.ArchiveOnly }) {
			baseFormatter := rowFormatter
			cols += ", archive_only"
			rowFormatter = func(message MessageFixture) string {
				return strings.TrimSuffix(baseFormatter(message), ")") + ", " + strconv.FormatBool(message.ArchiveOnly) + ")"
			}
		}
		rows := joinRows(msgs, rowFormatter)
		pb.AddTable("messages",
			fmt.Sprintf("messages/year=%d", year), "data.parquet",
			cols, rows)
	}
}

// recipientCols returns the message_recipients column list for this
// builder's schema mode.
func (b *Builder) recipientCols() string {
	if b.LegacyRecipientSchema {
		return MessageRecipientsCols
	}
	return MessageRecipientsColsWithEnvelope
}

// recipientDummyRow returns the schema-only dummy row matching recipientCols.
func (b *Builder) recipientDummyRow() string {
	if b.LegacyRecipientSchema {
		return "(0::BIGINT, 0::BIGINT, '', '')"
	}
	return "(0::BIGINT, 0::BIGINT, '', '', '', '', false)"
}

// AddAuxiliaryTables adds sources, participants, recipients, labels, message_labels, and conversations.
func (b *Builder) AddAuxiliaryTables(pb *TableBuilder) {
	auxTables := []struct {
		name, subdir, file, cols, dummy, sql string
		empty                                bool
	}{
		{"mailbox_state", "mailbox_state", "state.parquet", "message_id, inbox_state, read_state", "(0::BIGINT, 'unknown', 'unknown')", strings.Join(b.MailboxStates, ","), len(b.MailboxStates) == 0},
		{"sources", "sources", "sources.parquet", sourcesColsWithDisplayName, "(0::BIGINT, '', 'gmail', '')", b.sourcesSQL(), len(b.Sources) == 0},
		{parquetviews.DatasetPersonDisplayNames, parquetviews.DatasetPersonDisplayNames, "person_display_names.parquet", "participant_id, person_id, display_name", "(0::BIGINT, 0::BIGINT, NULL::VARCHAR)", strings.Join(b.PersonDisplayNames, ","), len(b.PersonDisplayNames) == 0},
		{"participants", "participants", "participants.parquet", ParticipantsCols, "(0::BIGINT, '', '', '', '')", b.participantsSQL(), len(b.Participants) == 0},
		{"participant_identifiers", "participant_identifiers", "participant_identifiers.parquet", participantIdentifiersCols, "(0::BIGINT, '', '', '', false)", b.participantIdentifiersSQL(), len(b.participantIdentifiers) == 0},
		{"message_recipients", "message_recipients", "message_recipients.parquet", b.recipientCols(), b.recipientDummyRow(), b.recipientsSQL(), len(b.Recipients) == 0},
		{"labels", "labels", "labels.parquet", LabelsCols, "(0::BIGINT, '')", b.labelsSQL(), len(b.labels) == 0},
		{"message_labels", "message_labels", "message_labels.parquet", MessageLabelsCols, "(0::BIGINT, 0::BIGINT)", b.messageLabelsSQL(), len(b.msgLabels) == 0},
		{"conversations", "conversations", "conversations.parquet", ConversationsCols, "(0::BIGINT, '', '', 'email')", b.conversationsSQL(), len(b.Conversations) == 0},
		{"conversation_participants", "conversation_participants", "conversation_participants.parquet", conversationParticipantsCols, "(0::BIGINT, 0::BIGINT)", b.conversationParticipantsSQL(), len(b.ConversationParticipants) == 0},
		{parquetviews.DatasetOwnerParticipants, parquetviews.DatasetOwnerParticipants, parquetviews.DatasetOwnerParticipants + ".parquet", ownerParticipantsCols, "(0::BIGINT, 0::BIGINT)", b.ownerParticipantsSQL(), len(b.ownerParticipants) == 0},
		{parquetviews.DatasetParticipantClusters, parquetviews.DatasetParticipantClusters, parquetviews.DatasetParticipantClusters + ".parquet", participantClustersCols, "(0::BIGINT, 0::BIGINT)", b.participantClustersSQL(), len(b.participantClusters) == 0},
	}
	for _, a := range auxTables {
		if a.empty {
			pb.AddEmptyTable(a.name, a.subdir, a.file, a.cols, a.dummy)
		} else {
			pb.AddTable(a.name, a.subdir, a.file, a.cols, a.sql)
		}
	}
}

// AddAttachmentsTable adds the attachments table to the builder.
func (b *Builder) AddAttachmentsTable(pb *TableBuilder) {
	if len(b.Attachments) > 0 && !b.emptyAttachments {
		pb.AddTable("attachments", "attachments", "attachments.parquet", AttachmentsCols, b.attachmentsSQL())
	} else {
		pb.AddEmptyTable("attachments", "attachments", "attachments.parquet", AttachmentsCols,
			"(0::BIGINT, 0::BIGINT, 0::BIGINT, '', '')")
	}
}

// ---------------------------------------------------------------------------
// Low-level Parquet builder (unchanged)
// ---------------------------------------------------------------------------

// parquetTable defines a table to be written as a Parquet file.
type parquetTable struct {
	name    string // e.g. "messages", "sources"
	subdir  string // subdirectory path relative to tmpDir, e.g. "messages/year=2024"
	file    string // filename, e.g. "data.parquet"
	columns string // column definition for the VALUES AS clause
	Values  string // SQL VALUES rows (without the outer VALUES keyword)
	empty   bool   // if true, write schema-only empty file using WHERE false
}

// TableBuilder creates a temp directory with Parquet test data files.
type TableBuilder struct {
	t                     testing.TB
	Tables                []parquetTable
	unsentMessages        string
	meetingGroups         string
	legacyRecipientSchema bool
	RelationshipIndex     bool
}

// Like dbtest.schemaTemplates and testutil.sqliteTemplate, retain templates in
// memory and give each test a copy. A mutex lets a later test retry if require
// calls Goexit during a build; sync.Once would leave the entry empty forever.
var parquetTemplates sync.Map

type parquetTemplate struct {
	mu      sync.Mutex
	files   fstest.MapFS
	derived identityindex.BuildResult
}

func (b *TableBuilder) contentKey() [sha256.Size]byte {
	tables := slices.Clone(b.Tables)
	slices.SortStableFunc(tables, func(a, b parquetTable) int {
		return strings.Compare(a.subdir+"/"+a.file, b.subdir+"/"+b.file)
	})
	h := sha256.New()
	for _, table := range tables {
		for _, field := range []string{table.name, table.subdir, table.file, table.columns, table.Values, strconv.FormatBool(table.empty)} {
			_, _ = fmt.Fprintf(h, "%d:%s", len(field), field)
		}
	}
	_, _ = fmt.Fprintf(h, "%d:%s:%t:%t", len(b.unsentMessages), b.unsentMessages, b.legacyRecipientSchema, b.RelationshipIndex)
	_, _ = fmt.Fprintf(h, "%d:%s", len(b.meetingGroups), b.meetingGroups)
	return [sha256.Size]byte(h.Sum(nil))
}

// NewTableBuilder creates a new builder for Parquet test fixtures.
func NewTableBuilder(tb testing.TB) *TableBuilder {
	tb.Helper()
	dbtest.SkipIfPostgres(tb, "Parquet fixtures run on DuckDB only")
	return &TableBuilder{t: tb}
}

// AddTable adds a table definition to be written as Parquet.
func (b *TableBuilder) AddTable(name, subdir, file, columns, values string) *TableBuilder {
	b.Tables = append(b.Tables, parquetTable{
		name:    name,
		subdir:  subdir,
		file:    file,
		columns: columns,
		Values:  values,
	})
	return b
}

// AddEmptyTable adds an empty table (schema only, no rows) to be written as Parquet.
func (b *TableBuilder) AddEmptyTable(name, subdir, file, columns, dummyValues string) *TableBuilder {
	b.Tables = append(b.Tables, parquetTable{
		name:    name,
		subdir:  subdir,
		file:    file,
		columns: columns,
		Values:  dummyValues,
		empty:   true,
	})
	return b
}

// Build creates the temp directory, writes all Parquet files, and returns the
// analytics directory path and a cleanup function.
func (b *TableBuilder) Build() (string, func()) {
	b.t.Helper()
	b.ensureConversationParticipantsTable()
	b.ensureMailboxStateTable()
	b.ensureParticipantIdentifiersTable()
	b.ensureOwnerParticipantsTable()
	b.ensureParticipantClustersTable()
	b.ensurePersonDisplayNamesTable()

	value, _ := parquetTemplates.LoadOrStore(b.contentKey(), &parquetTemplate{})
	template, ok := value.(*parquetTemplate)
	require.True(b.t, ok, "parquet template cache entry type")
	func() {
		template.mu.Lock()
		defer template.mu.Unlock()
		if template.files == nil {
			template.files, template.derived = b.buildTemplate()
		}
	}()

	tmpDir, err := os.MkdirTemp("", "msgvault-test-parquet-*")
	require.NoError(b.t, err, "create fixture copy directory")
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	require.NoError(b.t, os.CopyFS(tmpDir, template.files), "copy parquet template")
	derived := template.derived
	fingerprint, err := cachepub.CacheDatasetFingerprint(tmpDir)
	require.NoError(b.t, err, "fingerprint cache fixture")
	stateData, err := json.Marshal(cachepub.CacheSyncState{
		LastSyncAt:                          time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC),
		PublishedAt:                         time.Date(2026, 7, 15, 12, 1, 0, 0, time.UTC),
		SchemaVersion:                       cachepub.CacheSchemaVersion,
		DatasetFingerprint:                  fingerprint,
		ConversationParticipantsFingerprint: derived.ConversationParticipantsFingerprint,
		Stats:                               derived.Stats,
	})
	require.NoError(b.t, err, "marshal cache state")
	require.NoError(b.t, os.WriteFile(cachepub.CacheStatePath(tmpDir), stateData, 0o600),
		"write cache state")

	return tmpDir, cleanup
}

func (b *TableBuilder) buildTemplate() (fstest.MapFS, identityindex.BuildResult) {
	b.t.Helper()
	tmpDir := b.createTempDirs()
	defer func() { _ = os.RemoveAll(tmpDir) }()

	db, err := sql.Open("duckdb", fixtureDSN)
	require.NoError(b.t, err, "open duckdb")
	defer func() { _ = db.Close() }()
	b.writeParquetFiles(db, tmpDir)
	var legacyRecipients []byte
	var recipientPath string
	if b.legacyRecipientSchema {
		recipientPath = filepath.Join(tmpDir, "message_recipients", "message_recipients.parquet")
		legacyRecipients, err = os.ReadFile(recipientPath)
		require.NoError(b.t, err)
		currentPath := recipientPath + ".current"
		_, err = db.ExecContext(b.t.Context(), "COPY (SELECT *, NULL::VARCHAR AS email_address, NULL::VARCHAR AS envelope_address FROM read_parquet('"+EscapePath(recipientPath)+"')) TO '"+EscapePath(currentPath)+"' (FORMAT PARQUET)")
		require.NoError(b.t, err)
		require.NoError(b.t, atomicfile.Replace(currentPath, recipientPath))
	}
	var derived identityindex.BuildResult
	options := identityindex.BuildOptions{
		Mode:           identityindex.ModeFull,
		StagedBaseRoot: tmpDir,
		OutputRoot:     tmpDir,
		UnsentMessages: b.unsentMessages,
		MeetingGroups:  b.meetingGroups,
	}
	planOnce := duckdbutil.DB{DB: db}
	if b.RelationshipIndex {
		derived, err = identityindex.Build(b.t.Context(), planOnce, options)
	} else {
		err = identityindex.BuildActivity(b.t.Context(), planOnce, options)
		require.NoError(b.t, os.CopyFS(tmpDir, unreadableRelationshipIndex(b.t)), "add unreadable relationship index")
	}
	require.NoError(b.t, err, "derive identity fixture datasets")
	if b.legacyRecipientSchema {
		// #nosec G703 -- The file name is fixed inside this builder’s temporary directory.
		require.NoError(b.t, os.WriteFile(recipientPath, legacyRecipients, 0o600))
	}
	files := fstest.MapFS{}
	err = fs.WalkDir(os.DirFS(tmpDir), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if entry.IsDir() {
			files[path] = &fstest.MapFile{Mode: fs.ModeDir | 0o755}
			return nil
		}
		data, err := os.ReadFile(filepath.Join(tmpDir, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		files[path] = &fstest.MapFile{Data: data, Mode: 0o600}
		return nil
	})
	require.NoError(b.t, err, "read parquet template")
	return files, derived
}

var unreadableIndex struct {
	mu    sync.Mutex
	files fstest.MapFS
}

// fixtureDSN limits DuckDB to one thread. Fixtures hold a few rows, and more
// threads cost more to coordinate than they save.
const fixtureDSN = "?threads=1&async_threads=1"

// unreadableRelationshipIndex returns the datasets that BuildActivity leaves
// out. The engine needs the files and their schemas, so each keeps its Parquet
// footer, but its data is overwritten. A query that reads a row fails, which
// tells the test to call WithRelationshipIndex.
func unreadableRelationshipIndex(tb testing.TB) fstest.MapFS {
	tb.Helper()
	unreadableIndex.mu.Lock()
	defer unreadableIndex.mu.Unlock()
	if unreadableIndex.files != nil {
		return unreadableIndex.files
	}
	b := NewBuilder(tb).WithRelationshipIndex()
	b.AddMessage(MessageOpt{SourceID: b.AddSource("owner@example.test"), SentAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	dir, cleanup := b.Build()
	defer cleanup()

	db, err := sql.Open("duckdb", fixtureDSN)
	require.NoError(tb, err)
	defer func() { _ = db.Close() }()
	files := fstest.MapFS{}
	for _, dataset := range identityindex.RequiredDatasets {
		if dataset == identityindex.DatasetActivity {
			continue
		}
		path := filepath.Join(dir, dataset, "data.parquet")
		writeWidestRows(tb, db, EscapePath(path))
		data, err := os.ReadFile(path)
		require.NoError(tb, err)
		// The file ends with the footer, its length, and four magic bytes.
		footer := len(data) - 8 - int(binary.LittleEndian.Uint32(data[len(data)-8:]))
		for i := 4; i < footer; i++ {
			data[i] = 0xff
		}
		files[dataset+"/data.parquet"] = &fstest.MapFile{Data: data, Mode: 0o600}
	}
	unreadableIndex.files = files
	return files
}

// writeWidestRows replaces a Parquet file's rows with the lowest value, the
// highest value, and NULL for each column. DuckDB answers a filter from the
// column ranges in the footer when no row can match, so narrower ranges would
// let a query skip the unreadable data.
func writeWidestRows(tb testing.TB, db *sql.DB, path string) {
	tb.Helper()
	rows, err := db.QueryContext(tb.Context(), "SELECT * FROM read_parquet('"+path+"') LIMIT 0")
	require.NoError(tb, err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.ColumnTypes()
	require.NoError(tb, err)
	require.NoError(tb, rows.Err())
	var low, high, null []string
	for _, column := range columns {
		kind := column.DatabaseTypeName()
		least, most := "NULL", "NULL"
		switch kind {
		case "TINYINT", "SMALLINT", "INTEGER", "BIGINT", "HUGEINT", "UTINYINT", "USMALLINT", "UINTEGER", "UBIGINT":
			low := map[string]string{"TINYINT": "-128", "SMALLINT": "-32768", "INTEGER": "-2147483648", "BIGINT": "-9223372036854775808", "HUGEINT": "-9223372036854775808"}
			high := map[string]string{"TINYINT": "127", "SMALLINT": "32767", "INTEGER": "2147483647", "UTINYINT": "255", "USMALLINT": "65535", "UINTEGER": "4294967295", "UBIGINT": "18446744073709551615"}
			least, most = "0", "9223372036854775807"
			if value, ok := low[kind]; ok {
				least = value
			}
			if value, ok := high[kind]; ok {
				most = value
			}
		case "FLOAT", "DOUBLE":
			least, most = "'-inf'", "'inf'"
		case "BOOLEAN":
			least, most = "false", "true"
		case "VARCHAR":
			least, most = "''", "chr(1114111)"
		case "DATE", "TIMESTAMP", "TIMESTAMPTZ":
			least, most = "'0001-01-01'", "'9999-12-31'"
		default:
			// DuckDB keeps no usable range for nested columns.
			require.Regexp(tb, `\[\]$|^STRUCT|^MAP`, kind, "add the range of %s to writeWidestRows", kind)
		}
		cast := func(value string) string { return "(" + value + ")::" + kind + " AS " + column.Name() }
		low, high, null = append(low, cast(least)), append(high, cast(most)), append(null, cast("NULL"))
	}
	require.NoError(tb, rows.Close())
	_, err = db.ExecContext(tb.Context(), "COPY (SELECT "+strings.Join(low, ", ")+" UNION ALL SELECT "+
		strings.Join(high, ", ")+" UNION ALL SELECT "+strings.Join(null, ", ")+") TO '"+path+"' (FORMAT PARQUET)")
	require.NoError(tb, err)
}

func (b *TableBuilder) ensureParticipantIdentifiersTable() {
	for _, table := range b.Tables {
		if table.name == parquetviews.DatasetParticipantIdentifiers {
			return
		}
	}
	b.AddEmptyTable(parquetviews.DatasetParticipantIdentifiers, parquetviews.DatasetParticipantIdentifiers,
		parquetviews.DatasetParticipantIdentifiers+".parquet", participantIdentifiersCols,
		"(0::BIGINT, '', '', '', false)")
}

func (b *TableBuilder) ensurePersonDisplayNamesTable() {
	for _, table := range b.Tables {
		if table.name == parquetviews.DatasetPersonDisplayNames {
			return
		}
	}
	b.AddEmptyTable(parquetviews.DatasetPersonDisplayNames, parquetviews.DatasetPersonDisplayNames, "person_display_names.parquet",
		"participant_id, person_id, display_name", "(0::BIGINT, 0::BIGINT, NULL::VARCHAR)")
}

func (b *TableBuilder) ensureOwnerParticipantsTable() {
	for _, table := range b.Tables {
		if table.name == parquetviews.DatasetOwnerParticipants {
			return
		}
	}
	b.AddEmptyTable(parquetviews.DatasetOwnerParticipants, parquetviews.DatasetOwnerParticipants,
		parquetviews.DatasetOwnerParticipants+".parquet", ownerParticipantsCols, "(0::BIGINT, 0::BIGINT)")
}

func (b *TableBuilder) ensureParticipantClustersTable() {
	for _, table := range b.Tables {
		if table.name == parquetviews.DatasetParticipantClusters {
			return
		}
	}
	b.AddEmptyTable(parquetviews.DatasetParticipantClusters, parquetviews.DatasetParticipantClusters,
		parquetviews.DatasetParticipantClusters+".parquet", participantClustersCols, "(0::BIGINT, 0::BIGINT)")
}

func (b *TableBuilder) ensureConversationParticipantsTable() {
	for _, table := range b.Tables {
		if table.name == parquetviews.DatasetConversationParticipants {
			return
		}
	}
	b.AddEmptyTable(
		parquetviews.DatasetConversationParticipants,
		parquetviews.DatasetConversationParticipants,
		parquetviews.DatasetConversationParticipants+".parquet",
		conversationParticipantsCols,
		"(0::BIGINT, 0::BIGINT)",
	)
}

// createTempDirs creates the temp directory and all required subdirectories.
func (b *TableBuilder) createTempDirs() string {
	b.t.Helper()

	tmpDir, err := os.MkdirTemp("", "msgvault-test-parquet-*")
	require.NoError(b.t, err, "create temp dir")

	for _, tbl := range b.Tables {
		dir := filepath.Join(tmpDir, tbl.subdir)
		if err := os.MkdirAll(dir, 0755); err != nil {
			_ = os.RemoveAll(tmpDir)
			require.NoError(b.t, err, "create dir %s", dir)
		}
	}

	return tmpDir
}

// parquetTableFiles keeps the finished file of each distinct fixture table. Most
// archives differ in only a few tables, so the rest are written once.
var parquetTableFiles sync.Map

type parquetTableFile struct {
	mu       sync.Mutex
	contents []byte
}

type parquetTableKey struct {
	name, columns, values        string
	empty, legacyRecipientSchema bool
}

// writeParquetFiles writes all table data to Parquet files.
func (b *TableBuilder) writeParquetFiles(db *sql.DB, tmpDir string) {
	b.t.Helper()

	for _, tbl := range b.Tables {
		key := parquetTableKey{tbl.name, tbl.columns, tbl.Values, tbl.empty, b.legacyRecipientSchema}
		value, _ := parquetTableFiles.LoadOrStore(key, &parquetTableFile{})
		table, ok := value.(*parquetTableFile)
		require.True(b.t, ok, "parquet table cache entry type")
		file := filepath.Join(tmpDir, tbl.subdir, tbl.file)
		func() {
			table.mu.Lock()
			defer table.mu.Unlock()
			if table.contents == nil {
				table.contents = b.buildParquetTable(db, file, tbl)
			}
		}()
		require.NoError(b.t, os.WriteFile(file, table.contents, 0o600), "write parquet table %s", tbl.name)
	}
}

// buildParquetTable writes one table to file with DuckDB and returns its bytes.
func (b *TableBuilder) buildParquetTable(db *sql.DB, file string, tbl parquetTable) []byte {
	b.t.Helper()
	path := EscapePath(file)
	WriteTableParquet(b.t, db, path, tbl.columns, tbl.Values, tbl.empty)
	if tbl.name == "message_recipients" && tbl.columns == MessageRecipientsCols {
		// Every cache v36 shard has is_relayed. Only legacy Builder
		// fixtures omit the envelope columns.
		current := "SELECT *, false AS is_relayed"
		if !b.legacyRecipientSchema {
			current = "SELECT *, NULL::VARCHAR AS email_address, NULL::VARCHAR AS envelope_address, false AS is_relayed"
		}
		_, err := db.ExecContext(b.t.Context(), "COPY ("+current+" FROM read_parquet('"+path+"')) TO '"+path+".v36' (FORMAT PARQUET)")
		require.NoError(b.t, err)
		require.NoError(b.t, atomicfile.Replace(filepath.FromSlash(path+".v36"), filepath.FromSlash(path)))
	}
	contents, err := os.ReadFile(file)
	require.NoError(b.t, err, "read parquet table %s", tbl.name)
	return contents
}

// EscapePath normalizes a file path for use in DuckDB SQL strings.
func EscapePath(p string) string {
	return strings.ReplaceAll(filepath.ToSlash(p), "'", "''")
}

// WriteTableParquet writes a single table's data to a Parquet file using DuckDB.
func WriteTableParquet(tb testing.TB, db *sql.DB, path, columns, values string, empty bool) {
	tb.Helper()
	_, err := db.ExecContext(tb.Context(), "CREATE TABLE fixture_values AS SELECT * FROM (VALUES "+values+")")
	require.NoError(tb, err, "parse fixture values for %s", path)
	valueRows, err := db.QueryContext(tb.Context(), "SELECT * FROM fixture_values LIMIT 0")
	require.NoError(tb, err, "read fixture values for %s", path)
	defer func() { _ = valueRows.Close() }()
	valueColumns, err := valueRows.Columns()
	require.NoError(tb, err, "read fixture value arity for %s", path)
	require.NoError(tb, valueRows.Err(), "inspect fixture values for %s", path)
	expectedColumns := strings.Split(columns, ", ")
	require.Lenf(tb, valueColumns, len(expectedColumns),
		"fixture values for %s have %d columns but %d are declared; update its messages row",
		path, len(valueColumns), len(expectedColumns))

	whereClause := ""
	if empty {
		whereClause = "\n\t\t\t\tWHERE false"
	}
	projection := "*"
	if slices.Contains(expectedColumns, "source_message_id") && !slices.Contains(expectedColumns, "archive_only") {
		// Ordinary fixture messages belong to their current provider account.
		projection += ", false AS archive_only"
	}
	query := fmt.Sprintf(`
			COPY (
				SELECT %s FROM fixture_values AS t(%s)%s
			) TO '%s' (FORMAT PARQUET)
		`, projection, columns, whereClause, path)

	_, err = db.ExecContext(tb.Context(), query)
	require.NoError(tb, err, "create parquet %s", path)
	_, err = db.ExecContext(tb.Context(), "DROP TABLE fixture_values")
	require.NoError(tb, err, "drop fixture values for %s", path)
}

// Date creates a time.Time for the given month, day in 2024, UTC, zero time.
func Date(month, day int) time.Time {
	return time.Date(2024, time.Month(month), day, 0, 0, 0, 0, time.UTC)
}

func (b *TableBuilder) ensureMailboxStateTable() {
	for _, table := range b.Tables {
		if table.name == "mailbox_state" {
			return
		}
	}
	b.AddEmptyTable("mailbox_state", "mailbox_state", "state.parquet", "message_id, inbox_state, read_state", "(0::BIGINT, 'unknown', 'unknown')")
}
