package cmd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/feeds"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/chatwootapi"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
	"go.kenn.io/msgvault/internal/twenty"
)

func sourceTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Analytics.AutoBuildCache = false
	return cfg
}

// runDaemonSource saves the adapter's configuration, which every request
// reads again, and runs one command as the CLI's request would.
func runDaemonSource(ctx context.Context, t *testing.T, a *storeAPIAdapter, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	require.NoError(t, a.config.Save())
	var out, errOut strings.Builder
	err = a.RunCLICommand(ctx, api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		switch event.Type {
		case cliStreamStdout:
			out.WriteString(event.Data)
		case cliStreamStderr:
			errOut.WriteString(event.Data)
		default:
			assert.Fail(t, "unexpected event", event.Type)
		}
		return nil
	})
	return out.String(), errOut.String(), err
}

func followedFeed(t *testing.T, handler http.HandlerFunc) *storeAPIAdapter {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	st := testutil.NewTestStore(t)
	_, _, err := feeds.NewRegistry(st).Add(t.Context(), server.URL+"/feed.atom", "")
	require.NoError(t, err)
	return &storeAPIAdapter{store: st, config: sourceTestConfig(t)}
}

// A manual request and a scheduled job of one source share the daemon's
// store. Neither may start while the other runs, and a stopped one must leave
// the source free.
func TestSourceSyncCancellationAndScheduledYield(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	manual, interrupt := context.WithCancel(t.Context())
	defer interrupt()
	var adapter *storeAPIAdapter
	scheduledBase, yield := context.WithCancelCause(t.Context())
	defer yield(nil)
	var scheduled context.Context
	serve := false
	adapter = followedFeed(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case serve:
			_, _ = w.Write([]byte(feedCommandsAtom))
			return
		case manual.Err() == nil:
			assert.ErrorIs(runConfiguredFeedSync(scheduled, adapter.store), store.ErrSyncAlreadyActive)
			// Another request on the same daemon keeps its own flags and output.
			var other strings.Builder
			assert.NoError(adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", "feeds", "list", "--json"}}, func(event api.CLIRunEvent) error {
				other.WriteString(event.Data)
				return nil
			}))
			assert.Contains(other.String(), `"followed":true`)
			assert.NotContains(other.String(), "sql")
			interrupt()
		default:
			yield(jobctx.ErrYieldedToWaiter)
		}
		<-r.Context().Done()
	})
	scheduled = testInvocationContext(scheduledBase, adapter.config, invocationOptions{})

	out, stderr, err := runDaemonSource(manual, t, adapter, "source", "feeds", "sync", "--log-sql")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "Interrupted. Saving feed progress...")
	assert.Contains(stderr, "Error: Interrupted")
	assert.NotContains(out, `"followed"`)

	err = runConfiguredFeedSync(scheduled, adapter.store)
	require.ErrorIs(err, context.Canceled)
	require.NoError(jobctx.ErrorAfterYield(scheduled, err))

	serve = true
	out, stderr, err = runDaemonSource(t.Context(), t, adapter, "source", "feeds", "sync")
	require.NoError(err, stderr)
	assert.Contains(out, "1 new of 1 items")
}

func TestSourceSyncUsesSavedSettingsAndRunningArchive(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	previous := newTwentyClient
	t.Cleanup(func() { newTwentyClient = previous })
	var keys []string
	newTwentyClient = func(_, key string) (twenty.Source, error) {
		keys = append(keys, key)
		return &twentyCommandSource{page: &twenty.Page{}}, nil
	}
	cfg := sourceTestConfig(t)
	cfg.Twenty = []config.TwentySource{twentySourceConfig("work")}
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(twenty.SourceType, "work")
	require.NoError(err)
	saved := *cfg
	saved.Twenty = []config.TwentySource{twentySourceConfig("work")}
	saved.Twenty[0].APIKey = "rotated-key"
	saved.Data.DataDir = filepath.Join(t.TempDir(), "next")
	require.NoError(saved.Save())

	adapter := &storeAPIAdapter{store: st, config: cfg}
	require.NoError(adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-twenty"}}, nil))
	assert.Equal([]string{"rotated-key"}, keys)
	assert.NoDirExists(saved.Data.DataDir)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), twenty.SourceType, "work")
	require.NoError(err)
	run, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal(store.SyncStatusCompleted, run.Status)
}

func TestSourceRequestKeepsRunningVectorIndex(t *testing.T) {
	cfg := sourceTestConfig(t)
	cfg.Vector = semanticPersonProviderTestConfig()
	saved := *cfg
	saved.Vector.DBPath = filepath.Join(t.TempDir(), "vectors.db")
	saved.Vector.Embeddings.Model = "replacement-model"
	require.NoError(t, saved.Save())
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	for _, args := range [][]string{{"source", "feeds", "list"}, {"embeddings", "activate"}} {
		cmd, _, err := newSourceCommand(args).Find(args[1:])
		require.NoError(t, err)
		cmd.SetContext(t.Context())
		require.NoError(t, adapter.prepareSourceRequest(cmd, api.CLIRunRequest{Args: args}))
		assert.Equal(t, cfg.Vector, sourceRequestFrom(cmd).cfg.Vector, args)
	}
}

func TestSourceCommandsNeedNoConfigFile(t *testing.T) {
	cfg := sourceTestConfig(t)
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	for flag, want := range map[string]string{
		"--json=false": "No feeds followed. Add one with msgvault source feeds add <url>.\n",
		"--json":       "[]\n",
	} {
		var out strings.Builder
		err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", "feeds", "list", flag}}, func(event api.CLIRunEvent) error {
			out.WriteString(event.Data)
			return nil
		})
		require.NoError(t, err, out.String())
		assert.Equal(t, want, out.String())
	}
	assert.NoFileExists(t, cfg.ConfigFilePath())
}

func TestFeedsAddOpensPathAsItsCallerWould(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows resolves link/.. before following the link")
	}
	caller, other := t.TempDir(), t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(other, "nested"), 0o700))
	require.NoError(t, os.Symlink(filepath.Join(other, "nested"), filepath.Join(caller, "link")))
	require.NoError(t, os.WriteFile(filepath.Join(other, "feeds.opml"), []byte(`<opml version="2.0"><body><outline type="rss" text="One" xmlUrl="https://one.example.com/feed.xml"/></body></opml>`), 0o600))
	// Following the link first, as the caller's shell does, never reaches this file.
	require.NoError(t, os.WriteFile(filepath.Join(caller, "feeds.opml"), []byte("not OPML"), 0o600))
	cfg := sourceTestConfig(t)
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	var out strings.Builder
	err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", "feeds", "add", "--opml", "link/../feeds.opml"}, Cwd: caller}, func(event api.CLIRunEvent) error {
		out.WriteString(event.Data)
		return nil
	})
	require.NoError(t, err, out.String())
	assert.Contains(t, out.String(), "Following 1 new feeds")
}

func TestSynctechSyncResolvesPathForItsCaller(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	dir := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(dir, "sms.xml"), []byte(`<smses count="1"><sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1" /></smses>`), 0o600))
	cfg := sourceTestConfig(t)
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{{Name: "phone", Backend: localValue, Path: "sms.xml", OwnerPhone: "+15550000001", IncludeSMS: true}}
	require.NoError(cfg.Save())
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	var out strings.Builder
	err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-synctech-sms", "--no-build-cache", "phone"}, Cwd: dir}, func(event api.CLIRunEvent) error {
		out.WriteString(event.Data)
		return nil
	})
	require.NoError(err, out.String())
	_, total, err := adapter.store.ListMessages(0, 10)
	require.NoError(err)
	assert.EqualValues(1, total)
}

func TestSourceSyncStreamsDiagnosticsToItsCaller(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	adapter := followedFeed(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(feedCommandsAtom)) })
	_, stderr, err := runDaemonSource(t.Context(), t, adapter, "source", "feeds", "sync")
	require.NoError(err)
	assert.Empty(stderr)
	_, stderr, err = runDaemonSource(t.Context(), t, adapter, "source", "feeds", "sync", "--full", "--log-sql")
	require.NoError(err)
	assert.Contains(stderr, "FROM sources")
	assert.Contains(stderr, "UPDATE sync_runs")
	_, stderr, err = runDaemonSource(t.Context(), t, adapter, "source", "feeds", "add", "--log-level=nope", "https://example.com/a.xml")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "hint: choose one of: debug, info, warn, error")
	_, stderr, err = runDaemonSource(t.Context(), t, adapter, "source", "feeds", "sync", "--bogus")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "hint: run 'msgvault source feeds sync --help'")
}

func TestSourceSyncStopsWhenOutputFails(t *testing.T) {
	var requests atomic.Int64
	adapter := followedFeed(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte(feedCommandsAtom))
	})
	require.NoError(t, adapter.config.Save())
	closed := errors.New("closed output")
	for _, args := range [][]string{
		{"source", "feeds", "sync"}, {"source", "feeds", "list"}, {"source", "github", "sync"}, {"sync-calendar"},
	} {
		err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: args}, func(api.CLIRunEvent) error { return closed })
		require.ErrorIs(t, err, closed, strings.Join(args, " "))
	}

	// With a second feed, a sync that ignores the failure keeps fetching.
	list, err := feeds.NewRegistry(adapter.store).List(t.Context())
	require.NoError(t, err)
	require.Len(t, list, 1)
	_, _, err = feeds.NewRegistry(adapter.store).Add(t.Context(), list[0].URL+"?second", "")
	require.NoError(t, err)
	for _, before := range []int64{0, 1} {
		t.Run(fmt.Sprintf("after %d requests", before), func(t *testing.T) {
			requests.Store(0)
			// SQL diagnostics are written before, between and after fetches.
			err := adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", "feeds", "sync", "--log-sql"}}, func(api.CLIRunEvent) error {
				if requests.Load() >= before {
					return closed
				}
				return nil
			})
			require.ErrorIs(t, err, closed)
			assert.Equal(t, before, requests.Load(), "no provider request may follow the failure")
		})
	}
	_, _, err = runDaemonSource(t.Context(), t, adapter, "source", "feeds", "sync")
	require.NoError(t, err, "a failed stream must not hold the source")
}

func TestSourceSyncQueuesCacheAfterFailure(t *testing.T) {
	adapter := followedFeed(t, func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "unavailable", http.StatusBadGateway) })
	// The analytics cache exists only for SQLite archives.
	adapter.config.Data.DatabaseURL = ""
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"source", "feeds", "sync", "--build-cache"}, true},
		{[]string{"source", "feeds", "sync", "--no-build-cache"}, false},
		{[]string{"source", "feeds", "list"}, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			started := make(chan struct{}, 1)
			jobs := daemonanalytics.NewJobs(ctx, nil, nil, func(ctx context.Context, _ daemonanalytics.RefreshMode) error {
				started <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			})
			t.Cleanup(func() {
				cancel()
				stop, done := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
				defer done()
				assert.True(t, jobs.WaitContext(stop))
			})
			adapter.cacheJobs = jobs
			_, _, _ = runDaemonSource(t.Context(), t, adapter, tc.args...)
			assert.Equal(t, tc.want, jobs.Active())
			if tc.want {
				<-started
			}
		})
	}
}

type panickingCalendar struct{ *gcal.MockAPI }

func (panickingCalendar) ListEvents(context.Context, string, gcal.EventsListParams) (*gcal.EventsPage, error) {
	panic("sensitive payload")
}

type panickingDrive struct{}

func (panickingDrive) ListBackupFiles(context.Context, string) ([]synctechsms.DriveFile, error) {
	panic("sensitive payload")
}
func (panickingDrive) DownloadToFile(context.Context, string, string) error { return nil }

type panickingTwenty struct{ twentyCommandSource }

func (*panickingTwenty) ListRecordings(context.Context, string, string, int) (*twenty.Page, error) {
	panic("sensitive payload")
}

// A child process released its source by exiting. In the daemon, a provider
// panic must end the sync run so that the next sync can start.
func TestSourceSyncPanicReleasesSource(t *testing.T) {
	cfg := sourceTestConfig(t)
	cfg.Twenty = []config.TwentySource{twentySourceConfig("work")}
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{synctechDriveTestSource()}
	cfg.GitHub.TokenFile = filepath.Join(cfg.HomeDir, "github-token")
	require.NoError(t, fileutil.SecureWriteFile(cfg.GitHub.TokenFile, []byte("synthetic\n"), 0o600))
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource(twenty.SourceType, "work")
	require.NoError(t, err)
	registered, err := st.GetOrCreateSource(sourceTypeCalendar, "user@example.com/primary")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), registered.ID, `{"account_email":"user@example.com","calendar_id":"primary","access_role":"owner"}`))
	require.NoError(t, st.UpdateSourceSyncCursor(registered.ID, "token"))
	adapter := &storeAPIAdapter{store: st, config: cfg}

	oldTwenty, oldCalendar, oldTransport := newTwentyClient, newCalendarSyncClient, http.DefaultTransport
	t.Cleanup(func() {
		newTwentyClient, newCalendarSyncClient, http.DefaultTransport = oldTwenty, oldCalendar, oldTransport
	})
	calendar := gcal.NewMockAPI()
	calendar.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
	setup := func(broken bool) {
		newTwentyClient = func(string, string) (twenty.Source, error) {
			if broken {
				return &panickingTwenty{}, nil
			}
			return &twentyCommandSource{page: &twenty.Page{}}, nil
		}
		newCalendarSyncClient = func(context.Context, string, string, bool, ...bool) (gcal.API, error) {
			if broken {
				return panickingCalendar{calendar}, nil
			}
			return calendar, nil
		}
		if broken {
			stubSynctechDrive(t, panickingDrive{})
		} else {
			stubSynctechDrive(t, fakeSynctechDriveClient{})
		}
		http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			switch {
			case r.URL.Path == "/user":
				_, _ = recorder.WriteString(`{"id":123,"login":"Author"}`)
			case broken:
				panic("sensitive payload")
			case r.URL.Path == "/graphql":
				_, _ = recorder.WriteString(`{"data":{"viewer":{}}}`)
			default:
				_, _ = recorder.WriteString(`[]`)
			}
			response := recorder.Result()
			response.Request = r
			return response, nil
		})
	}
	for _, tc := range []struct {
		sourceType string
		args       []string
	}{
		{twenty.SourceType, []string{"sync-twenty"}},
		{sourceTypeCalendar, []string{"sync-calendar", "user@example.com"}},
		{sourceTypeCalendar, []string{"sync-calendar", "--full", "user@example.com"}},
		{synctechsms.SourceType, []string{"sync-synctech-sms", "pixel"}},
		{githubsync.SourceType, []string{"source", "github", "sync"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			setup(true)
			out, stderr, err := runDaemonSource(t.Context(), t, adapter, tc.args...)
			require.EqualError(t, err, cliSubprocessExitSentinel)
			assert.Contains(t, stderr, "unexpected internal failure")
			assert.NotContains(t, out+stderr, "sensitive payload")
			// The next sync repairs an abandoned run, so check this one first.
			sources, err := st.ListSourcesContext(t.Context(), tc.sourceType)
			require.NoError(t, err)
			require.Len(t, sources, 1)
			run, err := st.GetLatestSync(sources[0].ID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusFailed, run.Status)
			assert.True(t, run.CompletedAt.Valid)
			setup(false)
			_, stderr, err = runDaemonSource(t.Context(), t, adapter, tc.args...)
			require.NoError(t, err, stderr)
		})
	}
}

func TestChatwootCommandsRunOnOpenArchive(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	fixture := packfixture.New(t, attachmentjobs.New, true)
	messages := chatwootapi.New(20, []map[string]any{chatwootapi.Message(101, 1700000000, nil)}, time.Now)
	var secondInbox atomic.Bool
	var secondInboxReads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/accounts/3/inboxes" && secondInbox.Load():
			_, _ = w.Write([]byte(`{"payload":[{"id":7},{"id":8}]}`))
		case r.URL.Path == "/api/v1/accounts/3/inboxes":
			_, _ = w.Write([]byte(`{"payload":[{"id":7}]}`))
		case r.URL.Query().Get("inbox_id") == "8":
			secondInboxReads.Add(1)
			_, _ = w.Write([]byte(`{"data":{"payload":[]}}`))
		default:
			messages.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
	cfg := sourceTestConfig(t)
	cfg.Chatwoot = []config.ChatwootSource{{Identifier: "support", URL: server.URL, AccountID: 3, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN"}}
	adapter := &storeAPIAdapter{store: fixture.Store, config: cfg, attachmentMaintenance: fixture.Maintenance}

	out, stderr, err := runDaemonSource(t.Context(), t, adapter, "add-chatwoot")
	require.NoError(err, stderr)
	assert.Contains(out, "Registered 1 Chatwoot inbox(es) for support")
	assert.False(fixture.Maintenance.PackPending())

	_, stderr, err = runDaemonSource(t.Context(), t, adapter, "sync-chatwoot", "--limit=-1")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "--limit must be nonnegative")
	out, stderr, err = runDaemonSource(t.Context(), t, adapter, "sync-chatwoot", "--no-build-cache", "support", "--inbox=7")
	require.NoError(err, stderr)
	assert.Contains(out, "Chatwoot support: 1 inbox(es), 1 messages processed (1 added)")
	assert.True(fixture.Maintenance.PackPending(), "new media is packed after the sync")

	// The next request starts from default flags, so it is not limited to the
	// inbox that the request above selected.
	secondInbox.Store(true)
	out, stderr, err = runDaemonSource(t.Context(), t, adapter, "add-chatwoot")
	require.NoError(err, stderr)
	assert.Contains(out, "Registered 2 Chatwoot inbox(es) for support")
	require.Zero(secondInboxReads.Load())
	out, stderr, err = runDaemonSource(t.Context(), t, adapter, "sync-chatwoot")
	require.NoError(err, stderr)
	assert.Contains(out, "Chatwoot support: 2 inbox(es)")
	assert.Contains(out, "(0 added)")
	assert.Positive(secondInboxReads.Load())
}

func TestParcelSyncRunsOnOpenArchive(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("synthetic-key", r.Header.Get("Api-Key"))
		_, _ = w.Write([]byte(`{"success":true,"deliveries":[{"carrier_code":"example","tracking_number":"TRACK1","description":"Example parcel","status_code":2,"events":[{"event":"Departed","date":"2026-11-07 10:00"}]}]}`))
	}))
	t.Cleanup(server.Close)
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = &http.Transport{DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}}
	t.Setenv(config.DefaultParcelAPIKeyEnv, "synthetic-key")
	cfg := sourceTestConfig(t)
	cfg.Parcel.AccountEmail = "user@example.com"
	st := testutil.NewTestStore(t)

	out, stderr, err := runDaemonSource(t.Context(), t, &storeAPIAdapter{store: st, config: cfg}, "source", "parcel", "sync")
	require.NoError(err, stderr)
	assert.Contains(out, "Updated: 0. Skipped: 0. Failed: 0.")
	assert.NotContains(out, "Archived 0 new")
	_, total, err := st.ListMessages(0, 10)
	require.NoError(err)
	assert.Positive(total)
}

func TestCalDAVSyncReportsEachAccountFailure(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	cfg := sourceTestConfig(t)
	for _, name := range []string{"home", "work"} {
		cfg.CalDAV = append(cfg.CalDAV, config.CalDAVSource{
			Name: name, URL: "https://caldav.example.com/", Username: "me@example.com", PasswordFile: filepath.Join(cfg.HomeDir, name+".password"),
		})
	}
	adapter := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	_, stderr, err := runDaemonSource(t.Context(), t, adapter, "source", "caldav", "sync")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, "caldav home password")
	assert.Contains(stderr, "caldav work password", "one account's failure must not stop the next")
	_, stderr, err = runDaemonSource(t.Context(), t, adapter, "source", "caldav", "add", "other")
	require.EqualError(err, cliSubprocessExitSentinel)
	assert.Contains(stderr, `no [[caldav]] entry is named "other"`)
}

// testSourceContext lends a prepared, synthetic archive to a command whose
// provider or credential store is supplied by the test.
func testSourceContext(ctx context.Context, t *testing.T) context.Context {
	t.Helper()
	state := invocationFromContext(ctx)
	require.NotNil(t, state)
	cfg := state.cfg
	require.NotEmpty(t, cfg.Data.DataDir)
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchemaUnlessCurrentContext(t.Context()))
	env, err := sourceEnv(ctx, st)
	require.NoError(t, err)
	return context.WithValue(ctx, sourceRequestKey{}, &sourceRequest{cfg: cfg, env: env})
}

func TestDaemonGmailInventoryRevokedGrant(t *testing.T) {
	// A foreground daemon can have a terminal even though its client cannot
	// answer a sign-in prompt there.
	if runtime.GOOS == "linux" {
		terminal, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
		require.NoError(t, err)
		defer func() { _ = terminal.Close() }()
		require.True(t, isatty.IsTerminal(terminal.Fd()))
		original := os.Stdin
		os.Stdin = terminal
		defer func() { os.Stdin = original }()
	}

	tokenPath, restore := seedTokenEnv(t, `{"access_token":"expired","refresh_token":"synthetic-refresh","expiry":"2000-01-01T00:00:00Z"}`)
	defer restore()
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(provider.Close)
	// A web client without the terminal callback rejects an accidental
	// interactive retry before it can start a listener or wait for input.
	cfg := testConfigValue()
	cfg.OAuth.ClientSecrets = filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "client_secret.json")
	secrets := fmt.Sprintf(`{"web":{"client_id":"test","client_secret":"test","auth_uri":"https://example.org/auth",
		"token_uri":%q,"redirect_uris":["https://example.org/callback"]}}`, provider.URL)
	require.NoError(t, os.WriteFile(cfg.OAuth.ClientSecrets, []byte(secrets), 0600))
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	source, err := a.store.GetOrCreateSource(sourceTypeGmail, scopeEscalationAccount)
	require.NoError(t, err)
	_, stderr, err := runDaemonSource(t.Context(), t, a, "diagnose-gmail-inventory", "--source-id", strconv.FormatInt(source.ID, 10))
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "expired or revoked")
	assert.Contains(t, stderr, "msgvault add-account "+scopeEscalationAccount+" --force")
}

func TestSourceRegistrationIsolatedRequests(t *testing.T) {
	t.Setenv("MSGVAULT_IMAP_PASSWORD", "synthetic-daemon-password")
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: sourceTestConfig(t)}
	req := api.CLIRunRequest{
		Args: []string{"add-imap", "--host", host, "--port", port, "--no-tls", "--username", testutil.IMAPTestUsername, "--result-json"},
		Env:  map[string]string{"MSGVAULT_IMAP_PASSWORD": testutil.IMAPTestPassword},
	}
	var out strings.Builder
	var other strings.Builder
	var otherErr error
	started := false
	err = a.RunCLICommand(t.Context(), req, func(event api.CLIRunEvent) error {
		if strings.Contains(event.Data, "Testing connection") {
			// Finish another registration before the first reads its username
			// again to set the display name.
			started = true
			otherErr = a.RunCLICommand(t.Context(), api.CLIRunRequest{
				Args: []string{"add-imap", "--username", "other@example.org", "--host", host, "--port", port, "--no-tls", "--result-json=false"},
				Env:  map[string]string{"MSGVAULT_IMAP_PASSWORD": ""},
			}, func(e api.CLIRunEvent) error { other.WriteString(e.Data); return nil })
		}
		out.WriteString(event.Data)
		return nil
	})
	require.NoError(t, err, out.String())
	require.True(t, started)
	require.Error(t, otherErr)
	assert.Contains(t, other.String(), "missing IMAP password")
	assert.Contains(t, out.String(), `"source_id":`)
	assert.NotContains(t, out.String(), "other@example.org")
	assert.NotContains(t, out.String(), testutil.IMAPTestPassword)
	sources, err := a.store.ListSourcesContext(t.Context(), sourceTypeIMAP)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	assert.Contains(t, sources[0].Identifier, testutil.IMAPTestUsername)
	assert.Equal(t, testutil.IMAPTestUsername, sources[0].DisplayName.String)
	_, err = os.Stat(a.config.DatabaseDSN())
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestSourceRegistrationInterruptedBeforeSave(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: sourceTestConfig(t)}
	req := api.CLIRunRequest{Args: []string{"add-imap", "--host", host, "--port", port, "--no-tls", "--username", testutil.IMAPTestUsername}, Env: map[string]string{"MSGVAULT_IMAP_PASSWORD": testutil.IMAPTestPassword}}
	for _, failOutput := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		connected := false
		failure := errors.New("output closed")
		err := a.RunCLICommand(ctx, req, func(e api.CLIRunEvent) error {
			if strings.Contains(e.Data, "Connected successfully") {
				connected = true
				if failOutput {
					return failure
				}
				cancel()
			}
			return nil
		})
		require.True(t, connected)
		if failOutput {
			require.ErrorIs(t, err, failure)
		} else {
			require.EqualError(t, err, cliSubprocessExitSentinel)
		}
		sources, err := a.store.ListSourcesContext(t.Context(), sourceTypeIMAP)
		require.NoError(t, err)
		assert.Empty(t, sources)
	}
}

func TestAddBeeperReportsIncompleteDiscovery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts" {
			_, _ = fmt.Fprint(w, `[{"accountID":"archive","network":"Slack"}]`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	t.Setenv("MSGVAULT_BEEPER_TOKEN", "synthetic-token")
	cfg := sourceTestConfig(t)
	cfg.Beeper.URL = server.URL
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	out, stderr, err := runDaemonSource(t.Context(), t, a, "add-beeper", "--no-default-identity")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "Beeper Desktop added: 1 account(s)")
	assert.Contains(t, stderr, "may go unregistered")
}
