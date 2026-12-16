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

func TestImportPstAbandonedThenImportAnotherFile(t *testing.T) {
	st := openTestStorePst(t)
	first, err := filepath.Abs("../pst/testdata/support.pst")
	require.NoError(t, err)
	second, err := filepath.Abs("../pst/testdata/32-bit.pst")
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("pst", "reader@example.com")
	require.NoError(t, err)
	execution, err := st.AcquireSyncExecutionContext(t.Context(), src.ID)
	require.NoError(t, err)
	id, err := execution.StartSyncContext(t.Context(), "import-pst", "")
	require.NoError(t, err)
	require.NoError(t, savePstCheckpoint(st, id, first, "", 0, "", 0, &store.Checkpoint{MessagesAdded: 42}))
	require.NoError(t, execution.Release())
	_, err = st.RecoverSyncRunsContext(t.Context(), time.Now())
	require.NoError(t, err)

	summary, err := ImportPst(t.Context(), st, second, PstImportOptions{Identifier: "reader@example.com"})
	require.NoError(t, err)
	require.False(t, summary.WasResumed)
	require.NotEqualValues(t, 42, summary.MessagesAdded)
}

func TestImportPstCancelThenImportAnotherFile(t *testing.T) {
	st := openTestStorePst(t)
	first, err := filepath.Abs("../pst/testdata/support.pst")
	require.NoError(t, err)
	second, err := filepath.Abs("../pst/testdata/32-bit.pst")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := PstImportOptions{Identifier: "reader@example.com", IngestFunc: func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
		cancel()
		return context.Canceled
	}}
	summary, err := ImportPst(ctx, st, first, opts)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.False(t, summary.HardErrors)
	require.Zero(t, summary.Errors)

	opts.IngestFunc = nil
	_, err = ImportPst(t.Context(), st, second, opts)
	require.NoError(t, err)
	summary, err = ImportPst(t.Context(), st, first, opts)
	require.NoError(t, err)
	require.Positive(t, summary.MessagesAdded)
}

func TestImportPstFailureAfterCancelBlocksAnotherFile(t *testing.T) {
	st := openTestStorePst(t)
	first, err := filepath.Abs("../pst/testdata/support.pst")
	require.NoError(t, err)
	second, err := filepath.Abs("../pst/testdata/32-bit.pst")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts := PstImportOptions{Identifier: "reader@example.com", CheckpointInterval: 200}
	opts.IngestFunc = func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
		cancel()
		return context.Canceled
	}
	_, err = importPstWithBatchSize(ctx, st, first, opts, 1)
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	opts.IngestFunc = func(_ context.Context, _ *store.Store, _ int64, _ string, _ string, _ []int64, _ string, _ string, _ []byte, _ time.Time, _ *slog.Logger) error {
		return errors.New("disk full")
	}
	summary, err := importPstWithBatchSize(t.Context(), st, first, opts, 1)
	require.NoError(t, err)
	require.True(t, summary.HardErrors)
	opts.IngestFunc = nil
	_, err = ImportPst(t.Context(), st, second, opts)
	require.ErrorContains(t, err, "active pst import")
}
