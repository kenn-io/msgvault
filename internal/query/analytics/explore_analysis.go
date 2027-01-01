package analytics

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/civil"

	"go.kenn.io/kit/civiltime"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
	"go.kenn.io/msgvault/internal/query/querydialect"
)

type civilDayCorrection struct {
	start, end time.Time
	date       string
}

// exploreCivilDayCorrections identifies the portions of repeated local dates
// that belong to the following civil day under Kit's half-open boundaries.
func exploreCivilDayCorrections(loc *time.Location, first, last time.Time) []civilDayCorrection {
	var result []civilDayCorrection
	cursor := first
	if start, _ := cursor.In(loc).ZoneBounds(); !start.IsZero() {
		cursor = start.Add(-time.Nanosecond)
	}
	for !cursor.After(last) {
		_, transition := cursor.In(loc).ZoneBounds()
		if transition.IsZero() || !transition.After(cursor) || transition.After(last) {
			break
		}
		before := civil.DateOf(transition.Add(-time.Nanosecond).In(loc))
		after := civil.DateOf(transition.In(loc))
		if after.Before(before) {
			start, end, ok := civiltime.DayBounds(before, loc)
			if ok {
				result = append(result, civilDayCorrection{start.UTC(), end.UTC(), before.String()})
			}
		}
		cursor = transition
	}
	return result
}

func civilDaySQL(rendered string, corrections []civilDayCorrection) string {
	if len(corrections) == 0 {
		return rendered
	}
	var cases strings.Builder
	for _, c := range corrections {
		fmt.Fprintf(&cases, " WHEN occurred_at >= TIMESTAMP '%s' AND occurred_at < TIMESTAMP '%s' THEN '%s'", c.start.Format("2006-01-02 15:04:05"), c.end.Format("2006-01-02 15:04:05"), c.date)
	}
	return "CASE" + cases.String() + " ELSE " + rendered + " END"
}

// analyticalGroupPageSQL resolves optional labels after grouping and pagination.
func analyticalGroupPageSQL(pageLabel, order, extra string) string {
	if pageLabel != "" {
		return `), page AS MATERIALIZED (
	SELECT * FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?
)
SELECT group_key, ` + pageLabel + ` AS group_label, group_count, estimated_bytes, latest_at, total_count` + extra + `
FROM page ORDER BY ` + order
	}
	return `)
SELECT group_key, group_label, group_count, estimated_bytes, latest_at, total_count` + extra + `
FROM counted ORDER BY ` + order + ` LIMIT ? OFFSET ?`
}

const maxExploreFilesLimit = 100

func (e *Engine) ExploreGroups(ctx context.Context, request query.ExploreGroupRequest) (*query.ExploreGroupResponse, error) {
	return e.exploreGroups(ctx, request, true)
}

func (e *Engine) exploreGroups(ctx context.Context, request query.ExploreGroupRequest, narrowDomain bool) (*query.ExploreGroupResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateExploreAnalysisPage(request.Page, maxExploreLimit); err != nil {
		return nil, err
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	timeGroup := request.Dimension == querydialect.TimeGranularityDay || request.Dimension == "year" || request.Dimension == querydialect.TimeGranularityMonth
	var zone string
	var location *time.Location
	if timeGroup || request.GroupKey != "" {
		if location, zone, err = validateRelationshipTimezone(request.Timezone); err != nil {
			return nil, err
		}
	}
	order, err := exploreGroupOrder(request.Sort)
	if err != nil {
		return nil, err
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	day := "strftime(timezone(?, timezone('UTC', occurred_at)), '%Y-%m-%d')"
	if (timeGroup || request.GroupKey != "") && location != time.UTC {
		// Every analytical occurred_at comes directly from messages.sent_at.
		// Reading only that Parquet-backed column avoids the classified joins;
		// archive-wide bounds conservatively cover any filtered population.
		var first, last *time.Time
		if err := e.DB().QueryRowContext(ctx, "SELECT MIN(sent_at), MAX(sent_at) FROM messages").Scan(&first, &last); err != nil {
			return nil, fmt.Errorf("resolve explore time range: %w", err)
		}
		if first != nil && last != nil {
			day = civilDaySQL(day, exploreCivilDayCorrections(location, *first, *last))
		}
	}
	spec, err := exploreGroupExpressions(request.Dimension,
		e.ParquetPath(identityindex.DatasetPeople), e.ParquetPath(identityindex.DatasetActivity),
		e.ParquetPath(parquetviews.DatasetParticipantClusters), e.ParquetPath(parquetviews.DatasetParticipants), e.ParquetPath(parquetviews.DatasetPersonDisplayNames), day)
	if err != nil {
		return nil, err
	}
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil {
		return nil, fmt.Errorf("read committed cache state: %w", err)
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = defaultExploreLimit
	}
	overview := request.GroupKey != "" && request.Dimension != querydialect.TimeGranularityDay
	var queryText string
	var args []any
	if canUseExploreGroupTotals(request) {
		label := "group_key"
		if request.Dimension == "participant" {
			label = spec.label
		}
		queryText = `WITH grouped AS (
 SELECT group_value AS group_key, TRY_CAST(group_value AS BIGINT) AS person_id,
 group_count, estimated_bytes, latest_at
 FROM read_parquet('` + parquetviews.QuotePath(e.ParquetPath(identityindex.DatasetExploreGroupTotals)) + `', hive_partitioning=false)
 WHERE dimension = ?
), counted AS (
 SELECT *, ` + label + ` AS group_label, COUNT(*) OVER () AS total_count,
 SUM(group_count) OVER ()::BIGINT AS total_items FROM grouped
` + analyticalGroupPageSQL(spec.pageLabel, order, ", total_items")
		args = []any{request.Dimension, limit, request.Page.Offset}
	} else {
		explore, err := e.expandParticipantFilterClusters(ctx, request.Explore)
		if err != nil {
			return nil, err
		}
		conditions, legacyArgs := e.exploreConditions(explore)
		if err := e.collectScopeCounts(ctx, explore, conditions, legacyArgs); err != nil {
			return nil, err
		}
		args = legacyArgs
		if narrowDomain && request.Dimension == "domain" && request.GroupKey != "" {
			// Keep every selected fragment of a matching chat: its domain can
			// come from a different speaker than the fragment being scanned.
			conditions += ` AND message_id IN (` + e.domainMessagesSQL(identityindex.DomainOverview, "?") + `)`
			args = append(args, request.GroupKey, request.GroupKey)
		}
		if timeGroup {
			args = append(args, zone)
		}
		// GroupKey filters the already-rendered group_key projection, so the
		// exact-key lookup works identically for every dimension's key expression.
		keyFilter := ""
		if request.GroupKey != "" {
			keyFilter = " WHERE group_key = ?"
		}
		buildPopulation := buildExploreFilteredClassifiedCTE
		if spec.noLists {
			// The multiply-referenced filtered CTE otherwise materializes the
			// wide view's participant lists before projection can discard them.
			buildPopulation = buildExploreNarrowFilteredClassifiedCTE
		}
		queryText = buildPopulation(conditions, "NULL::BIGINT") +
			exploreLogicalEntriesCTE(!spec.noLists)
		byteExpression := "estimated_bytes"
		if request.Dimension == querydialect.TimeGranularityDay {
			byteExpression = exploreEstimatedBytesSQL
		}
		aggregateExtra, pageExtra := "", ", total_items"
		if overview {
			bucket := "substr(" + day + ", 1, 7)"
			if timeGroup {
				bucket = "strftime(local_at, '%Y-%m')"
				if request.Dimension == querydialect.TimeGranularityMonth {
					bucket = "strftime(local_at, '%Y-%m-%d')"
				}
			} else {
				args = append(args, zone)
			}
			aggregateExtra = ", MIN(occurred_at) AS first_at, " + spec.groupBy + " AS selected_group_value, CAST(to_json(list_sort(list_transform(map_entries(histogram(" + bucket + ")), lambda e: struct_pack(bucket := e.key, count := e.value)))) AS VARCHAR) AS activity"
			pageExtra += ", first_at, activity, (" + e.exploreGroupPeopleSQL(spec, request.Dimension) + ") AS people"
		}

		queryText += spec.cte + `
	), grouped AS (
		SELECT ` + spec.key + ` AS group_key, ` + spec.label + ` AS group_label,
			COUNT(*)::BIGINT AS group_count,
			COALESCE(SUM(` + byteExpression + `), 0)::BIGINT AS estimated_bytes,
			MAX(occurred_at) AS latest_at, SUM(COUNT(*)) OVER ()::BIGINT AS total_items` + aggregateExtra + `
		FROM ` + spec.source + spec.fromSuffix + spec.whereSuffix + `
		GROUP BY ` + spec.groupBy + `
	), counted AS (
		SELECT *, COUNT(*) OVER () AS total_count FROM grouped` + keyFilter + `
	`
		queryText += analyticalGroupPageSQL(spec.pageLabel, order, pageExtra)
		if request.GroupKey != "" {
			args = append(args, request.GroupKey)
		}
		args = append(args, limit, request.Page.Offset)
	}
	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("group analytical entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &query.ExploreGroupResponse{
		Rows: make([]query.ExploreGroupRow, 0), CacheRevision: state.Revision(), SearchProvenance: provenance,
	}
	for rows.Next() {
		var row query.ExploreGroupRow
		var totalItems int64
		var firstAt time.Time
		var activityJSON, peopleJSON string
		destinations := []any{&row.Key, &row.Label, &row.Count, &row.EstimatedBytes, &row.LatestAt, &response.TotalCount, &totalItems}
		if overview {
			destinations = append(destinations, &firstAt, &activityJSON, &peopleJSON)
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, fmt.Errorf("scan analytical group: %w", err)
		}
		if request.Dimension == "year" || request.Dimension == querydialect.TimeGranularityMonth {
			row.TotalItems = totalItems
		}
		if overview {
			detail := &query.ExploreGroupOverview{FirstAt: firstAt, Activity: []query.ExploreGroupActivity{}, CoParticipants: []query.ExploreGroupCoParticipant{}}
			if err := json.Unmarshal([]byte(activityJSON), &detail.Activity, jsontext.AllowInvalidUTF8(true)); err != nil {
				return nil, fmt.Errorf("decode group activity: %w", err)
			}
			if err := json.Unmarshal([]byte(peopleJSON), &detail.CoParticipants, jsontext.AllowInvalidUTF8(true)); err != nil {
				return nil, fmt.Errorf("decode group people: %w", err)
			}
			response.Overview = detail
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical groups: %w", err)
	}
	return withDayHeatLevels(request, response), nil
}

func canUseExploreGroupTotals(request query.ExploreGroupRequest) bool {
	return (request.Dimension == "participant" || request.Dimension == "domain") && request.GroupKey == "" &&
		identityRequestIsUnfiltered(request.Explore) && !request.Explore.SentOnly && !request.Explore.PersonInteractionsOnly
}

func (e *Engine) exploreGroupPeopleSQL(spec groupExpressions, dimension string) string {
	restriction := "le.entry_key IN (SELECT entry_key FROM selected_entries) AND NOT a.is_owner"
	if dimension == "participant" {
		restriction += " AND CAST(a.canonical_id AS VARCHAR) <> group_key"
	}
	label := "COALESCE(" + sqlIndexedPersonGroupLabelExpr(e.ParquetPath(identityindex.DatasetPeople)) + ", " + sqlPersonGroupLabelExpr(e.ParquetPath(parquetviews.DatasetParticipants), e.ParquetPath(parquetviews.DatasetParticipantClusters), e.ParquetPath(parquetviews.DatasetPersonDisplayNames)) + ")"
	return `WITH selected_entries AS (
 SELECT entry_key FROM ` + spec.source + spec.fromSuffix + ` WHERE ` + spec.groupBy + ` = selected_group_value
 ), edges AS (` + sqlActivityEntryEdges("a.canonical_id AS person_id", "a.is_direct AND "+restriction, "(a.is_direct OR a.is_conversation_member) AND "+restriction) + `
 ), top_people AS (
 SELECT person_id, CAST(person_id AS VARCHAR) AS group_key, COUNT(DISTINCT entry_key)::BIGINT AS count
 FROM edges GROUP BY person_id ORDER BY count DESC, person_id LIMIT 3
 ), labeled AS (
 SELECT group_key AS key, ` + label + ` AS label, count FROM top_people
 ) SELECT CAST(to_json(COALESCE(list(struct_pack(key := key, label := label, count := count)), [])) AS VARCHAR) FROM labeled`
}

// withDayHeatLevels assigns shared relationship heat levels only when the page
// contains every day row; keyed lookups and other dimensions carry no level.
func withDayHeatLevels(request query.ExploreGroupRequest, response *query.ExploreGroupResponse) *query.ExploreGroupResponse {
	if request.Dimension != querydialect.TimeGranularityDay || request.GroupKey != "" || int64(len(response.Rows)) != response.TotalCount {
		return response
	}
	signals := make([]identityindex.DailyTemperatureSignals, len(response.Rows))
	for i, row := range response.Rows {
		signals[i].Total = row.Count
	}
	for i, level := range identityindex.AssignRelationshipHeatLevels(signals) {
		response.Rows[i].Level = level
	}
	return response
}

// groupExpressions describes how one grouping dimension renders into the
// shared grouped-aggregation SQL built by ExploreGroups and GroupFiles.
type groupExpressions struct {
	// key is the projected group_key expression; groupBy is the GROUP BY
	// expression key is functionally dependent on (identical for most
	// dimensions; the raw canonical ID for "participant" so the label's
	// scalar subquery can reference it).
	key     string
	label   string
	groupBy string
	// pageLabel is resolved after pagination; empty uses group_label.
	pageLabel string
	// cte is an extra CTE chunk interposed between the population CTEs and
	// the grouped aggregate ("participant" canonicalization; empty
	// otherwise). ExploreGroups chunks open by closing the still-open
	// logical_entries CTE and are left unclosed (personEntriesCTE style);
	// GroupFiles chunks are closed ", name AS (...)" additions after the
	// closed file_population CTE.
	cte string
	// source is the FROM target of the grouped aggregate; fromSuffix and
	// whereSuffix extend its FROM/WHERE clauses (the "domain" UNNEST
	// fan-out and its empty-value guard).
	source      string
	fromSuffix  string
	whereSuffix string
	// noLists selects the logical_entries variant without participant list
	// columns; dimensions that resolve participants/domains through
	// relationship_activity edge joins set it. ExploreGroups then also uses
	// the narrow scalar input.
	noLists bool
}

// sqlActivityEntryEdges renders the UNION pair joining logical entries to
// relationship_activity edges: message entries via their anchor message,
// chat conversation entries via every classified (context-filtered) message
// in the conversation. This preserves the membership the aggregated list
// columns used to encode — in-context speakers through direct edges plus
// silent roster members through is_conversation_member edges on those same
// messages — while the alias-merged canonical_id baked into each edge
// replaces the clusters/canon resolution step. selectExpr projects the edge
// value (aliased for the caller). The two predicates restrict each branch
// separately because the aggregated columns had asymmetric membership: a
// message entry's participant_ids held direct participants only, while a
// chat conversation entry's also folded in the conversation roster — so
// participant callers pass "a.is_direct" for messages but must widen the
// conversation branch with is_conversation_member. Either predicate may be
// empty.
func sqlActivityEntryEdges(selectExpr, messagePredicate, conversationPredicate string) string {
	if messagePredicate != "" {
		messagePredicate = " AND " + messagePredicate
	}
	if conversationPredicate != "" {
		conversationPredicate = " AND " + conversationPredicate
	}
	return `
	SELECT le.entry_key, ` + selectExpr + `
	FROM logical_entries le
	JOIN relationship_activity_expanded a ON a.message_id = le.anchor_message_id
	WHERE le.entry_kind <> 'conversation'
	  AND a.canonical_id IS NOT NULL` + messagePredicate + `
	UNION
	SELECT le.entry_key, ` + selectExpr + `
	FROM logical_entries le
	JOIN classified f ON f.conversation_id = le.conversation_id AND f.is_chat
	JOIN relationship_activity_expanded a ON a.message_id = f.message_id
	WHERE le.entry_kind = 'conversation'
	  AND a.canonical_id IS NOT NULL` + conversationPredicate + `
`
}

// sqlIndexedPersonGroupLabelExpr reads the shared label from the sent-activity
// directory. Draft-only Explore groups have no directory row, so their
// canonical participant label is resolved after pagination.
func sqlIndexedPersonGroupLabelExpr(peopleGlob string) string {
	return "(SELECT dp.display_label FROM read_parquet('" + parquetviews.QuotePath(peopleGlob) + "', hive_partitioning=false) dp WHERE dp.canonical_id = person_id)"
}

// sqlPersonGroupLabelExpr applies the shared cluster-name policy only to
// paged groups missing from the sent-activity directory. Membership equality
// lets DuckDB join members without pairing every participant with every group.
func sqlPersonGroupLabelExpr(participantsGlob, clustersGlob, personDisplayNamesGlob string) string {
	memberFilter := func(id string) string {
		return "COALESCE((SELECT c.canonical_id FROM read_parquet('" + parquetviews.QuotePath(clustersGlob) + "', hive_partitioning=false) c WHERE c.participant_id = " + id + "), " + id + ") = CAST(group_key AS BIGINT)"
	}
	name := sqlClusterBestNameExpr(memberFilter("pbn.id"))
	override := sqlPersonNameOverrideExpr(personDisplayNamesGlob, memberFilter("pnv.participant_id"))
	return "(SELECT COALESCE(" + override + ", " + name + ", " + sqlPersonIdentifierFallbackExpr("pb") + ") FROM read_parquet('" + parquetviews.QuotePath(participantsGlob) + "', hive_partitioning=false) pb WHERE pb.id = CAST(group_key AS BIGINT))"
}

// sqlMessageTypeGroupExpr renders the message-type group key/label: NULL or
// blank message_type collapses into "email" because rows imported before
// message_type existed are email (see store.IsEmailMessageType). This is the
// grouping counterpart of duckDBMessageTypeCondition — the filter a
// message-type group drill-down applies — which treats "email" as also
// matching NULL/empty, so the drilled count reproduces the group row's count.
// Both exploreGroupExpressions and fileGroupExpressions must use this so the
// two group surfaces cannot drift.
func sqlMessageTypeGroupExpr() string {
	return "COALESCE(NULLIF(" + parquetviews.MessageTypeDimension + ", ''), '" + query.MessageTypeEmail + "')"
}

// exploreGroupExpressions maps a grouping dimension onto the grouped
// aggregate ExploreGroups builds over logical_entries. The "participant"
// dimension groups by canonical identity-cluster IDs. Membership is deduplicated
// before aggregation so entries listing several aliases of one person count once.
func exploreGroupExpressions(
	dimension, peopleGlob, activityGlob, clustersGlob, participantsGlob, personDisplayNamesGlob, civilDay string,
) (groupExpressions, error) {
	simple := func(key string) groupExpressions {
		return groupExpressions{key: key, label: key, groupBy: key, source: "logical_entries"}
	}
	timeGroup := func(format string) groupExpressions {
		expr := "strftime(local_at, '" + format + "')"
		return groupExpressions{key: expr, label: expr, groupBy: expr, source: "time_bucketed",
			cte: `), time_bucketed AS (SELECT *, CAST(` + civilDay + ` AS DATE) AS local_at FROM logical_entries`}
	}
	switch dimension {
	case "source":
		return groupExpressions{
			key: "CAST(source_id AS VARCHAR)", label: "arg_max(source_identifier, occurred_at)",
			groupBy: "CAST(source_id AS VARCHAR)", source: "logical_entries",
		}, nil
	case "participant":
		// Direct edges only for message entries, matching the aggregated
		// participant_ids column this replaces. Chat entries also include
		// the conversation roster and speakers in the filtered context.
		return groupExpressions{
			key:       "CAST(person_id AS VARCHAR)",
			label:     sqlIndexedPersonGroupLabelExpr(peopleGlob),
			pageLabel: "COALESCE(group_label, " + sqlPersonGroupLabelExpr(participantsGlob, clustersGlob, personDisplayNamesGlob) + ", 'Unknown person #' || group_key)",
			groupBy:   "person_id",
			noLists:   true,
			cte:       exploreGroupMembershipCTE(dimension, activityGlob, clustersGlob),
			source:    "group_entries",
		}, nil
	case "domain":
		// All edges for message entries: the aggregated participant_domains
		// column this replaces merged conversation roster domains into
		// message entries too.
		return groupExpressions{
			key: "group_value", label: "group_value", groupBy: "group_value",
			noLists: true,
			cte:     exploreGroupMembershipCTE(dimension, activityGlob, clustersGlob),
			source:  "group_entries",
		}, nil
	case parquetviews.MessageTypeDimension:
		return simple(sqlMessageTypeGroupExpr()), nil
	case "mailing_list":
		return groupExpressions{
			key: "MIN(list_id)", label: "MIN(list_id)", groupBy: "LOWER(list_id)",
			source: "logical_entries", whereSuffix: " WHERE list_id IS NOT NULL AND list_id <> ''",
		}, nil
	case "kind":
		return simple("entry_kind"), nil
	case "year":
		return timeGroup("%Y"), nil
	case querydialect.TimeGranularityMonth:
		return timeGroup("%Y-%m"), nil
	case querydialect.TimeGranularityDay:
		return groupExpressions{
			key: "local_day", label: "local_day", groupBy: "local_day", source: "day_bucketed", noLists: true,
			cte: `), day_bucketed AS (
	SELECT *, ` + civilDay + ` AS local_day FROM classified`,
		}, nil
	default:
		return groupExpressions{}, fmt.Errorf("%w: unknown group dimension %q", query.ErrInvalidExploreRequest, dimension)
	}
}

func exploreGroupMembershipCTE(dimension, activityGlob, clustersGlob string) string {
	activity := "read_parquet('" + parquetviews.QuotePath(activityGlob) + "', hive_partitioning=false, union_by_name=true)"
	clusters := "read_parquet('" + parquetviews.QuotePath(clustersGlob) + "', hive_partitioning=false)"
	return identityindex.ExploreGroupMembershipSQL(dimension, activity, clusters)
}

// expandParticipantFilterClusters widens a request's participant filter
// across linked identity clusters, resolved through the committed
// participant_clusters dataset — the same identity model "People" group
// rows, person search rows, and the ranked relationships list key on
// (canonical = smallest member ID). A participant group row's key is a
// canonical cluster ID, so drilling into it must also match entries and
// files recorded under any linked alias; conversely, filtering by a
// non-canonical member widens to its whole cluster, matching what the
// cluster-aware person routes report for the same identity. Unlinked (or
// unknown) IDs pass through unchanged, so archives without identity links
// keep their exact pre-cluster filter semantics.
func (e *Engine) expandParticipantFilterClusters(ctx context.Context, explore query.ExploreRequest) (query.ExploreRequest, error) {
	if err := validateIdentityPredicate(explore.Context); err != nil {
		return explore, err
	}
	// Every public Explore/Files consumer prepares its predicate here. SentOnly and
	// PersonInteractionsOnly requests need current relationship query sets even without a participant filter.
	if explore.SentOnly || explore.PersonInteractionsOnly {
		if err := e.RelationshipQuerySetsError(); err != nil {
			return explore, err
		}
	}
	expanded, err := e.expandParticipantClusterMembers(ctx, explore.Context.ParticipantIDs)
	if err != nil {
		return explore, err
	}
	explore.Context.ParticipantIDs = expanded
	// AdditionalParticipantGroups carries conjunctive drill-down groups (see
	// query.Context doc comment); each group gets the same identity-cluster
	// expansion as the primary group so a conjunctive filter on a
	// non-canonical alias still matches entries recorded under its
	// canonical identity or other linked aliases.
	for i, group := range explore.Context.AdditionalParticipantGroups {
		expandedGroup, err := e.expandParticipantClusterMembers(ctx, group)
		if err != nil {
			return explore, err
		}
		explore.Context.AdditionalParticipantGroups[i] = expandedGroup
	}
	if _, _, err := validateRelationshipTimezone(explore.Context.Timezone); err != nil {
		return explore, err
	}
	explore.Context, err = e.WithAllDayIDs(ctx, explore.Context, 0)
	if err != nil {
		return explore, err
	}
	return explore, nil
}

func validateIdentityPredicate(analyticalContext query.Context) error {
	identity := analyticalContext.Identity
	if identity == nil {
		return nil
	}
	if identity.SourceID <= 0 {
		return fmt.Errorf("%w: identity source ID must be positive", query.ErrInvalidExploreRequest)
	}
	if identity.MatchNone && len(identity.ParticipantIDs) > 0 {
		return fmt.Errorf("%w: identity match-none predicate cannot include participant IDs", query.ErrInvalidExploreRequest)
	}
	if identity.MatchNone && identity.EmailIdentifier != "" {
		return fmt.Errorf("%w: identity match-none predicate cannot carry an email identifier", query.ErrInvalidExploreRequest)
	}
	// An email identity is matchable through the envelope snapshot alone,
	// so it does not require resolved participant IDs (see
	// IdentityPredicate.EmailIdentifier).
	if !identity.MatchNone && len(identity.ParticipantIDs) == 0 && identity.EmailIdentifier == "" {
		return fmt.Errorf("%w: identity participant IDs are required", query.ErrInvalidExploreRequest)
	}
	for _, participantID := range identity.ParticipantIDs {
		if participantID <= 0 {
			return fmt.Errorf("%w: identity participant ID must be positive", query.ErrInvalidExploreRequest)
		}
	}
	switch identity.Direction {
	case query.IdentityDirectionAny, query.IdentityDirectionSender, query.IdentityDirectionRecipient:
	default:
		return fmt.Errorf("%w: unknown identity direction %q", query.ErrInvalidExploreRequest, identity.Direction)
	}
	if len(analyticalContext.SourceIDs) > 0 &&
		(len(analyticalContext.SourceIDs) != 1 || analyticalContext.SourceIDs[0] != identity.SourceID) {
		return fmt.Errorf("%w: identity source ID must agree with context source IDs", query.ErrInvalidExploreRequest)
	}
	return nil
}

// ExpandParticipantClusterMembers uses the same committed identity clusters as Explore filters.
func (e *Engine) ExpandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error) {
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	return e.expandParticipantClusterMembers(ctx, ids)
}

func (e *Engine) expandParticipantClusterMembers(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "(CAST(? AS BIGINT))"
		args[i] = id
	}
	queryText := fmt.Sprintf(`
WITH clusters AS (
	SELECT participant_id, canonical_id FROM read_parquet('%s', hive_partitioning=false)
), requested AS (
	SELECT v.id, COALESCE(c.canonical_id, v.id) AS canonical_id
	FROM (VALUES %s) AS v(id)
	LEFT JOIN clusters c ON c.participant_id = v.id
)
SELECT DISTINCT member_id FROM (
	SELECT id AS member_id FROM requested
	UNION ALL
	SELECT canonical_id AS member_id FROM requested
	UNION ALL
	SELECT c.participant_id AS member_id FROM clusters c
	WHERE c.canonical_id IN (SELECT canonical_id FROM requested)
)
ORDER BY member_id`, parquetviews.QuotePath(e.ParquetPath(parquetviews.DatasetParticipantClusters)), strings.Join(placeholders, ","))
	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("expand participant filter clusters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	members := make([]int64, 0, len(ids))
	for rows.Next() {
		var member int64
		if err := rows.Scan(&member); err != nil {
			return nil, fmt.Errorf("scan participant cluster member: %w", err)
		}
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate participant cluster members: %w", err)
	}
	return members, nil
}

func exploreGroupOrder(sort query.SortSpec) (string, error) {
	if sort.Field == "" {
		sort = query.SortSpec{Field: query.SortFieldCount, Direction: query.SortDirectionDesc}
	}
	direction, ok := sqlSortDirections[sort.Direction]
	if !ok {
		return "", fmt.Errorf("%w: unknown group sort direction %q", query.ErrInvalidExploreRequest, sort.Direction)
	}
	var column string
	switch sort.Field {
	case query.SortFieldKey:
		column = "group_key"
	case query.SortFieldCount:
		column = "group_count"
	case "estimated_bytes":
		column = "estimated_bytes"
	case "latest_at":
		column = "latest_at"
	default:
		return "", fmt.Errorf("%w: unknown group sort field %q", query.ErrInvalidExploreRequest, sort.Field)
	}
	return column + " " + direction + ", group_key ASC", nil
}

func (e *Engine) ExploreSelectionStats(ctx context.Context, request query.ExploreSelectionRequest) (*query.ExploreSelectionStats, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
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
	selectionConditions := make([]string, 0, 2)
	if request.IncludedKeys != nil {
		if len(request.IncludedKeys) == 0 {
			selectionConditions = append(selectionConditions, "false")
		} else {
			placeholders := make([]string, len(request.IncludedKeys))
			for i, key := range request.IncludedKeys {
				placeholders[i] = "?"
				args = append(args, key)
			}
			selectionConditions = append(selectionConditions, "entry_key IN ("+strings.Join(placeholders, ",")+")")
		}
	}
	if len(request.ExcludedKeys) > 0 {
		placeholders := make([]string, len(request.ExcludedKeys))
		for i, key := range request.ExcludedKeys {
			placeholders[i] = "?"
			args = append(args, key)
		}
		selectionConditions = append(selectionConditions, "entry_key NOT IN ("+strings.Join(placeholders, ",")+")")
	}
	selection := ""
	if len(selectionConditions) > 0 {
		selection = " WHERE " + strings.Join(selectionConditions, " AND ")
	}
	queryText := buildExploreLogicalSQL(conditions) + `
)
SELECT COUNT(*)::BIGINT, COALESCE(SUM(estimated_bytes), 0)::BIGINT,
	COALESCE(SUM(CASE WHEN deletable THEN 1 ELSE 0 END), 0)::BIGINT,
	COALESCE(SUM(attachment_count), 0)::BIGINT,
	COALESCE(SUM(CASE WHEN attachment_count > 0 THEN 1 ELSE 0 END), 0)::BIGINT,
	COALESCE(SUM(CASE WHEN deletable THEN 1 ELSE 0 END), 0)::BIGINT,
	CASE WHEN COUNT(*) = 1 AND MIN(entry_kind) <> 'conversation'
		THEN MIN(anchor_message_id) ELSE NULL END,
	CASE WHEN COUNT(DISTINCT source_id) FILTER (WHERE deletable) > 1
		THEN string_agg(DISTINCT source_identifier || ' (' || source_type || ')', ', '
			ORDER BY source_identifier || ' (' || source_type || ')') FILTER (WHERE deletable)
		ELSE '' END
FROM logical_entries` + selection
	response := &query.ExploreSelectionStats{CacheRevision: state.Revision(), SearchProvenance: provenance}
	if err := e.DB().QueryRowContext(ctx, queryText, args...).Scan(
		&response.Count, &response.EstimatedBytes, &response.DeletableCount, &response.FileCount,
		&response.ExportableCount, &response.OpenableCount, &response.RawExportMessageID,
		&response.MixedDeletionAccounts,
	); err != nil {
		return nil, fmt.Errorf("preflight analytical selection: %w", err)
	}
	if request.IncludeDeletableMessageIDs {
		deletableSelection := selection
		if deletableSelection == "" {
			deletableSelection = " WHERE deletable"
		} else {
			deletableSelection += " AND deletable"
		}
		rows, err := e.DB().QueryContext(ctx, buildExploreLogicalSQL(conditions)+`)
SELECT anchor_message_id FROM logical_entries`+deletableSelection+`
ORDER BY anchor_message_id`, args...)
		if err != nil {
			return nil, fmt.Errorf("resolve deletable analytical selection: %w", err)
		}
		defer func() { _ = rows.Close() }()
		response.DeletableMessageIDs = make([]int64, 0, response.DeletableCount)
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return nil, fmt.Errorf("scan deletable analytical selection: %w", err)
			}
			response.DeletableMessageIDs = append(response.DeletableMessageIDs, id)
		}
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("iterate deletable analytical selection: %w", err)
		}
	}
	return response, nil
}

func (e *Engine) ExploreFiles(ctx context.Context, request query.ExploreFilesRequest) (*query.ExploreFilesResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateExploreAnalysisPage(request.Page, maxExploreFilesLimit); err != nil {
		return nil, err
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
	if err := e.collectScopeCounts(ctx, explore, conditions, args); err != nil {
		return nil, err
	}
	limit := request.Page.Limit
	if limit == 0 {
		limit = maxExploreFilesLimit
	}
	queryText := `
WITH selected AS (
	SELECT * FROM analytical_entries WHERE ` + conditions + `
), facts AS (
	SELECT
		` + query.SQLEntryKeyExpr("s.") + ` AS entry_key,
		s.message_id, s.conversation_id, s.occurred_at, s.source_id, s.source_identifier,
		COALESCE(NULLIF(s.subject, ''), NULLIF(s.conversation_title, ''), s.snippet, '') AS title,
		a.attachment_id, a.filename, a.mime_type, a.size
	FROM selected s JOIN attachments a ON a.message_id = s.message_id
), keyed AS (
	SELECT entry_key || ':file:' || CAST(attachment_id AS VARCHAR) AS file_key,
		*, COUNT(*) OVER () AS total_count
	FROM facts
)
SELECT attachment_id, file_key, entry_key, message_id, conversation_id, occurred_at, source_id,
	source_identifier, title, filename, mime_type, size, total_count
FROM keyed ORDER BY occurred_at DESC, message_id ASC, filename ASC, size ASC, attachment_id ASC LIMIT ? OFFSET ?`
	args = append(args, limit, request.Page.Offset)
	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("list analytical files: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &query.ExploreFilesResponse{
		Files: make([]query.ExploreFileFact, 0), CacheRevision: state.Revision(), SearchProvenance: provenance,
	}
	for rows.Next() {
		var fact query.ExploreFileFact
		if err := rows.Scan(&fact.ID, &fact.Key, &fact.EntryKey, &fact.MessageID, &fact.ConversationID,
			&fact.OccurredAt, &fact.SourceID, &fact.SourceIdentifier, &fact.Title, &fact.Filename,
			&fact.MimeType, &fact.Size, &response.TotalCount); err != nil {
			return nil, fmt.Errorf("scan analytical file: %w", err)
		}
		response.Files = append(response.Files, fact)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical files: %w", err)
	}
	return response, nil
}

func validateExploreAnalysisPage(page query.PageSpec, maxLimit int) error {
	if page.Offset < 0 || page.Limit < 0 || page.Limit > maxLimit {
		return fmt.Errorf("%w: page is outside the supported range", query.ErrInvalidExploreRequest)
	}
	return nil
}

func (e *Engine) ExploreMatchCounts(ctx context.Context, request query.ExploreMatchCountsRequest) (*query.ExploreMatchCountsResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if len(request.RowKeys) == 0 || len(request.RowKeys) > maxExploreLimit {
		return nil, fmt.Errorf("%w: match-count row keys are outside the supported range", query.ErrInvalidExploreRequest)
	}
	provenance, err := validateResolvedSearch(request.Explore.Search)
	if err != nil {
		return nil, err
	}
	if request.Explore.Search.Mode != query.SearchFullText {
		return nil, fmt.Errorf("%w: exact match counts require full-text search", query.ErrInvalidExploreRequest)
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
	placeholders := make([]string, len(request.RowKeys))
	for i, key := range request.RowKeys {
		placeholders[i] = "?"
		args = append(args, key)
	}
	queryText := buildExploreLogicalSQL(conditions) + `
)
SELECT entry_key, message_count FROM logical_entries
WHERE entry_key IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("count analytical lexical matches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	response := &query.ExploreMatchCountsResponse{
		Counts: make(map[string]int64, len(request.RowKeys)), CacheRevision: state.Revision(), SearchProvenance: provenance,
	}
	for _, key := range request.RowKeys {
		response.Counts[key] = 0
	}
	for rows.Next() {
		var key string
		var count int64
		if err := rows.Scan(&key, &count); err != nil {
			return nil, fmt.Errorf("scan analytical lexical match count: %w", err)
		}
		response.Counts[key] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate analytical lexical match counts: %w", err)
	}
	return response, nil
}
