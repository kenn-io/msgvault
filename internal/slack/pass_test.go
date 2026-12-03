package slack

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestInterruptedPublicSyncCompletesPass(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs = []*fakeConv{
		{ID: "C01", Name: "first", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "first original"}}},
		{ID: "C02", Name: "second", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "second original"}}},
		{ID: "C03", Name: "third", Kind: "public", Members: []string{"UME"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "third original"}}},
	}
	imp, opts := testImporter(t, f)
	now := tsBase.Add(24 * time.Hour)
	imp.now = func() time.Time { return now }
	initial, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	baseline, err := imp.store.GetLastSuccessfulSync(initial.SourceID)
	require.NoError(err)
	f.mu.Lock()
	for _, c := range f.convs {
		c.Msgs[0].Replies = []fakeMsg{{TS: ts(1500), ThreadTS: ts(1), User: "UME", Text: "late reply"}}
	}
	f.mu.Unlock()
	now = tsBase.Add(26 * time.Hour)
	completed := false
	for range 4 {
		ctx, cancel := context.WithCancel(t.Context())
		opts.Progress = func(line string) {
			if strings.HasPrefix(line, "conversation ") {
				cancel()
			}
		}
		resumed := NewImporter(imp.store, imp.client, opts.TeamID)
		resumed.checkpointMinInterval = 0
		resumed.now = func() time.Time { return now }
		_, err = resumed.Import(ctx, opts)
		cancel()
		if err == nil {
			completed = true
			break
		}
		require.ErrorIs(err, context.Canceled)
		now = now.Add(time.Minute)
	}
	require.True(completed, "three channels must finish a pass across bounded attempts")
	last, err := imp.store.GetLastSuccessfulSync(initial.SourceID)
	require.NoError(err)
	assert.Greater(last.ID, baseline.ID)
	var count int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(6, count, "the completed pass includes the late reply in every channel")

	// Completing a pass must release its visited set: the next pass discovers
	// replies that arrived in a channel already visited by the previous pass.
	f.mu.Lock()
	f.convs[0].Msgs[0].Replies = append(f.convs[0].Msgs[0].Replies,
		fakeMsg{TS: ts(1600), ThreadTS: ts(1), User: "UME", Text: "next pass reply"})
	f.mu.Unlock()
	now = tsBase.Add(28 * time.Hour)
	opts.Progress = nil
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(7, count)
}

func TestScheduledYieldKeepsRecoverableCheckpoint(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	imp, opts := testImporter(t, f)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	opts.Progress = func(line string) {
		if strings.HasPrefix(line, "conversation ") {
			cancel(jobctx.ErrYieldedToWaiter)
		}
	}
	sum, err := imp.Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)
	latest, err := imp.store.GetLatestSync(sum.SourceID)
	require.NoError(err)
	assert.Equal("cancelled", latest.Status, "scheduler handoffs are not failed imports")
	assert.Empty(latest.ErrorMessage.String)
	checkpoint, err := imp.store.GetLatestCheckpointedSync(sum.SourceID)
	require.NoError(err)
	assert.Equal(latest.ID, checkpoint.ID, "the next attempt must resume the handoff")
	assert.NotEmpty(checkpoint.CursorBefore.String)
}

func TestInterruptedPublicPassHonorsNewWorkOptions(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"limited", "no threads"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			f.scopes = "channels:read,channels:history,users:read,users:read.email"
			f.convs = []*fakeConv{
				{ID: "C01", Name: "first", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{
					{TS: ts(1), User: "UME", Text: "older", Replies: []fakeMsg{{TS: ts(3), ThreadTS: ts(1), User: "UME", Text: "reply"}}},
					{TS: ts(2), User: "UME", Text: "newer"},
				}},
				{ID: "C02", Name: "second", Kind: "public", Members: []string{"UME"}},
			}
			imp, opts := testImporter(t, f)
			if mode == "limited" {
				opts.Limit = 1
			} else {
				opts.NoThreads = true
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			opts.Progress = func(line string) {
				if strings.HasPrefix(line, "conversation ") {
					cancel()
				}
			}
			_, err := imp.Import(ctx, opts)
			require.ErrorIs(err, context.Canceled)
			opts.Limit, opts.NoThreads, opts.Progress = 0, false, nil
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			var count int
			require.NoError(imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
			assert.Equal(3, count, "the wider request must finish work left by the earlier visit")
		})
	}
}

func TestScheduledYieldPreservesFetchFailure(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs = append(f.convs, &fakeConv{ID: "C03", Name: "other", Kind: "public", Members: []string{"UME"}})
	f.failReplies[ts(5)] = true
	imp, opts := testImporter(t, f)
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	opts.Progress = func(line string) {
		if strings.HasPrefix(line, "conversation ") {
			cancel(jobctx.ErrYieldedToWaiter)
		}
	}
	sum, err := imp.Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)
	require.Positive(sum.FetchErrors)
	latest, err := imp.store.GetLatestSync(sum.SourceID)
	require.NoError(err)
	assert.Equal("failed", latest.Status)
	assert.Positive(latest.ErrorsCount)
	f.mu.Lock()
	delete(f.failReplies, ts(5))
	f.mu.Unlock()
	opts.Progress = nil
	_, err = imp.Import(t.Context(), opts)
	require.ErrorContains(err, "partial Slack sync", "the interrupted pass retains its earlier failure")
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var count int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		"SELECT COUNT(*) FROM messages WHERE source_message_id = ?"), "C01:"+ts(100)).Scan(&count))
	assert.Equal(1, count, "the next pass must retry failed channel visits")
}

func TestInterruptedPublicPassWithFetchFailureStillRefreshesHealthyChannels(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs = []*fakeConv{
		{ID: "C01", Name: "broken", Kind: "public", Members: []string{"UME"}, Msgs: []fakeMsg{
			{TS: ts(1), User: "UME", Text: "root", Replies: []fakeMsg{{TS: ts(2), ThreadTS: ts(1), User: "UME", Text: "reply"}}},
		}},
		{ID: "C02", Name: "healthy", Kind: "public", Members: []string{"UME"}},
		{ID: "C03", Name: "other", Kind: "public", Members: []string{"UME"}},
	}
	f.failReplies[ts(1)] = true
	imp, opts := testImporter(t, f)
	now := tsBase.Add(24 * time.Hour)
	// The failure persists through two passes. The healthy channel gains
	// activity between them and must be visited again despite that failure.
	for pass := range 2 {
		messageTS := ts(10)
		if pass > 0 {
			now = now.Add(2 * time.Hour)
			messageTS = ts(1500)
		}
		f.mu.Lock()
		f.convs[1].Msgs = append(f.convs[1].Msgs, fakeMsg{TS: messageTS, User: "UME", Text: "new activity"})
		if pass > 0 {
			f.convs[1].Msgs[0].Replies = []fakeMsg{{TS: ts(1501), ThreadTS: ts(10), User: "UME", Text: "late reply"}}
		}
		f.mu.Unlock()
		finished := false
		for range 4 {
			ctx, cancel := context.WithCancelCause(t.Context())
			opts.Progress = func(line string) {
				if strings.HasPrefix(line, "conversation ") {
					cancel(jobctx.ErrYieldedToWaiter)
				}
			}
			resumed := NewImporter(imp.store, imp.client, opts.TeamID)
			resumed.checkpointMinInterval = 0
			resumed.now = func() time.Time { return now }
			sum, err := resumed.Import(ctx, opts)
			cancel(nil)
			require.Error(err, "the pass contains a real fetch failure")
			latest, readErr := imp.store.GetLatestSync(sum.SourceID)
			require.NoError(readErr)
			assert.Equal("failed", latest.Status, "later handoffs must not hide this pass's fetch failure")
			state, readErr := imp.loadResumeState(t.Context(), sum.SourceID)
			require.NoError(readErr)
			if state.HistoryPass == nil {
				finished = true
				break
			}
			require.ErrorIs(err, context.Canceled)
			now = now.Add(time.Minute)
		}
		require.True(finished, "a failed pass must finish so healthy channels can refresh next pass")
		var count int
		require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
			"SELECT COUNT(*) FROM messages WHERE source_message_id = ?"), "C02:"+messageTS).Scan(&count))
		assert.Equal(1, count)
		if pass > 0 {
			require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
				"SELECT COUNT(*) FROM messages WHERE source_message_id = ?"), "C02:"+ts(1501)).Scan(&count))
			assert.Equal(1, count, "late replies must also refresh despite the persistent failure")
		}
	}
}

func TestInterruptedRefusalDoesNotStarveHealthyChannel(t *testing.T) {
	t.Parallel()
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,groups:read,groups:history,users:read,users:read.email"
	f.convs = []*fakeConv{
		{ID: "C01", Name: "broken", Kind: "private", Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "recovered"}}},
		{ID: "C02", Name: "healthy", Kind: "public", Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "hello"}}},
	}
	f.notInChannel["C01"] = true
	imp, opts := testImporter(t, f)
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		opts.Progress = func(string) { cancel() }
		_, err := imp.Import(ctx, opts)
		cancel()
		require.ErrorIs(t, err, context.Canceled)
	}
	var count int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C02:"+ts(1)).Scan(&count))
	assert.Equal(t, 1, count)
	f.mu.Lock()
	f.convs[1].Msgs = append(f.convs[1].Msgs, fakeMsg{TS: ts(1500), User: "UME", Text: "new activity"})
	f.mu.Unlock()
	imp.now = func() time.Time { return tsBase.Add(26 * time.Hour) }
	// Finish the interrupted pass and report its saved refusal before starting
	// a new pass, where both channels get another turn.
	opts.Progress = nil
	_, err := imp.Import(t.Context(), opts)
	require.ErrorContains(t, err, "partial Slack sync: 1 fetch error(s)")
	refusals := 0
	for range 2 {
		ctx, cancel := context.WithCancel(t.Context())
		opts.Progress = func(string) { cancel() }
		sum, err := imp.Import(ctx, opts)
		cancel()
		require.ErrorIs(t, err, context.Canceled)
		refusals += len(sum.RefusedChannels)
	}
	assert.Equal(t, 1, refusals)
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C02:"+ts(1500)).Scan(&count))
	assert.Equal(t, 1, count, "healthy channels must refresh while a refusal persists")
	f.mu.Lock()
	delete(f.notInChannel, "C01")
	f.mu.Unlock()
	opts.Progress = nil
	_, err = imp.Import(t.Context(), opts)
	require.ErrorContains(t, err, "partial Slack sync: 1 fetch error(s)")
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+ts(1)).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestFinalCheckpointYieldPreservesEarlierFetchFailure(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to cancel the final checkpoint")
	require := require.New(t)
	assert := assert.New(t)
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs = append(f.convs, &fakeConv{ID: "C03", Name: "other", Kind: "public", Members: []string{"UME"}})
	f.failReplies[ts(5)] = true
	imp, opts := testImporter(t, f)
	firstCtx, firstCancel := context.WithCancelCause(t.Context())
	defer firstCancel(nil)
	opts.Progress = func(line string) {
		if strings.HasPrefix(line, "conversation ") {
			firstCancel(jobctx.ErrYieldedToWaiter)
		}
	}
	first, err := imp.Import(firstCtx, opts)
	require.ErrorIs(err, context.Canceled)
	require.Positive(first.FetchErrors)

	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	imp.store.DB().SetMaxOpenConns(1)
	conn, err := imp.store.DB().Conn(t.Context())
	require.NoError(err)
	err = conn.Raw(func(driverConn any) error {
		sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
		require.True(ok, "cancellation trigger requires SQLite")
		return sqliteConn.RegisterFunc("yield_final_checkpoint", func() int {
			cancel(jobctx.ErrYieldedToWaiter)
			return 0
		}, false)
	})
	require.NoError(err)
	require.NoError(conn.Close())
	// The first and per-channel checkpoints still contain history_pass.
	// Cancel only when the final checkpoint clears it after a failed pass.
	_, err = imp.store.DB().ExecContext(t.Context(), `CREATE TEMP TRIGGER yield_final_checkpoint
		BEFORE UPDATE OF cursor_before ON sync_runs
		WHEN NEW.status = 'running' AND json_extract(NEW.cursor_before, '$.history_pass') IS NULL
		BEGIN SELECT yield_final_checkpoint(); END`)
	require.NoError(err)
	opts.Progress = nil
	resumed, err := imp.Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)
	require.ErrorContains(err, "write sync checkpoint")
	assert.Zero(resumed.FetchErrors, "the failed fetch occurred in the previous attempt")
	latest, readErr := imp.store.GetLatestSync(first.SourceID)
	require.NoError(readErr)
	assert.Equal("failed", latest.Status)
	assert.Contains(latest.ErrorMessage.String, "fetch error", "the queued continuation must retain the pass failure")
	assert.ErrorContains(err, "fetch error", "the scheduler must receive the failure as well as the cancellation")
}

func TestScheduledYieldDuringFTSWrite(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "uses a SQLite authorizer to interrupt the FTS write")
	for _, tc := range []struct {
		name       string
		failFTS    bool
		wantStatus string
		wantErrors int
	}{
		{name: "yield during write", wantStatus: "cancelled"},
		{name: "independent failure before yield", failFTS: true, wantStatus: "failed", wantErrors: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := testWorkspace(t)
			f.scopes = "channels:read,channels:history,users:read,users:read.email"
			f.convs = []*fakeConv{{ID: "C01", Name: "general", Kind: "public", Members: []string{"UME"},
				Msgs: []fakeMsg{{TS: ts(1), User: "UME", Text: "recoverable message"}}}}
			imp, opts := testImporter(t, f)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			var reachedFTS atomic.Bool
			imp.store.DB().SetMaxOpenConns(1)
			conn, err := imp.store.DB().Conn(t.Context())
			require.NoError(err)
			require.NoError(conn.Raw(func(driverConn any) error {
				sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
				require.True(ok)
				sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
					if action == sqlite3.SQLITE_INSERT && table == "messages_fts" && reachedFTS.CompareAndSwap(false, true) {
						if tc.failFTS {
							return sqlite3.SQLITE_DENY
						}
						cancel(jobctx.ErrYieldedToWaiter)
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}))
			require.NoError(conn.Close())
			if tc.failFTS {
				// A genuine index failure remains visible when the scheduler
				// subsequently yields after the message has been archived.
				opts.Progress = func(line string) {
					if strings.HasPrefix(line, "conversation ") {
						cancel(jobctx.ErrYieldedToWaiter)
					}
				}
			}

			sum, err := imp.Import(ctx, opts)
			require.ErrorIs(err, context.Canceled)
			require.True(reachedFTS.Load(), "the interruption must occur at the FTS write")
			assert.Equal(tc.wantErrors, sum.Errors)
			latest, err := imp.store.GetLatestSync(sum.SourceID)
			require.NoError(err)
			assert.Equal(tc.wantStatus, latest.Status)
			assert.Equal(int64(tc.wantErrors), latest.ErrorsCount)
			checkpoint, err := imp.store.GetLatestCheckpointedSync(sum.SourceID)
			require.NoError(err)
			assert.Equal(latest.ID, checkpoint.ID)
			if !tc.failFTS {
				assert.Empty(latest.ErrorMessage.String)
				_, err = imp.Import(t.Context(), opts)
				require.NoError(err)
				var matches int
				require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages_fts
					WHERE messages_fts MATCH 'recoverable'`).Scan(&matches))
				assert.Equal(1, matches, "the continuation must index the interrupted message")
			}
		})
	}
}

func TestCancelDuringThreadDrainAdvancesHistoryPages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	// Five threaded roots span two history pages (pageSize 3: newest 3 on
	// page 1, oldest 2 on the final page). Use timestamps well behind now so
	// the incremental overlap window never overlaps the initial backfill.
	f := newFakeSlack(t)
	f.pageSize = 3
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	roots := []string{ts(10), ts(20), ts(30), ts(40), ts(50)}
	msgs := make([]fakeMsg, 0, len(roots))
	for i, rootTS := range roots {
		msgs = append(msgs, fakeMsg{
			TS: rootTS, User: "UME", Text: "root",
			Replies: []fakeMsg{
				{TS: ts(100 + i*10), ThreadTS: rootTS, User: "UME", Text: "reply"},
			},
		})
	}
	f.convs = []*fakeConv{{
		ID: "C01", Name: "busy", Kind: "public", Members: []string{"UME"},
		Msgs: msgs,
	}}

	imp, opts := testImporter(t, f)
	now := tsBase.Add(24 * time.Hour)

	var initialHistoryPages []string
	servedReplies := map[string]int{}
	var sourceID int64

	completed := false
	for attempt := 1; attempt <= 8; attempt++ {
		ctx, cancel := context.WithCancelCause(t.Context())
		replyCallsThisRun := 0
		f.mu.Lock()
		f.onHistoryReq = func(channelID, cursor, oldest string) {
			if channelID == "C01" && oldest == "" {
				initialHistoryPages = append(initialHistoryPages, cursor)
			}
		}
		f.onReplies = func(channelID, rootTS string) {
			if channelID != "C01" {
				return
			}
			replyCallsThisRun++
			if replyCallsThisRun == 2 {
				// Yield while draining the second thread of this run.
				cancel(jobctx.ErrYieldedToWaiter)
				return
			}
			servedReplies[rootTS]++
		}
		f.mu.Unlock()

		resumed := NewImporter(imp.store, imp.client, opts.TeamID)
		resumed.checkpointMinInterval = 0
		resumed.now = func() time.Time { return now }
		sum, err := resumed.Import(ctx, opts)
		cancel(nil)
		if sum != nil {
			sourceID = sum.SourceID
		}
		if err == nil {
			completed = true
			break
		}
		require.ErrorIs(err, context.Canceled)

		// Verify checkpoint state after the first yield (mid-drain of page 1)
		// and after the yield on the final page (attempt 3).
		state, loadErr := resumed.loadResumeState(t.Context(), sourceID)
		require.NoError(loadErr)
		cs := state.EnsureConv("C01")
		if attempt == 1 {
			assert.Equal("3", cs.BackfillCursor,
				"page 1 cursor must advance before draining so resume does not replay page 1")
			assert.Len(cs.PendingThreads, 2, "completed root must not remain in pending_threads")
		}
		if attempt == 3 {
			assert.True(cs.Done, "final page must complete the initial window before draining its threads")
			assert.Empty(cs.BackfillCursor)
			assert.Empty(cs.BackfillLatest)
			assert.Len(cs.PendingThreads, 2, "final page roots must be queued after draining page 1's last root")
		}
		if attempt == 4 {
			assert.True(cs.Done)
			assert.Len(cs.PendingThreads, 1, "completed root on final page must stay completed")
		}
		now = now.Add(time.Minute)
	}

	require.True(completed, "repeated yields during thread drain must converge instead of replaying page 1")
	assert.Equal([]string{"", "3"}, initialHistoryPages,
		"each backfill history page must be fetched once")
	for _, rootTS := range roots {
		assert.Equal(1, servedReplies[rootTS],
			"completed root %s must not be re-drained after resume", rootTS)
	}
	var count int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(10, count, "all 5 roots and 5 replies must be archived")
}

func TestCancelDuringCatchUpThreadDrainAdvancesPages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeSlack(t)
	f.pageSize = 3
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	roots := []string{ts(10), ts(20), ts(30), ts(40), ts(50)}
	msgs := make([]fakeMsg, 0, len(roots))
	for i, rootTS := range roots {
		msgs = append(msgs, fakeMsg{
			TS: rootTS, User: "UME", Text: "root",
			Replies: []fakeMsg{
				{TS: ts(100 + i*10), ThreadTS: rootTS, User: "UME", Text: "reply"},
			},
		})
	}
	f.convs = []*fakeConv{{
		ID: "C01", Name: "catchup", Kind: "public", Members: []string{"UME"},
		Msgs: msgs,
	}}

	imp, opts := testImporter(t, f)
	now := tsBase.Add(24 * time.Hour)
	imp.now = func() time.Time { return now }

	// Seed catch-up debt with a --no-threads initial backfill.
	noThreads := opts
	noThreads.NoThreads = true
	sum, err := imp.Import(t.Context(), noThreads)
	require.NoError(err)
	sourceID := sum.SourceID

	var catchUpPages []string
	servedReplies := map[string]int{}
	now = now.Add(time.Hour)

	completed := false
	for attempt := 1; attempt <= 8; attempt++ {
		ctx, cancel := context.WithCancelCause(t.Context())
		replyCallsThisRun := 0
		f.mu.Lock()
		f.onHistoryReq = func(channelID, cursor, oldest string) {
			if channelID == "C01" && oldest == "" {
				catchUpPages = append(catchUpPages, cursor)
			}
		}
		f.onReplies = func(channelID, rootTS string) {
			if channelID != "C01" {
				return
			}
			replyCallsThisRun++
			if replyCallsThisRun == 2 {
				cancel(jobctx.ErrYieldedToWaiter)
				return
			}
			servedReplies[rootTS]++
		}
		f.mu.Unlock()

		resumed := NewImporter(imp.store, imp.client, opts.TeamID)
		resumed.checkpointMinInterval = 0
		resumed.now = func() time.Time { return now }
		_, err = resumed.Import(ctx, opts)
		cancel(nil)
		if err == nil {
			completed = true
			break
		}
		require.ErrorIs(err, context.Canceled)

		state, loadErr := resumed.loadResumeState(t.Context(), sourceID)
		require.NoError(loadErr)
		cs := state.EnsureConv("C01")
		if attempt == 1 {
			assert.Equal("3", cs.CatchUpCursor,
				"catch-up page 1 cursor must advance before draining its threads")
			assert.Len(cs.PendingThreads, 2)
		}
		if attempt == 3 {
			assert.False(cs.ThreadsPending, "final catch-up page must clear ThreadsPending before drain")
			assert.Empty(cs.CatchUpCursor)
			assert.Empty(cs.CatchUpLatest)
			assert.Len(cs.PendingThreads, 2)
		}
		if attempt == 4 {
			assert.False(cs.ThreadsPending)
			assert.Len(cs.PendingThreads, 1, "completed root on final catch-up page must stay completed")
		}
		now = now.Add(time.Minute)
	}

	require.True(completed, "repeated yields during catch-up thread drain must converge")
	assert.Equal([]string{"", "3"}, catchUpPages,
		"each catch-up history page must be fetched once")
	for _, rootTS := range roots {
		assert.Equal(1, servedReplies[rootTS],
			"completed catch-up root %s must not be re-drained after resume", rootTS)
	}
	var count int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(10, count, "all 5 roots and 5 replies must be archived")
}

func TestFinalPageYieldThenUnreadableRecoversThreadsWithSearch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	// Workspace has search:read (default fakeSlack scopes). A single-page
	// initial walk yields during its thread drain, then the next run finds
	// replies unreadable (channel_not_found). Once access returns, the dropped
	// thread from that finalized initial page must still be recovered.
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "profile": map[string]any{"email": "me@example.com"}},
	}
	r1, r2 := ts(10), ts(20)
	reply1, reply2 := ts(100), ts(200)
	f.convs = []*fakeConv{{
		ID: "C01", Name: "general", Kind: "public", Members: []string{"UME"},
		Msgs: []fakeMsg{
			{TS: r1, User: "UME", Text: "first root", Replies: []fakeMsg{{TS: reply1, ThreadTS: r1, User: "UME", Text: "first reply"}}},
			{TS: r2, User: "UME", Text: "second root", Replies: []fakeMsg{{TS: reply2, ThreadTS: r2, User: "UME", Text: "second reply"}}},
		},
	}}

	imp, opts := testImporter(t, f)
	now := tsBase.Add(24 * time.Hour)
	imp.now = func() time.Time { return now }

	// Run 1: drain first root, yield on the second root of the final page.
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	calls := 0
	f.mu.Lock()
	f.onReplies = func(channelID, _ string) {
		if channelID != "C01" {
			return
		}
		calls++
		if calls == 2 {
			cancel(jobctx.ErrYieldedToWaiter)
		}
	}
	f.mu.Unlock()
	sum, err := imp.Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)
	state, err := imp.loadResumeState(t.Context(), sum.SourceID)
	require.NoError(err)
	cs := state.EnsureConv("C01")
	require.True(cs.Done, "test setup: final page must be finalized before drain yields")
	require.Len(cs.PendingThreads, 1, "test setup: second root must remain queued")

	// Run 2: replies become unreadable; drain drops the remaining queued root.
	f.mu.Lock()
	f.onReplies = nil
	f.unreadableReplies = map[string]bool{"C01": true}
	f.mu.Unlock()
	now = now.Add(time.Minute)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	// Run 3: access returns; the dropped root's reply must be recovered.
	f.mu.Lock()
	f.unreadableReplies = nil
	f.mu.Unlock()
	now = now.Add(time.Minute)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var n int
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+reply1).Scan(&n))
	assert.Equal(1, n, "the first root's reply must remain archived")
	require.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "C01:"+reply2).Scan(&n))
	assert.Equal(1, n, "the dropped root's reply must be recovered once access returns")
}
