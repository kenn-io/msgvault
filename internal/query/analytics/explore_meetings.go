package analytics

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

// ResolveExploreMeetings resolves an Explore selection against one committed
// Parquet cache snapshot. It uses the same logical-entry and cluster expansion
// path as ExploreSelectionStats, while projecting only counts and meeting IDs.
func (e *Engine) ResolveExploreMeetings(
	ctx context.Context, request query.ExploreSelectionRequest, limit int,
) (*query.ExploreMeetingSelection, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if limit < 1 {
		return nil, fmt.Errorf("%w: meeting selection limit must be positive", query.ErrInvalidExploreRequest)
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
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
	explore, err := e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}
	conditions, args := e.exploreConditions(explore)
	selection, selectionArgs := exploreSelectionWhere(request)
	args = append(args, selectionArgs...)
	args = append(args, limit+1)

	rows, err := e.DB().QueryContext(ctx, buildExploreLogicalSQLNoLists(conditions)+`),
selected AS (
	SELECT entry_kind, anchor_message_id, message_type
	FROM logical_entries`+selection+`
), selection_counts AS (
	SELECT COUNT(*)::BIGINT AS selected_count,
		COUNT(DISTINCT coalesce(g.group_id, s.anchor_message_id)) FILTER (WHERE s.message_type = 'meeting_transcript')::BIGINT AS meeting_count
	FROM selected s
	LEFT JOIN read_parquet('`+parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetMeetingGroups))+`', hive_partitioning=false) g ON g.message_id = s.anchor_message_id
), meeting_ids AS (
	SELECT anchor_message_id AS message_id
	FROM selected
	WHERE message_type = 'meeting_transcript'
	ORDER BY anchor_message_id
	LIMIT ?
)
SELECT selection_counts.selected_count, selection_counts.meeting_count, meeting_ids.message_id
FROM selection_counts
LEFT JOIN meeting_ids ON true
ORDER BY meeting_ids.message_id NULLS LAST`, args...)
	if err != nil {
		return nil, fmt.Errorf("resolve analytical meeting selection: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := &query.ExploreMeetingSelection{
		MessageIDs: []int64{}, CacheRevision: state.Revision(), SearchProvenance: provenance,
	}
	for rows.Next() {
		var id sql.NullInt64
		if err := rows.Scan(&result.SelectedCount, &result.MeetingCount, &id); err != nil {
			return nil, fmt.Errorf("scan analytical meeting selection: %w", err)
		}
		if id.Valid {
			result.MessageIDs = append(result.MessageIDs, id.Int64)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical meeting selection: %w", err)
	}
	if len(result.MessageIDs) > limit {
		result.MessageIDs = result.MessageIDs[:limit]
		result.LimitExceeded = true
	}
	return result, nil
}

func exploreSelectionWhere(request query.ExploreSelectionRequest) (string, []any) {
	conditions := make([]string, 0, 2)
	args := make([]any, 0, len(request.IncludedKeys)+len(request.ExcludedKeys))
	if request.IncludedKeys != nil {
		if len(request.IncludedKeys) == 0 {
			conditions = append(conditions, "false")
		} else {
			placeholders := make([]string, len(request.IncludedKeys))
			for i, key := range request.IncludedKeys {
				placeholders[i] = "?"
				args = append(args, key)
			}
			conditions = append(conditions, "entry_key IN ("+strings.Join(placeholders, ",")+")")
		}
	}
	if len(request.ExcludedKeys) > 0 {
		placeholders := make([]string, len(request.ExcludedKeys))
		for i, key := range request.ExcludedKeys {
			placeholders[i] = "?"
			args = append(args, key)
		}
		conditions = append(conditions, "entry_key NOT IN ("+strings.Join(placeholders, ",")+")")
	}
	if len(conditions) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

var _ query.ExploreMeetingResolver = (*Engine)(nil)
