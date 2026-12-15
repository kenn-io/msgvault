package apiimport

import (
	"bytes"
	"context"
	"database/sql"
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
	_, err = importer.Import(t.Context(), item)
	require.NoError(t, err)
}

func TestImporterCancellationAtCheckpointLeavesFailedSync(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	checkpointStarted := make(chan struct{})
	releaseCheckpoint := make(chan struct{})
	refreshed := make(chan error, 1)
	importer := NewImporter(st, "test import", Hooks{RefreshCache: func(ctx context.Context, _ string) error {
		refreshed <- ctx.Err()
		return nil
	}})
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
			Write: func(ctx context.Context, st *store.Store, sourceID int64) (Write, error) {
				conversationID, err := st.EnsureConversation(ctx, sourceID, "conversation:42", "Test")
				if err != nil {
					return Write{}, err
				}
				id, err := st.UpsertMessageContext(ctx, &store.Message{SourceID: sourceID, ConversationID: conversationID, SourceMessageID: "item:42", SentAt: sql.NullTime{Time: time.Now(), Valid: true}})
				return Write{MessageID: id, Created: true, Changed: err == nil}, err
			},
		})
		done <- importErr
	}()

	select {
	case <-checkpointStarted:
	case err := <-done:
		require.NoError(err, "import stopped before checkpoint")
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
	select {
	case err := <-refreshed:
		require.NoError(err)
	default:
		assert.Fail("committed message did not trigger refresh")
	}
}
