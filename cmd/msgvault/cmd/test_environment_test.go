package cmd

import (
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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/telemetry/posthog"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/inline"
	"go.kenn.io/msgvault/internal/testutil"
)

// runningInCI records CI before TestMain clears it for telemetry; prerequisite guards read this.
var runningInCI = os.Getenv("CI") != ""

func TestMain(m *testing.M) {
	if os.Getenv("GO_HELPER_MODE") == "mail-checkpoint" {
		TestHelperProcess(nil)
	}
	if os.Getenv("MSGVAULT_TEST_PLANNER_DB") != "" {
		runPlannerRefreshChild()
	}
	// Port zero cannot reach Beeper Desktop. Explicit fixture URLs still win.
	beeper.DefaultBaseURL = "http://127.0.0.1:0"
	// Tests that run serve must never launch a real daemon.
	startServeBackgroundProcessForRun = func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return nil, errors.New("test reached the real background daemon launcher; stub it with stubStartServeBackgroundProcess or disable daemon auto-start")
	}
	// Single-route remote stubs omit /api/v1/health. Schema-probe tests re-enable it.
	remoteAPISchemaCheckEnabled = false
	os.Exit(testutil.RunWithTempHome(m, func(root, home string) error {
		localEmbeddingsDir = func() (string, error) { return filepath.Join(home, "embeddings"), nil }
		return setupCLITestEnvironment(context.Background(), root, home)
	}))
}

func setupCLITestEnvironment(ctx context.Context, root, home string) error {
	// Keep the PATH stub outside the home so tests start with an empty archive.
	name, script := "inline", "#!/bin/sh\nexit 86\n"
	if runtime.GOOS == "windows" {
		name, script = "inline.cmd", "@exit /b 86\r\n"
	}
	stub := filepath.Join(root, name)
	if err := os.WriteFile(stub, []byte(script), 0700); err != nil {
		return err
	}
	env := map[string]string{
		"MSGVAULT_HOME":       home,
		"PATH":                root + string(os.PathListSeparator) + os.Getenv("PATH"),
		clirun.EnvBeeperToken: "",
		// Serve builds a telemetry reporter, and a disabled one switches telemetry off for the
		// whole process for good. Opt in so no test leaves that switch behind for a later one.
		// The tests build no project key, so nothing is sent.
		posthog.GenericEnabledEnv: "1", "CI": "", "DO_NOT_TRACK": "",
	}
	if err := preserveGoBuildPaths(ctx, env); err != nil {
		return fmt.Errorf("resolve Go build paths: %w", err)
	}
	for name, value := range env {
		var err error
		if value == "" {
			err = os.Unsetenv(name)
		} else {
			err = os.Setenv(name, value)
		}
		if err != nil {
			return err
		}
	}
	if path, err := exec.LookPath("inline"); err != nil || path != stub {
		return errors.New("inline must resolve to the test stub")
	}
	return nil
}

// buildNativeCLI needs the caller's caches and persisted Go settings after
// HOME changes. Leave explicit overrides alone, including GOENV=off.
func preserveGoBuildPaths(ctx context.Context, env map[string]string) error {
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
		return err
	}
	var paths map[string]string
	if err := json.Unmarshal(out, &paths); err != nil {
		return err
	}
	for _, key := range missing {
		env[key] = paths[key]
	}
	return nil
}

func checkCLILocalSourceDefaults(t *testing.T, caller string, cfg *config.Config) {
	t.Helper()
	home := os.Getenv("MSGVAULT_HOME")
	require.NotEmpty(t, home)
	require.NotEqual(t, caller, home)
	require.Equal(t, home, cfg.Data.DataDir)
	require.Equal(t, home, os.Getenv("HOME"))
	require.Equal(t, home, os.Getenv("USERPROFILE"))
	path, err := defaultChatDBPath()
	require.NoError(t, err)
	require.Equal(t, filepath.Join(home, "Library", "Messages", "chat.db"), path)
	if _, err := exec.LookPath("go"); err == nil {
		assert.Equal(t, filepath.Join(caller, "go"), os.Getenv("GOPATH"))
		assert.Equal(t, filepath.Join(caller, "go", "pkg", "mod"), os.Getenv("GOMODCACHE"))
	}
	_, present := os.LookupEnv(clirun.EnvBeeperToken)
	assert.False(t, present)

	// Inspect the actual request without dialing even if the default regresses.
	previous := http.DefaultTransport
	defer func() { http.DefaultTransport = previous }()
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "http://127.0.0.1:0/v1/accounts", r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})
	_, err = beeperClient(cfg, "synthetic").ListAccounts(t.Context())
	require.NoError(t, err)

	_, err = inline.NewCLIClient("").Me(t.Context())
	assert.ErrorContains(t, err, "inline CLI exited with status 86")
}

func TestCLITestsDoNotPurgeCallerAttachments(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	if caller := os.Getenv("MSGVAULT_TEST_ISOLATION_CHILD"); caller != "" {
		cfg := config.NewDefaultConfig()
		checkCLILocalSourceDefaults(t, caller, cfg)
		// Reproduce an incomplete fixture override: DataDir still uses the
		// process default. TestMain must keep that default away from the caller.
		cfg.HomeDir = t.TempDir()
		hash := strings.Repeat("ab", 32)
		path := seedAttachmentFile(t, cfg.AttachmentsDir(), hash[:2]+"/"+hash, "test-owned orphan")
		fixture := purgeMediaFixture{store: testutil.NewTestStore(t), config: cfg}
		command := newPurgeExcludedMediaLocalCmd(fixture.deps())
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
		clirun.EnvBeeperToken+"=synthetic-token",
		// Let Go derive its module cache from the synthetic caller's home.
		"GOENV=off", "GOTOOLCHAIN=local", "GOPATH=", "GOMODCACHE=")
	output, err := child.CombinedOutput()
	require.NoError(err, "%s", output)
	payload, err := os.ReadFile(path)
	require.NoError(err, "running the tests must not delete the caller's attachments")
	assert.Equal("caller-owned recording", string(payload))
}
