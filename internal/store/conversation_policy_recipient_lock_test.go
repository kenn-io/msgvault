package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestReplaceMessageRecipientsPostgresAcquiresEmbeddingClockBeforeMessage(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL lock-order regression; set MSGVAULT_TEST_DB")
	}
	s.DB().SetMaxOpenConns(4)

	source, err := s.GetOrCreateSource("beeper", "recipient-lock-order")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "room", "Room")
	requirements.NoError(err)
	participantID, err := s.EnsureParticipantByIdentifier(
		"beeper", "synthetic:lock-order-recipient", "Synthetic Lock Order Recipient")
	requirements.NoError(err)
	messageID, err := s.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: room,
		SourceMessageID: "recipient-lock-order", MessageType: "beeper",
	})
	requirements.NoError(err)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	blocker, err := s.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	committed := false
	t.Cleanup(func() {
		if !committed {
			_ = blocker.Rollback()
		}
	})
	_, err = blocker.ExecContext(ctx, `SELECT pg_advisory_xact_lock(
		hashtextextended('msgvault.embedding_change_clock', 0))`)
	requirements.NoError(err)

	replacement := make(chan error, 1)
	go func() {
		replacement <- s.ReplaceMessageRecipientsContext(
			ctx, messageID, "to", []int64{participantID}, []string{"Synthetic Lock Order Recipient"})
	}()

	requirements.Eventually(func() bool {
		var waiting bool
		err := s.DB().QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE datname=current_database()
			  AND pid<>pg_backend_pid()
			  AND wait_event_type='Lock'
			  AND (query LIKE '%msgvault.embedding_change_clock%'
			       OR query LIKE '%WITH affected_participants%'))`).Scan(&waiting)
		return err == nil && waiting
	}, 5*time.Second, 10*time.Millisecond, "recipient replacement did not reach the embedding/message lock wait")

	_, err = blocker.ExecContext(ctx, `SAVEPOINT recipient_message_lock_probe`)
	requirements.NoError(err)
	var lockedID int64
	lockErr := blocker.QueryRowContext(ctx, s.Rebind(
		`SELECT id FROM messages WHERE id=? FOR UPDATE NOWAIT`), messageID).Scan(&lockedID)
	if lockErr != nil {
		_, err = blocker.ExecContext(ctx, `ROLLBACK TO SAVEPOINT recipient_message_lock_probe`)
		requirements.NoError(err)
	}
	commitErr := blocker.Commit()
	committed = true
	requirements.NoError(commitErr)

	select {
	case err := <-replacement:
		requirements.NoError(err, "recipient replacement completes after the embedding lock is released")
	case <-ctx.Done():
		requirements.NoError(ctx.Err(), "recipient replacement did not resume after the embedding lock was released")
	}
	requirements.NoError(lockErr, "recipient replacement must acquire the embedding-change lock before its message row")
	requirements.Equal(messageID, lockedID)
}

func TestCrossSourceRecipientReplacementsDoNotDeadlock(t *testing.T) {
	requirements := require.New(t)
	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL cross-source lock-order regression; set MSGVAULT_TEST_DB")
	}
	s.DB().SetMaxOpenConns(10)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	shared, err := s.EnsureParticipantByIdentifierContext(
		ctx, "beeper", "synthetic:cross-source-shared", "Synthetic Shared Participant",
	)
	requirements.NoError(err)
	newLow, err := s.EnsureParticipantByIdentifierContext(
		ctx, "beeper", "synthetic:cross-source-low", "Synthetic Low Participant",
	)
	requirements.NoError(err)
	newHigh, err := s.EnsureParticipantByIdentifierContext(
		ctx, "beeper", "synthetic:cross-source-high", "Synthetic High Participant",
	)
	requirements.NoError(err)

	createEnvelope := func(account, roomName, messageKey string) int64 {
		source, err := s.GetOrCreateSource("beeper", account)
		requirements.NoError(err)
		room, err := s.EnsureConversation(t.Context(), source.ID, roomName, roomName)
		requirements.NoError(err)
		requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, roomName, conversationpolicy.Full))
		requirements.NoError(s.EnsureConversationParticipantContext(ctx, room, shared, "member"))
		messageID, err := s.UpsertMessageContext(ctx, &store.Message{
			SourceID: source.ID, ConversationID: room,
			SourceMessageID: messageKey, MessageType: "beeper",
		})
		requirements.NoError(err)
		requirements.NoError(s.ReplaceMessageRecipientsContext(
			ctx, messageID, "to", []int64{shared}, []string{"Synthetic Shared Participant"},
		))
		return messageID
	}
	lowMessageID := createEnvelope("synthetic-account-low", "low-room", "low-envelope")
	highMessageID := createEnvelope("synthetic-account-high", "high-room", "high-envelope")
	requirements.Less(lowMessageID, highMessageID)

	lockMessage := func(messageID int64) *sql.Tx {
		blocker, err := s.DB().BeginTx(ctx, nil)
		requirements.NoError(err)
		var lockedID int64
		err = blocker.QueryRowContext(ctx, s.Rebind(
			`SELECT id FROM messages WHERE id=? FOR UPDATE`), messageID).Scan(&lockedID)
		requirements.NoError(err)
		requirements.Equal(messageID, lockedID)
		return blocker
	}
	lowBlocker := lockMessage(lowMessageID)
	highBlocker := lockMessage(highMessageID)
	blockers := []*sql.Tx{lowBlocker, highBlocker}
	committed := make([]bool, len(blockers))
	t.Cleanup(func() {
		for i, blocker := range blockers {
			if !committed[i] {
				_ = blocker.Rollback()
			}
		}
	})

	results := make(chan error, 2)
	go func() {
		results <- s.ReplaceMessageRecipientsContext(
			ctx, highMessageID, "to", []int64{shared, newHigh},
			[]string{"Synthetic Shared Participant", "Synthetic High Participant"},
		)
	}()
	go func() {
		results <- s.ReplaceMessageRecipientsContext(
			ctx, lowMessageID, "to", []int64{shared, newLow},
			[]string{"Synthetic Shared Participant", "Synthetic Low Participant"},
		)
	}()

	requirements.Eventually(func() bool {
		var waiting int
		err := s.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
			WHERE datname=current_database() AND pid<>pg_backend_pid()
			  AND wait_event_type='Lock'
			  AND (query LIKE '%msgvault.recipient_context_invalidation%'
			       OR query LIKE '%msgvault.embedding_change_clock%'
			       OR query LIKE '%FROM messages WHERE id = %'
			       OR query LIKE '%UPDATE messages SET sender_id%'
			       OR query LIKE '%WITH incoming_participants%')`).Scan(&waiting)
		return err == nil && waiting >= 2
	}, 5*time.Second, 10*time.Millisecond, "cross-source replacements did not reach their serialized lock waits")

	requirements.NoError(highBlocker.Commit())
	committed[1] = true
	requirements.NoError(lowBlocker.Commit())
	committed[0] = true

	for range 2 {
		select {
		case err := <-results:
			requirements.NoError(err, "concurrent recipient replacement must complete without a deadlock")
		case <-ctx.Done():
			requirements.NoError(ctx.Err(), "concurrent recipient replacements did not finish")
		}
	}
}

// contextualChatParticipant returns a participant whose Full Beeper room has
// a newest contextual block, so invalidating its context updates messages.
func contextualChatParticipant(t *testing.T, s *store.Store, key string) int64 {
	t.Helper()
	requirements := require.New(t)
	ctx := t.Context()
	chat, err := s.GetOrCreateSource("beeper", key)
	requirements.NoError(err)
	room, err := s.EnsureConversation(ctx, chat.ID, "room", "Room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(ctx, chat.ID, "room", conversationpolicy.Full))
	participantID, err := s.EnsurePhoneParticipantContext(ctx, "+15555550142", "")
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(ctx, room, participantID, "member"))
	_, err = s.UpsertMessage(&store.Message{
		SourceID: chat.ID, ConversationID: room, SourceMessageID: key,
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: participantID, Valid: true},
	})
	requirements.NoError(err)
	return participantID
}

// requireEmbeddingClockBeforeParticipant runs write while another transaction
// holds the embedding-change clock, the way embedding coverage does before it
// locks participant rows. write must wait for the clock before it locks the
// participant, or the two can deadlock.
func requireEmbeddingClockBeforeParticipant(t *testing.T, s *store.Store, participantID int64, write func() error) {
	t.Helper()
	requirements := require.New(t)
	ctx := t.Context()
	blocker, err := s.DB().BeginTx(ctx, nil)
	requirements.NoError(err)
	committed := false
	t.Cleanup(func() {
		if !committed {
			_ = blocker.Rollback()
		}
	})
	_, err = blocker.ExecContext(ctx, `SELECT pg_advisory_xact_lock(
		hashtextextended('msgvault.embedding_change_clock', 0))`)
	requirements.NoError(err)

	written := make(chan error, 1)
	go func() { written <- write() }()
	// The blocker holds only the clock, so a lock request it blocks is the
	// write waiting for that clock. pg_locks, unlike pg_stat_activity, is
	// read fresh inside this transaction.
	for waiting := false; !waiting; {
		requirements.NoError(blocker.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`).Scan(&waiting))
	}

	_, err = blocker.ExecContext(ctx, `SAVEPOINT participant_lock_probe`)
	requirements.NoError(err)
	var lockedID int64
	lockErr := blocker.QueryRowContext(ctx, s.Rebind(
		`SELECT id FROM participants WHERE id = ? FOR UPDATE NOWAIT`), participantID).Scan(&lockedID)
	if lockErr != nil {
		_, err = blocker.ExecContext(ctx, `ROLLBACK TO SAVEPOINT participant_lock_probe`)
		requirements.NoError(err)
	}
	commitErr := blocker.Commit()
	committed = true
	requirements.NoError(commitErr)
	requirements.NoError(<-written, "the write completes once the clock is free")
	requirements.NoError(lockErr, "the write must take the embedding-change clock before it locks the participant")
	requirements.Equal(participantID, lockedID)
}

// A contact observation recorded without a room can invalidate contextual
// chat messages.
func TestRecordContactObservationPostgresAcquiresEmbeddingClockBeforeParticipant(t *testing.T) {
	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL lock-order regression; set MSGVAULT_TEST_DB")
	}
	s.DB().SetMaxOpenConns(4)
	participantID := contextualChatParticipant(t, s, "observation-lock-order")
	native, err := s.GetOrCreateSource("apple_messages", "observation-lock-order")
	require.NoError(t, err)
	requireEmbeddingClockBeforeParticipant(t, s, participantID, func() error {
		_, err := s.RecordContactObservationContext(t.Context(), participantID, store.ParticipantContactObservationInput{
			SourceID: &native.ID, AddressKind: store.ContactAddressDisplayName, OriginalValue: "Synthetic Native Name",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		return err
	})
}

// Linking a participant to a person rebuilds its contextual chat messages.
func TestCreatePersonPostgresAcquiresEmbeddingClockBeforeParticipant(t *testing.T) {
	s := testutil.NewTestStore(t)
	if !s.IsPostgreSQL() {
		t.Skip("PostgreSQL lock-order regression; set MSGVAULT_TEST_DB")
	}
	s.DB().SetMaxOpenConns(4)
	participantID := contextualChatParticipant(t, s, "person-lock-order")
	requireEmbeddingClockBeforeParticipant(t, s, participantID, func() error {
		_, _, err := s.CreatePersonFromParticipantWithDisplayNameContext(t.Context(), participantID, nil)
		return err
	})
}
