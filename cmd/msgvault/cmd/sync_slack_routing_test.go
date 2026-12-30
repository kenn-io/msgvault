package cmd

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestScheduledSlackSyncSkipsRetiredMalformedWorkspace(t *testing.T) {
	cfg := testConfigValue()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	retired, err := st.GetOrCreateSource(sourceTypeSlack, "malformed-no-colon")
	require.NoError(err)
	active, err := st.GetOrCreateSource(sourceTypeSlack, "T09:UME")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)

	tmpDir := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	err = runConfiguredSlackSync(testCtx, st)
	require.ErrorContains(err, "no Slack token for UME in workspace T09")
	require.NotContains(err.Error(), "malformed identifier")
}

func TestRunConfiguredSlackSyncIsolatesBrokenWorkspaces(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	st := testutil.NewTestStore(t)

	// One malformed identifier and one workspace whose token file is
	// missing: the scheduler entrypoint must report both without panicking
	// or aborting on the first.
	_, err := st.GetOrCreateSource(sourceTypeSlack, "malformed-no-colon")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeSlack, "T09:UME")
	require.NoError(err)

	tmpDir := t.TempDir()
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	events := 0
	invocationFromContext(testCtx).syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal(t, "sync_failed", event)
		assert.Equal(t, "slack", props["sync_source"])
		events++
		return nil
	}}

	err = runConfiguredSlackSync(testCtx, st)
	require.ErrorContains(err, "malformed identifier")
	require.ErrorContains(err, "no Slack token for UME in workspace T09")
	assert.Equal(t, 2, events)
}

func TestWriteAddedSlackWorkspaceSanitizesTeamName(t *testing.T) {
	var out bytes.Buffer
	writeAddedSlackWorkspace(&out,
		"Testers\x1b]52;c;Y2xpcA==\x07\x1b[31mRed\x1b[0m\nNext", "T01", "T01:UME")

	assert.Equal(t, "Added Slack workspace TestersRed Next (T01) as T01:UME\n", out.String())
	assert.NotContains(t, out.String(), "\x1b")
}

func TestSyncSlackCommandUsesDaemonRunner(t *testing.T) {
	assert := assert.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			"sync-slack",
			"--dms=false",
			"--full",
			"--group-dms=false",
			"--limit=25",
			"--no-threads",
			"--private-channels=false",
			"T0123456789",
		}, req.Args, "args")
	}, `{"type":"stdout","data":"Syncing Slack workspace T0123456789\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx

	var stdout bytes.Buffer
	cmd := newSyncSlackCmd(nil)
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)
	cmd.SetArgs([]string{
		"T0123456789",
		"--dms=false",
		"--full",
		"--group-dms=false",
		"--limit", "25",
		"--no-threads",
		"--private-channels=false",
	})

	require.NoError(t, cmd.Execute(), "sync-slack")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Syncing Slack workspace T0123456789")
}

func TestSyncSlackListsRefusedChannelsOnce(t *testing.T) {
	require := require.New(t)
	// Only Slack's responses are simulated. The command has no base URL option,
	// so keep this test nonparallel and restore the transport after it runs.
	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		// Each workspace's token names the team, so both can share channel IDs.
		team := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer xoxp-")
		var body string
		switch method := path.Base(req.URL.Path); method {
		case "auth.test":
			body = fmt.Sprintf(`{"ok":true,"team_id":%q,"user_id":"U01"}`, team)
		case "users.list":
			body = `{"ok":true,"members":[{"id":"U01","name":"demo"}]}`
		case "conversations.list", "users.conversations":
			channels := make([]string, 2)
			for i := range channels {
				channels[i] = fmt.Sprintf(`{"id":"C%02d","name":"channel%d-%s","is_channel":true,"is_member":true}`, i+1, i+1, team)
			}
			body = fmt.Sprintf(`{"ok":true,"channels":[%s]}`, strings.Join(channels, ","))
		case "conversations.members":
			body = `{"ok":true,"members":["U01"]}`
		case "conversations.history":
			body = `{"ok":false,"error":"not_in_channel"}`
		default:
			return nil, fmt.Errorf("unexpected Slack method %s", method)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Oauth-Scopes": {"channels:read,channels:history,users:read"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	require.NoError(st.InitSchema())
	for _, team := range []string{"T01", "T02"} {
		_, err = st.GetOrCreateSource(sourceTypeSlack, team+":U01")
		require.NoError(err)
		require.NoError(slack.SaveToken(cfg.TokensDir(), team, "example", "U01", "xoxp-"+team))
	}
	require.NoError(st.Close())

	st, err = store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	adapter := &storeAPIAdapter{store: st, config: cfg, logger: testDiscardLogger()}
	var stdout, stderr bytes.Buffer
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-slack", "--no-threads", "--no-media"}},
		func(event api.CLIRunEvent) error {
			if event.Type == cliStreamStderr {
				stderr.WriteString(event.Data)
			} else {
				stdout.WriteString(event.Data)
			}
			return nil
		})
	require.ErrorContains(err, cliSubprocessExitSentinel)
	require.Equal("Error: 2 workspace(s) failed to sync: T01: partial Slack sync: 2 fetch error(s); T02: partial Slack sync: 2 fetch error(s)\n", stderr.String())
	_, errorsText, found := strings.Cut(stdout.String(), "\nErrors:\n")
	require.True(found, stdout.String())
	assert.True(t, strings.HasPrefix(errorsText, "  T01: partial Slack sync: 2 fetch error(s)\n"))
	first, second, found := strings.Cut(errorsText, "  T02: partial Slack sync: 2 fetch error(s)\n")
	require.True(found, errorsText)
	for _, workspace := range []struct{ team, output string }{{"T01", first}, {"T02", second}} {
		for _, channel := range []string{"channel1-", "channel2-"} {
			assert.Equal(t, 1, strings.Count(workspace.output, "#"+channel+workspace.team+":"))
		}
		assert.Equal(t, 2, strings.Count(workspace.output, "    #"))
	}
}

func TestAddSlackCommandForwardsTokenEnv(t *testing.T) {
	assert := assert.New(t)

	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{"add-slack"}, req.Args, "args")
		assert.Equal("xoxp-test-123", req.Env[clirun.EnvSlackToken], "token env forwarded")
	}, `{"type":"stdout","data":"Added Slack workspace Testers\n"}`, `{"type":"complete"}`)
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv(clirun.EnvSlackToken, "xoxp-test-123")

	var stdout bytes.Buffer
	cmd := newAddSlackCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stdout)
	cmd.SetArgs([]string{})

	require.NoError(t, cmd.Execute(), "add-slack")
	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Contains(stdout.String(), "Added Slack workspace Testers")
}
