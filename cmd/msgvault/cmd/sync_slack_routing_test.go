package cmd

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSplitSlackIdentifier(t *testing.T) {
	tests := []struct {
		in         string
		team, user string
		ok         bool
	}{
		{"T01:UME", "T01", "UME", true},
		{"T01:", "T01", "", false},
		{":UME", "", "UME", false},
		{"T01", "T01", "", false},
		{"", "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			team, user, ok := splitSlackIdentifier(tt.in)
			assert.Equal(t, tt.ok, ok)
			if tt.ok {
				assert.Equal(t, tt.team, team)
				assert.Equal(t, tt.user, user)
			}
		})
	}
}

func TestResolveSlackSyncSourcesFiltersByTeam(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	_, err := resolveSlackSyncSources(t.Context(), st, "")
	require.ErrorContains(err, "no Slack workspaces registered")

	_, err = st.GetOrCreateSource(sourceTypeSlack, "T02:UME")
	require.NoError(err)
	_, err = st.GetOrCreateSource(sourceTypeSlack, "T02:UOTHER")
	require.NoError(err)

	all, err := resolveSlackSyncSources(t.Context(), st, "")
	require.NoError(err)
	assert.Len(all, 2)

	one, err := resolveSlackSyncSources(t.Context(), st, "T02")
	require.NoError(err)
	require.Len(one, 2)
	one, err = resolveSlackSyncSources(t.Context(), st, "T02:UOTHER")
	require.NoError(err)
	require.Len(one, 1)
	assert.Equal("T02:UOTHER", one[0].Identifier)

	_, err = resolveSlackSyncSources(t.Context(), st, "TYPO")
	require.ErrorContains(err, `slack workspace "TYPO" is not registered`)
}

func TestResolveSlackSyncSourcesSkipsRetiredWorkspaces(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	retired, err := st.GetOrCreateSource(sourceTypeSlack, "T01:UOLD")
	require.NoError(err)
	active, err := st.GetOrCreateSource(sourceTypeSlack, "T02:UNEW")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)

	all, err := resolveSlackSyncSources(t.Context(), st, "")
	require.NoError(err)
	require.Len(all, 1)
	assert.Equal(active.ID, all[0].ID)

	_, err = resolveSlackSyncSources(t.Context(), st, "T01")
	require.ErrorIs(err, store.ErrSourceRetired)
}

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

func TestScheduledSlackAttemptsResumeAfterInterruptedWorkspace(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	for _, identifier := range []string{"T01:U01", "T02:U02", "T03:U03"} {
		_, err := st.GetOrCreateSource(sourceTypeSlack, identifier)
		require.NoError(err)
	}
	sources, err := resolveSlackSyncSources(t.Context(), st, "")
	require.NoError(err)
	rotation := &slackWorkspaceRotation{}
	ctx, cancel := context.WithCancel(t.Context())
	var first []string
	err = runScheduledSlackAttempts(ctx, sources, rotation, func(src *store.Source) (bool, error) {
		first = append(first, src.Identifier)
		cancel() // the scheduler's hard yield interrupted this workspace
		return true, context.Canceled
	}, func() error { return nil })
	require.ErrorIs(err, context.Canceled)
	assert.Equal([]string{sources[0].Identifier}, first)

	var resumed []string
	err = runScheduledSlackAttempts(t.Context(), sources, rotation,
		func(src *store.Source) (bool, error) {
			resumed = append(resumed, src.Identifier)
			return true, nil
		}, func() error { return nil })
	require.NoError(err)
	assert.Equal(append(append([]string{}, sources[1].Identifier, sources[2].Identifier), sources[0].Identifier), resumed,
		"the next scheduler run resumes after the interrupted workspace")
}

func TestSlackImportOptionsDeriveFromConfig(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	media := false
	dms := false
	groupDMs := true
	cfg = &config.Config{
		HomeDir: t.TempDir(),
		Slack: config.SlackConfig{
			PrivateChannels: new(false),
			Channels:        []string{"eng"},
			ExcludeChannels: []string{"noise"},
			DMs:             &dms,
			GroupDMs:        &groupDMs,
			Media:           &media,
			MaxMediaMB:      7,
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	opts := slackImportOptions("T01", "UME", cfg)
	assert.Equal("T01", opts.TeamID)
	assert.Equal("UME", opts.UserID)
	assert.False(opts.NoMedia, "persistent config is represented by typed policy, not the one-run flag")
	assert.Equal(attachmentpolicy.SkipPolicyScope, opts.MediaPolicy.DisabledReason)
	assert.Equal(int64(7)<<20, opts.MaxMediaBytes)
	assert.Equal([]string{"eng"}, opts.IncludeChannels)
	assert.Equal([]string{"noise"}, opts.ExcludeChannels)
	assert.True(opts.ExcludeDMs)
	assert.True(opts.ExcludePrivateChannels)
	assert.False(opts.ExcludeGroupDMs)
}

func TestApplySlackConversationOverrides(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	configured := &cobra.Command{}
	configured.Flags().Bool("dms", true, "")
	configured.Flags().Bool("group-dms", true, "")
	configured.Flags().Bool("private-channels", true, "")
	configuredOpts := slack.ImportOptions{ExcludeDMs: true, ExcludePrivateChannels: true}
	applySlackConversationOverrides(configured, &configuredOpts, false, false, false)
	assert.True(configuredOpts.ExcludePrivateChannels)
	assert.True(configuredOpts.ExcludeDMs)
	assert.False(configuredOpts.ExcludeGroupDMs)

	cmd := &cobra.Command{}
	dms := true
	groupDMs := false
	cmd.Flags().Bool("dms", true, "")
	cmd.Flags().Bool("group-dms", true, "")
	cmd.Flags().Bool("private-channels", true, "")
	require.NoError(cmd.Flags().Set("dms", "true"))
	require.NoError(cmd.Flags().Set("group-dms", "false"))
	require.NoError(cmd.Flags().Set("private-channels", "true"))

	opts := slack.ImportOptions{ExcludeDMs: true, ExcludePrivateChannels: true}
	applySlackConversationOverrides(cmd, &opts, true, dms, groupDMs)
	assert.False(opts.ExcludePrivateChannels)

	assert.False(opts.ExcludeDMs)
	assert.True(opts.ExcludeGroupDMs)
}

func TestWriteSlackProgressSanitizesProviderNames(t *testing.T) {
	var out bytes.Buffer
	writeSlackProgress(&out,
		"conversation 1/1 (Testers\x1b]52;c;Y2xpcA==\x07\x1b[31mRed\x1b[0m\nNext): 3 messages")

	assert.Equal(t, "  conversation 1/1 (TestersRed Next): 3 messages\n", out.String())
	assert.NotContains(t, out.String(), "\x1b")
}

func TestWriteAddedSlackWorkspaceSanitizesTeamName(t *testing.T) {
	var out bytes.Buffer
	writeAddedSlackWorkspace(&out,
		"Testers\x1b]52;c;Y2xpcA==\x07\x1b[31mRed\x1b[0m\nNext", "T01", "T01:UME")

	assert.Equal(t, "Added Slack workspace TestersRed Next (T01) as T01:UME\n", out.String())
	assert.NotContains(t, out.String(), "\x1b")
}

func resetSyncSlackRoutingGlobals(t *testing.T) {
	t.Helper()
	oldLimit := syncSlackLimit
	oldFull := syncSlackFull
	oldNoThreads := syncSlackNoThreads
	oldNoMedia := syncSlackNoMedia
	t.Cleanup(func() {
		syncSlackLimit = oldLimit
		syncSlackFull = oldFull
		syncSlackNoThreads = oldNoThreads
		syncSlackNoMedia = oldNoMedia
	})
	syncSlackLimit = 0
	syncSlackFull = false
	syncSlackNoThreads = false
	syncSlackNoMedia = false
}

func TestSyncSlackCommandUsesDaemonRunner(t *testing.T) {
	assert := assert.New(t)

	resetSyncSlackRoutingGlobals(t)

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
	cmd := newSyncSlackCmd()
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
	resetSyncSlackRoutingGlobals(t)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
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

	var stdout bytes.Buffer
	cmd := newSyncSlackCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	cmd.SilenceUsage = true // as the root command does
	cmd.SetArgs([]string{"--no-threads", "--no-media"})
	err = cmd.Execute()

	require.EqualError(err, "2 workspace(s) failed to sync: T01: partial Slack sync: 2 fetch error(s); T02: partial Slack sync: 2 fetch error(s)")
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

func TestSlackSyncExitInterruptedNeverClean(t *testing.T) {
	require := require.New(t)
	// Ctrl-C with a clean cache rebuild previously returned nil — exit 0 —
	// so schedulers and scripts read an incomplete sync as complete.
	err := slackSyncExit(context.Canceled, nil, nil)
	require.Error(err, "an interrupted sync must not exit clean")
	require.ErrorIs(err, context.Canceled)

	err = slackSyncExit(context.Canceled, []string{"T01: boom"}, nil)
	require.ErrorIs(err, context.Canceled)

	require.NoError(slackSyncExit(nil, nil, nil))
	require.Error(slackSyncExit(nil, []string{"T01: boom"}, nil))
	require.Error(slackSyncExit(nil, nil, context.DeadlineExceeded))
}
