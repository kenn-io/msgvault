package cmd

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/inline"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

// runningInCI records CI before TestMain clears it for telemetry; prerequisite guards read this.
var runningInCI = os.Getenv("CI") != ""

func TestMain(m *testing.M) {
	// Set the child process's timezone before tests start HTTP servers or workers.
	// TZ alone does not select time.Local on Windows.
	if zone := os.Getenv(localTimezoneTestEnv); zone != "" {
		location, err := time.LoadLocation(zone)
		if err != nil {
			fmt.Fprintln(os.Stderr, "load test timezone:", err)
			os.Exit(1)
		}
		time.Local = location
	}
	if os.Getenv("GO_HELPER_MODE") == "mail-checkpoint" {
		TestHelperProcess(nil)
	}
	if os.Getenv("MSGVAULT_TEST_PLANNER_DB") != "" {
		runPlannerRefreshChild()
	}
	// Commands open throwaway databases with production durability.
	sqliteutil.SkipDiskSyncForTests()
	duckdbutil.SkipExtensionSignaturesForTest()
	// Port zero cannot reach Beeper Desktop. Explicit fixture URLs still win.
	newBeeperClient = func(url string, token desktop.TokenFunc, qps float64) *desktop.Client {
		return desktop.NewClient(cmp.Or(url, "http://127.0.0.1:0"), token, qps)
	}
	// Fixture servers need no provider pacing.
	newChatwootAPIClient = func(url string, accountID int64, token string) (*chatwoot.Client, error) {
		client, err := chatwoot.NewClient(url, accountID, token)
		if err != nil {
			return nil, err
		}
		return client.WithoutRateLimit(), nil
	}
	// Tests that run serve must never launch a real daemon.
	startServeBackgroundProcessForRun = func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return nil, errors.New("test reached the real background daemon launcher; stub it with stubStartServeBackgroundProcess or disable daemon auto-start")
	}
	// Refreshing the analytics cache takes most of the time of an import or a
	// removal. Tests that check the cache call useRealCacheRebuild.
	buildCacheAfterWrite = func(context.Context, string, string, ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
		return &cachebuild.Result{Skipped: true}, nil
	}
	buildCacheAfterRemoval = func(context.Context, string, string, bool, bool, ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
		return &cachebuild.Result{Skipped: true}, nil
	}
	// Single-route remote stubs omit /api/v1/health. Schema-probe tests re-enable it.
	remoteAPISchemaCheckEnabled = false
	os.Exit(testutil.RunWithTempHome(m, func(root, home string) error {
		localEmbeddingsDir = func() (string, error) { return filepath.Join(home, "embeddings"), nil }
		return setupCLITestEnvironment(context.Background(), root, home)
	}))
}

// useRealCacheRebuild makes writes and account removals in this test refresh the
// analytics cache. A parallel test must not call it.
func useRealCacheRebuild(t *testing.T) {
	t.Helper()
	afterWrite, afterRemoval := buildCacheAfterWrite, buildCacheAfterRemoval
	buildCacheAfterWrite, buildCacheAfterRemoval = cachebuild.BuildAuto, cachebuild.BuildLocked
	t.Cleanup(func() { buildCacheAfterWrite, buildCacheAfterRemoval = afterWrite, afterRemoval })
}

// recordCacheRebuilds replaces the analytics cache build for writes to cfg's
// archive. The result holds one entry for each requested build: the number of
// messages that the archive had committed by then. A parallel test must not
// call it.
func recordCacheRebuilds(t *testing.T, cfg *config.Config) *[]int {
	t.Helper()
	var committed []int
	previous := buildCacheAfterWrite
	buildCacheAfterWrite = func(ctx context.Context, dbPath, analyticsDir string, _ ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
		assert.Equal(t, cfg.DatabaseDSN(), dbPath)
		assert.Equal(t, cfg.AnalyticsDir(), analyticsDir)
		st, err := store.OpenReadOnlyContext(ctx, dbPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = st.Close() }()
		var messages int
		if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages`).Scan(&messages); err != nil {
			return nil, err
		}
		committed = append(committed, messages)
		return &cachebuild.Result{ExportedCount: int64(messages)}, nil
	}
	t.Cleanup(func() { buildCacheAfterWrite = previous })
	return &committed
}

func setupCLITestEnvironment(ctx context.Context, root, home string) error {
	// Clear the token before launching go env.
	if err := os.Unsetenv(clirun.EnvBeeperToken); err != nil {
		return err
	}
	// Keep the PATH stub outside the home so tests start with an empty archive.
	name, script := "inline", "#!/bin/sh\nexit 86\n"
	if runtime.GOOS == "windows" {
		name, script = "inline.cmd", "@exit /b 86\r\n"
	}
	stub := filepath.Join(root, name)
	if err := os.WriteFile(stub, []byte(script), 0700); err != nil {
		return err
	}
	if err := preserveGoBuildPaths(ctx); err != nil {
		return fmt.Errorf("resolve Go build paths: %w", err)
	}
	// A disabled reporter turns telemetry off for the whole process. Tests
	// build no project key, so opting in here sends nothing.
	if err := errors.Join(
		os.Setenv("MSGVAULT_HOME", home),
		os.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH")),
		os.Setenv(posthog.GenericEnabledEnv, "1"),
		os.Unsetenv("CI"), os.Unsetenv("DO_NOT_TRACK"),
	); err != nil {
		return err
	}
	if path, err := exec.LookPath("inline"); err != nil || path != stub {
		return errors.New("inline must resolve to the test stub")
	}
	return nil
}

// testutil.SecretCommand needs the caller's caches and persisted Go settings after
// HOME changes. Leave explicit overrides alone, including GOENV=off.
func preserveGoBuildPaths(ctx context.Context) error {
	var missing []string
	for _, key := range []string{"GOCACHE", "GOMODCACHE", "GOPATH", "GOENV"} {
		if os.Getenv(key) == "" {
			missing = append(missing, key)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	args := append([]string{"env", "-json"}, missing...)
	out, err := exec.CommandContext(ctx, "go", args...).Output()
	if errors.Is(err, exec.ErrNotFound) {
		// Re-executed test helpers can have a restricted PATH without Go.
		return nil
	}
	if err != nil {
		return fmt.Errorf("run go env -json: %w", err)
	}
	var paths map[string]string
	if err := json.Unmarshal(out, &paths); err != nil {
		return err
	}
	for _, key := range missing {
		if err := os.Setenv(key, paths[key]); err != nil {
			return err
		}
	}
	return nil
}

func checkCLILocalSourceDefaults(t *testing.T, caller string, st *store.Store, cfg *config.Config) {
	t.Helper()
	home := os.Getenv("MSGVAULT_HOME")
	require.NotEmpty(t, home)
	require.NotEqual(t, caller, home)
	require.Equal(t, home, cfg.Data.DataDir)
	path, err := importcmd.DefaultChatDBPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "Library", "Messages", "chat.db"), path)

	// An empty source path must fail at the missing database in this home.
	cfg.Analytics.AutoBuildCache = false
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	err = runScheduledWhatsAppApple(ctx, st, config.WhatsAppAppleSource{Phone: "+15550000000"})
	var missing *os.PathError
	require.ErrorAs(t, err, &missing)
	assert.Equal(t, filepath.Join(home, defaultWhatsAppAppleStorePath), missing.Path)

	_, present := os.LookupEnv(clirun.EnvBeeperToken)
	assert.False(t, present)
	_, err = inline.NewCLIClient("").Me(t.Context())
	assert.ErrorContains(t, err, "inline CLI exited with status 86")
}

func TestCLIBeeperDefaultURL(t *testing.T) {
	// Inspect the actual request without dialing even if the default regresses.
	cfg := config.NewDefaultConfig()
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	wantURL := "http://127.0.0.1:0"
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, wantURL+"/v1/accounts", r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})
	_, err := beeperClient(cfg, "synthetic").ListAccounts(t.Context())
	require.NoError(t, err)
	wantURL = "https://fixture.example"
	cfg.Beeper.URL = wantURL
	_, err = beeperClient(cfg, "synthetic").ListAccounts(t.Context())
	require.NoError(t, err)
	// Only the CLI overrides the default, never the library itself.
	wantURL = "http://localhost:23373"
	client := desktop.NewClient("", func(context.Context) (string, error) { return "synthetic", nil }, 0)
	_, err = client.ListAccounts(t.Context())
	require.NoError(t, err)
}

func TestCLITestsDoNotPurgeCallerAttachments(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	if caller := os.Getenv("MSGVAULT_TEST_ISOLATION_CHILD"); caller != "" {
		cfg := config.NewDefaultConfig()
		st := testutil.NewTestStore(t)
		checkCLILocalSourceDefaults(t, caller, st, cfg)
		// Reproduce an incomplete fixture override: DataDir still uses the
		// process default. TestMain must keep that default away from the caller.
		cfg.HomeDir = t.TempDir()
		hash := strings.Repeat("ab", 32)
		path := seedAttachmentFile(t, cfg.AttachmentsDir(), hash[:2]+"/"+hash, "test-owned orphan")
		command := mediapurge.Runtime{Open: clitest.OpenArchive(st, cfg)}.Command()
		command.SetOut(io.Discard)
		command.SetErr(io.Discard)
		command.SetArgs([]string{"--yes"})
		require.NoError(command.Execute())
		assert.NoFileExists(path, "the real purge must execute inside the test process")
		return
	}

	callerHome := t.TempDir()
	hash := strings.Repeat("cd", 32)
	path := seedAttachmentFile(t, filepath.Join(callerHome, "attachments"), hash[:2]+"/"+hash, "caller-owned recording")
	executable, err := os.Executable()
	require.NoError(err)
	child := exec.CommandContext(t.Context(), executable, "-test.run=^TestCLITestsDoNotPurgeCallerAttachments$")
	child.Env = append(os.Environ(), "MSGVAULT_TEST_ISOLATION_CHILD="+callerHome,
		"HOME="+callerHome, "USERPROFILE="+callerHome, "MSGVAULT_HOME="+callerHome,
		clirun.EnvBeeperToken+"=synthetic-token")
	output, err := child.CombinedOutput()
	require.NoError(err, "%s", output)
	payload, err := os.ReadFile(path)
	require.NoError(err, "running the tests must not delete the caller's attachments")
	assert.Equal("caller-owned recording", string(payload))
}
