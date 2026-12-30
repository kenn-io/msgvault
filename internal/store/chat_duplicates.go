package store

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store/chatdedup"
)

type chatEvidence struct{ *loggedTx }

func (q chatEvidence) PreservesHistory(ctx context.Context, survivor, loser int64) (bool, error) {
	return duplicateMergeHistory(ctx, q.loggedTx, survivor, []int64{loser}, true)
}

// PlanChatDuplicates finds source-wide unambiguous archive-to-live chat copies.
func (s *Store) PlanChatDuplicates(ctx context.Context, sourceID int64) (*chatdedup.Plan, error) {
	var plan *chatdedup.Plan
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		plan, err = chatdedup.Preview(ctx, chatEvidence{tx}, sourceID)
		return err
	})
	return plan, err
}

// HideChatDuplicates revalidates every reviewed pair inside one transaction.
func (s *Store) HideChatDuplicates(ctx context.Context, sourceID int64, batchID string, selections []chatdedup.ChatPairSelection) (int, error) {
	if len(selections) == 0 || strings.TrimSpace(batchID) == "" {
		return 0, errors.New("a batch and reviewed pairs are required")
	}
	count := 0
	err := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		if s.IsPostgreSQL() {
			// Sync writes evidence in separate tables, including direct body and raw
			// upserts. Fail immediately on contention and hold them stable through commit.
			_, err := tx.ExecContext(ctx, `LOCK TABLE conversations, messages, message_bodies, message_raw, attachments, participant_identifiers, source_merge_archive_only_messages, reactions, message_recipients, loop_decisions, message_labels IN SHARE ROW EXCLUSIVE MODE NOWAIT`)
			if err != nil {
				return fmt.Errorf("lock chat duplicate evidence (retry after concurrent writes finish): %w", err)
			}
		}
		ids, err := chatdedup.Revalidate(ctx, chatEvidence{tx}, sourceID, selections)
		if err != nil {
			return err
		}
		for _, id := range ids {
			result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE messages SET deleted_at=%s,delete_batch_id=? WHERE id=? AND source_id=? AND deleted_at IS NULL AND deleted_from_source_at IS NULL`, s.dialect.Now()), batchID, id, sourceID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return errors.New("chat duplicate plan changed; rerun dry-run")
			}
			count++
		}
		if err := s.recomputeConversationStatsWith(boundQuerier{ctx: ctx, q: tx}, "id IN (SELECT conversation_id FROM messages WHERE delete_batch_id = ?)", batchID); err != nil {
			return err
		}
		return s.journalDedupChange(ctx, tx, int64(count))
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
