package carddavrepo_test

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestCardDAVSyncRunLifecycle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	started, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{
		AccountID: carddavrecord.DefaultAccountID,
		Trigger:   carddavrepo.SyncTriggerManual,
		Full:      true,
	})
	require.NoError(err)
	assert.Equal(carddavrepo.SyncRunRunning, started.State)
	assert.Equal(carddavrepo.SyncTriggerManual, started.Trigger)
	assert.True(started.Full)
	assert.Nil(started.FinishedAt)

	_, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{
		AccountID: carddavrecord.DefaultAccountID,
		Trigger:   carddavrepo.SyncTriggerScheduled,
	})
	require.ErrorIs(err, carddavrepo.ErrSyncActive)

	status, err := carddavrepo.New(st.Core()).SyncStatus(ctx, carddavrecord.AllAccounts)
	require.NoError(err)
	require.NotNil(status.Active)
	assert.Equal(started.ID, status.Active.ID)

	finished, err := carddavrepo.New(st.Core()).FinishSyncRun(ctx, started.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunSucceeded,
		Books: 3, Created: 4, Updated: 5, Removed: 6,
	})
	require.NoError(err)
	assert.Equal(int64(3), finished.Books)
	assert.Equal(int64(4), finished.Created)
	assert.Equal(int64(5), finished.Updated)
	assert.Equal(int64(6), finished.Removed)
	assert.NotNil(finished.FinishedAt)
	assert.True(finished.FinishedAt.After(finished.StartedAt) || finished.FinishedAt.Equal(finished.StartedAt))

	status, err = carddavrepo.New(st.Core()).SyncStatus(ctx, carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Nil(status.Active)
	require.NotNil(status.Latest)
	assert.Equal(finished.ID, status.Latest.ID)
	require.NotNil(status.LatestSuccessful)
	assert.Equal(finished.ID, status.LatestSuccessful.ID)

	_, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, started.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunSucceeded,
	})
	require.ErrorIs(err, carddavrepo.ErrSyncRunTransition)
}

func TestCardDAVSyncRunConcurrentActiveClaim(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for range 2 {
		workers.Go(func() {
			<-start
			_, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
			results <- err
		})
	}
	close(start)
	workers.Wait()
	close(results)

	var successes, activeConflicts int
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, carddavrepo.ErrSyncActive):
			activeConflicts++
		default:
			require.NoError(err)
		}
	}
	assert.Equal(1, successes)
	assert.Equal(1, activeConflicts)
	var activeRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM carddav_sync_runs WHERE state = 'running'`).Scan(&activeRows))
	assert.Equal(1, activeRows)
}

func TestCardDAVSyncRunTerminalStatesRetainCounters(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	for _, tc := range []struct {
		name  string
		state carddavrepo.SyncRunState
	}{
		{name: "failed", state: carddavrepo.SyncRunFailed},
		{name: "cancelled", state: carddavrepo.SyncRunCancelled},
		{name: "partial", state: carddavrepo.SyncRunPartial},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerScheduled})
			require.NoError(err)
			finished, err := carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
				State: tc.state, Books: 7, Created: 8, Updated: 9, Removed: 10,
				ErrorCode: "remote_failure", ErrorMessage: "Safe public failure",
			})
			require.NoError(err)
			assert.Equal(tc.state, finished.State)
			assert.Equal(int64(7), finished.Books)
			assert.Equal(int64(8), finished.Created)
			assert.Equal(int64(9), finished.Updated)
			assert.Equal(int64(10), finished.Removed)
			assert.Equal("remote_failure", finished.ErrorCode)
		})
	}
}

func TestCardDAVSyncRunRejectsInvalidInputAndTransitions(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	_, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: "startup"})
	require.ErrorIs(err, carddavrepo.ErrSyncRunInvalid)
	run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)

	invalid := []carddavrepo.SyncRunFinish{
		{State: carddavrepo.SyncRunRunning},
		{State: carddavrepo.SyncRunFailed, Books: -1, ErrorCode: "remote_failure"},
		{State: carddavrepo.SyncRunFailed, ErrorCode: "Bad-Code"},
		{State: carddavrepo.SyncRunFailed},
		{State: carddavrepo.SyncRunSucceeded, ErrorCode: "remote_failure"},
	}
	for _, finish := range invalid {
		_, finishErr := carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, finish)
		require.ErrorIs(finishErr, carddavrepo.ErrSyncRunInvalid)
	}
	_, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID+99, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure",
	})
	require.ErrorIs(err, carddavrepo.ErrSyncRunNotFound)

	for _, input := range []struct {
		limit  int
		before *int64
	}{
		{limit: -1}, {limit: 101}, {limit: 1, before: new(int64(0))}, {limit: 1, before: new(int64(-1))},
	} {
		_, listErr := carddavrepo.New(st.Core()).ListSyncRuns(ctx, input.limit, input.before, carddavrecord.AllAccounts)
		require.ErrorIs(listErr, carddavrepo.ErrSyncRunInvalid)
	}
}

func TestCardDAVSyncRunPaginationPreservesPublicHistory(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	// Six completed runs and one active run leave a partial fourth page.
	const completed = 6
	ids := make([]int64, 0, completed)
	for range completed {
		run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
		require.NoError(err)
		ids = append(ids, run.ID)
		_, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{State: carddavrepo.SyncRunSucceeded})
		require.NoError(err)
	}
	active, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err)

	var terminalCount, activeCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM carddav_sync_runs WHERE state <> 'running'`)).Scan(&terminalCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM carddav_sync_runs WHERE state = 'running'`)).Scan(&activeCount))
	assert.Equal(completed, terminalCount)
	assert.Equal(1, activeCount)

	page1, err := carddavrepo.New(st.Core()).ListSyncRuns(ctx, 2, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(page1, 2)
	assert.Equal(active.ID, page1[0].ID)
	before := page1[1].ID
	page2, err := carddavrepo.New(st.Core()).ListSyncRuns(ctx, 2, &before, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(page2, 2)
	assert.Less(page2[0].ID, before)
	assert.NotEqual(page1[1].ID, page2[0].ID)
	assert.Equal(ids[len(ids)-1], page1[1].ID)

	wantIDs := []int64{active.ID}
	for _, id := range slices.Backward(ids) {
		wantIDs = append(wantIDs, id)
	}
	gotIDs := make([]int64, 0, len(wantIDs))
	var cursor *int64
	for {
		page, pageErr := carddavrepo.New(st.Core()).ListSyncRuns(ctx, 2, cursor, carddavrecord.AllAccounts)
		require.NoError(pageErr)
		if len(page) == 0 {
			break
		}
		for _, run := range page {
			gotIDs = append(gotIDs, run.ID)
		}
		next := page[len(page)-1].ID
		if cursor != nil {
			require.Less(next, *cursor)
		}
		cursor = &next
	}
	assert.Equal(wantIDs, gotIDs, "exclusive pagination must neither duplicate nor omit retained rows")
}

func TestCardDAVSyncRunTerminalTransitionsSurvivePruneFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("SQLite authorizer supplies the deterministic DELETE failure")
	}
	ctx := t.Context()

	// Reject DELETE at statement preparation, even if no rows would match.
	// Keep the store on the connection with the authorizer installed.
	st.DB().SetMaxOpenConns(1)
	conn, err := st.DB().Conn(ctx)
	require.NoError(err)
	var updated, pruned atomic.Bool
	err = conn.Raw(func(driverConn any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(driverConn)
		require.True(ok)
		sqliteConn.RegisterAuthorizer(func(action int, table, column, _ string) int {
			if table == "carddav_sync_runs" {
				switch {
				case action == sqlite3.SQLITE_DELETE:
					pruned.Store(true)
					return sqlite3.SQLITE_DENY
				case action == sqlite3.SQLITE_UPDATE && column == "state":
					updated.Store(true)
				}
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	})
	require.NoError(conn.Close())
	require.NoError(err)

	run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	finished, err := carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{State: carddavrepo.SyncRunSucceeded})
	require.NoError(err)
	assert.Equal(carddavrepo.SyncRunSucceeded, finished.State)
	require.True(updated.Swap(false), "must observe the finish update")

	orphan, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err, "the committed finish must release the active-run constraint")
	recovered, err := carddavrepo.New(st.Core()).RecoverSyncRuns(ctx)
	require.NoError(err)
	assert.Equal(int64(1), recovered)
	require.True(updated.Load(), "must observe the recovery update")

	var state carddavrepo.SyncRunState
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT state FROM carddav_sync_runs WHERE id = ?`, orphan.ID).Scan(&state))
	assert.Equal(carddavrepo.SyncRunFailed, state)
	_, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err, "the committed recovery must release the active-run constraint")
	assert.False(pruned.Load(), "terminal transitions must never attempt to delete history")
}

func TestCardDAVSyncRunRecoveryAndSafePublicErrors(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	orphan, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	recovered, err := carddavrepo.New(st.Core()).RecoverSyncRuns(ctx)
	require.NoError(err)
	assert.Equal(int64(1), recovered)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(ctx, 0, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.NotEmpty(runs)
	assert.Equal(orphan.ID, runs[0].ID)
	assert.Equal(carddavrepo.SyncRunFailed, runs[0].State)
	assert.Equal("daemon_restarted", runs[0].ErrorCode)
	assert.NotEmpty(runs[0].ErrorMessage)
	_, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err)

	_, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, runs[0].ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure",
	})
	require.ErrorIs(err, carddavrepo.ErrSyncRunTransition)
}

func TestCardDAVSyncRunRecoveryUsesDurableUsefulCounters(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	run, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{
		AccountID: carddavrecord.DefaultAccountID,
		Trigger:   carddavrepo.SyncTriggerScheduled,
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE carddav_sync_runs SET books = 1, updated = 2 WHERE id = ?`), run.ID)
	require.NoError(err)

	recovered, err := carddavrepo.New(st.Core()).RecoverSyncRuns(t.Context())
	require.NoError(err)
	assert.Equal(int64(1), recovered)
	got, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 1, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(got, 1)
	assert.Equal(carddavrepo.SyncRunPartial, got[0].State)
	assert.Equal("daemon_restarted", got[0].ErrorCode)
}

func TestCardDAVSyncRunSchemaIndexesAndSQLiteReopenRecovery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	var indexCount int
	if st.IsPostgreSQL() {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pg_indexes
			WHERE schemaname = current_schema()
			  AND indexname IN ('idx_carddav_sync_runs_one_active', 'idx_carddav_sync_runs_state_id')`).Scan(&indexCount))
	} else {
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master
			WHERE type = 'index'
			  AND name IN ('idx_carddav_sync_runs_one_active', 'idx_carddav_sync_runs_state_id')`).Scan(&indexCount))
	}
	assert.Equal(2, indexCount)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_sync_runs
		(trigger, full_sync, state, finished_at, error_code, error_message)
		VALUES (?, ?, 'failed', CURRENT_TIMESTAMP, 'remote_failure', ?)`),
		carddavrepo.SyncTriggerManual, false, strings.Repeat("x", 2001))
	require.Error(err, "schema must reject oversized public errors")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_sync_runs
		(trigger, full_sync, state, finished_at, error_code, error_message)
		VALUES (?, ?, 'succeeded', CURRENT_TIMESTAMP, 'remote_failure', 'failure')`),
		carddavrepo.SyncTriggerManual, false)
	require.Error(err, "schema must reject errors on succeeded runs")

	if st.IsPostgreSQL() {
		return
	}
	path := filepath.Join(t.TempDir(), "reopen.db")
	first, err := store.OpenForTest(t.Context(), path)
	require.NoError(err)
	require.NoError(first.InitSchema())
	orphan, err := carddavrepo.New(first.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	require.NoError(first.Close())

	reopened, err := store.OpenForTest(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	require.NoError(reopened.InitSchema())
	recovered, err := carddavrepo.New(reopened.Core()).RecoverSyncRuns(t.Context())
	require.NoError(err)
	assert.Equal(int64(1), recovered)
	runs, err := carddavrepo.New(reopened.Core()).ListSyncRuns(t.Context(), 1, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(runs, 1)
	assert.Equal(orphan.ID, runs[0].ID)
	assert.Equal(carddavrepo.SyncRunFailed, runs[0].State)
	_, err = carddavrepo.New(reopened.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerScheduled})
	require.NoError(err)
}

func TestCardDAVSyncRunSchemaErrorCodeConstraintParity(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	insert := st.Rebind(`INSERT INTO carddav_sync_runs
		(trigger, full_sync, state, finished_at, error_code, error_message)
		VALUES (?, ?, 'failed', CURRENT_TIMESTAMP, ?, 'Safe public failure')`)

	for _, code := range []string{"1bad", "_bad"} {
		_, err := st.DB().ExecContext(t.Context(), insert, carddavrepo.SyncTriggerManual, false, code)
		require.Error(err, "schema must reject error code %q", code)
	}

	validBoundary := "a" + strings.Repeat("_", 63)
	result, err := st.DB().ExecContext(t.Context(), insert, carddavrepo.SyncTriggerManual, false, validBoundary)
	require.NoError(err)
	rows, err := result.RowsAffected()
	require.NoError(err)
	assert.Equal(t, int64(1), rows)
}

func TestCardDAVSyncRunErrorProjectionIsUTF8BoundedAndRedacted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	long := strings.Repeat("界", 1000)
	finished, err := carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure", ErrorMessage: long,
	})
	require.NoError(err)
	assert.LessOrEqual(len(finished.ErrorMessage), 2000)
	assert.True(utf8.ValidString(finished.ErrorMessage))

	run, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	unsafe := "Authorization: Bearer private-token password=hunter2 BEGIN:VCARD https://contacts.example.test/book"
	finished, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure", ErrorMessage: unsafe,
	})
	require.NoError(err)
	assert.Equal("unsafe_error_redacted", finished.ErrorCode)
	assert.NotEqual(unsafe, finished.ErrorMessage)
	for _, marker := range []string{"authorization", "bearer", "hunter2", "begin:vcard", "https://"} {
		assert.NotContains(strings.ToLower(finished.ErrorMessage), marker)
	}

	var stored string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT error_message FROM carddav_sync_runs WHERE id = ?`), finished.ID).Scan(&stored))
	assert.Equal(finished.ErrorMessage, stored)

	run, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	finished, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "password", ErrorMessage: "Safe-looking text",
	})
	require.NoError(err)
	assert.Equal("unsafe_error_redacted", finished.ErrorCode)
	assert.NotContains(strings.ToLower(finished.ErrorMessage), "password")

	run, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	finished, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "google_authorization_required", ErrorMessage: unsafe,
	})
	require.NoError(err)
	assert.Equal("google_authorization_required", finished.ErrorCode)
	assert.Equal("Google Contacts authorization is required. Connect Google in CardDAV account settings.", finished.ErrorMessage)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT error_message FROM carddav_sync_runs WHERE id = ?`), finished.ID).Scan(&stored))
	assert.Equal(finished.ErrorMessage, stored)

	run, err = carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{AccountID: carddavrecord.DefaultAccountID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(err)
	finished, err = carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
		State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure", ErrorMessage: string([]byte{'o', 'k', 0xff}),
	})
	require.NoError(err)
	assert.True(utf8.ValidString(finished.ErrorMessage))
	assert.Equal("ok�", finished.ErrorMessage)
}

func TestCardDAVSyncRunRedactsStandaloneCredentialMarkers(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	for _, tc := range []struct {
		name    string
		message string
	}{
		{name: "api_key", message: "API_KEY=synthetic-value"},
		{name: "access_token", message: "access-token: synthetic-value"},
		{name: "refresh_token", message: "refreshToken=synthetic-value"},
		{name: "credential", message: "Credential: synthetic-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			run, err := carddavrepo.New(st.Core()).StartSyncRun(ctx, carddavrepo.SyncRunStart{
				AccountID: carddavrecord.DefaultAccountID,
				Trigger:   carddavrepo.SyncTriggerManual,
			})
			require.NoError(err)
			finished, err := carddavrepo.New(st.Core()).FinishSyncRun(ctx, run.ID, carddavrepo.SyncRunFinish{
				State: carddavrepo.SyncRunFailed, ErrorCode: "remote_failure", ErrorMessage: tc.message,
			})
			require.NoError(err)
			assert.Equal("unsafe_error_redacted", finished.ErrorCode)
			assert.Equal("CardDAV sync failed; sensitive details were removed.", finished.ErrorMessage)

			var storedCode, storedMessage string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT error_code, error_message
				FROM carddav_sync_runs WHERE id = ?`), finished.ID).Scan(&storedCode, &storedMessage))
			assert.Equal("unsafe_error_redacted", storedCode)
			assert.Equal("CardDAV sync failed; sensitive details were removed.", storedMessage)
		})
	}
}
