package query

import (
	"time"

	"go.kenn.io/msgvault/internal/personscope"
)

// FileMIMEFamily is a stable, presentation-oriented MIME grouping.
type FileMIMEFamily string

const (
	FileMIMEImage    FileMIMEFamily = "image"
	FileMIMEPDF      FileMIMEFamily = "pdf"
	FileMIMEAudio    FileMIMEFamily = "audio"
	FileMIMEVideo    FileMIMEFamily = "video"
	FileMIMEText     FileMIMEFamily = "text"
	FileMIMEDocument FileMIMEFamily = "document"
	FileMIMEArchive  FileMIMEFamily = "archive"
	FileMIMEOther    FileMIMEFamily = "other"
)

// PersonFileDirection selects how an attachment's owning message relates to
// the requested person. A person search may select several directions; the
// resulting population is their union.
type PersonFileDirection = personscope.Direction

const (
	PersonFileFromPerson = personscope.FromPerson
	PersonFileToPerson   = personscope.ToPerson
	PersonFileGroup      = personscope.Group
)

// PersonFileRole is the exact message edge that matched a member of the
// requested person's identity cluster.
type PersonFileRole = personscope.Role

const (
	PersonFileRoleFrom               = personscope.RoleFrom
	PersonFileRoleTo                 = personscope.RoleTo
	PersonFileRoleCC                 = personscope.RoleCC
	PersonFileRoleBCC                = personscope.RoleBCC
	PersonFileRoleConversationMember = personscope.RoleConversationMember
)

// PersonFileScope is an internal, already-resolved person constraint. The API
// supplies every current member of the identity cluster so linking or
// splitting identities changes membership without moving attachment rows.
type PersonFileScope = personscope.Scope

// PersonFileProvenance retains all matched cluster members and exact roles on
// an attachment's owning message. Keep this as a named public shape so the
// generated client contract remains stable while the shared resolver types
// stay internal to the retrieval lanes.
type PersonFileProvenance struct {
	ParticipantIDs []int64               `json:"participant_ids"`
	Roles          []PersonFileRole      `json:"roles" enum:"from,to,cc,bcc,conversation_member"`
	Directions     []PersonFileDirection `json:"directions" enum:"from_person,to_person,group"`
}

type FileSearchRequest struct {
	Explore       ExploreRequest   `json:"explore"`
	FilenameQuery string           `json:"filename_query,omitempty"`
	MIMEFamilies  []FileMIMEFamily `json:"mime_families,omitempty"`
	AttachmentIDs []int64          `json:"attachment_ids,omitempty"`
	Sort          SortSpec         `json:"sort"`
	Page          PageSpec         `json:"page"`
	Person        *PersonFileScope `json:"-"`
}

type FileGroupRequest struct {
	Explore       ExploreRequest   `json:"explore"`
	FilenameQuery string           `json:"filename_query,omitempty"`
	MIMEFamilies  []FileMIMEFamily `json:"mime_families,omitempty"`
	Dimension     string           `json:"dimension"`
	Sort          SortSpec         `json:"sort"`
	Page          PageSpec         `json:"page"`
}

type FileRow struct {
	SenderLabel        string                `json:"sender_label,omitempty"`
	ID                 int64                 `json:"id"`
	Key                string                `json:"key"`
	EntryKey           string                `json:"entry_key"`
	MessageID          int64                 `json:"message_id"`
	ConversationID     int64                 `json:"conversation_id"`
	OccurredAt         time.Time             `json:"occurred_at"`
	SourceID           int64                 `json:"source_id"`
	SourceType         string                `json:"source_type"`
	SourceIdentifier   string                `json:"source_identifier"`
	ContainingTitle    string                `json:"containing_title"`
	Filename           string                `json:"filename"`
	MimeType           string                `json:"mime_type"`
	MIMEFamily         FileMIMEFamily        `json:"mime_family"`
	Size               int64                 `json:"size_bytes"`
	ParticipantIDs     []int64               `json:"participant_ids,omitempty"`
	ParticipantLabels  []string              `json:"participant_labels,omitempty"`
	ParticipantDomains []string              `json:"participant_domains,omitempty"`
	PersonProvenance   *PersonFileProvenance `json:"person_provenance,omitzero" nullable:"false"`
}

type FileSearchResponse struct {
	Files            []FileRow        `json:"files"`
	TotalCount       int64            `json:"total_count"`
	CacheRevision    string           `json:"cache_revision"`
	SearchProvenance SearchProvenance `json:"search_provenance"`
}
