package beeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/testutil"
)

// budgetTestChat builds a single-network chat with n messages starting at base.
func budgetTestChat(id string, n int, base time.Time) *fakeChat {
	ch := &fakeChat{
		ID: id, AccountID: "signal", Network: "Signal", Title: id, Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	for i := range n {
		ch.Msgs = append(ch.Msgs, fakeMsg{
			ID: id + "-" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "msg " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	return ch
}

func stopAfterMessagePages(f *fakeBeeper, n int) func() bool {
	return func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.pagesServed >= n
	}
}

func countBeeperMessages(t *testing.T, imp *Importer) int {
	t.Helper()
	var n int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&n))
	return n
}

func TestImportStopsAtChatBoundaryAndHoldsWatermark(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(budgetTestChat("!one:beeper.local", 5, base))
	f.addChat(budgetTestChat("!two:beeper.local", 5, base.Add(time.Hour)))
	f.addChat(budgetTestChat("!three:beeper.local", 5, base.Add(2*time.Hour)))
	imp, st, done := newTestImporter(t, f)
	defer done()

	// Stop after the first chat's backfill page, leaving later chats discoverable.
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", ShouldStop: stopAfterMessagePages(f, 1)})
	require.NoError(err, "a stopped run completes normally")
	assert.True(sum.Stopped)
	assert.EqualValues(1, sum.ChatsProcessed)
	assert.Equal(5, countBeeperMessages(t, imp))

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	assert.Equal("completed", run.Status)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ListWatermark, "a stopped run must not advance discovery past unvisited chats")
	assert.Empty(state.LastTailScan)
	stopped, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.False(stopped.LastSyncAt.Valid, "a stopped run must not advance source freshness")

	sum, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(sum.Stopped)
	assert.Equal(15, countBeeperMessages(t, imp), "the next run visits the chats the stopped run skipped")
	finished, err := st.GetSourceByID(src.ID)
	require.NoError(err)
	assert.True(finished.LastSyncAt.Valid, "a complete pass advances source freshness")
}

func TestImportResumesAfterMixedMediaFailures(t *testing.T) {
	t.Parallel()
	f := newFakeBeeper(t)
	chat := mediaChat()
	chat.Msgs[0].Attachments = append(chat.Msgs[0].Attachments, map[string]any{
		"id": "mxc://beeper.local/transient", "type": "img", "mimeType": "image/png", "fileName": "other.png",
	})
	f.addChat(chat)
	f.addChat(budgetTestChat("!later:beeper.local", 1, chat.LastActivity.Add(time.Hour)))
	f.setAssetError("mxc://beeper.local/photo1", http.StatusBadGateway, `{"message":"Media no longer exists","code":"SERVE_ASSET_ERROR"}`)
	f.setAssetError("mxc://beeper.local/transient", http.StatusBadGateway, `{"message":"temporary failure"}`)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := mediaImportOptions(t)
	opts.ShouldStop = stopAfterMessagePages(f, 1)

	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.True(t, first.Stopped)
	assert.EqualValues(t, 1, first.AttachmentsUnavailable)
	assert.EqualValues(t, 1, first.AttachmentsPending)
	assert.EqualValues(t, 1, first.Errors)
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(t, err)
	assert.False(t, src.LastSyncAt.Valid)
	assert.Equal(t, 1, countBeeperMessages(t, imp))

	opts.ShouldStop = nil
	second, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.False(t, second.Stopped)
	assert.Equal(t, 2, countBeeperMessages(t, imp))
	src, err = st.GetSourceByID(src.ID)
	require.NoError(t, err)
	assert.True(t, src.LastSyncAt.Valid)
	var unavailable, pending int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE attachment_state = 'unavailable'`).Scan(&unavailable))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE attachment_state = 'failed'`).Scan(&pending))
	assert.Equal(t, 1, unavailable)
	assert.Equal(t, 1, pending)
	var itemErrors int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sync_run_items WHERE error_kind = 'beeper_media_error'`).Scan(&itemErrors))
	assert.Positive(t, itemErrors)
}

func TestStoppedImportUpdatesTouchedConversationStats(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	f.addChat(budgetTestChat("!stats:beeper.local", 50, time.Now().Add(-48*time.Hour)))
	imp, st, done := newTestImporter(t, f)
	defer done()
	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", ShouldStop: stopAfterMessagePages(f, 1),
	})
	require.NoError(err)
	require.True(sum.Stopped)
	var count int
	var preview string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT message_count, COALESCE(last_message_preview, '') FROM conversations`).Scan(&count, &preview))
	assert.Equal(20, count, "the stopped run exposes its committed page in conversation lists")
	assert.Equal("msg 49", preview)
}

func TestImportStopDuringConversationStatsCompletesSync(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to cancel during conversation stats")
	for _, budgetExpiry := range []bool{false, true} {
		name := "yield"
		if budgetExpiry {
			name = "budget expiry"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				f := newFakeBeeper(t)
				chat := budgetTestChat("!stats-yield:beeper.local", 2, time.Now().Add(-24*time.Hour))
				f.addChat(chat)
				imp, st := newHandlerTestImporter(t, f)
				st.DB().SetMaxOpenConns(1)

				_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
				require.NoError(err)
				source, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
				require.NoError(err)

				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				statsStarted := make(chan struct{})
				var startOnce sync.Once
				var stopAt time.Time
				conn, err := st.DB().Conn(t.Context())
				require.NoError(err)
				err = conn.Raw(func(driverConn any) error {
					sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
					require.True(ok, "driver connection is SQLite")
					return sqliteConn.RegisterFunc("wait_for_beeper_stats_yield", func() (int, error) {
						startOnce.Do(func() { close(statsStarted) })
						if !stopAt.IsZero() {
							timer := time.NewTimer(time.Until(stopAt))
							defer timer.Stop()
							<-timer.C
							return 0, errors.New("conversation stats interrupted at scheduled budget boundary")
						}
						<-ctx.Done()
						return 0, nil
					}, true)
				})
				require.NoError(err)
				require.NoError(conn.Close())
				_, err = st.DB().ExecContext(t.Context(), `
				CREATE TRIGGER wait_during_beeper_stats
				BEFORE UPDATE OF message_count ON conversations
				WHEN NEW.message_count != OLD.message_count
				BEGIN
					SELECT wait_for_beeper_stats_yield();
				END
			`)
				require.NoError(err)
				f.appendMsg(chat.ID, fakeMsg{
					ID: "!stats-yield:beeper.local-2", SortKey: 2,
					Timestamp: time.Now().Add(-23 * time.Hour),
					Text:      "new message",
					SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
				})

				type importResult struct {
					sum *ImportSummary
					err error
				}
				resultCh := make(chan importResult, 1)
				options := ImportOptions{AccountID: "signal"}
				if budgetExpiry {
					stopAt = time.Now().Add(time.Second)
					options.StopAt = stopAt
				} else {
					options.ShouldStop = func() bool {
						return ctx.Err() != nil
					}
				}
				go func() {
					sum, importErr := imp.Import(ctx, options)
					resultCh <- importResult{sum: sum, err: importErr}
				}()
				select {
				case <-statsStarted:
				case <-time.After(10 * time.Second):
					require.FailNow("conversation stats update did not reach cancellation trigger")
				}
				if !budgetExpiry {
					cancel()
				}
				var result importResult
				select {
				case result = <-resultCh:
				case <-time.After(10 * time.Second):
					require.FailNow("stop during conversation stats did not stop the scheduled import")
				}
				require.NoError(result.err, "stopping during local maintenance completes the sync normally")
				require.NotNil(result.sum)
				assert.True(result.sum.Stopped)
				run, err := st.GetLastSuccessfulSync(source.ID)
				require.NoError(err)
				assert.Equal("completed", run.Status)
				_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER wait_during_beeper_stats`)
				require.NoError(err)

				_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
				require.NoError(err, "the next scheduled run resumes after the stats pass was deferred")
				assert.Equal(3, countBeeperMessages(t, imp))
				var count int
				var preview string
				require.NoError(st.DB().QueryRowContext(t.Context(), `
				SELECT message_count, COALESCE(last_message_preview, '') FROM conversations
			`).Scan(&count, &preview))
				assert.Equal(3, count, "the resumed run must recompute stats after the prior stats pass yielded")
				assert.Equal("new message", preview,
					"the resumed run must refresh the conversation preview after the prior stats pass yielded")
			})
		})
	}
}

func TestQuietRosterStatsBudgetExpiryCompletesMessageSync(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to expire the budget during quiet-roster stats")
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assertions := assert.New(t)
		f := newFakeBeeper(t)
		quiet := mediaChat()
		f.addChat(quiet)
		active := mediaChat()
		active.ID = "!active-roster-stats:beeper.local"
		active.LastActivity = time.Now().UTC()
		active.Msgs = nil
		f.addChat(active)
		imp, st := newHandlerTestImporter(t, f)
		st.DB().SetMaxOpenConns(1)
		_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(err)
		source, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
		require.NoError(err)
		staleSourceSync := time.Date(1990, time.January, 1, 0, 0, 0, 0, time.UTC)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET last_sync_at = ? WHERE id = ?`), staleSourceSync, source.ID)
		require.NoError(err)
		var conversationID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM conversations
		WHERE source_id = ? AND source_conversation_id = ?`), source.ID, quiet.ID).Scan(&conversationID))
		require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: "{}", Valid: true}))
		f.mu.Lock()
		quiet.Participants = append(quiet.Participants, map[string]any{
			"id": "@signal_bob:beeper.local", "fullName": "Bob",
		})
		f.mu.Unlock()

		statsStarted := make(chan struct{})
		var startOnce sync.Once
		var stopAt time.Time
		conn, err := st.DB().Conn(t.Context())
		require.NoError(err)
		err = conn.Raw(func(driverConn any) error {
			sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
			require.True(ok, "driver connection is SQLite")
			return sqliteConn.RegisterFunc("wait_for_quiet_roster_stats", func() (int, error) {
				startOnce.Do(func() { close(statsStarted) })
				timer := time.NewTimer(time.Until(stopAt))
				defer timer.Stop()
				<-timer.C
				return 0, errors.New("quiet-roster stats reached the scheduled budget boundary")
			}, true)
		})
		require.NoError(err)
		require.NoError(conn.Close())
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER wait_during_quiet_roster_stats
		BEFORE UPDATE OF participant_count ON conversations
		WHEN NEW.participant_count != OLD.participant_count
		BEGIN
			SELECT wait_for_quiet_roster_stats();
		END`)
		require.NoError(err)
		defer func() {
			_, dropErr := st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS wait_during_quiet_roster_stats`)
			require.NoError(dropErr)
		}()

		stopAt = time.Now().Add(10 * time.Second)
		type importResult struct {
			sum *ImportSummary
			err error
		}
		resultCh := make(chan importResult, 1)
		go func() {
			sum, importErr := imp.Import(t.Context(), ImportOptions{
				AccountID: "signal", NoMedia: true, StopAt: stopAt,
			})
			resultCh <- importResult{sum: sum, err: importErr}
		}()
		select {
		case <-statsStarted:
		case result := <-resultCh:
			require.FailNow("quiet roster import ended before its stats refresh", "error: %v", result.err)
		case <-time.After(15 * time.Second):
			require.FailNow("quiet roster stats refresh did not reach the budget trigger")
		}
		var result importResult
		select {
		case result = <-resultCh:
		case <-time.After(30 * time.Second):
			require.FailNow("scheduled quiet-roster stats expiry did not finalize the import")
		}
		require.NoError(result.err, "optional stats expiry must not fail completed message work")
		require.NotNil(result.sum)
		assertions.False(result.sum.Stopped, "message sync completed before optional roster maintenance")
		assertions.Zero(result.sum.Errors)
		state := latestBeeperState(t, imp)
		require.NotNil(state.Chats[quiet.ID])
		assertions.NotEmpty(state.Chats[quiet.ID].RosterRetryAfter, "interrupted stats refresh must persist backoff")
		ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
		require.NoError(err)
		assertions.Equal([]string{quiet.ID}, ids, "the incomplete stats refresh must remain pending for retry")
		run, err := st.GetLastSuccessfulSync(source.ID)
		require.NoError(err)
		assertions.Equal("completed", run.Status)
		src, err := st.GetSourceByID(source.ID)
		require.NoError(err)
		assertions.True(src.LastSyncAt.Valid, "optional roster work must not withhold message sync freshness")
		assertions.True(src.LastSyncAt.Time.After(staleSourceSync), "the budget-expired sync must advance the stale source timestamp")
	})
}

// serial: changes routeProbeTimeout.
func TestQuietRosterRepairWritesOutlastProbeTimeout(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite function to slow quiet-roster writes")
	synctest.Test(t, func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		f := newFakeBeeper(t)
		quiet := mediaChat()
		f.addChat(quiet)
		active := mediaChat()
		active.ID = "!active-slow-roster:beeper.local"
		active.LastActivity = time.Now().UTC()
		active.Msgs = nil
		f.addChat(active)
		imp, st := newHandlerTestImporter(t, f)
		st.DB().SetMaxOpenConns(1)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}
		_, err := imp.Import(t.Context(), opts)
		requirements.NoError(err)
		source, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET metadata = '{}'
			WHERE source_id = ? AND source_conversation_id = ?`), source.ID, quiet.ID)
		requirements.NoError(err)
		f.mu.Lock()
		quiet.Participants = append(quiet.Participants, map[string]any{
			"id": "@signal_bob:beeper.local", "fullName": "Bob",
		})
		f.mu.Unlock()

		oldTimeout := routeProbeTimeout
		routeProbeTimeout = 50 * time.Millisecond
		t.Cleanup(func() { routeProbeTimeout = oldTimeout })
		conn, err := st.DB().Conn(t.Context())
		requirements.NoError(err)
		err = conn.Raw(func(driverConn any) error {
			sqliteConn, ok := driverConn.(*sqlite3.SQLiteConn)
			requirements.True(ok, "driver connection is SQLite")
			return sqliteConn.RegisterFunc("slow_quiet_roster_write", func() int {
				// Hold the roster write open past the probe deadline it must outlast.
				timer := time.NewTimer(4 * routeProbeTimeout)
				defer timer.Stop()
				<-timer.C
				return 0
			}, false)
		})
		requirements.NoError(err)
		requirements.NoError(conn.Close())
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER slow_quiet_roster_write
			AFTER INSERT ON conversation_participants
			BEGIN
				SELECT slow_quiet_roster_write();
			END`)
		requirements.NoError(err)
		defer func() {
			_, dropErr := st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS slow_quiet_roster_write`)
			requirements.NoError(dropErr)
		}()

		// Fake time advances during the slow writes, after the in-process probe finishes.
		start := time.Now()
		_, err = imp.Import(t.Context(), opts)
		requirements.NoError(err)
		assertions.Greater(time.Since(start), routeProbeTimeout, "roster writes outlast the provider probe timeout")
		ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
		requirements.NoError(err)
		assertions.Empty(ids, "the probe timeout bounds the provider request, not the roster writes")
		assertions.Len(rosterMembers(t, st, source.ID, quiet.ID), 3)
	})
}

func TestImportStopsBeforeStaleRederivationWhenBudgetIsSpent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal",
		StopAt:    time.Now().Add(-time.Second),
	})
	require.NoError(err, "an exhausted scheduled budget yields normally")
	require.NotNil(sum)
	assert.True(sum.Stopped)

	src, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	var runs int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM sync_runs WHERE source_id = ?`,
	), src.ID).Scan(&runs))
	assert.Zero(runs, "a stopped setup phase must not start a sync run")
	assert.Empty(f.requests(), "a stopped setup phase must not call Beeper")
}

func TestImportStopsAtBackfillPageBoundary(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(budgetTestChat("!big:beeper.local", 60, base))
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", ShouldStop: stopAfterMessagePages(f, 1)})
	require.NoError(err)
	assert.True(sum.Stopped)
	assert.Equal(f.pageSize, countBeeperMessages(t, imp), "stopped after one backfill page")

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotNil(state.Chats["!big:beeper.local"])
	assert.False(state.Chats["!big:beeper.local"].Done, "stopped backfill stays resumable")

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Equal(60, countBeeperMessages(t, imp))
}

func TestImportStopsAfterIncrementalPageAndResumesFromCursor(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	chat := budgetTestChat("!incremental:beeper.local", 2, base)
	f.addChat(chat)
	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	for i := range 6 {
		f.appendMsg(chat.ID, fakeMsg{
			ID: chat.ID + "-new-" + strconv.Itoa(i), SortKey: i + 2,
			Timestamp: base.Add(time.Duration(i+2) * time.Minute),
			Text:      "new message " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	f.pageSize = 2
	f.resetRequests()
	f.mu.Lock()
	f.pagesServed = 0
	f.mu.Unlock()

	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", ShouldStop: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.pagesServed >= 1
		},
	})
	require.NoError(err, "cooperative stop completes the scheduled run")
	assert.True(sum.Stopped)
	assert.Equal(4, countBeeperMessages(t, imp), "one incremental page is persisted")

	state := latestBeeperState(t, imp)
	require.NotNil(state.Chats[chat.ID])
	assert.Equal("3", state.Chats[chat.ID].Newest, "the page cursor is checkpointed before yielding")
	assert.NotContains(strings.Join(f.requests(), "\n"), "direction=before",
		"a stopped incremental pass skips reconciliation")

	sum, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(sum.Stopped)
	assert.Equal(8, countBeeperMessages(t, imp), "the next run resumes after the checkpointed page")
}

// handlerTransport serves requests in process, so a synctest bubble sees a
// blocked provider request as durably blocked and advances its fake clock.
type handlerTransport http.HandlerFunc

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h(rec, r)
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

func TestImportBudgetCancelsBlockedMessagePageAndResumes(t *testing.T) {
	t.Parallel()
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	chat := budgetTestChat("!deadline:beeper.local", 2, base)
	f.addChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	first, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(t, err)
	f.mu.Lock()
	chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_added:beeper.local"})
	f.mu.Unlock()
	f.appendMsg(chat.ID, fakeMsg{
		ID: chat.ID + "-new", SortKey: 2, Timestamp: base.Add(2 * time.Minute),
		Text: "new message", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	started := make(chan struct{})
	f.mu.Lock()
	f.blockMessageListChatID = chat.ID
	f.messageListStarted = started
	f.mu.Unlock()

	// The fake clock only moves once the import blocks, so setup time cannot spend the budget.
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", StopAt: start.Add(30 * time.Second)})
		require.NoError(t, err, "a spent request budget completes as resumable work")
		assert.True(t, sum.Stopped)
		assert.Equal(t, 30*time.Second, time.Since(start), "the request context cancels at the scheduled budget")
	})
	require := require.New(t)
	assert := assert.New(t)
	select {
	case <-started:
	default:
		require.FailNow("scheduled import did not enter the blocked provider request")
	}
	assert.Equal(2, countBeeperMessages(t, imp), "the interrupted page must not advance its cursor")
	work := latestBeeperState(t, imp).Chats[chat.ID].RosterWork
	require.NotNil(work, "finished roster work waits for the message turn")
	assert.Equal("done", work.Phase)
	added := participantForBeeperUser(t, st, "@signal_added:beeper.local")
	assert.Contains(rosterMembers(t, st, first.SourceID, chat.ID), added)
	unresolved, err := st.ListUnresolvedConversationIDs(t.Context(), first.SourceID)
	require.NoError(err)
	assert.NotContains(unresolved, chat.ID)
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(sum.Stopped)
	assert.Equal(3, countBeeperMessages(t, imp), "the next run resumes the interrupted page")
	assert.Equal("done", latestBeeperState(t, imp).Chats[chat.ID].RosterWork.Phase, "roster proof stays after messages advance")
}

func TestImportMessageTurnSkipsTruncatedRosterDetail(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaGroupChat(4)
	chat.ParticipantsTotalUnknown = true
	f.addChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	opts := mediaImportOptions(t)
	opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 5}
	opts.NoMedia = true
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(sum.SourceID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	oldID := participantForBeeperUser(t, st, "@signal_member2:beeper.local")
	f.mu.Lock()
	chat.Participants[3] = map[string]any{"id": "@signal_replacement:beeper.local"}
	f.mu.Unlock()
	work := state.Chats[chat.ID].RosterWork
	require.True(work.Verified)
	work.MemberFirst = false
	work.Phase = "matching"
	work.Next = 1
	blob, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, run.ID)
	require.NoError(err)
	f.appendMsg(chat.ID, fakeMsg{ID: "message-turn", SortKey: 10, Timestamp: time.Now(), SenderID: "@signal_member0:beeper.local", Text: "new"})
	f.resetRequests()
	f.blockChatGetFor(chat.ID)
	imp = NewImporter(st, imp.client)
	synctest.Test(t, func(t *testing.T) {
		opts.StopAt = time.Now().Add(2 * time.Second)
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.False(sum.Stopped)
	})
	for _, request := range f.requests() {
		assert.NotContains(request, "/v1/chats/"+chat.ID+"?", "message turn fetched chat detail")
	}
	var messages int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = 'message-turn'`).Scan(&messages))
	assert.Equal(1, messages)

	f.mu.Lock()
	f.blockChatGetID = ""
	f.mu.Unlock()
	imp = NewImporter(st, imp.client)
	opts.StopAt = time.Time{}
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	work = latestBeeperState(t, imp).Chats[chat.ID].RosterWork
	assert.True(work.Verified)
	assert.Equal("done", work.Phase)
	unresolved, err := st.ListUnresolvedConversationIDs(t.Context(), sum.SourceID)
	require.NoError(err)
	assert.NotContains(unresolved, chat.ID)
	var convID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`), sum.SourceID, chat.ID).Scan(&convID))
	metadata, err := st.GetConversationMetadataContext(t.Context(), convID)
	require.NoError(err)
	var value struct {
		Route struct {
			MembershipComplete bool `json:"membership_complete"`
		} `json:"messaging_route"`
	}
	require.NoError(json.Unmarshal([]byte(metadata.String), &value))
	assert.True(value.Route.MembershipComplete)
	assert.Contains(rosterMembers(t, st, sum.SourceID, chat.ID), participantForBeeperUser(t, st, "@signal_replacement:beeper.local"))
	assert.NotContains(rosterMembers(t, st, sum.SourceID, chat.ID), oldID)
}

func TestImportStopsAfterReconcilePage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.pageSize = 2
	chat := budgetTestChat("!reconcile:beeper.local", 8, base)
	f.addChat(chat)
	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	f.resetRequests()
	f.mu.Lock()
	f.pagesServed = 0
	f.mu.Unlock()

	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", ShouldStop: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.pagesServed >= 2
		},
	})
	require.NoError(err)
	assert.True(sum.Stopped, "reconciliation yields at its page boundary")
	messagePages := 0
	for _, req := range f.requests() {
		if strings.HasSuffix(req, "/messages") || strings.Contains(req, "/messages?") {
			messagePages++
		}
	}
	assert.Equal(2, messagePages, "one incremental head check and one reconciliation page are fetched")
}

func TestImportStopsChatEnumerationAtPageBoundary(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.chatPageSize = 1
	for i := range 4 {
		f.addChat(budgetTestChat("!enumerate"+strconv.Itoa(i)+":beeper.local", 2, base.Add(time.Duration(i)*time.Hour)))
	}
	imp, _, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", ShouldStop: func() bool {
			for _, request := range f.requests() {
				if strings.HasPrefix(request, "/v1/chats/search?") {
					return true
				}
			}
			return false
		},
	})
	require.NoError(err, "stopping enumeration completes the scheduled run")
	assert.True(sum.Stopped)
	assert.Zero(sum.ChatsProcessed)
	assert.Zero(countBeeperMessages(t, imp))

	searchPages := 0
	for _, req := range f.requests() {
		if strings.HasPrefix(req, "/v1/chats/search?") {
			searchPages++
		}
	}
	assert.Equal(1, searchPages, "enumeration yields before fetching another page")
}

// serial: changes tailScanInterval.
func TestImportResumesTailProbeAfterBudgetStop(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	base := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	chat := budgetTestChat("!tailprobe:beeper.local", 6, base)
	chat.TailCountdown = true
	for i := range chat.Msgs {
		chat.Msgs[i].IsHidden = true
	}
	f.addChat(chat)
	imp, _, done := newTestImporter(t, f)
	defer done()
	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	state := latestBeeperState(t, imp)
	require.True(state.Chats[chat.ID].Done)

	f.mu.Lock()
	f.pagesServed = 0
	f.mu.Unlock()
	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", ShouldStop: func() bool {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.pagesServed >= 1
		},
	})
	require.NoError(err)
	assert.True(sum.Stopped, "the tail probe yields after a message page")
	state = latestBeeperState(t, imp)
	require.NotNil(state.Chats[chat.ID])
	assert.NotEmpty(state.Chats[chat.ID].TailProbeCursor, "the next run resumes at the next probe page")

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	state = latestBeeperState(t, imp)
	assert.Empty(state.Chats[chat.ID].TailProbeCursor, "a completed probe clears its temporary cursor")
}

func latestBeeperState(t *testing.T, imp *Importer) *SyncState {
	t.Helper()
	src, err := imp.store.GetOrCreateSource("beeper", "signal")
	require.NoError(t, err)
	run, err := imp.store.GetLastSuccessfulSync(src.ID)
	require.NoError(t, err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	return state
}

func TestImportRunsTailsBeforeBackfill(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.chatPageSize = 10 // newest-activity-first listing, like the live API
	tail := budgetTestChat("!tailchat:beeper.local", 3, now.Add(-30*24*time.Hour))
	f.addChat(tail)
	imp, _, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err, "first run finishes the tail chat's backfill")

	f.appendMsg(tail.ID, fakeMsg{
		ID: "!tailchat:beeper.local-new", SortKey: 100, Timestamp: now.Add(-3 * time.Hour),
		Text: "new tail message", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	f.addChat(budgetTestChat("!backlog:beeper.local", 30, now.Add(-2*time.Hour)))
	f.resetRequests()

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	tailAt, backlogAt := -1, -1
	for i, req := range f.requests() {
		if !strings.Contains(req, "/messages?") {
			continue
		}
		if tailAt < 0 && strings.Contains(req, "tailchat") {
			tailAt = i
		}
		if backlogAt < 0 && strings.Contains(req, "backlog") {
			backlogAt = i
		}
	}
	require.GreaterOrEqual(tailAt, 0, "tail chat was fetched")
	require.GreaterOrEqual(backlogAt, 0, "backlog chat was fetched")
	assert.Less(t, tailAt, backlogAt, "incremental tails run before history backfill")
}

// serial: changes tailScanInterval.
func TestImportTailScanProgressesAcrossBudgetedRuns(t *testing.T) {
	f := newFakeBeeper(t)
	imp, st := newHandlerTestImporter(t, f)
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		// Connections opened by the import own timers that must close inside the bubble.
		t.Cleanup(func() { require.NoError(st.Close()) })
		base := time.Now().Add(-40 * 24 * time.Hour).UTC().Truncate(time.Second)
		for i := range 4 {
			f.addChat(budgetTestChat("!quiet"+strconv.Itoa(i)+":beeper.local", 3, base.Add(time.Duration(i)*time.Hour)))
		}
		_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
		require.NoError(err, "first run finishes every chat and a tail scan")

		oldInterval := tailScanInterval
		tailScanInterval = 0
		t.Cleanup(func() { tailScanInterval = oldInterval })
		src, err := st.GetOrCreateSource("beeper", "signal")
		require.NoError(err)
		lastTailScan := func() string {
			run, err := st.GetLastSuccessfulSync(src.ID)
			require.NoError(err)
			state, err := LoadSyncState(run.CursorAfter.String)
			require.NoError(err)
			return state.LastTailScan
		}
		before := lastTailScan()
		time.Sleep(1100 * time.Millisecond)

		// Stop after three completed chats, then finish the remaining probe on the
		// next scheduled run.
		completedChats := 0
		budgetedRun := func() ImportOptions {
			completedChats = 0
			return ImportOptions{
				AccountID:  "signal",
				ShouldStop: func() bool { return completedChats >= 3 },
				Progress:   func(string) { completedChats++ },
			}
		}
		sum, err := imp.Import(t.Context(), budgetedRun())
		require.NoError(err)
		require.True(sum.Stopped)
		assert.Equal(before, lastTailScan(), "an unfinished tail scan is not recorded")

		sum, err = imp.Import(t.Context(), budgetedRun())
		require.NoError(err)
		assert.False(sum.Stopped, "the second run resumes the scan instead of restarting it")
		assert.NotEqual(before, lastTailScan(), "the scan completes across budgeted runs")
	})
}

// Every tick gets the same small budget. Completed chats must not consume
// that budget again while later chats still need their first visit.
func TestImportBudgetedCycleReachesEveryChat(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	base := time.Now().Add(-48 * time.Hour)
	for _, id := range []string{"!first:beeper.local", "!second:beeper.local", "!third:beeper.local"} {
		f.addChat(budgetTestChat(id, 2, base))
	}
	imp, _, done := newTestImporter(t, f)
	defer done()
	for tick := range 3 {
		completed := 0
		_, err := imp.Import(t.Context(), ImportOptions{
			AccountID:  "signal",
			ShouldStop: func() bool { return completed >= 1 },
			Progress:   func(string) { completed++ },
		})
		require.NoError(err)
		if tick == 0 {
			f.appendMsg("!first:beeper.local", fakeMsg{
				ID: "new-during-cycle", SortKey: 2, Timestamp: time.Now(),
				Text: "new activity", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
			})
		}
	}
	assert.Equal(6, countBeeperMessages(t, imp), "successive ticks reach every chat")
	assert.Equal(formatWatermark(base.Add(time.Minute)), latestBeeperState(t, imp).ListWatermark,
		"new activity on a skipped chat remains beyond the cycle watermark")
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Equal(7, countBeeperMessages(t, imp), "the next cycle imports new activity")
}

func TestImportCleanupDeadline(t *testing.T) {
	t.Parallel()
	for _, offset := range []time.Duration{2 * time.Minute, -time.Minute} {
		t.Run(offset.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				opts := ImportOptions{StopAt: time.Now().Add(offset)}
				cleanup, stop := opts.finalizeContext(ctx)
				defer stop()
				require.NoError(t, cleanup.Err(), "a stop still allows checkpoint cleanup")
				time.Sleep(stoppedImportFinalizeTimeout)
				synctest.Wait()
				require.ErrorIs(t, cleanup.Err(), context.DeadlineExceeded, "cleanup remains bounded")
			})
		})
	}
}

func TestImportLateStopRecordsCheckpointAndCompletion(t *testing.T) {
	testutil.SkipIfPostgres(t, "fake-clock timing requires local SQLite operations")
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := newFakeBeeper(t)
		chat := budgetTestChat("!late-stop:beeper.local", 2, time.Now().Add(-48*time.Hour))
		f.addChat(chat)
		f.addChat(budgetTestChat("!later-chat:beeper.local", 2, time.Now().Add(-72*time.Hour)))
		imp, st := newHandlerTestImporter(t, f)
		t.Cleanup(func() { require.NoError(st.Close()) })
		sum, err := imp.Import(t.Context(), ImportOptions{
			AccountID: "signal", StopAt: time.Now().Add(time.Second),
			// Model a per-chat operation that returns after StopAt and
			// after more than 15 seconds of fake time.
			Progress: func(string) { time.Sleep(30 * time.Second) },
		})
		require.NoError(err, "a late stop must still record its result")
		require.True(sum.Stopped)
		run, err := st.GetLastSuccessfulSync(sum.SourceID)
		require.NoError(err)
		assert.Equal("completed", run.Status)
		assert.EqualValues(2, run.MessagesProcessed)
		state, err := LoadSyncState(run.CursorAfter.String)
		require.NoError(err)
		require.NotNil(state.Chats[chat.ID], "the final checkpoint must survive the late stop")
	})
}

func TestConversationStatsContextUsesCallerBudget(t *testing.T) {
	t.Parallel()
	outerAssert, outerRequire := assert.New(t), require.New(t)
	parent, cancelParent := context.WithTimeout(t.Context(), time.Hour)
	defer cancelParent()
	parentDeadline, ok := parent.Deadline()
	outerRequire.True(ok)

	manual, cancelManual := (ImportOptions{}).conversationStatsContext(parent)
	defer cancelManual()
	manualDeadline, ok := manual.Deadline()
	outerRequire.True(ok)
	outerAssert.Equal(parentDeadline, manualDeadline, "manual imports keep the caller's full budget")

	scheduledStopAt := time.Now().Add(30 * time.Minute)
	scheduled, cancelScheduled := (ImportOptions{Scheduled: true, StopAt: scheduledStopAt}).conversationStatsContext(parent)
	defer cancelScheduled()
	scheduledDeadline, ok := scheduled.Deadline()
	outerRequire.True(ok)
	outerAssert.Equal(scheduledStopAt, scheduledDeadline, "scheduled stats use the remaining scheduled budget")

	for name, makeOpts := range map[string]func() ImportOptions{
		"late":  func() ImportOptions { return ImportOptions{StopAt: time.Now().Add(-time.Minute)} },
		"yield": func() ImportOptions { return ImportOptions{ShouldStop: func() bool { return true }} },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				parent, cancelParent := context.WithTimeout(t.Context(), time.Hour)
				defer cancelParent()
				stopped, cancelStopped := makeOpts().conversationStatsContext(parent)
				defer cancelStopped()
				require.NoError(stopped.Err(), "stopped stats still get a usable cleanup window")
				deadline, ok := stopped.Deadline()
				require.True(ok)
				assert.InDelta(stoppedImportFinalizeTimeout.Seconds(), time.Until(deadline).Seconds(), 1,
					"stopped stats receive a fresh bounded window")
			})
		})
	}

	canceledParent, cancelCanceledParent := context.WithCancel(parent)
	cancelCanceledParent()
	canceled, cancelCanceled := (ImportOptions{Scheduled: true}).conversationStatsContext(canceledParent)
	defer cancelCanceled()
	outerRequire.ErrorIs(canceled.Err(), context.Canceled, "scheduler cancellation is not detached")
}

func TestImportBudgetAtCompletedChatStillAdvancesCycle(t *testing.T) {
	t.Parallel()
	f := newFakeBeeper(t)
	for _, id := range []string{"!one:beeper.local", "!two:beeper.local", "!three:beeper.local"} {
		f.addChat(budgetTestChat(id, 2, time.Now().Add(-48*time.Hour)))
	}
	imp, _, done := newTestImporter(t, f)
	defer done()
	for range 3 {
		f.mu.Lock()
		pages := f.pagesServed
		f.mu.Unlock()
		_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", ShouldStop: stopAfterMessagePages(f, pages+2)})
		require.NoError(t, err)
	}
	assert.Equal(t, 6, countBeeperMessages(t, imp), "a completed chat stays visited when cleanup notices the stop")
}

// saveBeeperState replaces the state that the last successful sync saved.
func saveBeeperState(t *testing.T, imp *Importer, state *SyncState) {
	t.Helper()
	src, err := imp.store.GetOrCreateSource("beeper", "signal")
	require.NoError(t, err)
	run, err := imp.store.GetLastSuccessfulSync(src.ID)
	require.NoError(t, err)
	blob, err := state.Marshal()
	require.NoError(t, err)
	_, err = imp.store.DB().ExecContext(t.Context(), imp.store.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, run.ID)
	require.NoError(t, err)
}
