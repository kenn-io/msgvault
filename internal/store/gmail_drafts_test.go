package store_test

import (
	"database/sql"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func gmailTestBuild(sourceID, conversationID int64, receipt store.GmailDraftReceipt, raw []byte) func([]int64) *store.MessagePersistData {
	return func(ids []int64) *store.MessagePersistData {
		return &store.MessagePersistData{
			Message: &store.Message{
				SourceID: sourceID, SourceMessageID: receipt.GmailMessageID,
				ConversationID: conversationID, MessageType: store.MessageTypeEmail,
				SenderID: sql.NullInt64{Int64: ids[0], Valid: true},
			},
			Conversation: &store.ConversationPersistData{
				SourceConversationID: receipt.ThreadID,
				ConversationType:     "email_thread",
				Title:                "Draft thread",
			},
			BodyText: sql.NullString{String: string(raw), Valid: true},
			RawMIME:  raw,
			Recipients: []store.RecipientSet{
				{Type: "from", ParticipantIDs: ids[:1], EmailAddresses: []string{"alice@example.com"}},
				{Type: "to", ParticipantIDs: ids[1:], EmailAddresses: []string{"user@example.com"}},
			},
		}
	}
}

func TestManagedGmailDraftLifecycleAndRetention(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-1", "Draft thread")
	require.NoError(err)
	participants := []store.ParticipantPersistData{
		{EmailAddress: "alice@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	receipt := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: "gmail-draft-1",
		GmailMessageID: "gmail-message-1", ThreadID: "thread-1",
	}
	draft, err := st.PersistGmailDraftContext(t.Context(), receipt, participants,
		gmailTestBuild(source.ID, conversationID, receipt, []byte("old")))
	require.NoError(err)
	require.Equal(int64(1), draft.Revision)
	require.NotEmpty(draft.DraftID)

	var labelCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = ? AND l.source_label_id = 'DRAFT'
	`), draft.CurrentMessageID).Scan(&labelCount))
	assert.Equal(1, labelCount)

	candidate := []byte("new")
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, 1, store.GmailDraftOperationEdit, candidate)
	require.NoError(err)
	require.NoError(st.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, 1, "accepted_local_failed", "gmail-message-2"))
	replacement := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: receipt.GmailDraftID,
		GmailMessageID: "gmail-message-2", ThreadID: receipt.ThreadID,
	}
	published, err := st.PublishGmailDraftReplacementContext(
		t.Context(), draft.DraftID, 1, replacement.GmailMessageID, participants,
		gmailTestBuild(source.ID, conversationID, replacement, candidate),
	)
	require.NoError(err)
	assert.Equal(int64(2), published.Revision)
	assert.Equal(replacement.GmailMessageID, published.CurrentReceipt.GmailMessageID)
	var deleted sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE id = ?`), draft.CurrentMessageID).Scan(&deleted))
	assert.True(deleted.Valid)

	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, 2, store.GmailDraftOperationDelete, nil)
	require.NoError(err)
	loaded, err := st.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	require.NotNil(loaded.Pending)
	assert.Equal(store.GmailDraftOperationDelete, loaded.Pending.Operation)

	finished, err := st.FinishGmailDraftDeleteContext(t.Context(), draft.DraftID, 2)
	require.NoError(err)
	assert.Equal(int64(3), finished.Revision)
	assert.NotNil(finished.DiscardedAt)
	assert.Nil(finished.Pending)

	// Archive GC is SQLite-only; the lifecycle above runs on both backends.
	if !st.IsPostgreSQL() {
		plan, err := st.PlanGCContext(t.Context(), store.GCFilter{})
		require.NoError(err)
		assert.Equal(int64(1), plan.SourceDeleted)
	}
}

func TestGmailDraftAdoptObservationReusesOrInsertsMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "adopt@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "adopt-thread", "Adopt thread")
	require.NoError(err)
	participants := []store.ParticipantPersistData{
		{EmailAddress: "adopt@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	makeDraft := func(draftID, messageID string) store.GmailDraft {
		receipt := store.GmailDraftReceipt{
			SourceID: source.ID, GmailDraftID: draftID,
			GmailMessageID: messageID, ThreadID: "adopt-thread",
		}
		draft, persistErr := st.PersistGmailDraftContext(t.Context(), receipt, participants,
			gmailTestBuild(source.ID, conversationID, receipt, []byte("original")))
		require.NoError(persistErr)
		return draft
	}

	draft := makeDraft("gmail-draft-reuse", "gmail-message-original")
	existingMessageID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: "gmail-message-observed",
			ConversationID: conversationID, MessageType: store.MessageTypeEmail,
		},
		Conversation: &store.ConversationPersistData{
			SourceConversationID: "adopt-thread", ConversationType: "email_thread",
		},
		BodyText: sql.NullString{String: "observed", Valid: true},
		RawMIME:  []byte("observed"),
	})
	require.NoError(err)
	observed := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: "gmail-draft-reuse",
		GmailMessageID: "gmail-message-observed", ThreadID: "adopt-thread",
	}
	adopted, err := st.AdoptGmailDraftObservationContext(t.Context(), draft.DraftID, 1, observed, participants,
		gmailTestBuild(source.ID, conversationID, observed, []byte("observed")))
	require.NoError(err)
	assert.Equal(existingMessageID, adopted.CurrentMessageID)
	assert.Equal(int64(2), adopted.Revision)
	assert.Equal(observed.GmailMessageID, adopted.CurrentReceipt.GmailMessageID)
	var predecessorDeleted sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at FROM messages WHERE id = ?
	`), draft.CurrentMessageID).Scan(&predecessorDeleted))
	assert.True(predecessorDeleted.Valid)

	fresh := makeDraft("gmail-draft-insert", "gmail-message-original-2")
	observed = store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: fresh.CurrentReceipt.GmailDraftID,
		GmailMessageID: "gmail-message-inserted", ThreadID: "adopt-thread",
	}
	adopted, err = st.AdoptGmailDraftObservationContext(t.Context(), fresh.DraftID, 1, observed, participants,
		gmailTestBuild(source.ID, conversationID, observed, []byte("inserted")))
	require.NoError(err)
	assert.NotEqual(fresh.CurrentMessageID, adopted.CurrentMessageID)
	assert.Equal("gmail-message-inserted", adopted.CurrentReceipt.GmailMessageID)

	unchanged, err := st.AdoptGmailDraftObservationContext(t.Context(), adopted.DraftID, adopted.Revision, observed, participants,
		gmailTestBuild(source.ID, conversationID, observed, []byte("inserted")))
	require.NoError(err)
	assert.Equal(adopted.CurrentMessageID, unchanged.CurrentMessageID)
	assert.Equal(adopted.Revision, unchanged.Revision)
	var currentDeleted sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at FROM messages WHERE id = ?
	`), unchanged.CurrentMessageID).Scan(&currentDeleted))
	assert.False(currentDeleted.Valid)
}

func TestGmailDraftAbortClearsClaim(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "abort@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "abort-thread", "Abort thread")
	require.NoError(err)
	receipt := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: "gmail-draft-abort",
		GmailMessageID: "gmail-message-abort", ThreadID: "abort-thread",
	}
	draft, err := st.PersistGmailDraftContext(t.Context(), receipt,
		[]store.ParticipantPersistData{{EmailAddress: "abort@example.com"}, {EmailAddress: "user@example.com"}},
		gmailTestBuild(source.ID, conversationID, receipt, []byte("original")))
	require.NoError(err)
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, 1, store.GmailDraftOperationEdit, []byte("candidate"))
	require.NoError(err)

	active, err := st.AbortGmailDraftContext(t.Context(), draft.DraftID, 1)
	require.NoError(err)
	assert.Equal(int64(1), active.Revision)
	assert.Nil(active.Pending)
	loaded, err := st.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Nil(loaded.Pending)
}

func TestGmailDraftPendingOriginalRetainedByGC(t *testing.T) {
	testutil.SkipIfPostgres(t, "archive GC is SQLite-only")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "pending@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "pending-thread", "Pending thread")
	require.NoError(err)
	participants := []store.ParticipantPersistData{
		{EmailAddress: "pending@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	receipt := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: "gmail-draft-pending",
		GmailMessageID: "gmail-message-pending", ThreadID: "pending-thread",
	}
	draft, err := st.PersistGmailDraftContext(t.Context(), receipt, participants,
		gmailTestBuild(source.ID, conversationID, receipt, []byte("original")))
	require.NoError(err)
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision,
		store.GmailDraftOperationEdit, []byte("candidate"))
	require.NoError(err)

	// A sync deletion can arrive while the local replacement is pending.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?
	`), draft.CurrentMessageID)
	require.NoError(err)

	plan, err := st.PlanGCContext(t.Context(), store.GCFilter{})
	require.NoError(err)
	assert.Zero(plan.SourceDeleted)
	assert.Empty(plan.SourceDeletedIDs)
	deleted, err := st.ExecuteGCContext(t.Context(), plan)
	require.NoError(err)
	assert.Zero(deleted)
	_, err = st.GetMessageContext(t.Context(), draft.CurrentMessageID)
	require.NoError(err)
}

func TestGmailDraftRefusesInvalidTransitions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread-refusals", "Draft thread")
	require.NoError(err)
	participants := []store.ParticipantPersistData{{EmailAddress: "alice@example.com"}, {EmailAddress: "user@example.com"}}
	receipt := store.GmailDraftReceipt{SourceID: source.ID, GmailDraftID: "gmail-draft-refusals", GmailMessageID: "gmail-message-refusals", ThreadID: "thread-refusals"}
	draft, err := st.PersistGmailDraftContext(t.Context(), receipt, participants, gmailTestBuild(source.ID, conversationID, receipt, []byte("body")))
	require.NoError(err)
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision+1, store.GmailDraftOperationDelete, nil)
	require.ErrorIs(err, store.ErrGmailDraftRevision)
	_, err = st.FinishGmailDraftDeleteContext(t.Context(), draft.DraftID, draft.Revision)
	require.ErrorIs(err, store.ErrGmailDraftState)

	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationEdit, []byte("candidate"))
	require.NoError(err)
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationDelete, nil)
	require.ErrorIs(err, store.ErrGmailDraftPending)
	_, err = st.FinishGmailDraftDeleteContext(t.Context(), draft.DraftID, draft.Revision)
	require.ErrorIs(err, store.ErrGmailDraftState)

	observed := receipt
	observed.GmailMessageID = "gmail-message-replacement"
	_, err = st.AdoptGmailDraftObservationContext(t.Context(), draft.DraftID, draft.Revision, observed, participants,
		gmailTestBuild(source.ID, conversationID, observed, []byte("external edit")))
	require.ErrorIs(err, store.ErrGmailDraftPending)

	require.NoError(st.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, draft.Revision, "accepted_local_failed", observed.GmailMessageID))
	_, err = st.PublishGmailDraftReplacementContext(t.Context(), draft.DraftID, draft.Revision, observed.GmailMessageID, participants,
		gmailTestBuild(source.ID, conversationID, observed, []byte("not the candidate")))
	require.Error(err)
	loaded, err := st.GetGmailDraftContext(t.Context(), draft.DraftID)
	require.NoError(err)
	assert.Equal(draft.Revision, loaded.Revision)
	assert.Equal(draft.CurrentMessageID, loaded.CurrentMessageID)
	require.NotNil(loaded.Pending)
	assert.Equal([]byte("candidate"), loaded.Pending.Raw)
	var replacementCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?
	`), source.ID, observed.GmailMessageID).Scan(&replacementCount))
	assert.Zero(replacementCount)

	_, err = st.AbortGmailDraftContext(t.Context(), draft.DraftID, draft.Revision)
	require.NoError(err)
	_, err = st.ClaimGmailDraftContext(t.Context(), draft.DraftID, draft.Revision, store.GmailDraftOperationDelete, nil)
	require.NoError(err)
	finished, err := st.FinishGmailDraftDeleteContext(t.Context(), draft.DraftID, draft.Revision)
	require.NoError(err)
	require.NotNil(finished.DiscardedAt)
	for _, operation := range []string{store.GmailDraftOperationEdit, store.GmailDraftOperationDelete} {
		_, err = st.ClaimGmailDraftContext(t.Context(), finished.DraftID, finished.Revision, operation, []byte("candidate"))
		require.ErrorIs(err, store.ErrGmailDraftState, operation)
	}
}

func TestGmailDraftAdoptExistingMessageUpdatesAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "adopt-att@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "adopt-att-thread", "Draft thread")
	require.NoError(err)
	participants := []store.ParticipantPersistData{
		{EmailAddress: "adopt-att@example.com", Domain: "example.com"},
		{EmailAddress: "user@example.com", Domain: "example.com"},
	}
	initial := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: "gmail-draft-att",
		GmailMessageID: "gmail-message-att-1", ThreadID: "adopt-att-thread",
	}
	draft, err := st.PersistGmailDraftContext(t.Context(), initial, participants,
		gmailTestBuild(source.ID, conversationID, initial, []byte("original")))
	require.NoError(err)

	existingID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, SourceMessageID: "gmail-message-att-2",
			ConversationID: conversationID, MessageType: store.MessageTypeEmail,
		},
		BodyText: sql.NullString{String: "archived-body", Valid: true},
		RawMIME:  []byte("archived-raw"),
	})
	require.NoError(err)
	observed := store.GmailDraftReceipt{
		SourceID: source.ID, GmailDraftID: initial.GmailDraftID,
		GmailMessageID: "gmail-message-att-2", ThreadID: "adopt-att-thread",
	}
	hash := strings.Repeat("a", 64)
	writes := []store.AttachmentWrite{{
		Filename:      "photo.png",
		MIMEType:      "image/png",
		StoragePath:   "aa/" + hash,
		ContentHash:   hash,
		Size:          9,
		MediaType:     "image",
		Width:         640,
		Height:        480,
		SourcePartKey: "part:1.2",
		State:         attachmentpolicy.StateStored,
	}}

	// Mismatched message identity must fail before updating attachments.
	wrongReceipt := observed
	wrongReceipt.GmailMessageID = "wrong-message-id"
	_, err = st.AdoptGmailDraftObservationContext(t.Context(), draft.DraftID, 1, observed, participants, func(ids []int64) *store.MessagePersistData {
		data := gmailTestBuild(source.ID, conversationID, wrongReceipt, []byte("ignored"))(ids)
		data.MIMEAttachmentReplacement = &writes
		return data
	})
	require.ErrorContains(err, "observed message identity")
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), existingID)
	require.NoError(err)
	assert.Empty(refs)

	adopted, err := st.AdoptGmailDraftObservationContext(t.Context(), draft.DraftID, 1, observed, participants, func(ids []int64) *store.MessagePersistData {
		data := gmailTestBuild(source.ID, conversationID, observed, []byte("ignored"))(ids)
		data.MIMEAttachmentReplacement = &writes
		return data
	})
	require.NoError(err)
	assert.Equal(existingID, adopted.CurrentMessageID)
	assert.Equal(int64(2), adopted.Revision)

	msg, err := st.GetMessageContext(t.Context(), existingID)
	require.NoError(err)
	assert.Equal("archived-body", msg.BodyText)
	assert.True(msg.HasAttachments)

	refs, err = st.MessageMIMEAttachmentsContext(t.Context(), existingID)
	require.NoError(err)
	require.Len(refs, 1)
	assert.Equal("aa/"+hash, refs[0].StoragePath)
	assert.Equal("image", refs[0].MediaType)
	assert.Equal(int64(640), refs[0].Width)
	assert.Equal(int64(480), refs[0].Height)
	assert.Equal(attachmentpolicy.StateStored, refs[0].State)
}
