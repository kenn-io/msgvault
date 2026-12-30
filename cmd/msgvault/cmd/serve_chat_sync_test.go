package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/config"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/testutil"
)

// chatSyncFixture is a daemon adapter whose Matrix accounts use a fake
// homeserver. Each account has one room, named like it, with one message.
type chatSyncFixture struct {
	adapter *storeAPIAdapter
	cfg     *config.Config
	// extraRoom, when set, is a second room in every account.
	extraRoom string
	mu        sync.Mutex
	history   []string // rooms whose older messages were requested
	// onSync, when set, runs inside each provider sync request.
	onSync atomic.Pointer[func(account string, r *http.Request)]
}

func newChatSyncFixture(t *testing.T, accounts ...string) *chatSyncFixture {
	t.Helper()
	require := require.New(t)
	cfg, st := newAddTelegramTestConfig(t)
	maintenance, err := attachmentjobs.New(st, cfg.AttachmentsDir(), testDiscardLogger(), true)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(t, maintenance.Close()) })
	f := &chatSyncFixture{cfg: cfg, adapter: &storeAPIAdapter{
		store: st, config: cfg, logger: testDiscardLogger(), attachmentMaintenance: maintenance,
	}}
	account := func(r *http.Request) string { return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		if hook := f.onSync.Load(); hook != nil {
			(*hook)(account(r), r)
		}
		var rooms []string
		for _, room := range []string{account(r), f.extraRoom} {
			if room != "" {
				rooms = append(rooms, fmt.Sprintf(`"!%[1]s:example.org":{"state":{"events":[]},"timeline":{"prev_batch":"older","events":[{"type":"m.room.message","event_id":"$%[1]s","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"hello"}}]}}`, room))
			}
		}
		_, _ = fmt.Fprintf(w, `{"next_batch":"next","rooms":{"join":{%s}}}`, strings.Join(rooms, ","))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/{user}/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/messages", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.history = append(f.history, r.PathValue("room"))
		f.mu.Unlock()
		_, _ = w.Write([]byte(`{"chunk":[],"end":""}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	for _, name := range accounts {
		id := "@" + name + ":example.org"
		_, err := st.GetOrCreateSource(sourceTypeMatrix, id)
		require.NoError(err)
		require.NoError(matrixsource.SaveCredentials(cfg.TokensDir(), matrixsource.Credentials{
			Homeserver: server.URL, UserID: id, DeviceID: "ARCHIVE", AccessToken: name,
		}))
	}
	return f
}

func (f *chatSyncFixture) setOnSync(hook func(account string, r *http.Request)) {
	f.onSync.Store(&hook)
}

func (f *chatSyncFixture) messages(t *testing.T) int {
	t.Helper()
	var count int
	require.NoError(t, f.adapter.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	return count
}

// requireLeaseReleased packs, which waits for every attachment lease.
func (f *chatSyncFixture) requireLeaseReleased(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := f.adapter.attachmentMaintenance.Pack(ctx, 0)
	require.NoError(t, err)
}

type chatSyncEvents struct {
	mu             sync.Mutex
	stdout, stderr strings.Builder
	outcomes       []string
}

func (e *chatSyncEvents) emit(event api.CLIRunEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch event.Type {
	case cliStreamStdout:
		e.stdout.WriteString(event.Data)
	case cliStreamStderr:
		e.stderr.WriteString(event.Data)
	default:
		e.outcomes = append(e.outcomes, event.Data)
	}
	return nil
}

func testChatRunner(t *testing.T, st *store.Store) chatsync.Runner {
	t.Helper()
	return newChatRunner(testInvocationWithConfig(lifecycleTestConfig(t.TempDir())), st, io.Discard)
}

// runDaemonCommand runs args in a daemon that has st open.
func runDaemonCommand(t *testing.T, st *store.Store, cfg *config.Config, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	adapter := &storeAPIAdapter{store: st, config: cfg, logger: testDiscardLogger()}
	var events chatSyncEvents
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, events.emit)
	return events.stdout.String(), events.stderr.String(), err
}

func (f *chatSyncFixture) server(t *testing.T, gate api.OperationGate) *httptest.Server {
	t.Helper()
	daemon := api.NewServerWithOptions(api.ServerOptions{
		Config: f.cfg, Store: f.adapter, PeopleInferenceStore: f.adapter.store,
		Logger: testDiscardLogger(), OperationGate: gate,
	})
	server := httptest.NewServer(daemon.Router())
	t.Cleanup(server.Close)
	return server
}

func runMatrixClient(t *testing.T, url string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	cmd := newSyncMatrixCmd(nil)
	cmd.SetContext(configureRemoteDaemonForTest(t, url))
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(append([]string{}, args...)) // nil would read the test binary's own arguments
	err = cmd.Execute()
	return out.String(), errOut.String(), err
}

func TestManualChatSyncUsesOpenArchiveAndSavedConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newChatSyncFixture(t, "archive", "second")
	resolver := daemonCLIExecutableResolver
	t.Cleanup(func() { daemonCLIExecutableResolver = resolver })
	daemonCLIExecutableResolver = func() (string, error) { return "", errors.New("chat sync started a child process") }
	server := f.server(t, api.NewSerialOperationGate())

	stdout, stderr, err := runMatrixClient(t, server.URL, "--account=@archive:example.org", "--no-build-cache")
	require.NoError(err, stderr)
	assert.Contains(stdout, "Matrix @archive:example.org: 1 rooms, 1 messages")
	assert.Empty(stderr)
	assert.Equal(1, f.messages(t))
	assert.True(f.adapter.attachmentMaintenance.PackPending())

	// The running daemon keeps its startup settings; the command reads new ones.
	require.NoError(os.WriteFile(filepath.Join(f.cfg.HomeDir, "config.toml"),
		[]byte("[data]\ndata_dir = '"+filepath.ToSlash(t.TempDir())+"'\n[matrix]\nrooms = ['!missing:example.org']\n"), 0o600))
	stdout, stderr, err = runMatrixClient(t, server.URL, "--account=@archive:example.org")
	require.NoError(err, stderr)
	assert.Contains(stdout, "Matrix @archive:example.org: 0 rooms", "the saved filter applies to the archive the daemon opened")
	assert.Contains(stderr, "Matrix room filter matches nothing in this account")
	assert.Empty(f.cfg.Matrix.Rooms)
}

func TestManualChatSyncCancellationSavesAndReleases(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newChatSyncFixture(t, "archive")
	f.extraRoom = "second"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var events chatSyncEvents
	// The importer reports a finished room just before it saves that room, so
	// the save happens after the cancellation.
	err := f.adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"sync-matrix"}}, func(event api.CLIRunEvent) error {
		if strings.Contains(event.Data, "!archive:example.org") {
			cancel()
		}
		return events.emit(event)
	})
	require.ErrorContains(err, cliSubprocessExitSentinel)
	require.ErrorContains(err, "context canceled")
	assert.Contains(events.stderr.String(), "Interrupted. Saving Matrix checkpoint...")
	assert.Contains(events.stderr.String(), "Error: ")
	assert.Equal([]string{"!archive:example.org"}, f.history, "the second room had not started")
	assert.Equal(1, f.messages(t))
	source, err := f.adapter.store.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeMatrix, "@archive:example.org")
	require.NoError(err)
	run, err := f.adapter.store.GetLatestSync(source.ID)
	require.NoError(err)
	assert.NotEqual(store.SyncStatusCompleted, run.Status)
	assert.Contains(run.CursorBefore.String, `"backfilled":true`, "the finished room is saved")
	f.requireLeaseReleased(t)

	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, events.emit))
	assert.Equal([]string{"!archive:example.org", "!second:example.org"}, f.history, "the next run does not read the finished room's history again")
	assert.Equal(2, f.messages(t))
}

func TestManualChatSyncFinishesAfterOutputFailure(t *testing.T) {
	f := newChatSyncFixture(t, "first", "second")
	writeErr := errors.New("client stream closed")
	writes := 0
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, func(api.CLIRunEvent) error {
		writes++
		return writeErr
	})
	require.ErrorIs(t, err, writeErr)
	assert.Equal(t, 1, writes)
	assert.Equal(t, 2, f.messages(t), "both accounts sync although their output has nowhere to go")
	f.requireLeaseReleased(t)
}

func TestManualChatSyncPanicFailsOnlyItsRequest(t *testing.T) {
	require := require.New(t)
	f := newChatSyncFixture(t, "archive")
	var events chatSyncEvents
	panicked := false
	// The first progress line comes from inside the running import.
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, func(event api.CLIRunEvent) error {
		if !panicked {
			panicked = true
			panic("synthetic panic")
		}
		return events.emit(event)
	})
	require.ErrorContains(err, cliSubprocessExitSentinel)
	assert.Equal(t, "Error: unexpected internal failure\n", events.stderr.String())
	f.requireLeaseReleased(t)

	// The same account can sync again without a daemon restart.
	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, events.emit))
	assert.Equal(t, 1, f.messages(t))
}

func TestManualTelegramSyncReportsPause(t *testing.T) {
	require := require.New(t)
	f := newChatSyncFixture(t)
	_, err := f.adapter.store.GetOrCreateSource(telegramsync.SourceType, "user42")
	require.NoError(err)
	// A saved cooldown pauses the account before any connection to Telegram.
	require.NoError(telegramsync.SaveCredentials(f.cfg.TokensDir(), telegramsync.Credentials{
		UserID: 42, APIID: 1001, APIHash: "hash", Session: []byte(`{"session":"synthetic"}`),
	}))
	saved, err := filepath.Glob(filepath.Join(f.cfg.TokensDir(), "telegram_*.json"))
	require.NoError(err)
	require.Len(saved, 1)
	cooldown := "." + strings.TrimSuffix(filepath.Base(saved[0]), ".json") + ".cooldown"
	require.NoError(os.WriteFile(filepath.Join(f.cfg.TokensDir(), cooldown),
		[]byte(time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)), 0o600))

	var events chatSyncEvents
	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-telegram", "--limit=5"}}, events.emit))
	assert.Equal(t, []string{"paused"}, events.outcomes)
	assert.Contains(t, events.stdout.String(), "Run msgvault sync-telegram --limit 5 to continue.")
	assert.Empty(t, events.stderr.String())
}

func TestManualChatSyncsKeepRequestsApart(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newChatSyncFixture(t, "archive")
	_, err := f.adapter.store.GetOrCreateSource(sourceTypeSlack, "T01:U01")
	require.NoError(err)
	require.NoError(slack.SaveToken(f.cfg.TokensDir(), "T01", "example", "U01", "xoxp-synthetic"))
	inSlack, finishSlack := make(chan struct{}), make(chan struct{})
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "slack.com" {
			return original.RoundTrip(r)
		}
		body := `{"ok":true}`
		switch path.Base(r.URL.Path) {
		case "auth.test":
			body = `{"ok":true,"team_id":"T01","user_id":"U01"}`
		case "users.list":
			body = `{"ok":true,"members":[{"id":"U01","name":"demo"}]}`
		case "conversations.list", "users.conversations":
			body = `{"ok":true,"channels":[{"id":"C01","name":"general","is_channel":true,"is_member":true}]}`
		case "conversations.members":
			body = `{"ok":true,"members":["U01"]}`
		case "conversations.history":
			close(inSlack)
			<-finishSlack
			body = `{"ok":true,"messages":[{"type":"message","user":"U01","text":"hello","ts":"1767225600.000100"}]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Oauth-Scopes": {"channels:read,channels:history,users:read"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})

	// Slack is inside its traced import while Matrix runs twice, first without
	// tracing and then with it. Slack queries the archive again afterwards.
	var slackEvents, plain, traced chatSyncEvents
	slackDone := make(chan error, 1)
	go func() {
		slackDone <- f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-slack", "--no-threads", "--log-sql"}}, slackEvents.emit)
	}()
	select {
	case <-inSlack:
	case err := <-slackDone:
		require.FailNow("Slack ended before it read history", "%v: %s", err, slackEvents.stderr.String())
	}
	plainErr := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, plain.emit)
	tracedErr := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix", "--log-sql"}}, traced.emit)
	close(finishSlack)
	require.NoError(<-slackDone, slackEvents.stderr.String())
	require.NoError(plainErr)
	require.NoError(tracedErr)

	const matrixSQL, slackSQL = "FROM matrix_encrypted_events", "FROM identity_match_candidates"
	assert.Empty(plain.stderr.String(), "Slack's tracing does not reach a request that did not ask for it")
	assert.Contains(traced.stderr.String(), matrixSQL)
	assert.NotContains(traced.stderr.String(), slackSQL)
	assert.Contains(slackEvents.stderr.String(), slackSQL)
	assert.NotContains(slackEvents.stderr.String(), matrixSQL)
	assert.Contains(slackEvents.stdout.String(), "Syncing Slack workspace T01")
	assert.NotContains(slackEvents.stdout.String(), "Matrix")
	for _, events := range []*chatSyncEvents{&plain, &traced} {
		assert.Contains(events.stdout.String(), "Matrix @archive:example.org:")
		assert.NotContains(events.stdout.String(), "Slack")
	}
}

// A canceled provider handler can outlive its client. Observe the handoff
// when the daemon admits the manual command.
type chatSyncGate struct {
	*api.SerialOperationGate

	yielded, admittedAfterYield atomic.Bool
}

func (g *chatSyncGate) BeginRequestWorkContext(ctx context.Context, label string) (func(), bool) {
	done, ok := g.SerialOperationGate.BeginRequestWorkContext(ctx, label)
	if ok {
		g.admittedAfterYield.Store(g.yielded.Load())
	}
	return done, ok
}

func TestManualChatSyncMakesScheduledSyncYield(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newChatSyncFixture(t, "archive")
	f.cfg.Analytics.AutoBuildCache = false
	gate := &chatSyncGate{SerialOperationGate: api.NewSerialOperationGate()}
	sched := scheduler.New(nil).WithWorkTracker(daemonjobs.Label(gate, "a scheduled sync")).WithLogger(testDiscardLogger()).WithYieldPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { <-sched.Stop().Done() })
	state := testInvocationWithConfig(f.cfg)
	require.NoError(sched.AddJob(scheduler.Job{
		Name: api.MatrixJobName, Schedule: "0 0 1 1 *", Preemptible: true,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			err := runConfiguredMatrixSync(ctx, f.adapter.store, matrixMediaMutation(f.adapter.attachmentMaintenance))
			if errors.Is(context.Cause(ctx), scheduler.ErrYieldedToWaiter) {
				gate.yielded.Store(true)
			}
			return err
		}),
	}))

	var calls atomic.Int32
	entered := make(chan struct{})
	f.setOnSync(func(_ string, r *http.Request) {
		if calls.Add(1) == 1 {
			close(entered)
			<-r.Context().Done() // the scheduled sync ends only by yielding
		}
	})
	_, err := sched.StartJob(api.MatrixJobName, false)
	require.NoError(err)
	<-entered

	server := f.server(t, gate)
	stdout, stderr, err := runMatrixClient(t, server.URL)
	require.NoError(err, stderr)
	assert.Contains(stdout, "Matrix @archive:example.org: 1 rooms, 1 messages")
	assert.True(gate.admittedAfterYield.Load(), "scheduled sync must yield before the manual sync acquires the gate")
}

func TestManualChatSyncTracesImporterQueries(t *testing.T) {
	require := require.New(t)
	f := newChatSyncFixture(t)
	require.NoError(desktop.SaveToken(f.cfg.TokensDir(), "synthetic"))
	_, err := f.adapter.store.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	var events chatSyncEvents
	err = f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-beeper", "--log-sql"}}, events.emit)
	require.ErrorContains(err, "1 account(s) failed to sync", "nothing answers for Beeper Desktop")
	assert.Contains(t, events.stderr.String(), "cursor_before IS NOT NULL", "the importer's checkpoint lookup")
}

func TestManualMediaBackfillRefreshesCacheInChildProcess(t *testing.T) {
	require := require.New(t)
	f := newChatSyncFixture(t, "archive")
	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, nil))
	_, err := f.adapter.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(err)
	// The cache child gets its storage paths from this context, so they must be
	// the running store's even after the saved ones change.
	require.NoError(os.WriteFile(filepath.Join(f.cfg.HomeDir, "config.toml"),
		[]byte("[data]\ndata_dir = '"+filepath.ToSlash(t.TempDir())+"'\n"), 0o600))
	builds := 0
	refreshErr := errors.New("synthetic cache build failure")
	stubBuildCacheSubprocess(t, func(ctx context.Context, fullRebuild bool) error {
		builds++
		require.NoError(ctx.Err())
		assert.False(t, fullRebuild)
		assert.Equal(t, f.cfg.Data, invocationFromContext(ctx).cfg.Data)
		return refreshErr
	})

	var events chatSyncEvents
	err = f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"backfill-slack-media"}}, events.emit)
	require.ErrorContains(err, "1 workspace(s) failed: T01: no Slack token")
	if f.adapter.store.IsPostgreSQL() {
		assert.Zero(t, builds, "PostgreSQL has no analytics cache")
		return
	}
	require.ErrorIs(err, refreshErr)
	assert.Equal(t, 1, builds)
	assert.Contains(t, events.stderr.String(), "refresh analytics cache: synthetic cache build failure")
}

// Every converted command must reach the daemon's own store. A child would
// open the empty archive that cfg names, or fail to start.
func TestDaemonRunsEveryChatCommandItself(t *testing.T) {
	resolver := daemonCLIExecutableResolver
	t.Cleanup(func() { daemonCLIExecutableResolver = resolver })
	daemonCLIExecutableResolver = func() (string, error) { return "", errors.New("chat command started a child process") }
	for _, tt := range []struct {
		args       string
		want, hint string
	}{
		{"sync-beeper", "no Beeper Desktop token found", ""},
		{"sync-beeper reanchor --account=signal", "no Beeper Desktop token found", ""},
		{"backfill-beeper-media", "no Beeper Desktop token found", ""},
		{"sync-slack", "no Slack workspaces registered", ""},
		{"backfill-slack-media", "no Slack workspaces registered", ""},
		{"sync-teams user@example.com", "microsoft OAuth not configured", ""},
		{"backfill-teams-media user@example.com", "microsoft OAuth not configured", ""},
		{"sync-matrix", "no Matrix accounts registered", ""},
		{"sync-telegram", "no Telegram accounts", ""},
		{"sync-discord", "no Discord guilds are registered", "msgvault source discord sync --help"},
		{"sync-discord --after=yesterday", `invalid --after "yesterday"`, "msgvault source discord sync --help"},
		{"backfill-discord-media", "no Discord guilds are registered", "msgvault source discord backfill-media --help"},
		{"sync-inline", "no Inline accounts configured", ""},
		{"sync-inline --probe", "no Inline accounts configured", ""},
		{"backfill-inline-media", "no Inline accounts configured", ""},
		{"source facebook-comments sync", "configure [[facebook_comments]]", "msgvault source facebook-comments add <identifier>"},
		{"source instagram-comments sync", "configure [[instagram_comments]]", "msgvault source instagram-comments add <identifier>"},
		{"source instagram-mentions sync", "configure [[instagram_comments]]", "msgvault source instagram-comments add <identifier>"},
		{"source facebook-messages sync", "configure [[facebook_messages]]", "msgvault source facebook-messages add <identifier>"},
		{"source instagram-messages sync", "configure [[instagram_messages]]", "msgvault source instagram-messages add <identifier>"},
	} {
		t.Run(tt.args, func(t *testing.T) {
			cfg := lifecycleTestConfig(t.TempDir())
			_, stderr, err := runDaemonCommand(t, testutil.NewTestStore(t), cfg, strings.Fields(tt.args)...)
			require.ErrorContains(t, err, cliSubprocessExitSentinel)
			assert.Contains(t, stderr, tt.want)
			assert.Contains(t, stderr, tt.hint)
		})
	}
}

func TestManualMetaSyncPanicRecordsFailedRun(t *testing.T) {
	t.Setenv("EXAMPLE_META_TOKEN", "synthetic-page-token")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	respond := func(r *http.Request, body string) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	}
	// The panic comes from the first request after the identity checks.
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		switch path.Base(r.URL.Path) {
		case "me":
			return respond(r, `{"id":"100","name":"Example Page","category":"Community"}`)
		case "100":
			return respond(r, `{"id":"100","instagram_business_account":{"id":"200"}}`)
		}
		panic("synthetic panic")
	})
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.FacebookComments = []config.FacebookCommentsSource{{Identifier: "page", AppID: "9", PageID: "100", TokenEnv: "EXAMPLE_META_TOKEN"}}
	cfg.InstagramComments = []config.InstagramCommentsSource{{Identifier: "account", AppID: "9", PageID: "100", InstagramAccountID: "200", TokenEnv: "EXAMPLE_META_TOKEN", Mentions: true}}
	for _, tt := range []struct{ command, sourceType, identifier string }{
		{"facebook-comments", meta.SourceType, meta.SourceIdentifier("9", "100")},
		{"instagram-mentions", meta.MentionsSourceType, meta.InstagramSourceIdentifier("9", "100", "200")},
	} {
		t.Run(tt.command, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewTestStore(t)
			client, err := chatsync.InstagramCommentsClient(cfg.InstagramComments[0])
			require.NoError(err)
			if tt.command == "facebook-comments" {
				_, err = meta.NewImporter(st, client).Register(t.Context(), "9", "100")
			} else {
				_, err = meta.NewMentionImporter(st, client).Register(t.Context(), "9", "100", "200")
			}
			require.NoError(err)

			_, stderr, err := runDaemonCommand(t, st, cfg, "source", tt.command, "sync")
			require.Error(err)
			assert.Equal(t, "Error: unexpected internal failure\n", stderr)
			source, err := st.GetSourceByTypeAndIdentifier(t.Context(), tt.sourceType, tt.identifier)
			require.NoError(err)
			run, err := st.GetLatestSync(source.ID)
			require.NoError(err)
			assert.Equal(t, store.SyncStatusFailed, run.Status, "a panic is not a paused or finished sync")
			_, err = st.StartSync(source.ID, tt.sourceType)
			require.NoError(err, "the source is free to sync again")
		})
	}
}

// Slack gives up its source before the daemon recovers a panic, so its run has
// no lock left. The run must still end, or the source looks busy and the user
// cannot start it again.
func TestManualSlackPanicRecordsFailedRun(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"ok":true}`
		switch path.Base(r.URL.Path) {
		case "auth.test":
			body = `{"ok":true,"team_id":"T01","user_id":"U01"}`
		case "users.list":
			body = `{"ok":true,"members":[{"id":"U01","name":"demo"}]}`
		case "conversations.list", "users.conversations":
			body = `{"ok":true,"channels":[]}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Oauth-Scopes": {"channels:read,channels:history,users:read"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	for _, command := range []string{"sync-slack", "backfill-slack-media"} {
		t.Run(command, func(t *testing.T) {
			require := require.New(t)
			f := newChatSyncFixture(t)
			st := f.adapter.store
			source, err := st.GetOrCreateSource(sourceTypeSlack, "T01:U01")
			require.NoError(err)
			require.NoError(slack.SaveToken(f.cfg.TokensDir(), "T01", "example", "U01", "xoxp-synthetic"))

			// The SQL trace reaches the caller while the run is open.
			panicked := false
			err = f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{command, "--log-sql"}}, func(api.CLIRunEvent) error {
				if run, err := st.GetLatestSync(source.ID); !panicked && err == nil && run.Status == store.SyncStatusRunning {
					panicked = true
					panic("synthetic panic")
				}
				return nil
			})
			require.Error(err)
			require.True(panicked, "no output while the run was open")
			run, err := st.GetLatestSync(source.ID)
			require.NoError(err)
			require.Equal(store.SyncStatusFailed, run.Status)
			_, err = st.StartSync(source.ID, sourceTypeSlack)
			require.NoError(err, "the source is free to sync again")
		})
	}
}

func TestMetaRegistrationRetryAfterOutputPanic(t *testing.T) {
	t.Setenv("EXAMPLE_META_TOKEN", "synthetic-page-token")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"data":[]}`
		switch path.Base(r.URL.Path) {
		case "me":
			body = `{"id":"100","name":"Example Page","category":"Community"}`
		case "100":
			body = `{"id":"100","instagram_business_account":{"id":"200","username":"example"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	for _, tt := range []struct{ provider, sourceType, identifier string }{
		{"facebook-comments", meta.SourceType, meta.SourceIdentifier("9", "100")},
		{"instagram-comments", meta.InstagramSourceType, meta.InstagramSourceIdentifier("9", "100", "200")},
	} {
		t.Run(tt.provider, func(t *testing.T) {
			cfg := sourceTestConfig(t)
			cfg.FacebookComments = []config.FacebookCommentsSource{{Identifier: "page", AppID: "9", PageID: "100", TokenEnv: "EXAMPLE_META_TOKEN"}}
			cfg.InstagramComments = []config.InstagramCommentsSource{{Identifier: "account", AppID: "9", PageID: "100", InstagramAccountID: "200", TokenEnv: "EXAMPLE_META_TOKEN"}}
			st := testutil.NewTestStore(t)
			adapter := &storeAPIAdapter{store: st, config: cfg, logger: testDiscardLogger()}
			fired := false
			err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", tt.provider, "add", "--log-sql"}}, func(event api.CLIRunEvent) error {
				// The importer reloads the source under its execution lock.
				if !fired && strings.Contains(event.Data, "display_name") && strings.Contains(event.Data, "FROM sources WHERE id =") {
					fired = true
					panic("source lookup log failed")
				}
				return nil
			})
			require.True(t, fired, "did not reach the source lookup")
			require.Error(t, err)
			for _, action := range []string{"add", "sync"} {
				var events chatSyncEvents
				err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", tt.provider, action}}, events.emit)
				require.NoError(t, err, "%s after panic: %s", action, events.stderr.String())
			}
			source, err := st.GetSourceByTypeAndIdentifier(t.Context(), tt.sourceType, tt.identifier)
			require.NoError(t, err)
			run, err := st.GetLatestSync(source.ID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusCompleted, run.Status)
		})
	}
}
