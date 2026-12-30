package apiimport

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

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
	_, err = importer.Import(t.Context(), item)
	require.NoError(t, err)
}

func testItem(write func(context.Context, *store.Store, int64) (Write, error)) Item {
	return Item{
		Source:          Source{Type: "test_import", Identifier: "local", AccountEmail: "user@example.com"},
		SourceMessageID: "item:42",
		Write:           write,
	}
}

func createdWrite(context.Context, *store.Store, int64) (Write, error) {
	return Write{MessageID: 1, Created: true, Changed: true}, nil
}

func latestRun(t *testing.T, st *store.Store) *store.SyncRun {
	t.Helper()
	source, err := st.GetOrCreateSource("test_import", "local")
	require.NoError(t, err)
	run, err := st.GetLatestSync(source.ID)
	require.NoError(t, err)
	return run
}

func TestImporterRefreshSeesFinishedRunAndReleasedSource(t *testing.T) {
	writeErr := errors.New("second message failed")
	for _, tc := range []struct {
		name       string
		write      func(context.Context, *store.Store, int64) (Write, error)
		cancel     bool
		wantErr    error
		wantStatus string
		wantAdded  int64
	}{
		{name: "completed", write: createdWrite, wantStatus: store.SyncStatusCompleted, wantAdded: 1},
		{
			name: "canceled after the write committed", write: createdWrite, cancel: true,
			wantErr: context.Canceled, wantStatus: store.SyncStatusFailed, wantAdded: 1,
		},
		{
			name: "failed after some messages committed",
			write: func(context.Context, *store.Store, int64) (Write, error) {
				return Write{Changed: true, Counts: &store.Checkpoint{MessagesProcessed: 3, MessagesAdded: 3}}, writeErr
			},
			wantErr: writeErr, wantStatus: store.SyncStatusFailed, wantAdded: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)

			refreshes := 0
			importer := NewImporter(st, "test import", Hooks{RefreshCache: func(ctx context.Context, _ string) error {
				refreshes++
				require.NoError(ctx.Err())
				run := latestRun(t, st)
				assert.Equal(tc.wantStatus, run.Status)
				assert.Equal(tc.wantAdded, run.MessagesAdded)
				execution, err := st.AcquireSyncExecutionContext(ctx, run.SourceID)
				require.NoError(err, "the source must be free")
				return execution.Release()
			}})
			if tc.cancel {
				importer.beforeCheckpoint = cancel
			}

			_, err := importer.Import(ctx, testItem(tc.write))
			if tc.wantErr == nil {
				require.NoError(err)
			} else {
				require.ErrorIs(err, tc.wantErr)
				assert.Contains(latestRun(t, st).ErrorMessage.String, tc.wantErr.Error())
			}
			assert.Equal(1, refreshes)

			_, err = NewImporter(st, "test import", Hooks{}).Import(t.Context(), testItem(createdWrite))
			require.NoError(err)
			assert.Equal(store.SyncStatusCompleted, latestRun(t, st).Status)
		})
	}
}

func TestImporterFailureWithoutChangesSkipsRefresh(t *testing.T) {
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, "test import", Hooks{RefreshCache: func(context.Context, string) error {
		assert.Fail(t, "nothing was archived")
		return nil
	}})
	writeErr := errors.New("write failed")
	_, err := importer.Import(t.Context(), testItem(func(context.Context, *store.Store, int64) (Write, error) {
		return Write{}, writeErr
	}))
	require.ErrorIs(t, err, writeErr)
	assert.Equal(t, store.SyncStatusFailed, latestRun(t, st).Status)
}

func TestImporterReportsReleaseFailureWithoutChangingRun(t *testing.T) {
	writeErr := errors.New("write failed")
	releaseErr := errors.New("release failed")
	for _, tc := range []struct {
		name        string
		writeErr    error
		wantStatus  string
		wantMessage string
	}{
		{name: "completed run", wantStatus: store.SyncStatusCompleted},
		{name: "failed run", writeErr: writeErr, wantStatus: store.SyncStatusFailed, wantMessage: "write failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			refreshes := 0
			importer := NewImporter(st, "test import", Hooks{RefreshCache: func(context.Context, string) error {
				refreshes++
				return nil
			}})
			// The first attempt leaves the source owned, as a failed unlock does.
			releases := 0
			importer.releaseSource = func(execution *store.SyncExecution) error {
				releases++
				if releases == 1 {
					return releaseErr
				}
				return execution.Release()
			}

			result, err := importer.Import(t.Context(), testItem(func(context.Context, *store.Store, int64) (Write, error) {
				return Write{MessageID: 1, Created: true, Changed: true}, tc.writeErr
			}))
			require.ErrorIs(err, releaseErr)
			if tc.writeErr != nil {
				require.ErrorIs(err, tc.writeErr)
			}
			assert.Equal(StatusCreated, result.Status)
			assert.Equal(int64(1), result.MessageID)
			assert.Equal(1, refreshes)
			run := latestRun(t, st)
			assert.Equal(tc.wantStatus, run.Status)
			assert.Equal(tc.wantMessage, run.ErrorMessage.String)

			_, err = importer.Import(t.Context(), testItem(createdWrite))
			require.NoError(err, "a retry must not find the source still owned")
		})
	}
}

func TestImporterLostLockSessionKeepsCompletedRun(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL to disconnect the source lock session")
	}
	refreshes := 0
	importer := NewImporter(st, "test import", Hooks{RefreshCache: func(context.Context, string) error {
		refreshes++
		return nil
	}})
	_, err := importer.Import(t.Context(), testItem(func(ctx context.Context, _ *store.Store, sourceID int64) (Write, error) {
		// Only the lock session ends; the archive uses other connections.
		var terminated bool
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
			SELECT pg_terminate_backend(pid, 5000) FROM pg_locks
			WHERE locktype = 'advisory' AND granted AND objsubid = 1
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended(
				current_schema() || ':msgvault-sync:' || CAST(CAST(? AS BIGINT) AS TEXT), 0)
		`), sourceID).Scan(&terminated))
		require.True(terminated)
		return Write{MessageID: 1, Created: true, Changed: true}, nil
	}))
	require.ErrorContains(err, "release test import source")
	run := latestRun(t, st)
	require.Equal(store.SyncStatusCompleted, run.Status)
	require.Empty(run.ErrorMessage.String)
	require.Equal(1, refreshes)

	_, err = importer.Import(t.Context(), testItem(createdWrite))
	require.NoError(err)
}
