package cmd

import (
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
	root, err := os.MkdirTemp("", "msgvault-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create CLI test home:", err)
		os.Exit(1)
	}
	testHome := filepath.Join(root, "home")
	if err := setupCLITestEnvironment(root, testHome); err != nil {
		_ = os.RemoveAll(root)
		fmt.Fprintln(os.Stderr, "set CLI test environment:", err)
		os.Exit(1)
	}
	// Port zero cannot reach Beeper Desktop. Explicit fixture URLs still win.
	beeper.DefaultBaseURL = "http://127.0.0.1:0"
	localEmbeddingsDir = func() (string, error) { return filepath.Join(testHome, "embeddings"), nil }
	// Tests that run serve must never launch a real daemon.
	startServeBackgroundProcessForRun = func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return nil, errors.New("test reached the real background daemon launcher; stub it with stubStartServeBackgroundProcess or disable daemon auto-start")
	}
	// Single-route remote stubs omit /api/v1/health. Schema-probe tests re-enable it.
	remoteAPISchemaCheckEnabled = false
	exitCode := m.Run()
	if err := os.RemoveAll(root); err != nil {
		fmt.Fprintln(os.Stderr, "remove CLI test home:", err)
		exitCode = 1
	}
	os.Exit(exitCode)
}

func setupCLITestEnvironment(root, home string) error {
	// Keep the PATH stub outside the home so tests start with an empty archive.
	if err := os.Mkdir(home, 0700); err != nil {
		return err
	}
	name, script := "inline", "#!/bin/sh\nexit 1\n"
	if runtime.GOOS == "windows" {
		name, script = "inline.cmd", "@exit /b 1\r\n"
	}
	stub := filepath.Join(root, name)
	if err := os.WriteFile(stub, []byte(script), 0700); err != nil {
		return err
	}
	for name, value := range map[string]string{
		// Apple imports use os.UserHomeDir independently of the archive path.
		"HOME": home, "USERPROFILE": home, "MSGVAULT_HOME": home,
		"PATH":                root + string(os.PathListSeparator) + os.Getenv("PATH"),
		clirun.EnvBeeperToken: "",
		// Serve builds a telemetry reporter, and a disabled one switches telemetry off for the
		// whole process for good. Opt in so no test leaves that switch behind for a later one.
		// The tests build no project key, so nothing is sent.
		posthog.GenericEnabledEnv: "1", "CI": "", "DO_NOT_TRACK": "",
	} {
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

func TestCLILocalSourceDefaults(t *testing.T) {
	caller := os.Getenv("MSGVAULT_TEST_LOCAL_SOURCES_CHILD")
	if caller == "" {
		executable, err := os.Executable()
		require.NoError(t, err)
		child := exec.CommandContext(t.Context(), executable, "-test.run=^TestCLILocalSourceDefaults$")
		caller = t.TempDir()
		child.Env = append(os.Environ(), "MSGVAULT_TEST_LOCAL_SOURCES_CHILD="+caller,
			"HOME="+caller, "USERPROFILE="+caller, "MSGVAULT_HOME="+caller,
			clirun.EnvBeeperToken+"=synthetic-token")
		output, err := child.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}

	home := os.Getenv("MSGVAULT_HOME")
	require.NotEqual(t, caller, home)
	assert.Equal(t, home, os.Getenv("HOME"))
	assert.Equal(t, home, os.Getenv("USERPROFILE"))
	path, err := defaultChatDBPath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "Library", "Messages", "chat.db"), path)
	_, present := os.LookupEnv(clirun.EnvBeeperToken)
	assert.False(t, present)

	// Inspect the actual request without dialing even if the default regresses.
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		assert.Equal(t, "http://127.0.0.1:0/v1/accounts", r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("[]"))}, nil
	})
	_, err = beeperClient(config.NewDefaultConfig(), "synthetic").ListAccounts(t.Context())
	require.NoError(t, err)

	inline, err := exec.LookPath("inline")
	require.NoError(t, err)
	assert.Equal(t, filepath.Dir(home), filepath.Dir(inline))
}

func TestCLITestsDoNotPurgeCallerAttachments(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	if os.Getenv("MSGVAULT_TEST_ISOLATION_CHILD") == "1" {
		cfg := config.NewDefaultConfig()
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
	child.Env = append(os.Environ(), "MSGVAULT_HOME="+callerHome, "MSGVAULT_TEST_ISOLATION_CHILD=1")
	output, err := child.CombinedOutput()
	require.NoError(err, "%s", output)
	payload, err := os.ReadFile(path)
	require.NoError(err, "running the tests must not delete the caller's attachments")
	assert.Equal("caller-owned recording", string(payload))
}
