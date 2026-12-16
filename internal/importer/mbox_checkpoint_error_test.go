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
	"time"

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
