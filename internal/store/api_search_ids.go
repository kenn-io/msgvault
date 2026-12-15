package store

import (
	"context"
	"fmt"

	"go.kenn.io/msgvault/internal/search"
)

// SearchMessageIDsQueryContext resolves a bounded candidate pool without hydrating messages.
// Total is exact up to limit; limit+1 indicates more matches.
func (s *Store) SearchMessageIDsQueryContext(
	ctx context.Context, q *search.Query, limit int,
) ([]int64, int64, error) {
	return s.searchMessageIDsQuery(ctx, q, limit, s.ftsSearchReadyContext(ctx))
}

func (s *Store) searchMessageIDsQuery(
	ctx context.Context, q *search.Query, limit int, ftsAvailable bool,
) ([]int64, int64, error) {
	plan := s.buildMessageSearchSQL(ctx, q, ftsAvailable)
	total, err := s.cappedMessageSearchCount(ctx, plan, limit)
	if err != nil {
		if plan.fts && ctx.Err() == nil {
			return s.searchMessageIDsQuery(ctx, q, limit, false)
		}
		return nil, 0, fmt.Errorf("count search candidates: %w", err)
	}
	order := ""
	if total > int64(limit) {
		plan = s.newestMessageSearchPlan(ctx, q, ftsAvailable, true)
		order = " ORDER BY " + plan.orderBy
	}
	from := " FROM messages m" + plan.indexHint + " " + plan.join + " WHERE " + plan.where
	args := append(append([]any{}, plan.args...), limit)
	rows, err := s.db.QueryContext(
		ctx, "SELECT m.id"+from+order+" LIMIT ?", args...,
	)
	if err != nil {
		if plan.fts && ctx.Err() == nil {
			return s.searchMessageIDsQuery(ctx, q, limit, false)
		}
		return nil, 0, fmt.Errorf("query search candidates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, 0, fmt.Errorf("scan search candidate: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate search candidates: %w", err)
	}
	return ids, total, nil
}
