package store_test

import (
	"context"
	"fmt"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/stacktest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Exercise both readers with the same ledger. The replay reader returns unknown
// errors too; only the statistics reader decides whether the latest error is MIME.
func TestSyncItemSelectionConsumers(t *testing.T) {
	f := storetest.New(t)
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	run := f.StartSync()
	otherRun, err := f.Store.StartSyncContext(t.Context(), other.ID, "full")
	require.NoError(t, err)
	type outcome struct{ phase, status, kind string }
	mime := outcome{"ingest", "error", "attachment_error"}
	resolved := outcome{"fetch", "resolved", "acquired"}
	for _, tc := range []struct {
		name      string
		outcomes  []outcome
		other     *outcome
		wantKind  string
		wantCount int
	}{
		{"mime", []outcome{mime}, nil, "attachment_error", 4},
		{"images", []outcome{{"ingest", "error", "remote_image_error"}}, nil, "remote_image_error", 1},
		{"mime-and-images", []outcome{{"ingest", "error", "attachment_remote_image_error"}}, nil, "attachment_remote_image_error", 4},
		{"mime-disk-full", []outcome{{"ingest", "error", "attachment_error:disk_full"}}, nil, "attachment_error:disk_full", 4},
		{"mime-and-images-permission", []outcome{{"ingest", "error", "attachment_remote_image_error:attachment_permission"}}, nil, "attachment_remote_image_error:attachment_permission", 4},
		{"resolved", []outcome{mime, resolved}, nil, "", 1},
		{"reopened", []outcome{mime, resolved, mime}, nil, "attachment_error", 4},
		{"unknown", []outcome{mime, {"ingest", "error", "future_error"}}, nil, "future_error", 1},
		{"skipped", []outcome{mime, {"fetch", "skipped", "gmail_not_found"}}, nil, "", 1},
		{"success", []outcome{mime, {"ingest", "success", "attachment_error"}}, nil, "", 1},
		{"delete-ignored", []outcome{mime, {"delete", "resolved", "acquired"}}, nil, "attachment_error", 4},
		{"fetch-error", []outcome{{"fetch", "error", "fetch_error"}}, nil, "fetch_error", 1},
		{"other-source-resolution", []outcome{mime}, &resolved, "attachment_error", 4},
		{"other-source-error", nil, &mime, "", 1},
		{"no-debt", nil, nil, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			id := f.NewMessage().WithSourceMessageID(tc.name).WithAttachmentCount(3).Create(t, f.Store)
			for attempt, item := range tc.outcomes {
				require.NoError(f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
					SyncRunID: run, SourceMessageID: tc.name, Phase: item.phase, Status: item.status, ErrorKind: item.kind,
				}))
				// Latest means item ID, even when event timestamps go backwards.
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sync_run_items
					SET created_at = ? WHERE id = (SELECT MAX(id) FROM sync_run_items)`),
					time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(attempt)*time.Hour))
				require.NoError(err)
			}
			if tc.other != nil {
				require.NoError(f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
					SyncRunID: otherRun, SourceMessageID: tc.name, Phase: tc.other.phase, Status: tc.other.status, ErrorKind: tc.other.kind,
				}))
			}
			items, err := f.Store.ListUnresolvedSyncItemErrors(t.Context(), f.Source.ID)
			require.NoError(err)
			var selected []store.SyncRunItem
			for _, item := range items {
				if item.SourceMessageID == tc.name {
					selected = append(selected, item)
				}
			}
			if tc.wantKind == "" {
				assert.Empty(selected)
			} else {
				require.Len(selected, 1)
				assert.Equal(tc.wantKind, selected[0].ErrorKind)
			}
			// A second upsert reuses the occurrence. Neither path may add it twice.
			for range 2 {
				require.NoError(f.Store.UpsertRemoteImageAttachment(t.Context(), id, store.AttachmentWrite{
					SourcePartKey: "remote-image:example", StoragePath: "aa/image", Size: 10,
				}))
				require.NoError(f.Store.RecomputeRemoteImageAttachmentStatsContext(t.Context(), id))
				assertSelectionAttachmentCount(t, f.Store, id, tc.wantCount)
			}
		})
	}
}

func TestSyncItemSelectionCompletedBoundary(t *testing.T) {
	assert, require := assert.New(t), require.New(t)

	f := storetest.New(t)
	other, err := f.Store.GetOrCreateSource("gmail", "boundary@example.test")
	require.NoError(err)
	var runs, messages []int64
	for i, typ := range []string{"full", "incremental", "incremental", "incremental", "full", "incremental"} {
		run, err := f.Store.StartSyncContext(t.Context(), f.Source.ID, typ)
		require.NoError(err)
		name := fmt.Sprintf("boundary-%d", i)
		messages = append(messages, f.NewMessage().WithSourceMessageID(name).WithAttachmentCount(3).Create(t, f.Store))
		require.NoError(f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
			SyncRunID: run, SourceMessageID: name, Phase: "ingest", Status: "error", ErrorKind: "attachment_error",
		}))
		require.NoError(f.Store.CompleteSyncContext(t.Context(), run, "1000"))
		runs = append(runs, run)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sync_runs SET status = 'failed' WHERE id = ?`), runs[5])
	require.NoError(err)
	otherRun, err := f.Store.StartSyncContext(t.Context(), other.ID, "incremental")
	require.NoError(err)
	require.NoError(f.Store.CompleteSyncContext(t.Context(), otherRun, "2000"))
	const boundary = 3
	items, err := f.Store.ListUnresolvedSyncItemErrors(t.Context(), f.Source.ID)
	require.NoError(err)
	var want []int64
	var got []int64
	for i := boundary; i < len(runs); i++ {
		want = append(want, runs[i])
	}
	for _, item := range items {
		got = append(got, item.SyncRunID)
	}
	assert.Equal(want, got)
	for i, id := range messages {
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET attachment_count = 3, has_attachments = TRUE WHERE id = ?`), id)
		require.NoError(err)
		require.NoError(f.Store.RecomputeRemoteImageAttachmentStatsContext(t.Context(), id))
		count := 0
		if i >= boundary {
			count = 3
		}
		assertSelectionAttachmentCount(t, f.Store, id, count)
	}
}

func assertSelectionAttachmentCount(t *testing.T, st *store.Store, id int64, want int) {
	t.Helper()
	var count int
	var has bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT attachment_count, has_attachments FROM messages WHERE id = ?`), id).Scan(&count, &has))
	assert.Equal(t, want, count)
	assert.Equal(t, want > 0, has)
}

func TestSyncItemSelectionCancellation(t *testing.T) {
	require := require.New(t)

	f := storetest.New(t)
	id := f.NewMessage().WithAttachmentCount(3).Create(t, f.Store)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.Store.ListUnresolvedSyncItemErrors(ctx, f.Source.ID)
	require.ErrorIs(err, context.Canceled)
	require.ErrorIs(f.Store.RecomputeRemoteImageAttachmentStatsContext(ctx, id), context.Canceled)
	assertSelectionAttachmentCount(t, f.Store, id, 3)
}

func TestSyncItemSelectionWaitsForMessageLock(t *testing.T) {
	for _, action := range []string{"resolve", "reopen", "cancel"} {
		t.Run(action, func(t *testing.T) {
			require := require.New(t)
			f := storetest.New(t)
			if !f.Store.IsPostgreSQL() {
				t.Skip("PostgreSQL row lock; SQLite serializes writes without SELECT FOR UPDATE")
			}
			id := f.NewMessage().WithSourceMessageID("locked").WithAttachmentCount(3).Create(t, f.Store)
			run := f.StartSync()
			status := "error"
			if action == "reopen" {
				status = "resolved"
			}
			require.NoError(f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
				SyncRunID: run, SourceMessageID: "locked", Phase: "ingest", Status: status, ErrorKind: "attachment_error",
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
			require.NoError(err)
			defer func() { _ = blocker.Rollback() }()
			var locked, pid int64
			require.NoError(blocker.QueryRowContext(ctx, `SELECT id, pg_backend_pid() FROM messages WHERE id = $1 FOR UPDATE`, id).Scan(&locked, &pid))
			done := make(chan error, 1)
			wait := func() error {
				t.Helper()
				select {
				case err := <-done:
					return err
				case <-time.After(5 * time.Second):
					stacktest.Dump(t)
					require.FailNow("statistics reader did not finish")
					return nil
				}
			}
			go func() { done <- f.Store.RecomputeRemoteImageAttachmentStatsContext(ctx, id) }()
			require.Eventually(func() bool {
				var waiting bool
				err := f.Store.DB().QueryRowContext(ctx, `SELECT EXISTS (
					SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
					AND $1 = ANY(pg_blocking_pids(pid))
					AND query LIKE '%source_message_id FROM messages%FOR UPDATE%')`, pid).Scan(&waiting)
				return err == nil && waiting
			}, 5*time.Second, 10*time.Millisecond, "statistics reader must wait at the message row")
			if action == "cancel" {
				cancel()
				require.ErrorIs(wait(), context.Canceled)
				require.NoError(blocker.Rollback())
				assertSelectionAttachmentCount(t, f.Store, id, 3)
				return
			}
			status = "resolved"
			want := 0
			if action == "reopen" {
				status, want = "error", 3
			}
			// Publish the outcome with the lock held. The waiting reader must
			// base its decision on the committed outcome after acquiring the lock.
			_, err = blocker.ExecContext(ctx, `INSERT INTO sync_run_items
				(sync_run_id, source_message_id, phase, status, error_kind, error_message, created_at)
				VALUES ($1, 'locked', 'ingest', $2, 'attachment_error', '', CURRENT_TIMESTAMP)`, run, status)
			require.NoError(err)
			require.NoError(blocker.Commit())
			require.NoError(wait())
			assertSelectionAttachmentCount(t, f.Store, id, want)
		})
	}
}

func TestSummarizeUnresolvedItems(t *testing.T) {
	f := storetest.New(t)
	run := f.StartSync()
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "/mail/two.eml", Phase: "fetch", Status: "error", ErrorKind: "directory_read_error"},
		{SourceMessageID: "/mail/three.eml", Phase: "fetch", Status: "error", ErrorKind: "directory_read_error"},
		{SourceMessageID: "/mail/four.eml", Phase: "fetch", Status: "error", ErrorKind: "directory_read_error"},
		{SourceMessageID: "mbox:1", Phase: "fetch", Status: "error", ErrorKind: "mbox_read", ErrorMessage: "mbox-location:/mail/export.mbox, message 1"},
		{SourceMessageID: "gone", Phase: "fetch", Status: "error", ErrorKind: "fetch_error"},
		{SourceMessageID: "gone", Phase: "fetch", Status: "skipped", ErrorKind: "gmail_not_found"},
		{SourceMessageID: "recovered", Phase: "ingest", Status: "error", ErrorKind: "ingest_error"},
		{SourceMessageID: "recovered", Phase: "ingest", Status: "resolved"},
		{SourceMessageID: "(unknown)", Phase: "fetch", Status: "error", ErrorKind: "fetch_error"},
		{SourceMessageID: "(unknown)", Phase: "fetch", Status: "error", ErrorKind: "fetch_error"},
		{SourceMessageID: "deleted", Phase: "delete", Status: "error", ErrorKind: "delete_error"},
		{SourceMessageID: "image", Phase: "ingest", Status: "error", ErrorKind: "remote_image_error:image_archiving_disabled"},
		{SourceMessageID: "many-images", Phase: "ingest", Status: "error", ErrorKind: "remote_image_error", ErrorMessage: "archive remote images: remote image count exceeds limit"},
		{SourceMessageID: "large-image", Phase: "ingest", Status: "error", ErrorKind: "remote_image_error", ErrorMessage: "archive remote images: Remote image exceeds the proxy size limit"},
		{SourceMessageID: "large-image-and-attachment", Phase: "ingest", Status: "error", ErrorKind: "attachment_remote_image_error", ErrorMessage: "archive remote images: Remote image exceeds the proxy size limit\nRemote content is not a permitted image type\nRemote image host returned status 503"},
		{SourceMessageID: "other-image", Phase: "ingest", Status: "error", ErrorKind: "remote_image_error", ErrorMessage: "archive remote images: fetch failed"},
		{SourceMessageID: "svg-image", Phase: "ingest", Status: "error", ErrorKind: "remote_image_error", ErrorMessage: "archive remote images: Remote content is not a permitted image type\nRemote image host returned status 503"},
		{SourceMessageID: "svg-only", Phase: "ingest", Status: "error", ErrorKind: "attachment_remote_image_error", ErrorMessage: "attachment write failed\narchive remote images: Remote content is not a permitted image type"},
		{SourceMessageID: "Work|42", Phase: "fetch", Status: "error", ErrorKind: "label_fetch_error:imap_access_denied"},
		{SourceMessageID: "readonly", Phase: "ingest", Status: "error", ErrorKind: store.SyncItemErrorKind("attachment_error", fmt.Errorf("save attachment: %w", syscall.EROFS))},
	} {
		item.SyncRunID = run
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}
	require.NoError(t, f.Store.FailSync(run, "failed"))
	run = f.StartSync()
	require.NoError(t, f.Store.RecordSyncRunItem(store.SyncRunItem{SyncRunID: run, SourceMessageID: "deleted", Phase: "delete", Status: "error", ErrorKind: "delete_error"}))
	groups, err := f.Store.SummarizeUnresolvedItems(t.Context(), f.Source.ID, false)
	require.NoError(t, err)
	byCause := map[string]store.UnresolvedItemGroup{}
	for _, group := range groups {
		byCause[group.Cause] = group
	}
	assert.Equal(t, []int64{4, 2, 1, 2, 0}, []int64{byCause["unreadable"].Count, byCause["download_failed"].Count, byCause["remote_image_size_limit"].Count, byCause["remote_image_unsupported_mixed"].Count, int64(len(byCause["remote_image_size_limit"].Examples))})
	assert.Equal(t, []string{"/mail/export.mbox, message 1", "/mail/four.eml", "/mail/three.eml"}, byCause["unreadable"].Examples)
	for _, cause := range []string{"delete_failed", "image_archiving_disabled", "remote_image_limit", "remote_image_unsupported", "attachments", "attachment_permission"} {
		assert.Equal(t, int64(1), byCause[cause].Count, cause)
	}
	assert.Equal(t, []string{"Work"}, byCause["imap_access_denied"].Examples)
	has, err := f.Store.HasUnresolvedSyncItems(t.Context(), f.Source.ID, run, false)
	require.NoError(t, err)
	assert.True(t, has)
	groups, err = f.Store.SummarizeUnresolvedItems(t.Context(), f.Source.ID, true)
	require.NoError(t, err)
	assert.Empty(t, groups)
	require.NoError(t, f.Store.CompleteSync(run, ""))
	run = f.StartSync()
	require.NoError(t, f.Store.RecordSyncRunItem(store.SyncRunItem{SyncRunID: run, SourceMessageID: "purged", Phase: "fetch", Status: "skipped", ErrorKind: "label_fetch_error"}))
	require.NoError(t, f.Store.UpdateSyncCheckpoint(run, &store.Checkpoint{ErrorsCount: 1}))
	has, err = f.Store.HasUnresolvedSyncItems(t.Context(), f.Source.ID, run, false)
	require.NoError(t, err)
	assert.False(t, has)
}

func TestSummarizePSTImportWarnings(t *testing.T) {
	f := storetest.New(t)
	run, err := f.Store.StartSync(f.Source.ID, "import-pst")
	require.NoError(t, err)
	require.NoError(t, f.Store.UpdateSyncCheckpoint(run, &store.Checkpoint{PageToken: `{"file":"/exports/mail.pst"}`}))
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "message#attachment", Phase: "ingest", Status: "error", ErrorKind: "pst_attachment_budget", ErrorMessage: `Message "Hello" in Inbox: attachment "photo.jpg" (129 MiB) left out (attachment budget exhausted)`},
		{SourceMessageID: "message#read", Phase: "ingest", Status: "error", ErrorKind: "pst_attachment_unreadable", ErrorMessage: `Message "Hello" in Inbox: attachment "file.txt" could not be read`},
		{SourceMessageID: "pst-folder-archive-fingerprint-Inbox/2026-Work", Phase: "ingest", Status: "error", ErrorKind: "pst_subfolders_unreadable", ErrorMessage: `Folder "Inbox/2026-Work": its subfolders couldn't be read, so no folders under it were imported: damaged table`},
		{SourceMessageID: "pst-folder-messages-archive-fingerprint-Inbox/Old-Mail", Phase: "ingest", Status: "error", ErrorKind: "pst_messages_unreadable", ErrorMessage: `Folder "Inbox/Old-Mail": messages could not be read: damaged messages`},
		{SourceMessageID: "large", Phase: "ingest", Status: "error", ErrorKind: "pst_message_oversized", ErrorMessage: `Message "Large" in Inbox: size exceeds the limit`},
	} {
		item.SyncRunID = run
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}
	groups, err := f.Store.SummarizeUnresolvedItems(t.Context(), f.Source.ID, true)
	require.NoError(t, err)
	require.Len(t, groups, 4)
	for _, group := range groups {
		assert.Contains(t, []string{"pst_attachment_budget", "pst_attachments", "pst_folder", "too_large"}, group.Cause)
		assert.Equal(t, "import-pst", group.Retry)
		assert.Equal(t, "/exports/mail.pst", group.RetryPath)
		if group.Cause == "pst_folder" {
			assert.Equal(t, int64(2), group.Count)
			assert.ElementsMatch(t, []string{`Folder "Inbox/2026-Work": its subfolders couldn't be read, so no folders under it were imported: damaged table`, `Folder "Inbox/Old-Mail": messages could not be read: damaged messages`}, group.Examples)
		} else {
			assert.Equal(t, int64(1), group.Count)
			switch group.Cause {
			case "pst_attachment_budget":
				assert.Equal(t, []string{`Message "Hello" in Inbox: attachment "photo.jpg" (129 MiB) left out (attachment budget exhausted)`}, group.Examples)
			case "pst_attachments":
				assert.Equal(t, []string{`Message "Hello" in Inbox: attachment "file.txt" could not be read`}, group.Examples)
			default:
				assert.Equal(t, []string{`Message "Large" in Inbox: size exceeds the limit`}, group.Examples)
			}
		}
	}
}

func TestPSTWarningRetainsRetryPathAfterLaterImports(t *testing.T) {
	f := storetest.New(t)
	start := func(path string) int64 {
		run, err := f.Store.StartSync(f.Source.ID, "import-pst")
		require.NoError(t, err)
		require.NoError(t, f.Store.UpdateSyncCheckpoint(run, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q}`, path)}))
		return run
	}
	first := start("/exports/first.pst")
	require.NoError(t, f.Store.RecordSyncRunItem(store.SyncRunItem{SyncRunID: first, SourceMessageID: "missing", Phase: "ingest", Status: "error", ErrorKind: "pst_message_oversized", ErrorMessage: `Message "Large" in Inbox: too large`}))
	require.NoError(t, f.Store.CompleteSync(first, ""))
	second := start("/exports/second.pst")
	require.NoError(t, f.Store.CompleteSync(second, ""))
	third := start("/exports/third.pst")
	require.NoError(t, f.Store.CompleteSync(third, ""))
	groups, err := f.Store.SummarizeUnresolvedItems(t.Context(), f.Source.ID, true)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	assert.Equal(t, "/exports/first.pst", groups[0].RetryPath)
	assert.Equal(t, []string{`Message "Large" in Inbox: too large`}, groups[0].Examples)
}
