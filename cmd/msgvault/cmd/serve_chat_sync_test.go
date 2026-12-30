package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
	"go.kenn.io/msgvault/internal/config"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/telegramsync"
)

// chatSyncFixture is a daemon adapter whose Matrix accounts use a fake
// homeserver. Each account has one room with one message.
type chatSyncFixture struct {
	adapter *storeAPIAdapter
	cfg     *config.Config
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
		_, _ = fmt.Fprintf(w, `{"next_batch":"next","rooms":{"join":{"!%[1]s:example.org":{"state":{"events":[]},"timeline":{"events":[{"type":"m.room.message","event_id":"$%[1]s","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"hello"}}]}}}}}`, account(r))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/{user}/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/messages", func(w http.ResponseWriter, _ *http.Request) {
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

func (f *chatSyncFixture) server(t *testing.T, gate *api.SerialOperationGate) *httptest.Server {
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
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.setOnSync(func(_ string, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	var events chatSyncEvents
	err := f.adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"sync-matrix"}}, events.emit)
	require.ErrorContains(err, cliSubprocessExitSentinel)
	require.ErrorContains(err, "context canceled")
	assert.Contains(events.stderr.String(), "Interrupted. Saving Matrix checkpoint...")
	assert.Contains(events.stderr.String(), "Error: ")
	f.requireLeaseReleased(t)

	f.setOnSync(func(string, *http.Request) {})
	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, events.emit))
	assert.Equal(1, f.messages(t))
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
	_, err := f.adapter.store.GetOrCreateSource(sourceTypeSlack, "T01:UME")
	require.NoError(err)
	// A whole Slack request runs while the Matrix request waits on its provider.
	var matrixEvents, slackEvents chatSyncEvents
	var slackErr error
	f.setOnSync(func(string, *http.Request) {
		slackErr = f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-slack", "--full", "--log-sql", "T01"}}, slackEvents.emit)
	})
	require.NoError(f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-matrix"}}, matrixEvents.emit))

	require.ErrorContains(slackErr, "no Slack token for UME in workspace T01")
	assert.Contains(slackEvents.stdout.String(), "Syncing Slack workspace T01")
	assert.NotContains(slackEvents.stdout.String(), "Matrix")
	assert.Contains(slackEvents.stderr.String(), "msg=sql", "--log-sql traces this request")
	assert.Contains(matrixEvents.stdout.String(), "Matrix @archive:example.org: 1 rooms, 1 messages")
	assert.NotContains(matrixEvents.stdout.String(), "Slack")
	assert.Empty(matrixEvents.stderr.String())
}

func TestManualChatSyncMakesScheduledSyncYield(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newChatSyncFixture(t, "archive")
	f.cfg.Analytics.AutoBuildCache = false
	gate := api.NewSerialOperationGate()
	sched := scheduler.New(nil).WithWorkTracker(daemonjobs.Label(gate, "a scheduled sync")).WithLogger(testDiscardLogger()).WithYieldPollInterval(10 * time.Millisecond)
	t.Cleanup(func() { <-sched.Stop().Done() })
	state := testInvocationWithConfig(f.cfg)
	require.NoError(sched.AddJob(scheduler.Job{
		Name: api.MatrixJobName, Schedule: "0 0 1 1 *", Preemptible: true,
		Run: invocationBoundJobRun(state, func(ctx context.Context) error {
			return runConfiguredMatrixSync(ctx, f.adapter.store, matrixMediaMutation(f.adapter.attachmentMaintenance))
		}),
	}))

	var active, overlaps, calls atomic.Int32
	entered := make(chan struct{})
	f.setOnSync(func(_ string, r *http.Request) {
		if active.Add(1) > 1 {
			overlaps.Add(1)
		}
		defer active.Add(-1)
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
	assert.Zero(overlaps.Load(), "manual and scheduled syncs never run together")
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
	builds := 0
	refreshErr := errors.New("synthetic cache build failure")
	stubBuildCacheSubprocess(t, func(ctx context.Context, fullRebuild bool) error {
		builds++
		require.NoError(ctx.Err())
		assert.False(t, fullRebuild)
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
