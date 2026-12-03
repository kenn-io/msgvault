package fbmessenger

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// cancelOnTxBeginHandler cancels when the store is about to begin a
// transaction and ready reports true, so that transaction's write runs with a
// cancelled context. It drives the real importer and store without timing
// waits or production hooks.
type cancelOnTxBeginHandler struct {
	slog.Handler

	mu       sync.Mutex
	cancel   context.CancelFunc
	ready    func() bool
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
	if !h.canceled && h.ready() {
		h.cancel()
		h.canceled = true
	}
	return nil
}

// A cancellation that fails a write for the last message of a thread must not
// let the thread checkpoint advance past it, so the resumed import retries the
// thread and stores what the cancelled run skipped.
//
// Not parallel: it replaces the process-wide slog default.
func TestImportDYI_CancelledWriteDoesNotCheckpointPastThread(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)

	bodyOf := func(ctx context.Context, snippet string) sql.NullString {
		var body sql.NullString
		err := st.DB().QueryRowContext(ctx, st.Rebind(`
			SELECT mb.body_text FROM messages m
			LEFT JOIN message_bodies mb ON mb.message_id = m.id
			WHERE m.snippet = ?`), snippet).Scan(&body)
		require.NoError(err)
		return body
	}

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The second thread's only message is written first; the transaction
	// that follows is its body write.
	handler := &cancelOnTxBeginHandler{
		Handler: slog.DiscardHandler,
		cancel:  cancel,
		ready: func() bool {
			var n int
			require.NoError(st.DB().QueryRowContext(queryCtx, st.Rebind(
				`SELECT COUNT(*) FROM messages WHERE snippet = ?`), "hello from 1").Scan(&n))
			return n > 0
		},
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
	require.False(bodyOf(t.Context(), "hello from 1").Valid,
		"cancellation must land before the second thread's body write")

	slog.SetDefault(previous)
	summary := importFixture(t, st, root)
	assert.True(summary.WasResumed)
	assert.Equal(sql.NullString{String: "hello from 1", Valid: true}, bodyOf(t.Context(), "hello from 1"),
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

func TestImportDYI_RetryPartialAttachments(t *testing.T) {
	for _, positional := range []bool{false, true} {
		t.Run(fmt.Sprintf("positional=%t", positional), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"},{"uri":"b.jpg"}]}`))
			opts := ImportOptions{Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir()}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
				var n int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&n))
				return n > 0
			})
			_, err := ImportDYI(ctx, st, opts)
			require.ErrorIs(t, err, context.Canceled)
			require.True(t, canceled())
			require.Len(t, attachmentRows(t, st), 1)
			if positional {
				_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET source_message_id = 'inbox/alice_TEST__0'`)
				require.NoError(t, err)
			}
			_, err = ImportDYI(t.Context(), st, opts)
			require.NoError(t, err)
			assert.Equal(t, 1, countMessages(t, st, ""))
			assert.Len(t, attachmentRows(t, st), 2)
		})
	}
}

func TestImportDYI_RetrySameBodyPhotos(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "photos"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "photos/a.jpg"), []byte("photo a"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "photos/b.jpg"), []byte("photo b"), 0644))
	writeMessengerFile(t, dir, "message_1.html", `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Test User</div><div><div>Alice</div><img src="photos/a.jpg"><div>Sep 13, 2020, 12:00 PM</div></div><div><div>Alice</div><img src="photos/b.jpg"><div>Sep 13, 2020, 12:00 PM</div></div></body></html>`)
	opts := ImportOptions{Me: "user-a@facebook.messenger", RootDir: root, Format: "html", AttachmentsDir: t.TempDir()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_bodies`).Scan(&n))
		return n > 0
	})
	_, err := ImportDYI(ctx, st, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, canceled())
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Len(t, attachmentRows(t, st), 2)
}

func TestImportDYI_RetryInterruptedLegacyAttachmentReplacement(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, "message_1.json", messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"ok","photos":[{"uri":"a.jpg"}]}`))
	opts := ImportOptions{Me: "user-a@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(), NoResume: true}
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	usePositionalKeys(t, st)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	require.NoError(t, st.UpsertAttachment(t.Context(), id, "a.jpg", "image/jpeg", "", "", 0))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&n))
		return n == 2
	})
	_, err = ImportDYI(ctx, st, opts)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, canceled())
	require.Len(t, attachmentRows(t, st), 2)

	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 1, countMessages(t, st, ""))
	assert.Equal(t, []string{fmt.Sprintf("%d:a.jpg:a.jpg", id)}, attachmentRows(t, st))
}
