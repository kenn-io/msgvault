package dedupcmd

import (
	"bytes"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

func TestPlanCLIDeduplicateRequiresConfirmationForDerivableBackfill(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()

	readyID := f.CreateMessage("ready-metadata")
	require.NoError(f.Store.UpsertMessageRaw(readyID, []byte(
		"Message-ID: <ready-metadata@example.test>\r\n\r\nBody")))
	failedID := f.CreateMessage("malformed-metadata")
	require.NoError(f.Store.UpsertMessageRaw(failedID, []byte(
		"From: sender@example.test\r\nSubject: no identifier\r\n\r\nBody")))

	plan, err := Plan(t.Context(), f.Store, cfg, slog.New(slog.DiscardHandler), api.CLIDeduplicatePlanRequest{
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
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()

	messageID := f.CreateMessage("malformed-only")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"From: sender@example.test\r\nSubject: no identifier\r\n\r\nBody")))

	plan, err := Plan(t.Context(), f.Store, cfg, slog.New(slog.DiscardHandler), api.CLIDeduplicatePlanRequest{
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
	var output bytes.Buffer
	printDedupSummary(&output, &dedup.ExecutionSummary{
		BatchID:             "metadata-only-batch",
		RFC822IDsBackfilled: 2,
		RawMIMEBackfilled:   3,
	})
	out := output.String()

	assert.Contains(out, "RFC822 Message-IDs derived: 2")
	assert.Contains(out, "Raw MIME backfilled: 3", "raw MIME remains a separate metric")
	assert.NotContains(out, "Batch ID:", "metadata-only execution creates no dedup batch")
	assert.NotContains(out, "To undo:", "metadata-only execution has no reversible dedup batch")
}

func TestDeduplicateSingleAndMultiSourceBackfillOnlyOmitUndo(t *testing.T) {
	t.Run("dry run stays read-only without prompting", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		opts := Options{}
		f := storetest.New(t)
		messageID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"dry-run-metadata", "dry-run-metadata@example.test")
		cfgScoped := dedup.Config{
			DryRun:           true,
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		cmd.SetIn(strings.NewReader("y\n"))

		var output bytes.Buffer
		err := opts.runOnce(cmd, &output, f.Store, nil, cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := output.String()

		require.NoError(err)
		assert.Empty(clitest.StoredRFC822ID(t, f.Store, messageID))
		assert.Contains(out, "Dry run complete. No changes made.")
		assert.NotContains(out, "Proceed with deduplication")
		assert.NotContains(out, "RFC822 Message-IDs derived:")
	})

	t.Run("single source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		opts := Options{yes: true, noBackup: true}
		f := storetest.New(t)
		messageID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"single-metadata", "single-metadata@example.test")
		cfgScoped := dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			Account:          f.Source.Identifier,
		}
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		var output bytes.Buffer
		err := opts.runOnce(cmd, &output, f.Store, nil, cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := output.String()

		require.NoError(err)
		assert.Equal("single-metadata@example.test", clitest.StoredRFC822ID(t, f.Store, messageID))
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
		opts := Options{yes: true, noBackup: true}
		f := storetest.New(t)
		firstID := clitest.CreatePendingRFC822Message(t, f.Store, f.Source.ID, f.ConvID,
			"first-metadata", "first-metadata@example.test")
		secondSource, err := f.Store.GetOrCreateSource("mbox", "backup@example.test")
		require.NoError(err)
		secondConversation, err := f.Store.EnsureConversation(t.Context(), secondSource.ID, "second-thread", "Second")
		require.NoError(err)
		secondID := clitest.CreatePendingRFC822Message(t, f.Store, secondSource.ID, secondConversation,
			"second-metadata", "second-metadata@example.test")
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		var output bytes.Buffer
		err = opts.runPerSource(cmd, &output, f.Store, nil, dedup.Config{}, slog.New(slog.DiscardHandler))
		out := output.String()

		require.NoError(err)
		assert.Equal("first-metadata@example.test", clitest.StoredRFC822ID(t, f.Store, firstID))
		assert.Equal("second-metadata@example.test", clitest.StoredRFC822ID(t, f.Store, secondID))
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
		opts := Options{yes: true, noBackup: true}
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
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		var output bytes.Buffer
		err = opts.runOnce(cmd, &output, f.Store, nil, cfgScoped,
			dedup.NewEngine(f.Store, cfgScoped, nil),
		)
		out := output.String()

		require.NoError(err)
		assert.Contains(out, "Merging duplicates...")
		assert.NotContains(out, "Deriving RFC822 Message-IDs...")
		assert.Contains(out, "Batch ID:")
		assert.Contains(out, "Groups merged:       1")
	})

	t.Run("per source", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		opts := Options{yes: true, noBackup: true}
		f := storetest.New(t)
		messageIDs := f.CreateMessages(2)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`),
			"per-source-merge@example.test", messageIDs[0], messageIDs[1])
		require.NoError(err)
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())

		var output bytes.Buffer
		err = opts.runPerSource(cmd, &output, f.Store, nil, dedup.Config{}, slog.New(slog.DiscardHandler))
		out := output.String()

		require.NoError(err)
		assert.Contains(out, "Merging duplicates...")
		assert.NotContains(out, "Deriving RFC822 Message-IDs...")
		assert.Contains(out, "Batch ID:")
		assert.Contains(out, "Groups merged:       1")
	})
}

func TestDeduplicatePromptRetainsUndoGuidanceForDuplicateMerge(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	opts := Options{noBackup: true}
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

	var output bytes.Buffer
	err = opts.runOnce(cmd, &output, f.Store, nil, cfgScoped, dedup.NewEngine(f.Store, cfgScoped, nil))
	out := output.String()

	require.NoError(err)
	assert.Contains(out, "Proceed with deduplication? This will hide 1 duplicates (reversible with --undo). [y/N]:")
	assert.NotContains(out, "Proceed with RFC822 Message-ID derivation?")
}

func TestDeduplicatePlanChangedOutputReportsCommitAndNoBatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	opts := Options{yes: true, noBackup: true}
	f := storetest.New(t)
	messageIDs := f.CreateMessages(2)
	const sharedID = "revealed-duplicate@example.test"
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), sharedID, messageIDs[0])
	require.NoError(err)
	require.NoError(f.Store.UpsertMessageRaw(messageIDs[1], []byte(
		"Message-ID: <"+sharedID+">\r\n\r\nRevealed duplicate")))
	cfgScoped := dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())

	var output bytes.Buffer
	err = opts.runOnce(cmd, &output, f.Store, nil, cfgScoped,
		dedup.NewEngine(f.Store, cfgScoped, nil),
	)
	out := output.String()

	require.Error(err)
	require.ErrorIs(err, dedup.ErrPlanChangedAfterRFC822Backfill)
	assert.Contains(err.Error(), "1 RFC822 Message-ID derivation was committed")
	assert.Contains(err.Error(), "no duplicate messages were hidden")
	assert.Contains(err.Error(), "no dedup batch was created")
	assert.Contains(err.Error(), "rerun deduplicate to review the updated plan")
	assert.NotContains(out, "Batch ID:")
	assert.Equal(sharedID, clitest.StoredRFC822ID(t, f.Store, messageIDs[1]), "derivation committed")
	var hidden int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id IN (?, ?) AND deleted_at IS NOT NULL`),
		messageIDs[0], messageIDs[1],
	).Scan(&hidden))
	assert.Zero(hidden, "plan fence hides no messages")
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
		"From: sender@example.test\r\nSubject: Different message\r\n\r\nSame body with a footer")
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

func TestResolveDeduplicateScopeNonEmailCollectionReturnsInvalidError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	calendarSource, err := f.Store.GetOrCreateSource("gcal", "calendar@example.com")
	require.NoError(err, "GetOrCreateSource calendar")
	_, err = f.Store.CreateCollectionContext(t.Context(), "calendars", "", []int64{calendarSource.ID})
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
			var output bytes.Buffer
			printAccumulatedUndoHint(&output, tc.batches)
			out := output.String()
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

func TestDeduplicateRunLocalSkipsDatabasePathWhenNoBackupNeeded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Data.DatabaseURL = "postgres://user:pass@localhost:5432/msgvault"

	ids := f.CreateMessages(2)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)`),
		"pg-dedup@example.test", ids[0], ids[1])
	require.NoError(err)

	runCmd := func(opts *Options) (string, error) {
		cmd := &cobra.Command{}
		cmd.SetContext(t.Context())
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		err := opts.RunLocal(cmd, f.Store, cfg, slog.New(slog.DiscardHandler))
		return out.String(), err
	}

	// Dry run must succeed on a non-file / PostgreSQL DSN without resolving a SQLite path.
	dryOut, err := runCmd(&Options{DryRun: true, account: f.Source.Identifier})
	require.NoError(err, dryOut)
	assert.Contains(dryOut, "Duplicate groups found: 1")
	assert.Contains(dryOut, "Dry run complete. No changes made.")

	// Backup enabled with duplicates must fail before hiding anything.
	backupOut, err := runCmd(&Options{yes: true, account: f.Source.Identifier})
	require.Error(err, backupOut)
	if f.Store.IsPostgreSQL() {
		assert.Contains(err.Error(), "pg_dump")
		assert.Contains(err.Error(), "--no-backup")
	} else {
		assert.Contains(err.Error(), "resolve database path")
	}
	var hidden int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE id IN (?, ?) AND deleted_at IS NOT NULL`),
		ids[0], ids[1]).Scan(&hidden))
	assert.Zero(hidden, "failed backup must not hide messages")

	// --no-backup --yes must succeed and merge the duplicate group.
	applyOut, err := runCmd(&Options{yes: true, noBackup: true, account: f.Source.Identifier})
	require.NoError(err, applyOut)
	assert.Contains(applyOut, "Groups merged:       1")

	var batchID string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT delete_batch_id FROM messages WHERE id IN (?, ?) AND deleted_at IS NOT NULL`),
		ids[0], ids[1]).Scan(&batchID))
	require.NotEmpty(batchID)

	// With no duplicates left, even without --no-backup, no backup is attempted.
	noopOut, err := runCmd(&Options{yes: true, account: f.Source.Identifier})
	require.NoError(err, noopOut)
	assert.Contains(noopOut, "No duplicates found.")

	// --undo must also succeed on a non-file / PostgreSQL DSN.
	undoOut, err := runCmd(&Options{undo: []string{batchID}})
	require.NoError(err, undoOut)
	assert.Contains(undoOut, "Restored 1 messages")
}
