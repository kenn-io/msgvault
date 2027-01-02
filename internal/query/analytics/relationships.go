package analytics

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"math/bits"
	"sort"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

const (
	defaultRelationshipsLimit = 100
	maxRelationshipsLimit     = 500
)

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
func (e *Engine) Relationships(ctx context.Context, request query.RelationshipsRequest) (*query.RelationshipsResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateRelationshipsRequest(request); err != nil {
		return nil, err
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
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
	explore, err := e.expandParticipantFilterClusters(ctx, query.ExploreRequest{Context: request.Context})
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

	response := &query.RelationshipsResponse{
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
func (e *Engine) queryRelationshipCandidates(
	ctx context.Context,
	explore query.ExploreRequest,
	showAll bool,
	now time.Time,
	offset, limit int,
	allRows bool,
) ([]query.RelationshipRow, int64, error) {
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

	rows, err := e.DB().QueryContext(ctx, queryText, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("query indexed relationships: %w", err)
	}
	defer func() { _ = rows.Close() }()

	candidates := make([]query.RelationshipRow, 0)
	for rows.Next() {
		var row query.RelationshipRow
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
		row.Score = query.RelationshipScore(row.Signals)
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
		return []query.RelationshipRow{}, totalCount, nil
	}
	end := min(offset+limit, len(candidates))
	page := append([]query.RelationshipRow(nil), candidates[offset:end]...)
	return page, totalCount, nil
}

func relationshipRowBefore(left, right query.RelationshipRow) bool {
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

func (e *Engine) relationshipPeopleFromSQL(join, relationships string) string {
	people := parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetPeople))
	return `FROM read_parquet('` + people + `', hive_partitioning=false) p
` + join + ` ` + relationships + ` r USING (canonical_id)
WHERE NOT p.is_owner`
}

func (e *Engine) relationshipDailySQL() string {
	return "read_parquet('" + parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetRelationshipDaily)) + "', hive_partitioning=false)"
}

func (e *Engine) buildRelationshipRollupSQL(now time.Time) (string, []any) {
	queryText := `
WITH request_clock AS (
	SELECT ?::DOUBLE AS decay_rate, CAST(? AS DATE) AS request_date
), indexed_relationships AS (
	SELECT d.canonical_id,
	       sum(d.sent_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))) ORDER BY d.event_date)::DOUBLE
	           AS sent_decayed,
	       sum(d.sent_units)::BIGINT AS sent_count,
	       sum(d.received_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))) ORDER BY d.event_date)::DOUBLE
	           AS received_decayed,
	       sum(d.meeting_units * exp(-c.decay_rate * greatest(
	           0, date_diff('day', d.event_date, c.request_date))) ORDER BY d.event_date)::DOUBLE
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
		query.DuckDBDateParam(now),
	}
}

func (e *Engine) buildFilteredRelationshipsSQL(
	ctx context.Context,
	explore query.ExploreRequest,
	now time.Time,
) (string, []any, error) {
	logicalSQL, args, err := e.buildIdentityLogicalSQL(ctx, explore, "")
	if err != nil {
		return "", nil, err
	}
	directory := parquetviews.QuotePath(
		e.ParquetPath(identityindex.DatasetPeople),
	)
	queryText := logicalSQL + `,
meeting_owners AS (
	` + identityindex.MeetingOwnerGroupsSQL("(SELECT entry_num AS message_id FROM logical_people WHERE NOT is_owner AND message_type = 'meeting_transcript')", "relationship_activity_expanded", "read_parquet('"+parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetMeetingGroups))+"', hive_partitioning=false)") + `
), relationship_ranked AS (
	SELECT p.*, ` + identityindex.MeetingCopyRank("p.canonical_id", "p.entry_num", "p.message_type", "p.occurred_at") + ` AS meeting_rank
	FROM logical_people p
	LEFT JOIN read_parquet('` + parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetMeetingGroups)) + `', hive_partitioning=false) g ON g.message_id = p.entry_num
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
	       sum(sent_units * decay ORDER BY occurred_at, entry_num)::DOUBLE AS sent_decayed,
	       sum(sent_units)::BIGINT AS sent_count,
	       sum(received_units * decay ORDER BY occurred_at, entry_num)::DOUBLE AS received_decayed,
	       sum(meeting_units * decay ORDER BY occurred_at, entry_num)::DOUBLE AS meetings_decayed,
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
JOIN read_parquet('` + directory + `', hive_partitioning=false) d USING (canonical_id)`
	args = append(args,
		identityindex.RelationshipDecayRate,
		query.DuckDBDateParam(now),
	)
	return queryText, args, nil
}

func validateRelationshipsRequest(request query.RelationshipsRequest) error {
	if request.Offset < 0 || request.Limit < 0 || request.Limit > maxRelationshipsLimit {
		return fmt.Errorf("%w: relationships page is outside the supported range", query.ErrInvalidExploreRequest)
	}
	if request.Context.Deletion != query.DeletionAny && request.Context.Deletion != query.DeletionActive && request.Context.Deletion != query.DeletionDeleted {
		return fmt.Errorf("%w: unknown deletion filter %q", query.ErrInvalidExploreRequest, request.Context.Deletion)
	}
	return nil
}
