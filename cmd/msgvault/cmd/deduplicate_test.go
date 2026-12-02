package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPlanCLIDeduplicateRequiresConfirmationForDerivableBackfill(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	testCtx := withDeduplicateTestConfig(t)

	readyID := f.CreateMessage("ready-metadata")
	require.NoError(f.Store.UpsertMessageRaw(readyID, []byte(
		"Message-ID: <ready-metadata@example.test>\r\n\r\nBody")))
	failedID := f.CreateMessage("malformed-metadata")
	require.NoError(f.Store.UpsertMessageRaw(failedID, []byte(
		"From: sender@example.test\r\nSubject: no identifier\r\n\r\nBody")))

	plan, err := planCLIDeduplicate(testCtx, f.Store, api.CLIDeduplicatePlanRequest{
		Account: f.Source.Identifier,
	})

	require.NoError(err)
	require.Len(plan.Items, 1)
	item := plan.Items[0]
	assert.True(item.NeedsConfirmation, "derivable metadata is executable work")
	assert.Equal(int64(1), item.PendingBackfillCount)
	assert.Contains(item.Stdout, "2 messages with missing RFC822 Message-ID were inspected.")
	assert.Contains(item.Stdout, "1 RFC822 Message-ID value is ready to be derived from stored MIME after confirmation.")
	assert.Contains(item.Stdout, "1 message could not provide a usable Message-ID and will be skipped.")
}

func TestPlanCLIDeduplicateMalformedOnlyBackfillDoesNotRequireConfirmation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	testCtx := withDeduplicateTestConfig(t)

	messageID := f.CreateMessage("malformed-only")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"From: sender@example.test\r\nSubject: no identifier\r\n\r\nBody")))

	plan, err := planCLIDeduplicate(testCtx, f.Store, api.CLIDeduplicatePlanRequest{
		Account: f.Source.Identifier,
	})

	require.NoError(err)
	require.Len(plan.Items, 1)
	item := plan.Items[0]
	assert.False(item.NeedsConfirmation, "malformed-only metadata is not executable work")
	assert.Zero(item.PendingBackfillCount)
	assert.Contains(item.Stdout, "1 message with missing RFC822 Message-ID was inspected.")
	assert.NotContains(item.Stdout, "ready to be derived")
	assert.Contains(item.Stdout, "1 message could not provide a usable Message-ID and will be skipped.")
}

func TestDeduplicatePlanFingerprintBindsExactBackfillPlan(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := f.CreateMessage("fingerprint-metadata")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"Message-ID: <first-plan@example.test>\r\n\r\nFirst body")))

	cfgScoped := dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}
	engine := dedup.NewEngine(f.Store, cfgScoped, nil)
	firstReport, err := engine.Scan(t.Context())
	require.NoError(err)
	firstFingerprint, err := deduplicatePlanFingerprint(t.Context(), cfgScoped, firstReport)
	require.NoError(err)

	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"Message-ID: <second-plan@example.test>\r\n\r\nSecond body")))
	secondReport, err := engine.Scan(t.Context())
	require.NoError(err)
	secondFingerprint, err := deduplicatePlanFingerprint(t.Context(), cfgScoped, secondReport)
	require.NoError(err)

	assert.Equal(firstReport.BackfillCandidates, secondReport.BackfillCandidates, "candidate count")
	assert.Equal(firstReport.PendingRFC822IDBackfill(), secondReport.PendingRFC822IDBackfill(), "ready count")
	assert.NotEqual(firstReport.BackfillPlanDigest, secondReport.BackfillPlanDigest, "store plan digest")
	assert.NotEqual(firstFingerprint, secondFingerprint, "CLI fingerprint must bind the exact derivation plan")
}

func TestPrintDedupSummaryOmitsUndoForBackfillOnlyExecution(t *testing.T) {
	assert := assert.New(t)
	done := captureStdout(t)
	printDedupSummary(&dedup.ExecutionSummary{
		BatchID:             "metadata-only-batch",
		RFC822IDsBackfilled: 2,
		RawMIMEBackfilled:   3,
	}, false)
	out := done()

	assert.Contains(out, "RFC822 Message-IDs derived: 2")
	assert.Contains(out, "Raw MIME backfilled: 3", "raw MIME remains a separate metric")
	assert.NotContains(out, "Batch ID:", "metadata-only execution creates no dedup batch")
	assert.NotContains(out, "To undo:", "metadata-only execution has no reversible dedup batch")
}

func TestDeduplicateSingleAndMultiSourceBackfillOnlyOmitUndo(t *testing.T) {
	t.Run("dry run stays read-only without prompting", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		f := storetest.New(t)
		messageID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"dry-run-metadata", "dry-run-metadata@example.test")
		cfgScoped := dedup.Config{
			DryRun:           true,
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("y\n"))

		done := captureStdout(t)
		err := runDeduplicateOnce(
			cmd, f.Store, "", cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := done()

		require.NoError(err)
		assert.Empty(storedRFC822IDForCLI(t, f.Store, messageID))
		assert.Contains(out, "Dry run complete. No changes made.")
		assert.NotContains(out, "Proceed with deduplication")
		assert.NotContains(out, "RFC822 Message-IDs derived:")
	})

	t.Run("single source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupYes = true
		dedupNoBackup = true
		f := storetest.New(t)
		messageID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"single-metadata", "single-metadata@example.test")
		cfgScoped := dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		done := captureStdout(t)
		err := runDeduplicateOnce(
			cmd, f.Store, "", cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := done()

		require.NoError(err)
		assert.Equal("single-metadata@example.test", storedRFC822IDForCLI(t, f.Store, messageID))
		assert.Contains(out, "Deriving RFC822 Message-IDs...")
		assert.NotContains(out, "Merging duplicates...")
		assert.Contains(out, "RFC822 Message-IDs derived: 1")
		assert.NotContains(out, "Batch ID:")
		assert.NotContains(out, "To undo:")
		assert.NotContains(out, "To undo all of the above:")
	})

	t.Run("multiple per-source executions", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupYes = true
		dedupNoBackup = true
		f := storetest.New(t)
		firstID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"first-metadata", "first-metadata@example.test")
		secondSource, err := f.Store.GetOrCreateSource("mbox", "backup@example.test")
		require.NoError(err)
		secondConversation, err := f.Store.EnsureConversation(t.Context(), secondSource.ID, "second-thread", "Second")
		require.NoError(err)
		secondID := createPendingRFC822Message(t, f.Store, secondSource.ID, secondConversation,
			"second-metadata", "second-metadata@example.test")
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		done := captureStdout(t)
		err = runDeduplicatePerSource(cmd, f.Store, "", dedup.Config{}, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Equal("first-metadata@example.test", storedRFC822IDForCLI(t, f.Store, firstID))
		assert.Equal("second-metadata@example.test", storedRFC822IDForCLI(t, f.Store, secondID))
		assert.Equal(2, strings.Count(out, "Deriving RFC822 Message-IDs..."), "one execution prelude per source")
		assert.NotContains(out, "Merging duplicates...")
		assert.Equal(2, strings.Count(out, "RFC822 Message-IDs derived: 1"), "one execution summary per source")
		assert.NotContains(out, "Batch ID:")
		assert.NotContains(out, "To undo:")
		assert.NotContains(out, "To undo all of the above:")
	})
}

func TestDeduplicateLocalAndPerSourceMergeOutputIncludesBatch(t *testing.T) {
	t.Run("single source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupYes = true
		dedupNoBackup = true
		f := storetest.New(t)
		messageIDs := f.CreateMessages(2)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`),
			"local-merge@example.test", messageIDs[0], messageIDs[1])
		require.NoError(err)
		cfgScoped := dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cfgScoped.BeforeMerge = func(batch string) error { printDedupExecutionPrelude(true, batch, false); return nil }
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		done := captureStdout(t)
		err = runDeduplicateOnce(
			cmd, f.Store, "", cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := done()

		require.NoError(err)
		assert.Contains(out, "Merging duplicates...")
		assert.NotContains(out, "Deriving RFC822 Message-IDs...")
		assert.Contains(out, "Batch ID:")
		assert.Contains(out, "Groups merged:       1")
		assert.Equal(1, strings.Count(out, "To undo:"))
	})

	t.Run("per source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupYes = true
		dedupNoBackup = true
		f := storetest.New(t)
		messageIDs := f.CreateMessages(2)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`),
			"per-source-merge@example.test", messageIDs[0], messageIDs[1])
		require.NoError(err)
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		done := captureStdout(t)
		err = runDeduplicatePerSource(cmd, f.Store, "", dedup.Config{BeforeMerge: func(batch string) error { printDedupExecutionPrelude(true, batch, false); return nil }}, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, "Merging duplicates...")
		assert.NotContains(out, "Deriving RFC822 Message-IDs...")
		assert.Contains(out, "Batch ID:")
		assert.Contains(out, "Groups merged:       1")
		assert.Equal(1, strings.Count(out, "To undo:"))
	})
}

func TestDeduplicateStoppedRunCanBeUndoneAndRestaged(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	dedupYes, dedupNoBackup = true, true
	f := storetest.New(t)
	ids := f.CreateMessages(2)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`), "stopped@example.test", ids[0], ids[1])
	require.NoError(t, err)
	for _, id := range ids {
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("Message-ID: <stopped@example.test>\r\n\r\nBody")))
	}
	dir := filepath.Join(t.TempDir(), "deletions")
	require.NoError(t, os.WriteFile(dir, []byte("blocked"), 0600))
	cfg := dedup.Config{AccountSourceIDs: []int64{f.Source.ID}, Account: f.Source.Identifier, DeleteDupsFromSourceServer: true, DeletionsDir: dir}
	cfg.BeforeMerge = func(batch string) error { printDedupExecutionPrelude(true, batch, true); return nil }
	engine := dedup.NewEngine(f.Store, cfg, nil)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	done := captureStdout(t)
	err = runDeduplicateOnce(cmd, f.Store, "", cfg, engine)
	out := done()
	require.Error(t, err)
	assert.Contains(t, out, "Deduplication Stopped")
	assert.Contains(t, out, "Not all server deletions were staged")
	assert.NotContains(t, out, "Deduplication Complete")
	before, _, found := strings.Cut(out, "Merging duplicates...")
	require.True(t, found)
	_, batch, found := strings.Cut(before, "To undo: msgvault deduplicate --undo ")
	require.True(t, found)
	batch = strings.TrimSpace(batch)
	require.NoError(t, os.Remove(dir))
	restored, _, err := engine.Undo(t.Context(), batch)
	require.NoError(t, err)
	assert.Equal(t, int64(1), restored)
	report, err := engine.Scan(t.Context())
	require.NoError(t, err)
	summary, err := engine.Execute(t.Context(), report, "retry-batch")
	require.NoError(t, err)
	assert.False(t, summary.StagingIncomplete)
	mgr, err := deletion.NewManager(dir)
	require.NoError(t, err)
	pending, err := mgr.ListPending()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Len(t, pending[0].GmailIDs, 1)
}

func TestDeduplicateUnusableDeletionsFolderHidesNothing(t *testing.T) {
	resetDeduplicateRoutingGlobals(t)
	dedupYes, dedupNoBackup, dedupDeleteFromSourceSrvr = true, true, true
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cfg := lifecycleTestConfig(t.TempDir())
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	var sourceIDs []int64
	for _, source := range []struct{ kind, name string }{{"mbox", "a@example.test"}, {"gmail", "b@example.test"}} {
		src, err := st.GetOrCreateSource(source.kind, source.name)
		require.NoError(t, err)
		sourceIDs = append(sourceIDs, src.ID)
		conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Subject")
		require.NoError(t, err)
		for _, id := range []string{"one", "two"} {
			messageID, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: id, RFC822MessageID: sql.NullString{String: source.name, Valid: true}, MessageType: "email", SizeEstimate: 1000})
			require.NoError(t, err)
			require.NoError(t, st.UpsertMessageRaw(messageID, []byte("Message-ID: <"+source.name+">\r\n\r\nBody")))
		}
	}
	require.NoError(t, st.Close())
	dir := filepath.Join(cfg.Data.DataDir, "deletions")
	require.NoError(t, os.WriteFile(dir, []byte("blocked"), 0600))
	cmd := &cobra.Command{}
	cmd.SetContext(withStoreResolverConfig(t, cfg))
	err := runDeduplicate(cmd, nil)
	require.ErrorContains(t, err, dir)
	st, err = store.OpenForTest(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	for _, id := range sourceIDs {
		report, err := dedup.NewEngine(st, dedup.Config{AccountSourceIDs: []int64{id}}, nil).Scan(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, report.DuplicateGroups)
	}
	require.NoError(t, st.Close())
	require.NoError(t, os.Remove(dir))
	done := captureStdout(t)
	err = runDeduplicate(cmd, nil)
	out := done()
	require.NoError(t, err)
	before, after, found := strings.Cut(out, "Merging duplicates...")
	require.True(t, found)
	_, batch, found := strings.Cut(before, "To undo: msgvault deduplicate --undo ")
	require.True(t, found)
	batch = strings.TrimSpace(batch)
	require.NotEmpty(t, batch)
	assert.Contains(t, after, "Batch ID:            "+batch)
	assert.Contains(t, after, "To undo: msgvault deduplicate --undo "+batch)
	mgr, err := deletion.NewManager(dir)
	require.NoError(t, err)
	pending, err := mgr.ListPending()
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Len(t, pending[0].GmailIDs, 1)
}

func TestDeduplicatePlanChecksDeletionsFolderBeforeScanning(t *testing.T) {
	f := storetest.New(t)
	ctx := withDeduplicateTestConfig(t)
	dir := filepath.Join(invocationFromContext(ctx).cfg.Data.DataDir, "deletions")
	require.NoError(t, os.WriteFile(dir, []byte("blocked"), 0600))
	_, err := planCLIDeduplicate(ctx, f.Store, api.CLIDeduplicatePlanRequest{
		Account: "missing@example.test", DeleteDupsFromSourceServer: true,
	})
	require.ErrorContains(t, err, dir)
}

func TestDeduplicatePartialMergeCanBeUndoneAndRestaged(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injects a merge failure")
	resetDeduplicateRoutingGlobals(t)
	dedupYes, dedupNoBackup = true, true
	f := storetest.New(t)
	for _, group := range []string{"first", "second"} {
		for _, suffix := range []string{"one", "two"} {
			id := f.CreateMessage(group + "-" + suffix)
			_, err := f.Store.DB().ExecContext(t.Context(), `UPDATE messages SET rfc822_message_id = ? WHERE id = ?`, group+"@example.test", id)
			require.NoError(t, err)
			require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("Message-ID: <"+group+"@example.test>\r\n\r\nBody")))
		}
	}
	_, err := f.Store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_second_hide BEFORE UPDATE OF deleted_at ON messages WHEN NEW.deleted_at IS NOT NULL AND (SELECT count(*) FROM messages WHERE deleted_at IS NOT NULL) > 0 BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "deletions")
	cfg := dedup.Config{AccountSourceIDs: []int64{f.Source.ID}, Account: f.Source.Identifier, DeleteDupsFromSourceServer: true, DeletionsDir: dir}
	cfg.BeforeMerge = func(batch string) error { printDedupExecutionPrelude(true, batch, true); return nil }
	engine := dedup.NewEngine(f.Store, cfg, nil)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	done := captureStdout(t)
	err = runDeduplicateOnce(cmd, f.Store, "", cfg, engine)
	out := done()
	require.ErrorContains(t, err, "injected failure")
	assert.Contains(t, out, "Groups merged:       1")
	assert.Contains(t, out, "Not all server deletions were staged")
	before, _, found := strings.Cut(out, "Merging duplicates...")
	require.True(t, found)
	_, batch, found := strings.Cut(before, "To undo: msgvault deduplicate --undo ")
	require.True(t, found)
	_, err = f.Store.DB().ExecContext(t.Context(), `DROP TRIGGER fail_second_hide`)
	require.NoError(t, err)
	_, _, err = engine.Undo(t.Context(), strings.TrimSpace(batch))
	require.NoError(t, err)
	report, err := engine.Scan(t.Context())
	require.NoError(t, err)
	summary, err := engine.Execute(t.Context(), report, "retry-partial")
	require.NoError(t, err)
	require.Len(t, summary.StagedManifests, 1)
	assert.Equal(t, 2, summary.StagedManifests[0].MessageCount)
}

func TestDeduplicatePerSourceStoppedBatchUndoComesLast(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger injects a merge failure")
	resetDeduplicateRoutingGlobals(t)
	dedupYes, dedupNoBackup = true, true
	f := storetest.New(t)
	sources := []int64{f.Source.ID}
	for _, name := range []string{"second@example.test", "third@example.test"} {
		source, err := f.Store.GetOrCreateSource("gmail", name)
		require.NoError(t, err)
		sources = append(sources, source.ID)
	}
	for i, sourceID := range sources {
		conversation, err := f.Store.EnsureConversation(t.Context(), sourceID, "thread", "Thread")
		require.NoError(t, err)
		groups := 1
		if i == 2 {
			groups = 2
		}
		for group := range groups {
			id := fmt.Sprintf("source-%d-group-%d@example.test", i, group)
			for copy := range 2 {
				_, err := f.Store.UpsertMessage(&store.Message{ConversationID: conversation, SourceID: sourceID, SourceMessageID: fmt.Sprintf("%s-%d", id, copy), MessageType: "email", RFC822MessageID: sql.NullString{String: id, Valid: true}})
				require.NoError(t, err)
			}
		}
	}
	_, err := f.Store.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_fourth_hide BEFORE UPDATE OF deleted_at ON messages WHEN NEW.deleted_at IS NOT NULL AND (SELECT count(*) FROM messages WHERE deleted_at IS NOT NULL) >= 3 BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
	require.NoError(t, err)
	cfg := dedup.Config{BeforeMerge: func(batch string) error { printDedupExecutionPrelude(true, batch, false); return nil }}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	done := captureStdout(t)
	err = runDeduplicatePerSource(cmd, f.Store, "", cfg, testDiscardLogger())
	out := done()
	require.ErrorContains(t, err, "injected failure")
	hint := strings.LastIndex(out, "To undo all of the above:")
	stopped := strings.LastIndex(out, "Deduplication Stopped")
	lastUndo := strings.LastIndex(out, "To undo: msgvault deduplicate --undo ")
	assert.GreaterOrEqual(t, hint, 0)
	require.Greater(t, stopped, hint)
	assert.Greater(t, lastUndo, stopped)
	assert.Contains(t, out[stopped:], "Groups merged:       1")
}

func TestDeduplicateLocalAndDaemonPromptDescribeDerivationFence(t *testing.T) {
	const promptNote = "This will derive 1 RFC822 Message-ID value(s) from stored MIME after confirmation. " +
		"If that reveals a different duplicate plan, no messages will be hidden; rerun deduplicate to review it."

	t.Run("local", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupNoBackup = true
		f := storetest.New(t)
		messageID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"local-prompt", "local-prompt@example.test")
		cfgScoped := dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\n"))

		done := captureStdout(t)
		err := runDeduplicateOnce(cmd, f.Store, "", cfgScoped, dedup.NewEngine(f.Store, cfgScoped, nil))
		out := done()

		require.NoError(err)
		assert.Contains(out, promptNote)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation? [y/N]:")
		assert.NotContains(out, "reversible with --undo")
		assert.Contains(out, "Aborted.")
		assert.Empty(storedRFC822IDForCLI(t, f.Store, messageID), "declined derivation remains unapplied")
	})

	t.Run("daemon-backed", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		f := storetest.New(t)
		messageID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"daemon-prompt", "daemon-prompt@example.test")
		serverCfg := config.NewDefaultConfig()
		serverCfg.Data.DataDir = t.TempDir()
		apiServer := api.NewServerWithOptions(api.ServerOptions{
			Config: serverCfg,
			Store: &storeAPIAdapter{
				store:  f.Store,
				config: serverCfg,
				logger: slog.New(slog.DiscardHandler),
			},
			Logger:        slog.New(slog.DiscardHandler),
			DaemonVersion: Version,
		})
		httpServer := httptest.NewServer(apiServer.Router())
		t.Cleanup(httpServer.Close)
		testCtx := configureRemoteDaemonForTest(t, httpServer.URL)

		cmd := newDeduplicateRoutingTestCommand()
		cmd.SetContext(testCtx)
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetIn(strings.NewReader("n\n"))
		cmd.SetArgs([]string{"--account", f.Source.Identifier})

		require.NoError(cmd.Execute())
		assert.Contains(stdout.String(), promptNote)
		assert.Contains(stdout.String(), "Proceed with RFC822 Message-ID derivation? [y/N]:")
		assert.NotContains(stdout.String(), "reversible with --undo")
		assert.Contains(stdout.String(), "Aborted.")
		assert.Empty(storedRFC822IDForCLI(t, f.Store, messageID), "planning and cancellation stay read-only")
	})

	t.Run("per-source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupNoBackup = true
		f := storetest.New(t)
		messageID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"per-source-prompt", "per-source-prompt@example.test")
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\n"))

		done := captureStdout(t)
		err := runDeduplicatePerSource(cmd, f.Store, "", dedup.Config{}, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for test@example.com? [y/N]:")
		assert.NotContains(out, "reversible with --undo")
		assert.Contains(out, "Skipped.")
		assert.Empty(storedRFC822IDForCLI(t, f.Store, messageID))
	})

	t.Run("multiple sources", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		resetDeduplicateRoutingGlobals(t)
		dedupNoBackup = true
		f := storetest.New(t)
		firstID := createPendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"multi-first-prompt", "multi-first-prompt@example.test")
		secondSource, err := f.Store.GetOrCreateSource("mbox", "backup@example.test")
		require.NoError(err)
		secondConversation, err := f.Store.EnsureConversation(t.Context(), secondSource.ID, "prompt-thread", "Prompt")
		require.NoError(err)
		secondID := createPendingRFC822Message(t, f.Store, secondSource.ID, secondConversation,
			"multi-second-prompt", "multi-second-prompt@example.test")
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("n\nn\n"))

		done := captureStdout(t)
		err = runDeduplicatePerSource(cmd, f.Store, "", dedup.Config{}, testDiscardLogger())
		out := done()

		require.NoError(err)
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for test@example.com? [y/N]:")
		assert.Contains(out, "Proceed with RFC822 Message-ID derivation for backup@example.test? [y/N]:")
		assert.Equal(2, strings.Count(out, "Proceed with RFC822 Message-ID derivation for"))
		assert.NotContains(out, "reversible with --undo")
		assert.Empty(storedRFC822IDForCLI(t, f.Store, firstID))
		assert.Empty(storedRFC822IDForCLI(t, f.Store, secondID))
	})
}

func TestDeduplicatePromptRetainsUndoGuidanceForDuplicateMerge(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)
	dedupNoBackup = true
	f := storetest.New(t)
	messageIDs := f.CreateMessages(2)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`),
		"prompt-duplicate@example.test", messageIDs[0], messageIDs[1])
	require.NoError(err)
	cfgScoped := dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetIn(strings.NewReader("n\n"))

	done := captureStdout(t)
	err = runDeduplicateOnce(cmd, f.Store, "", cfgScoped, dedup.NewEngine(f.Store, cfgScoped, nil))
	out := done()

	require.NoError(err)
	assert.Contains(out, "Proceed with deduplication? This will hide 1 duplicates (reversible with --undo). [y/N]:")
	assert.NotContains(out, "Proceed with RFC822 Message-ID derivation?")
}

func TestDeduplicatePlanChangedOutputReportsCommitAndNoBatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)
	dedupYes = true
	dedupNoBackup = true
	f := storetest.New(t)
	messageIDs := f.CreateMessages(2)
	const sharedID = "revealed-duplicate@example.test"
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), sharedID, messageIDs[0])
	require.NoError(err)
	require.NoError(f.Store.UpsertMessageRaw(messageIDs[1], []byte(
		"Message-ID: <"+sharedID+">\r\n\r\nRevealed duplicate")))
	more := []int64{f.CreateMessage("existing-one"), f.CreateMessage("existing-two")}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`), "existing@example.test", more[0], more[1])
	require.NoError(err)
	cfgScoped := dedup.Config{
		AccountSourceIDs:           []int64{f.Source.ID},
		Account:                    f.Source.Identifier,
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               t.TempDir(),
		BeforeMerge:                func(batch string) error { printDedupExecutionPrelude(true, batch, true); return nil },
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())

	done := captureStdout(t)
	err = runDeduplicateOnce(
		cmd, f.Store, "", cfgScoped,
		dedup.NewEngine(f.Store, cfgScoped, nil),
	)
	out := done()

	require.Error(err)
	require.ErrorIs(err, dedup.ErrPlanChangedAfterRFC822Backfill)
	assert.Contains(err.Error(), "1 RFC822 Message-ID derivation was committed")
	assert.Contains(err.Error(), "no duplicate messages were hidden")
	assert.Contains(err.Error(), "no dedup batch was created")
	assert.Contains(err.Error(), "rerun deduplicate to review the updated plan")
	assert.NotContains(out, "Batch ID:")
	assert.NotContains(out, "To undo:")
	assert.NotContains(out, "Merging duplicates...")
	assert.Equal(sharedID, storedRFC822IDForCLI(t, f.Store, messageIDs[1]), "derivation committed")
	var hidden int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id IN (?, ?) AND deleted_at IS NOT NULL`),
		messageIDs[0], messageIDs[1],
	).Scan(&hidden))
	assert.Zero(hidden, "plan fence hides no messages")
}

func withDeduplicateTestConfig(t *testing.T) context.Context {
	t.Helper()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	cfg.Data.DataDir = t.TempDir()
	return testCtx
}

func createPendingRFC822Message(
	t *testing.T,
	st *store.Store,
	sourceID, conversationID int64,
	sourceMessageID, rfc822MessageID string,
) int64 {
	t.Helper()
	id, err := st.UpsertMessage(&store.Message{
		ConversationID:  conversationID,
		SourceID:        sourceID,
		SourceMessageID: sourceMessageID,
		MessageType:     "email",
		SizeEstimate:    1000,
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageRaw(id, []byte(
		"Message-ID: <"+rfc822MessageID+">\r\nFrom: sender@example.test\r\n\r\nBody")))
	return id
}

func storedRFC822IDForCLI(t *testing.T, st *store.Store, messageID int64) string {
	t.Helper()
	var value sql.NullString
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT rfc822_message_id FROM messages WHERE id = ?`), messageID).Scan(&value))
	return value.String
}

func TestDeduplicateNonInteractiveFormsUseDaemonRunner(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		want   []string
		stdout string
	}{
		{
			name:   "dry-run",
			args:   []string{"--account", "alice@example.com", "--dry-run"},
			want:   []string{deduplicateCommandName, "--account=alice@example.com", "--dry-run"},
			stdout: "Dry run complete. No changes made.\n",
		},
		{
			name:   "yes",
			args:   []string{"--account", "alice@example.com", "--yes"},
			want:   []string{deduplicateCommandName, "--account=alice@example.com", "--yes"},
			stdout: "Deduplication complete.\n",
		},
		{
			name:   "undo",
			args:   []string{"--undo", "batch-a", "--undo", "batch-b"},
			want:   []string{deduplicateCommandName, "--undo=batch-a", "--undo=batch-b"},
			stdout: "Restored 2 messages.\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			resetDeduplicateRoutingGlobals(t)

			stdoutJSON, err := json.Marshal(tt.stdout)
			require.NoError(err, "marshal stdout")
			server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
				assert.Equal(tt.want, req.Args, "args")
			}, `{"type":"stdout","data":`+string(stdoutJSON)+`}`, `{"type":"complete"}`)
			testCtx := configureRemoteDaemonForTest(t, server.URL)

			cmd := newDeduplicateRoutingTestCommand()
			cmd.SetContext(testCtx)
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetArgs(tt.args)

			require.NoError(cmd.Execute(), "deduplicate")
			assert.Equal(1, int(requests.Load()), "runner endpoint calls")
			assert.Equal(tt.stdout, stdout.String(), "stdout")
		})
	}
}

func TestDeduplicateInteractiveAccountPlansPromptsAndExecutesThroughDaemon(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, func(req daemonCLIDeduplicatePlanTestRequest) {
		assert.Equal("alice@example.com", req.Account, "account")
		assert.Empty(req.Collection, "collection")
	}, map[string]any{
		"items": []map[string]any{
			{
				"stdout":              "Scanning for duplicate messages...\n\n=== Deduplication Report ===\nDuplicate groups found: 1\nMessages to prune:      2\n",
				"duplicate_messages":  2,
				"plan_fingerprint":    "fp-account",
				"needs_confirmation":  true,
				"scope_label":         "alice@example.com",
				"source_id":           0,
				"scope_is_collection": false,
			},
		},
	}, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			deduplicateCommandName,
			"--account=alice@example.com",
			"--dedup-plan-confirmed",
			"--dedup-plan-fingerprint=fp-account",
			"--yes",
		}, req.Args, "runner args")
	}, `{"type":"stdout","data":"Merging duplicates...\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetArgs([]string{"--account", "alice@example.com"})

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(1, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Scanning for duplicate messages...", "plan stdout")
	assert.Contains(stdout.String(), "Proceed with deduplication? This will hide 2 duplicates", "prompt")
	assert.Contains(stdout.String(), "Merging duplicates...", "runner stdout")
}

func TestDeduplicateInteractiveAccountCancelDoesNotExecute(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, nil, map[string]any{
		"items": []map[string]any{
			{
				"stdout":             "Scanning for duplicate messages...\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-account",
				"needs_confirmation": true,
			},
		},
	}, nil)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetArgs([]string{"--account", "alice@example.com"})

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(0, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Aborted.", "cancel output")
}

func TestDeduplicateInteractivePerSourcePromptsShareInput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	resetDeduplicateRoutingGlobals(t)

	server, runRequests, planRequests := newDaemonCLIDeduplicateTestServer(t, nil, map[string]any{
		"prefix_stdout": "No --account specified; deduping each source independently.\n\n",
		"items": []map[string]any{
			{
				"stdout":             "--- alice@example.com (gmail) ---\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-alice",
				"needs_confirmation": true,
				"source_id":          101,
				"scope_label":        "alice@example.com",
			},
			{
				"stdout":             "--- bob@example.com (gmail) ---\nDuplicate groups found: 1\n",
				"duplicate_messages": 1,
				"plan_fingerprint":   "fp-bob",
				"needs_confirmation": true,
				"source_id":          202,
				"scope_label":        "bob@example.com",
			},
		},
	}, func(req daemonCLIRunTestRequest) {
		assert.Contains(req.Args, "--dedup-source-plan=101:fp-alice", "alice approval")
		assert.Contains(req.Args, "--dedup-source-plan=202:fp-bob", "bob approval")
	}, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	cmd := newDeduplicateRoutingTestCommand()
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetIn(strings.NewReader("y\ny\n"))

	require.NoError(cmd.Execute(), "deduplicate")
	assert.Equal(1, int(planRequests.Load()), "plan endpoint calls")
	assert.Equal(1, int(runRequests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "alice@example.com", "first prompt")
	assert.Contains(stdout.String(), "bob@example.com", "second prompt")
}

func TestDeduplicatePlanFingerprintChangesWhenRemoteDeletionTargetsChange(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageIDs := f.CreateMessages(2)

	const rfc822MessageID = "remote-target-change@example.test"
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages
		SET rfc822_message_id = ?
		WHERE id IN (?, ?)`), rfc822MessageID, messageIDs[0], messageIDs[1])
	require.NoError(err, "set shared RFC822 Message-ID")

	raw := []byte("Message-ID: <remote-target-change@example.test>\r\n" +
		"From: sender@example.test\r\nSubject: Same message\r\n\r\nSame body")
	require.NoError(f.Store.UpsertMessageRaw(messageIDs[0], raw), "store first raw MIME")
	require.NoError(f.Store.UpsertMessageRaw(messageIDs[1], raw), "store second raw MIME")

	cfg := dedup.Config{
		AccountSourceIDs:           []int64{f.Source.ID},
		Account:                    f.Source.Identifier,
		DeleteDupsFromSourceServer: true,
	}
	engine := dedup.NewEngine(f.Store, cfg, nil)
	confirmedReport, err := engine.Scan(t.Context())
	require.NoError(err, "scan confirmed plan")
	confirmedFingerprint, err := deduplicatePlanFingerprint(t.Context(), cfg, confirmedReport)
	require.NoError(err, "fingerprint confirmed plan")

	changedRaw := []byte("Message-ID: <remote-target-change@example.test>\r\n" +
		"From: sender@example.test\r\nSubject: Different message\r\n\r\nDifferent body")
	require.NoError(f.Store.UpsertMessageRaw(messageIDs[1], changedRaw), "change duplicate raw MIME")
	changedReport, err := engine.Scan(t.Context())
	require.NoError(err, "rescan changed plan")
	changedFingerprint, err := deduplicatePlanFingerprint(t.Context(), cfg, changedReport)
	require.NoError(err, "fingerprint changed plan")

	require.Len(confirmedReport.Groups, 1, "confirmed duplicate groups")
	require.Len(changedReport.Groups, 1, "changed duplicate groups")
	assert.Equal(
		confirmedReport.Groups[0].Messages[confirmedReport.Groups[0].Survivor].ID,
		changedReport.Groups[0].Messages[changedReport.Groups[0].Survivor].ID,
		"survivor ID",
	)
	assert.NotEqual(confirmedFingerprint, changedFingerprint,
		"fingerprint must cover MIME-dependent remote deletion targets")
}

func resetDeduplicateRoutingGlobals(t *testing.T) {
	t.Helper()
	savedDryRun := dedupDryRun
	savedNoBackup := dedupNoBackup
	savedPrefer := dedupPrefer
	savedContentHash := dedupContentHash
	savedUndo := dedupUndo
	savedAccount := dedupAccount
	savedCollection := dedupCollection
	savedDeleteFromSource := dedupDeleteFromSourceSrvr
	savedYes := dedupYes
	savedPlanConfirmed := dedupPlanConfirmed
	savedPlanFingerprint := dedupPlanFingerprint
	savedSourcePlans := dedupSourcePlans
	savedSourceID := dedupSourceID
	dedupDryRun = false
	dedupNoBackup = false
	dedupPrefer = ""
	dedupContentHash = false
	dedupUndo = nil
	dedupAccount = ""
	dedupCollection = ""
	dedupDeleteFromSourceSrvr = false
	dedupYes = false
	dedupPlanConfirmed = false
	dedupPlanFingerprint = ""
	dedupSourcePlans = nil
	dedupSourceID = 0
	t.Cleanup(func() {
		dedupDryRun = savedDryRun
		dedupNoBackup = savedNoBackup
		dedupPrefer = savedPrefer
		dedupContentHash = savedContentHash
		dedupUndo = savedUndo
		dedupAccount = savedAccount
		dedupCollection = savedCollection
		dedupDeleteFromSourceSrvr = savedDeleteFromSource
		dedupYes = savedYes
		dedupPlanConfirmed = savedPlanConfirmed
		dedupPlanFingerprint = savedPlanFingerprint
		dedupSourcePlans = savedSourcePlans
		dedupSourceID = savedSourceID
	})
}

func newDeduplicateRoutingTestCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:  deduplicateCommandName,
		RunE: runDeduplicate,
	}
	cmd.Flags().BoolVar(&dedupDryRun, "dry-run", false, "")
	cmd.Flags().BoolVar(&dedupNoBackup, "no-backup", false, "")
	cmd.Flags().StringVar(&dedupPrefer, "prefer", "", "")
	cmd.Flags().BoolVar(&dedupContentHash, "content-hash", false, "")
	cmd.Flags().StringArrayVar(&dedupUndo, "undo", nil, "")
	cmd.Flags().StringVar(&dedupAccount, "account", "", "")
	cmd.Flags().StringVar(&dedupCollection, "collection", "", "")
	cmd.Flags().BoolVar(&dedupDeleteFromSourceSrvr, "delete-dups-from-source-server", false, "")
	cmd.Flags().BoolVarP(&dedupYes, "yes", "y", false, "")
	cmd.Flags().BoolVar(&dedupPlanConfirmed, "dedup-plan-confirmed", false, "")
	cmd.Flags().StringVar(&dedupPlanFingerprint, "dedup-plan-fingerprint", "", "")
	cmd.Flags().StringArrayVar(&dedupSourcePlans, "dedup-source-plan", nil, "")
	cmd.Flags().Int64Var(&dedupSourceID, "dedup-source-id", 0, "")
	return cmd
}

func TestDeduplicateAccountResolutionExcludesCalendarSources(t *testing.T) {
	for _, tc := range []struct {
		sourceType, suffix string
		sharedDisplayName  bool
	}{
		{sourceTypeCalendar, "/primary", true},
		{sourceTypeICS, "", false},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f, accountID, _ := setupScopeFixture(t)
			calendar, err := f.Store.GetOrCreateSource(tc.sourceType, accountID+tc.suffix)
			require.NoError(err)
			selector := accountID
			if tc.sharedDisplayName {
				selector = "Shared"
				require.NoError(f.Store.UpdateSourceDisplayName(f.Source.ID, selector))
				require.NoError(f.Store.UpdateSourceDisplayName(calendar.ID, selector))
			}
			scope, err := ResolveEmailAccountFlag(t.Context(), f.Store, selector)
			require.NoError(err)
			assert.ElementsMatch([]int64{f.Source.ID}, scope.SourceIDs())
			assert.NotContains(scope.SourceIDs(), calendar.ID)
		})
	}
}

// TestDeduplicateCollectionResolution_MultiSource confirms SourceIDs expands
// to all members when a collection has more than one source.
func TestDeduplicateCollectionResolution_MultiSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	src2, err := f.Store.GetOrCreateSource("mbox", "backup@example.com")
	require.NoError(err, "GetOrCreateSource src2")

	collName := "two-account-collection"
	_, err = f.Store.CreateCollection(collName, "", []int64{f.Source.ID, src2.ID})
	require.NoError(err, "CreateCollection")

	scope, err := ResolveCollectionFlag(f.Store, collName)
	require.NoError(err)
	ids := scope.SourceIDs()
	assert.Len(ids, 2, "expected 2 source IDs, got %v", ids)
	assert.Equal(collName, scope.DisplayName(), "DisplayName")
}

func TestResolveDeduplicateScopeNonEmailCollectionReturnsInvalidError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	calendarSource, err := f.Store.GetOrCreateSource("gcal", "calendar@example.com")
	require.NoError(err, "GetOrCreateSource calendar")
	_, err = f.Store.CreateCollection("calendars", "", []int64{calendarSource.ID})
	require.NoError(err, "CreateCollection")

	_, err = resolveDeduplicateScope(t.Context(), f.Store, deduplicateScopeRequest{
		Collection: "calendars",
	})

	require.Error(err, "expected non-email collection to be rejected")
	assert.Equal(opserr.KindInvalid, opserr.KindOf(err), "error kind")
	assert.Contains(err.Error(), `--collection "calendars" has no member accounts`, "error message")
}

func TestResolveDeduplicateScopeRejectsMicrosoftCalendarSource(t *testing.T) {
	f := storetest.New(t)
	calendarSource, err := f.Store.GetOrCreateSource(mscalendar.SourceType, "me@example.com/cal-1")
	require.NoError(t, err)

	_, err = resolveDeduplicateScope(t.Context(), f.Store, deduplicateScopeRequest{SourceID: calendarSource.ID})
	assert.Equal(t, opserr.KindInvalid, opserr.KindOf(err), "a calendar is not an email account")
}

// TestPrintAccumulatedUndoHint asserts the helper's behavior:
// no-op for <2 batches, prints recipe for ≥2. Iter15 follow-up:
// the exit-on-Execute-error path now also calls this helper so a
// user who hits an error mid-loop still sees how to undo what
// already ran.
func TestPrintAccumulatedUndoHint(t *testing.T) {
	for _, tc := range []struct {
		name         string
		batches      []string
		wantContains []string
		wantNoOutput bool
	}{
		{
			name:         "no batches",
			batches:      nil,
			wantNoOutput: true,
		},
		{
			name:         "single batch",
			batches:      []string{"dedup-1"},
			wantNoOutput: true,
		},
		{
			name:    "two batches",
			batches: []string{"dedup-a", "dedup-b"},
			wantContains: []string{
				"To undo all of the above",
				"--undo dedup-a",
				"--undo dedup-b",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			done := captureStdout(t)
			printAccumulatedUndoHint(tc.batches)
			out := done()
			if tc.wantNoOutput {
				assert.Empty(t, out, "expected no output")
				return
			}
			for _, want := range tc.wantContains {
				assert.Contains(t, out, want, "output missing %q", want)
			}
		})
	}
}
