package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestScheduledBeeperAccountsKeepIndependentFailuresAcrossPartialPass(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	state := testInvocationWithConfig(lifecycleTestConfig(t.TempDir()))
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal("sync_failed", event)
		assert.Equal("beeper", props["sync_source"])
		events++
		return nil
	}}
	ctx := withInvocation(t.Context(), state)
	rotation := &scheduledAccountRotation{}
	accounts := []string{"signal", "telegram"}
	rebuild := func() error { return nil }
	fail := func(string) (bool, error) { return false, errors.New("synthetic outage") }
	require.Error(runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, fail, rebuild))
	assert.Equal(2, events, "each account starts its own outage")
	var visited []string
	require.NoError(runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, func(account string) (bool, error) {
		visited = append(visited, account)
		return true, nil // Budget exhausted before completing this account.
	}, rebuild))
	assert.Equal([]string{"signal"}, visited)
	require.Error(runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil, fail, rebuild))
	assert.Equal(2, events, "a budget stop leaves both outages unresolved")
	require.NoError(runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil,
		func(string) (bool, error) { return false, nil }, rebuild))
	require.Error(runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil,
		func(string) (bool, error) { return true, errors.New("synthetic outage") }, rebuild))
	assert.Equal(3, events, "a stopped attempt still records a real error after recovery")
}

func TestBeeperMissingTokenRecordsResolvedAccountFailures(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Beeper.ExcludeAccounts = []string{"excluded-example"}
	for _, accountID := range []string{"signal-example", "telegram-example", "excluded-example", "historical-example", "marked-example"} {
		source, err := st.GetOrCreateSource(sourceTypeBeeper, accountID)
		require.NoError(err)
		if accountID == "historical-example" {
			historyOnly := true
			_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
			require.NoError(err)
		}
		if accountID == "marked-example" {
			require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(source.ID), "synthetic verification required"))
		}
	}
	state := testInvocationWithConfig(cfg)
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal("sync_failed", event)
		assert.Equal(map[string]any{"sync_source": "beeper", "reason": "other"}, props)
		events++
		return nil
	}}
	ctx := withInvocation(t.Context(), state)
	err := runConfiguredBeeperSync(ctx, st)
	require.EqualError(err, "no Beeper Desktop token found (run 'add-beeper' first)")
	assert.Equal(2, events, "each resolved account records a failure")
}

func TestResolveBeeperSyncAccountsValidatesAndDeduplicatesExplicitIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	_, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "telegram")
	require.NoError(err)

	accounts, err := resolveBeeperSyncAccounts(t.Context(), st, []string{"signal", "signal", "telegram"}, testConfigValue())
	require.NoError(err)
	assert.Equal([]string{"signal", "telegram"}, accounts)

	_, err = resolveBeeperSyncAccounts(t.Context(), st, []string{"signal", "typo"}, testConfigValue())
	require.ErrorContains(err, `beeper account "typo" is not registered`)
}

func TestResolveBeeperSyncAccountsMatchesAliasCaseInsensitively(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	alias := "Work Chat"
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)

	accounts, err := resolveBeeperSyncAccounts(t.Context(), st, []string{"work chat"}, testConfigValue())
	require.NoError(err)
	assert.Equal([]string{"signal"}, accounts)
}

func TestOpenBeeperImporterExplainsFilteredAccountsWithoutBlamingHistoryOnly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Beeper.ExcludeAccounts = []string{"signal"}
	require.NoError(beeper.SaveToken(cfg.TokensDir(), "synthetic-token"))

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	require.NoError(st.Close())

	importer, _, accountIDs, dbPath, cleanup, err := openBeeperImporter(t.Context(), nil, testInvocationWithConfig(cfg), false)
	if cleanup != nil {
		cleanup()
	}
	require.ErrorContains(err, "no active Beeper accounts to sync")
	assert.Nil(importer)
	assert.Empty(accountIDs)
	assert.Empty(dbPath)
	assert.NotContains(err.Error(), "history-only")
}

func TestFilterBeeperReanchorMarkedAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	blocked, err := st.GetOrCreateSource(sourceTypeBeeper, "blocked")
	require.NoError(err)
	ready, err := st.GetOrCreateSource(sourceTypeBeeper, "ready")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(blocked.ID),
		"manual verification required"))

	previousLogger := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	eligible, err := filterBeeperReanchorMarkedAccounts(t.Context(), st, []string{"blocked", "ready"}, nil, time.Time{})
	require.NoError(err)
	assert.Equal([]string{"ready"}, eligible)
	assert.Contains(logs.String(), "skipping scheduled Beeper sync until saved message IDs can be verified")
	assert.Contains(logs.String(), "account=blocked")
	assert.Contains(logs.String(), fmt.Sprintf("source_id=%d", blocked.ID))
	assert.Contains(logs.String(), "msgvault sync-beeper reanchor --account blocked")
	assert.Contains(logs.String(), fmt.Sprintf("msgvault update-account --source-id %d --history-only", blocked.ID))

	state := beeper.NewSyncState()
	state.Anchors = []beeper.AnchorProbe{{ChatID: "chat", MessageID: "msg", Timestamp: time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)}}
	cursor, err := state.Marshal()
	require.NoError(err)
	run, err := st.StartSync(blocked.ID, sourceTypeBeeper)
	require.NoError(err)
	require.NoError(st.CompleteSync(run, cursor))

	retryCtx, queueWork := jobctx.WithPreemption(t.Context())
	var attempts atomic.Int32
	var unattended atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer unattended" && unattended.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") == "Bearer busy" && attempts.Add(1) == 1 {
			queueWork()
			w.Header().Set("Retry-After", "1")
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") == "Bearer rejected" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{"id":"msg","timestamp":"2025-01-01T00:00:00Z"}`)
	}))
	defer server.Close()
	filter := func(ctx context.Context, token string) ([]string, bool) {
		client := beeper.NewClient(server.URL, func(ctx context.Context) (string, error) {
			// Three anchors at 0.1 QPS need two ten-second waits.
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < 20*time.Second {
				return "", context.DeadlineExceeded
			}
			return token, nil
		}, 1000)
		imp := beeper.NewImporter(st, client)
		accounts, err := filterBeeperReanchorMarkedAccounts(ctx, st, []string{"blocked", "ready"}, imp, time.Now().Add(scheduledBeeperBudget))
		require.NoError(err)
		_, marked, err := st.GetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(blocked.ID))
		require.NoError(err)
		return accounts, marked
	}
	logs.Reset()
	eligible, marked := filter(t.Context(), "rejected")
	assert.True(marked)
	assert.Equal([]string{"ready"}, eligible)
	assert.Contains(logs.String(), "access token was rejected")
	assert.NotContains(logs.String(), "sync-beeper reanchor")

	run, err = st.StartSync(ready.ID, sourceTypeBeeper)
	require.NoError(err)
	require.NoError(st.CompleteSync(run, cursor))
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(ready.ID), "manual verification required"))

	eligible, marked = filter(retryCtx, "busy")
	assert.Equal(int32(2), attempts.Load())
	assert.True(marked)
	assert.Equal([]string{"ready"}, eligible)

	eligible, marked = filter(t.Context(), "unattended")
	assert.Equal(int32(1), unattended.Load())
	assert.True(marked)
	assert.Equal([]string{"ready"}, eligible)

	eligible, marked = filter(t.Context(), "valid")
	assert.False(marked)
	assert.Contains(eligible, "blocked")
}

func TestScheduledBeeperAttemptsRebuildAfterPartialFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var attempted []string
	rebuilds := 0
	err := runScheduledAccountAttempts(
		t.Context(), sourceTypeBeeper, cooperativeAccountPreemption,
		[]string{"signal", "telegram"},
		&scheduledAccountRotation{},
		nil,
		func(accountID string) (bool, error) {
			attempted = append(attempted, accountID)
			if accountID == "signal" {
				return false, errors.New("partial sync")
			}
			return false, nil
		},
		func() error {
			rebuilds++
			return nil
		},
	)

	require.ErrorContains(err, "beeper signal: partial sync")
	assert.Equal([]string{"signal", "telegram"}, attempted, "one failure must not starve later accounts")
	assert.Equal(1, rebuilds, "any attempted import may write messages and must trigger a cache rebuild")
}

func TestScheduledBeeperAttemptsReturnsRefreshError(t *testing.T) {
	importErr := errors.New("partial sync")
	refreshErr := errors.New("refresh failed")

	err := runScheduledAccountAttempts(
		t.Context(), sourceTypeBeeper, cooperativeAccountPreemption,
		[]string{"signal"},
		&scheduledAccountRotation{},
		nil,
		func(string) (bool, error) { return false, importErr },
		func() error { return refreshErr },
	)

	require.ErrorIs(t, err, importErr)
	require.ErrorIs(t, err, refreshErr)
}

func TestScheduledBeeperAttemptsRotatesAfterStop(t *testing.T) {
	assert := assert.New(t)
	rotation := &scheduledAccountRotation{}
	accounts := []string{"a", "b", "c"}
	noRebuild := func() error { return nil }

	var first []string
	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil,
		func(id string) (bool, error) {
			first = append(first, id)
			return id == "b", nil
		}, noRebuild))
	assert.Equal([]string{"a", "b"}, first, "a stopped account ends the job")

	var second []string
	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil,
		func(id string) (bool, error) {
			second = append(second, id)
			return false, nil
		}, noRebuild))
	assert.Equal([]string{"c", "a", "b"}, second, "the next run reaches accounts after the stopped account")

	var third []string
	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, accounts, rotation, nil,
		func(id string) (bool, error) {
			third = append(third, id)
			return false, nil
		}, noRebuild))
	assert.Equal([]string{"a", "b", "c"}, third, "a complete run restarts from the first account")
}

func TestScheduledBeeperAttemptsStopBetweenAccounts(t *testing.T) {
	assert := assert.New(t)
	rotation := &scheduledAccountRotation{}
	var attempted []string
	stopped := false
	require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, []string{"a", "b", "c"}, rotation,
		func() bool { return stopped },
		func(id string) (bool, error) {
			attempted = append(attempted, id)
			stopped = true // budget spent by the first account
			return false, nil
		}, func() error { return nil }))
	assert.Equal([]string{"a"}, attempted)
	assert.Equal([]string{"b", "c", "a"}, rotation.order([]string{"a", "b", "c"}),
		"the next run starts with the first account not reached")
}

func TestScheduledBeeperAttemptsResumeAtAccountInterruptedByYield(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rotation := &scheduledAccountRotation{}
	ctx, cancel := context.WithCancel(t.Context())
	var attempted []string
	err := runScheduledAccountAttempts(ctx, sourceTypeBeeper, cooperativeAccountPreemption, []string{"a", "b", "c"}, rotation, nil,
		func(id string) (bool, error) {
			attempted = append(attempted, id)
			if id == "b" {
				cancel() // an API request made the scheduled job yield mid-account
				return false, context.Canceled
			}
			return false, nil
		}, func() error { return nil })
	require.ErrorIs(err, context.Canceled)
	assert.Equal([]string{"a", "b"}, attempted)
	assert.Equal([]string{"c", "a", "b"}, rotation.order([]string{"a", "b", "c"}),
		"the next run reaches accounts after the interrupted account")
}

func TestPrintBeeperSummaryReportsIdentityReplayPending(t *testing.T) {
	assert := assert.New(t)
	cmd := newSyncBeeperCmd()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)

	printBeeperSummary(cmd.OutOrStdout(), "telegram", &beeper.ImportSummary{
		IdentityReplayErrors: 1,
		Errors:               1,
	})

	assert.Contains(stdout.String(), "1 identity replay pending")
	assert.Contains(stdout.String(), "1 errors")
}

func resetSyncBeeperRoutingGlobals(t *testing.T) {
	t.Helper()
	oldLimit := syncBeeperLimit
	oldFull := syncBeeperFull
	oldAccounts := syncBeeperAccounts
	t.Cleanup(func() {
		syncBeeperLimit = oldLimit
		syncBeeperFull = oldFull
		syncBeeperAccounts = oldAccounts
	})
	syncBeeperLimit = 0
	syncBeeperFull = false
	syncBeeperAccounts = nil
}

func TestSyncBeeperCommandUsesDaemonRunner(t *testing.T) {
	assert := assert.New(t)

	resetSyncBeeperRoutingGlobals(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			"sync-beeper",
			"--account=signal",
			"--account=telegram",
			"--full",
			"--limit=25",
		}, req.Args, "args")
	}, `{"type":"stdout","data":"Syncing Beeper account signal\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	var stdout bytes.Buffer
	cmd := newSyncBeeperCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)
	cmd.SetArgs([]string{
		"--account", "signal",
		"--account", "telegram",
		"--full",
		"--limit", "25",
	})

	require.NoError(t, cmd.Execute(), "sync-beeper")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Syncing Beeper account signal")
}

func TestAddBeeperCommandForwardsTokenEnv(t *testing.T) {
	assert := assert.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{"add-beeper"}, req.Args, "args")
		assert.Equal("test-token-123", req.Env[clirun.EnvBeeperToken], "token env forwarded")
	}, `{"type":"stdout","data":"Added signal\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(clirun.EnvBeeperToken, "test-token-123")

	var stdout bytes.Buffer
	cmd := newAddBeeperCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)
	cmd.SetArgs([]string{})

	// The test harness runs in remote-daemon mode, so the local Beeper
	// Desktop preflight is skipped and validation is deferred to the daemon.
	require.NoError(t, cmd.Execute(), "add-beeper")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Added signal")
}

func TestScheduledBeeperAttemptsRotateWhenEveryAccountStops(t *testing.T) {
	rotation := &scheduledAccountRotation{}
	var attempted []string
	for range 3 {
		require.NoError(t, runScheduledAccountAttempts(t.Context(), sourceTypeBeeper, cooperativeAccountPreemption, []string{"a", "b", "c"}, rotation, nil,
			func(id string) (bool, error) {
				attempted = append(attempted, id)
				return true, nil
			}, func() error { return nil }))
	}
	assert.Equal(t, []string{"a", "b", "c"}, attempted, "each stopped account yields the next tick")
}

func TestScheduledBeeperHistoryOnlyDoesNotWarnOrClearMarker(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	history, err := st.GetOrCreateSource(sourceTypeBeeper, "historical-example")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "live-example")
	require.NoError(err)
	value := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), history.ID, store.SourceSettingsUpdate{HistoryOnly: &value})
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(history.ID), "synthetic verification required"))
	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	eligible, err := filterBeeperReanchorMarkedAccounts(t.Context(), st, []string{history.Identifier, "live-example"}, nil, time.Time{})
	require.NoError(err)
	assert.Equal([]string{"live-example"}, eligible)
	assert.NotContains(logs.String(), "skipping scheduled Beeper sync")
	_, marked, err := st.GetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(history.ID))
	require.NoError(err)
	assert.True(marked)
	_, err = resolveBeeperSyncAccounts(t.Context(), st, []string{history.Identifier}, testConfigValue())
	require.Error(err, "manual sync requires clearing history-only first")
}

func TestBeeperBackfillIncludesHistoryOnlyAccounts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "signal-history")
	require.NoError(err)
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(err)
	for _, selection := range [][]string{nil, {source.Identifier}} {
		accounts, err := resolveBeeperAccounts(t.Context(), st, selection, testConfigValue(), true)
		require.NoError(err)
		assert.Equal([]string{source.Identifier}, accounts)
	}
}
