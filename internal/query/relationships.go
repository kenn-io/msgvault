package query

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math"
	"math/bits"
	"sort"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

const (
	relationshipWeightSent     = 2.0
	relationshipWeightMeetings = 3.0
	relationshipWeightReceived = 1.0
	relationshipBreadthStep    = 0.25
)

const (
	defaultRelationshipsLimit = 100
	maxRelationshipsLimit     = 500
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
	base := relationshipWeightSent*s.SentToThem +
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

// Relationships ranks every non-owner canonical identity the archive owner
// has interacted with, by a reciprocity-weighted, time-decayed score. Owner
// clusters are excluded (you don't rank yourself); by default only
// counterparts with at least one sent message or one shared meeting are
// returned (the reciprocity gate), filtering out inbound-only newsletters.
//
// Unfiltered requests decay compact daily signals at request time. Filtered
// requests retain exact logical-entry semantics by reducing the narrow
// canonical activity dataset; neither path reconstructs the legacy wide
// analytical entry graph.
func (e *DuckDBEngine) Relationships(ctx context.Context, request RelationshipsRequest) (*RelationshipsResponse, error) {
	if e.analyticsDir == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateRelationshipsRequest(request); err != nil {
		return nil, err
	}
	release, err := e.acquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.analyticsDir)
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}

	now := request.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	// Widen any participant filter across its whole identity cluster before
	// rendering conditions, so ranking a canonical person credits activity
	// recorded under a linked alias — matching Explore/Files.
	explore, err := e.expandParticipantFilterClusters(ctx, ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	limit := request.Limit
	if limit == 0 {
		limit = defaultRelationshipsLimit
	}
	page, totalCount, err := e.queryRelationshipCandidates(
		ctx,
		explore,
		request.ShowAll,
		now.UTC(),
		request.Offset,
		limit,
		request.AllRows,
	)
	if err != nil {
		return nil, err
	}

	response := &RelationshipsResponse{
		Rows:             page,
		TotalCount:       totalCount,
		CacheRevision:    state.Revision(),
		IdentityRevision: state.IdentityRevision,
	}
	return response, nil
}

// queryRelationshipCandidates runs either the compact rollup query or the
// narrow filtered reduction, then applies the shared gate, score, and total
// ordering in Go.
func (e *DuckDBEngine) queryRelationshipCandidates(
	ctx context.Context,
	explore ExploreRequest,
	showAll bool,
	now time.Time,
	offset, limit int,
	allRows bool,
) ([]RelationshipRow, int64, error) {
	var queryText string
	var queryArgs []any
	var err error
	if identityRequestIsUnfiltered(explore) {
		queryText, queryArgs = e.buildRelationshipRollupSQL(now)
	} else {
		queryText, queryArgs, err = e.buildFilteredRelationshipsSQL(ctx, explore, now)
		if err != nil {
			return nil, 0, err
		}
	}

	rows, err := e.db.QueryContext(ctx, queryText, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query indexed relationships: %w", err)
	}
	defer func() { _ = rows.Close() }()

	candidates := make([]RelationshipRow, 0)
	for rows.Next() {
		var row RelationshipRow
		var memberIDsJSON string
		var modalityMask uint8
		if err := rows.Scan(
			&row.CanonicalID, &row.DisplayLabel, &memberIDsJSON,
			&row.Signals.SentToThem, &row.Signals.SentCount,
			&row.Signals.ReceivedFromThem, &row.Signals.MeetingsTogether, &row.Signals.MeetingCount,
			&modalityMask, &row.LastAt,
		); err != nil {
			return nil, 0, fmt.Errorf("scan indexed relationship: %w", err)
		}
		if err := json.Unmarshal([]byte(memberIDsJSON), &row.MemberIDs); err != nil {
			return nil, 0, fmt.Errorf("decode relationship member IDs: %w", err)
		}
		row.Signals.Modalities = modalitiesFromMask(modalityMask)
		row.Signals.LastInteractionAt = row.LastAt
		row.Score = RelationshipScore(row.Signals)
		if !showAll && row.Signals.SentCount < 1 && row.Signals.MeetingCount < 1 {
			continue
		}
		candidates = append(candidates, row)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate indexed relationships: %w", err)
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return relationshipRowBefore(candidates[i], candidates[j])
	})
	totalCount := int64(len(candidates))
	if allRows {
		return candidates, totalCount, nil
	}
	if offset >= len(candidates) {
		return []RelationshipRow{}, totalCount, nil
	}
	end := min(offset+limit, len(candidates))
	page := append([]RelationshipRow(nil), candidates[offset:end]...)
	return page, totalCount, nil
}

func relationshipRowBefore(left, right RelationshipRow) bool {
	if left.Score != right.Score {
		return left.Score > right.Score
	}
	if !left.LastAt.Equal(right.LastAt) {
		return left.LastAt.After(right.LastAt)
	}
	if left.DisplayLabel != right.DisplayLabel {
		return left.DisplayLabel < right.DisplayLabel
	}
	// CanonicalID is the unique final tie-breaker: without it, rows with
	// identical score, timestamp, and label can duplicate or disappear across
	// offset-based pages when the database changes its physical scan order.
	return left.CanonicalID < right.CanonicalID
}

func modalitiesFromMask(mask uint8) int {
	return bits.OnesCount8(mask & (identityindex.ModalityEmail |
		identityindex.ModalityChat | identityindex.ModalityMeeting))
}

func (e *DuckDBEngine) relationshipPeopleFromSQL(join, relationships string) string {
	people := parquetviews.QuotePath(e.parquetPath(identityindex.DatasetPeople))
	return `FROM read_parquet('` + people + `') p
` + join + ` ` + relationships + ` r USING (canonical_id)
WHERE NOT p.is_owner`
}

func (e *DuckDBEngine) relationshipDailySQL() string {
	return "read_parquet('" + parquetviews.QuotePath(e.parquetPath(identityindex.DatasetRelationshipDaily)) + "')"
}

func (e *DuckDBEngine) buildRelationshipRollupSQL(now time.Time) (string, []any) {
	queryText := `
WITH request_clock AS (
	SELECT ?::DOUBLE AS decay_rate, CAST(? AS DATE) AS request_date
), indexed_relationships AS (
	SELECT d.canonical_id,
	       sum(d.sent_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))))::DOUBLE
	           AS sent_decayed,
	       sum(d.sent_units)::BIGINT AS sent_count,
	       sum(d.received_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))))::DOUBLE
	           AS received_decayed,
	       sum(d.meeting_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))))::DOUBLE
	           AS meetings_decayed,
	       sum(d.meeting_units)::BIGINT AS meeting_count,
	       bit_or(d.modality_mask)::UTINYINT AS modality_mask,
	       max(d.last_at)::TIMESTAMP AS last_at
	FROM ` + e.relationshipDailySQL() + ` d
	CROSS JOIN request_clock c
	GROUP BY d.canonical_id
)
SELECT r.canonical_id,
       p.display_label,
       CAST(to_json(p.member_ids) AS VARCHAR) AS member_ids,
       r.sent_decayed,
       r.sent_count,
       r.received_decayed,
       r.meetings_decayed,
       r.meeting_count,
       r.modality_mask,
       r.last_at
` + e.relationshipPeopleFromSQL("JOIN", "indexed_relationships")
	return queryText, []any{
		identityindex.RelationshipDecayRate,
		duckDBDateParam(now),
	}
}

func (e *DuckDBEngine) buildFilteredRelationshipsSQL(
	ctx context.Context,
	explore ExploreRequest,
	now time.Time,
) (string, []any, error) {
	logicalSQL, args, err := e.buildIdentityLogicalSQL(ctx, explore, "")
	if err != nil {
		return "", nil, err
	}
	directory := parquetviews.QuotePath(
		e.parquetPath(identityindex.DatasetPeople),
	)
	queryText := logicalSQL + `,
meeting_owners AS (
	` + identityindex.MeetingOwnerGroupsSQL("(SELECT entry_num AS message_id FROM logical_people WHERE NOT is_owner AND message_type = 'meeting_transcript')", "relationship_activity_expanded", "read_parquet('"+parquetviews.QuotePath(e.parquetPath(identityindex.DatasetMeetingGroups))+"')") + `
), relationship_ranked AS (
	SELECT p.*, ` + identityindex.MeetingCopyRank("p.canonical_id", "p.entry_num", "p.message_type", "p.occurred_at") + ` AS meeting_rank
	FROM logical_people p
	LEFT JOIN read_parquet('` + parquetviews.QuotePath(e.parquetPath(identityindex.DatasetMeetingGroups)) + `') g ON g.message_id = p.entry_num
	WHERE NOT p.is_owner AND (p.entry_kind NOT IN ('event','meeting')
	    OR (p.message_type = 'meeting_transcript'
	        AND EXISTS (SELECT 1 FROM meeting_owners o WHERE o.meeting_group = coalesce(g.group_id, p.entry_num)))
	    OR (p.message_type <> 'meeting_transcript' AND p.with_owner))
), dated_interactions AS (
	SELECT *, ` + identityindex.DistinctDirectionTimes + ` AS credit_at
	FROM relationship_ranked
), relationship_interactions AS (
	SELECT p.*,
	       CASE WHEN p.sent_at = p.credit_at
	                 AND p.entry_kind IN ('email','conversation','item')
	            THEN 1::BIGINT ELSE 0::BIGINT END AS sent_units,
	       CASE WHEN p.received_at = p.credit_at
	                 AND (p.entry_kind = 'conversation'
	                      OR (p.entry_kind IN ('email','item') AND p.is_author))
	            THEN 1::BIGINT ELSE 0::BIGINT END AS received_units,
	       CASE WHEN p.entry_kind IN ('event','meeting') AND p.meeting_rank = 1
	            THEN 1::BIGINT ELSE 0::BIGINT END AS meeting_units,
	       CASE
	           WHEN p.entry_kind IN ('event','meeting') AND p.meeting_rank = 1
	               THEN ` + strconv.FormatUint(uint64(identityindex.ModalityMeeting), 10) + `::UTINYINT
	           WHEN p.entry_kind = 'conversation'
	               THEN ` + strconv.FormatUint(uint64(identityindex.ModalityChat), 10) + `::UTINYINT
	           WHEN p.entry_kind IN ('email','item')
	               THEN ` + strconv.FormatUint(uint64(identityindex.ModalityEmail), 10) + `::UTINYINT
	           ELSE 0::UTINYINT
	       END AS modality_mask,
	       exp(-? * greatest(
	           0, date_diff('day', p.credit_at, CAST(? AS TIMESTAMP)))) AS decay
	FROM dated_interactions p
	WHERE p.entry_kind NOT IN ('event','meeting') OR p.meeting_rank = 1
), aggregated AS (
	SELECT canonical_id,
	       sum(sent_units * decay)::DOUBLE AS sent_decayed,
	       sum(sent_units)::BIGINT AS sent_count,
	       sum(received_units * decay)::DOUBLE AS received_decayed,
	       sum(meeting_units * decay)::DOUBLE AS meetings_decayed,
	       sum(meeting_units)::BIGINT AS meeting_count,
	       bit_or(modality_mask)::UTINYINT AS modality_mask,
	       max(occurred_at)::TIMESTAMP AS last_at
	FROM relationship_interactions
	GROUP BY canonical_id
)
SELECT a.canonical_id,
       d.display_label,
       CAST(to_json(d.member_ids) AS VARCHAR) AS member_ids,
       a.sent_decayed,
       a.sent_count,
       a.received_decayed,
       a.meetings_decayed,
       a.meeting_count,
       a.modality_mask,
       a.last_at
FROM aggregated a
JOIN read_parquet('` + directory + `') d USING (canonical_id)`
	args = append(args,
		identityindex.RelationshipDecayRate,
		duckDBDateParam(now),
	)
	return queryText, args, nil
}

func validateRelationshipsRequest(request RelationshipsRequest) error {
	if request.Offset < 0 || request.Limit < 0 || request.Limit > maxRelationshipsLimit {
		return fmt.Errorf("%w: relationships page is outside the supported range", ErrInvalidExploreRequest)
	}
	if request.Context.Deletion != DeletionAny && request.Context.Deletion != DeletionActive && request.Context.Deletion != DeletionDeleted {
		return fmt.Errorf("%w: unknown deletion filter %q", ErrInvalidExploreRequest, request.Context.Deletion)
	}
	return nil
}
