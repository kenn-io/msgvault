package analytics

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

var _ query.PeopleCompleter = (*Engine)(nil)

func (e *Engine) CompletePeople(
	ctx context.Context, request query.PeopleCompletionRequest,
) (*query.PeopleCompletionResponse, error) {
	queryText, limit, err := validatePeopleCompletionRequest(request)
	if err != nil {
		return nil, err
	}
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.AcquireCacheRead(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}

	normalized := query.NormalizePeopleCompletionText(queryText)
	normalizedUsername := query.NormalizePeopleCompletionUsernameText(queryText)
	digits := query.PeopleCompletionDigits(queryText)
	directory := parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetPeople))
	rows, err := e.DB().QueryContext(ctx, `
		WITH params AS (
			SELECT msgvault_fold(?::VARCHAR) AS query_text, msgvault_fold(?::VARCHAR) AS query_username,
			       ?::VARCHAR AS query_digits
		), matched AS (
			SELECT d.canonical_id, d.display_label, d.current_temperature, d.last_at,
			       params.*,
			       unnest(list_filter(list_transform(d.search_primitives, lambda item:
			           struct_insert(item, folded := `+parquetviews.FoldExpression("item.match_value")+`)), lambda primitive:
			           -- CASE keeps regexp_replace off non-phone primitives.
			           CASE
			               WHEN primitive.kind = 'username' THEN
			                   params.query_username != '' AND contains(primitive.folded, params.query_username)
			               WHEN contains(primitive.folded, params.query_text) THEN true
			               WHEN primitive.kind = 'phone' AND params.query_digits != '' THEN
			                   contains(regexp_replace(primitive.match_value, '[^0-9]', '', 'g'), params.query_digits)
			               ELSE false
			           END
			       )) AS primitive
			FROM read_parquet('`+directory+`', hive_partitioning=false) d, params
		), candidates AS (
			SELECT d.canonical_id AS participant_id,
			       d.display_label,
			       d.current_temperature,
			       d.last_at,
			       primitive.kind,
			       primitive.display_value,
			       primitive.match_value,
			       primitive."source" AS source,
			       CASE
			           WHEN primitive.kind = 'phone' AND d.query_digits != '' THEN
			               CASE
			                   WHEN regexp_replace(primitive.match_value, '[^0-9]', '', 'g') = d.query_digits THEN 0
			                   WHEN starts_with(regexp_replace(primitive.match_value, '[^0-9]', '', 'g'), d.query_digits) THEN 1
			                   ELSE 2
			               END
			           WHEN primitive.kind = 'username' AND d.query_username != '' THEN
			               CASE
			                   WHEN primitive.folded = d.query_username THEN 0
			                   WHEN starts_with(primitive.folded, d.query_username) THEN 1
			                   ELSE 2
			               END
			           WHEN primitive.folded = d.query_text THEN 0
			           WHEN starts_with(primitive.folded, d.query_text) THEN 1
			           ELSE 2
			       END AS match_rank,
			       CASE primitive.kind
			           WHEN 'name' THEN 0
			           WHEN 'phone' THEN 1 WHEN 'email' THEN 1
			           WHEN 'username' THEN 1 WHEN 'impp' THEN 1
			           WHEN 'organization' THEN 2 WHEN 'title' THEN 2 WHEN 'role' THEN 2
			           ELSE 3
			       END AS kind_rank,
			       CASE WHEN primitive."source" = 'observed' THEN 0 ELSE 1 END AS source_rank
			FROM matched d
		), deduplicated AS (
			SELECT *, row_number() OVER (
				PARTITION BY participant_id, kind, match_value
				ORDER BY source_rank, lower(display_value), source, display_value DESC
			) AS duplicate_rank
			FROM candidates
		)
		SELECT participant_id, display_label, kind, display_value, match_value, source,
		       current_temperature, last_at
		FROM deduplicated
		WHERE duplicate_rank = 1
		ORDER BY match_rank, kind_rank, current_temperature DESC, last_at DESC,
		         participant_id,
		         kind, lower(display_value), source
		LIMIT ?
	`, normalized, normalizedUsername, digits, limit)
	if err != nil {
		return nil, fmt.Errorf("complete analytical people: %w", err)
	}
	defer func() { _ = rows.Close() }()

	response := &query.PeopleCompletionResponse{
		Rows: make([]query.PeopleCompletion, 0, limit), CacheRevision: state.Revision(),
	}
	for rows.Next() {
		var row query.PeopleCompletion
		if err := rows.Scan(
			&row.ParticipantID, &row.DisplayLabel, &row.Kind,
			&row.Value, &row.MatchValue, &row.Source,
			&row.CurrentRelationshipTemperature, &row.LastAt,
		); err != nil {
			return nil, fmt.Errorf("scan analytical people completion: %w", err)
		}
		if !row.Kind.Valid() {
			return nil, fmt.Errorf("scan analytical people completion: unknown kind %q", row.Kind)
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical people completions: %w", err)
	}
	return response, nil
}

func validatePeopleCompletionRequest(request query.PeopleCompletionRequest) (string, int, error) {
	queryText := strings.TrimSpace(request.Query)
	if queryText == "" {
		return "", 0, fmt.Errorf("%w: completion query is required", query.ErrInvalidExploreRequest)
	}
	if utf8.RuneCountInString(queryText) > query.MaxPeopleCompletionQueryRunes {
		return "", 0, fmt.Errorf("%w: completion query exceeds %d characters",
			query.ErrInvalidExploreRequest, query.MaxPeopleCompletionQueryRunes)
	}
	limit := request.Limit
	if limit == 0 {
		limit = query.DefaultPeopleCompletionLimit
	}
	if limit < 1 || limit > query.MaxPeopleCompletionLimit {
		return "", 0, fmt.Errorf("%w: completion limit must be between 1 and %d",
			query.ErrInvalidExploreRequest, query.MaxPeopleCompletionLimit)
	}
	return queryText, limit, nil
}
