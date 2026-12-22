package query

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/explorecatalog"
)

// SavedViewScopeCount counts visible logical entries for one explicit selector.
type SavedViewScopeCount struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// Render only parsed integers, as for lexical candidate IDs. IN lists avoid
// SQLite's expression depth and bind limits on large selections.
func scopeIDList(scope []explorecatalog.ScopeValue, sources bool) string {
	var ids []byte
	for _, item := range scope {
		if item.IsSource != sources {
			continue
		}
		if len(ids) > 0 {
			ids = append(ids, ',')
		}
		ids = strconv.AppendInt(ids, item.ID, 10)
	}
	return string(ids)
}

func conversationScopeCondition(scope []explorecatalog.ScopeValue, prefix string) string {
	var parts []string
	if ids := scopeIDList(scope, true); ids != "" {
		parts = append(parts, prefix+"source_id IN ("+ids+")")
	}
	if ids := scopeIDList(scope, false); ids != "" {
		parts = append(parts, prefix+"conversation_id IN ("+ids+")")
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, " OR ") + ")"
}

func (e *DuckDBEngine) collectScopeCounts(ctx context.Context, request ExploreRequest, conditions string, args []any) error {
	if request.CollectScopeCounts == nil || len(request.Context.ConversationScope) == 0 {
		return nil
	}
	keys := buildExploreNarrowFilteredClassifiedCTE(conditions, "NULL::BIGINT") + exploreLogicalEntryKeysCTE() + ")"
	return request.collectScopeCounts(ctx, e.db.QueryContext, keys, "logical_entry_keys", args)
}

// Count once over the same filtered keys as the listing. Collapse unselected
// conversations into one bucket per source, even for a whole-account view.
// Overlapping selectors each receive credit without duplicating result rows.
func (r ExploreRequest) collectScopeCounts(ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error), keys, table string, args []any,
) error {
	scope := r.Context.ConversationScope
	room := "NULL"
	if ids := scopeIDList(scope, false); ids != "" {
		room = "CASE WHEN conversation_id IN (" + ids + ") THEN conversation_id END"
	}
	rows, err := query(ctx, keys+" SELECT source_id, "+room+", COUNT(*) FROM "+table+" GROUP BY 1, 2", args...)
	if err != nil {
		return fmt.Errorf("count conversation scope: %w", err)
	}
	defer func() { _ = rows.Close() }()
	sources, conversations := map[int64]int64{}, map[int64]int64{}
	for rows.Next() {
		var source, count int64
		var conversation sql.NullInt64
		if err := rows.Scan(&source, &conversation, &count); err != nil {
			return fmt.Errorf("scan conversation scope: %w", err)
		}
		sources[source] += count
		if conversation.Valid {
			conversations[conversation.Int64] += count
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate conversation scope: %w", err)
	}
	counts := make([]SavedViewScopeCount, len(scope))
	for i, item := range scope {
		count := conversations[item.ID]
		if item.IsSource {
			count = sources[item.ID]
		}
		counts[i] = SavedViewScopeCount{Value: item.Value, Count: count}
	}
	r.CollectScopeCounts(counts)
	return nil
}
