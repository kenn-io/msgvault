package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestWithSourceWriteTxDefersDirectoryProjectionRefreshToCommit(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)

	var personID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`INSERT INTO persons (vcard_uid, display_name) VALUES ('batch-defer-uid', 'Initial Name') RETURNING id`),
	).Scan(&personID))
	require.NoError(t, st.RefreshDirectoryProjectionContext(t.Context()))

	// Mark the person dirty without running a Store transaction so the dirty
	// queue contains one row when WithSourceWriteTxContext begins.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE persons SET display_name = 'Updated Name' WHERE id = ?`), personID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO directory_projection_dirty (person_id) VALUES (?) ON CONFLICT (person_id) DO NOTHING`), personID)
	require.NoError(t, err)

	var dirtyAfterJoinedWrites int
	err = st.WithSourceWriteTxContext(t.Context(), source.ID, func(ctx context.Context) error {
		for _, sid := range []string{"C01:1", "C01:2"} {
			if _, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
				Message: &store.Message{
					SourceID:        source.ID,
					ConversationID:  conv,
					SourceMessageID: sid,
					MessageType:     "slack",
				},
				BodyText:       sql.NullString{String: "hello " + sid, Valid: true},
				PreserveLabels: true,
			}); err != nil {
				return err
			}
		}
		// Read through the active batch transaction so uncommitted deletes
		// would be visible on PostgreSQL READ COMMITTED. Joined calls must not
		// flush directory_projection_dirty before the outer transaction commits.
		return store.ReadDBContext(ctx, st.DB()).QueryRowContext(ctx,
			`SELECT COUNT(*) FROM directory_projection_dirty`).Scan(&dirtyAfterJoinedWrites)
	})
	require.NoError(t, err)
	assert.Equal(t, 1, dirtyAfterJoinedWrites, "joined calls must defer directory projection refresh until outer commit")

	var dirtyAfterCommit int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM directory_projection_dirty`).Scan(&dirtyAfterCommit))
	assert.Zero(t, dirtyAfterCommit, "outer commit must refresh queued directory projections")

	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Query: "Updated Name"})
	require.NoError(t, err)
	require.Len(t, page.People, 1)
	assert.Equal(t, personID, page.People[0].ID)
}

func TestPersistMessageReclassifyClearsPriorProjections(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)

	// Reclassifying a meeting_transcript row to slack must still clear meeting_details.
	meetingID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-meeting",
			MessageType:     "meeting_transcript",
		},
		BodyText:       sql.NullString{String: "notes", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO meeting_details (message_id, projection_version, content_hash, content_json, action_coverage, transcript_state)
		VALUES (?, 1, 'hash', '{}', 'none', 'none')
		ON CONFLICT (message_id) DO UPDATE SET content_hash = excluded.content_hash`),
		meetingID)
	require.NoError(t, err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-meeting",
			MessageType:     "slack",
		},
		BodyText:       sql.NullString{String: "now slack", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	var meetingRows int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM meeting_details WHERE message_id = ?`), meetingID).Scan(&meetingRows))
	assert.Zero(t, meetingRows)

	// Reclassifying a calendar_event row to slack must still clear calendar_events.
	calID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-calendar",
			MessageType:     "calendar_event",
		},
		BodyText:       sql.NullString{String: "invite", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO calendar_events (message_id, projection_version, content_hash, provider_event_id)
		VALUES (?, 1, 'abc', 'ev-1')
		ON CONFLICT (message_id) DO NOTHING`),
		calID)
	require.NoError(t, err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-calendar",
			MessageType:     "slack",
		},
		BodyText:       sql.NullString{String: "now slack", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	var calRows int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM calendar_events WHERE message_id = ?`), calID).Scan(&calRows))
	assert.Zero(t, calRows)

	// Reclassifying an email row to slack must still clear account attribution.
	emailID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-email",
			MessageType:     store.MessageTypeEmail,
		},
		BodyText:       sql.NullString{String: "mail", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE messages SET account_address = 'owner@example.com', account_path = 'inbound' WHERE id = ?`), emailID)
	require.NoError(t, err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "reclassify-email",
			MessageType:     "slack",
		},
		BodyText:       sql.NullString{String: "now slack", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	var acctAddr, acctPath sql.NullString
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT account_address, account_path FROM messages WHERE id = ?`), emailID).Scan(&acctAddr, &acctPath))
	assert.False(t, acctAddr.Valid)
	assert.False(t, acctPath.Valid)
}

func TestPersistMessageOnFTSError(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "OnFTSError is SQLite-only")
	st := testutil.NewTestStore(t)
	require.True(t, st.FTS5Available())
	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)

	// Dropping messages_fts forces FTSUpsert to fail while leaving
	// st.FTS5Available() true. Omit BodyText so upsertMessageBody skips
	// InvalidateFTSForMessage and execution reaches OnFTSError.
	_, err = st.DB().ExecContext(t.Context(), `DROP TABLE messages_fts`)
	require.NoError(t, err)

	var seenErr error
	keptID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "fts-warn-continue",
			MessageType:     "slack",
		},
		PreserveLabels: true,
		FTS:            &store.FTSDoc{Subject: "subject"},
		OnFTSError: func(ftsErr error) error {
			seenErr = ftsErr
			return nil
		},
	})
	require.NoError(t, err)
	require.Error(t, seenErr)
	assert.NotZero(t, keptID)

	sentinel := errors.New("abort on fts")
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "fts-callback-abort",
			MessageType:     "slack",
		},
		PreserveLabels: true,
		FTS:            &store.FTSDoc{Subject: "subject"},
		OnFTSError: func(error) error {
			return sentinel
		},
	})
	require.ErrorIs(t, err, sentinel)

	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        source.ID,
			ConversationID:  conv,
			SourceMessageID: "fts-default-abort",
			MessageType:     "slack",
		},
		PreserveLabels: true,
		FTS:            &store.FTSDoc{Subject: "subject"},
	})
	require.Error(t, err)

	ids, err := st.MessageExistsBatch(source.ID, []string{
		"fts-warn-continue", "fts-callback-abort", "fts-default-abort",
	})
	require.NoError(t, err)
	assert.Contains(t, ids, "fts-warn-continue")
	assert.NotContains(t, ids, "fts-callback-abort")
	assert.NotContains(t, ids, "fts-default-abort")
}

func TestPersistMessagesBatchMatchesSingleMessageSemantics(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	require.NoError(t, st.EnableEmbeddingChangeJournal(t.Context()))

	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(source.ID, "owner@example.com", "manual"))
	conv, err := st.EnsureConversationWithType(source.ID, "C01", "channel", "general")
	require.NoError(t, err)
	ownerPID, err := st.EnsureParticipant("owner@example.com", "Owner", "example.com")
	require.NoError(t, err)
	otherPID, err := st.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(t, err)

	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	r1 := []store.ReactionRef{{ParticipantID: otherPID, Type: "emoji", Value: "thumbsup", CreatedAt: now}}
	rEmpty := []store.ReactionRef{}

	// Initial insert batch of 3 messages (owner, other with hidden HTML + edited + reaction, bodyless).
	initial := []*store.MessagePersistData{
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-1",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
				SentAt: sql.NullTime{Time: now, Valid: true},
			},
			BodyText:       sql.NullString{String: "owner initial text", Valid: true},
			RawMIME:        []byte(`{"ts":"1"}`),
			RawFormat:      "slack_json",
			Recipients:     []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{ownerPID}, DisplayNames: []string{"Owner"}}},
			Reactions:      &rEmpty,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "owner initial text", FromAddr: "Owner"},
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-2",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				SentAt: sql.NullTime{Time: now.Add(time.Second), Valid: true},
			},
			BodyText:       sql.NullString{String: "other message", Valid: true},
			BodyHTML:       sql.NullString{String: `<span style="display:none">secret</span>visible`, Valid: true},
			RawMIME:        []byte(`{"ts":"2"}`),
			RawFormat:      "slack_json",
			Recipients:     []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{otherPID}, DisplayNames: []string{"Other"}}},
			Reactions:      &r1,
			Edited:         true,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "other message", FromAddr: "Other"},
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-3",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				SentAt: sql.NullTime{Time: now.Add(2 * time.Second), Valid: true},
			},
			RawMIME:        []byte(`{"ts":"3"}`),
			RawFormat:      "slack_json",
			Reactions:      &rEmpty,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "", FromAddr: "Other"},
		},
	}
	ids, err := st.PersistMessagesContext(t.Context(), initial)
	require.NoError(t, err)
	require.Len(t, ids, 3)
	assert.Equal(t, int64(1), initial[1].ReactionsAdded)

	// Verify insert columns: is_from_me, is_edited, hidden_text_present, embedding_revision, FTS, raw.
	var fromMe1, edited1, hidden1 bool
	var embRev1 int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_from_me, is_edited, hidden_text_present, embedding_revision FROM messages WHERE id = ?`), ids[0]).Scan(&fromMe1, &edited1, &hidden1, &embRev1))
	assert.True(t, fromMe1)
	assert.False(t, edited1)
	assert.False(t, hidden1)
	assert.Equal(t, int64(1), embRev1)

	var fromMe2, edited2, hidden2 bool
	var embRev2 int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_from_me, is_edited, hidden_text_present, embedding_revision FROM messages WHERE id = ?`), ids[1]).Scan(&fromMe2, &edited2, &hidden2, &embRev2))
	assert.False(t, fromMe2)
	assert.True(t, edited2)
	assert.True(t, hidden2)
	assert.Equal(t, int64(1), embRev2)

	raw2, err := st.GetMessageRawContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"ts":"2"}`, string(raw2))

	_, found, err := st.SearchMessages("initial", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), found)

	// Mixed update + insert batch: b-1 unchanged, b-2 body edited + reaction swapped + mention added, b-4 new.
	r2 := []store.ReactionRef{{ParticipantID: ownerPID, Type: "emoji", Value: "rocket", CreatedAt: now}}
	mixed := []*store.MessagePersistData{
		initial[0],
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-2",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				SentAt: sql.NullTime{Time: now.Add(time.Second), Valid: true},
			},
			BodyText:       sql.NullString{String: "updated searchword", Valid: true},
			RawMIME:        []byte(`{"ts":"2","v":2}`),
			RawFormat:      "slack_json",
			Recipients:     []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{otherPID}, DisplayNames: []string{"Other"}}, {Type: "mention", ParticipantIDs: []int64{ownerPID}, DisplayNames: []string{"Owner"}}},
			Reactions:      &r2,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "updated searchword", FromAddr: "Other"},
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-4",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
				SentAt: sql.NullTime{Time: now.Add(3 * time.Second), Valid: true},
			},
			BodyText:       sql.NullString{String: "fourth freshword", Valid: true},
			RawMIME:        []byte(`{"ts":"4"}`),
			RawFormat:      "slack_json",
			Reactions:      &rEmpty,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "fourth freshword", FromAddr: "Owner"},
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv, SourceMessageID: "b-5",
				MessageType: "slack", SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				SentAt: sql.NullTime{Time: now.Add(4 * time.Second), Valid: true},
			},
			BodyText:       sql.NullString{String: "fifth freshword", Valid: true},
			RawMIME:        []byte(`{"ts":"5"}`),
			RawFormat:      "slack_json",
			Reactions:      &rEmpty,
			PreserveLabels: true,
			FTS:            &store.FTSDoc{Body: "fifth freshword", FromAddr: "Other"},
		},
	}
	// Re-encode b-1 from a legacy uncompressed row and relabel b-3.
	// Both still have the same decoded bytes, only b-2 should enter history.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE message_raw SET raw_data = ?, compression = NULL WHERE message_id = ?`), initial[0].RawMIME, ids[0])
	require.NoError(t, err)
	initial[2].RawFormat = "chat_json"
	mixed = append(mixed, initial[2])
	if st.IsPostgreSQL() {
		require.True(t, st.CanBatchPersistMessages(mixed))
	}
	ids2, err := st.PersistMessagesContext(t.Context(), mixed)
	require.NoError(t, err)
	assert.Equal(t, ids[0], ids2[0])
	assert.Equal(t, ids[1], ids2[1])
	assert.NotZero(t, ids2[2])
	assert.NotZero(t, ids2[3])
	assert.Equal(t, int64(1), mixed[1].ReactionsAdded)
	var historyCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM message_raw_history").Scan(&historyCount))
	assert.Equal(t, 1, historyCount)
	updated, err := st.GetMessageContext(t.Context(), ids[1])
	require.NoError(t, err)
	require.Len(t, updated.RawVersions, 1)
	assert.Equal(t, "slack_json", updated.RawVersions[0].RawFormat)
	raw2, err = st.GetMessageRawContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.JSONEq(t, `{"ts":"2","v":2}`, string(raw2))

	// Revert b-2 in a transaction that is already open, then abort the import.
	// The new version and the raw overwrite must roll back together.
	abort := errors.New("abort import")
	err = st.WithSourceWriteTxContext(t.Context(), source.ID, func(ctx context.Context) error {
		db := store.ReadDBContext(ctx, st.DB())
		var beforeWrite time.Time
		if st.IsPostgreSQL() {
			if err := db.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&beforeWrite); err != nil {
				return err
			}
		}
		if _, err := st.PersistMessagesContext(ctx, initial[:2]); err != nil {
			return err
		}
		versions, err := store.MessageRawVersionsContext(ctx, db, st.Rebind, ids[1])
		if err != nil {
			return err
		}
		require.Len(t, versions, 2)
		if st.IsPostgreSQL() {
			assert.GreaterOrEqual(t, versions[1].ReplacedAt, beforeWrite)
		}
		return abort
	})
	require.ErrorIs(t, err, abort)
	updated, err = st.GetMessageContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.Len(t, updated.RawVersions, 1)
	raw2, err = st.GetMessageRawContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.Equal(t, mixed[1].RawMIME, raw2)

	// b-2 must preserve is_edited=true, bump embedding_revision to 2, clear hidden_text_present, update FTS + reactions + mentions.
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_edited, hidden_text_present, embedding_revision FROM messages WHERE id = ?`), ids[1]).Scan(&edited2, &hidden2, &embRev2))
	assert.True(t, edited2)
	assert.False(t, hidden2)
	assert.Equal(t, int64(2), embRev2)

	var reactionVal string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT reaction_value FROM reactions WHERE message_id = ?`), ids[1]).Scan(&reactionVal))
	assert.Equal(t, "rocket", reactionVal)

	var mentionCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM message_recipients WHERE message_id = ? AND recipient_type = 'mention'`), ids[1]).Scan(&mentionCount))
	assert.Equal(t, 1, mentionCount)

	_, foundUpdated, err := st.SearchMessages("searchword", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(1), foundUpdated)
	_, foundFresh, err := st.SearchMessages("freshword", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), foundFresh)

	// Embedding journal must have captured inserts and body update.
	changes, err := st.ScanEmbeddingChanges(t.Context(), 0, 50)
	require.NoError(t, err)
	assert.NotEmpty(t, changes)

	// Updating an unsent message with omitted IsSent must preserve is_sent=false.
	unsentBatch := []*store.MessagePersistData{
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-unsent-1", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				IsSent:   sql.NullBool{Bool: false, Valid: true},
			},
			BodyText:       sql.NullString{String: "draft one", Valid: true},
			PreserveLabels: true,
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-unsent-2", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
				IsSent:   sql.NullBool{Bool: true, Valid: true},
			},
			BodyText:       sql.NullString{String: "sent two", Valid: true},
			PreserveLabels: true,
		},
	}
	unsentIDs, err := st.PersistMessagesContext(t.Context(), unsentBatch)
	require.NoError(t, err)
	_, err = st.PersistMessagesContext(t.Context(), []*store.MessagePersistData{
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-unsent-1", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
			},
			BodyText:       sql.NullString{String: "draft one updated", Valid: true},
			PreserveLabels: true,
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-unsent-2", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: otherPID, Valid: true},
			},
			BodyText:       sql.NullString{String: "sent two updated", Valid: true},
			PreserveLabels: true,
		},
	})
	require.NoError(t, err)
	var isSent1, isSent2 bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_sent FROM messages WHERE id = ?`), unsentIDs[0]).Scan(&isSent1))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_sent FROM messages WHERE id = ?`), unsentIDs[1]).Scan(&isSent2))
	assert.False(t, isSent1, "omitted IsSent on update must preserve stored is_sent=false")
	assert.True(t, isSent2)

	// Existing non-email message with a stored 'from' email envelope must preserve
	// envelope-based attribution when updated in a batch with omitted recipients.
	envID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, ConversationID: conv,
			SourceMessageID: "b-env-1", MessageType: "slack",
			SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
		},
		BodyText: sql.NullString{String: "relayed from external", Valid: true},
		Recipients: []store.RecipientSet{{
			Type:           "from",
			ParticipantIDs: []int64{ownerPID},
			DisplayNames:   []string{"External"},
			EmailAddresses: []string{"external@example.com"},
		}},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	_, err = st.PersistMessagesContext(t.Context(), []*store.MessagePersistData{
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-env-1", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
			},
			BodyText:       sql.NullString{String: "relayed update without recipients", Valid: true},
			PreserveLabels: true,
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "b-env-2", MessageType: "slack",
				SenderID: sql.NullInt64{Int64: ownerPID, Valid: true},
			},
			BodyText:       sql.NullString{String: "companion owner message", Valid: true},
			PreserveLabels: true,
		},
	})
	require.NoError(t, err)
	var envFromMe bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_from_me FROM messages WHERE id = ?`), envID).Scan(&envFromMe))
	assert.False(t, envFromMe, "stored non-owner from envelope must override owner sender_id on recipientless batch update")

	// Retracting b-2 must discard both its current and earlier payloads.
	initial[1].ClearRawHistory = true
	_, err = st.PersistMessagesContext(t.Context(), initial[:2])
	require.NoError(t, err)
	updated, err = st.GetMessageContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.Empty(t, updated.RawVersions)
	raw2, err = st.GetMessageRawContext(t.Context(), ids[1])
	require.NoError(t, err)
	assert.Equal(t, initial[1].RawMIME, raw2)
}

func TestPersistMessagesBatchFallsBackOnReclassification(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)

	meetingID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, ConversationID: conv,
			SourceMessageID: "batch-reclass-1", MessageType: "meeting_transcript",
		},
		BodyText:       sql.NullString{String: "notes", Valid: true},
		PreserveLabels: true,
	})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO meeting_details (message_id, projection_version, content_hash, content_json, action_coverage, transcript_state)
		VALUES (?, 1, 'hash', '{}', 'none', 'none')
		ON CONFLICT (message_id) DO UPDATE SET content_hash = excluded.content_hash`), meetingID)
	require.NoError(t, err)

	_, err = st.PersistMessagesContext(t.Context(), []*store.MessagePersistData{
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "batch-reclass-1", MessageType: "slack",
			},
			BodyText:       sql.NullString{String: "now slack", Valid: true},
			PreserveLabels: true,
		},
		{
			Message: &store.Message{
				SourceID: source.ID, ConversationID: conv,
				SourceMessageID: "batch-reclass-2", MessageType: "slack",
			},
			BodyText:       sql.NullString{String: "second slack", Valid: true},
			PreserveLabels: true,
		},
	})
	require.NoError(t, err)

	var meetingRows int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM meeting_details WHERE message_id = ?`), meetingID).Scan(&meetingRows))
	assert.Zero(t, meetingRows)
}

func TestResolveConversationParticipantsBatch(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "general")
	require.NoError(t, err)

	inputs := []store.ConversationParticipantIdentity{
		{IdentifierType: "slack", IdentifierValue: "T01:UA", DisplayName: "Alice", Email: "alice@example.com"},
		{IdentifierType: "slack", IdentifierValue: "T01:UB", DisplayName: "Bob", Email: "bob@example.com"},
	}
	// First call admits both participants (write path).
	first, err := st.ResolveConversationParticipantsContext(t.Context(), conv, inputs)
	require.NoError(t, err)
	require.Len(t, first, 2)
	assert.NotZero(t, first[0].ParticipantID)
	assert.NotZero(t, first[1].ParticipantID)
	assert.NotEqual(t, first[0].ParticipantID, first[1].ParticipantID)

	// Second call hits the single shared-transaction fast path and returns identical IDs.
	second, err := st.ResolveConversationParticipantsContext(t.Context(), conv, inputs)
	require.NoError(t, err)
	assert.Equal(t, first, second)
}
