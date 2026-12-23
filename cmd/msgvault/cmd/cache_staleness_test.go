package cmd

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// seedCacheForInspection records the SQLite boundary before a mutation.
// These tests inspect the marker and file inventory but never read Parquet.
func seedCacheForInspection(t *testing.T, dbPath, analyticsDir string) {
	t.Helper()
	ctx := t.Context()
	st, err := store.OpenReadOnlyContext(ctx, dbPath)
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()
	db := st.DB()
	state := syncState{SchemaVersion: cacheSchemaVersion, LastSyncAt: time.Now().UTC()}
	require.NoError(t, db.QueryRowContext(ctx, "SELECT MAX(id), COUNT(*) FROM messages").
		Scan(&state.LastMessageID, &state.ArchivedMessageCount))
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(seq), 0) FROM sqlite_sequence WHERE name = 'cache_related_change_journal'").
		Scan(&state.LastRelatedChangeSeq))
	state.DerivedDataRevision, err = st.DerivedDataRevisionContext(ctx)
	require.NoError(t, err)
	state.ConversationPolicyRevision, err = st.ConversationPolicyRevision(ctx)
	require.NoError(t, err)
	state.ConversationParticipantsFingerprint, err = sourceConversationParticipantsFingerprint(ctx, db, state.LastMessageID)
	require.NoError(t, err)
	state.ConversationTypesFingerprint, err = sourceConversationTypesFingerprint(ctx, db, state.LastMessageID)
	require.NoError(t, err)
	state.UnsentFingerprint, err = messageIDsFingerprint(ctx, db, unsentMessagesSQL(state.LastMessageID))
	require.NoError(t, err)
	writeTestCacheState(t, analyticsDir, state)
	createFakeParquet(t, analyticsDir)
	before := cacheNeedsBuild(dbPath, analyticsDir)
	require.False(t, before.NeedsBuild, "fixture must be current before the mutation: %+v", before)
}

func TestCacheNeedsBuildContextCanceledDoesNotRequestBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got := cacheNeedsBuildContext(ctx, filepath.Join(t.TempDir(), "msgvault.db"), t.TempDir())

	assert.False(t, got.NeedsBuild, "cancellation is not evidence that the cache is stale: %+v", got)
}

func TestCacheRefreshMatrixAttachmentSizeUpdatesMessageFacts(t *testing.T) {
	req, check := require.New(t), assert.New(t)
	dir := t.TempDir()
	dbPath, analyticsDir := filepath.Join(dir, "archive.db"), filepath.Join(dir, "analytics")
	s, err := store.Open(dbPath)
	req.NoError(err)
	t.Cleanup(func() { _ = s.Close() })
	req.NoError(s.InitSchema())
	source, err := s.GetOrCreateSource("matrix", "@archive:example.org")
	req.NoError(err)
	room, err := s.EnsureConversationWithType(source.ID, "!room:example.org", "direct_chat", "Room")
	req.NoError(err)
	messageID, err := s.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: room, SourceMessageID: "$media", MessageType: "matrix",
		SentAt: sql.NullTime{Time: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	req.NoError(err)
	ref := store.AttachmentRef{SourceAttachmentID: "matrix:mxc://example.org/file", StoragePath: "aa/" + strings.Repeat("a", 64), ContentHash: strings.Repeat("a", 64), Size: 1}
	req.NoError(s.ReplaceMessageMatrixAttachments(t.Context(), messageID, []store.AttachmentRef{ref}))
	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	req.NoError(err)
	check.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	ref.Size = 42
	req.NoError(s.ReplaceMessageMatrixAttachments(t.Context(), messageID, []store.AttachmentRef{ref}))
	check.True(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	req.NoError(err)
	db, err := sql.Open("duckdb", "")
	req.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	var size int64
	path := filepath.ToSlash(filepath.Join(analyticsDir, "messages", "*", "*.parquet"))
	req.NoError(db.QueryRowContext(t.Context(), `SELECT size_estimate FROM read_parquet(?, hive_partitioning=true) WHERE id = ?`, path, messageID).Scan(&size))
	check.Equal(int64(42), size)
	check.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
}

func TestCacheStalenessQueriesRespectCancellation(t *testing.T) {
	st, err := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = readCacheSyncCountersContext(ctx, st.DB())
	require.ErrorIs(t, err, context.Canceled)
	_, err = sourceConversationParticipantsFingerprint(ctx, st.DB(), 0)
	require.ErrorIs(t, err, context.Canceled)
}

// Cancel after the cache lock is held and a real database revision query has
// started. A cancellation before entry cannot catch a dropped scan context.
func TestCacheStalenessCanceledDuringInspection(t *testing.T) {
	tmp := setupTestSQLite(t)
	dbPath := filepath.Join(tmp, "test.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	seedCacheForInspection(t, dbPath, analyticsDir)

	checks := []struct {
		name    string
		inspect func(context.Context, string, string) (cacheStaleness, error)
	}{
		{"background", func(ctx context.Context, dbPath, analyticsDir string) (cacheStaleness, error) {
			return cacheNeedsBuildContext(ctx, dbPath, analyticsDir), ctx.Err()
		}},
		{"query", cacheNeedsBuildForQuery},
		{"serving", cacheNeedsBuildForServing},
	}
	for _, check := range checks {
		t.Run(check.name, func(t *testing.T) {
			require := require.New(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewTextHandler(&strings.Builder{}, &slog.HandlerOptions{
				Level: slog.LevelDebug,
				ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
					if attr.Key == "stmt" && strings.Contains(attr.Value.String(), "SELECT value FROM archive_metadata") {
						cancel()
					}
					return attr
				},
			})))

			got, err := check.inspect(ctx, dbPath, analyticsDir)

			require.ErrorIs(ctx.Err(), context.Canceled, "inspection must reach the database before cancellation")
			require.ErrorIs(err, context.Canceled)
			assert.Equal(t, cacheStaleness{}, got, "a canceled inspection must not publish a partial staleness result")
		})
	}
}

func TestCacheNeedsBuildInterruptedStateOnlyCache(t *testing.T) {
	tmpDir := setupTestSQLiteEmpty(t)
	dbPath := filepath.Join(tmpDir, "test.db")
	analyticsDir := filepath.Join(tmpDir, "analytics")
	writeSyncState(t, analyticsDir, 0)

	got := cacheNeedsBuild(dbPath, analyticsDir)
	require.True(t, got.NeedsBuild)
	assert.True(t, got.FullRebuild)
	assert.Contains(t, got.Reason, "interrupted")
}

func TestCacheNeedsBuildTracksCoveredRelatedRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "msgvault.db")
	analyticsDir := filepath.Join(tmp, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := st.GetOrCreateSource("test", "synthetic@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(src.ID, "thread", "email_thread", "Synthetic")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID, SourceMessageID: "message",
		MessageType: "email", SentAt: sql.NullTime{
			Time: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC), Valid: true,
		},
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (1, 'synthetic'), (2, 'changed')`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participants (id, email_address, domain)
		VALUES (1, 'one@example.com', 'example.com'), (2, 'two@example.com', 'example.com')`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_recipients
		(message_id, participant_id, recipient_type) VALUES (?, 1, 'to')`, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO attachments
		(id, message_id, storage_path, filename, size) VALUES (1, ?, 'synthetic', 'old.txt', 1)`, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET has_attachments = TRUE, attachment_count = 1 WHERE id = ?`, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, 1)`, messageID)
	require.NoError(err)
	require.NoError(st.Close())
	_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
	require.NoError(err)
	state, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Positive(state.LastRelatedChangeSeq)
	assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)

	st, err = store.Open(dbPath)
	require.NoError(err)
	var acknowledgedRows int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal`).Scan(&acknowledgedRows))
	assert.Zero(acknowledgedRows, "published journal entries should be pruned")
	require.NoError(st.AddMessageLabels(t.Context(), messageID, []int64{2}))
	require.NoError(st.ReplaceMessageRecipients(messageID, "to", []int64{2}, []string{"Recipient Two"}))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET filename = 'new.txt', size = 2 WHERE id = 1`)
	require.NoError(err)
	require.NoError(st.Close())
	got := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(got.NeedsBuild)
	assert.True(got.HasRelatedRowDrift)
	assert.Contains(got.Reason, "related rows changed")
	st, err = store.Open(dbPath)
	require.NoError(err)
	var seq int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT MAX(seq) FROM cache_related_change_journal`).Scan(&seq))
	require.NoError(st.Close())
	assert.Greater(seq, state.LastRelatedChangeSeq)
	previousHook := buildCacheBeforeMessagesExportHook
	buildCacheBeforeMessagesExportHook = func() error {
		return errors.New("related-row repair attempted a message export")
	}
	t.Cleanup(func() { buildCacheBeforeMessagesExportHook = previousHook })
	result, err := buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	assert.True(result.IdentityOnly)
	assert.Zero(result.ExportedCount)
	assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	repairedState, err := query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Equal(seq, repairedState.LastRelatedChangeSeq)
	duckDB, err := sql.Open("duckdb", "")
	require.NoError(err)
	defer func() { _ = duckDB.Close() }()
	labelsPath := strings.ReplaceAll(filepath.Join(analyticsDir, "message_labels", "*.parquet"), "'", "''")
	var labelCount int64
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+labelsPath+"')").Scan(&labelCount))
	assert.Equal(int64(2), labelCount)
	recipientsPath := strings.ReplaceAll(filepath.Join(analyticsDir, "message_recipients", "*.parquet"), "'", "''")
	var recipientID int64
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT participant_id FROM read_parquet('"+recipientsPath+"')").Scan(&recipientID))
	assert.Equal(int64(2), recipientID)
	attachmentsPath := strings.ReplaceAll(filepath.Join(analyticsDir, "attachments", "*.parquet"), "'", "''")
	var filename string
	var attachmentSize int64
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT filename, size FROM read_parquet('"+attachmentsPath+"')").Scan(&filename, &attachmentSize))
	assert.Equal("new.txt", filename)
	assert.Equal(int64(2), attachmentSize)
	assert.Equal(int64(2), repairedState.Stats.AttachmentSizeBytes)

	buildCacheBeforeMessagesExportHook = nil
	unchangedFiles := make(map[string]os.FileInfo)
	for _, pattern := range []string{
		"message_recipients/*.parquet", "attachments/*.parquet", "relationship_activity/occurred_year=*/*.parquet",
	} {
		paths, err := filepath.Glob(filepath.Join(analyticsDir, filepath.FromSlash(pattern)))
		require.NoError(err)
		require.NotEmpty(paths)
		for _, path := range paths {
			unchangedFiles[path], err = os.Stat(path)
			require.NoError(err)
		}
	}
	st, err = store.Open(dbPath)
	require.NoError(err)
	newMessageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID, SourceMessageID: "new-message",
		MessageType: "email", SentAt: sql.NullTime{
			Time: time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC), Valid: true,
		},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(newMessageID, "from", []int64{1}, []string{"New Sender"}))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (3, 'second-change')`)
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), messageID, []int64{3}))
	require.NoError(st.Close())
	result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	assert.Equal(int64(1), result.StagedCount)
	assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+labelsPath+"')").Scan(&labelCount))
	assert.Equal(int64(3), labelCount)
	for path, before := range unchangedFiles {
		after, err := os.Stat(path)
		require.NoError(err)
		assert.True(os.SameFile(before, after), "label repair with an append must retain %s", path)
	}

	activityFiles, err := filepath.Glob(filepath.Join(analyticsDir,
		"relationship_activity", "occurred_year=*", "*.parquet"))
	require.NoError(err)
	require.NotEmpty(activityFiles)
	activityBefore, err := os.Stat(activityFiles[0])
	require.NoError(err)
	st, err = store.Open(dbPath)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (4, 'label-only')`)
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), messageID, []int64{4}))
	require.NoError(st.Close())
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	activityAfter, err := os.Stat(activityFiles[0])
	require.NoError(err)
	assert.Equal(activityBefore.ModTime(), activityAfter.ModTime(),
		"label-only repair must reuse relationship activity")
	assert.Equal(activityBefore.Size(), activityAfter.Size())
	var labelDefinitionCount int64
	definitionsPath := strings.ReplaceAll(filepath.Join(analyticsDir, "labels", "*.parquet"), "'", "''")
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+definitionsPath+"')").Scan(&labelDefinitionCount))
	assert.Equal(int64(4), labelDefinitionCount)

	// A display-name change has no message_labels mutation, but must still
	// republish the label definitions used by analytical views.
	st, err = store.Open(dbPath)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE labels SET name = 'renamed' WHERE id = 4`)
	require.NoError(err)
	require.NoError(st.Close())
	got = cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(got.HasRelatedRowDrift)
	assert.False(got.FullRebuild)
	_, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	var labelName string
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT name FROM read_parquet('"+definitionsPath+"') WHERE id = 4").Scan(&labelName))
	assert.Equal("renamed", labelName)
	for path, before := range unchangedFiles {
		after, err := os.Stat(path)
		require.NoError(err)
		assert.True(os.SameFile(before, after), "label-only repair must retain %s", path)
	}

	// A complete provider snapshot can remove memberships, including all of
	// them. Verify the cached filter itself, with the old published results
	// as a control before each ordinary cache refresh.
	engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(engine.Close()) })
	assertCachedMembership := func(filter query.MessageFilter, want []int64) {
		t.Helper()
		messages, err := engine.ListMessages(t.Context(), filter)
		require.NoError(err)
		var actual []int64
		for _, message := range messages {
			actual = append(actual, message.ID)
		}
		assert.ElementsMatch(want, actual, "cached membership filter %+v", filter)
	}
	for _, snapshot := range [][]int64{{4}, {}} {
		st, err = store.Open(dbPath)
		require.NoError(err)
		changed, err := st.ReconcileMessageLabels(t.Context(), messageID, snapshot, true)
		require.NoError(err)
		require.True(changed)
		require.NoError(st.Close())
		assertCachedMembership(query.MessageFilter{Label: "renamed"}, []int64{messageID})
		if len(snapshot) > 0 {
			assertCachedMembership(query.MessageFilter{Label: "synthetic"}, []int64{messageID})
		}
		result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
		require.NoError(err)
		assert.Zero(result.StagedCount, "membership-only refresh adds no messages")
		assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)
		assertCachedMembership(query.MessageFilter{Label: "synthetic"}, nil)
		var want []int64
		unlabeled := []int64{newMessageID}
		if len(snapshot) > 0 {
			want = []int64{messageID}
		} else {
			unlabeled = append(unlabeled, messageID)
		}
		assertCachedMembership(query.MessageFilter{Label: "renamed"}, want)
		assertCachedMembership(query.MessageFilter{EmptyValueTargets: map[query.ViewType]bool{query.ViewLabels: true}}, unlabeled)
	}

	// Attachment metadata repairs must replace their totals, not add the old
	// size again, while keeping old relationship activity in place.
	st, err = store.Open(dbPath)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET size = 3 WHERE id = 1`)
	require.NoError(err)
	_, err = st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID, SourceMessageID: "attachment-append",
		MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.Close())
	result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	assert.Equal(int64(1), result.StagedCount)
	repairedState, err = query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Equal(int64(3), repairedState.Stats.AttachmentSizeBytes)
	activityAfter, err = os.Stat(activityFiles[0])
	require.NoError(err)
	assert.True(os.SameFile(activityBefore, activityAfter))

	// An analytics directory may be a link to a separate storage location.
	// Repair old recipients while appending messages through that link.
	realAnalytics := filepath.Join(t.TempDir(), "analytics")
	require.NoError(os.Rename(analyticsDir, realAnalytics))
	if err := os.Symlink(realAnalytics, analyticsDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	st, err = store.Open(dbPath)
	require.NoError(err)
	require.NoError(st.ReplaceMessageRecipients(messageID, "to", []int64{1}, []string{"Recipient One"}))
	_, err = st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID, SourceMessageID: "third-message",
		MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2025, 1, 3, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.Close())
	result, err = buildCacheAuto(t.Context(), dbPath, analyticsDir)
	require.NoError(err)
	assert.Equal(int64(1), result.StagedCount)
	require.NoError(duckDB.QueryRowContext(t.Context(), "SELECT participant_id FROM read_parquet('"+recipientsPath+"') WHERE message_id = ?", messageID).Scan(&recipientID))
	assert.Equal(int64(1), recipientID)
	repairedState, err = query.ReadCacheSyncState(analyticsDir)
	require.NoError(err)
	assert.Equal(int64(4), repairedState.Stats.TotalMessages)
	assert.Equal(int64(3), repairedState.Stats.AttachmentSizeBytes)
	var canonicalID int64
	require.NoError(duckDB.QueryRowContext(t.Context(), `SELECT canonical_id FROM read_parquet(?, hive_partitioning=true)
		WHERE message_id = ? AND canonical_id IS NOT NULL`,
		filepath.Join(analyticsDir, "relationship_activity", "**", "*.parquet"), messageID).Scan(&canonicalID))
	assert.Equal(int64(1), canonicalID)
	assert.False(cacheNeedsBuild(dbPath, analyticsDir).NeedsBuild)

	// Attachment or From-recipient edits may also alter facts baked into old
	// message shards; those cannot use the child-only repair path.
	st, err = store.Open(dbPath)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET attachment_count = attachment_count + 1 WHERE id = ?`, messageID)
	require.NoError(err)
	require.NoError(st.Close())
	got = cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(got.FullRebuild)
	assert.True(got.HasDerivedDataDrift)
}

func TestCacheNeedsBuild_MeetingMutation(t *testing.T) {
	tests := []struct {
		name          string
		messageType   string
		mutationField string
		wantStale     bool
	}{
		{name: "meeting source deletion", messageType: "meeting_transcript", mutationField: "deleted_from_source_at", wantStale: true},
		{name: "meeting dedup hide", messageType: "meeting_transcript", mutationField: "deleted_at", wantStale: true},
		{name: "calendar source deletion", messageType: "calendar_event", mutationField: "deleted_from_source_at", wantStale: true},
		{name: "calendar dedup hide", messageType: "calendar_event", mutationField: "deleted_at", wantStale: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "msgvault.db")
			analyticsDir := filepath.Join(tmp, "analytics")

			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			src, err := st.GetOrCreateSource("test", "user@example.com")
			require.NoError(err)
			convID, err := st.EnsureConversationWithType(src.ID, "thread-1", "email_thread", "Thread")
			require.NoError(err)
			_, err = st.UpsertMessage(&store.Message{
				ConversationID:  convID,
				SourceID:        src.ID,
				SourceMessageID: "email-1",
				MessageType:     "email",
				SentAt:          sql.NullTime{Time: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC), Valid: true},
			})
			require.NoError(err)
			mutationID, err := st.UpsertMessage(&store.Message{
				ConversationID:  convID,
				SourceID:        src.ID,
				SourceMessageID: "mutated-1",
				MessageType:     tt.messageType,
				SentAt:          sql.NullTime{Time: time.Date(2025, 1, 2, 10, 0, 0, 0, time.UTC), Valid: true},
			})
			require.NoError(err)
			require.NoError(st.Close())

			seedCacheForInspection(t, dbPath, analyticsDir)

			st, err = store.Open(dbPath)
			require.NoError(err)
			_, err = st.DB().ExecContext(
				t.Context(),
				"UPDATE messages SET "+tt.mutationField+" = ? WHERE id = ?",
				time.Now().UTC().Add(time.Minute).Format("2006-01-02 15:04:05"), mutationID,
			)
			require.NoError(err)
			require.NoError(st.Close())

			got := cacheNeedsBuild(dbPath, analyticsDir)
			assert.Equal(t, tt.wantStale, got.NeedsBuild, "cache staleness: %+v", got)
			assert.Equal(t, tt.wantStale, got.FullRebuild, "full rebuild: %+v", got)
		})
	}
}

func TestCacheNeedsBuildSeesCoveredMailboxChangeWithUndatedAppend(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "archive.db")
	analyticsDir := filepath.Join(tmp, "analytics")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "mailbox@example.test")
	require.NoError(err)
	conversation, err := st.EnsureConversationWithType(source.ID, "thread-1", "email_thread", "Mailbox fixture")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "message-1",
		MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2025, 1, 1, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	inbox, err := st.EnsureLabel(t.Context(), source.ID, "INBOX", "Inbox", "system")
	require.NoError(err)
	unread, err := st.EnsureLabel(t.Context(), source.ID, "UNREAD", "Unread", "system")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), messageID, []int64{inbox, unread}))
	require.NoError(st.Close())
	seedCacheForInspection(t, dbPath, analyticsDir)

	st, err = store.Open(dbPath)
	require.NoError(err)
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "undated",
		MessageType: "email",
	})
	require.NoError(err)
	require.NoError(st.RemoveMessageLabels(t.Context(), messageID, []int64{unread}))
	require.NoError(st.Close())

	got := cacheNeedsBuild(dbPath, analyticsDir)
	assert.True(got.NeedsBuild, "a covered mailbox change must remain visible with an undated append: %+v", got)
	assert.True(got.HasRelatedRowDrift, "the cached mailbox row changed: %+v", got)
}

func TestCacheNeedsBuildMixedNewMessagesAndRelationshipDrift(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *store.Store)
		assert func(*testing.T, cacheStaleness)
		full   bool
	}{
		{
			name: "participant links",
			mutate: func(t *testing.T, st *store.Store) {
				t.Helper()
				_, err := st.LinkParticipants(3, 4)
				require.NoError(t, err)
			},
			assert: func(t *testing.T, got cacheStaleness) {
				t.Helper()
				assert.True(t, got.HasIdentityDrift)
			},
		},
		{
			name: "conversation membership",
			full: true,
			mutate: func(t *testing.T, st *store.Store) {
				t.Helper()
				_, err := st.DB().ExecContext(t.Context(), `
					INSERT INTO conversation_participants
						(conversation_id, participant_id)
					VALUES (102, 4)
				`)
				require.NoError(t, err)
			},
			assert: func(t *testing.T, got cacheStaleness) {
				t.Helper()
				assert.True(t, got.HasConversationParticipantDrift)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			tmp := setupTestSQLite(t)
			dbPath := filepath.Join(tmp, "test.db")
			analyticsDir := filepath.Join(tmp, "analytics")
			seedCacheForInspection(t, dbPath, analyticsDir)

			st, err := store.Open(dbPath)
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `
				INSERT INTO messages
					(id, source_id, source_message_id, conversation_id,
					 subject, sent_at, message_type)
				VALUES
					(6, 1, 'msg6', 101, 'New message',
					 '2024-03-02 10:00:00', 'email')
			`)
			requirements.NoError(err)
			tt.mutate(t, st)
			requirements.NoError(st.Close())

			got := cacheNeedsBuild(dbPath, analyticsDir)
			assertions.True(got.HasNew)
			tt.assert(t, got)
			assertions.Equal(tt.full, got.FullRebuild,
				"only membership drift requires re-exporting message facts on append")
		})
	}
}

func explainQueryPlan(t *testing.T, s *store.Store, sql string, args ...any) string {
	t.Helper()
	rows, err := s.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+sql, args...)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var b strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		b.WriteString(detail)
		b.WriteString("\n")
	}
	require.NoError(t, rows.Err())
	return b.String()
}

// TestCacheStalenessCounts_UseDeletionIndexes verifies the two deletion-status
// COUNTs in cacheNeedsBuild are served by the partial deletion indexes instead
// of full scans of the messages table. These queries run on every daemon start
// before the API server binds, so a full scan on a cold page cache adds
// multiple seconds to every cold-start CLI command on a large archive.
func TestCacheStalenessCounts_UseDeletionIndexes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// The Parquet cache staleness check is a SQLite-only ETL path;
	// cacheNeedsBuild returns early for PostgreSQL DSNs.
	s := testutil.NewSQLiteTestStore(t)

	_, err := s.DB().ExecContext(
		t.Context(),
		`INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com')`)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type)
		VALUES (1, 1, 'conv1', 'email')`)
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO messages
		(id, conversation_id, source_id, source_message_id, message_type, sent_at, deleted_from_source_at, deleted_at)
		VALUES
		(1, 1, 1, 'm1', 'email', '2025-01-01 00:00:00', NULL, NULL),
		(2, 1, 1, 'm2', 'email', '2025-01-02 00:00:00', '2025-06-01 00:00:00', NULL),
		(3, 1, 1, 'm3', 'email', '2025-01-03 00:00:00', NULL, '2025-06-02 00:00:00')`)
	require.NoError(err)

	for _, name := range []string{"idx_messages_deleted_from_source_at", "idx_messages_deleted_at"} {
		var idxCount int
		require.NoError(s.DB().QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name = ?`, name,
		).Scan(&idxCount))
		assert.Equal(1, idxCount, "%s should be created by InitSchema", name)
	}

	deletedPlan := explainQueryPlan(t, s, deletedSinceBuildCountSQL(), "2025-05-01 00:00:00")
	assert.Contains(deletedPlan, "idx_messages_deleted_from_source_at",
		"source-deleted COUNT should use the partial index, not a full scan:\n%s", deletedPlan)
	assert.NotContains(deletedPlan, "SCAN messages", deletedPlan)

	hiddenPlan := explainQueryPlan(t, s, hiddenSinceBuildCountSQL(), "2025-05-01 00:00:00")
	assert.Contains(hiddenPlan, "idx_messages_deleted_at",
		"dedup-hidden COUNT should use the partial index, not a full scan:\n%s", hiddenPlan)
	assert.NotContains(hiddenPlan, "SCAN messages", hiddenPlan)

	// The queries still return correct counts through the indexes.
	var deleted, hidden int64
	require.NoError(s.DB().QueryRowContext(t.Context(), deletedSinceBuildCountSQL(), "2025-05-01 00:00:00").Scan(&deleted))
	require.NoError(s.DB().QueryRowContext(t.Context(), hiddenSinceBuildCountSQL(), "2025-05-01 00:00:00").Scan(&hidden))
	assert.Equal(int64(1), deleted)
	assert.Equal(int64(1), hidden)
}

func TestCoveredRelatedChangesUseMessageBoundary(t *testing.T) {
	s := testutil.NewSQLiteTestStore(t)
	_, err := s.DB().ExecContext(t.Context(), `DELETE FROM cache_related_change_journal;
		INSERT INTO cache_related_change_journal (seq, dataset, message_id)
		VALUES (1, 'message_facts', 1), (2, 'labels', 0),
			(3, 'message_labels', 100), (4, 'message_facts', 50), (5, 'message_facts', 101)`)
	require.NoError(t, err)
	plan := explainQueryPlan(t, s, coveredRelatedChangesSQL(), 1, 100)
	assert.Contains(t, plan, "SEARCH cache_related_change_journal USING INDEX idx_cache_related_change_message (message_id<?)")
	for _, tt := range []struct {
		name            string
		after, boundary int64
		changed, facts  bool
	}{
		{"new messages only", 4, 100, false, false},
		{"label definition", 1, 0, true, false},
		{"covered message facts", 1, 100, true, true},
		{"acknowledged rows", 5, 100, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var changed, facts bool
			require.NoError(t, s.DB().QueryRowContext(t.Context(), coveredRelatedChangesSQL(), tt.after, tt.boundary).Scan(&changed, &facts))
			assert.Equal(t, tt.changed, changed)
			assert.Equal(t, tt.facts, facts)
		})
	}
}

func TestCoveredRelatedChangesIncludeCacheableDraftMailboxState(t *testing.T) {
	s := testutil.NewSQLiteTestStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'imap', 'mailbox@example.test');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages
			(id, source_id, conversation_id, source_message_id, message_type, sent_at, is_sent)
			VALUES (1, 1, 1, 'dated-draft', 'email', '2025-01-01 00:00:00', FALSE);
		DELETE FROM cache_related_change_journal;
		INSERT INTO cache_related_change_journal (seq, dataset, message_id)
			VALUES (1, 'mailbox_state', 1)`)
	require.NoError(t, err)

	var changed, facts bool
	require.NoError(t, s.DB().QueryRowContext(t.Context(), coveredRelatedChangesSQL(), 0, 1).
		Scan(&changed, &facts))
	assert.True(t, changed, "mailbox changes for dated drafts are part of the cache boundary")

	_, err = s.DB().ExecContext(t.Context(), `
		UPDATE messages SET sent_at = NULL WHERE id = 1;
		DELETE FROM cache_related_change_journal;
		INSERT INTO cache_related_change_journal (seq, dataset, message_id)
			VALUES (1, 'mailbox_state', 1)`)
	require.NoError(t, err)
	require.NoError(t, s.DB().QueryRowContext(t.Context(), coveredRelatedChangesSQL(), 0, 1).
		Scan(&changed, &facts))
	assert.False(t, changed, "undated drafts are outside the cache boundary")
}

func TestRelatedDriftOnlyDoesNotDependOnReason(t *testing.T) {
	assert := assert.New(t)
	s := cacheStaleness{HasUsablePublication: true, HasRelatedRowDrift: true, Reason: "changed wording"}
	assert.True(relatedDriftOnly(s))
	s.HasNew = true
	assert.False(relatedDriftOnly(s), "new messages need an append")
	s.HasNew = false
	s.HasIdentityDrift = true
	assert.False(relatedDriftOnly(s), "identity edits need an identity refresh")
	s.HasIdentityDrift = false
	s.FullRebuild = true
	assert.False(relatedDriftOnly(s), "message facts need a full rebuild")
}

func TestLabelsOnNewMessageKeepCacheBuildIncremental(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
        INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
        INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
            VALUES (1, 1, 'thread-1', 'email_thread');
        INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
            VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
        INSERT INTO labels (id, name) VALUES (1, 'synthetic');
    `)
	require.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(err)
	shards, err := filepath.Glob(filepath.Join(c.AnalyticsDir(), "messages", "*", "*.parquet"))
	require.NoError(err)
	require.NotEmpty(shards)
	original, err := os.ReadFile(shards[0])
	require.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `INSERT INTO messages
        (id, source_id, source_message_id, conversation_id, message_type, sent_at)
        VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00')`)
	require.NoError(err)
	before, err := cacheNeedsBuildForServing(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	require.False(before.FullRebuild, "append alone: %s", before.Reason)
	require.NoError(s.AddMessageLabels(t.Context(), 2, []int64{1}))
	after, err := cacheNeedsBuildForServing(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	assert.True(after.HasNew)
	assert.False(after.FullRebuild, "labels on the new message are exported by append: %s", after.Reason)
	built, err := buildCacheAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(err)
	assert.Equal(int64(1), built.StagedCount)
	preserved, err := os.ReadFile(shards[0])
	require.NoError(err)
	assert.Equal(original, preserved, "append must preserve the committed message shard")
	engine, err := openDaemonDuckDBEngine(t.Context(), c, s)
	require.NoError(err)
	t.Cleanup(func() { _ = engine.Close() })
	result, err := engine.QuerySQL(t.Context(), "SELECT message_id, label_id FROM message_labels")
	require.NoError(err)
	require.Len(result.Rows, 1)
	assert.EqualValues(2, result.Rows[0][0])
	assert.EqualValues(1, result.Rows[0][1])
	assert.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
}
