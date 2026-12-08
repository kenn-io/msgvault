package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPostgreSQLConversationPolicyMaintenanceLocks(t *testing.T) {
	requirements := require.New(t)

	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL scratch database not configured")
	}
	tx, err := s.DB().BeginTx(t.Context(), nil)
	requirements.NoError(err)
	defer func() { _ = tx.Rollback() }()
	requirements.NoError(s.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
	other, err := s.DB().BeginTx(t.Context(), nil)
	requirements.NoError(err)
	defer func() { _ = other.Rollback() }()
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the first SQL transaction holds the actual shared policy lock
	defer cancel()
	requirements.Error(s.LockPostgresConversationPolicyTx(ctx, other, store.ConversationPolicyExclusive))
	requirements.NoError(tx.Rollback())
	_ = other.Rollback()
	// Exercise the real archive-maintenance transaction, not a copied table list.
	requirements.NoError(s.WithExclusiveLock(t.Context(), func() error {
		for _, table := range []string{"conversation_policy", "participant_contact_observation_conversations"} {
			var locked bool
			err := s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE relation=CAST(? AS regclass) AND mode='ExclusiveLock' AND granted)`), table).Scan(&locked)
			if err != nil {
				return err
			}
			assert.True(t, locked, "maintenance must lock %s", table)
		}
		return nil
	}))
}

// Refreshing a small chat room when the workspace owner authored many messages
// in other rooms must stay scoped to the target room instead of probing
// messages_pkey for every archive-wide message_recipients row, including after
// PostgreSQL caches a prepared plan across repeated refreshes.
func TestPostgreSQLConversationPolicyActivityAvoidsArchiveWidePKProbes(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL scratch database not configured")
	}

	now := time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC)
	_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), now)
	requirements.NoError(err)

	src, err := s.GetOrCreateSource("slack", "T01:UOWNER")
	requirements.NoError(err)
	ownerPID, err := s.EnsureParticipantByIdentifierContext(t.Context(), "slack", "T01:UOWNER", "Owner")
	requirements.NoError(err)

	otherPIDs := make([]int64, 50)
	for i := range otherPIDs {
		pid, err := s.EnsureParticipant(fmt.Sprintf("other-%d@example.test", i), fmt.Sprintf("Other %d", i), "example.test")
		requirements.NoError(err)
		otherPIDs[i] = pid
	}

	// Seed 40 unrelated rooms with 2,000 messages from the owner and 2,000 from
	// other participants so the owner dominates message_recipients.
	tx, err := s.DB().BeginTx(t.Context(), nil)
	requirements.NoError(err)
	defer func() { _ = tx.Rollback() }()

	for roomIdx := range 40 {
		var convID int64
		err = tx.QueryRowContext(t.Context(),
			`INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title) VALUES ($1, $2, 'channel', $3) RETURNING id`,
			src.ID, fmt.Sprintf("C_BULK_%02d", roomIdx), fmt.Sprintf("bulk-%02d", roomIdx),
		).Scan(&convID)
		requirements.NoError(err)

		_, err = tx.ExecContext(t.Context(), `
			WITH inserted AS (
				INSERT INTO messages (source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me)
				SELECT
					$1::bigint,
					$6::text || g::text,
					$2::bigint,
					CASE WHEN g % 2 = 0 THEN $3::bigint ELSE $4::bigint END,
					'slack',
					$5::timestamptz - (g || ' minutes')::interval,
					(g % 2 = 0)
				FROM generate_series(1, 100) g
				RETURNING id, sender_id
			),
			from_rows AS (
				INSERT INTO message_recipients (message_id, participant_id, recipient_type)
				SELECT id, sender_id, 'from' FROM inserted
			)
			INSERT INTO message_recipients (message_id, participant_id, recipient_type)
			SELECT id, $3::bigint, 'mention' FROM inserted WHERE id % 5 = 0
		`, src.ID, convID, ownerPID, otherPIDs[roomIdx%len(otherPIDs)], now.Add(-24*time.Hour), fmt.Sprintf("bulk-%d-", convID))
		requirements.NoError(err)
	}

	// Target small room with 20 messages and one recent mention of the owner.
	var targetRoom int64
	err = tx.QueryRowContext(t.Context(),
		`INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title) VALUES ($1, 'C_SMALL', 'channel', 'small') RETURNING id`,
		src.ID,
	).Scan(&targetRoom)
	requirements.NoError(err)

	mentionAt := now.Add(-15 * time.Minute)
	_, err = tx.ExecContext(t.Context(), `
		WITH inserted AS (
			INSERT INTO messages (source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me)
			SELECT
				$1,
				'small-' || g,
				$2,
				$3,
				'slack',
				CASE WHEN g = 20 THEN $4::timestamptz ELSE $5::timestamptz - (g || ' hours')::interval END,
				FALSE
			FROM generate_series(1, 20) g
			RETURNING id, source_message_id
		),
		from_rows AS (
			INSERT INTO message_recipients (message_id, participant_id, recipient_type)
			SELECT id, $3, 'from' FROM inserted
		)
		INSERT INTO message_recipients (message_id, participant_id, recipient_type)
		SELECT id, $6, 'mention' FROM inserted WHERE source_message_id = 'small-20'
	`, src.ID, targetRoom, otherPIDs[0], mentionAt, now.Add(-48*time.Hour), ownerPID)
	requirements.NoError(err)

	// Target quiet room with 20 messages and zero owner activity.
	var quietRoom int64
	err = tx.QueryRowContext(t.Context(),
		`INSERT INTO conversations (source_id, source_conversation_id, conversation_type, title) VALUES ($1, 'C_QUIET', 'channel', 'quiet') RETURNING id`,
		src.ID,
	).Scan(&quietRoom)
	requirements.NoError(err)
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO messages (source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me)
		SELECT $1, 'quiet-' || g, $2, $3, 'slack', $4::timestamptz - (g || ' hours')::interval, FALSE
		FROM generate_series(1, 20) g
	`, src.ID, quietRoom, otherPIDs[1], now.Add(-48*time.Hour))
	requirements.NoError(err)
	requirements.NoError(tx.Commit())

	_, err = s.DB().ExecContext(t.Context(), `ANALYZE messages, message_recipients`)
	requirements.NoError(err)

	// Refreshing a small room AND a fallback room (source_is_from_me=false) must
	// not probe messages_pkey across unrelated rooms, scan archive-wide owner
	// rows in idx_message_recipients_participant, or sequentially scan
	// message_recipients — even after PostgreSQL caches a generic plan.
	readIndexScans := func(indexName string) int64 {
		t.Helper()
		_, err := s.DB().ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`)
		requirements.NoError(err)
		_, err = s.DB().ExecContext(t.Context(), `SELECT pg_stat_clear_snapshot()`)
		requirements.NoError(err)
		var scans int64
		err = s.DB().QueryRowContext(t.Context(),
			`SELECT COALESCE(idx_scan, 0) FROM pg_stat_user_indexes WHERE schemaname = current_schema() AND indexrelname = $1`,
			indexName,
		).Scan(&scans)
		requirements.NoError(err)
		return scans
	}
	readSeqScans := func(tableName string) int64 {
		t.Helper()
		_, err := s.DB().ExecContext(t.Context(), `SELECT pg_stat_force_next_flush()`)
		requirements.NoError(err)
		_, err = s.DB().ExecContext(t.Context(), `SELECT pg_stat_clear_snapshot()`)
		requirements.NoError(err)
		var scans int64
		err = s.DB().QueryRowContext(t.Context(),
			`SELECT COALESCE(seq_scan, 0) FROM pg_stat_user_tables WHERE schemaname = current_schema() AND relname = $1`,
			tableName,
		).Scan(&scans)
		requirements.NoError(err)
		return scans
	}

	// Warm up both rooms once so conversation_policy rows exist, then run 8
	// refreshes on the small room to cover both custom and cached generic plans.
	_, err = s.RefreshConversationPolicy(t.Context(), []int64{targetRoom, quietRoom}, now)
	requirements.NoError(err)

	beforePKScans := readIndexScans("messages_pkey")
	beforeParticipantScans := readIndexScans("idx_message_recipients_participant")
	beforeMRSeqScans := readSeqScans("message_recipients")
	for range 8 {
		_, err = s.RefreshConversationPolicy(t.Context(), []int64{targetRoom}, now)
		requirements.NoError(err)
	}
	afterPKScans := readIndexScans("messages_pkey")
	afterParticipantScans := readIndexScans("idx_message_recipients_participant")
	afterMRSeqScans := readSeqScans("message_recipients")

	// Without room_messages materialization, each refresh probes messages_pkey
	// once per archive-wide owner message_recipients row (>2,000 probes/refresh,
	// >16,000 across 8 refreshes). Room-scoped execution never probes
	// messages_pkey for unrelated rooms and never scans message_recipients via
	// idx_message_recipients_participant or a sequential table scan. This
	// fixture has no confirmed email identity, so the email path is covered by
	// the forced-generic plan test instead.
	assertions.Less(afterPKScans-beforePKScans, int64(200),
		"repeated single-room refresh must not probe messages_pkey across unrelated rooms (got %d scans)", afterPKScans-beforePKScans)
	assertions.Zero(afterParticipantScans-beforeParticipantScans,
		"repeated single-room refresh must not scan archive-wide owner rows via idx_message_recipients_participant")
	assertions.Zero(afterMRSeqScans-beforeMRSeqScans,
		"repeated single-room refresh must not sequentially scan message_recipients")

	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	byRoom := make(map[int64]store.ConversationPolicy, len(rows))
	for _, row := range rows {
		byRoom[row.ConversationID] = row
	}
	assertions.Equal(conversationpolicy.Full, byRoom[targetRoom].EffectiveTier)
	assertions.True(mentionAt.Equal(byRoom[targetRoom].LastActivity))
	assertions.Equal(conversationpolicy.Cold, byRoom[quietRoom].EffectiveTier)
	assertions.True(byRoom[quietRoom].LastActivity.IsZero())
}

// On PostgreSQL a roster write takes no policy lock, so it can commit while a
// refresh holds the exclusive lock. A refresh that read the old roster must
// not consume the hint the roster write left, whatever kind of hint was
// pending, or the room keeps the tier the old roster gave it.
func TestPostgreSQLConversationPolicyRosterWriteDuringCommitSurvives(t *testing.T) {
	for name, pending := range map[string]func(t *testing.T, s *store.Store, source, room int64){
		"tier hint": func(*testing.T, *store.Store, int64, int64) {},
		"full hint": func(t *testing.T, s *store.Store, _, room int64) {
			t.Helper()
			setActivityHint(t, s, room, "full:"+uuid.NewString())
		},
		"incremental hint": func(t *testing.T, s *store.Store, source, room int64) {
			t.Helper()
			_, err := s.UpsertMessage(&store.Message{
				SourceID: source, ConversationID: room, SourceMessageID: "peer",
				MessageType: "slack", SentAt: sql.NullTime{Time: time.Now().Add(-time.Hour), Valid: true},
			})
			require.NoError(t, err)
			require.True(t, strings.HasPrefix(activityHint(t, s, room), "since:"), "a new message leaves an incremental hint")
		},
	} {
		t.Run(name, func(t *testing.T) {
			requirements := require.New(t)

			s := testutil.NewTestStore(t)
			if !s.IsPostgreSQL() {
				t.Skip("PostgreSQL scratch database not configured")
			}
			now := time.Now().UTC()
			_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), now)
			requirements.NoError(err)
			source, err := s.GetOrCreateSource("slack", "team:roster-race")
			requirements.NoError(err)
			room, err := s.EnsureConversation(t.Context(), source.ID, "roster-race", "Roster race")
			requirements.NoError(err)
			f := activityFixture{s: s, room: room}
			small := conversationpolicy.RecommendedMaxParticipants / 2
			large := conversationpolicy.RecommendedMaxParticipants + 5
			requirements.NoError(s.SetConversationMemberCountContext(t.Context(), room, small))
			_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, now)
			requirements.NoError(err)
			requirements.Equal(conversationpolicy.Full, f.tier(t), "a small quiet room is Full")

			requirements.NoError(s.SetConversationMemberCountContext(t.Context(), room, large))
			pending(t, s, source.ID, room)
			var fired bool
			store.SetConversationPolicyBeforeClaimHookForTest(s, func() {
				if fired {
					return
				}
				fired = true
				// The refresh already read the large roster; shrink it again
				// before the refresh claims the hint.
				requirements.NoError(s.SetConversationMemberCountContext(context.WithoutCancel(t.Context()), room, small))
			})
			_, err = s.RefreshConversationPolicyIfNeeded(t.Context(), []int64{room}, now)
			store.SetConversationPolicyBeforeClaimHookForTest(s, nil)
			requirements.NoError(err)
			requirements.True(fired, "the refresh reached its claim")

			assert.Equal(t, conversationpolicy.Full, f.tier(t),
				"the tier must follow the roster written during the commit")
		})
	}
}
