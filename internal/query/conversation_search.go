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

// SenderLabel picks the same address or display name as the search table.
func (m MessageSummary) SenderLabel() string {
	return participantLabel(m.FromEmail, m.FromName, m.FromPhone)
}

func participantLabel(email, name, phone string) string {
	for _, value := range []string{email, name, phone} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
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
	conditions, args, join := e.buildSearchQueryParts(ctx, q)
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	terms := q.TextTerms
	if q.HasOR() {
		// Branches match independently, with no shared FTS score.
		terms = nil
	}
	return e.searchConversations(ctx, conditions, args, join, terms, false, limit, offset)
}

func (e *SQLiteEngine) SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	conditions, args, join := e.fastSearchParts(ctx, q, filter)
	return e.searchConversations(ctx, conditions, args, join, nil, false, limit, offset)
}

func (e *SQLiteEngine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	conditions, args, join, err := e.bodySearchParts(ctx, q)
	if err != nil {
		return nil, err
	}
	return e.searchConversations(ctx, conditions, args, join, q.TextTerms, true, limit, offset)
}

// Use the store's ascending relevance expression. SQLite's MATCH binds the
// score to the joined FTS cursor. PostgreSQL ranks the inline vector and
// needs its own copy of the candidate query before the WHERE arguments.
func (e *SQLiteEngine) conversationRank(ctx context.Context, join string, terms []string, args []any) (string, []any) {
	if join != "" {
		_, _, rank, _ := (&store.SQLiteDialect{}).FTSSearchClause(false, terms)
		return rank, args
	}
	if len(terms) != 0 && e.dialect.FTSJoin() == "" && e.hasFTSTable(ctx) {
		d := &store.PostgreSQLDialect{}
		if arg := d.BuildFTSArg(terms); arg != "" {
			_, _, rank, _ := d.FTSSearchClause(false, terms)
			return rank, append([]any{arg}, args...)
		}
	}
	return "0", args
}

// Rank narrow keys once. The extra candidate only determines has_more.
// Reduce all visible occurrences to one row per identity before formatting.
func (e *SQLiteEngine) conversationSearchSQL(join, where, rank string) string {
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
		), selected AS MATERIALIZED (
			SELECT r.cid, r.id, r.rn FROM ranked r JOIN page ON page.cid = r.cid
		), occurrences AS (
			SELECT s.cid, s.rn, mr.participant_id,
				CASE mr.recipient_type WHEN 'from' THEN 0 WHEN 'to' THEN 1 ELSE 2 END AS role_order
			FROM selected s JOIN message_recipients mr ON mr.message_id = s.id
			WHERE mr.recipient_type IN ('from','to','cc')
			UNION ALL
			SELECT s.cid, s.rn, m.sender_id, 0
			FROM selected s JOIN messages m ON m.id = s.id
			WHERE m.sender_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM message_recipients mr WHERE mr.message_id = s.id AND mr.recipient_type = 'from'
			)
		), actors AS (
			SELECT cid, participant_id, MIN(rn) AS first_seen, MIN(role_order) AS priority
			FROM occurrences GROUP BY cid, participant_id
		)
		SELECT page.cid, page.rep, page.n, page.more, newest.sent_at, %s, %s
		FROM page JOIN messages newest ON newest.id = page.id
		LEFT JOIN actors a ON a.cid = page.cid
		LEFT JOIN participants p ON p.id = a.participant_id
		ORDER BY page.instant DESC NULLS LAST, page.id DESC, a.first_seen, a.priority, a.participant_id`,
		e.dialect.DateOrderExpression("m.sent_at"), rank, join, where, representative,
		eligibleParticipantEmailExpr("p"), eligibleParticipantNameExpr("p"))
}

func (e *SQLiteEngine) searchConversations(ctx context.Context, conditions []string, args []any, join string, terms []string, body bool, limit, offset int) (*SearchFastResult, error) {
	rank, args := e.conversationRank(ctx, join, terms, args)
	// Agent reads already own a snapshot. Keep owner and embedded reads
	// consistent across aggregation, representative hydration and contexts too.
	if store.ReadDBContext(ctx, e.db) == e.db {
		tx, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return nil, fmt.Errorf("begin conversation search: %w", err)
		}
		defer func() { _ = tx.Rollback() }()
		ctx = store.WithReadSnapshotContext(ctx, e.db, tx)
	}
	rows, err := e.queryContext(ctx, e.conversationSearchSQL(join, strings.Join(conditions, " AND "), rank), append(args, limit+1, offset, limit, limit)...)
	if err != nil {
		return nil, fmt.Errorf("group search by conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := &SearchFastResult{Conversations: []ConversationHit{}, TotalCount: -1}
	var ids []any
	byID := make(map[int64]int)
	for rows.Next() {
		var cid, id, count int64
		var newest sql.NullTime
		var email, name string
		if err := rows.Scan(&cid, &id, &count, &result.HasMore, &newest, &email, &name); err != nil {
			return nil, fmt.Errorf("scan conversation participants: %w", err)
		}
		if _, ok := byID[id]; !ok {
			byID[id] = len(result.Conversations)
			ids = append(ids, id)
			hit := ConversationHit{ConversationID: cid, NewestMatchAt: newest.Time, MatchedCount: count, Participants: []string{}}
			result.Conversations = append(result.Conversations, hit)
		}
		if label := participantLabel(email, name, ""); label != "" {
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
		where := "m.id IN (" + strings.Repeat("?,", len(chunk)-1) + "?)"
		page, err := e.executeSearchQuery(ctx, []string{where}, chunk, "", len(chunk), 0)
		if err != nil {
			return nil, err
		}
		if len(page) != len(chunk) {
			return nil, errors.New("conversation search results changed while loading the page")
		}
		representatives = append(representatives, page...)
	}
	if body {
		if err := e.attachMessageBodySearchContexts(ctx, representatives, terms); err != nil {
			return nil, fmt.Errorf("extract message body contexts: %w", err)
		}
	}
	for _, msg := range representatives {
		hit := &result.Conversations[byID[msg.ID]]
		if hit.ConversationID != msg.ConversationID {
			return nil, errors.New("conversation search results changed while loading the page")
		}
		hit.MessageSummary = msg
	}
	return result, nil
}
