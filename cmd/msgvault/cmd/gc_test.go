package cmd

import (
	"bytes"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestGCAlwaysProxiesThroughDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--no-backup", "--yes"}, req.Args)
		},
		`{"type":"stdout","data":"Deleted 2 source-deleted message(s).\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--yes", "--no-backup"})
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Deleted 2 source-deleted message(s).")
}

func TestGCConfirmsBeforeProxyingToDaemon(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--no-backup", "--yes"}, req.Args)
		},
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--no-backup"})
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Proceed? This is irreversible.")
}

func TestGCCancelledConfirmationDoesNotProxy(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetIn(strings.NewReader("n\n"))
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Zero(t, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Aborted.")
}

func TestDaemonGCBacksUpFileURIDatabaseBesideArchive(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedID, _, _, cfg := clitest.SeedGCCommandArchive(t)
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	dbPath := cfg.DatabaseDSN()
	cfg.Data.DatabaseURL = (&url.URL{
		Scheme: "file",
		Path:   dbPath,
	}).String()

	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	adapter := &storeAPIAdapter{store: st, config: cfg}
	require.NoError(adapter.RunCLICommand(testCtx, api.CLIRunRequest{Args: []string{"gc", "--yes"}}, nil))
	assert.False(clitest.GCMessageExists(t, dbPath, deletedID))

	backups, err := filepath.Glob(dbPath + ".gc-backup-*")
	require.NoError(err, "glob GC backups")
	require.Len(backups, 1, "backup should use the decoded database path")
	assert.True(clitest.GCMessageExists(t, backups[0], deletedID),
		"backup must capture the source-deleted row before purge")
	assert.NotContains(filepath.Base(backups[0]), "?")
}

func TestGCForwardsLabelFlagsToDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"gc", "--label=SPAM", "--label=TRASH", "--yes"}, req.Args)
		},
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--label", "SPAM", "--label", "TRASH", "--yes"})
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
}

func TestGCRejectsBlankLabelBeforeConfirmationOrProxy(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := newGCCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--label", "   "})
	cmd.SetIn(strings.NewReader("y\n"))
	cmd.SetOut(&stdout)

	err := cmd.Execute()
	require.ErrorContains(t, err, "must not be empty")
	assert.Zero(t, int(requests.Load()))
	assert.NotContains(t, stdout.String(), "Proceed?")
}
