package query

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// ConversationHit represents the newest matching message. Counts and
// participants cover only the matching messages visible to this search.
type ConversationHit struct {
	MessageSummary
	MatchedCount int64    `json:"matched_count"`
	Participants []string `json:"participants"`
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

// ConversationSearcher groups each search's own filtered population before
// pagination. Only metadata search takes an independent view filter.
type ConversationSearcher interface {
	SearchConversations(ctx context.Context, q *search.Query, limit, offset int) ([]ConversationHit, error)
	SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error)
	SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error)
}

func (e *SQLiteEngine) SearchConversations(ctx context.Context, q *search.Query, limit, offset int) ([]ConversationHit, error) {
	conditions, args, join := e.buildSearchQueryParts(ctx, q)
	conditions, args = appendSourceFilter(conditions, args, "m.", nil, sourcescope.IDs(ctx))
	conditions, args = e.appendIncomingScope(ctx, conditions, args)
	return e.searchConversations(ctx, conditions, args, join, nil, limit, offset)
}

func (e *SQLiteEngine) SearchFastConversations(ctx context.Context, q *search.Query, filter MessageFilter, limit, offset int) (*SearchFastResult, error) {
	conditions, args, join := e.fastSearchParts(ctx, q, filter)
	hits, err := e.searchConversations(ctx, conditions, args, join, nil, limit, offset)
	if err != nil {
		return nil, err
	}
	return &SearchFastResult{Conversations: hits, TotalCount: -1}, nil
}

func (e *SQLiteEngine) SearchBodyConversations(ctx context.Context, q *search.Query, limit, offset int) (*SearchFastResult, error) {
	conditions, args, join, err := e.bodySearchParts(ctx, q)
	if err != nil {
		return nil, err
	}
	hits, err := e.searchConversations(ctx, conditions, args, join, q.TextTerms, limit, offset)
	if err != nil {
		return nil, err
	}
	return &SearchFastResult{Conversations: hits, TotalCount: -1}, nil
}

// Rank narrow keys once. Join recipients only for the selected page so
// multiple recipients never inflate a conversation's message count.
func (e *SQLiteEngine) conversationSearchSQL(join, where string) string {
	return fmt.Sprintf(`
		WITH hits AS MATERIALIZED (
			SELECT m.id, m.conversation_id AS cid, %s AS instant
			FROM messages m %s WHERE %s
		), ranked AS MATERIALIZED (
			SELECT id, cid, instant,
				ROW_NUMBER() OVER (PARTITION BY cid ORDER BY instant DESC NULLS LAST, id DESC) AS rn,
				COUNT(*) OVER (PARTITION BY cid) AS n
			FROM hits
		), page AS (
			SELECT id, cid, instant, n FROM ranked WHERE rn = 1
			ORDER BY instant DESC NULLS LAST, id DESC LIMIT ? OFFSET ?
		)
		SELECT page.id, page.n, %s, %s, %s, %s, %s, %s
		FROM page
		JOIN ranked r ON r.cid = page.cid
		JOIN messages m ON m.id = r.id
		%s
		LEFT JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type IN ('to','cc')
		LEFT JOIN participants p ON p.id = mr.participant_id
		ORDER BY page.instant DESC NULLS LAST, page.id DESC, r.rn, mr.id`,
		e.dialect.DateOrderExpression("m.sent_at"), join, where,
		eligibleSenderEmailExpr("p_sender"), eligibleRecipientNameExpr("mr_from", "p_sender"), eligibleParticipantPhoneExpr("p_sender"),
		eligibleParticipantEmailExpr("p"), eligibleRecipientNameExpr("mr", "p"), eligibleParticipantPhoneExpr("p"),
		sqliteSenderJoin)
}

func (e *SQLiteEngine) searchConversations(ctx context.Context, conditions []string, args []any, join string, bodyTerms []string, limit, offset int) ([]ConversationHit, error) {
	rows, err := e.queryContext(ctx, e.conversationSearchSQL(join, strings.Join(conditions, " AND ")), append(args, limit, offset)...)
	if err != nil {
		return nil, fmt.Errorf("group search by conversation: %w", err)
	}
	defer func() { _ = rows.Close() }()

	hits := []ConversationHit{}
	seen := make(map[string]bool)
	var ids []any
	byID := make(map[int64]int)
	for rows.Next() {
		var id, count int64
		var fromEmail, fromName, fromPhone, email, name, phone string
		if err := rows.Scan(&id, &count, &fromEmail, &fromName, &fromPhone, &email, &name, &phone); err != nil {
			return nil, fmt.Errorf("scan conversation participants: %w", err)
		}
		if _, ok := byID[id]; !ok {
			byID[id] = len(hits)
			ids = append(ids, id)
			hits = append(hits, ConversationHit{MatchedCount: count, Participants: []string{}})
			clear(seen)
		}
		hit := &hits[len(hits)-1]
		for _, label := range []string{participantLabel(fromEmail, fromName, fromPhone), participantLabel(email, name, phone)} {
			if label != "" && !seen[label] {
				seen[label] = true
				hit.Participants = append(hit.Participants, label)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return hits, nil
	}
	// Local CLI pages can exceed the database parameter limit. Chunk only
	// hydration, keeping the request-wide body context budget intact.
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
	if len(bodyTerms) != 0 {
		if err := e.attachMessageBodySearchContexts(ctx, representatives, bodyTerms); err != nil {
			return nil, fmt.Errorf("extract message body contexts: %w", err)
		}
	}
	for _, msg := range representatives {
		hits[byID[msg.ID]].MessageSummary = msg
	}
	return hits, nil
}
