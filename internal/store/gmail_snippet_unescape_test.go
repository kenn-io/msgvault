package store_test

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

const testGmailSnippetMigrationName = "gmail_snippet_unescape_v1"

func resetGmailSnippetMigration(t *testing.T, st *store.Store) {
	t.Helper()
	ctx := t.Context()
	_, err := st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM applied_migrations WHERE name = ?`), testGmailSnippetMigrationName)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM archive_metadata WHERE key IN ('gmail_snippet_unescape_cursor', 'gmail_snippet_unescape_max_id')`))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`), "68")
	require.NoError(t, err)
}

func seedLegacySnippetRow(
	t *testing.T,
	st *store.Store,
	sourceID int64,
	convKey, msgKey, msgType, snippet string,
	sentAt time.Time,
) (msgID, convID int64) {
	t.Helper()
	ctx := t.Context()
	var err error
	convID, err = st.EnsureConversation(ctx, sourceID, convKey, "Thread "+convKey)
	require.NoError(t, err)
	msgID, err = st.UpsertMessage(&store.Message{
		SourceID:        sourceID,
		ConversationID:  convID,
		SourceMessageID: msgKey,
		MessageType:     msgType,
		Subject:         sql.NullString{String: "Subject " + msgKey, Valid: true},
		Snippet:         sql.NullString{String: snippet, Valid: snippet != ""},
		SentAt:          sql.NullTime{Time: sentAt, Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.RecomputeConversationStatsForConversationContext(ctx, convID))
	return msgID, convID
}

func TestGmailSnippetUnescapeMigration(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()

	gmailSrc, err := st.GetOrCreateSource("gmail", "gmail-backfill@example.com")
	require.NoError(err)
	imapSrc, err := st.GetOrCreateSource("imap", "imap-backfill@example.com")
	require.NoError(err)
	beeperSrc, err := st.GetOrCreateSource("beeper", "beeper-backfill@example.com")
	require.NoError(err)

	base := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	emailID, emailConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-email", "m-email", store.MessageTypeEmail,
		"Here&#39;s Sam&#39;s reply &amp; &quot;notes&quot; &lt;draft&gt;",
		base,
	)
	chatID, chatConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-chat", "m-chat", store.MessageTypeGoogleChat,
		"Let&#39;s sync &amp; ship",
		base.Add(time.Minute),
	)
	doubleID, doubleConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-double", "m-double", store.MessageTypeEmail,
		"Use &amp;amp; for ampersands",
		base.Add(2*time.Minute),
	)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE conversations SET last_message_preview = NULL WHERE id = ?`), doubleConvID)
	require.NoError(err)
	plainAmpID, _ := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-plain-amp", "m-plain-amp", store.MessageTypeEmail,
		"AT&T R&D update",
		base.Add(3*time.Minute),
	)
	noAmpID, _ := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-no-amp", "m-no-amp", store.MessageTypeEmail,
		"Plain snippet without entities",
		base.Add(4*time.Minute),
	)
	localDraftID, localDraftConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-local-draft", "m-local-draft", store.MessageTypeEmail,
		"Local draft literal &amp; and &#39; untouched",
		base.Add(4*time.Minute+15*time.Second),
	)
	require.NoError(st.UpsertMessageBody(localDraftID, sql.NullString{String: "  Local draft literal &amp; and &#39; untouched\n", Valid: true}, sql.NullString{}))
	editedPredecessorID, editedPredecessorConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-edited-pred", "m-edited-pred", store.MessageTypeEmail,
		"Edited local draft predecessor &amp; and &#39; untouched",
		base.Add(4*time.Minute+20*time.Second),
	)
	require.NoError(st.UpsertMessageBody(editedPredecessorID, sql.NullString{String: "Edited local draft predecessor &amp; and &#39; untouched", Valid: true}, sql.NullString{}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET draft_authored = TRUE, deleted_from_source_at = ? WHERE id = ?`), base.Add(4*time.Minute+25*time.Second), editedPredecessorID)
	require.NoError(err)
	adoptedSyncedDraftID, adoptedSyncedDraftConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-adopted-draft", "m-adopted-draft", store.MessageTypeEmail,
		"Adopted Gmail draft&#39;s &amp; preview",
		base.Add(4*time.Minute+30*time.Second),
	)
	require.NoError(st.UpsertMessageBody(adoptedSyncedDraftID, sql.NullString{String: "Adopted Gmail draft's & preview", Valid: true}, sql.NullString{}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO gmail_drafts (
			draft_id, source_id, gmail_draft_id, current_message_id,
			current_gmail_message_id, thread_id, revision
		) VALUES
			('draft-local-1', ?, 'r-local-1', ?, 'm-local-draft', 'c-local-draft', 1),
			('draft-adopted-1', ?, 'r-adopted-1', ?, 'm-adopted-draft', 'c-adopted-draft', 2)
		`), gmailSrc.ID, localDraftID, gmailSrc.ID, adoptedSyncedDraftID)
	require.NoError(err)
	syncedDraftID, syncedDraftConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-synced-draft", "m-synced-draft", store.MessageTypeEmail,
		"Synced Gmail draft&#39;s &amp; preview",
		base.Add(4*time.Minute+40*time.Second),
	)
	require.NoError(st.UpsertMessageBody(syncedDraftID, sql.NullString{String: "Synced Gmail draft's & preview", Valid: true}, sql.NullString{}))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET draft_authored = TRUE WHERE id = ?`), syncedDraftID)
	require.NoError(err)
	calEventID, calEventConvID := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-cal-event", "m-cal-event", "calendar_event",
		"Calendar invite literal &amp; and &#39; untouched",
		base.Add(4*time.Minute+50*time.Second),
	)
	imapID, imapConvID := seedLegacySnippetRow(
		t, st, imapSrc.ID, "c-imap", "m-imap", store.MessageTypeEmail,
		"IMAP literal &amp; and &#39; untouched",
		base.Add(5*time.Minute),
	)
	beeperID, _ := seedLegacySnippetRow(
		t, st, beeperSrc.ID, "c-beeper", "m-beeper", "beeper",
		"Chat literal &amp; and &#39; untouched",
		base.Add(6*time.Minute),
	)

	// Pin an older content_changed_at so we can verify updated rows advance it
	// while untouched rows keep their watermark.
	oldStamp := "2020-01-01T00:00:00Z"
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET content_changed_at = ? WHERE id IN (?, ?, ?)`),
		oldStamp, emailID, plainAmpID, imapID)
	require.NoError(err)

	revBefore, err := st.DerivedDataRevisionContext(ctx)
	require.NoError(err)

	resetGmailSnippetMigration(t, st)
	require.NoError(st.InitSchemaContext(ctx))

	readSnippet := func(id int64) string {
		t.Helper()
		var s string
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT snippet FROM messages WHERE id = ?`), id).Scan(&s))
		return s
	}
	readPreview := func(convID int64) string {
		t.Helper()
		var s string
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT last_message_preview FROM conversations WHERE id = ?`), convID).Scan(&s))
		return s
	}

	assert.Equal(`Here's Sam's reply & "notes" <draft>`, readSnippet(emailID))
	assert.Equal(`Here's Sam's reply & "notes" <draft>`, readPreview(emailConvID))
	assert.Equal("Let's sync & ship", readSnippet(chatID))
	assert.Equal("Let's sync & ship", readPreview(chatConvID))
	assert.Equal("Use &amp; for ampersands", readSnippet(doubleID))
	var doublePreview sql.NullString
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT last_message_preview FROM conversations WHERE id = ?`), doubleConvID).Scan(&doublePreview))
	assert.False(doublePreview.Valid, "NULL conversation previews must remain NULL")
	assert.Equal("AT&T R&D update", readSnippet(plainAmpID))
	assert.Equal("Plain snippet without entities", readSnippet(noAmpID))
	assert.Equal("Local draft literal &amp; and &#39; untouched", readSnippet(localDraftID))
	assert.Equal("Local draft literal &amp; and &#39; untouched", readPreview(localDraftConvID))
	assert.Equal("Edited local draft predecessor &amp; and &#39; untouched", readSnippet(editedPredecessorID))
	assert.Equal("Edited local draft predecessor &amp; and &#39; untouched", readPreview(editedPredecessorConvID))
	assert.Equal("Adopted Gmail draft's & preview", readSnippet(adoptedSyncedDraftID))
	assert.Equal("Adopted Gmail draft's & preview", readPreview(adoptedSyncedDraftConvID))
	assert.Equal("Synced Gmail draft's & preview", readSnippet(syncedDraftID))
	assert.Equal("Synced Gmail draft's & preview", readPreview(syncedDraftConvID))
	assert.Equal("Calendar invite literal &amp; and &#39; untouched", readSnippet(calEventID))
	assert.Equal("Calendar invite literal &amp; and &#39; untouched", readPreview(calEventConvID))
	assert.Equal("IMAP literal &amp; and &#39; untouched", readSnippet(imapID))
	assert.Equal("IMAP literal &amp; and &#39; untouched", readPreview(imapConvID))
	assert.Equal("Chat literal &amp; and &#39; untouched", readSnippet(beeperID))

	revAfter, err := st.DerivedDataRevisionContext(ctx)
	require.NoError(err)
	assert.Greater(revAfter, revBefore, "updating legacy snippets must advance derived_data_revision for cache rebuild")

	var emailStamp, plainAmpStamp, imapStamp string
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE id = ?`), emailID).Scan(&emailStamp))
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE id = ?`), plainAmpID).Scan(&plainAmpStamp))
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT CAST(content_changed_at AS TEXT) FROM messages WHERE id = ?`), imapID).Scan(&imapStamp))
	assert.NotEqual(oldStamp, emailStamp, "repaired Gmail row must advance content_changed_at")
	assert.Contains(plainAmpStamp, "2020-01-01", "unchanged Gmail row must not advance content_changed_at")
	assert.Contains(imapStamp, "2020-01-01", "non-Gmail row must not advance content_changed_at")

	applied, err := st.IsMigrationAppliedContext(ctx, testGmailSnippetMigrationName, 1)
	require.NoError(err)
	assert.True(applied)

	// Re-running InitSchemaContext must be a strict no-op: no double-unescaping
	// and no extra derived_data_revision bump.
	require.NoError(st.InitSchemaContext(ctx))
	assert.Equal("Use &amp; for ampersands", readSnippet(doubleID), "must not double-unescape on repeated InitSchema")
	revSecond, err := st.DerivedDataRevisionContext(ctx)
	require.NoError(err)
	assert.Equal(revAfter, revSecond)
}

func TestGmailSnippetUnescapeMigrationNoOpDoesNotBumpDerivedRevision(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()

	gmailSrc, err := st.GetOrCreateSource("gmail", "gmail-clean@example.com")
	require.NoError(err)
	seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-clean", "m-clean", store.MessageTypeEmail,
		"AT&T plain ampersand without HTML entities",
		time.Date(2026, 1, 16, 10, 0, 0, 0, time.UTC),
	)

	revBefore, err := st.DerivedDataRevisionContext(ctx)
	require.NoError(err)

	resetGmailSnippetMigration(t, st)
	require.NoError(st.InitSchemaContext(ctx))

	revAfter, err := st.DerivedDataRevisionContext(ctx)
	require.NoError(err)
	assert.Equal(revBefore, revAfter, "no-op migration must not trigger an analytics cache rebuild")
}

func TestGmailSnippetUnescapeMigrationResumesAcrossBatchesAndRespectsBound(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()

	gmailSrc, err := st.GetOrCreateSource("gmail", "gmail-resume@example.com")
	require.NoError(err)

	base := time.Date(2026, 1, 17, 10, 0, 0, 0, time.UTC)
	m1, _ := seedLegacySnippetRow(t, st, gmailSrc.ID, "c1", "m1", store.MessageTypeEmail, "One &amp;amp; batch 1", base)
	m2, _ := seedLegacySnippetRow(t, st, gmailSrc.ID, "c2", "m2", store.MessageTypeEmail, "Two&#39;s batch 1", base.Add(time.Minute))
	m3, _ := seedLegacySnippetRow(t, st, gmailSrc.ID, "c3", "m3", store.MessageTypeEmail, "Three&#39;s batch 2", base.Add(2*time.Minute))
	m4, _ := seedLegacySnippetRow(t, st, gmailSrc.ID, "c4", "m4", store.MessageTypeEmail, "Four &amp; batch 2", base.Add(3*time.Minute))
	m5, _ := seedLegacySnippetRow(t, st, gmailSrc.ID, "c5", "m5", store.MessageTypeEmail, "Five&#39;s batch 3", base.Add(4*time.Minute))

	restoreSize := st.SetGmailSnippetUnescapeBatchSizeForTest(2)
	defer restoreSize()

	sentinel := errors.New("injected batch 2 failure")
	batchesSeen := 0
	restoreHook := st.SetGmailSnippetUnescapeBatchHookForTest(func(fromID, toID int64) error {
		batchesSeen++
		if batchesSeen == 2 {
			return sentinel
		}
		return nil
	})

	resetGmailSnippetMigration(t, st)
	err = st.InitSchemaContext(ctx)
	require.ErrorIs(err, sentinel)
	restoreHook()

	readSnippet := func(id int64) string {
		t.Helper()
		var s string
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT snippet FROM messages WHERE id = ?`), id).Scan(&s))
		return s
	}

	// Batch 1 committed; batch 2 rolled back and migration stays unapplied.
	assert.Equal("One &amp; batch 1", readSnippet(m1))
	assert.Equal("Two's batch 1", readSnippet(m2))
	assert.Equal("Three&#39;s batch 2", readSnippet(m3))
	assert.Equal("Four &amp; batch 2", readSnippet(m4))
	assert.Equal("Five&#39;s batch 3", readSnippet(m5))

	applied, err := st.IsMigrationAppliedContext(ctx, testGmailSnippetMigrationName, 1)
	require.NoError(err)
	assert.False(applied)

	// Simulate a newly synced post-upgrade Gmail message arriving before the
	// interrupted migration retries: its snippet is already unescaped and
	// contains literal HTML entities that must NOT be unescaped again.
	postUpgradeID, _ := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-new", "m-new", store.MessageTypeEmail,
		"Already unescaped literal &amp; and &#39;",
		base.Add(5*time.Minute),
	)

	require.NoError(st.InitSchemaContext(ctx))

	assert.Equal("One &amp; batch 1", readSnippet(m1), "batch 1 must not be revisited or double-unescaped")
	assert.Equal("Two's batch 1", readSnippet(m2))
	assert.Equal("Three's batch 2", readSnippet(m3))
	assert.Equal("Four & batch 2", readSnippet(m4))
	assert.Equal("Five's batch 3", readSnippet(m5))
	assert.Equal("Already unescaped literal &amp; and &#39;", readSnippet(postUpgradeID),
		"post-upgrade messages above the pinned max ID bound must not be touched")

	applied, err = st.IsMigrationAppliedContext(ctx, testGmailSnippetMigrationName, 1)
	require.NoError(err)
	assert.True(applied)

	var leftoverMeta int
	require.NoError(st.DB().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM archive_metadata WHERE key IN ('gmail_snippet_unescape_cursor', 'gmail_snippet_unescape_max_id')`,
	).Scan(&leftoverMeta))
	assert.Zero(leftoverMeta, "cursor and bound metadata must be cleaned up on completion")
}

func TestPrepareSchemaForDaemonPinsGmailSnippetUnescapeBound(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()

	gmailSrc, err := st.GetOrCreateSource("gmail", "gmail-daemon-upgrade@example.com")
	require.NoError(err)

	base := time.Date(2026, 1, 18, 10, 0, 0, 0, time.UTC)
	legacyID, _ := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-legacy", "m-legacy", store.MessageTypeEmail,
		"Legacy Sam&#39;s &amp; Alex&#39;s note",
		base,
	)

	resetGmailSnippetMigration(t, st)
	finish, err := st.PrepareSchemaForDaemonContext(ctx)
	require.NoError(err)
	require.NotNil(finish)

	// Insert a post-upgrade Gmail message after the immediate phase pinned
	// max_id but before deferred upgrade work executes.
	postUpgradeID, _ := seedLegacySnippetRow(
		t, st, gmailSrc.ID, "c-post", "m-post", store.MessageTypeEmail,
		"Post-upgrade literal &amp; and &#39;",
		base.Add(time.Minute),
	)

	require.NoError(finish(ctx))

	var legacyGot, postGot string
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT snippet FROM messages WHERE id = ?`), legacyID).Scan(&legacyGot))
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT snippet FROM messages WHERE id = ?`), postUpgradeID).Scan(&postGot))
	assert.Equal("Legacy Sam's & Alex's note", legacyGot)
	assert.Equal("Post-upgrade literal &amp; and &#39;", postGot)
}
