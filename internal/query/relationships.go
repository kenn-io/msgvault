package query

import (
	"context"
	"math"
	"time"
)

const (
	RelationshipWeightSent     = 2.0
	relationshipWeightMeetings = 3.0
	relationshipWeightReceived = 1.0
	relationshipBreadthStep    = 0.25
)

// RelationshipSignals holds the decayed interaction sums and raw counts that
// feed RelationshipScore. Decay is applied in SQL (see (*DuckDBEngine).
// Relationships), not here.
type RelationshipSignals struct {
	SentToThem        float64   `json:"sent_to_them"`
	ReceivedFromThem  float64   `json:"received_from_them"`
	MeetingsTogether  float64   `json:"meetings_together"`
	SentCount         int64     `json:"sent_count"`
	MeetingCount      int64     `json:"meeting_count"`
	Modalities        int       `json:"modalities"`
	LastInteractionAt time.Time `json:"last_interaction_at"`
}

// RelationshipScore applies the spec's weights, decay having been applied in
// SQL: score = (2.0*sent + 3.0*meetings + 1.0*ln(1+received)) * (1 + 0.25*(modalities-1)).
//
// The received term is log-compressed (ln(1+received_decayed), via
// math.Log1p) while sent and meetings stay linear. On real archives, inbound
// volume (mailing lists, CI/notification bots, co-workers whose tickets you
// merely receive) grows far faster than genuine reciprocal contact, so a
// linear received term let high-volume one-way senders outrank people with
// real back-and-forth or shared meetings. Log-compression keeps received
// mail a positive signal without letting its raw volume dominate the score.
// received_from_them in RelationshipSignals and the API response still
// reports the raw (pre-log) decayed value — only this score composition
// changes.
func RelationshipScore(s RelationshipSignals) float64 {
	base := RelationshipWeightSent*s.SentToThem +
		relationshipWeightMeetings*s.MeetingsTogether +
		relationshipWeightReceived*math.Log1p(s.ReceivedFromThem)
	breadth := 1.0
	if s.Modalities > 1 {
		breadth = 1.0 + relationshipBreadthStep*float64(s.Modalities-1)
	}
	return base * breadth
}

// RelationshipRow is one ranked counterpart: a canonical identity cluster
// scored against the archive owner's interactions with it.
type RelationshipRow struct {
	CanonicalID        int64                `json:"canonical_id"`
	DisplayLabel       string               `json:"display_label"`
	MemberIDs          []int64              `json:"member_ids"`
	Score              float64              `json:"score"`
	Signals            RelationshipSignals  `json:"signals"`
	LastAt             time.Time            `json:"last_at"`
	PersonID           *int64               `json:"person_id,omitempty"`
	Cadence            *RelationshipCadence `json:"cadence,omitempty"`
	LastContactChannel string               `json:"last_contact_channel,omitempty"`
	// SharedProfile marks a row whose saved person also covers another row.
	SharedProfile bool `json:"shared_profile,omitempty"`
}

// RelationshipCadence is the additive, non-sensitive keep-in-touch context
// attached by the API Store join. It mirrors the DirectoryCadence wire shape
// without making the analytical query engine depend on the durable-person
// Store package.
type RelationshipCadence struct {
	FrequencyDays *int64     `json:"frequency_days,omitempty"`
	List          string     `json:"list,omitempty"`
	DueAt         *time.Time `json:"due_at,omitempty"`
	Status        string     `json:"status"`
	DaysOverdue   *int       `json:"days_overdue,omitempty"`
	Stale         bool       `json:"stale"`
}

// RelationshipsRequest scopes and pages a relationship ranking query. Now is
// injected so decay is deterministic in tests; if left zero, the engine
// defaults it to time.Now().UTC() (API callers always set it explicitly so
// results are reproducible across a paginated request).
type RelationshipsRequest struct {
	Context Context
	ShowAll bool
	// AllRows returns the complete ordered ranking for callers that must join
	// local metadata before applying their own filter and page boundary.
	AllRows bool
	Limit   int
	Offset  int
	Now     time.Time
}

// RelationshipsResponse is the ranked page plus the cache/identity revisions
// it was computed against, for cursor-drift detection.
type RelationshipsResponse struct {
	Rows             []RelationshipRow
	TotalCount       int64
	CacheRevision    string
	IdentityRevision int64
}

// RelationshipAnalyzer is separate from Engine so relationship ranking can
// only be served from a committed canonical cache snapshot with resolved
// identity clusters.
type RelationshipAnalyzer interface {
	Relationships(ctx context.Context, request RelationshipsRequest) (*RelationshipsResponse, error)

	// RelationshipTimeline returns one counterpart's interactions as a
	// modality-neutral timeline, with chat messages bucketed into local-day
	// bursts. See relationship_timeline.go.
	RelationshipTimeline(ctx context.Context, request RelationshipTimelineRequest) (*RelationshipTimelineResponse, error)

	// ResolveCanonicalParticipant maps any participant ID to its canonical
	// identity cluster ID (itself, if it belongs to no recorded cluster),
	// via the committed participant_clusters dataset. Callers (e.g. the
	// relationship timeline route) use this to accept any member ID in a
	// URL path while scoping queries by the single canonical ID.
	ResolveCanonicalParticipant(ctx context.Context, participantID int64) (int64, error)
}
