package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

// ConversationHit represents the best-ranked match. Dates, counts and
// participants cover only the matching messages visible to this search.
type ConversationHit struct {
	MessageSummary

	NewestMatchAt time.Time `json:"newest_match_at"`
	MatchedCount  int64     `json:"matched_count"`
	Participants  []string  `json:"participants"`
}

var ErrConversationSearchUnavailable = errors.New("conversation search requires a direct SQL engine")

// CompositeConversationSearcher groups the CLI's composite keyword search.
type CompositeConversationSearcher interface {
	SearchConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error)
}

// ConversationSearcher groups metadata and exact body searches before pagination.
type ConversationSearcher interface {
	SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error)
	SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error)
}

func (e *SQLiteEngine) SearchConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	return e.withConversationSnapshot(ctx, func(ctx context.Context) (*SearchFastResult, error) {
		conditions, args, join := e.buildSearchQueryParts(ctx, q)
		conditions, args = e.appendIncomingScope(ctx, conditions, args)
		terms := q.TextTerms
		if q.HasOR() {
			// Branches match independently, with no shared FTS score.
			terms = nil
		}
		return e.searchConversations(ctx, conditions, args, join, terms, false, limit, offset)
	})
}

func (e *SQLiteEngine) SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	return e.withConversationSnapshot(ctx, func(ctx context.Context) (*SearchFastResult, error) {
		conditions, args, join := e.fastSearchParts(ctx, q, filter)
		return e.searchConversations(ctx, conditions, args, join, nil, false, limit, offset)
	})
}

func (e *SQLiteEngine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	return e.withConversationSnapshot(ctx, func(ctx context.Context) (*SearchFastResult, error) {
		conditions, args, join, err := e.bodySearchParts(ctx, q)
		if err != nil {
			return nil, err
		}
		return e.searchConversations(ctx, conditions, args, join, q.TextTerms, true, limit, offset)
	})
}

// Pin index readiness, matching, hydration and excerpts to the same snapshot.
// Agent reads and CLI excerpt lookups may already own one.
func (e *SQLiteEngine) withConversationSnapshot(ctx context.Context, read func(context.Context) (*SearchFastResult, error)) (*SearchFastResult, error) {
	if store.ReadDBContext(ctx, e.db) == e.db {
		tx, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return nil, fmt.Errorf("begin conversation search: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		ctx = store.WithReadSnapshotContext(ctx, e.db, tx)
	}
	return read(ctx)
}

// Use the store's ascending relevance expression. SQLite's MATCH binds the
// score to the joined FTS cursor. PostgreSQL ranks the inline vector and
// needs its own copy of the candidate query before the WHERE arguments.
func (e *SQLiteEngine) conversationRank(ctx context.Context, join string, terms []string, args []any, body bool) (string, []any) {
	if join != "" {
		_, _, rank, _ := (&store.SQLiteDialect{}).FTSSearchClause(false, terms)
		return rank, args
	}
	if len(terms) != 0 && e.dialect.FTSJoin() == "" && e.hasFTSTable(ctx) {
		d := &store.PostgreSQLDialect{}
		if arg := d.BuildFTSArg(terms); arg != "" {
			_, _, rank, _ := d.FTSSearchClause(false, terms)
			if body {
				// Only body positions carry weight D in pgFTSVectorFields.
				rank = "-ts_rank(ts_filter(m.search_fts, '{D}'), to_tsquery('simple', ?))"
			}
			return rank, append([]any{arg}, args...)
		}
	}
	return "0", args
}

// Keep corroboration in the recipient lookup: expanding another CTE can
// exceed SQLite's cursor limit during metadata search.
func (e *SQLiteEngine) conversationEvidenceScope(ctx context.Context) (string, []any) {
	conditions := []string{store.LiveMessagesWhere("m", false), store.FullMessageWhere("m")}
	conditions, args := appendSourceFilter(conditions, nil, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	return " AND EXISTS (SELECT 1 FROM messages m WHERE m.id = v.message_id AND " + strings.Join(conditions, " AND ") + ")", args
}

// A merge can copy either field independently. With Bcc history, require
// the exact fallback value on a visible envelope, even outside the matches.
func conversationVisibleField(alias, scope, match, value string) string {
	return fmt.Sprintf(`CASE WHEN NOT EXISTS (
		SELECT 1 FROM message_recipients b WHERE b.participant_id = %[1]s.id AND b.recipient_type = 'bcc'
	) OR EXISTS (
		SELECT 1 FROM message_recipients v
		WHERE v.participant_id = %[1]s.id AND v.recipient_type IN ('from','to','cc')
		  AND %[2]s%[3]s
	) THEN %[4]s END`, alias, match, scope, value)
}

func conversationParticipantFields(alias, scope string) (email, name string) {
	email = conversationVisibleField(alias, scope, "LOWER(TRIM(v.email_address)) = LOWER(TRIM("+alias+".email_address))",
		"NULLIF(TRIM("+eligibleParticipantEmailExpr(alias)+"), '')")
	name = conversationVisibleField(alias, scope, "TRIM(v.display_name) = TRIM("+alias+".display_name)",
		eligibleDisplayNameExpr(alias+".id", alias+".display_name"))
	return email, name
}

// Rank narrow keys once. The extra candidate only determines has_more.
// Join the three roles inline. Expanding another CTE after the metadata
// predicates can exhaust SQLite's cursor limit.
// A missing From row uses sender_id and preserves hits without participants.
func (e *SQLiteEngine) conversationSearchSQL(join, where, rank, scope string) string {
	email, name := conversationParticipantFields("p", scope)
	representative := "id"
	if rank != "0" {
		representative = "FIRST_VALUE(id) OVER (PARTITION BY cid ORDER BY score, instant DESC NULLS LAST, id DESC)"
	}
	return fmt.Sprintf(`
		WITH hits AS MATERIALIZED (
			SELECT m.id, m.conversation_id AS cid, %s AS instant, %s AS score
			FROM messages m %s WHERE %s
		), ranked AS MATERIALIZED (
			SELECT id, cid, instant,
				ROW_NUMBER() OVER (PARTITION BY cid ORDER BY instant DESC NULLS LAST, id DESC) AS rn,
				%s AS rep,
				COUNT(*) OVER (PARTITION BY cid) AS n
			FROM hits
		), candidates AS (
			SELECT id, cid, instant, rep, n FROM ranked WHERE rn = 1
			ORDER BY instant DESC NULLS LAST, id DESC LIMIT ? OFFSET ?
		), page AS MATERIALIZED (
			SELECT *, COUNT(*) OVER () > ? AS more FROM candidates
			ORDER BY instant DESC NULLS LAST, id DESC LIMIT ?
		), occurrences AS (
			SELECT page.id, page.instant, page.rep, page.n, page.more, r.rn, roles.priority,
				COALESCE(mr.participant_id, m.sender_id) AS participant_id,
				CASE WHEN roles.kind = 'from' AND mr.is_relayed THEN COALESCE(TRIM(mr.email_address), '') END AS relay_address,
				CASE WHEN NULLIF(TRIM(mr.email_address), '') IS NOT NULL AND %s THEN TRIM(mr.email_address) END AS occurrence_address,
				CASE WHEN NULLIF(TRIM(mr.display_name), '') IS NOT NULL AND %s THEN TRIM(mr.display_name) END AS occurrence_name
			FROM page JOIN ranked r ON r.cid = page.cid JOIN messages m ON m.id = r.id
			CROSS JOIN (SELECT 'from' AS kind, 0 AS priority UNION ALL SELECT 'to', 1 UNION ALL SELECT 'cc', 2) roles
			LEFT JOIN message_recipients mr ON mr.message_id = r.id AND mr.recipient_type = roles.kind
			WHERE roles.kind = 'from' OR mr.participant_id IS NOT NULL
		), actors AS (
			SELECT id, instant, rep, n, more, participant_id, relay_address,
				MIN(occurrence_address) AS occurrence_address, MIN(occurrence_name) AS occurrence_name,
				MIN(rn) AS first_seen, MIN(priority) AS priority
			FROM occurrences GROUP BY id, instant, rep, n, more, participant_id, relay_address
		)
		SELECT a.rep, a.n, a.more, newest.sent_at,
			CASE WHEN a.relay_address IS NOT NULL THEN COALESCE(NULLIF(a.relay_address, ''), a.occurrence_name, '')
				ELSE COALESCE(a.occurrence_address, %s, %s, NULLIF(%s, ''), %s, a.occurrence_name, '') END
		FROM actors a JOIN messages newest ON newest.id = a.id
		LEFT JOIN participants p ON p.id = a.participant_id
		ORDER BY a.instant DESC NULLS LAST, a.id DESC, a.first_seen, a.priority, a.participant_id, a.relay_address`,
		e.dialect.DateOrderExpression("m.sent_at"), rank, join, where, representative,
		store.FullParticipantValueWhere("mr.participant_id", "'email'", "mr.email_address"),
		store.FullParticipantNameWhere("mr.participant_id", "mr.display_name"),
		email, name, eligibleParticipantPhoneExpr("p"), identityindex.ParticipantIdentifierExpr("p", ""))
}

func conversationRepresentativesSQL(where, scope string) string {
	email, name := conversationParticipantFields("p_sender", scope)
	sender := fmt.Sprintf(`COALESCE(%s, %s, CASE WHEN %s THEN TRIM(mr_from.email_address) END, '')`,
		identityindex.RelayAddressSubquery("m.id", "message_recipients"), email,
		store.FullParticipantValueWhere("p_sender.id", "'email'", "mr_from.email_address"))
	return searchResultsSQLWithSender("SELECT m.id FROM messages m WHERE "+where+" LIMIT ? OFFSET ?", sender, recipientNameWithFallbacks("mr_from", "p_sender", name, email))
}

func (e *SQLiteEngine) searchConversations(ctx context.Context, conditions []string, args []any, join string, terms []string, body bool, limit, offset int) (*SearchFastResult, error) {
	rank, args := e.conversationRank(ctx, join, terms, args, body)
	scope, scopeArgs := e.conversationEvidenceScope(ctx)
	query := e.conversationSearchSQL(join, strings.Join(conditions, " AND "), rank, scope)
	args = append(args, limit+1, offset, limit, limit)
	rows, err := e.queryContext(ctx, query, slices.Concat(args, scopeArgs, scopeArgs)...)
	if err != nil {
		return nil, fmt.Errorf("group search by conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := &SearchFastResult{Conversations: []ConversationHit{}, TotalCount: -1}
	var ids []int64
	byID := make(map[int64]int)
	for rows.Next() {
		var id, count int64
		var newest sql.NullTime
		var label string
		if err := rows.Scan(&id, &count, &result.HasMore, &newest, &label); err != nil {
			return nil, fmt.Errorf("scan conversation participants: %w", err)
		}
		if _, ok := byID[id]; !ok {
			byID[id] = len(result.Conversations)
			ids = append(ids, id)
			hit := ConversationHit{NewestMatchAt: newest.Time, MatchedCount: count, Participants: []string{}}
			result.Conversations = append(result.Conversations, hit)
		}
		if strings.TrimSpace(label) != "" {
			hit := &result.Conversations[byID[id]]
			hit.Participants = append(hit.Participants, label)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return result, nil
	}
	// Chunk large local pages without splitting the body context budget.
	var representatives []MessageSummary
	for chunk := range slices.Chunk(ids, inListChunkSize) {
		// Sender email, then the name and email fallbacks, precede the ID filter.
		conditions, args := appendIDFilter(nil, slices.Concat(scopeArgs, scopeArgs, scopeArgs), "m.id", nil, chunk)
		query := conversationRepresentativesSQL(strings.Join(conditions, " AND "), scope)
		page, err := e.readSearchResults(ctx, query, append(args, len(chunk), 0))
		if err != nil {
			return nil, err
		}
		representatives = append(representatives, page...)
	}
	if body {
		// Counts and participants trust the body index. Only representatives
		// enter the bounded canonical-body check and excerpt budget.
		if err := e.attachMessageBodySearchContexts(ctx, representatives, terms); err != nil {
			return nil, fmt.Errorf("extract message body contexts: %w", err)
		}
	}
	for _, msg := range representatives {
		result.Conversations[byID[msg.ID]].MessageSummary = msg
	}
	return result, nil
}
