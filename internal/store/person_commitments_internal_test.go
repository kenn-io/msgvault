package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func TestScanCommitmentChangesPaginationWithSupersededRows(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)

	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	src, err := st.GetOrCreateSource("signal", "+15550100")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "owner@example.com", "account_email"))

	ownerP, err := st.EnsureParticipant("owner@example.com", "Owner", "example.com")
	require.NoError(t, err)
	alexP, err := st.EnsureParticipant("alex@example.test", "Alex", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)

	convID, err := st.EnsureConversationWithType(src.ID, "dm-alex", "direct_chat", "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))

	seedMsg := func(sourceMsgID, body string, sentAt time.Time) int64 {
		id, err := st.PersistMessageContext(ctx, &MessagePersistData{
			Message: &Message{
				SourceID:        src.ID,
				ConversationID:  convID,
				SourceMessageID: sourceMsgID,
				MessageType:     "signal",
				SenderID:        sql.NullInt64{Int64: alexP, Valid: true},
				SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			},
			BodyText: sql.NullString{String: body, Valid: true},
		})
		require.NoError(t, err)
		return id
	}

	msgA := seedMsg("m-a", "I'll send item A tomorrow.", now.Add(-48*time.Hour))
	msgB := seedMsg("m-b", "I'll send item B tomorrow.", now.Add(-24*time.Hour))

	// Clear any journal rows created during setup, then insert 4 superseded rows
	// for msgA (filling one page of size 4) followed by 1 row for msgB.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM person_sweep_changes WHERE person_id = ?`), person.ID)
	require.NoError(t, err)
	insertChange := func(msgID int64) int64 {
		var seq int64
		err := st.DB().QueryRowContext(ctx, st.Rebind(`INSERT INTO person_sweep_changes
			(person_id, source_lane, message_id, change_kind, recorded_at)
			VALUES (?, ?, ?, 'upsert', ?) RETURNING sequence`),
			person.ID, string(peoplesweep.SourceConversationText), msgID, st.dialect.TimestampParam(now)).Scan(&seq)
		require.NoError(t, err)
		return seq
	}
	var seq4, seq5 int64
	for range 4 {
		seq4 = insertChange(msgA)
	}
	seq5 = insertChange(msgB)

	changes, pageEnd, hitLimit, err := st.scanCommitmentChanges(ctx, person.ID, 0, seq5, 4)
	require.NoError(t, err)
	assert.True(t, hitLimit, "4 raw rows hit the page limit even though dedup collapses them to 1")
	assert.Equal(t, seq4, pageEnd, "high-water sequence stops at the page boundary")
	require.Len(t, changes, 1)
	assert.Equal(t, msgA, changes[0].MessageID)

	// Next page starts after pageEnd and picks up msgB without skipping it.
	nextChanges, nextEnd, nextHitLimit, err := st.scanCommitmentChanges(ctx, person.ID, pageEnd, seq5, 4)
	require.NoError(t, err)
	assert.False(t, nextHitLimit)
	assert.Equal(t, seq5, nextEnd)
	require.Len(t, nextChanges, 1)
	assert.Equal(t, msgB, nextChanges[0].MessageID)
}
