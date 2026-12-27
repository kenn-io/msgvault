package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMergePayloadFingerprintCandidatesUseSenderAndCanonicalTimestamp(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	instant := time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)
	source := []mergeMessage{
		{kind: sql.NullString{String: "email", Valid: true}, sender: sql.NullInt64{Int64: 7, Valid: true}, sent: sql.NullTime{Time: instant, Valid: true}},
		{kind: sql.NullString{String: "email", Valid: true}, sender: sql.NullInt64{Int64: 7, Valid: true}, sent: sql.NullTime{Time: instant.Add(time.Minute), Valid: true}},
	}
	candidates := mergePayloadFingerprintCandidateKeys(source)
	require.Len(candidates, 2)

	equivalentOffset := mergeMessage{
		kind: sql.NullString{String: "email", Valid: true}, sender: sql.NullInt64{Int64: 7, Valid: true},
		sent: sql.NullTime{Time: instant.In(time.FixedZone("example offset", 2*60*60)), Valid: true},
	}
	assert.True(mergePayloadFingerprintCandidate(equivalentOffset, candidates),
		"the same instant must remain a candidate when its stored UTC offset differs")

	differentSender := equivalentOffset
	differentSender.sender = sql.NullInt64{Int64: 8, Valid: true}
	assert.False(mergePayloadFingerprintCandidate(differentSender, candidates))

	differentInstant := equivalentOffset
	differentInstant.sent = sql.NullTime{Time: instant.Add(time.Second), Valid: true}
	assert.False(mergePayloadFingerprintCandidate(differentInstant, candidates))

	missingSender := equivalentOffset
	missingSender.sender = sql.NullInt64{}
	assert.False(mergePayloadFingerprintCandidate(missingSender, candidates))

	unstableChat := equivalentOffset
	unstableChat.kind = sql.NullString{String: "beeper", Valid: true}
	unstableChat.chatID = sql.NullString{String: "account-local-id", Valid: true}
	assert.False(mergePayloadFingerprintCandidate(unstableChat, candidates))
}

func TestSourceMergePlanFingerprintsOnlyRowsWithDestinationCandidates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	st := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "merge-fingerprint-candidates.db"))

	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(err)
	senderID, err := st.EnsureParticipant("owner@example.test", "Example Owner", "example.test")
	require.NoError(err)

	baseTime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	addMessage := func(sourceID int64, conversationID, providerID, body string, sentAt time.Time) {
		conversation, err := st.EnsureConversation(t.Context(), sourceID, conversationID, "Example chat")
		require.NoError(err)
		messageID, err := st.UpsertMessage(&Message{
			SourceID: sourceID, ConversationID: conversation, SourceMessageID: providerID,
			MessageType: "beeper", SenderID: sql.NullInt64{Int64: senderID, Valid: true},
			SentAt: sql.NullTime{Time: sentAt, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(messageID, sql.NullString{String: body, Valid: true}, sql.NullString{}))
	}
	addMessage(into.ID, "!shared:example.test", "destination", "Destination body", baseTime)
	addMessage(from.ID, "!shared:example.test", "matching-source", "Different source body", baseTime)
	addMessage(from.ID, "!source-only:example.test", "nonmatching-source", "Nonmatching source body", baseTime.Add(time.Minute))
	addMessage(into.ID, "!destination-only:example.test", "unrelated", "Destination-only body", baseTime.Add(2*time.Minute))

	var plan sourceMergePlan
	err = st.withTxContext(t.Context(), func(tx *loggedTx) error {
		var planErr error
		plan, planErr = buildSourceMergePlan(t.Context(), tx, from.ID, into.ID, &SourceMergeResult{})
		if planErr != nil {
			return planErr
		}
		existing, err := mergeReadMessages(t.Context(), tx, into.ID, false,
			mergePayloadFingerprintCandidateKeys(plan.messages), mergeRFC822FingerprintCandidateIDs(plan.messages))
		require.NoError(err)
		require.Len(existing, 1, "destination-only rows are streamed without retaining their metadata")
		assert.Equal("destination", existing[0].providerID.String)
		return nil
	})
	require.NoError(err)
	require.Len(plan.messages, 2)
	assert.NotEmpty(plan.messages[0].fingerprint, "the source message with a destination identity candidate is fingerprinted")
	assert.Empty(plan.messages[1].fingerprint, "a complete source payload without any destination candidate is not fingerprinted")
}

func TestCopyMergedMessageEvidenceRelayedSender(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := sqliteTestStoreAt(t, filepath.Join(t.TempDir(), "merge.db"))
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	requirements.NoError(err)
	author, err := st.EnsureParticipantByIdentifier("github", "alice", "Alice")
	requirements.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "")
	requirements.NoError(err)
	from, err := st.UpsertMessage(&Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "from", MessageType: "email"})
	requirements.NoError(err)
	into, err := st.UpsertMessage(&Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "into", MessageType: "email"})
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address, is_relayed) VALUES (?, ?, 'from', 'notifications@github.com', TRUE)`, from, author)
	requirements.NoError(err)
	tx, err := st.DB().BeginTx(t.Context(), nil)
	requirements.NoError(err)
	requirements.NoError(copyMergedMessageEvidence(t.Context(), &loggedTx{Tx: tx, rebind: st.Rebind}, from, into, source.ID))
	requirements.NoError(tx.Commit())
	var participant int64
	var address string
	var relayed bool
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT participant_id, email_address, is_relayed FROM message_recipients WHERE message_id = ? AND recipient_type = 'from'`, into).Scan(&participant, &address, &relayed))
	assertions.Equal(author, participant)
	assertions.Equal("notifications@github.com", address)
	assertions.True(relayed)
}

func TestMergeSourcesTransfersAcrossBatchBoundaries(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}
	st.sourceMergeBatchSizeOverride = 2
	from, err := st.GetOrCreateSource("beeper", "batch-history")
	require.NoError(err)
	into, err := st.GetOrCreateSource("beeper", "batch-live")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), from.ID, "!batch:example.test", "Example chat")
	require.NoError(err)
	const messages = 5 // Two full batches and a final partial batch.
	for i := range messages {
		_, err := st.UpsertMessage(&Message{
			SourceID: from.ID, ConversationID: room, SourceMessageID: fmt.Sprintf("message-%d", i), MessageType: "beeper",
		})
		require.NoError(err)
	}
	result, err := st.MergeSourcesContext(t.Context(), MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
	require.NoError(err)
	assert.Equal(int64(messages), result.MessagesMoved)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages m
 WHERE m.source_id = ? AND m.deleted_at IS NULL AND EXISTS (
 SELECT 1 FROM source_merge_archive_only_messages a WHERE a.message_id = m.id AND a.original_source_message_id LIKE 'message-%')`), into.ID).Scan(&count))
	assert.Equal(messages, count)
}
