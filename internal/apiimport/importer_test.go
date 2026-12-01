package apiimport

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImporterRefreshCacheDoesNotLogShutdownCancellation(t *testing.T) {
	var logs bytes.Buffer
	importer := NewImporter(nil, "test import", Hooks{
		RefreshCache: func(context.Context, string) error {
			return context.Canceled
		},
	}).WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))

	importer.refreshCache(t.Context(), "test_import:local", 1, "item:42")
	assert.Empty(t, logs.String())
}

func TestImporterUnchangedErrorReleasesSource(t *testing.T) {
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, "test import", Hooks{})
	checkErr := errors.New("check failed")
	item := Item{
		Source: Source{Type: "test_import", Identifier: "local", AccountEmail: "user@example.com"},
		Unchanged: func(context.Context, *store.Store, int64) (int64, bool, error) {
			return 0, false, checkErr
		},
	}
	_, err := importer.Import(t.Context(), item)
	require.ErrorIs(t, err, checkErr)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&count))
	assert.Zero(t, count)

	item.Unchanged = func(context.Context, *store.Store, int64) (int64, bool, error) {
		return 0, false, nil
	}
	item.Write = func(context.Context, *store.Store, int64) (Write, error) {
		return Write{MessageID: 1, Created: true, Changed: true}, nil
	}
	result, err := importer.Import(t.Context(), item)
	require.NoError(t, err)
	assert.Equal(t, StatusCreated, result.Status)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImporterChecksUnchangedAfterInterruptedSyncIsRepaired(t *testing.T) {
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, "test import", Hooks{})
	source, err := st.GetOrCreateSourceContext(t.Context(), "test_import", "local")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO conversations (source_id, source_conversation_id, conversation_type, message_count)
		VALUES (?, 'old', 'feed', 2)
	`), source.ID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
		SELECT ?, id, 'remaining', 'feed' FROM conversations WHERE source_id = ? AND source_conversation_id = 'old'
	`), source.ID, source.ID)
	require.NoError(t, err)
	syncID, err := st.StartSyncContext(t.Context(), source.ID, "test_import")
	require.NoError(t, err)
	require.NoError(t, st.FailSyncContext(t.Context(), syncID, "interrupted"))
	checks, writes := 0, 0
	item := Item{
		Source: Source{Type: "test_import", Identifier: "local"},
		Unchanged: func(context.Context, *store.Store, int64) (int64, bool, error) {
			checks++
			return 42, true, nil
		},
		Write: func(context.Context, *store.Store, int64) (Write, error) {
			writes++
			return Write{MessageID: 42}, nil
		},
	}
	_, err = importer.Import(t.Context(), item)
	require.NoError(t, err)
	assert.Zero(t, checks)
	assert.Equal(t, 1, writes)
	var count, runsBefore int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = 'old'
	`), source.ID).Scan(&count))
	assert.Equal(t, 1, count)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runsBefore))
	_, err = importer.Import(t.Context(), item)
	require.NoError(t, err)
	assert.Equal(t, 1, checks)
	assert.Equal(t, 1, writes)
	var runsAfter int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_runs`).Scan(&runsAfter))
	assert.Equal(t, runsBefore, runsAfter)
}

func TestImporterRefreshesCacheWhenRepairFailsAfterWrite(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), "test_import", "local")
	require.NoError(t, err)
	syncID, err := st.StartSyncContext(t.Context(), source.ID, "test_import")
	require.NoError(t, err)
	require.NoError(t, st.FailSyncContext(t.Context(), syncID, "interrupted"))
	cacheCalls := 0
	importer := NewImporter(st, "test import", Hooks{
		RefreshCache: func(ctx context.Context, _ string) error {
			assert.NoError(t, ctx.Err())
			cacheCalls++
			return nil
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = importer.Import(ctx, Item{
		Source: Source{Type: "test_import", Identifier: "local"},
		Unchanged: func(context.Context, *store.Store, int64) (int64, bool, error) {
			return 0, false, nil
		},
		Write: func(ctx context.Context, st *store.Store, sourceID int64) (Write, error) {
			if err := st.UpdateSourceDisplayNameContext(ctx, sourceID, "Updated"); err != nil {
				return Write{}, err
			}
			cancel()
			return Write{MessageID: 1, Changed: true}, nil
		},
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, cacheCalls)
}

func TestImporterCancellationAtCheckpointLeavesFailedSync(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	checkpointStarted := make(chan struct{})
	releaseCheckpoint := make(chan struct{})
	importer := NewImporter(st, "test import", Hooks{})
	importer.beforeCheckpoint = func() {
		close(checkpointStarted)
		<-releaseCheckpoint
	}

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, importErr := importer.Import(ctx, Item{
			Source:          Source{Type: "test_import", Identifier: "local", AccountEmail: "user@example.com"},
			SourceMessageID: "item:42",
			Write: func(context.Context, *store.Store, int64) (Write, error) {
				return Write{MessageID: 1, Created: true, Changed: true}, nil
			},
		})
		done <- importErr
	}()

	select {
	case <-checkpointStarted:
	case <-time.After(30 * time.Second):
		require.FailNow("import did not reach checkpoint")
	}
	cancel()
	close(releaseCheckpoint)

	select {
	case err := <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(30 * time.Second):
		require.FailNow("import did not stop after cancellation")
	}

	sources, err := st.ListSources("test_import")
	require.NoError(err)
	require.Len(sources, 1)
	latest, err := st.GetLatestSync(sources[0].ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, latest.Status)
	assert.Equal(int64(1), latest.MessagesProcessed)
	assert.Equal(int64(1), latest.MessagesAdded)
	assert.Contains(latest.ErrorMessage.String, context.Canceled.Error())
}
