package importer

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportPstThenImportAnotherFile(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	for _, scenario := range []string{"abandoned", "canceled", "failure after cancel"} {
		t.Run(scenario, func(t *testing.T) {
			st := openTestStorePst(t)
			first, err := filepath.Abs("../pst/testdata/support.pst")
			require.NoError(t, err)
			second, err := filepath.Abs("../pst/testdata/32-bit.pst")
			require.NoError(t, err)
			opts := PstImportOptions{Identifier: "reader@example.com", CheckpointInterval: 200}
			if scenario == "abandoned" {
				src, err := st.GetOrCreateSource("pst", opts.Identifier)
				require.NoError(t, err)
				execution, err := st.AcquireSyncExecutionContext(t.Context(), src.ID)
				require.NoError(t, err)
				id, err := execution.StartSyncContext(t.Context(), "import-pst", "")
				require.NoError(t, err)
				require.NoError(t, savePstCheckpoint(t.Context(), st, id, first, "", 0, "", 0, &store.Checkpoint{MessagesAdded: 42}))
				require.NoError(t, execution.Release())
				_, err = st.RecoverSyncRunsContext(t.Context(), time.Now())
				require.NoError(t, err)
			} else {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				opts.IngestFunc = func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
					cancel()
					return context.Canceled
				}
				summary, err := importPstWithBatchSize(ctx, st, first, opts, 1)
				require.NoError(t, err)
				require.ErrorIs(t, ctx.Err(), context.Canceled)
				require.False(t, summary.HardErrors)
				require.Zero(t, summary.Errors)
				if scenario == "failure after cancel" {
					opts.IngestFunc = func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
						return errors.New("disk full")
					}
					summary, err = importPstWithBatchSize(t.Context(), st, first, opts, 1)
					require.NoError(t, err)
					require.True(t, summary.HardErrors)
				}
			}
			opts.IngestFunc = nil
			summary, err := ImportPst(t.Context(), st, second, opts)
			if scenario == "failure after cancel" {
				require.ErrorContains(t, err, "active pst import")
				return
			}
			require.NoError(t, err)
			if scenario == "abandoned" {
				require.False(t, summary.WasResumed)
				run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
				require.NoError(t, err)
				require.Equal(t, store.SyncStatusCompleted, run.Status)
				require.Zero(t, run.MessagesAdded)
			}
			if scenario == "canceled" {
				summary, err = ImportPst(t.Context(), st, first, opts)
				require.NoError(t, err)
				require.Positive(t, summary.MessagesAdded)
			}
		})
	}
}
