package importer

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMaildirReportsFileFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	large := filepath.Join(root, "new", "large")
	bad := filepath.Join(root, "new", "bad")
	good := filepath.Join(root, "new", "good")
	require.NoError(t, os.WriteFile(large, make([]byte, 201), 0600))
	require.NoError(t, os.WriteFile(bad, []byte("Subject: bad\r\n\r\nbody"), 0600))
	require.NoError(t, os.WriteFile(good, []byte("Subject: good\r\n\r\nbody"), 0600))
	opts := MaildirImportOptions{Identifier: "user@example.com", MaxMessageBytes: 200, IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if string(raw) == "Subject: bad\r\n\r\nbody" {
			return errors.New("ingest failed")
		}
		return IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
	}}
	result, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.MessagesAdded)
	assert.True(t, result.HardErrors)
	assert.Equal(t, int64(2), result.Errors)
	assert.ElementsMatch(t, []string{large + ": message exceeds 200-byte limit", bad + ": ingest failed"}, result.Failures)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), result.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	phases := map[string]string{}
	kinds := map[string]string{}
	for _, item := range items {
		phases[item.SourceMessageID] = item.Phase
		kinds[item.SourceMessageID] = item.ErrorKind
	}
	assert.Equal(t, map[string]string{large: "fetch", bad: "ingest"}, phases)
	assert.Equal(t, map[string]string{large: "directory_read_error", bad: "directory_ingest_error"}, kinds)
}

func TestImportEMLReturnsFailuresOnError(t *testing.T) {
	t.Run("canceled", func(t *testing.T) {
		st, root := openTestStore(t)
		mailbox := filepath.Join(root, "Inbox.mailbox")
		require.NoError(t, os.MkdirAll(mailbox, 0700))
		failed := filepath.Join(mailbox, "a.eml")
		require.NoError(t, os.WriteFile(failed, make([]byte, 201), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(mailbox, "b.eml"), []byte("Subject: test\r\n\r\nbody"), 0600))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 200, IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
			cancel()
			return ctx.Err()
		}}
		result, err := ImportEMLDir(ctx, st, root, opts)
		require.ErrorIs(t, err, context.Canceled)
		require.NotNil(t, result)
		assert.Equal(t, []string{failed + ": message exceeds 200-byte limit"}, result.Failures)
		items, err := st.ListUnresolvedSyncItemErrors(t.Context(), result.SourceID)
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.Equal(t, failed, items[0].SourceMessageID)
	})
	t.Run("fatal", func(t *testing.T) {
		st, root := openTestStore(t)
		message := filepath.Join(root, "A.mailbox", "one.eml")
		require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
		require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
		require.NoError(t, os.MkdirAll(filepath.Join(root, "B.mailbox"), 0700))
		require.NoError(t, os.WriteFile(filepath.Join(root, "B.mailbox", "two.eml"), []byte("Subject: test\r\n\r\nbody"), 0600))
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_b BEFORE INSERT ON labels WHEN NEW.name = 'B' BEGIN SELECT RAISE(FAIL, 'label rejected'); END`)
		require.NoError(t, err)
		result, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1})
		require.ErrorContains(t, err, "label rejected")
		require.NotNil(t, result)
		assert.Equal(t, int64(1), result.Errors)
		assert.Contains(t, result.Failures, message+": message exceeds 1-byte limit")
	})
}

func TestImportEMLResolvesFileFailure(t *testing.T) {
	st, root := openTestStore(t)
	message := filepath.Join(root, "A.mailbox", "one.eml")
	require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
	require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.True(t, first.HardErrors)
	opts.MaxMessageBytes = 200
	_, err = ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	latest, err := st.GetLatestSync(first.SourceID)
	require.NoError(t, err)
	assert.Zero(t, latest.ErrorsCount)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportRestoresCheckpointFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require privileges on Windows")
	}
	st, root := openTestStore(t)
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0700))
	message := filepath.Join(mailbox, "failed.eml")
	good := filepath.Join(mailbox, "good.eml")
	require.NoError(t, os.WriteFile(good, []byte("Subject: test\r\n\r\nbody"), 0600))
	require.NoError(t, os.Symlink(good, message))
	source, err := st.GetOrCreateSource("eml", "user@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "import-eml")
	require.NoError(t, err)
	cursor, err := json.Marshal(emlCheckpoint{RootDir: root, FailedFiles: map[string]bool{message: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(run, &store.Checkpoint{PageToken: string(cursor), ErrorsCount: 1}))
	require.NoError(t, st.FailSync(run, "interrupted"))
	opts := EMLImportOptions{Identifier: "user@example.com"}
	for range 2 {
		result, err := ImportEMLDir(t.Context(), st, root, opts)
		require.NoError(t, err)
		assert.True(t, result.HardErrors)
		assert.Contains(t, result.Failures, message+": import failed before retry")
	}
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, message, items[0].SourceMessageID)
	require.NoError(t, os.Remove(message))
	require.NoError(t, os.WriteFile(message, []byte("Subject: fixed\r\n\r\nbody"), 0600))
	result, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.False(t, result.HardErrors)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportMissingFileKeepsFailureWhenScanCannotClearIt(t *testing.T) {
	for _, scenario := range []string{"canceled", "other root", "symlink"} {
		t.Run(scenario, func(t *testing.T) {
			if scenario == "symlink" && runtime.GOOS == "windows" {
				t.Skip("symlinks require privileges on Windows")
			}
			st := testutil.NewTestStore(t)
			root := filepath.Join(t.TempDir(), "mail")
			message := filepath.Join(root, "A.mailbox", "failed.eml")
			other := filepath.Join(root, "B.mailbox", "other.eml")
			require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			require.NoError(t, os.MkdirAll(filepath.Dir(other), 0700))
			raw := []byte("Subject: test\r\n\r\nbody")
			require.NoError(t, os.WriteFile(message, raw, 0600))
			opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
			first, err := ImportEMLDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.NoError(t, os.Remove(message))
			require.NoError(t, os.WriteFile(other, raw, 0600))
			opts.MaxMessageBytes = 200
			ctx := t.Context()
			switch scenario {
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			case "other root":
				root = filepath.Join(t.TempDir(), "other")
				require.NoError(t, os.MkdirAll(filepath.Join(root, "A.mailbox"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(root, "A.mailbox", "failed.eml"), raw, 0600))
				opts.NoResume = true
			case "symlink":
				require.NoError(t, os.Symlink(other, message))
			}
			result, err := ImportEMLDir(ctx, st, root, opts)
			switch scenario {
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
			default:
				require.NoError(t, err)
				if scenario == "other root" {
					assert.Zero(t, result.Errors)
					latest, err := st.GetLatestSync(first.SourceID)
					require.NoError(t, err)
					assert.Zero(t, latest.ErrorsCount)
					assert.Equal(t, "completed", latest.Status)
				} else {
					assert.True(t, result.HardErrors)
					assert.Equal(t, []string{message + ": message exceeds 1-byte limit"}, result.Failures)
				}
			}
			items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, message, items[0].SourceMessageID)
		})
	}
}

func TestImportResolvesFailuresAcrossProviderSync(t *testing.T) {
	for _, action := range []string{"repair", "remove"} {
		t.Run(action, func(t *testing.T) {
			st, root := openTestStore(t)
			message := filepath.Join(root, "Inbox.mailbox", "failed.eml")
			require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
			opts := EMLImportOptions{Identifier: "user@example.com", SourceType: "gmail", MaxMessageBytes: 1}
			first, err := ImportEMLDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.True(t, first.HardErrors)
			run, err := st.StartSync(first.SourceID, "incremental")
			require.NoError(t, err)
			require.NoError(t, st.CompleteSync(run, ""))
			if action == "remove" {
				require.NoError(t, os.Remove(message))
				require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(message), "other.eml"), []byte("Subject: other\r\n\r\nbody"), 0600))
			}
			opts.MaxMessageBytes = 200
			result, err := ImportEMLDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.False(t, result.HardErrors)
			total, _, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100, false)
			require.NoError(t, err)
			assert.Zero(t, total)
		})
	}
}

func TestImportEmptyRootClearsItsFailuresAfterOtherImport(t *testing.T) {
	st, root := openTestStore(t)
	message := filepath.Join(root, "Inbox.mailbox", "failed.eml")
	require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
	require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.True(t, first.HardErrors)
	other := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(other, "Inbox.mailbox"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(other, "Inbox.mailbox", "good.eml"), []byte("Subject: good\r\n\r\nbody"), 0600))
	opts.NoResume, opts.MaxMessageBytes = true, 200
	_, err = ImportEMLDir(t.Context(), st, other, opts)
	require.NoError(t, err)
	require.NoError(t, os.Remove(message))
	opts.NoResume = false
	result, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.False(t, result.HardErrors)
	items, err := st.ListUnresolvedDirectoryItemErrors(t.Context(), first.SourceID, "import-eml")
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestImportSummaryExcludesOtherDirectoryFormat(t *testing.T) {
	for _, failedFormat := range []string{"eml", "maildir"} {
		t.Run(failedFormat, func(t *testing.T) {
			st, root := openTestStore(t)
			emlPath := filepath.Join(root, "Inbox.mailbox", "failed.eml")
			maildir := filepath.Join(root, "maildir")
			email.Maildir(t, maildir)
			maildirPath := filepath.Join(maildir, "new", "message")
			require.NoError(t, os.MkdirAll(filepath.Dir(emlPath), 0700))
			large := make([]byte, 201)
			good := []byte("Subject: test\r\n\r\nbody")
			if failedFormat == "eml" {
				require.NoError(t, os.WriteFile(emlPath, large, 0600))
				require.NoError(t, os.WriteFile(maildirPath, good, 0600))
			} else {
				require.NoError(t, os.WriteFile(emlPath, good, 0600))
				require.NoError(t, os.WriteFile(maildirPath, large, 0600))
			}
			opts := EMLImportOptions{Identifier: "user@example.com", SourceType: "apple-mail", MaxMessageBytes: 200}
			failedImport, successfulImport := ImportEMLDir, ImportMaildir
			if failedFormat == "maildir" {
				failedImport, successfulImport = ImportMaildir, ImportEMLDir
			}
			first, err := failedImport(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.True(t, first.HardErrors)
			second, err := successfulImport(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.False(t, second.HardErrors)
			assert.Zero(t, second.Errors)
			assert.Empty(t, second.Failures)
			total, items, err := st.ListUnresolvedSyncItems(t.Context(), first.SourceID, 0, 100, true)
			require.NoError(t, err)
			assert.Equal(t, int64(1), total)
			require.Len(t, items, 1)
			if failedFormat == "eml" {
				assert.Equal(t, emlPath, items[0].SourceMessageID)
			} else {
				assert.Equal(t, maildirPath, items[0].SourceMessageID)
			}
		})
	}
}
