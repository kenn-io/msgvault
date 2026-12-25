package analytics

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

const (
	defaultRelationshipTimelineLimit = 100
	maxRelationshipTimelineLimit     = 500
)

// RelationshipTimeline returns a canonical identity cluster's interactions
// as a modality-neutral timeline. Email, calendar, and meeting entries are
// one row per message; chat messages are grouped into "bursts" — one row
// per (source, conversation, local calendar day) — because a chat
// conversation can contain thousands of short back-and-forth messages that
// would otherwise drown out the rarer email/meeting entries.
//
// Event and meeting rows appear only when one of the archive owner's
// identities participated, matching the relationship ranking's
// owner-participation rule in the relationship index — a shared-calendar
// event the owner never attended is not an interaction and would otherwise
// surface here despite contributing no ranking signal.
//
// The local day boundary is computed by DuckDB's ICU-backed timezone()
// function (statically linked into the go-duckdb prebuilt binary), not by
// decay-style date_diff arithmetic: occurred_at is a naive TIMESTAMP holding a
// UTC instant, so the column is anchored to UTC and then re-expressed in the
// requested zone's wall-clock time before formatting the date. See
// TestRelationshipTimelineBurstsChatByLocalDay for local-day grouping.
func (e *Engine) RelationshipTimeline(ctx context.Context, request query.RelationshipTimelineRequest) (*query.RelationshipTimelineResponse, error) {
	if e.AnalyticsDir() == "" {
		return nil, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	if err := validateRelationshipTimelineRequest(request); err != nil {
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

	// Cluster membership scopes the timeline, but any caller-supplied
	// participant filter (request.Context.ParticipantIDs and any
	// conjunctive AdditionalParticipantGroups, set via repeated "participant"
	// filter dimensions) must further restrict it rather than be silently
	// overwritten — the filter is part of the cursor hash and the caller has
	// no way to tell it was dropped. The subject cluster-membership
	// condition is its own AND'd predicate with different semantics (any
	// message touching the subject's cluster) than a caller participant
	// filter. That caller filter is first widened across its identity
	// cluster (like Explore/Files) so a secondary participant filter by
	// canonical ID also matches alias activity; the subject
	// cluster-membership predicate is already cluster-correct because
	// relationship_activity rows bake the alias-merged canonical_id for
	// every direct edge and conversation membership.
	explore, err := e.expandParticipantFilterClusters(ctx, query.ExploreRequest{Context: request.Context})
	if err != nil {
		return nil, err
	}
	// Caller filters render natively over relationship_activity facts
	// (buildIdentityFactConditions), so participant/domain filters become
	// edge semi-joins — the aggregated participant list columns of the
	// legacy view are never touched.
	conditions, factArgs := buildIdentityFactConditions(explore)
	owners, err := e.relationshipOwnerCanonicalIDs(ctx)
	if err != nil {
		return nil, err
	}
	args := make([]any, 0, len(owners)+len(factArgs)+5)
	args = append(args, request.CanonicalID)
	for _, owner := range owners {
		args = append(args, owner)
	}
	args = append(args, request.CanonicalID)
	args = append(args, factArgs...)

	timezone := request.Timezone
	if timezone == "" {
		timezone = query.RelationshipScoringTimezone
	}
	args = append(args, timezone)
	limit := request.Limit
	if limit == 0 {
		limit = defaultRelationshipTimelineLimit
	}
	args = append(args, limit, request.Offset)

	queryText := buildRelationshipTimelineSQL(
		conditions,
		len(owners)+1,
		parquetviews.QuotePath(e.ParquetGlob()),
		timelineConversationsSQL(e.ParquetGlob(), e.ParquetPath),
	)
	rows, err := e.DB().QueryContext(ctx, queryText, args...)
	if err != nil {
		return nil, fmt.Errorf("query relationship timeline: %w", err)
	}
	defer func() { _ = rows.Close() }()

	response := &query.RelationshipTimelineResponse{
		Rows:             make([]query.TimelineRow, 0),
		CacheRevision:    state.Revision(),
		IdentityRevision: state.IdentityRevision,
	}
	for rows.Next() {
		var row query.TimelineRow
		var key string
		var anchorMessageID, conversationID sql.NullInt64
		if err := rows.Scan(
			&key, &row.Kind, &anchorMessageID, &conversationID, &row.OccurredAt, &row.FirstAt,
			&row.SourceID, &row.Title, &row.Preview, &row.MessageCount, &row.HasAttachments,
			&response.TotalCount,
		); err != nil {
			return nil, fmt.Errorf("scan relationship timeline row: %w", err)
		}
		row.Key = key
		if row.Title == row.Preview {
			row.Title = query.FlattenSnippet(row.Title)
		}
		row.Preview = query.FlattenSnippet(row.Preview)
		if anchorMessageID.Valid {
			row.AnchorMessageID = &anchorMessageID.Int64
		}
		if conversationID.Valid {
			row.ConversationID = &conversationID.Int64
		}
		response.Rows = append(response.Rows, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate relationship timeline: %w", err)
	}
	return response, nil
}

// ResolveCanonicalParticipant maps a participant ID to its canonical
// identity cluster ID via the committed participant_clusters dataset. A
// participant absent from that dataset belongs to no recorded cluster and
// is its own single-member canonical ID.
func (e *Engine) ResolveCanonicalParticipant(ctx context.Context, participantID int64) (int64, error) {
	if e.AnalyticsDir() == "" {
		return 0, &cachepub.CacheUnavailableError{Readiness: cachepub.CacheAbsent}
	}
	release, err := e.AcquireQuerySlot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()

	queryText := fmt.Sprintf("SELECT canonical_id FROM read_parquet('%s') WHERE participant_id = ?", e.ParquetPath(parquetviews.DatasetParticipantClusters))
	var canonicalID int64
	err = e.DB().QueryRowContext(ctx, queryText, participantID).Scan(&canonicalID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return participantID, nil
	case err != nil:
		return 0, fmt.Errorf("resolve canonical participant: %w", err)
	default:
		return canonicalID, nil
	}
}

func validateRelationshipTimelineRequest(request query.RelationshipTimelineRequest) error {
	if request.Offset < 0 || request.Limit < 0 || request.Limit > maxRelationshipTimelineLimit {
		return fmt.Errorf("%w: timeline page is outside the supported range", query.ErrInvalidExploreRequest)
	}
	if request.Context.Deletion != query.DeletionAny && request.Context.Deletion != query.DeletionActive && request.Context.Deletion != query.DeletionDeleted {
		return fmt.Errorf("%w: unknown deletion filter %q", query.ErrInvalidExploreRequest, request.Context.Deletion)
	}
	if request.Timezone != "" {
		if _, err := time.LoadLocation(request.Timezone); err != nil {
			return fmt.Errorf("%w: invalid timezone %q: %w", query.ErrInvalidExploreRequest, request.Timezone, err)
		}
	}
	return nil
}

// timelineConversationsSQL reads the page's conversations, with the titles the
// conversations view shows, without registering views.
func timelineConversationsSQL(messagesGlob string, parquetPath func(string) string) string {
	// The casts are the registered views'; exported column types vary.
	read := func(dataset string, casts ...string) string {
		return "(SELECT * REPLACE (" + strings.Join(casts, ", ") + ") FROM read_parquet('" +
			parquetviews.QuotePath(parquetPath(dataset)) + "'))"
	}
	id := func(column string) string { return "CAST(" + column + " AS BIGINT) AS " + column }
	text := func(column string) string { return "CAST(" + column + " AS VARCHAR) AS " + column }
	messages := "(SELECT " + id("conversation_id") + ", " + id("source_id") + " FROM read_parquet('" +
		parquetviews.QuotePath(messagesGlob) + "', hive_partitioning=true, union_by_name=true))"
	personNames := read(parquetviews.DatasetPersonDisplayNames, id("participant_id"))
	participants := "(" + parquetviews.SavedNameParticipantsSQL("SELECT * FROM "+read(parquetviews.DatasetParticipants,
		id("id"), text("display_name"), text("phone_number"), text("email_address")), personNames) + ")"
	conversations := "(SELECT * FROM " + read(parquetviews.DatasetConversations,
		id("id"), text("title"), text("conversation_type")) + " WHERE id IN (SELECT conversation_id FROM page))"
	return parquetviews.ChatTitleSQL(conversations, participants, personNames,
		read(parquetviews.DatasetConversationParticipants, id("conversation_id"), id("participant_id")),
		messages, read("sources", id("id")))
}

// buildRelationshipTimelineSQL builds the full timeline query. The
// population is index-native: subject_facts reads one counterpart's
// message facts straight from relationship_activity (which bakes
// occurred_at, entry_kind, chat classification, attachment counts, and
// deletion state per message), so the whole-archive analytical_entries
// assembly — which dominated person-click latency on production archives —
// never runs. Titles and previews resolve for the ≤limit page rows only,
// from the base messages/conversations Parquet directly (the same
// expressions the analytical_entries view uses); the view itself is never
// touched, because a join against it cannot push the page's ID filter
// through the view's aggregate subqueries and materializes them for the
// whole archive.
// Unlike Explore's per-conversation-lifetime chat grouping, chat messages
// are grouped per local calendar day so a years-long conversation doesn't
// collapse into a single burst. The "?" after the fact conditions binds
// the IANA timezone name once, in the "day_bucketed" CTE; both branches
// read the precomputed local_day column rather than re-evaluating
// timezone() per row.
//
// Event/meeting rows require owner participation, mirroring the
// relationship ranking exactly, including its person-level global-owner
// semantics: a subscribed or shared-calendar event the owner never attended
// is not an interaction with the counterpart, and the ranking already
// contributes no signal for it — the timeline must not display what the
// ranking ignores. with_owner comes from the member_owner CTE over the
// subject's messages, whose rows already carry the alias-merged
// canonical_id and owner-cluster is_owner flag the relationship index
// computed at build time, so owner participation under a clustered alias
// resolves identically on both surfaces. with_owner counts only direct
// owner edges: the ranking derives non-chat owner presence from direct
// participants, so a silent owner on a conversation roster must not make
// the timeline treat an event as attended. Email and chat rows are
// untouched: the timeline scopes by counterpart-cluster membership, not
// owner involvement, so a counterpart's email to a third party still
// appears.
//
// has_attachments comes from the baked per-message has_attachments flag
// (MIME structure at sync time), not attachment_count: extraction can lag
// or fail, leaving the flag true with a zero count, and the indicator must
// match what the message list shows for the same message.
func buildRelationshipTimelineSQL(conditions string, canonicalCount int, messagesGlob, conversations string) string {
	// The membership IN-subquery is a semi-join whose build side is the
	// subject's bare message IDs (compact even for archive-scale clusters);
	// the outer scan then folds per-message facts and owner presence into
	// ONE grouped hash over the subject's messages only. An explicit JOIN
	// against a DISTINCT-ids CTE reads the same, but the planner has built
	// the hash on the full edge scan side under that shape — which pins the
	// whole interactive memory budget regardless of subject size.
	return `
WITH subject_facts AS (
    SELECT a.message_id,
        any_value(a.conversation_id) AS conversation_id,
        any_value(a.source_id) AS source_id,
        any_value(a.occurred_at) AS occurred_at,
        any_value(a.entry_kind) AS entry_kind,
        any_value(a.is_chat) AS is_chat,
        any_value(a.has_attachments) AS has_attachments,
        bool_or(a.is_owner AND a.is_direct) AS with_owner
    FROM relationship_activity_expanded a
    -- Outer rows only need the subject's message facts and owner rows for with_owner.
    WHERE a.canonical_id IN (` + strings.TrimSuffix(strings.Repeat("?,", canonicalCount), ",") + `)
      AND a.message_id IN (
        SELECT f.message_id
        FROM relationship_activity_expanded f
        WHERE NOT f.unsent AND NOT f.email_invite AND f.canonical_id = ? AND (` + conditions + `)
    )
    GROUP BY a.message_id
), day_bucketed AS (
    SELECT s.*,
        strftime(timezone(?, timezone('UTC', s.occurred_at)), '%Y-%m-%d') AS local_day
    FROM subject_facts s
), timeline_entries AS (
    SELECT
        'message:' || CAST(message_id AS VARCHAR) AS entry_key,
        entry_kind,
        message_id AS anchor_message_id,
        conversation_id,
        occurred_at,
        occurred_at AS first_at,
        source_id,
        1::BIGINT AS message_count,
        has_attachments
    FROM day_bucketed
    WHERE NOT is_chat
      AND NOT (entry_kind IN ('event','meeting') AND NOT with_owner)

    UNION ALL

    SELECT
        'burst:' || CAST(source_id AS VARCHAR) || ':' || CAST(conversation_id AS VARCHAR) || ':' || local_day AS entry_key,
        'chat_burst' AS entry_kind,
        arg_max(message_id, struct_pack(occurred_at := occurred_at, message_id := message_id)) AS anchor_message_id,
        conversation_id,
        MAX(occurred_at) AS occurred_at,
        MIN(occurred_at) AS first_at,
        source_id,
        COUNT(*)::BIGINT AS message_count,
        bool_or(has_attachments) AS has_attachments
    FROM day_bucketed
    WHERE is_chat
    GROUP BY source_id, conversation_id, local_day
), counted AS (
    SELECT *, COUNT(*) OVER () AS total_count FROM timeline_entries
), page AS (
    SELECT * FROM counted
    ORDER BY occurred_at DESC, entry_key ASC
    LIMIT ? OFFSET ?
)
SELECT
    p.entry_key, p.entry_kind, p.anchor_message_id, p.conversation_id, p.occurred_at, p.first_at,
    p.source_id,
    CASE WHEN p.entry_kind = 'chat_burst'
        THEN COALESCE(NULLIF(CAST(c.title AS VARCHAR), ''), 'Conversation')
        ELSE COALESCE(NULLIF(CAST(m.subject AS VARCHAR), ''),
            NULLIF(CAST(c.title AS VARCHAR), ''), CAST(m.snippet AS VARCHAR), '')
    END AS title,
    COALESCE(CAST(m.snippet AS VARCHAR), '') AS preview,
    p.message_count, p.has_attachments, p.total_count
FROM page p
LEFT JOIN read_parquet('` + messagesGlob + `',
    hive_partitioning=true, union_by_name=true) m ON m.id = p.anchor_message_id
LEFT JOIN (` + conversations + `) c ON c.id = p.conversation_id
ORDER BY p.occurred_at DESC, p.entry_key ASC`
}
