package fbmessenger

import (
	"context"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// cancelOnTxBeginHandler cancels when the store is about to begin or join a
// transaction for the nth time since ready first reported true, so that
// transaction's write runs with a cancelled context. It drives the real
// importer and store without timing waits or production hooks.
type cancelOnTxBeginHandler struct {
	slog.Handler

	mu       sync.Mutex
	cancel   context.CancelFunc
	ready    func() bool
	nth      int
	begun    int
	canceled bool
}

func (*cancelOnTxBeginHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *cancelOnTxBeginHandler) Handle(_ context.Context, record slog.Record) error {
	// ready queries the store, which logs too; only the begin line locks.
	if record.Message != "sql tx begin" {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.canceled || (h.begun == 0 && !h.ready()) {
		return nil
	}
	if h.begun++; h.begun == h.nth {
		h.cancel()
		h.canceled = true
	}
	return nil
}

// A cancellation partway through a thread's write must store none of that
// message and must not let the thread checkpoint advance past it, so the
// resumed import retries the thread.
//
// Not parallel: it replaces the process-wide slog default.
func TestImportDYI_CancelledWriteDoesNotCheckpointPastThread(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := &cancelOnTxBeginHandler{
		Handler: slog.DiscardHandler,
		cancel:  cancel,
		// Both members of the second thread are linked just before its
		// messages are written.
		ready: func() bool {
			var n int
			require.NoError(st.DB().QueryRowContext(queryCtx, `
				SELECT COUNT(*) FROM conversation_participants cp
				JOIN conversations c ON c.id = cp.conversation_id
				WHERE c.source_conversation_id = 'inbox/thread_01_OK'`).Scan(&n))
			return n == 2
		},
		// The batch begins its transaction, then the message and its labels
		// each join it.
		nth: 3,
	}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })

	_, err := ImportDYI(ctx, st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        root,
		Format:         formatAuto,
		AttachmentsDir: t.TempDir(),
	})
	require.ErrorIs(err, context.Canceled)
	require.True(handler.canceled)
	require.Equal([]string{"hello from 0"}, storedBodies(t, st), "the cancelled message must be rolled back")

	slog.SetDefault(previous)
	summary := importFixture(t, st, root)
	assert.True(summary.WasResumed)
	assert.Equal([]string{"hello from 0", "hello from 1", "hello from 2"}, storedBodies(t, st),
		"the resumed import must retry the thread whose write was cancelled")
}

// A cancel after the last thread's message commits fails that thread's
// remaining writes and ends the thread loop. The import must report the
// cancellation so its sync run is not recorded as completed, and the
// committed threads still need current conversation statistics.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportDYI_CancelInLastThreadFailsSyncAndRefreshesStats(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var n int
		require.NoError(st.DB().QueryRowContext(queryCtx, st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE snippet = ?`), "hello from 2").Scan(&n))
		return n > 0
	})

	_, err := ImportDYI(ctx, st, ImportOptions{
		Me:             "test.user@facebook.messenger",
		RootDir:        root,
		Format:         formatAuto,
		AttachmentsDir: t.TempDir(),
	})
	require.ErrorIs(err, context.Canceled)
	require.True(canceled(), "the cancel must land after the last thread's message commits")

	var status string
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
	assert.NotEqual("completed", status, "an interrupted import must not be recorded as completed")
	var counted, stored int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COALESCE(SUM(message_count), 0) FROM conversations`).Scan(&counted))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&stored))
	assert.Equal(3, stored)
	assert.Equal(stored, counted, "conversation message counts must cover every committed message")
}
