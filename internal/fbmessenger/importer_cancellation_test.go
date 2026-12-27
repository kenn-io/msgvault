package fbmessenger

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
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
	// Only the thread completed before cancellation has a message from the owner.
	writeMessengerFile(t, filepath.Join(root, "your_activity_across_facebook/messages/inbox/thread_00_OK"),
		`{"participants":[{"name":"Test User"},{"name":"Friend 0"}],"messages":[
			{"sender_name":"Test User","timestamp_ms":1600000000000,"content":"hello from 0"}],"title":"Friend 0"}`)
	// The importer always links its own user. Listing that user as well would
	// link them twice, in an order that decides which write is cancelled.
	writeMessengerFile(t, filepath.Join(root, "your_activity_across_facebook/messages/inbox/thread_01_OK"),
		`{"participants":[{"name":"Friend 1"}],"messages":[
			{"sender_name":"Friend 1","timestamp_ms":1600000060000,"content":"hello from 1"}],"title":"Friend 1"}`)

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
	assert.Equal(2, summary.ThreadsProcessed)
	assert.Equal(int64(1), summary.FromMeCount, "resuming must not warn that --me matched no messages")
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

// An import interrupted after a message failed must resume at that message's
// thread, even though later threads were saved, and must count each
// message and unread date once.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportDYI_ResumeRetriesFailedMessage(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := writeMultiThreadFixture(t, 3)
	inbox := filepath.Join(root, "your_activity_across_facebook/messages/inbox")
	writeMessengerFile(t, filepath.Join(inbox, "thread_00_OK"), messengerJSON(
		`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"hello from 0","reactions":[{"reaction":"bad","actor":"Alice"}]}`))
	htmlThread := filepath.Join(inbox, "thread_01_OK")
	require.NoError(os.Remove(filepath.Join(htmlThread, "message_1.json")))
	require.NoError(os.WriteFile(filepath.Join(htmlThread, "message_1.html"), []byte(
		`<html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div>`+
			`<div><div>Alice</div><div>lost</div><div>Jan 06, 2025 10:00:15 am</div></div>`+
			`<div><div>Alice</div><div>hello from 1</div><div>Sep 13, 2020, 12:27:40 PM</div></div></body></html>`), 0o600))
	restore := rejectReaction(t, st, "bad")

	var log strings.Builder
	opts := ImportOptions{
		Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(),
		Logger: slog.New(slog.NewTextHandler(&log, nil)),
	}
	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var n int
		require.NoError(st.DB().QueryRowContext(queryCtx, st.Rebind(
			`SELECT COUNT(*) FROM messages WHERE snippet = ?`), "hello from 2").Scan(&n))
		return n > 0
	})
	interrupted, err := ImportDYI(ctx, st, opts)
	require.ErrorIs(err, context.Canceled)
	require.True(canceled())
	require.Equal([]string{"hello from 1", "hello from 2"}, storedBodies(t, st))
	assert.Equal(1, interrupted.UnreadDates)
	assert.Contains(log.String(), "thread=thread_00_OK message=inbox/thread_00_OK", "the warning must identify the message")
	assert.NotContains(log.String(), "hello from 0", "the warning must not contain message text")

	restore()
	resumed, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)
	assert.True(resumed.WasResumed)
	assert.Equal(1, resumed.UnreadDates)
	assert.Equal(int64(3), resumed.MessagesProcessed)
	assert.Equal(int64(3), resumed.MessagesAdded)
	assert.Equal([]string{"hello from 0\n\n[reacted: bad (Alice)]", "hello from 1", "hello from 2"}, storedBodies(t, st))
}

// Progress saved partway through a thread must not count the messages a resumed
// import reads again. Counting them would also use up its limit early.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportDYI_ResumeMidThreadCountsOnce(t *testing.T) {
	for _, tc := range []struct {
		name, reaction string
		stored         []string
	}{
		{"interrupted", "ok", []string{"one\n\n[reacted: ok (Alice)]", "two"}},
		{"interrupted after a failed message", "bad", []string{"two", "three"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, messengerJSON(`
				{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"one","reactions":[{"reaction":"`+tc.reaction+`","actor":"Alice"}]},
				{"sender_name":"Alice","timestamp_ms":1600000001000,"content":"two"},
				{"sender_name":"Alice","timestamp_ms":1600000002000,"content":"three"},
				{"sender_name":"Alice","timestamp_ms":1600000003000,"content":"four"}`))
			restore := rejectReaction(t, st, "bad")
			opts := ImportOptions{
				Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(),
				batchSize: 1, CheckpointEvery: 1,
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			queryCtx := context.WithoutCancel(t.Context())
			canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
				var n int
				require.NoError(st.DB().QueryRowContext(queryCtx, `SELECT COUNT(*) FROM messages`).Scan(&n))
				return n == 2
			})
			_, err := ImportDYI(ctx, st, opts)
			require.ErrorIs(err, context.Canceled)
			require.True(canceled())
			require.Equal(tc.stored, storedBodies(t, st))

			restore()
			opts.Limit = 4
			resumed, err := ImportDYI(t.Context(), st, opts)
			require.NoError(err)
			assert.True(resumed.WasResumed)
			assert.Equal(int64(4), resumed.MessagesProcessed)
			assert.Equal(int64(4), resumed.MessagesAdded)
			assert.Equal(4, countMessages(t, st, ""), "the limit must leave room for every message")
		})
	}
}

// A saved position is only usable while the threads before it are the ones the
// interrupted import read. Once they change, it points at a different thread, and
// resuming there would skip threads nothing has read.
//
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportDYI_ResumeAfterThreadListChanges(t *testing.T) {
	for _, tc := range []struct {
		name          string
		interruptedAt int // the thread being read when the import stops
		threads       int
		remove, add   string
		wantResumed   bool
		wantRead      int
		wantStored    []string
	}{
		{
			name:    "first of two threads removed",
			threads: 2, interruptedAt: 1, remove: "thread_00_OK",
			wantRead:   1,
			wantStored: []string{"hello from 0", "hello from 1"},
		},
		{
			name:    "earlier thread removed from a longer list",
			threads: 4, interruptedAt: 2, remove: "thread_00_OK",
			wantRead:   3,
			wantStored: []string{"hello from 0", "hello from 1", "hello from 2", "hello from 3"},
		},
		{
			name:    "thread added before the position",
			threads: 3, interruptedAt: 2, add: "thread_00_NEW",
			wantRead:   4,
			wantStored: []string{"hello from 0", "hello from 1", "hello from 2", "added"},
		},
		{
			name:    "thread added after the position",
			threads: 3, interruptedAt: 1, add: "thread_02_NEW",
			wantResumed: true,
			wantRead:    3,
			wantStored:  []string{"hello from 0", "hello from 1", "hello from 2", "added"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			root := writeMultiThreadFixture(t, tc.threads)
			inbox := filepath.Join(root, "your_activity_across_facebook/messages/inbox")

			queryCtx := context.WithoutCancel(t.Context())
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			// The conversation is created before any of its messages.
			canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
				var n int
				require.NoError(st.DB().QueryRowContext(queryCtx, st.Rebind(
					`SELECT COUNT(*) FROM conversations WHERE source_conversation_id = ?`),
					fmt.Sprintf("inbox/thread_%02d_OK", tc.interruptedAt)).Scan(&n))
				return n > 0
			})
			_, err := ImportDYI(ctx, st, ImportOptions{
				Me: "test.user@facebook.messenger", RootDir: root, AttachmentsDir: t.TempDir(),
			})
			require.ErrorIs(err, context.Canceled)
			require.True(canceled())
			require.Len(storedBodies(t, st), tc.interruptedAt, "the interrupted thread must be unread")

			if tc.remove != "" {
				require.NoError(os.RemoveAll(filepath.Join(inbox, tc.remove)))
			}
			if tc.add != "" {
				dir := filepath.Join(inbox, tc.add)
				require.NoError(os.Mkdir(dir, 0o755))
				writeMessengerFile(t, dir, messengerJSON(
					`{"sender_name":"Alice","timestamp_ms":1700000000000,"content":"added"}`))
			}

			summary := importFixture(t, st, root)
			assert.Equal(tc.wantResumed, summary.WasResumed)
			assert.Equal(tc.wantRead, summary.ThreadsProcessed)
			assert.Equal(tc.wantStored, storedBodies(t, st))
		})
	}
}
