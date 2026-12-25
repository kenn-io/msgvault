package cmd

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRepairDatesAlwaysProxiesThroughDaemonCLIRunner(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal([]string{"repair-dates", "--apply"}, req.Args)
		},
		`{"type":"stdout","data":"Repaired 1 message(s).\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := archiveRepairs().Dates()
	registered, rest, err := rootCmd.Find([]string{cmd.Name()})
	require.NoError(err)
	require.Empty(rest)
	require.Equal(cmd.Use, registered.Use)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--apply"})
	cmd.SetOut(&stdout)

	require.NoError(cmd.Execute())
	assert.Equal(1, int(requests.Load()))
	assert.Contains(stdout.String(), "Repaired 1 message(s)")
}

// TestRepairLabelsCommandRoutesThroughDaemonCLIRunner catches bypassing the
// daemon-owned writer path from a normal CLI parent process.
func TestRepairLabelsCommandRoutesThroughDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"repair-labels", "--apply"}, req.Args)
		},
		`{"type":"stdout","data":"Label repair applied: scanned=1 changed=1\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	cmd := archiveRepairs().Labels()
	registered, rest, err := rootCmd.Find([]string{cmd.Name()})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, cmd.Use, registered.Use)
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--apply"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, int32(1), requests.Load())
	assert.Equal(t, "Label repair applied: scanned=1 changed=1\n", stdout.String())
}

// TestRepairListIDsCommandRoutesThroughDaemonCLIRunner catches bypassing the
// daemon-owned writer path from a normal CLI parent process.
func TestRepairListIDsCommandRoutesThroughDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"repair-list-ids", "--apply"}, req.Args)
		},
		`{"type":"stdout","data":"List-Id repair applied: scanned=1 found=1 changed=1 undecodable=0\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	cmd := archiveRepairs().ListIDs()
	registered, rest, err := rootCmd.Find([]string{cmd.Name()})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, cmd.Use, registered.Use)
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"--apply"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, int32(1), requests.Load())
	assert.Equal(t, "List-Id repair applied: scanned=1 found=1 changed=1 undecodable=0\n", stdout.String())
}

func TestRepairSendersAlwaysProxiesThroughDaemonCLIRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"repair-senders", "--apply"}, req.Args)
		},
		`{"type":"stdout","data":"Repaired: 1\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	var stdout bytes.Buffer
	cmd := archiveRepairs().Senders()
	registered, rest, err := rootCmd.Find([]string{cmd.Name()})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, cmd.Use, registered.Use)
	cmd.SetContext(testCtx)
	cmd.SetArgs([]string{"--apply"})
	cmd.SetOut(&stdout)

	require.NoError(t, cmd.Execute())
	assert.Equal(t, 1, int(requests.Load()))
	assert.Contains(t, stdout.String(), "Repaired: 1")
}

// TestRepairAttachmentRolesCommandRoutesThroughDaemonCLIRunner catches
// bypassing the daemon-owned writer path from a normal CLI parent process.
func TestRepairAttachmentRolesCommandRoutesThroughDaemonCLIRunner(t *testing.T) {
	const summary = "Attachment role repair complete: messages scanned=1 attachments updated=1\n"
	server, requests := newDaemonCLIRunnerTestServer(t,
		func(req daemonCLIRunTestRequest) {
			assert.Equal(t, []string{"repair-attachment-roles"}, req.Args)
		},
		`{"type":"stdout","data":"Attachment role repair complete: messages scanned=1 attachments updated=1\n"}`,
		`{"type":"complete"}`,
	)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	t.Setenv(daemonCLISubprocessEnv, "")

	cmd := archiveRepairs().AttachmentRoles()
	registered, rest, err := rootCmd.Find([]string{cmd.Name()})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, cmd.Use, registered.Use)
	cmd.SetContext(testCtx)
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, int32(1), requests.Load())
	assert.Equal(t, summary, stdout.String())
}
