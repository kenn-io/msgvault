package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
)

// SetMessagesDeletedFromSourceByID marks messages deleted at the source by
// internal ID, or clears the mark when deleted is false. It changes nothing
// unless every ID names an archived message.
func (s *Store) SetMessagesDeletedFromSourceByID(ctx context.Context, messageIDs []int64, deleted bool) error {
	bySource := make(map[int64][]string)
	found := 0
	err := queryInChunksContext(ctx, s.db, messageIDs, nil,
		`SELECT source_id, source_message_id FROM messages WHERE id IN (%s)`,
		func(rows *loggedRows) error {
			var sourceID int64
			var sourceMessageID string
			if err := rows.Scan(&sourceID, &sourceMessageID); err != nil {
				return err
			}
			bySource[sourceID] = append(bySource[sourceID], sourceMessageID)
			found++
			return nil
		})
	if err != nil {
		return fmt.Errorf("look up messages to mark: %w", err)
	}
	if found != len(messageIDs) {
		return fmt.Errorf("%d of %d message IDs are not in the archive; nothing changed", len(messageIDs)-found, len(messageIDs))
	}
	for _, sourceID := range slices.Sorted(maps.Keys(bySource)) {
		if deleted {
			err = s.MarkMessagesDeletedBatch(ctx, sourceID, bySource[sourceID])
		} else {
			err = s.ClearMessagesDeletedFromSourceBatchContext(ctx, sourceID, bySource[sourceID])
		}
		if err != nil {
			return err
		}
	}
	return nil
}
