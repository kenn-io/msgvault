package analytics

import (
	"cmp"
	"context"
	"slices"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
)

// AddNewMail adds saved email to the newest unfiltered page and returns
// the number of rows shown that aren't in the cache.
func (e *Engine) AddNewMail(ctx context.Context, page *query.ExploreResponse, limit int) (int, error) {
	if e.live == nil {
		return 0, nil
	}
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil || state.Revision() != page.CacheRevision {
		return 0, err
	}
	ctx, release, revision, err := e.live.BeginExploreSnapshot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	// Later pages only read the cache. Don't show a partial batch.
	ids, err := e.live.newMailIDs(ctx, state.LastMessageID, limit+1)
	if err != nil || len(ids) == 0 || len(ids) > limit {
		return 0, err
	}
	fresh, err := e.live.explore(ctx, query.ExploreRequest{
		Context: query.Context{Kinds: []query.EntryKind{query.EntryEmail}},
		Search:  query.SearchSpec{Mode: query.SearchFullText, CandidateMessageIDs: ids, LexicalIndexRevision: revision},
		Page:    query.PageSpec{Limit: limit},
	}, true)
	if err != nil {
		return 0, err
	}

	if err := e.keepCachedCounterparts(ctx, fresh.Rows); err != nil {
		return 0, err
	}
	return mergeNewMail(page, fresh.Rows, limit), nil
}

// Open person reads the published cache. A first-time sender may not have
// a profile there yet, even though the archive already knows their ID.
func (e *Engine) keepCachedCounterparts(ctx context.Context, rows []query.EntryRow) error {
	var ids []int64
	for _, row := range rows {
		if id := row.CounterpartParticipantID; id != nil {
			ids = append(ids, *id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	release, err := e.AcquireCacheRead(ctx)
	if err != nil {
		return err
	}
	defer release()
	people, err := e.DB().QueryContext(ctx, "SELECT id FROM participants WHERE id IN (SELECT UNNEST(?::BIGINT[]))", ids)
	if err != nil {
		return err
	}
	defer people.Close()
	known := make(map[int64]bool, len(ids))
	for people.Next() {
		var id int64
		if err := people.Scan(&id); err != nil {
			return err
		}
		known[id] = true
	}
	for i, row := range rows {
		if id := row.CounterpartParticipantID; id != nil && !known[*id] {
			rows[i].CounterpartParticipantID = nil
		}
	}
	return people.Err()
}

func mergeNewMail(page *query.ExploreResponse, fresh []query.EntryRow, limit int) int {
	// A purge and resync can give the same provider key a new archive ID.
	cached := make(map[string]bool, len(page.Rows))
	for _, row := range page.Rows {
		cached[row.Key] = true
	}
	rows := slices.Clone(page.Rows)
	for _, row := range fresh {
		if !cached[row.Key] {
			row.NotInCache = true
			rows = append(rows, row)
		}
	}
	// Match exploreEntryOrder, including ties across sources.
	slices.SortFunc(rows, func(a, b query.EntryRow) int {
		return cmp.Or(b.OccurredAt.Compare(a.OccurredAt), cmp.Compare(a.SourceID, b.SourceID), cmp.Compare(a.Key, b.Key))
	})
	page.Rows = rows[:min(limit, len(rows))]
	added := 0
	for _, row := range page.Rows {
		if row.NotInCache {
			added++
		}
	}
	return added
}

func (e *LiveExploreEngine) newMailIDs(ctx context.Context, after int64, limit int) ([]int64, error) {
	email, args := query.SQLiteMessageTypeCondition("m", []string{query.MessageTypeEmail})
	rows, err := e.QueryContext(ctx, `
		SELECT m.id FROM messages m
		WHERE `+email+` AND m.id > ? AND m.sent_at IS NOT NULL
		LIMIT ?`, append(args, after, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
