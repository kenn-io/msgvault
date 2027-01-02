package analytics

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"slices"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
)

// ArchiveWhileCacheEmpty lets the first sync list saved mail before the
// first nonempty cache is published. Paging works only while the archive isn't
// changing.
func (e *Engine) ArchiveWhileCacheEmpty() *LiveExploreEngine {
	if e.live == nil {
		return nil
	}
	state, err := cachepub.ReadCacheSyncState(e.AnalyticsDir())
	if err != nil || state.LastMessageID != 0 {
		return nil
	}
	return e.live
}

// AddNewMail adds saved email to the newest page and returns the number of
// rows shown that aren't in the cache. Pass match IDs, or nil without a search.
func (e *Engine) AddNewMail(ctx context.Context, page *query.ExploreResponse, limit int, matches []int64) (int, error) {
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
	ids, err := e.live.newMailIDs(ctx, state.LastMessageID, limit+1, matches)
	if err != nil || len(ids) == 0 || len(ids) > limit {
		return 0, err
	}
	fresh, err := e.live.Explore(ctx, query.ExploreRequest{
		Context: query.Context{Kinds: []query.EntryKind{query.EntryEmail}},
		Search:  query.SearchSpec{Mode: query.SearchFullText, CandidateMessageIDs: ids, LexicalIndexRevision: revision},
		Page:    query.PageSpec{Limit: limit},
	})
	if err != nil {
		return 0, err
	}

	if overlap, err := e.hasCachedMail(ctx, fresh.Rows, state.LastMessageID); err != nil || overlap {
		return 0, err
	}
	return mergeNewMail(page, fresh.Rows, limit), nil
}

// A purge and resync can give a cached key a new archive ID. Keep the
// entire cached list if that key occurs on any page, including later ones.
// Ignore newer IDs if another cache was published after reading the page.
func (e *Engine) hasCachedMail(ctx context.Context, rows []query.EntryRow, lastMessageID int64) (bool, error) {
	release, err := e.AcquireCacheRead(ctx)
	if err != nil {
		return false, err
	}
	defer release()
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = row.Key
	}
	var overlap bool
	err = e.DB().QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM (SELECT id AS message_id, source_id, source_message_id FROM messages)
			WHERE message_id <= ? AND `+query.SQLMessageEntryKeyExpr("")+` IN (SELECT UNNEST(?::VARCHAR[]))
		)`, lastMessageID, keys).Scan(&overlap)
	return overlap, err
}

func mergeNewMail(page *query.ExploreResponse, fresh []query.EntryRow, limit int) int {
	rows := page.Rows
	for _, row := range fresh {
		row.NotInCache = true
		rows = append(rows, row)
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

func (e *LiveExploreEngine) newMailIDs(ctx context.Context, after int64, limit int, matches []int64) ([]int64, error) {
	email, args := query.SQLiteMessageTypeCondition("m", []string{query.MessageTypeEmail})
	if matches != nil {
		encoded, err := json.Marshal(matches)
		if err != nil {
			return nil, err
		}
		// Unary + keeps SQLite on the m.id > ? range instead of looking up every match.
		email += " AND +m.id IN (SELECT value FROM json_each(?))"
		args = append(args, string(encoded))
	}
	rows, err := e.QueryContext(ctx, `
		SELECT m.id FROM messages m
		WHERE `+email+` AND m.id > ? AND m.sent_at IS NOT NULL AND m.deleted_at IS NULL
		LIMIT ?`, append(args, after, limit)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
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
