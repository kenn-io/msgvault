package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func TestApplyCommitmentSweepTxAtomicVersionCAS(t *testing.T) {
	ctx := t.Context()
	st := openTestStore(t)
	now := time.Date(2026, 4, 21, 15, 0, 0, 0, time.UTC)

	src, err := st.GetOrCreateSource("beeper", "owner@example.test")
	require.NoError(t, err)
	ownerP, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
	require.NoError(t, err)
	alexP, err := st.EnsureParticipant("alex@example.test", "Alex", "example.test")
	require.NoError(t, err)
	alex, _, err := st.CreatePersonFromParticipant(alexP)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(ctx, alex.ID, true)
	require.NoError(t, err)

	convID, err := st.EnsureConversationWithType(src.ID, "dm-cas", string(MessageExportConversationDirectChat), "Alex")
	require.NoError(t, err)
	require.NoError(t, st.EnsureConversationParticipant(convID, ownerP, "member"))
	require.NoError(t, st.EnsureConversationParticipant(convID, alexP, "member"))
	body := "I'll send the spec tonight."
	sentAt := now.Add(-time.Hour)
	msgID, err := st.PersistMessageContext(ctx, &MessagePersistData{
		Message: &Message{
			SourceID: src.ID, ConversationID: convID, SourceMessageID: "cas-1",
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: alexP, Valid: true},
			SentAt: sql.NullTime{Time: sentAt, Valid: true},
		},
		BodyText:   sql.NullString{String: body, Valid: true},
		Recipients: []RecipientSet{{Type: "to", ParticipantIDs: []int64{ownerP}}},
	})
	require.NoError(t, err)

	sum := sha256.Sum256([]byte(body))
	source := peoplesweep.CommitmentSource{
		ID: "m1", MessageID: msgID, Direction: peoplesweep.CommitmentOwedTo,
		Text: body, EventTime: sentAt, RecordedTime: sentAt, ContentSHA256: hex.EncodeToString(sum[:]),
	}
	prepared := &preparedCommitmentSweep{
		through: 5, snapshot: 5, backfillMessageID: -1,
		rows: []preparedCommitmentRow{{
			promise: peoplesweep.CommitmentPromise{
				SourceID: "m1", TargetKey: peoplesweep.CommitmentTargetKey(msgID, peoplesweep.CommitmentOwedTo),
				Direction: peoplesweep.CommitmentOwedTo, Quote: body, Start: 0, End: int64(utf8.RuneCountInString(body)),
				Summary: "Send spec",
			},
			source: source,
		}},
	}
	makeReq := func(expectedVersion int64) peoplesweep.ApplyRequest {
		return peoplesweep.ApplyRequest{
			Lease:       peoplesweep.Lease{PersonID: alex.ID},
			CompletedAt: now,
			Commitment: &peoplesweep.CommitmentResult{
				Window: peoplesweep.CommitmentWindow{
					PersonID:        alex.ID,
					SourceDateRange: "2020-01-01|",
					Window:          peoplesweep.DefaultCommitmentWindow,
					MaxBytes:        peoplesweep.DefaultCommitmentMaxBytes,
					FrontierVersion: expectedVersion,
				},
			},
		}
	}

	// Simulate a concurrent direct-chat restart inserting frontier_version = 1
	// after the worker started with expectedVersion = 0.
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		return st.resetCommitmentBackfillForConversationsTx(ctx, tx, []int64{convID})
	}))

	var applied bool
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		var applyErr error
		applied, applyErr = st.applyCommitmentSweepTx(ctx, tx, makeReq(0), prepared)
		return applyErr
	}))
	assert.False(t, applied, "expectedVersion=0 CAS must reject when frontier_version=1")

	var backfill, version int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT backfill_message_id, frontier_version FROM person_commitment_frontiers WHERE person_id = ?`), alex.ID).Scan(&backfill, &version))
	assert.Equal(t, int64(0), backfill)
	assert.Equal(t, int64(1), version)
	var rowCount int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE person_id = ?`), alex.ID).Scan(&rowCount))
	assert.Zero(t, rowCount, "rejected CAS must not insert commitment rows")

	// Another concurrent reset bumps frontier_version to 2; expectedVersion = 1 must also reject.
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		return st.resetCommitmentBackfillForConversationsTx(ctx, tx, []int64{convID})
	}))
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		var applyErr error
		applied, applyErr = st.applyCommitmentSweepTx(ctx, tx, makeReq(1), prepared)
		return applyErr
	}))
	assert.False(t, applied, "expectedVersion=1 CAS must reject when frontier_version=2")
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT backfill_message_id, frontier_version FROM person_commitment_frontiers WHERE person_id = ?`), alex.ID).Scan(&backfill, &version))
	assert.Equal(t, int64(0), backfill)
	assert.Equal(t, int64(2), version)

	// Matching expectedVersion = 2 succeeds and persists both frontier and promise row.
	require.NoError(t, st.withTxContext(ctx, func(tx *loggedTx) error {
		var applyErr error
		applied, applyErr = st.applyCommitmentSweepTx(ctx, tx, makeReq(2), prepared)
		return applyErr
	}))
	assert.True(t, applied)
	var savedMaxBytes int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT backfill_message_id, frontier_version, max_bytes FROM person_commitment_frontiers WHERE person_id = ?`), alex.ID).Scan(&backfill, &version, &savedMaxBytes))
	assert.Equal(t, int64(-1), backfill)
	assert.Equal(t, int64(2), version)
	assert.Equal(t, peoplesweep.DefaultCommitmentMaxBytes, savedMaxBytes)
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM person_commitments WHERE person_id = ?`), alex.ID).Scan(&rowCount))
	assert.Equal(t, 1, rowCount)
}
