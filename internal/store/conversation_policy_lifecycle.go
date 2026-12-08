package store

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strconv"
	"time"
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
	people       []int64
	participants []int64
	revision     int64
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
	if err != nil {
		return state, err
	}
	// A source can support a participant's name or address without any room,
	// such as an Apple WhatsApp import that stopped before its chats. Rooms of
	// other sources may show that value in their context, so their owners'
	// context is rebuilt once the source's support is gone.
	owners, err := tx.QueryContext(ctx, `SELECT participant_id FROM participant_contact_observations
		WHERE source_id IN (`+marks+`) GROUP BY participant_id`, args...)
	if err != nil {
		return state, err
	}
	for owners.Next() {
		var id int64
		if err = owners.Scan(&id); err != nil {
			break
		}
		state.participants = append(state.participants, id)
	}
	if err == nil {
		err = owners.Err()
	}
	_ = owners.Close()
	if err != nil || len(state.participants) == 0 {
		return state, err
	}
	// Their people may hold enrichment identities or queued work built from
	// that support, so they are invalidated as a tier change would.
	people, err := tx.QueryContext(ctx, `SELECT person_id FROM person_participants
		WHERE participant_id IN (SELECT participant_id FROM participant_contact_observations WHERE source_id IN (`+marks+`))
		GROUP BY person_id`, args...)
	if err != nil {
		return state, err
	}
	for people.Next() {
		var id int64
		if err = people.Scan(&id); err != nil {
			break
		}
		state.people = append(state.people, id)
	}
	if err == nil {
		err = people.Err()
	}
	_ = people.Close()
	state.people = sortedInt64Set(mapInt64Set(state.people))
	return state, err
}

func (s *Store) captureConversationPolicyRoomsTx(ctx context.Context, tx *loggedTx, rooms []int64) (conversationPolicyLifecycle, error) {
	var state conversationPolicyLifecycle
	var err error
	if len(rooms) > 0 {
		state.people, err = s.conversationPolicyPeopleForRoomsTx(ctx, tx, rooms)
		if err != nil {
			return state, err
		}
		if err = queryInChunksContext(ctx, tx, rooms, nil,
			`WITH target_rooms AS (SELECT id FROM conversations WHERE id IN (%s))
			 SELECT cp.participant_id FROM conversation_participants cp
			 WHERE EXISTS (SELECT 1 FROM target_rooms WHERE id=cp.conversation_id)
			 UNION SELECT m.sender_id FROM messages m
			 WHERE m.sender_id IS NOT NULL AND EXISTS (SELECT 1 FROM target_rooms WHERE id=m.conversation_id)
			 UNION SELECT mr.participant_id FROM message_recipients mr
			 WHERE EXISTS (SELECT 1 FROM messages m WHERE m.id=mr.message_id
			               AND EXISTS (SELECT 1 FROM target_rooms WHERE id=m.conversation_id))
			 UNION SELECT o.participant_id FROM participant_contact_observations o
			 WHERE EXISTS (SELECT 1 FROM participant_contact_observation_conversations edge
			               WHERE edge.observation_id=o.id
			                 AND EXISTS (SELECT 1 FROM target_rooms WHERE id=edge.conversation_id))
			 ORDER BY participant_id`,
			func(rows *loggedRows) error {
				var id int64
				if err := rows.Scan(&id); err != nil {
					return err
				}
				state.participants = append(state.participants, id)
				return nil
			}); err != nil {
			return state, err
		}
		state.activityRooms = slices.Clone(rooms)
	}
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(CAST(value AS BIGINT)),0) FROM archive_metadata WHERE key='conversation_policy_revision'`).Scan(&state.revision)
	return state, err
}

// Select only the merged identities' supporting rooms. In particular, a merge
// into an unchanged self ID can alter activity without changing its fingerprint.
func (s *Store) captureParticipantConversationPolicyTx(ctx context.Context, tx *loggedTx, oldID, newID int64) (conversationPolicyLifecycle, error) {
	var state conversationPolicyLifecycle
	rows, err := tx.QueryContext(ctx, `SELECT c.id FROM conversations c JOIN sources src ON src.id=c.source_id
 WHERE src.source_type IN ('beeper','slack','slackdump','discord','teams') AND c.id IN (
 SELECT conversation_id FROM messages WHERE sender_id IN (?,?) AND conversation_id IS NOT NULL
 UNION SELECT m.conversation_id FROM message_recipients mr JOIN messages m ON m.id=mr.message_id WHERE mr.participant_id IN (?,?) AND m.conversation_id IS NOT NULL
 UNION SELECT conversation_id FROM conversation_participants WHERE participant_id IN (?,?)
 UNION SELECT edge.conversation_id FROM participant_contact_observations o JOIN participant_contact_observation_conversations edge ON edge.observation_id=o.id WHERE o.participant_id IN (?,?))`, oldID, newID, oldID, newID, oldID, newID, oldID, newID)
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
	if err != nil {
		return state, err
	}
	if len(rooms) == 0 {
		state.checkSelfOnly = true
		state.selfBefore, err = s.conversationPolicySelfFingerprintWith(ctx, tx)
		if err != nil {
			return state, err
		}
	}
	state.activityRooms = rooms
	state.participants = sortedInt64Set(mapInt64Set(append(state.participants, oldID, newID)))
	return state, nil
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
	if _, err = tx.ExecContext(ctx, advanceConversationPolicyCleanupSQL); err != nil {
		return err
	}
	if err = s.invalidateContextualParticipantMessagesTx(ctx, tx, state.participants); err != nil {
		return err
	}
	return s.invalidateConversationPolicyPersonsTx(ctx, tx, state.people, refreshed.Revision)
}

func mapInt64Set(values []int64) map[int64]struct{} {
	set := make(map[int64]struct{}, len(values))
	for _, value := range values {
		if value > 0 {
			set[value] = struct{}{}
		}
	}
	return set
}

// newestContextualChatBlockWhere limits a Beeper invalidation to the room's
// newest ChatContextBlockMessages block, which is the only block that renders
// participant details. Prefer the newest message with a body (matching
// ContextWorker's block selection), falling back to the newest live Full Beeper
// row when a room has no bodies yet.
func newestContextualChatBlockWhere(alias string) string {
	block := strconv.Itoa(ChatContextBlockMessages)
	return alias + `.id >= ((((COALESCE((
			SELECT MAX(recent.id) FROM messages recent
			JOIN message_bodies recent_mb ON recent_mb.message_id = recent.id
			WHERE recent.conversation_id = ` + alias + `.conversation_id
			  AND recent.message_type = 'beeper'
			  AND recent.deleted_at IS NULL AND ` + FullMessageWhere("recent") + `
			  AND recent.deleted_from_source_at IS NULL
		), (
			SELECT MAX(recent.id) FROM messages recent
			WHERE recent.conversation_id = ` + alias + `.conversation_id
			  AND recent.message_type = 'beeper'
			  AND recent.deleted_at IS NULL AND ` + FullMessageWhere("recent") + `
			  AND recent.deleted_from_source_at IS NULL
		))) - 1) / ` + block + `) * ` + block + ` + 1)`
}

// invalidateContextualParticipantMessagesTx rebuilds the newest block of each
// Full Beeper room these participants belong to or wrote in. That block
// names participants, and which of their names and addresses it may show
// changes when another room changes tier or their support changes. Older
// blocks name no one, so their vectors stay current.
func (s *Store) invalidateContextualParticipantMessagesTx(ctx context.Context, tx *loggedTx, participantIDs []int64) error {
	participantIDs = sortedInt64Set(mapInt64Set(participantIDs))
	return execInChunksContext(ctx, tx, participantIDs, nil, `
		WITH changed_participants AS (SELECT id FROM participants WHERE id IN (%s))
		UPDATE messages SET embed_gen=NULL, embedding_revision=embedding_revision+1
		WHERE message_type='beeper'
		  AND conversation_id IN (
			SELECT conversation_id FROM conversation_participants
			WHERE participant_id IN (SELECT id FROM changed_participants)
			UNION
			SELECT conversation_id FROM messages
			WHERE sender_id IN (SELECT id FROM changed_participants)
		  )
		  AND `+FullMessageWhere("messages")+`
		  AND `+newestContextualChatBlockWhere("messages"))
}
