package query

import (
	"context"
	"database/sql"
	"fmt"
)

// SavedViewScopeCount counts visible logical entries for one explicit selector.
type SavedViewScopeCount struct {
	Value string `json:"value"`
	Count int64  `json:"count"`
}

// ReadScopeCounts counts the same filtered keys as the listing. It groups
// unselected conversations into one bucket per source, even for a whole-account view.
// Overlapping selectors each receive credit without duplicating result rows.
func (r ExploreRequest) ReadScopeCounts(ctx context.Context,
	query func(context.Context, string, ...any) (*sql.Rows, error), keys, table string, args []any,
) error {
	scope := r.Context.ConversationScope
	room := "NULL"
	if ids := scope.IDList(false); ids != "" {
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
