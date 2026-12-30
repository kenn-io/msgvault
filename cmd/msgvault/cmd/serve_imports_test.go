package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/line/linetest"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

// daemonImportFixture is a daemon that owns an open archive.
type daemonImportFixture struct {
	store   *store.Store
	cfg     *config.Config
	adapter *storeAPIAdapter
	// builds holds one entry per requested analytics build: the number of
	// messages the archive had committed by then.
	builds []int
}

// newDaemonImportFixture replaces the analytics child process, so a parallel
// test must not call it.
func newDaemonImportFixture(t *testing.T) *daemonImportFixture {
	t.Helper()
	f := &daemonImportFixture{cfg: lifecycleTestConfig(t.TempDir())}
	if dsn := os.Getenv("MSGVAULT_TEST_DB"); store.IsPostgresURL(dsn) {
		f.store = testutil.NewTestStore(t)
		f.cfg.Data.DatabaseURL = dsn
	} else {
		f.store = testutil.NewSQLiteTestStoreAt(t, f.cfg.DatabaseDSN())
	}
	f.adapter = &storeAPIAdapter{store: f.store, config: f.cfg, logger: slog.New(slog.DiscardHandler)}
	previous := buildCacheAfterDaemonImport
	buildCacheAfterDaemonImport = func(ctx context.Context, emit func(api.CLICacheBuildEvent) error) error {
		require.NoError(t, ctx.Err(), "a canceled import must still refresh analytics")
		f.builds = append(f.builds, f.count(t, "messages"))
		return emit(api.CLICacheBuildEvent{Type: cliStreamStdout, Data: "Building analytics cache...\n"})
	}
	t.Cleanup(func() { buildCacheAfterDaemonImport = previous })
	return f
}

func (f *daemonImportFixture) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	require.NoError(t, f.store.DB().QueryRowContext(context.WithoutCancel(t.Context()), "SELECT COUNT(*) FROM "+table).Scan(&n))
	return n
}

// assertBuilds checks analytics builds. PostgreSQL archives have no cache.
func (f *daemonImportFixture) assertBuilds(t *testing.T, want ...int) {
	t.Helper()
	if f.store.IsPostgreSQL() {
		want = nil
	}
	assert.Equal(t, want, f.builds)
}

// publishCache closes the archive and builds its analytics cache in this process.
func (f *daemonImportFixture) publishCache(t *testing.T) {
	t.Helper()
	require.NoError(t, f.store.Close())
	_, err := cachebuild.BuildAuto(t.Context(), f.cfg.DatabaseDSN(), f.cfg.AnalyticsDir())
	require.NoError(t, err)
}

func (f *daemonImportFixture) source(t *testing.T, sourceType, identifier string) *store.Source {
	t.Helper()
	source, err := f.store.GetSourceByTypeAndIdentifier(t.Context(), sourceType, identifier)
	require.NoError(t, err)
	return source
}

func (f *daemonImportFixture) runIn(ctx context.Context, dir string, args ...string) (stdout, stderr string, err error) {
	var out, errOut bytes.Buffer
	err = f.adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: args, Cwd: dir}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStderr {
			errOut.WriteString(event.Data)
		} else {
			out.WriteString(event.Data)
		}
		return nil
	})
	return out.String(), errOut.String(), printedImportError(err, errOut.String())
}

// printedImportError returns the error that a failed import printed for its
// caller. The request itself only reports that it did so.
func printedImportError(err error, stderr string) error {
	if err == nil || !strings.HasPrefix(err.Error(), cliSubprocessExitSentinel) {
		return err
	}
	if _, printed, ok := strings.Cut("\n"+stderr, "\nError: "); ok {
		return errors.New(strings.TrimSuffix(printed, "\n"))
	}
	return err
}

func (f *daemonImportFixture) run(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	return f.runIn(ctx, "", args...)
}

func writeTelegramExport(t *testing.T, dir, chats string) {
	t.Helper()
	testutil.WriteFile(t, dir, "result.json", []byte(`{"personal_information":{"user_id":1},"chats":{"list":[`+chats+`]}}`))
}

const (
	telegramFirstChat  = `{"id":2,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","from_id":"user1","text":"first"}]}`
	telegramSecondChat = `{"id":3,"type":"personal_chat","messages":[{"id":1,"type":"message","date_unixtime":"1610909872","from_id":"user1","text":"second"}]}`
)

// recordingImportDaemon records the working directory of each request.
type recordingImportDaemon struct {
	*storeAPIAdapter

	dirs []string
}

func (d *recordingImportDaemon) RunCLICommand(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	d.dirs = append(d.dirs, req.Cwd)
	return d.storeAPIAdapter.RunCLICommand(ctx, req, emit)
}

// serve starts daemon's HTTP API and returns a context for commands that use it.
func (f *daemonImportFixture) serve(t *testing.T, daemon api.MessageStore) context.Context {
	t.Helper()
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{
		Config: f.cfg, Store: daemon, Logger: slog.New(slog.DiscardHandler),
	}).Router())
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, f.cfg.Data.DataDir, server)
	return withStoreResolverConfig(t, f.cfg)
}

// A script reads the error code and exit code from the JSON error object.
func TestFailedJSONImportReportsErrorCode(t *testing.T) {
	f := newDaemonImportFixture(t)
	ctx := f.serve(t, f.adapter)
	missing := filepath.Join(t.TempDir(), "missing.zip")
	for _, tc := range []struct {
		name    string
		command *cobra.Command
		args    []string
	}{
		{"tiktok", newImportTikTokCmd(forwardImport), []string{"example", missing}},
		{"linkedin", newImportLinkedInCmd(forwardImport), []string{"example", missing, "--me=https://www.linkedin.com/in/alex-example/"}},
	} {
		for _, asJSON := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s json=%t", tc.name, asJSON), func(t *testing.T) {
				require := require.New(t)
				var stdout, stderr bytes.Buffer
				tc.command.SilenceErrors, tc.command.SilenceUsage = true, true
				tc.command.SetContext(ctx)
				tc.command.SetOut(&stdout)
				tc.command.SetErr(&stderr)
				tc.command.SetArgs(append(slices.Clone(tc.args), fmt.Sprintf("--json=%t", asJSON)))
				err := tc.command.Execute()
				_, printed := errors.AsType[proxiedChildError](err)
				require.True(printed, "the client must not print the error again: %v", err)
				require.Empty(stdout.String())
				if !asJSON {
					require.Contains(stderr.String(), "Error: open ")
					return
				}
				var result struct {
					Error cliErrorRecord `json:"error"`
				}
				require.NoError(json.Unmarshal(stderr.Bytes(), &result), stderr.String())
				require.Equal("unavailable", result.Error.Code)
				require.Equal(7, result.Error.ExitCode)
				require.Contains(result.Error.Message, "missing.zip")
				require.Empty(result.Error.Hint, "the daemon is running, so starting it is no help")
			})
		}
	}
}

// The command, the HTTP API, and the open archive all run here. The relative
// path only resolves in the directory the command was started in.
func TestImportCommandRunsOnDaemonArchiveFromCallerDirectory(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	daemon := &recordingImportDaemon{storeAPIAdapter: f.adapter}
	ctx := f.serve(t, daemon)

	caller := t.TempDir()
	writeTelegramExport(t, filepath.Join(caller, "export"), telegramFirstChat)
	t.Chdir(caller)
	callerDir, err := os.Getwd()
	require.NoError(err)
	command := newImportTelegramCmd(forwardImport)
	var out bytes.Buffer
	command.SetContext(ctx)
	command.SetOut(&out)
	command.SetErr(io.Discard)
	command.SetArgs([]string{"export"})
	require.NoError(command.Execute())
	assert.Contains(out.String(), "Importing Telegram export from export\n", "the caller's own spelling is reported")
	assert.Contains(out.String(), "Messages:         1 added")
	assert.Equal(1, f.count(t, "messages"))
	// Both sides share this process's directory, so the import alone would also
	// succeed if the command did not send it.
	assert.Equal([]string{callerDir}, daemon.dirs)

	command = newImportTelegramCmd(forwardImport)
	command.SetContext(ctx)
	command.SetOut(io.Discard)
	var stderr bytes.Buffer
	command.SetErr(&stderr)
	command.SetArgs([]string{"absent"})
	assert.Equal(1, ExitCode(command.Execute()))
	assert.Contains(stderr.String(), "Error: source directory not found")
}

// Every converted format parses its own arguments and writes to the daemon's
// store. A format missing from the daemon's command tree fails here.
func TestDaemonImportsEveryConvertedFormat(t *testing.T) {
	testdata := func(path string) string {
		abs, err := filepath.Abs(filepath.Join("..", "..", "..", "internal", path))
		require.NoError(t, err)
		return abs
	}
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "events.ics", []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:Example\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	testutil.WriteFile(t, dir, "x/direct-messages.js", []byte(`window.YTD.direct_messages.part0 = [{"dmConversation":{"conversationId":"1-2","messages":[{"messageCreate":{"id":"1","senderId":"1","createdAt":"2020-01-02T03:04:05.000Z","text":"hi"}}]}}]`))
	testutil.WriteFile(t, dir, "reddit/comments.csv", []byte("id,body,date\none,lantern,2026-05-24 03:19:35 UTC\n"))
	testutil.WriteFile(t, dir, "chat/Groups/DM a/messages.json", []byte(`{"messages":[{"message_id":"a/topic/one","creator":{"email":"owner@example.com"},"text":"hi","created_date":"Monday, January 18, 2021 at 1:27:33 PM UTC"}]}`))
	testutil.WriteFile(t, dir, "irc/irc.example.#chat.weechatlog", []byte("2024-07-15 12:00:01\t@alex\thello\n"))
	writeTelegramExport(t, filepath.Join(dir, "telegram"), telegramFirstChat)
	for _, tc := range []struct {
		sourceType string
		args       []string
		wantOutput string
	}{
		{"ics", []string{"import-ics", "--identifier=example", "events.ics"}, "Events: 1 updated"},
		{"x", []string{"import-x", "--me=1", "x"}, "Messages: 1 added"},
		{"reddit", []string{"import-reddit", "--me=fictional_owner", "reddit"}, "comments.csv: 1 rows, 1 added"},
		{"google_chat", []string{"import", "google-chat", "--me=owner@example.com", "chat"}, "1 supplied, 1 added"},
		{"weechat", []string{"import", "weechat", "--me=alex", "--settled", "--timezone=UTC", "irc"}, "Messages: 1 added"},
		{"telegram", []string{"import-telegram", "telegram"}, "Messages:         1 added"},
		{"instagram_export", []string{"import", "instagram", "--account=orbit.example", "--self-name=Nova Example", testdata("fbmessenger/testdata/instagram")}, "Instagram: 2 threads processed"},
		{"signal_export", []string{"import", "signal-export", "--phone=+12025550123", testdata("signalexport/testdata/native-v1")}, "Import complete."},
		{"discord_package", []string{"import-discord-package", testdata("discord/testdata/package-csv")}, "Channels: 1 imported"},
		{"tiktok", []string{"import-tiktok", "example", testdata("tiktokexport/testdata/json")}, "Messages: 4 added"},
		{"linkedin_export", []string{"import-linkedin", "--me=https://www.linkedin.com/in/alex-example/", "example", testdata("linkedin/testdata/export")}, "Messages: 4 added"},
		{"line", []string{"import-line", linetest.Write(t, t.TempDir(), lineE2EFixture())}, "Import complete!"},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			f := newDaemonImportFixture(t)
			stdout, stderr, err := f.runIn(t.Context(), dir, tc.args...)
			require.NoError(t, err, stderr)
			assert.Contains(t, stdout, tc.wantOutput)
			assert.Equal(t, 1, f.count(t, "sources"))
			assert.Positive(t, f.count(t, "messages"))
		})
	}
}

func TestDaemonImportResumesAfterCancellation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	actual := t.TempDir()
	writeTelegramExport(t, filepath.Join(actual, "export"), telegramFirstChat+","+telegramSecondChat)
	link := filepath.Join(t.TempDir(), "link")
	require.NoError(os.Symlink(actual, link))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	var out, errOut bytes.Buffer
	err := f.adapter.RunCLICommand(ctx, api.CLIRunRequest{
		Args: []string{"import-telegram", "--log-level=debug", "export"}, Cwd: actual,
	}, func(event api.CLIRunEvent) error {
		if event.Type == cliStreamStdout {
			out.WriteString(event.Data)
			return nil
		}
		errOut.WriteString(event.Data)
		// The caller's own log reports each commit before the import goes on.
		if ctx.Err() == nil && strings.Contains(event.Data, "sql tx commit") && f.count(t, "messages") == 1 {
			cancel()
		}
		return nil
	})
	stdout, stderr := out.String(), errOut.String()
	require.ErrorIs(err, context.Canceled)
	assert.Contains(stdout, "Import interrupted. Re-run to continue.")
	assert.Contains(stderr, "Interrupted. Saving checkpoint...")
	assert.Equal(1, f.count(t, "messages"))
	assert.Equal(1, f.count(t, "account_identities"), "the committed messages need an owner")
	f.assertBuilds(t, 1)

	// The checkpoint names the directory without symbolic links. Windows keeps
	// the link in a process's working directory, so there it names another export.
	stdout, _, err = f.runIn(t.Context(), link, "import-telegram", "export")
	require.NoError(err)
	assert.Equal(runtime.GOOS != "windows", strings.Contains(stdout, "Resumed from checkpoint."), stdout)
	assert.Equal(2, f.count(t, "messages"))
	f.assertBuilds(t, 1, 2)
}

func TestDaemonImportOutputFailureKeepsCommittedMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	dir := t.TempDir()
	writeTelegramExport(t, dir, telegramFirstChat)
	disconnected := errors.New("caller disconnected")
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"import-telegram", dir}}, func(event api.CLIRunEvent) error {
		if f.count(t, "messages") > 0 {
			return disconnected
		}
		return nil
	})
	require.ErrorIs(err, disconnected)
	assert.Equal(1, f.count(t, "messages"))
	assert.Equal(1, f.count(t, "account_identities"), "the new source still gets its owner")
	f.assertBuilds(t, 1)

	stdout, _, err := f.run(t.Context(), "import-telegram", dir)
	require.NoError(err)
	assert.Contains(stdout, "Messages:         0 added")
}

// Two callers must not see each other's flags, output, or log level.
func TestDaemonImportsKeepConcurrentRequestsApart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	type result struct {
		stdout, stderr string
		err            error
	}
	const chatLog = "2024-07-15 12:00:01\t@alex\thello\n"
	ircDir, chatDir := t.TempDir(), t.TempDir()
	testutil.WriteFile(t, ircDir, "irc.example.#chat.weechatlog", []byte(chatLog))
	testutil.WriteFile(t, chatDir, "irc.other.#chat.weechatlog", []byte(chatLog))

	started, release := make(chan struct{}), make(chan struct{})
	first := make(chan result, 1)
	go func() {
		var out, errOut bytes.Buffer
		blocked := false
		err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{
			Args: []string{"import", "weechat", "--log-level=debug", "--me=alex", "--settled", "--timezone=UTC", ircDir},
		}, func(event api.CLIRunEvent) error {
			if !blocked {
				blocked = true
				close(started)
				<-release
			}
			if event.Type == cliStreamStderr {
				errOut.WriteString(event.Data)
			} else {
				out.WriteString(event.Data)
			}
			return nil
		})
		first <- result{out.String(), errOut.String(), err}
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		require.FailNow("the first import reported nothing")
	}
	stdout, stderr, err := f.run(t.Context(), "import", "weechat", "--me=blake", "--timezone=UTC", "--settled", chatDir)
	close(release)
	got := <-first
	require.NoError(err)
	require.NoError(got.err)
	assert.Contains(stdout, "on 1 networks")
	assert.Empty(stderr, "the other caller's debug log stays with that caller")
	assert.Contains(got.stderr, "sql tx commit")
	assert.Contains(got.stdout, "on 1 networks")
	assert.Equal(1, f.count(t, "messages WHERE is_from_me"), "only the first caller's nick sent a message")
}

// A panic used to end only the child process. The daemon must report it and
// release the attachment lease, or no later import could start.
func TestDaemonImportPanicReleasesAttachmentLease(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	pack := packfixture.New(t, attachmentjobs.New, true)
	f.adapter.attachmentMaintenance = pack.Maintenance
	dir := t.TempDir()
	writeTelegramExport(t, dir, telegramFirstChat)
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"import-telegram", dir}}, func(api.CLIRunEvent) error {
		panic("synthetic failure")
	})
	require.ErrorContains(err, "import stopped by an internal error: synthetic failure")

	// Packing excludes every ingest, so it waits for a lease that was not released.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	_, err = pack.Maintenance.Pack(ctx, 0)
	require.NoError(err)
}

// The daemon must open the file the caller's shell would have named.
func TestDaemonImportResolvesPathsLikeCallerShell(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	target, caller := t.TempDir(), t.TempDir()
	for dir, summary := range map[string]string{target: "Followed link", caller: "Collapsed text"} {
		testutil.WriteFile(t, dir, "events.ics", []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:"+summary+"\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
	}
	require.NoError(os.Mkdir(filepath.Join(target, "inside"), 0o700))
	require.NoError(os.Symlink(filepath.Join(target, "inside"), filepath.Join(caller, "link")))
	_, stderr, err := f.runIn(t.Context(), caller, "import-ics", "--identifier=example", "link/../events.ics")
	require.NoError(err, stderr)
	// Windows removes "link/.." from the text before it opens the file. Other
	// systems follow the link and then go up.
	want := "Followed link"
	if runtime.GOOS == "windows" {
		want = "Collapsed text"
	}
	require.Equal(1, f.count(t, "messages WHERE subject = '"+want+"'"))

	// An empty path is a mistake, not the caller's directory.
	_, _, err = f.runIn(t.Context(), target, "import-telegram", "")
	require.ErrorContains(err, "source directory not found")
}

// Settings saved after the daemon started apply to the next import, except the
// storage locations of the archive it has open.
func TestDaemonImportUsesSavedSettingsAndTracesSQL(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	dir := t.TempDir()
	writeTelegramExport(t, dir, telegramFirstChat)
	require.NoError(os.WriteFile(f.cfg.ConfigFilePath(), []byte("[log]\nsql_trace = true\n[data]\ndata_dir = \"/nonexistent\"\n"), 0o600))
	_, stderr, err := f.run(t.Context(), "import-telegram", dir)
	require.NoError(err, stderr)
	assert.Contains(stderr, "FROM sync_runs", "the caller sees the SQL it asked for")
	assert.Contains(stderr, "FROM sources WHERE source_type = ", "creating the source is part of the import")
	assert.Equal(1, f.count(t, "messages"))

	require.NoError(os.Remove(f.cfg.ConfigFilePath()))
	_, stderr, err = f.run(t.Context(), "import-telegram", dir)
	require.NoError(err, stderr)
	assert.NotContains(stderr, "FROM sync_runs")
	_, stderr, err = f.run(t.Context(), "import-telegram", "--log-sql", dir)
	require.NoError(err, stderr)
	assert.Contains(stderr, "FROM sync_runs")
}

// The daemon keeps its open archive after the saved storage settings change. The
// real cache child must refresh that archive, not the one saved for next time.
func TestDaemonImportRefreshesCacheOfOpenArchive(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL archives have no analytics cache")
	assert := assert.New(t)
	require := require.New(t)
	f := newDaemonImportFixture(t)
	f.adapter.options = invocationOptions{homeDir: f.cfg.HomeDir}
	buildCacheAfterDaemonImport = func(ctx context.Context, _ func(api.CLICacheBuildEvent) error) error {
		child, err := newBuildCacheSubprocessCommand(ctx, buildCacheModeAuto)
		require.NoError(err)
		stdout, stderr, err := runChildCommandForTest(ctx, child)
		require.NoError(err, "%s%s", stdout, stderr)
		return nil
	}
	saved := config.NewDefaultConfig()
	saved.Data.DataDir = t.TempDir()
	testutil.NewSQLiteTestStoreAt(t, saved.DatabaseDSN())
	require.NoError(os.WriteFile(f.cfg.ConfigFilePath(), fmt.Appendf(nil, "[data]\ndata_dir = %q\n", saved.Data.DataDir), 0o600))
	dir := t.TempDir()
	writeTelegramExport(t, dir, telegramFirstChat)

	_, stderr, err := f.run(t.Context(), "import-telegram", dir)
	require.NoError(err, stderr)
	require.False(cachebuild.NeedsBuild(f.cfg.DatabaseDSN(), f.cfg.AnalyticsDir()).NeedsBuild)
	assert.NoDirExists(saved.AnalyticsDir())
}

func TestDaemonCacheChildKeepsDatabasePasswordOutOfArguments(t *testing.T) {
	require := require.New(t)
	home := t.TempDir()
	cfg := lifecycleTestConfig(home)
	cfg.Data.DatabaseURL = "postgres://owner:synthetic-password@db.example/archive"
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{homeDir: home})
	child, err := newBuildCacheSubprocessCommand(ctx, buildCacheModeAuto)
	require.NoError(err)
	require.NotContains(strings.Join(child.Args, " "), "synthetic-password")

	// The child gets the running URL, though the saved settings name no database.
	stdout, stderr, err := runChildCommandForTest(t.Context(), child)
	require.ErrorContains(err, "build-cache is SQLite-only")
	require.NotContains(stdout+stderr+err.Error(), "synthetic-password")
}

func TestDaemonImportRejectsUnknownFormat(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import", "unknown-format")
	require.ErrorContains(t, err, "choose an import format")
	assert.Zero(t, f.count(t, "sources"))
}
