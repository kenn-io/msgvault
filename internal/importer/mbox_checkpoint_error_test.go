package importer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mbox"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMbox_CancelDuringLabelSetup(t *testing.T) {
	st, tmp := openTestStore(t)
	st.DB().SetMaxOpenConns(1)
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	src, err := st.GetOrCreateSource("mbox", "owner@example.test")
	require.NoError(t, err)
	id, err := st.StartSync(src.ID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSyncCheckpoint(id, &store.Checkpoint{PageToken: fmt.Sprintf(`{"file":%q}`, path)}))
	require.NoError(t, st.FailSync(id, "worker stopped"))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	conn, err := st.DB().Conn(t.Context())
	require.NoError(t, err)
	err = conn.Raw(func(driverConn any) error {
		return driverConn.(*sqlite3.SQLiteConn).RegisterFunc("cancel_label_insert", func() int {
			cancel()
			return 0
		}, false)
	})
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER cancel_label BEFORE INSERT ON labels BEGIN SELECT cancel_label_insert(); END`)
	require.NoError(t, err)

	summary, err := ImportMbox(ctx, st, path, MboxImportOptions{Identifier: "owner@example.test", Labels: []string{"Imported"}})
	require.NoError(t, err)
	require.True(t, summary.WasResumed)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	run, err := st.GetLatestSync(src.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCancelled, run.Status)
}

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

func TestImportMbox_CancelCheckpointWriteFailureReturnsError(t *testing.T) {
	st, tmp := openTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_cancel BEFORE UPDATE OF status ON sync_runs WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(FAIL, 'cancel write failed'); END`)
	require.NoError(t, err)
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	_, err = ImportMbox(ctx, st, path, MboxImportOptions{
		Identifier: "owner@example.test",
		IngestFunc: func(context.Context, *store.Store, int64, string, string, []int64, string, string, *mbox.Message, *slog.Logger) error {
			cancel()
			return context.Canceled
		},
	})
	require.ErrorContains(t, err, "cancel write failed")
}

func TestImportMbox_CancelDuringFinalFlush(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	summary, err := ImportMbox(ctx, st, path, MboxImportOptions{
		Identifier: "owner@example.test", CheckpointInterval: 200,
		IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, msg *mbox.Message, log *slog.Logger) error {
			err := ingestRawEmail(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, msg, log)
			cancel()
			return err
		},
	})
	require.NoError(t, err)
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	require.Equal(t, store.SyncStatusCancelled, run.Status)
	require.EqualValues(t, 1, run.MessagesProcessed)
	require.Zero(t, summary.Errors)
}

func TestImportMbox_CancelAtFinalCheckpoint(t *testing.T) {
	st, tmp := openTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_final_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs WHEN NEW.status = 'running' AND NEW.messages_processed = 1 BEGIN SELECT RAISE(FAIL, 'checkpoint failed'); END`)
	require.NoError(t, err)
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From a@example.com Mon Jan 1 00:00:00 2024\nSubject: One\n\nBody\n"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	log := slog.New(&cancelOnLogMessageHandler{
		msg: "failed to save checkpoint", cancel: cancel,
		next: slog.NewTextHandler(io.Discard, nil), //nolint:sloglint
	})
	summary, err := ImportMbox(ctx, st, path, MboxImportOptions{
		Identifier: "owner@example.test", CheckpointInterval: 200, Logger: log,
	})
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCancelled, run.Status)
	assert.EqualValues(t, 1, run.MessagesProcessed)
	assert.EqualValues(t, 1, summary.Errors)
}
