package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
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
	rotation := &syncattempt.Rotation{Record: recordSyncAttempt}
	accounts := []string{"signal", "telegram"}
	rebuild := func() error { return nil }
	fail := func(string) (bool, error) { return false, errors.New("synthetic outage") }
	require.Error(rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accounts, nil, fail, rebuild))
	assert.Equal(2, events, "each account starts its own outage")
	var visited []string
	require.NoError(rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accounts, nil, func(account string) (bool, error) {
		visited = append(visited, account)
		return true, nil // Budget exhausted before completing this account.
	}, rebuild))
	assert.Equal([]string{"signal"}, visited)
	require.Error(rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accounts, nil, fail, rebuild))
	assert.Equal(2, events, "a budget stop leaves both outages unresolved")
	require.NoError(rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accounts, nil,
		func(string) (bool, error) { return false, nil }, rebuild))
	require.Error(rotation.Run(ctx, sourceTypeBeeper, syncattempt.Cooperative, accounts, nil,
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
	require.NoError(desktop.SaveToken(cfg.TokensDir(), "synthetic-token"))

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
	_, err = st.GetOrCreateSource(sourceTypeBeeper, "ready")
	require.NoError(err)
	require.NoError(st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(blocked.ID),
		"manual verification required"))

	previousLogger := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	eligible, err := filterBeeperReanchorMarkedAccounts(t.Context(), st, []string{"blocked", "ready"})
	require.NoError(err)
	assert.Equal([]string{"ready"}, eligible)
	assert.Contains(logs.String(), "skipping scheduled Beeper sync until manual anchor verification")
	assert.Contains(logs.String(), "account=blocked")
	assert.Contains(logs.String(), fmt.Sprintf("source_id=%d", blocked.ID))
	assert.Contains(logs.String(), "msgvault sync-beeper reanchor --account blocked")
	assert.Contains(logs.String(), fmt.Sprintf("msgvault update-account --source-id %d --history-only", blocked.ID))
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
	eligible, err := filterBeeperReanchorMarkedAccounts(t.Context(), st, []string{history.Identifier, "live-example"})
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
