package cmd

import (
	"bytes"
	"net"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestAddIMAPUsesDaemonRunnerAndForwardsPasswordEnv(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const host = "localhost"
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			"add-imap",
			"--host=" + host,
			"--no-tls",
			"--port=1",
			"--username=alice@example.com",
		}, req.Args, "args")
		assert.Equal(map[string]string{"MSGVAULT_IMAP_PASSWORD": "secret"}, req.Env, "env")
	}, `{"type":"stdout","data":"IMAP account added successfully!\n"}`, `{"type":"complete"}`)

	savedHost := imapHost
	savedPort := imapPort
	savedUsername := imapUsername
	savedNoTLS := imapNoTLS
	savedStartTLS := imapSTARTTLS
	savedNoDefaultIdentity := noDefaultIdentityAddImap
	t.Cleanup(func() {
		imapHost = savedHost
		imapPort = savedPort
		imapUsername = savedUsername
		imapNoTLS = savedNoTLS
		imapSTARTTLS = savedStartTLS
		noDefaultIdentityAddImap = savedNoDefaultIdentity
	})
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv("MSGVAULT_IMAP_PASSWORD", "secret")

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := newAddIMAPCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"--host", host,
		"--port", "1",
		"--username", "alice@example.com",
		"--no-tls",
	})

	require.NoError(cmd.Execute(), "add-imap")

	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Equal("IMAP account added successfully!\n", stdout.String(), "stdout")
	assert.Contains(stderr.String(), "Using password from MSGVAULT_IMAP_PASSWORD", "stderr")
}

func TestAddIMAPConnectionFailureHint(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServer(t, nil)
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	savedHost, savedPort, savedUsername, savedNoTLS := imapHost, imapPort, imapUsername, imapNoTLS
	t.Cleanup(func() {
		imapHost, imapPort, imapUsername, imapNoTLS = savedHost, savedPort, savedUsername, savedNoTLS
	})
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))

	run := func(t *testing.T, host, port, password string) *cliError {
		t.Setenv("MSGVAULT_IMAP_PASSWORD", password)
		cmd := newAddIMAPCmd()
		cmd.SetContext(testInvocationContext(t.Context(), config.NewDefaultConfig(), invocationOptions{}))
		cmd.SetArgs([]string{"--host", host, "--port", port, "--username", testutil.IMAPTestUsername, "--no-tls"})
		err := cmd.Execute()
		require.Error(t, err)
		return classifyCLIError(cmd, err)
	}

	t.Run("unreachable server", func(t *testing.T) {
		assert := assert.New(t)
		got := run(t, "imap.invalid", "993", "secret")
		assert.Contains(got.Message, "couldn't reach mail server imap.invalid:993")
		assert.Equal("check the server name and port", got.Hint)
	})

	t.Run("rejected password", func(t *testing.T) {
		assert := assert.New(t)
		got := run(t, host, port, "wrong")
		assert.Contains(got.Message, "IMAP login")
		assert.NotContains(got.Message, "couldn't reach")
		assert.Empty(got.Hint)
	})
}
