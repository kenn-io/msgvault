package analytics

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/search"
)

func identityRequestIsUnfiltered(request query.ExploreRequest) bool {
	context := request.Context
	return len(context.SourceIDs) == 0 && len(context.ConversationScope) == 0 &&
		len(context.AccountScopes) == 0 &&
		context.Identity == nil &&
		len(context.ParticipantIDs) == 0 &&
		len(context.Domains) == 0 &&
		len(context.AdditionalParticipantGroups) == 0 &&
		len(context.AdditionalDomainGroups) == 0 &&
		len(context.MailingLists) == 0 &&
		len(context.AdditionalMailingListGroups) == 0 &&
		len(context.MessageTypes) == 0 &&
		len(context.Kinds) == 0 &&
		len(context.InboxStates) == 0 && len(context.ReadStates) == 0 &&
		context.After == nil &&
		context.Before == nil &&
		context.Deletion == query.DeletionAny &&
		request.Search.Mode == query.SearchNone &&
		request.Search.Query == "" &&
		request.Search.CandidateMessageIDs == nil
}

func identityRequestIsSourceOnly(request query.ExploreRequest) bool {
	if len(request.Context.SourceIDs) == 0 {
		return false
	}
	request.Context.SourceIDs = nil
	return identityRequestIsUnfiltered(request)
}

// sentIdentityConditions excludes drafts and email invitations before grouping.
func sentIdentityConditions(conditions string) string {
	return conditions + ` AND NOT EXISTS (
		SELECT 1 FROM relationship_activity_exclusions a
		WHERE a.message_id = analytical_entries.message_id
	)`
}

// sentIdentityConditions rejects contact reads until the committed exclusion
// set loads successfully. Base-message lookups can keep using their Parquet.
func (e *Engine) sentIdentityConditions(conditions string) (string, error) {
	if err := e.RelationshipQuerySetsError(); err != nil {
		return "", err
	}
	return sentIdentityConditions(conditions), nil
}

// buildIdentityLogicalSQL renders the context-filtered logical-entry
// population with per-(entry, canonical) relationship facts as a closed
// logical_people CTE: entry facts come from analytical_entries (one row per
// message, list columns never referenced) and membership from
// relationship_activity edges. Its predecessor re-derived logical units from
// the activity dataset at query time (the former identityindex logical-activity SQL),
// whose per-message GROUP BY dedup over the whole edge set exceeds the
// interactive memory budget on production archives under broad filters.
//
// logical_people carries one row per (entry, canonical) with the flags the
// filtered relationships ranking consumes — is_author (anchor authorship for
// chat entries, matching the index builder), is_owner, with_owner — plus the
// entry facts the filtered people search aggregates. Conditions render
// through buildExploreConditions, so every Explore dimension filters these
// searches identically to Explore itself.
func (e *Engine) buildIdentityLogicalSQL(
	ctx context.Context,
	request query.ExploreRequest,
	identityCandidateSQL string,
) (string, []any, error) {
	var err error
	request, err = e.narrowIdentityFactCandidates(ctx, request)
	if err != nil {
		return "", nil, err
	}
	conditions, args := e.exploreConditions(request)
	conditions, err = e.sentIdentityConditions(conditions)
	if err != nil {
		return "", nil, err
	}
	// entry_num is a numeric logical-entry key: the anchor message ID for
	// message entries, the (globally unique, NOT NULL) conversation ID
	// negated for chat conversation entries so the two spaces cannot
	// collide. The per-(entry, person) dedup hash below holds millions of
	// groups under a broad filter; a 16-byte numeric pair keeps it inside
	// the interactive memory budget where the VARCHAR entry_key did not.
	// The dedup aggregates run over purely numeric (id, canonical) pairs
	// with two boolean flags BEFORE the entry-payload join, so their hash
	// tables never hold entry payload for millions of groups — the shape
	// that previously sat on the interactive memory limit and failed
	// intermittently. person_flags then attaches payload with one
	// streaming join per branch.
	sql := buildExploreLogicalSQLNoLists(conditions) + `
), message_person AS (
	SELECT a.message_id, a.canonical_id,
	       bool_or(a.is_author) AS is_author,
	       bool_or(a.is_owner) AS is_owner
	FROM relationship_activity_expanded a
	JOIN (
		SELECT DISTINCT anchor_message_id FROM logical_entries
		WHERE entry_kind <> 'conversation'
	) m ON m.anchor_message_id = a.message_id
	WHERE a.canonical_id IS NOT NULL
	  AND a.is_direct
	GROUP BY a.message_id, a.canonical_id
), chat_person AS (
	SELECT f.conversation_id, a.canonical_id,
	       bool_or(a.is_author AND a.message_id = anchors.anchor_message_id) AS is_author,
	       bool_or(a.is_owner) AS is_owner
	FROM classified f
	JOIN relationship_activity_expanded a ON a.message_id = f.message_id
	JOIN (
		SELECT conversation_id, anchor_message_id FROM logical_entries
		WHERE entry_kind = 'conversation'
	) anchors ON anchors.conversation_id = f.conversation_id
	WHERE f.is_chat
	  AND a.canonical_id IS NOT NULL
	  AND (a.is_direct OR a.is_conversation_member)
	GROUP BY f.conversation_id, a.canonical_id
), person_flags AS (
	SELECT le.anchor_message_id AS entry_num, mp.canonical_id,
	       mp.is_author, mp.is_owner,
	       le.occurred_at, le.sent_at, le.received_at, le.message_type, le.entry_kind,
	       le.attachment_count, le.source_type
	FROM logical_entries le
	JOIN message_person mp ON mp.message_id = le.anchor_message_id
	WHERE le.entry_kind <> 'conversation'
	UNION ALL
	SELECT -le.conversation_id AS entry_num, cp.canonical_id,
	       cp.is_author, cp.is_owner,
	       le.occurred_at, le.sent_at, le.received_at, le.message_type, le.entry_kind,
	       le.attachment_count, le.source_type
	FROM logical_entries le
	JOIN chat_person cp ON cp.conversation_id = le.conversation_id
	WHERE le.entry_kind = 'conversation'
), owner_presence AS (
	SELECT entry_num, bool_or(is_owner) AS with_owner
	FROM person_flags
	GROUP BY entry_num
), logical_people AS (
	SELECT pf.*, op.with_owner
	FROM person_flags pf
	JOIN owner_presence op USING (entry_num)
)`
	if strings.TrimSpace(identityCandidateSQL) != "" {
		sql += ", identity_candidates AS (" + identityCandidateSQL + ")"
	}
	return sql, args, nil
}

// buildIdentityDomainLogicalSQL is the domain-search counterpart of
// buildIdentityLogicalSQL: logical_domains carries one row per
// (entry, domain) with the entry facts domain totals aggregate, and
// logical_person_domains the (entry, domain, canonical) pairs person_count
// dedups over — direct edges only for message entries, matching the
// relationship_domains dataset's person-domain pairing, while the domain
// rows themselves include conversation-roster domains exactly as the
// aggregated participant_domains lists did.
func (e *Engine) buildIdentityDomainLogicalSQL(
	ctx context.Context,
	request query.ExploreRequest,
) (string, []any, error) {
	var err error
	request, err = e.narrowIdentityFactCandidates(ctx, request)
	if err != nil {
		return "", nil, err
	}
	conditions, args := e.exploreConditions(request)
	conditions, err = e.sentIdentityConditions(conditions)
	if err != nil {
		return "", nil, err
	}
	// entry_num mirrors buildIdentityLogicalSQL: the per-(entry, domain)
	// dedup hash stays numeric-keyed so a broad filter fits the interactive
	// memory budget.
	sql := buildExploreLogicalSQLNoLists(conditions) + `
), logical_domains AS (
	SELECT le.anchor_message_id AS entry_num, a.participant_domain AS domain,
	       le.occurred_at, le.attachment_count, le.source_type
	FROM logical_entries le
	JOIN relationship_activity_expanded a ON a.message_id = le.anchor_message_id
	WHERE le.entry_kind <> 'conversation'
	  AND a.canonical_id IS NOT NULL
	  AND a.participant_domain <> ''
	UNION
	SELECT -le.conversation_id AS entry_num, a.participant_domain AS domain,
	       le.occurred_at, le.attachment_count, le.source_type
	FROM logical_entries le
	JOIN classified f ON f.conversation_id = le.conversation_id AND f.is_chat
	JOIN relationship_activity_expanded a ON a.message_id = f.message_id
	WHERE le.entry_kind = 'conversation'
	  AND a.canonical_id IS NOT NULL
	  AND a.participant_domain <> ''
), logical_person_domains AS (
	SELECT DISTINCT a.participant_domain AS domain, a.canonical_id
	FROM logical_entries le
	JOIN relationship_activity_expanded a ON a.message_id = le.anchor_message_id
	WHERE le.entry_kind <> 'conversation'
	  AND a.canonical_id IS NOT NULL
	  AND a.participant_domain <> '' AND a.is_direct
	UNION
	SELECT a.participant_domain AS domain, a.canonical_id
	FROM logical_entries le
	JOIN classified f ON f.conversation_id = le.conversation_id AND f.is_chat
	JOIN relationship_activity_expanded a ON a.message_id = f.message_id
	WHERE le.entry_kind = 'conversation'
	  AND a.canonical_id IS NOT NULL
	  AND a.participant_domain <> ''
)`
	return sql, args, nil
}

func identityRequestHasEdgeFilters(request query.ExploreRequest) bool {
	return len(request.Context.ParticipantIDs) > 0 ||
		len(request.Context.Domains) > 0 ||
		len(request.Context.AdditionalParticipantGroups) > 0 ||
		len(request.Context.AdditionalDomainGroups) > 0
}

func (e *Engine) narrowIdentityFactCandidates(
	ctx context.Context,
	request query.ExploreRequest,
) (query.ExploreRequest, error) {
	if e.identityCandidateFastPathDisabled ||
		!identityRequestHasEdgeFilters(request) {
		return request, nil
	}
	conditions, conditionArgs := buildIdentityFactConditions(request)
	// Every message-level column of f is the same on each of a message's edge
	// rows, and every qualifying message has an edge row matching its first
	// participant or domain group. Matching that group on f directly lets
	// DuckDB push it into the expanded view. With only the EXISTS conditions,
	// f read every edge in the archive, including each expanded chat roster.
	leading, args := identityLeadingEdgeCondition(request)
	args = append(args, conditionArgs...)
	queryText := `
SELECT f.message_id
FROM relationship_activity_expanded f
WHERE ` + leading + ` AND ` + conditions + `
GROUP BY f.message_id
LIMIT ?`
	maxCandidates := query.MaxExploreCandidateMessageIDs
	if e.maxExploreCandidateMessageIDs > 0 {
		maxCandidates = e.maxExploreCandidateMessageIDs
	}
	args = append(args, maxCandidates+1)

	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return request, fmt.Errorf("narrow identity fact candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	messageIDs := make([]int64, 0)
	for rows.Next() {
		var messageID int64
		if err := rows.Scan(&messageID); err != nil {
			return request, fmt.Errorf("scan identity fact candidate: %w", err)
		}
		messageIDs = append(messageIDs, messageID)
	}
	if err := rows.Err(); err != nil {
		return request, fmt.Errorf("iterate identity fact candidates: %w", err)
	}
	if len(messageIDs) > maxCandidates {
		return request, nil
	}

	request.Context.ParticipantIDs = nil
	request.Context.Domains = nil
	request.Context.AdditionalParticipantGroups = nil
	request.Context.AdditionalDomainGroups = nil
	request.Search.CandidateMessageIDs = messageIDs
	return request, nil
}

// identityLeadingEdgeCondition renders the request's first participant or
// domain group as a predicate on the edge alias f.
func identityLeadingEdgeCondition(request query.ExploreRequest) (string, []any) {
	var parts []string
	var args []any
	switch {
	case len(request.Context.ParticipantIDs) > 0:
		for _, value := range request.Context.ParticipantIDs {
			parts = append(parts, "f.canonical_id = ?")
			args = append(args, value)
		}
	case len(request.Context.Domains) > 0:
		for _, value := range request.Context.Domains {
			parts = append(parts, "lower(f.participant_domain) = ?")
			args = append(args, strings.ToLower(strings.TrimSpace(value)))
		}
	default:
		return "true", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// buildIdentityFactConditions renders the message-level filter for the alias
// f over the expanded relationship activity view.
func buildIdentityFactConditions(request query.ExploreRequest) (string, []any) {
	var conditions []string
	var args []any
	appendIntGroup := func(values []int64, expression string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for index, value := range values {
			parts[index] = expression
			args = append(args, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendIntGroup(request.Context.SourceIDs, "f.source_id = ?")
	if scope := request.Context.ConversationScope.Condition("f."); scope != "" {
		conditions = append(conditions, scope)
	}
	mailboxConditions, mailboxArgs := query.MailboxStateConditions(request.Context, "f.message_id")
	conditions = append(conditions, mailboxConditions...)
	args = append(args, mailboxArgs...)
	if scopeConditions, scopeArgs := search.AccountScopeConditions(request.Context.AccountScopes, "account_m"); len(scopeConditions) > 0 {
		conditions = append(conditions, "f.message_id IN (SELECT account_m.id FROM messages account_m WHERE "+
			strings.Join(scopeConditions, " AND ")+")")
		args = append(args, scopeArgs...)
	}
	if identityCondition, identityArgs := buildIdentityPredicateCondition(request.Context.Identity, "identity_entry.", func(column string) string { return "LOWER(" + column + ")" }, "envelope_address"); identityCondition != "" {
		conditions = append(conditions, `(EXISTS (
			SELECT 1 FROM analytical_entries identity_entry
			WHERE identity_entry.message_id = f.message_id
			  AND `+identityCondition+`
		))`)
		args = append(args, identityArgs...)
	}
	participantPredicate := `(EXISTS (
		SELECT 1
		FROM relationship_activity_expanded edge
		WHERE edge.message_id = f.message_id
		  AND edge.canonical_id = ?
	))`
	domainPredicate := `(EXISTS (
		SELECT 1
		FROM relationship_activity_expanded edge
		WHERE edge.message_id = f.message_id
		  AND lower(edge.participant_domain) = ?
	))`
	appendIdentityEdgeGroup := func(values []int64) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for index, value := range values {
			parts[index] = participantPredicate
			args = append(args, value)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendIdentityDomainGroup := func(values []string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for index, value := range values {
			parts[index] = domainPredicate
			normalized := strings.ToLower(strings.TrimSpace(value))
			args = append(args, normalized)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	appendIdentityEdgeGroup(request.Context.ParticipantIDs)
	appendIdentityDomainGroup(request.Context.Domains)
	for _, group := range request.Context.AdditionalParticipantGroups {
		appendIdentityEdgeGroup(group)
	}
	for _, group := range request.Context.AdditionalDomainGroups {
		appendIdentityDomainGroup(group)
	}
	// The activity view has no List-Id, so read it from the messages.
	appendMailingListGroup := func(values []string) {
		if len(values) == 0 {
			return
		}
		parts := make([]string, len(values))
		for index, value := range values {
			parts[index] = "LOWER(list_m.list_id) = LOWER(?)"
			args = append(args, value)
		}
		conditions = append(conditions, "f.message_id IN (SELECT list_m.id FROM messages list_m WHERE "+
			strings.Join(parts, " OR ")+")")
	}
	appendMailingListGroup(request.Context.MailingLists)
	for _, group := range request.Context.AdditionalMailingListGroups {
		appendMailingListGroup(group)
	}

	if condition, conditionArgs := query.DuckDBMessageTypeCondition("f", request.Context.MessageTypes); condition != "" {
		conditions = append(conditions, condition)
		args = append(args, conditionArgs...)
	}
	if len(request.Context.Kinds) > 0 {
		placeholders := make([]string, len(request.Context.Kinds))
		for i, kind := range request.Context.Kinds {
			placeholders[i] = "?"
			args = append(args, string(kind))
		}
		conditions = append(conditions, "(CASE WHEN f.is_chat THEN 'conversation' ELSE f.entry_kind END) IN ("+strings.Join(placeholders, ",")+")")
	}
	occurredAt := request.Context.ViewerTime("f.message_id", "f.occurred_at")
	if request.Context.After != nil {
		conditions = append(conditions, occurredAt+" >= CAST(? AS TIMESTAMP)")
		args = append(args, query.DuckDBDateParam(*request.Context.After))
	}
	if request.Context.Before != nil {
		conditions = append(conditions, occurredAt+" < CAST(? AS TIMESTAMP)")
		args = append(args, query.DuckDBDateParam(*request.Context.Before))
	}
	switch request.Context.Deletion {
	case query.DeletionAny:
	case query.DeletionActive:
		conditions = append(conditions, "NOT f.deleted_from_source")
	case query.DeletionDeleted:
		conditions = append(conditions, "f.deleted_from_source")
	}
	if request.Search.CandidateMessageIDs != nil {
		if len(request.Search.CandidateMessageIDs) == 0 {
			conditions = append(conditions, "false")
		} else {
			conditions = append(conditions, "f.message_id IN (SELECT UNNEST(?::BIGINT[]))")
			args = append(args, request.Search.CandidateMessageIDs)
		}
	}
	if len(conditions) == 0 {
		return "true", args
	}
	return strings.Join(conditions, " AND "), args
}

func (e *Engine) searchPeople(
	ctx context.Context,
	request query.PersonSearchRequest,
) (*query.PersonSearchResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateIdentityRequest(request.Explore.Context, request.Page); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	order, err := identitySearchOrder(request.Sort, identityDisplayLabelField, "person_id")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(request.Query) != "" && request.Explore.Search.Mode == query.SearchNone && (request.Sort.Field == "" || request.Sort.Field == "activity_count") {
		order = "match_rank ASC, current_temperature DESC, last_at DESC, person_id ASC"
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
	request.Explore, err = e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}

	candidates, candidateArgs := e.identityPeopleCandidatesSQL(request.Query)
	var queryText string
	args := make([]any, 0, len(candidateArgs)+2)
	if identityRequestIsUnfiltered(request.Explore) {
		queryText = e.unfilteredPeopleSQL(candidates, order)
		args = append(args, candidateArgs...)
	} else if identityRequestIsSourceOnly(request.Explore) && !e.sourceRollupFastPathDisabled {
		queryText = e.sourceFilteredPeopleSQL(candidates, order, len(request.Explore.Context.SourceIDs))
		args = append(args, candidateArgs...)
		for _, sourceID := range request.Explore.Context.SourceIDs {
			args = append(args, sourceID)
		}
	} else {
		logicalSQL, logicalArgs, logicalErr := e.buildIdentityLogicalSQL(
			ctx,
			request.Explore,
			candidates,
		)
		if logicalErr != nil {
			return nil, logicalErr
		}
		queryText = e.filteredPeopleSQL(logicalSQL, order)
		args = append(args, logicalArgs...)
		args = append(args, candidateArgs...)
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	args = append(args, limit, request.Page.Offset)

	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("search indexed people: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &query.PersonSearchResponse{
		Rows:             make([]query.PersonSummary, 0),
		CacheRevision:    state.Revision(),
		SearchProvenance: provenance,
	}
	for rows.Next() {
		var row query.PersonSummary
		var identifiersJSON, sourceCountsJSON string
		if err := rows.Scan(
			&row.ID,
			&row.DisplayLabel,
			&row.DisplayName,
			&row.PartialLabel,
			&identifiersJSON,
			&row.ActivityCount,
			&row.MeetingCount,
			&row.FileCount,
			&row.CurrentRelationshipTemperature,
			&row.PeakRelationshipTemperature,
			&row.PeakRelationshipYear,
			&sourceCountsJSON,
			&row.FirstAt,
			&row.LastAt,
			&response.TotalCount,
		); err != nil {
			return nil, fmt.Errorf("scan indexed person: %w", err)
		}
		if err := json.Unmarshal([]byte(identifiersJSON), &row.Identifiers); err != nil {
			return nil, fmt.Errorf("decode indexed person identifiers: %w", err)
		}
		if err := json.Unmarshal([]byte(sourceCountsJSON), &row.SourceCounts); err != nil {
			return nil, fmt.Errorf("decode indexed person source counts: %w", err)
		}
		row.CacheRevision = state.Revision()
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed people: %w", err)
	}
	return response, nil
}

func (e *Engine) identityPeopleCandidatesSQL(
	searchText string,
) (string, []any) {
	directory := parquetviews.QuotePath(
		e.ParquetPath(identityindex.DatasetPeople),
	)
	searchText = strings.TrimSpace(searchText)
	if searchText == "" {
		return `
			SELECT d.*, d.canonical_id AS person_id, 0::INTEGER AS match_rank
			FROM read_parquet('` + directory + `', hive_partitioning=false) d
		`, nil
	}
	return `
		SELECT * FROM (
			SELECT d.*, d.canonical_id AS person_id,
			       list_min(list_transform(
			           list_filter(list_transform(d.search_values, lambda item: ` + parquetviews.FoldExpression("item") + `), lambda value: contains(value, msgvault_fold(?))),
			           lambda value: CASE
			               WHEN value = msgvault_fold(?) THEN 0
			               WHEN starts_with(value, msgvault_fold(?)) THEN 1
			               ELSE 2
			           END))::INTEGER AS match_rank
			FROM read_parquet('` + directory + `', hive_partitioning=false) d
		) matched
		WHERE match_rank IS NOT NULL
	`, []any{searchText, searchText, searchText}
}

func (e *Engine) unfilteredPeopleSQL(
	candidates, order string,
) string {
	// relationship_people already contains both search metadata and compact
	// totals, so the default path is a single narrow Parquet scan.
	return `WITH identity_candidates AS (` + candidates + `
), counted AS (
	SELECT *, count(*) OVER ()::BIGINT AS total_count
	FROM identity_candidates
), paged AS (
	SELECT *, row_number() OVER (ORDER BY ` + order + `) AS page_rank
	FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
)
` + e.peoplePageSelectSQL()
}

func (e *Engine) filteredPeopleSQL(logicalSQL, order string) string {
	// person_stats is the ONLY reference to the per-(entry, person) rows,
	// and it reads person_flags rather than logical_people: a second
	// reference would make DuckDB materialize the full row set — hundreds
	// of MB on a production archive under a broad filter — and the
	// owner_presence join inside logical_people serves only the filtered
	// relationships ranking, so consuming person_flags lets the optimizer
	// drop it entirely here. Totals and per-source counts both reduce from
	// the compact (person, source_type) stats, and the candidate
	// restriction happens in the population join below rather than inside
	// the aggregate.
	return logicalSQL + `,
person_stats AS (
	SELECT p.canonical_id, p.source_type,
	       count(*)::BIGINT AS source_count,
	       coalesce(list(DISTINCT coalesce(g.group_id, p.entry_num)) FILTER (WHERE p.message_type = 'meeting_transcript'), []::BIGINT[]) AS meeting_groups,
	       coalesce(sum(p.attachment_count), 0)::BIGINT AS file_count,
	       min(p.occurred_at)::TIMESTAMP AS first_at,
	       max(p.occurred_at)::TIMESTAMP AS last_at
	FROM person_flags p
	LEFT JOIN read_parquet('` + parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetMeetingGroups)) + `', hive_partitioning=false) g ON g.message_id = p.entry_num
	GROUP BY p.canonical_id, p.source_type
), person_totals AS (
	SELECT canonical_id,
	       sum(source_count)::BIGINT AS activity_count,
	       len(list_distinct(flatten(list(meeting_groups))))::BIGINT AS meeting_count,
	       sum(file_count)::BIGINT AS file_count,
	       min(first_at)::TIMESTAMP AS first_at,
	       max(last_at)::TIMESTAMP AS last_at
	FROM person_stats
	GROUP BY canonical_id
), person_sources AS (
	SELECT canonical_id,
	       list(struct_pack(source_type := source_type, count := source_count)
	            ORDER BY source_type) AS source_counts
	FROM person_stats
	GROUP BY canonical_id
), population AS (
	SELECT c.canonical_id, c.person_id, c.display_label, c.partial_label,
	       c.member_ids, c.search_values, c.is_owner,
	       c.match_rank,
	       c.current_temperature, c.peak_temperature, c.peak_year,
	       t.activity_count, t.meeting_count, t.file_count, s.source_counts,
	       t.first_at, t.last_at
	FROM identity_candidates c
	JOIN person_totals t USING (canonical_id)
	JOIN person_sources s USING (canonical_id)
), counted AS (
	SELECT *, count(*) OVER ()::BIGINT AS total_count
	FROM population
), paged AS (
	SELECT *, row_number() OVER (ORDER BY ` + order + `) AS page_rank
	FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
)
` + e.peoplePageSelectSQL()
}

func (e *Engine) sourceFilteredPeopleSQL(
	candidates, order string,
	sourceCount int,
) string {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", sourceCount), ",")
	return `WITH identity_candidates AS (` + candidates + `
), selected_source_rollups AS (
	SELECT c.canonical_id,
	       item.source_type,
	       item.activity_count,
	       item.meeting_groups,
	       item.file_count,
	       item.first_at,
	       item.last_at
	FROM identity_candidates c
	CROSS JOIN unnest(c.source_rollups) AS source_rollup(item)
	WHERE item.source_id IN (` + placeholders + `)
), person_totals AS (
	SELECT canonical_id,
	       sum(activity_count)::BIGINT AS activity_count,
	       len(list_distinct(flatten(list(meeting_groups))))::BIGINT AS meeting_count,
	       sum(file_count)::BIGINT AS file_count,
	       min(first_at)::TIMESTAMP AS first_at,
	       max(last_at)::TIMESTAMP AS last_at
	FROM selected_source_rollups
	GROUP BY canonical_id
), person_source_counts AS (
	SELECT canonical_id, source_type,
	       sum(activity_count)::BIGINT AS source_count
	FROM selected_source_rollups
	GROUP BY canonical_id, source_type
), person_sources AS (
	SELECT canonical_id,
	       list(struct_pack(source_type := source_type, count := source_count)
	            ORDER BY source_type) AS source_counts
	FROM person_source_counts
	GROUP BY canonical_id
), population AS (
	SELECT c.canonical_id, c.person_id, c.display_label, c.partial_label,
	       c.member_ids, c.search_values, c.is_owner,
	       c.match_rank,
	       c.current_temperature, c.peak_temperature, c.peak_year,
	       t.activity_count, t.meeting_count, t.file_count, s.source_counts,
	       t.first_at, t.last_at
	FROM identity_candidates c
	JOIN person_totals t USING (canonical_id)
	JOIN person_sources s USING (canonical_id)
), counted AS (
	SELECT *, count(*) OVER ()::BIGINT AS total_count
	FROM population
), paged AS (
	SELECT *, row_number() OVER (ORDER BY ` + order + `) AS page_rank
	FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
)
` + e.peoplePageSelectSQL()
}

func (e *Engine) peoplePageSelectSQL() string {
	identifiers := parquetviews.QuotePath(
		e.ParquetPath(parquetviews.DatasetParticipantIdentifiers),
	)
	participants := parquetviews.QuotePath(
		e.ParquetPath(parquetviews.DatasetParticipants),
	)
	return `
SELECT p.person_id,
       p.display_label,
       coalesce((
	       SELECT raw.display_name
	       FROM read_parquet('` + participants + `', hive_partitioning=false) raw
	       WHERE try_cast(raw.id AS BIGINT) = p.person_id
       ), '') AS display_name,
       p.partial_label,
       ` + observedIdentifiersJSONSQL("read_parquet('"+participants+"', hive_partitioning=false)", "read_parquet('"+identifiers+"', hive_partitioning=false)", "list_contains(p.member_ids, obs.participant_id)") + ` AS identifiers,
	       p.activity_count,
	       p.meeting_count,
	       p.file_count,
	       p.current_temperature,
	       p.peak_temperature,
	       p.peak_year,
       coalesce(CAST(to_json(p.source_counts) AS VARCHAR), '[]') AS source_counts,
       p.first_at,
       p.last_at,
       p.total_count
FROM paged p
ORDER BY p.page_rank`
}

func (e *Engine) searchDomains(
	ctx context.Context,
	request query.DomainSearchRequest,
) (*query.DomainSearchResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateIdentityRequest(request.Explore.Context, request.Page); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	order, err := identitySearchOrder(request.Sort, "domain", "domain")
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
	request.Explore, err = e.expandParticipantFilterClusters(ctx, request.Explore)
	if err != nil {
		return nil, err
	}

	domainWhere, domainArgs := identityDomainWhere(request.Query)
	var queryText string
	var args []any
	if identityRequestIsUnfiltered(request.Explore) {
		queryText = e.unfilteredDomainsSQL(domainWhere, order)
		args = append(args, domainArgs...)
	} else {
		logicalSQL, logicalArgs, logicalErr := e.buildIdentityDomainLogicalSQL(
			ctx,
			request.Explore,
		)
		if logicalErr != nil {
			return nil, logicalErr
		}
		queryText = filteredDomainsSQL(logicalSQL, domainWhere, order)
		args = append(args, logicalArgs...)
		args = append(args, domainArgs...)
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	args = append(args, limit, request.Page.Offset)

	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("search indexed domains: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &query.DomainSearchResponse{
		Rows:             make([]query.DomainSummary, 0),
		CacheRevision:    state.Revision(),
		SearchProvenance: provenance,
	}
	for rows.Next() {
		row, total, err := scanIndexedDomain(rows, state.Revision())
		if err != nil {
			return nil, err
		}
		response.TotalCount = total
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed domains: %w", err)
	}
	return response, nil
}

func scanIndexedDomain(scanner interface{ Scan(dest ...any) error }, revision string) (query.DomainSummary, int64, error) {
	var row query.DomainSummary
	var sourceCountsJSON string
	var total int64
	if err := scanner.Scan(&row.Domain, &row.ActivityCount, &row.PersonCount, &row.FileCount, &sourceCountsJSON, &row.FirstAt, &row.LastAt, &total); err != nil {
		return row, 0, fmt.Errorf("scan indexed domain: %w", err)
	}
	if err := json.Unmarshal([]byte(sourceCountsJSON), &row.SourceCounts); err != nil {
		return row, 0, fmt.Errorf("decode indexed domain source counts: %w", err)
	}
	row.CacheRevision = revision
	return row, total, nil
}

func identityDomainWhere(searchText string) (string, []any) {
	predicates := []string{"domain <> ''"}
	var args []any
	if searchText = strings.TrimSpace(searchText); searchText != "" {
		predicates = append(predicates, "contains(lower(domain), lower(?))")
		args = append(args, searchText)
	}
	return strings.Join(predicates, " AND "), args
}

func (e *Engine) unfilteredDomainsSQL(domainWhere, order string) string {
	rollups := parquetviews.QuotePath(
		e.ParquetPath(identityindex.DatasetDomains),
	)
	return `
WITH filtered_domains AS (
	SELECT *
	FROM read_parquet('` + rollups + `', hive_partitioning=false)
	WHERE ` + domainWhere + `
), counted AS (
	SELECT *, count(*) OVER ()::BIGINT AS total_count
	FROM filtered_domains
)
SELECT domain, activity_count, person_count, file_count,
       coalesce(CAST(to_json(source_counts) AS VARCHAR), '[]'),
       first_at, last_at, total_count
FROM counted
ORDER BY ` + order + ` LIMIT ? OFFSET ?`
}

func filteredDomainsSQL(logicalSQL, domainWhere, order string) string {
	// domain_stats is the ONLY reference to the per-(entry, domain) rows:
	// a second reference would materialize them all (see filteredPeopleSQL).
	// Totals and per-source counts reduce from the compact
	// (domain, source_type) stats; person_count dedups the separate
	// person-domain pair edges against the surviving domains.
	return logicalSQL + `,
domain_stats AS (
	SELECT domain, source_type,
	       count(*)::BIGINT AS source_count,
	       coalesce(sum(attachment_count), 0)::BIGINT AS file_count,
	       min(occurred_at)::TIMESTAMP AS first_at,
	       max(occurred_at)::TIMESTAMP AS last_at
	FROM logical_domains
	WHERE ` + domainWhere + `
	GROUP BY domain, source_type
), domain_totals AS (
	SELECT domain,
	       sum(source_count)::BIGINT AS activity_count,
	       sum(file_count)::BIGINT AS file_count,
	       min(first_at)::TIMESTAMP AS first_at,
	       max(last_at)::TIMESTAMP AS last_at
	FROM domain_stats
	GROUP BY domain
), domain_sources AS (
	SELECT domain,
	       list(struct_pack(source_type := source_type, count := source_count)
	            ORDER BY source_type) AS source_counts
	FROM domain_stats
	GROUP BY domain
), domain_people AS (
	SELECT domain, count(DISTINCT canonical_id)::BIGINT AS person_count
	FROM logical_person_domains
	WHERE domain IN (SELECT DISTINCT domain FROM domain_stats)
	GROUP BY domain
), population AS (
	SELECT t.domain, t.activity_count,
	       coalesce(p.person_count, 0)::BIGINT AS person_count,
	       t.file_count, s.source_counts, t.first_at, t.last_at
	FROM domain_totals t
	JOIN domain_sources s USING (domain)
	LEFT JOIN domain_people p USING (domain)
), counted AS (
	SELECT *, count(*) OVER ()::BIGINT AS total_count
	FROM population
)
SELECT domain, activity_count, person_count, file_count,
       coalesce(CAST(to_json(source_counts) AS VARCHAR), '[]'),
       first_at, last_at, total_count
FROM counted
ORDER BY ` + order + ` LIMIT ? OFFSET ?`
}

// SharedProfileRows checks peers against the full list before search or paging.
// An alias can represent a row even when it isn't the canonical participant.
func (e *Engine) SharedProfileRows(ctx context.Context, peers map[int64][]int64, ranked bool) (map[int64]bool, error) {
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	candidates, args := e.identityPeopleCandidatesSQL("")
	if ranked {
		candidates = "SELECT p.canonical_id, p.member_ids " + e.relationshipPeopleFromSQL("SEMI JOIN", e.relationshipDailySQL())
	}
	data, err := json.Marshal(peers)
	if err != nil {
		return nil, err
	}
	rows, err := e.DB().QueryContext(ctx, `WITH candidates AS (`+candidates+`),
		members AS (SELECT canonical_id, unnest(member_ids::BIGINT[]) AS participant_id FROM candidates),
		peers AS (SELECT key::BIGINT AS root, unnest(value::BIGINT[]) AS participant_id FROM json_each(?))
		SELECT root FROM peers JOIN members USING (participant_id)
		WHERE canonical_id <> root GROUP BY root`, append(args, string(data))...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	shared := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		shared[id] = true
	}
	return shared, rows.Err()
}
