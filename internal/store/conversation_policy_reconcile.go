package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"
)

const conversationPolicyReconcileCursorKey = "conversation_policy_reconcile_cursor"

// ReconcileConversationPolicyActivity rescans up to limit managed rooms after
// a stored cursor and leaves a full refresh hint on each whose stored last
// activity or tier disagrees with a fresh scan. It returns those rooms.
//
// Writes that change a room's activity leave their own hints, so this finds
// only write paths that do not. The scans run in a read snapshot, outside the
// exclusive policy lock; the next policy refresh repairs the marked rooms.
// Rooms that already carry an activity hint are skipped; a roster-only hint
// does not refresh activity, so those rooms are still checked. The cursor
// wraps to the start after the last room.
func (s *Store) ReconcileConversationPolicyActivity(ctx context.Context, now time.Time, limit int) ([]int64, error) {
	if now.IsZero() {
		return nil, errors.New("policy time must be set")
	}
	if limit <= 0 {
		return nil, errors.New("reconcile limit must be positive")
	}
	var drifted, scanned []int64
	var cursor int64
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		var raw string
		scanErr := tx.QueryRowContext(ctx, s.Rebind(`SELECT value FROM archive_metadata WHERE key=?`), conversationPolicyReconcileCursorKey).Scan(&raw)
		switch {
		case scanErr == nil:
			parsed, parseErr := strconv.ParseInt(raw, 10, 64)
			if parseErr != nil {
				return fmt.Errorf("parse conversation policy reconcile cursor: %w", parseErr)
			}
			cursor = parsed
		case !errors.Is(scanErr, sql.ErrNoRows):
			return scanErr
		}
		rows, err := tx.QueryContext(ctx, s.Rebind(`SELECT c.id,policy.last_activity_at FROM conversations c
 JOIN sources src ON src.id=c.source_id JOIN conversation_policy policy ON policy.conversation_id=c.id
 WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams') AND c.id>?
   AND NOT EXISTS (SELECT 1 FROM archive_metadata am WHERE am.key=? || CAST(c.id AS TEXT) AND am.value<>?)
 ORDER BY c.id LIMIT ?`), cursor, conversationPolicyActivityDirtyPrefix, conversationPolicyActivityDirtyTier, limit)
		if err != nil {
			return err
		}
		stored := make(map[int64]nullableTimestamp)
		for rows.Next() {
			var id int64
			var activity nullableTimestamp
			if err := rows.Scan(&id, &activity); err != nil {
				_ = rows.Close()
				return err
			}
			scanned = append(scanned, id)
			stored[id] = activity
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(scanned) == 0 {
			return nil
		}
		for _, id := range scanned {
			fresh, err := s.conversationLastActivityWith(ctx, tx, id, now)
			if err != nil {
				return err
			}
			if !conversationActivityUnchanged(stored[id], fresh) {
				drifted = append(drifted, id)
			}
		}
		candidates, err := s.loadConversationPolicyCandidatesWith(ctx, tx, settings, scanned)
		if err != nil {
			return err
		}
		for _, c := range candidates {
			if _, changed, err := evaluateConversationPolicyCandidate(c, settings, now); err != nil {
				return err
			} else if changed && !slices.Contains(drifted, c.row.ConversationID) {
				drifted = append(drifted, c.row.ConversationID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	next := int64(0)
	if len(scanned) == limit {
		next = scanned[len(scanned)-1]
	}
	slices.Sort(drifted)
	if len(drifted) == 0 && next == cursor {
		return nil, nil
	}
	// Marking several rooms takes the shared fence, like other multi-room
	// hint writers, so it cannot take hint locks in a refresh's opposite order.
	err = s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
		if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, drifted); err != nil {
			return err
		}
		return s.setConversationPolicyMetadataTx(ctx, tx, conversationPolicyReconcileCursorKey, strconv.FormatInt(next, 10))
	})
	if err != nil {
		return nil, err
	}
	return drifted, nil
}
