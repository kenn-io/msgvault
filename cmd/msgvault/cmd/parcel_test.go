package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestScheduledParcelSyncRecordsCredentialFailureForConfiguredSource(t *testing.T) {
	const (
		currentAccount = "owner@example.test"
		jobName        = "parcel:" + currentAccount
		schedule       = "*/30 * * * *"
	)
	t.Setenv(config.DefaultParcelAPIKeyEnv, "")
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	for _, account := range []string{currentAccount, "archived@example.test"} {
		_, err := st.GetOrCreateSourceContext(ctx, "parcel", account)
		require.NoError(t, err)
	}
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	cfg.Parcel = config.ParcelConfig{AccountEmail: currentAccount, Schedule: schedule}
	state := testInvocationWithConfig(cfg)
	state.syncAttempts = newSyncAttempts(ctx, st, nil, state.logger)
	require.NoError(t, state.syncAttempts.monitor.Refresh(ctx))
	sched := scheduler.New(nil).WithLogger(state.logger).WithRunWrapper(state.syncAttempts.wrap)
	t.Cleanup(func() { <-sched.Stop().Done() })

	require.NoError(t, registerScheduledParcelJob(sched, st, state))
	assert.False(t, sched.IsJobScheduled(jobName))
	cfg.Parcel.Enabled = true
	require.NoError(t, registerScheduledParcelJob(sched, st, state))
	require.True(t, sched.IsJobScheduled(jobName))
	for range 3 {
		require.ErrorContains(t, sched.TriggerJob(jobName), config.DefaultParcelAPIKeyEnv)
	}
	require.NoError(t, state.syncAttempts.monitor.Refresh(ctx))
	failing := state.syncAttempts.monitor.Failing()
	require.Len(t, failing, 1)
	assert.Equal(t, currentAccount, failing[0].Identifier)
	assert.Equal(t, 3, failing[0].ConsecutiveFailures)
	assert.Contains(t, failing[0].LastError, config.DefaultParcelAPIKeyEnv)
}

func TestParcelSyncCLIReadsDaemonCredential(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	t.Setenv(config.DefaultParcelAPIKeyEnv, "")
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	cfg.Parcel.AccountEmail = "owner@example.test"
	cmd := newSyncParcelCmd()
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.ErrorContains(t, cmd.ExecuteContext(testInvocationContext(t.Context(), cfg, invocationOptions{})), config.DefaultParcelAPIKeyEnv)
	assert.Contains(t, output.String(), "Archived 0 new Parcel messages")
	assert.NotContains(t, output.String(), "Enrolled")
}

func TestParcelSyncCLINotesIgnoredShellKeyWithoutEchoingValue(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, "")
	const secret = "synthetic-shell-parcel-key"
	t.Setenv(config.DefaultParcelAPIKeyEnv, secret)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)
	cmd := newSyncParcelCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	require.Error(t, cmd.ExecuteContext(testInvocationContext(t.Context(), cfg, invocationOptions{})))
	assert.Contains(t, stderr.String(), "Note: "+config.DefaultParcelAPIKeyEnv+" in this shell is not sent to the daemon")
	assert.NotContains(t, stderr.String(), secret)
	assert.NotContains(t, stdout.String(), secret)
}
