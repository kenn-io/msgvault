package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// Source lifecycle work keeps the existing maintenance owner and its actual
// transaction. Execution leases are acquired by the caller before this fence.
func (s *Store) runConversationPolicyMaintenance(ctx context.Context, fn func(context.Context, *loggedTx) error) error {
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyExclusive)
		if err != nil {
			return err
		}
		defer release()
	}
	return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if s.IsPostgreSQL() {
			if err := s.LockPostgresConversationPolicyTx(ctx, tx.Tx, ConversationPolicyExclusive); err != nil {
				return err
			}
		}
		return fn(ctx, tx)
	})
}

type conversationPolicyLifecycle struct {
	revision int64
	// A contact-only merge must not bootstrap unrelated chat policy. Its actual
	// self resolver may still change, so compare it again after the mutation.
	checkSelfOnly bool
	selfBefore    string
	activityRooms []int64
	// sourceRooms are the rooms of a source being merged, removed or purged.
	// The operation can give a room a new provider ID, so a configured
	// override may stop naming it.
	sourceRooms []int64
}

func (s *Store) captureSourceConversationPolicyTx(ctx context.Context, tx *loggedTx, sourceIDs ...int64) (conversationPolicyLifecycle, error) {
	var state conversationPolicyLifecycle
	marks, args := sortedIDPlaceholders(sourceIDs)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM conversations WHERE source_id IN (`+marks+`) ORDER BY id`, args...)
	if err != nil {
		return state, err
	}
	var rooms []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			break
		}
		rooms = append(rooms, id)
	}
	if err == nil {
		err = rows.Err()
	}
	_ = rows.Close()
	if err != nil {
		return state, err
	}
	state, err = s.captureConversationPolicyRoomsTx(ctx, tx, rooms)
	state.sourceRooms = rooms
	return state, err
}

func (s *Store) captureConversationPolicyRoomsTx(ctx context.Context, tx *loggedTx, rooms []int64) (conversationPolicyLifecycle, error) {
	var state conversationPolicyLifecycle
	var err error
	if len(rooms) > 0 {
		state.activityRooms = slices.Clone(rooms)
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&state.revision)
	return state, err
}

// Policy and main-store invalidations commit with the provenance mutation.
// Physical native cleanup belongs to the existing post-commit coordinator.
func (s *Store) finishConversationPolicyLifecycleTx(ctx context.Context, tx *loggedTx, state conversationPolicyLifecycle) error {
	if err := markConversationPolicyActivitiesDirtyWith(boundQuerier{ctx: ctx, q: tx}, state.activityRooms); err != nil {
		return err
	}
	var err error
	refresh := !state.checkSelfOnly
	if state.checkSelfOnly {
		current, err := s.conversationPolicySelfFingerprintWith(ctx, tx)
		if err != nil {
			return err
		}
		refresh = state.selfBefore != current
	}
	refreshed := ConversationPolicyRefresh{Revision: state.revision}
	if refresh || len(state.sourceRooms) > 0 {
		settings, _, err := s.conversationPolicySettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		if refresh {
			raw, err := json.Marshal(settings, json.Deterministic(true))
			if err != nil {
				return err
			}
			if err = s.configureConversationPolicyTx(ctx, tx, settings, string(raw), time.Now().UTC(), &refreshed, true, true); err != nil {
				return err
			}
		}
		// Re-evaluate the source's rooms now, so a room whose configured
		// override no longer names it does not keep that tier until the next
		// expiry pass.
		if len(state.sourceRooms) > 0 {
			moved, err := s.refreshConversationPolicyTx(ctx, tx, settings, time.Now().UTC(), conversationPolicyRefreshPlan{
				ids:                state.sourceRooms,
				nonPolicyLifecycle: true,
			})
			if err != nil {
				return err
			}
			refreshed.Revision = max(refreshed.Revision, moved.Revision)
		}
	}
	// Full provenance can enter an already-Cold destination without any tier
	// delta. Its old work and cached/native publications still need revocation.
	if refreshed.Revision == state.revision {
		if err = s.bumpConversationPolicyRevision(ctx, tx); err != nil {
			return err
		}
		if err = s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
			return err
		}
		if err = tx.QueryRowContext(ctx, `SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&refreshed.Revision); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, advanceConversationPolicyCleanupSQL)
	return err
}

// conversationPolicyRoomParticipantsSQL takes one list of room IDs. Every
// branch starts from the target rooms and reaches its tables by room, message
// or observation key, so a call costs the size of those rooms. The branches
// are merged in participant order: with a correlated EXISTS or an IN on
// target_rooms, SQLite can instead walk messages, recipients or observations
// in that order and test the room once per row, which costs the size of the
// archive. SQLite keeps the left table of a CROSS JOIN in the outer loop;
// PostgreSQL plans it as an inner join.
const conversationPolicyRoomParticipantsSQL = `WITH target_rooms AS (SELECT id FROM conversations WHERE id IN (%s))
	 SELECT cp.participant_id FROM target_rooms r
	 CROSS JOIN conversation_participants cp
	 WHERE cp.conversation_id=r.id
	 UNION SELECT m.sender_id FROM target_rooms r
	 CROSS JOIN messages m
	 WHERE m.conversation_id=r.id AND m.sender_id IS NOT NULL
	 UNION SELECT mr.participant_id FROM target_rooms r
	 CROSS JOIN messages m
	 CROSS JOIN message_recipients mr
	 WHERE m.conversation_id=r.id AND mr.message_id=m.id
	 UNION SELECT o.participant_id FROM target_rooms r
	 CROSS JOIN participant_contact_observation_conversations edge
	 CROSS JOIN participant_contact_observations o
	 WHERE edge.conversation_id=r.id AND o.id=edge.observation_id
	 ORDER BY participant_id`

// conversationPolicyRoomParticipantsTx returns the participants a room's
// tier controls: its members, its senders and recipients, and the owners of
// observations the room supports.
func (s *Store) conversationPolicyRoomParticipantsTx(ctx context.Context, tx *loggedTx, rooms []int64) ([]int64, error) {
	var participants []int64
	err := queryInChunksContext(ctx, tx, rooms, nil, conversationPolicyRoomParticipantsSQL,
		func(rows *sqltrace.Rows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			participants = append(participants, id)
			return nil
		})
	return sortedInt64Set(mapInt64Set(participants)), err
}

// invalidateContextualParticipantMessagesTx rebuilds the newest block of each
// Full Beeper room these participants belong to or wrote in. That block
// names participants, and which of their names and addresses it may show
// changes when another room changes tier. Older blocks name no one, so their
// vectors stay current. A room's newest block starts at its newest live Full
// Beeper message with a body, as ContextWorker selects it. A room with no
// bodied message has no block.
func (s *Store) invalidateContextualParticipantMessagesTx(ctx context.Context, tx *loggedTx, participantIDs []int64) error {
	participantIDs = sortedInt64Set(mapInt64Set(participantIDs))
	if len(participantIDs) == 0 {
		return nil
	}
	if s.IsPostgreSQL() {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('msgvault.embedding_change_clock', 0))`); err != nil {
			return err
		}
	}
	var rooms []int64
	err := queryInChunksContext(ctx, tx, participantIDs, nil, `
		WITH changed_participants AS (SELECT id FROM participants WHERE id IN (%s)),
		rooms AS (
			SELECT conversation_id FROM conversation_participants WHERE participant_id IN (SELECT id FROM changed_participants)
			UNION SELECT conversation_id FROM messages WHERE sender_id IN (SELECT id FROM changed_participants)
		)
		SELECT m.conversation_id FROM messages m
		WHERE m.conversation_id IN (SELECT conversation_id FROM rooms)
		  AND m.message_type='beeper' AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
		  AND `+FullMessageWhere("m")+` AND EXISTS (SELECT 1 FROM message_bodies mb WHERE mb.message_id=m.id)
		GROUP BY m.conversation_id`, func(rows *sqltrace.Rows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		rooms = append(rooms, id)
		return nil
	})
	if err != nil {
		return err
	}
	block := strconv.Itoa(ChatContextBlockMessages)
	err = execInChunksContext(ctx, tx, participantIDs, nil, `
		WITH changed_participants AS (SELECT id FROM participants WHERE id IN (%s)),
		rooms AS (
			SELECT conversation_id FROM conversation_participants
			WHERE participant_id IN (SELECT id FROM changed_participants)
			UNION
			SELECT conversation_id FROM messages
			WHERE sender_id IN (SELECT id FROM changed_participants)
		),
		candidates AS (
			SELECT m.id, m.conversation_id,
			       CASE WHEN EXISTS (SELECT 1 FROM message_bodies mb WHERE mb.message_id = m.id)
			            THEN m.id END AS bodied_id
			FROM messages m
			WHERE m.conversation_id IN (SELECT conversation_id FROM rooms)
			  AND m.message_type = 'beeper'
			  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL
			  AND `+FullMessageWhere("m")+`
		),
		newest_blocks AS (
			SELECT conversation_id,
			       ((MAX(bodied_id) - 1) / `+block+`) * `+block+` + 1 AS block_start
			FROM candidates
			GROUP BY conversation_id
		)
		UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1
		WHERE message_type='beeper'
		  AND `+FullMessageWhere("messages")+`
		  AND EXISTS (
			SELECT 1 FROM newest_blocks nb
			WHERE nb.conversation_id = messages.conversation_id
			  AND messages.id >= nb.block_start
		  )`)
	if err != nil {
		return err
	}
	for _, room := range sortedInt64Set(mapInt64Set(rooms)) {
		var sequence int64
		err := tx.QueryRowContext(ctx, `UPDATE embedding_change_clock SET sequence=sequence+1 WHERE singleton=1 AND enabled=TRUE RETURNING sequence`).Scan(&sequence)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO embedding_changes(sequence,kind,new_conversation_id) VALUES (?, 'conversation_participant', ?)`, sequence, room); err != nil {
			return err
		}
	}
	return nil
}
