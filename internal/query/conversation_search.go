package query

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
)

// ConversationHit represents the best-ranked match. Dates, counts, and participants
// cover every visible message in the conversation.
type ConversationHit struct {
	MessageSummary

	NewestAt              time.Time `json:"newest_at"`
	MessageCount          int64     `json:"message_count"`
	Participants          []string  `json:"participants"`
	ParticipantMessageIDs []int64   `json:"-"`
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
		conditions, args = e.appendSearchScope(ctx, conditions, args, q)
		terms := q.TextTerms
		if q.HasOR() {
			// Branches match independently, with no shared FTS score.
			terms = nil
		}
		return e.searchConversations(ctx, conditions, args, join, terms, searchMessageVisibilityWhere("m", q), false, q.SortRelevance && !q.HasOR(), q.IncludeCold, limit, offset)
	})
}

func (e *SQLiteEngine) SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	return e.withConversationSnapshot(ctx, func(ctx context.Context) (*SearchFastResult, error) {
		conditions, args, join := e.fastSearchParts(ctx, q, filter)
		return e.searchConversations(ctx, conditions, args, join, nil, store.LiveMessagesWhere("m", q.HideDeleted || filter.HideDeletedFromSource), false, false, q.IncludeCold, limit, offset)
	})
}

func (e *SQLiteEngine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	return e.withConversationSnapshot(ctx, func(ctx context.Context) (*SearchFastResult, error) {
		conditions, args, join, err := e.bodySearchParts(ctx, q)
		if err != nil {
			return nil, err
		}
		return e.searchConversations(ctx, conditions, args, join, q.TextTerms, searchMessageVisibilityWhere("m", q), true, false, q.IncludeCold, limit, offset)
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

// Rank narrow keys once. The extra candidate only determines has_more.
// Join the three roles inline. Expanding another CTE after the metadata
// predicates can exhaust SQLite's cursor limit.
// A missing From row uses sender_id and preserves hits without participants.
func (e *SQLiteEngine) conversationSearchSQL(join, where, rank, visibility string, includeCold bool) string {
	instant := "m.sent_at"
	if e.dialect.FTSJoin() != "" {
		instant = sqliteutil.TimestampKeyFunction + "(m.sent_at)"
	}
	representative := "id"
	if rank != "0" {
		representative = "FIRST_VALUE(id) OVER (PARTITION BY cid ORDER BY score, instant DESC NULLS LAST, id DESC)"
	}
	occAddrEligible := store.FullParticipantValueWhere("mr.participant_id", "'email'", "mr.email_address")
	occNameEligible := store.FullParticipantNameWhere("mr.participant_id", "mr.display_name")
	emailExpr := eligibleParticipantEmailExpr("p")
	nameExpr := eligibleParticipantNameExpr("p")
	if includeCold {
		occAddrEligible = "TRUE"
		occNameEligible = "TRUE"
		emailExpr = rawParticipantEmailExpr("p")
		nameExpr = rawParticipantNameExpr("p")
	}
	return fmt.Sprintf(`
		WITH hits AS MATERIALIZED (
			SELECT m.id, m.conversation_id AS cid, %s AS instant, %s AS score
			FROM messages m %s WHERE %s
		), ranked AS MATERIALIZED (
			SELECT id, cid, instant,
				ROW_NUMBER() OVER (PARTITION BY cid ORDER BY instant DESC NULLS LAST, id DESC) AS rn,
				%s AS rep, MIN(score) OVER (PARTITION BY cid) AS best
			FROM hits
		), candidates AS (
			SELECT id, cid, rep, ROW_NUMBER() OVER (ORDER BY CASE WHEN ? THEN best END, instant DESC NULLS LAST, id DESC) AS pos
			FROM ranked WHERE rn = 1 ORDER BY pos LIMIT ? OFFSET ?
		), page AS MATERIALIZED (
			SELECT *, COUNT(*) OVER () > ? AS more FROM candidates
			ORDER BY pos LIMIT ?
		), members AS (
			SELECT page.*, m.id AS message_id, m.sender_id, m.is_from_me,
				COUNT(*) OVER (PARTITION BY page.cid) AS n,
				ROW_NUMBER() OVER chronology AS rn, FIRST_VALUE(m.id) OVER chronology AS newest_id
			FROM page JOIN messages m ON m.conversation_id = page.cid WHERE %s
			WINDOW chronology AS (PARTITION BY page.cid ORDER BY %s DESC NULLS LAST, m.id DESC)
		), occurrences AS (
			SELECT page.id, page.message_id, page.newest_id, page.pos, page.rep, page.n, page.more, page.rn, roles.priority,
				CASE WHEN roles.kind = 'from' AND page.is_from_me THEN 1 ELSE 0 END AS sent_by_me,
				COALESCE(mr.participant_id, page.sender_id) AS participant_id,
				CASE WHEN roles.kind = 'from' AND mr.is_relayed THEN COALESCE(TRIM(mr.email_address), '') END AS relay_address,
				CASE WHEN NULLIF(TRIM(mr.email_address), '') IS NOT NULL AND %s THEN TRIM(mr.email_address) END AS occurrence_address,
				CASE WHEN NULLIF(TRIM(mr.display_name), '') IS NOT NULL AND %s THEN TRIM(mr.display_name) END AS occurrence_name
			FROM members page
			CROSS JOIN (SELECT 'from' AS kind, 0 AS priority UNION ALL SELECT 'to', 1 UNION ALL SELECT 'cc', 2) roles
			LEFT JOIN message_recipients mr ON mr.message_id = page.message_id AND mr.recipient_type = roles.kind
			WHERE roles.kind = 'from' OR mr.participant_id IS NOT NULL
		), actors AS (
			SELECT id, MIN(message_id) AS message_id, newest_id, pos, rep, n, more, participant_id, relay_address,
				MIN(occurrence_address) AS occurrence_address, MIN(occurrence_name) AS occurrence_name,
				MAX(sent_by_me) AS sent_by_me, MIN(rn) AS first_seen, MIN(priority) AS priority
			FROM occurrences GROUP BY id, newest_id, pos, rep, n, more, participant_id, relay_address
		)
		SELECT a.rep, a.n, a.more, newest.sent_at, a.message_id,
			CASE WHEN a.relay_address IS NOT NULL THEN COALESCE(NULLIF(a.relay_address, ''), a.occurrence_name, '')
				ELSE COALESCE(a.occurrence_address, NULLIF(%s, ''), NULLIF(%s, ''), a.occurrence_name, '') END
		FROM actors a JOIN messages newest ON newest.id = a.newest_id
		LEFT JOIN participants p ON p.id = a.participant_id
		ORDER BY a.pos, a.sent_by_me, a.first_seen, a.priority, a.participant_id, a.relay_address`,
		instant, rank, join, where, representative, visibility, instant,
		occAddrEligible, occNameEligible, emailExpr, nameExpr)
}

func (e *SQLiteEngine) searchConversations(ctx context.Context, conditions []string, args []any, join string, terms []string, visibility string, body, relevance, includeCold bool, limit, offset int) (*SearchFastResult, error) {
	rank, args := e.conversationRank(ctx, join, terms, args, body)
	// The page already selected eligible conversations, including cold rooms
	// when requested. Reapply only visibility rules that can vary by message.
	visible, scopeArgs := appendSourceFilter([]string{visibility}, nil, "m.", nil, sourcescope.IDs(ctx))
	visible, scopeArgs = e.appendIncomingScope(ctx, visible, scopeArgs)
	query := e.conversationSearchSQL(join, strings.Join(conditions, " AND "), rank, strings.Join(visible, " AND "), includeCold)
	args = append(args, relevance, limit+1, offset, limit, limit)
	rows, err := e.QueryContext(ctx, query, append(args, scopeArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("group search by conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := &SearchFastResult{Conversations: []ConversationHit{}, TotalCount: -1}
	var ids []int64
	byID := make(map[int64]int)
	for rows.Next() {
		var id, count, messageID int64
		var newest sql.NullTime
		var label string
		if err := rows.Scan(&id, &count, &result.HasMore, &newest, &messageID, &label); err != nil {
			return nil, fmt.Errorf("scan conversation participants: %w", err)
		}
		if _, ok := byID[id]; !ok {
			byID[id] = len(result.Conversations)
			ids = append(ids, id)
			hit := ConversationHit{MessageCount: count, Participants: []string{}}
			// PostgreSQL can return the zero instant in the host's local zone.
			// Keep the UTC zero value for unknown dates and preserve known offsets.
			if !newest.Time.IsZero() {
				hit.NewestAt = newest.Time
			}
			result.Conversations = append(result.Conversations, hit)
		}
		if strings.TrimSpace(label) != "" {
			result.Conversations[byID[id]].addParticipant(messageID, label)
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
		conditions, args := appendIDFilter(nil, nil, "m.id", nil, chunk)
		page, err := e.executeSearchQueryWithCold(ctx, conditions, args, "", len(chunk), 0, MessageSorting{}, includeCold)
		if err != nil {
			return nil, err
		}
		representatives = append(representatives, page...)
	}
	if body {
		// Only representatives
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

func (hit *ConversationHit) addParticipant(messageID int64, label string) {
	hit.Participants = append(hit.Participants, label)
	hit.ParticipantMessageIDs = append(hit.ParticipantMessageIDs, messageID)
}
