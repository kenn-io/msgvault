package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/testutil"
)

// These tests cover what every command gets from runRequest. They use a small
// command of their own, so provider tests only need to cover their provider.

// requestFixture is a daemon with an open archive and a readable log.
type requestFixture struct {
	*storeAPIAdapter

	log *strings.Builder
}

func newRequestFixture(t *testing.T) requestFixture {
	t.Helper()
	log := &strings.Builder{}
	return requestFixture{&storeAPIAdapter{
		store: testutil.NewTestStore(t), config: sourceTestConfig(t), logger: slog.New(slog.NewTextHandler(log, nil)),
	}, log}
}

type requestResult struct {
	stdout, stderr, outcome, exitCode string
	err                               error
}

// request runs "msgvault example" with args for one caller.
func (f requestFixture) request(ctx context.Context, run func(*cobra.Command) error, args ...string) requestResult {
	var out, errOut, outcome, exitCode strings.Builder
	streams := map[string]*strings.Builder{
		cliStreamStdout: &out,
		cliStreamStderr: &errOut,
		"outcome":       &outcome,
		"exit_code":     &exitCode,
	}
	err := f.requestTo(ctx, func(stream, data string) error {
		if target := streams[stream]; target != nil {
			_, _ = target.WriteString(data)
		}
		return nil
	}, run, args...)
	return requestResult{out.String(), errOut.String(), outcome.String(), exitCode.String(), err}
}

func (f requestFixture) requestTo(ctx context.Context, emit func(stream, data string) error, run func(*cobra.Command) error, args ...string) error {
	command := &cobra.Command{Use: "example", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd) }}
	command.Flags().Bool(flagJSON, false, "")
	command.Flags().String("name", "", "")
	return f.runRequest(ctx, commandRequest{Args: append([]string{"example"}, args...), emit: emit}, command)
}

func decodeRequestError(t *testing.T, stderr string) cliErrorRecord {
	t.Helper()
	var result struct {
		Error cliErrorRecord `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &result), stderr)
	return result.Error
}

func TestRequestReadsSavedConfig(t *testing.T) {
	assert := assert.New(t)
	f := newRequestFixture(t)
	f.config.Vector.DBPath = filepath.Join(f.config.HomeDir, "running-vectors.db")
	var got *config.Config
	read := func(cmd *cobra.Command) error {
		got = invocationFromCommand(cmd).cfg
		return nil
	}

	require.NoError(t, f.request(t.Context(), read).err, "the file is optional")
	assert.Equal(f.config.Data, got.Data)
	assert.NoFileExists(f.config.ConfigFilePath())

	saved := *f.config
	saved.Identity.Addresses = []string{"new@example.com"}
	saved.Data.DataDir = t.TempDir()
	saved.Vector.DBPath = filepath.Join(saved.Data.DataDir, "vectors.db")
	saved.Vector.Embeddings.Model = "new-model"
	require.NoError(t, saved.Save())
	require.NoError(t, f.request(t.Context(), read).err)
	assert.Equal([]string{"new@example.com"}, got.Identity.Addresses)
	assert.Equal(f.config.Data, got.Data, "the archive stays the one the daemon has open")
	assert.Equal(f.config.Vector, got.Vector, "so does its vector index, with the settings in use")

	consent := &cobra.Command{Use: "consent", RunE: func(cmd *cobra.Command, _ []string) error { return read(cmd) }}
	provider := &cobra.Command{Use: personProviderCommandName}
	provider.AddCommand(consent)
	request := commandRequest{Args: []string{personProviderCommandName, "consent"}, emit: func(string, string) error { return nil }}
	require.NoError(t, f.runRequest(t.Context(), request, provider))
	assert.Equal("new-model", got.Vector.Embeddings.Model, "a consent covers the saved provider and policy")
	assert.Equal(f.config.Vector.DBPath, got.Vector.DBPath)
	assert.Empty(f.config.Identity.Addresses, "the daemon keeps its own settings")

	require.NoError(t, os.WriteFile(f.config.ConfigFilePath(), []byte("[log]\nlevel = ]"), 0o600))
	got = nil
	result := f.request(t.Context(), read)
	require.EqualError(t, result.err, cliSubprocessExitSentinel)
	assert.Contains(result.stderr, "Error: load config: decode config:")
	assert.Nil(got, "the command must not run")
}

// The archive's policy can be newer than the settings the daemon started with, so
// a missing file must not bring those back.
func TestRequestKeepsPolicyWithoutConfigFile(t *testing.T) {
	f := newRequestFixture(t)
	limit := func() int {
		settings, err := f.store.ConversationPolicySettingsContext(t.Context())
		require.NoError(t, err)
		return settings.MaxParticipants["slack"]
	}
	write := func(cmd *cobra.Command) error {
		finish, err := preparePolicyWrite(cmd.Context(), f.store)
		if err != nil {
			return err
		}
		finish()
		return nil
	}
	saved := *f.config
	saved.Slack.MaxParticipants = 50
	require.NoError(t, saved.Save())
	result := f.request(t.Context(), write)
	require.NoError(t, result.err, result.stderr)
	require.Equal(t, 50, limit(), "a policy saved after startup applies")

	require.NoError(t, os.Remove(f.config.ConfigFilePath()))
	result = f.request(t.Context(), write)
	require.NoError(t, result.err, result.stderr)
	assert.Equal(t, 50, limit())
	assert.Empty(t, result.stderr)
}

func TestRequestCancellation(t *testing.T) {
	failure := errors.New("disk full")
	for _, tc := range []struct {
		name   string
		result func(ctx context.Context) error
		stderr string
		is     error
	}{
		{"stopped", func(ctx context.Context) error { return fmt.Errorf("list: %w", ctx.Err()) }, "Error: Interrupted\n", context.Canceled}, // whether or not a note came first
		{"finished anyway", func(context.Context) error { return nil }, "", nil},
		{"failed too", func(ctx context.Context) error { return errors.Join(ctx.Err(), failure) }, "disk full", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result := f.request(ctx, func(cmd *cobra.Command) error {
				cancel()
				<-cmd.Context().Done()
				return tc.result(cmd.Context())
			})
			assert.Contains(t, result.stderr, tc.stderr)
			if tc.stderr == "" {
				require.NoError(t, result.err)
				return
			}
			require.ErrorContains(t, result.err, cliSubprocessExitSentinel)
			assert.Equal(t, tc.is != nil, errors.Is(result.err, context.Canceled), "a real failure is not an interruption")
		})
	}
	t.Run("note while stopping", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		noted := make(chan struct{})
		var output strings.Builder
		err := newRequestFixture(t).requestTo(ctx, func(stream, data string) error {
			if stream == cliStreamStdout || stream == cliStreamStderr {
				output.WriteString(data)
			}
			if data == "Saving...\n" {
				close(noted)
			}
			return nil
		}, func(cmd *cobra.Command) error {
			defer noteInterrupt(cmd, "Saving...")()
			cancel()
			<-noted // the caller reads the note while the command still saves
			return cmd.Context().Err()
		})
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, "Saving...\nError: Interrupted\n", output.String())
	})
	t.Run("before the start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		result := newRequestFixture(t).request(ctx, func(*cobra.Command) error { panic("must not run") })
		require.ErrorIs(t, result.err, context.Canceled)
		assert.Empty(t, result.stderr)
	})
}

// A command stops at the first output its caller cannot receive.
func TestRequestStopsWhenOutputFails(t *testing.T) {
	closed := errors.New("closed output")
	for _, tc := range []struct {
		name string
		emit func() error
		want string
	}{
		{"error", func() error { return closed }, "closed output"},
		{"panic", func() error { panic("sensitive payload") }, "unexpected internal failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRequestFixture(t)
			writes := 0
			err := f.requestTo(t.Context(), func(string, string) error {
				writes++
				return tc.emit()
			}, func(cmd *cobra.Command) error {
				_, err := io.WriteString(cmd.OutOrStdout(), "first")
				require.Error(t, err)
				require.ErrorIs(t, cmd.Context().Err(), context.Canceled, "work that prints nothing must stop too")
				_, err = io.WriteString(cmd.ErrOrStderr(), "second")
				require.Error(t, err)
				return nil
			})
			require.EqualError(t, err, tc.want)
			assert.Equal(t, 1, writes)
		})
	}
	t.Run("panic in the SQL trace", func(t *testing.T) {
		f := newRequestFixture(t)
		writes := 0
		err := f.requestTo(t.Context(), func(string, string) error {
			writes++
			panic("sensitive payload")
		}, func(cmd *cobra.Command) error {
			// The store writes its trace while it holds the policy lock.
			require.ErrorIs(t, f.store.ReconcileConversationPolicyMediaProgress(cmd.Context()), context.Canceled)
			return nil
		}, "--log-sql")
		require.EqualError(t, err, "unexpected internal failure")
		assert.Equal(t, 1, writes)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		require.NoError(t, f.store.ReconcileConversationPolicyMediaProgress(ctx), "the lock must be free again")
	})
	t.Run("after the end", func(t *testing.T) {
		f := newRequestFixture(t)
		var late io.Writer
		writes := 0
		require.NoError(t, f.requestTo(t.Context(), func(string, string) error {
			writes++
			return nil
		}, func(cmd *cobra.Command) error {
			late = cmd.OutOrStdout()
			return nil
		}))
		_, _ = io.WriteString(late, "from a worker that is still running")
		assert.Zero(t, writes)
	})
}

func TestRequestPanicFailsOnlyItself(t *testing.T) {
	f := newRequestFixture(t)
	fail := func(*cobra.Command) error { panic("sensitive payload") }
	result := f.request(t.Context(), fail)
	require.EqualError(t, result.err, cliSubprocessExitSentinel)
	assert.Equal(t, "Error: unexpected internal failure\n", result.stderr)
	result = f.request(t.Context(), fail, "--json")
	assert.Equal(t, "unexpected internal failure", decodeRequestError(t, result.stderr).Message)
	require.NoError(t, f.request(t.Context(), func(*cobra.Command) error { return nil }).err)
}

// crashRequest runs command as the daemon does and panics in its next query once
// ready is true. A panic in the caller's output would only be a failed write.
func crashRequest(t *testing.T, a *storeAPIAdapter, command *cobra.Command, ready func() bool, args ...string) {
	t.Helper()
	leaf, _, err := command.Find(args[1:])
	require.NoError(t, err)
	crashed := false
	trace := slog.New(slog.NewTextHandler(archiveOutput(func(string) error {
		if !crashed && ready() {
			crashed = true
			panic("synthetic failure")
		}
		return nil
	}), &slog.HandlerOptions{Level: slog.LevelDebug}))
	run := leaf.RunE
	leaf.RunE = func(cmd *cobra.Command, args []string) error {
		cmd.SetContext(sqltrace.WithLogger(cmd.Context(), trace, sqltrace.Options{FullTrace: true}))
		return run(cmd, args)
	}
	var stderr strings.Builder
	err = a.runRequest(t.Context(), commandRequest{Args: args, emit: func(stream, data string) error {
		if stream == cliStreamStderr {
			stderr.WriteString(data)
		}
		return nil
	}}, command)
	require.EqualError(t, err, cliSubprocessExitSentinel)
	require.True(t, crashed, "the command never got that far")
	require.Contains(t, stderr.String(), "Error: unexpected internal failure\n")
}

func TestOverlappingRequestsStayApart(t *testing.T) {
	assert := assert.New(t)
	f := newRequestFixture(t)
	query := func(cmd *cobra.Command) error {
		name := invocationStringFlag(cmd.Flags(), "name")
		if _, err := f.store.ListSourcesContext(cmd.Context(), name); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "name=%q", name)
		return nil
	}
	started, release := make(chan struct{}), make(chan struct{})
	first := make(chan requestResult, 1)
	go func() {
		first <- f.request(t.Context(), func(cmd *cobra.Command) error {
			close(started)
			<-release
			return query(cmd)
		}, "--name=first", "--log-sql")
	}()
	var early requestResult
	select {
	case <-started:
	case early = <-first:
		require.FailNow(t, "the first request ended early", "%+v", early)
	}
	second := f.request(t.Context(), query)
	close(release)
	got := <-first
	require.NoError(t, second.err)
	require.NoError(t, got.err)
	assert.Equal(`name=""`, second.stdout)
	assert.NotContains(second.stderr, "FROM sources", "the other caller asked for the SQL trace")
	assert.Equal(`name="first"`, got.stdout)
	assert.Contains(got.stderr, "FROM sources")
}

func TestRequestRendersErrors(t *testing.T) {
	assert := assert.New(t)
	f := newRequestFixture(t)
	fail := func(cmd *cobra.Command) error { return withHint(errors.New("no such account"), "add it first") }
	result := f.request(t.Context(), fail)
	require.EqualError(t, result.err, cliSubprocessExitSentinel)
	assert.Contains(result.stderr, "Error: no such account\n")
	assert.Contains(result.stderr, "hint: add it first")
	assert.Contains(f.log.String(), "no such account", "the daemon log keeps the cause")

	result = f.request(t.Context(), fail, "--json")
	require.EqualError(t, result.err, cliSubprocessExitSentinel)
	record := decodeRequestError(t, result.stderr)
	assert.Equal("no such account", record.Message)
	assert.Equal("add it first", record.Hint)
	assert.Empty(result.stdout)

	record = decodeRequestError(t, f.request(t.Context(), fail, "--bogus", "--json").stderr)
	assert.Contains(record.Message, "unknown flag: --bogus")
	assert.Contains(record.Hint, "msgvault example --help")
	result = f.request(t.Context(), fail, "--log-level=nope")
	assert.Contains(result.stderr, "hint: choose one of: debug, info, warn, error")

	result = f.request(t.Context(), func(*cobra.Command) error { return ErrSyncPaused })
	require.NoError(t, result.err)
	assert.Equal("paused", result.outcome)
	assert.Empty(result.stderr)
}

func TestRequestDiagnosticsReachCallerAndDaemonLog(t *testing.T) {
	assert := assert.New(t)
	f := newRequestFixture(t)
	report := func(cmd *cobra.Command) error {
		log := loggerFromContext(cmd.Context())
		log.Warn("skipped a file")
		log.Info("read a file")
		log.Debug("opened a file")
		return nil
	}
	result := f.request(t.Context(), report)
	require.NoError(t, result.err)
	assert.Contains(result.stderr, "skipped a file")
	assert.NotContains(result.stderr, "read a file")
	assert.Equal(1, strings.Count(f.log.String(), "skipped a file"))

	result = f.request(t.Context(), report, "--verbose")
	require.NoError(t, result.err)
	for _, message := range []string{"skipped a file", "read a file", "opened a file"} {
		assert.Contains(result.stderr, message)
	}
	assert.NotContains(f.log.String(), "read a file", "only warnings go to the daemon log")

	// "msgvault serve --verbose --log-sql" asked for its own log only.
	f.options = invocationOptions{verbose: true, logSQL: true}
	result = f.request(t.Context(), report, "--log-level=error")
	require.NoError(t, result.err)
	assert.Empty(result.stderr)
}

// Another msgvault process can hold the cache for minutes. The caller must see
// why its command does not end, and a caller that is gone must not turn a
// current cache into a full rebuild.
func TestRequestSaysThatItWaitsForAnotherCacheBuild(t *testing.T) {
	const notice = "Waiting for another msgvault process to finish a cache build...\n"
	f := newRequestFixture(t)
	st := testutil.NewSQLiteTestStoreAt(t, f.config.DatabaseDSN())
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "one", "Subject", "body")
	require.NoError(t, err)
	_, err = cachebuild.BuildAuto(t.Context(), f.config.DatabaseDSN(), f.config.AnalyticsDir())
	require.NoError(t, err)
	builds := 0
	previous := streamCacheBuild
	t.Cleanup(func() { streamCacheBuild = previous })
	streamCacheBuild = func(context.Context, buildCacheMode, func(api.CLICacheBuildEvent) error) error {
		builds++
		return nil
	}
	stubBuildCacheSubprocess(t, func(context.Context, bool) error {
		builds++
		return nil
	})
	// refresh runs while another build owns the cache. That build ends only once
	// the caller was told about it. repair-message has an endpoint of its own.
	refresh := func(repairMessage bool, fail error) (string, error) {
		t.Helper()
		lock, err := cachebuild.CacheBuilderFileLock(f.config.AnalyticsDir())
		require.NoError(t, err)
		locked, err := lock.TryLock()
		require.NoError(t, err)
		require.True(t, locked)
		var events strings.Builder
		emit := func(stream, data string) error {
			events.WriteString(stream + ":" + data)
			if data == notice {
				require.NoError(t, lock.Unlock())
			}
			return fail
		}
		if repairMessage {
			stderr := archiveOutput(func(data string) error { return emit(cliStreamStderr, data) })
			err = f.gmailArchive(f.invocationContext(t.Context()), stderr).RefreshCache(t.Context())
		} else {
			err = f.requestTo(t.Context(), emit, func(cmd *cobra.Command) error { return refreshRequestCache(cmd.Context()) })
		}
		return events.String(), err
	}
	for _, repairMessage := range []bool{false, true} {
		events, err := refresh(repairMessage, nil)
		require.NoError(t, err)
		assert.Equal(t, cliStreamStderr+":"+notice, events, "a JSON result on stdout must stay readable")
	}
	closed := errors.New("closed output")
	_, err = refresh(false, closed)
	require.ErrorIs(t, err, closed)
	assert.Zero(t, builds, "the cache is current")
}

// A canceled command holds the archive while it publishes its last changes, so
// that work gets a time limit. An uncanceled one has none.
func TestCacheRefreshStopsAfterCancelGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		ctx, stop := withCancelGrace(parent)
		defer stop()
		time.Sleep(time.Hour)
		require.NoError(t, ctx.Err(), "a running command has no limit")

		cancelParent()
		time.Sleep(canceledRefreshGrace - time.Second)
		require.NoError(t, ctx.Err(), "a canceled command can still publish")
		time.Sleep(2 * time.Second)
		assert.ErrorIs(t, ctx.Err(), context.Canceled)
	})
}
