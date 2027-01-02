package store

import (
	"context"
	"errors"
	"fmt"
)

// AdoptMessageSourceIDContext atomically rekeys a message to a new composite
// source ID and reconciles its labels in one transaction. The rekey is
// guarded by the expected old source ID under the sync-source fence, so a
// lost race, a failing label step, or cancellation leaves the previous key,
// labels, and snapshot untouched and the adoption retryable — the old key is
// never consumed before every step of the adoption has committed.
//
// reconcileLabels false (deferred authoritative reconciliation) performs the
// guarded rekey alone and leaves labels unchanged: no label step is split
// into a second transaction. The later label finalizer stays an independent
// operation — atomicity here covers the rekey itself, not the rekey plus that
// finalizer. replaceLabels follows ReconcileMessageLabels semantics and only
// applies when reconcileLabels is true.
func (s *Store) AdoptMessageSourceIDContext(
	ctx context.Context,
	messageID int64,
	expectedSourceMessageID, newSourceMessageID string,
	reconcileLabels bool,
	labelIDs []int64,
	replaceLabels bool,
) (bool, error) {
	if newSourceMessageID == "" || expectedSourceMessageID == "" ||
		expectedSourceMessageID == newSourceMessageID {
		return false, errors.New(
			"adoption requires a changing non-empty source message ID")
	}
	var changed bool
	err := s.withMessageAttributionTxContext(ctx, messageID, func(tx *loggedTx) error {
		if err := s.requireSyncMessageSourceTx(boundQuerier{ctx: ctx, q: tx}, messageID); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE messages SET source_message_id = ?
			WHERE id = ? AND source_message_id = ?
		`, newSourceMessageID, messageID, expectedSourceMessageID)
		if err != nil {
			return fmt.Errorf("rekey adopted message source ID: %w", err)
		}
		affected, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("inspect adopted message rekey: %w", err)
		}
		if affected != 1 {
			return fmt.Errorf(
				"adoption identity guard mismatch: message %d no longer has source ID %q",
				messageID, expectedSourceMessageID)
		}
		changed = true
		if !reconcileLabels {
			return nil
		}
		labelsChanged, err := s.reconcileMessageLabelsTxContext(
			ctx, tx, messageID, labelIDs, replaceLabels)
		if err != nil {
			return fmt.Errorf("reconcile adopted message labels: %w", err)
		}
		changed = changed || labelsChanged
		return nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

// MessageSourceIDRekey maps a conversation message's current source_message_id
// to a new one inside RekeyConversationMessagesContext.
type MessageSourceIDRekey struct {
	OldSourceMessageID string
	NewSourceMessageID string
}

// RekeyConversationMessagesContext atomically renames source_message_id values
// for messages in one conversation under the sync-source fence. A two-phase
// rename lets keys swap or shift ordinals within the same
// (source_id, source_message_id) unique index without colliding.
func (s *Store) RekeyConversationMessagesContext(
	ctx context.Context,
	sourceID, convID int64,
	rekeys []MessageSourceIDRekey,
) error {
	if len(rekeys) == 0 {
		return nil
	}
	return s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		q := boundQuerier{ctx: ctx, q: tx}
		if err := s.requireSyncConversationSourceTx(q, convID); err != nil {
			return err
		}
		type resolved struct {
			id     int64
			newKey string
		}
		targets := make([]resolved, 0, len(rekeys))
		for _, rk := range rekeys {
			if rk.OldSourceMessageID == "" || rk.NewSourceMessageID == "" || rk.OldSourceMessageID == rk.NewSourceMessageID {
				continue
			}
			var id int64
			err := q.QueryRow(`
				SELECT id FROM messages
				WHERE source_id = ? AND conversation_id = ? AND source_message_id = ?
			`, sourceID, convID, rk.OldSourceMessageID).Scan(&id)
			if err != nil {
				return fmt.Errorf("lookup message %q for rekey: %w", rk.OldSourceMessageID, err)
			}
			targets = append(targets, resolved{id: id, newKey: rk.NewSourceMessageID})
		}
		if len(targets) == 0 {
			return nil
		}
		for _, t := range targets {
			tmpKey := fmt.Sprintf("__rekey:%d:%s", t.id, t.newKey)
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages SET source_message_id = ?
				WHERE id = ? AND source_id = ? AND conversation_id = ?
			`, tmpKey, t.id, sourceID, convID); err != nil {
				return fmt.Errorf("stage message %d rekey: %w", t.id, err)
			}
		}
		for _, t := range targets {
			if _, err := tx.ExecContext(ctx, `
				UPDATE messages SET source_message_id = ?
				WHERE id = ? AND source_id = ? AND conversation_id = ?
			`, t.newKey, t.id, sourceID, convID); err != nil {
				return fmt.Errorf("apply message %d rekey to %q: %w", t.id, t.newKey, err)
			}
		}
		return nil
	})
}
