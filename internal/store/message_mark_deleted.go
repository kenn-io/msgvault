package store

import (
	"context"
	"fmt"
	"slices"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// SetMessagesDeletedFromSourceByID marks messages deleted at the source by
// internal ID, or clears the mark when deleted is false. It changes nothing
// unless every ID names an archived message, executing the check and updates
// in a single transaction.
func (s *Store) SetMessagesDeletedFromSourceByID(ctx context.Context, messageIDs []int64, deleted bool) error {
	if len(messageIDs) == 0 {
		return nil
	}
	uniqueIDs := slices.Clone(messageIDs)
	slices.Sort(uniqueIDs)
	uniqueIDs = slices.Compact(uniqueIDs)
	return s.withTxContext(withSQLiteWriter(ctx), func(tx *loggedTx) error {
		found := 0
		err := queryInChunksContext(ctx, tx, uniqueIDs, nil,
			`SELECT id FROM messages WHERE id IN (%s)`,
			func(rows *sqltrace.Rows) error {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				found++
				return nil
			})
		if err != nil {
			return fmt.Errorf("look up messages to mark: %w", err)
		}
		if found != len(uniqueIDs) {
			return fmt.Errorf("%d of %d message IDs are not in the archive; nothing changed", len(uniqueIDs)-found, len(uniqueIDs))
		}
		if deleted {
			return execInChunksContext(ctx, tx, uniqueIDs, nil,
				fmt.Sprintf(`UPDATE messages SET deleted_from_source_at = %s WHERE id IN (%%s) AND deleted_from_source_at IS NULL`, s.dialect.Now()))
		}
		for _, id := range uniqueIDs {
			if err := s.clearMessageDeletedFromSourceTx(ctx, tx, `id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
}
