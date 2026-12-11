package store_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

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
