package query

import (
	"time"
)

// TimelineRow is one entry in a relationship timeline: either a single
// message (email, event, meeting) or a chat_burst summarizing every chat
// message one counterpart's cluster exchanged with the owner on a single
// local day in one (source, conversation).
//
// FirstAt is only meaningful for chat_burst rows (the earliest message in
// the burst); for single-message rows it equals OccurredAt.
type TimelineRow struct {
	Key        string    `json:"key"`  // message:<id> | burst:<source>:<conversation>:<yyyy-mm-dd>
	Kind       string    `json:"kind"` // email | event | meeting | item | chat_burst
	Title      string    `json:"title"`
	Preview    string    `json:"preview"`
	OccurredAt time.Time `json:"occurred_at"` // burst: latest message time
	// FirstAt's omitempty never actually omits (time.Time is a struct, not a
	// pointer) — kept anyway to match the task's binding contract verbatim.
	FirstAt         time.Time `json:"first_at,omitempty"` //nolint:modernize // see comment above
	MessageCount    int64     `json:"message_count"`
	SourceID        int64     `json:"source_id"`
	ConversationID  *int64    `json:"conversation_id,omitzero" nullable:"false"`
	AnchorMessageID *int64    `json:"anchor_message_id,omitzero" nullable:"false"`
	HasAttachments  bool      `json:"has_attachments"`
}

// RelationshipTimelineRequest scopes and pages one counterpart's timeline.
// CanonicalID must already be resolved (see ResolveCanonicalParticipant);
// the query matches it against relationship_activity's alias-merged
// canonical_id, so no cluster member's alias messages are missed.
type RelationshipTimelineRequest struct {
	CanonicalID int64
	Timezone    string // validated IANA name; "" = UTC
	Context     Context
	Limit       int
	Offset      int
}

// RelationshipTimelineResponse is the ranked page plus the cache/identity
// revisions it was computed against, for cursor-drift detection.
type RelationshipTimelineResponse struct {
	Rows             []TimelineRow
	TotalCount       int64
	CacheRevision    string
	IdentityRevision int64
}
