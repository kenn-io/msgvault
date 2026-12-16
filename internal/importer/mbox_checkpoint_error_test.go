package importer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

// Two good messages are pending when an oversized message triggers a read error.
// Stopping at that point must not lose the pending messages on resume.
func TestMboxStopAfterReadErrorSkipsUnwrittenMessages(t *testing.T) {
	st, tmp := openTestStore(t)
	data := strings.Join([]string{
		"From a@example.com Mon Jan 1 00:00:00 2024", "Subject: One", "", "B1", "",
		"From a@example.com Mon Jan 1 00:00:01 2024", "Subject: Two", "", "B2", "",
		"From a@example.com Mon Jan 1 00:00:02 2024", "Subject: " + strings.Repeat("x", 300), "", "Big", "",
		"From a@example.com Mon Jan 1 00:00:03 2024", "Subject: Four", "", "B4", "",
	}, "\n")
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
	src, err := st.GetOrCreateSource("mbox", "me@example.com")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q,"offset":0,"seq":0}`, path)}))
	require.NoError(t, st.FailSync(id, "worker stopped"))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	log := slog.New(&cancelOnLogMessageHandler{
		msg: "mbox read error", cancel: cancel,
		next: slog.NewTextHandler(io.Discard, nil), //nolint:sloglint
	})
	opts := MboxImportOptions{
		Identifier: "me@example.com", MaxMessageBytes: 128, CheckpointInterval: 1,
	}
	first := opts
	first.Logger = log
	summary, err := ImportMbox(ctx, st, path, first)
	require.NoError(t, err)
	require.True(t, summary.WasResumed)

	// Resume with the same command.
	summary, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	require.True(t, summary.WasResumed)
	var count, subjects int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(DISTINCT subject) FROM messages WHERE subject IN ('One', 'Two', 'Four')`).Scan(&count, &subjects))
	assert.Equal(t, 3, count)
	assert.Equal(t, 3, subjects)
}

func TestMailImportCancelCheckpointWriteFailureReturnsError(t *testing.T) {
	for _, kind := range []string{"mbox", "pst"} {
		t.Run(kind, func(t *testing.T) {
			st, tmp := openTestStore(t)
			_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_cancel BEFORE UPDATE OF status ON sync_runs WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(FAIL, 'cancel write failed'); END`)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			if kind == "mbox" {
				path := filepath.Join(tmp, "export.mbox")
				require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
				_, err = ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.test", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
					cancel()
					return context.Canceled
				}})
			} else {
				_, err = importPstWithBatchSize(ctx, st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "owner@example.test", IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, []byte, time.Time, *slog.Logger) error {
					cancel()
					return context.Canceled
				}}, 2)
			}
			require.ErrorContains(t, err, "cancel write failed")
		})
	}
}

func TestImportMboxCancellationInjection(t *testing.T) {
	for _, point := range []string{"label insert", "label select", "final flush", "final checkpoint"} {
		t.Run(point, func(t *testing.T) {
			st, tmp := openTestStore(t)
			path := filepath.Join(tmp, "export.mbox")
			require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			opts := MboxImportOptions{Identifier: "owner@example.test", CheckpointInterval: 200}
			if strings.HasPrefix(point, "label") {
				st.DB().SetMaxOpenConns(1)
				src, err := st.GetOrCreateSource("mbox", "owner@example.test")
				require.NoError(t, err)
				id, err := st.StartSync(src.ID, "import-mbox")
				require.NoError(t, err)
				require.NoError(t, saveMboxCheckpoint(st, id, path, path, &store.Checkpoint{}))
				require.NoError(t, st.FailSync(id, "worker stopped"))
				conn, err := st.DB().Conn(t.Context())
				require.NoError(t, err)
				reached := false
				require.NoError(t, conn.Raw(func(raw any) error {
					connection, ok := raw.(*sqlite3.SQLiteConn)
					if !ok {
						return fmt.Errorf("unexpected SQLite connection type %T", raw)
					}
					connection.RegisterAuthorizer(func(action int, table, _, _ string) int {
						if table == "labels" && ((point == "label insert" && action == sqlite3.SQLITE_INSERT) || (point == "label select" && action == sqlite3.SQLITE_READ)) {
							var pcs [64]uintptr
							frames := runtime.CallersFrames(pcs[:runtime.Callers(0, pcs[:])])
							for {
								frame, more := frames.Next()
								if strings.Contains(frame.Function, "EnsureLabel") {
									reached = true
									cancel()
									break
								}
								if !more {
									break
								}
							}
						}
						return sqlite3.SQLITE_OK
					})
					return nil
				}))
				require.NoError(t, conn.Close())
				opts.Labels = []string{"Imported"}
				defer func() { require.True(t, reached) }()
			} else if point == "final flush" {
				opts.IngestFunc = func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
					err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log)
					cancel()
					return err
				}
			} else {
				_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_final_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs WHEN NEW.status = 'running' AND NEW.messages_processed = 1 BEGIN SELECT RAISE(FAIL, 'checkpoint failed'); END`)
				require.NoError(t, err)
				opts.Logger = slog.New(&cancelOnLogMessageHandler{msg: "failed to save checkpoint", cancel: cancel, next: slog.NewTextHandler(io.Discard, nil)}) //nolint:sloglint
			}
			summary, err := ImportMbox(ctx, st, path, opts)
			require.NoError(t, err)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			if strings.HasPrefix(point, "label") {
				require.True(t, summary.WasResumed)
			}
			run, err := st.GetLatestSync(summary.SourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusCancelled, run.Status)
			if !strings.HasPrefix(point, "label") {
				assert.EqualValues(t, 1, run.MessagesProcessed)
				if point == "final checkpoint" {
					assert.EqualValues(t, 1, summary.Errors)
				} else {
					assert.Zero(t, summary.Errors)
				}
			}
		})
	}
}
