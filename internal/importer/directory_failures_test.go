package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportEMLInvalidByteFilenameResume(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows filenames cannot contain invalid UTF-8")
	}
	st, root := openTestStore(t)
	mailbox := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(mailbox, 0700))
	filename := filepath.Join(mailbox, "bad\xff.eml")
	require.NoError(t, os.WriteFile(filename, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.True(t, first.HardErrors)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.True(t, utf8.ValidString(items[0].SourceMessageID))
	assert.Contains(t, items[0].SourceMessageID, `bad\xff.eml`)
	opts.MaxMessageBytes = 200
	resumed, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.True(t, resumed.WasResumed)
	assert.False(t, resumed.HardErrors)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	assert.Empty(t, items)
}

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
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), result.SourceID, "maildir")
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

func TestDirectoryReadFailureShowsPathOnce(t *testing.T) {
	st, root := openTestStore(t)
	filename := filepath.Join(root, "one.eml")
	layout := rawDirectoryLayout{
		sourceType: "eml",
		discover: func(string) ([]directoryMailbox, error) {
			return []directoryMailbox{{Path: root, Label: "Inbox", Files: []string{filename}}}, nil
		},
		read: func(string, int64) ([]byte, error) {
			return nil, &os.PathError{Op: "open", Path: filename, Err: os.ErrPermission}
		},
	}
	summary, err := importRawDirectory(t.Context(), st, root, EMLImportOptions{Identifier: "user@example.com"}, layout)
	require.NoError(t, err)
	assert.Equal(t, []string{filename + ": open: permission denied"}, summary.Failures)
}

func TestDirectoryFileKeyUsesLastMaildirFlagMarker(t *testing.T) {
	path := filepath.Join("mail", "cur", "one:2,part:2,S")
	assert.Equal(t, filepath.Join("mail", "one:2,part"), directoryFileKey("maildir", path))
}

func TestImportEMLPartialSummaryAfterFatalError(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, want string
	}{
		{"label", `CREATE TRIGGER reject_label BEFORE INSERT ON labels WHEN NEW.name = 'B' BEGIN SELECT RAISE(FAIL, 'label rejected'); END`, "label rejected"},
		{"ledger", `CREATE TRIGGER reject_item BEFORE INSERT ON sync_run_items BEGIN SELECT RAISE(FAIL, 'item rejected'); END`, "item rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, root := openTestStore(t)
			for _, name := range []string{"A", "B"} {
				dir := filepath.Join(root, name+".mailbox")
				require.NoError(t, os.MkdirAll(dir, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "message.eml"), []byte("Subject: test\r\n\r\nbody"), 0600))
			}
			_, err := st.DB().ExecContext(t.Context(), tc.trigger)
			require.NoError(t, err)
			summary, err := ImportEMLDir(t.Context(), st, root, EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1})
			require.ErrorContains(t, err, tc.want)
			require.NotNil(t, summary)
			assert.Equal(t, int64(1), summary.Errors)
			assert.True(t, summary.HardErrors)
			assert.Equal(t, []string{filepath.Join(root, "A.mailbox", "message.eml") + ": message exceeds 1-byte limit"}, summary.Failures)
		})
	}
}

func TestImportRecoveredRunIsIdempotent(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root := filepath.Join(t.TempDir(), "mail")
			message := filepath.Join(root, "Inbox.mailbox", "failed.eml")
			other := filepath.Join(root, "Inbox.mailbox", "other.eml")
			importDir := ImportEMLDir
			if format == "maildir" {
				email.Maildir(t, root)
				message = filepath.Join(root, "new", "failed")
				other = filepath.Join(root, "new", "other")
				importDir = ImportMaildir
			} else {
				require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			}
			raw := []byte("Subject: test\r\n\r\nbody")
			require.NoError(t, os.WriteFile(message, raw, 0600))
			opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
			first, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.True(t, first.HardErrors)
			require.NoError(t, os.Remove(message))
			require.NoError(t, os.WriteFile(other, raw, 0600))
			opts.NoResume, opts.MaxMessageBytes = true, 200
			_, err = importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			opts.NoResume = false
			require.NoError(t, os.WriteFile(message, raw, 0600))
			recovered, err := importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(2), recovered.MessagesSkipped)
			var before, after, messages int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&before))
			_, err = importDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&after))
			assert.Equal(t, before, after)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
			assert.Equal(t, 1, messages)
		})
	}
}

func TestImportEMLReconcilesEmptyAndMovedRoots(t *testing.T) {
	for _, scenario := range []string{"empty after other root", "moved root"} {
		t.Run(scenario, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			base := t.TempDir()
			root := filepath.Join(base, "A")
			message := filepath.Join(root, "Inbox.mailbox", "one.eml")
			require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			raw := []byte("Subject: test\r\n\r\nbody")
			require.NoError(t, os.WriteFile(message, raw, 0600))
			opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
			first, err := ImportEMLDir(t.Context(), st, root, opts)
			require.NoError(t, err)
			require.True(t, first.HardErrors)
			other := filepath.Join(base, "B")
			opts.NoResume, opts.MaxMessageBytes = true, 200
			if scenario == "moved root" {
				require.NoError(t, os.Rename(root, other))
			} else {
				require.NoError(t, os.Remove(message))
				require.NoError(t, os.MkdirAll(filepath.Join(other, "Inbox.mailbox"), 0700))
				require.NoError(t, os.WriteFile(filepath.Join(other, "Inbox.mailbox", "other.eml"), raw, 0600))
			}
			_, err = ImportEMLDir(t.Context(), st, other, opts)
			require.NoError(t, err)
			if scenario == "empty after other root" {
				_, err = ImportEMLDir(t.Context(), st, root, opts)
				require.NoError(t, err)
			}
			items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
			require.NoError(t, err)
			assert.Empty(t, items)
		})
	}
}

func TestImportMissingFileKeepsFailureWhenScanCannotClearIt(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		for _, scenario := range []string{"canceled", "fatal", "other root", "symlink"} {
			t.Run(format+"/"+scenario, func(t *testing.T) {
				if scenario == "symlink" && runtime.GOOS == "windows" {
					t.Skip("symlinks require privileges on Windows")
				}
				st := testutil.NewTestStore(t)
				root := filepath.Join(t.TempDir(), "mail")
				message := filepath.Join(root, "A.mailbox", "failed.eml")
				other := filepath.Join(root, "B.mailbox", "other.eml")
				importDir := ImportEMLDir
				if format == "maildir" {
					email.Maildir(t, root)
					message = filepath.Join(root, "new", "failed")
					other = filepath.Join(root, "B", "new", "other")
					importDir = ImportMaildir
				} else {
					require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
					require.NoError(t, os.MkdirAll(filepath.Dir(other), 0700))
				}
				raw := []byte("Subject: test\r\n\r\nbody")
				require.NoError(t, os.WriteFile(message, raw, 0600))
				opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
				first, err := importDir(t.Context(), st, root, opts)
				require.NoError(t, err)
				require.NoError(t, os.Remove(message))
				if format == "maildir" {
					email.Maildir(t, filepath.Join(root, "B"))
				}
				require.NoError(t, os.WriteFile(other, raw, 0600))
				opts.MaxMessageBytes = 200
				ctx := t.Context()
				switch scenario {
				case "canceled":
					var cancel context.CancelFunc
					ctx, cancel = context.WithCancel(ctx)
					cancel()
				case "fatal":
					_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER reject_b BEFORE INSERT ON labels WHEN NEW.name = 'B' BEGIN SELECT RAISE(FAIL, 'label rejected'); END`)
					require.NoError(t, err)
				case "other root":
					root = filepath.Join(t.TempDir(), "other")
					if format == "maildir" {
						email.Maildir(t, root)
					} else {
						require.NoError(t, os.MkdirAll(filepath.Join(root, "Inbox.mailbox"), 0700))
						require.NoError(t, os.WriteFile(filepath.Join(root, "Inbox.mailbox", "other.eml"), raw, 0600))
					}
					opts.NoResume = true
				case "symlink":
					require.NoError(t, os.Symlink(other, message))
				}
				result, err := importDir(ctx, st, root, opts)
				switch scenario {
				case "canceled":
					require.ErrorIs(t, err, context.Canceled)
				case "fatal":
					require.ErrorContains(t, err, "label rejected")
				default:
					require.NoError(t, err)
					if scenario == "other root" {
						assert.Zero(t, result.Errors)
					}
				}
				items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, format)
				require.NoError(t, err)
				require.Len(t, items, 1)
				assert.Equal(t, message, items[0].SourceMessageID)
			})
		}
	}
}

func TestImportMaildirRetryRenamedFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Maildir flags use colons in filenames")
	}
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	old := filepath.Join(root, "new", "one")
	require.NoError(t, os.WriteFile(old, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts := MaildirImportOptions{SourceType: "gmail", Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.Len(t, first.Failures, 1)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "directory_read_error", items[0].ErrorKind)
	renamed := filepath.Join(root, "cur", "one:2,S")
	require.NoError(t, os.Rename(old, renamed))
	second, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, []string{renamed + ": message exceeds 1-byte limit"}, second.Failures)
	opts.MaxMessageBytes = 200
	third, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Zero(t, third.Errors)
	assert.Empty(t, third.Failures)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "maildir")
	require.NoError(t, err)
	assert.Empty(t, items)
	t.Run("multiple aliases", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		root := filepath.Join(t.TempDir(), "mail")
		email.Maildir(t, root)
		old := filepath.Join(root, "new", "one")
		renamed := filepath.Join(root, "cur", "one:2,S")
		require.NoError(t, os.WriteFile(renamed, []byte("Subject: test\r\n\r\nbody"), 0600))
		source, err := st.GetOrCreateSource("maildir", "user@example.com")
		require.NoError(t, err)
		syncID, err := st.StartSync(source.ID, "import-maildir")
		require.NoError(t, err)
		for _, path := range []string{old, renamed} {
			require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{
				SyncRunID: syncID, SourceMessageID: path, Phase: "fetch", Status: store.SyncRunItemStatusError,
				ErrorKind: "directory_read_error", ErrorMessage: path + ": old failure",
			}))
		}
		require.NoError(t, st.FailSync(syncID, "failed"))
		summary, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "user@example.com", NoResume: true, MaxMessageBytes: 1})
		require.NoError(t, err)
		assert.Equal(t, []string{renamed + ": message exceeds 1-byte limit"}, summary.Failures)
		items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), source.ID, "maildir")
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.Equal(t, renamed, items[0].SourceMessageID)
		assert.Equal(t, renamed+": message exceeds 1-byte limit", items[0].ErrorMessage)
	})
}

func TestImportMaildirCoexistingNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Maildir flags use colons in filenames")
	}
	for _, tc := range []struct {
		name, first, second string
		want                int64
	}{{"first fails", "bad", "good", 1}, {"second fails", "good", "bad", 1}, {"both fail", "bad", "bad", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root := filepath.Join(t.TempDir(), "mail")
			email.Maildir(t, root)
			for path, body := range map[string]string{"cur/one:2,S": tc.first, "new/one": tc.second} {
				require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(body), 0600))
			}
			opts := MaildirImportOptions{Identifier: "user@example.com", IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
				if string(raw) == "bad" {
					return errors.New("bad message")
				}
				return nil
			}}
			result, err := ImportMaildir(t.Context(), st, root, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.Errors)
			assert.True(t, result.HardErrors)
			items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), result.SourceID, "maildir")
			require.NoError(t, err)
			assert.Len(t, items, int(tc.want))
		})
	}
}

func TestImportCancellationDuringIngestDoesNotRecordFailure(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root := filepath.Join(t.TempDir(), "mail")
			message := filepath.Join(root, "Inbox.mailbox", "one.eml")
			importDir := ImportEMLDir
			if format == "maildir" {
				email.Maildir(t, root)
				message = filepath.Join(root, "new", "one")
				importDir = ImportMaildir
			} else {
				require.NoError(t, os.MkdirAll(filepath.Dir(message), 0700))
			}
			require.NoError(t, os.WriteFile(message, []byte("Subject: test\r\n\r\nbody"), 0600))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts := EMLImportOptions{Identifier: "user@example.com", IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
				cancel()
				return ctx.Err()
			}}
			result, err := importDir(ctx, st, root, opts)
			require.ErrorIs(t, err, context.Canceled)
			assert.Empty(t, result.Failures)
			items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), result.SourceID, format)
			require.NoError(t, err)
			assert.Empty(t, items)
		})
	}
}

func TestImportEMLResumesCheckpointWithoutLedger(t *testing.T) {
	st, root := openTestStore(t)
	dir := filepath.Join(root, "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(dir, 0700))
	missing := filepath.Join(dir, "missing.eml")
	known := filepath.Join(dir, "known.eml")
	for _, path := range []string{missing, known} {
		require.NoError(t, os.WriteFile(path, []byte("Subject: test\r\n\r\nbody"), 0600))
	}
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	first, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	// Older checkpoints recorded paths without sync item rows.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM sync_run_items`)
	require.NoError(t, err)
	require.NoError(t, os.Remove(missing))
	require.NoError(t, os.Remove(known))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	second, err := ImportEMLDir(ctx, st, root, opts)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(2), second.Errors)
	assert.ElementsMatch(t, []string{missing + ": original error unavailable", known + ": original error unavailable"}, second.Failures)
	items, err := st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	require.Len(t, items, 2)
	messages := map[string]string{}
	for _, item := range items {
		messages[item.SourceMessageID] = item.ErrorMessage
	}
	assert.Equal(t, missing+": original error unavailable", messages[missing])
	assert.Equal(t, known+": original error unavailable", messages[known])
	require.NoError(t, os.WriteFile(missing, []byte("Subject: test\r\n\r\nbody"), 0600))
	opts.MaxMessageBytes = 200
	third, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Empty(t, third.Failures)
	items, err = st.ListUnresolvedDirectoryImportErrors(t.Context(), first.SourceID, "eml")
	require.NoError(t, err)
	assert.Empty(t, items)
}
