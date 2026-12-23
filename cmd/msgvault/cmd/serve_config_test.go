package cmd

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

// testQuickStartRestartsAutomaticDaemon checks that a daemon the user starts has
// no idle limit, and that one msgvault starts by itself exits at its limit. The
// daemon records the limit its idle timer uses, so no check waits for time to
// pass.
func testQuickStartRestartsAutomaticDaemon(t *testing.T, binary string) {
	t.Helper()
	assert, require := assert.New(t), require.New(t)
	home := t.TempDir()
	port := freeTCPPort(t)
	require.NoError(os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[server]\nbind_addr = '127.0.0.1'\napi_port = %d\n[analytics]\nengine = 'sql'\n[vector]\nenabled = false\n[people.sweep]\nenabled = false\n", port)), 0o600))
	run := func(ctx context.Context, env []string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, append([]string{"--home", home}, args...)...)
		command.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "USERPROFILE=" + os.Getenv("USERPROFILE")}, env...)
		output, err := command.CombinedOutput()
		require.NoError(err, "%s", output)
		return string(output)
	}
	automatic := []string{daemonIdleTimeoutEnv + "=20m"}
	// Cleanup must stop the child after the test context is canceled.
	t.Cleanup(func() { run(context.WithoutCancel(t.Context()), automatic, "daemon", "stop") })
	assertIdleLimit := func(limit, lifetime string) {
		t.Helper()
		assert.Contains(run(t.Context(), automatic, "daemon", "status"), lifetime)
		records, err := daemonRuntimeStore(home).List()
		require.NoError(err)
		require.Len(records, 1)
		assert.Equal(limit, records[0].Metadata[runtimeIdleTimeout])
	}

	run(t.Context(), automatic, "init-db")
	assertIdleLimit("20m0s", "Exits after 20m idle (started automatically)")
	run(t.Context(), automatic, "daemon", "restart")
	assertIdleLimit("0s", "Stays running until msgvault daemon stop")
	run(t.Context(), automatic, "daemon", "stop")

	run(t.Context(), automatic, "search", "example")
	assertIdleLimit("20m0s", "Exits after 20m idle (started automatically)")
	run(t.Context(), automatic, "daemon", "stop")

	// The process msgvault starts by itself returns on its own at its limit.
	run(t.Context(), []string{serveBackgroundChildEnv + "=1", daemonIdleTimeoutEnv + "=1ms"}, "serve")
	assert.Contains(run(t.Context(), automatic, "daemon", "status"), "No msgvault daemon is running.")

	run(t.Context(), automatic, "daemon", "start")
	assertIdleLimit("0s", "Stays running until msgvault daemon stop")
}

// buildNativeCLI builds the real msgvault CLI into t.TempDir() and returns its path.
func buildNativeCLI(t *testing.T) string {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	require.NoError(t, err)
	binary := filepath.Join(t.TempDir(), "msgvault")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	// This read makes Go's test cache rerun the test when the child's inputs change.
	_, err = os.ReadDir(filepath.Join(repoRoot, "cmd", "msgvault"))
	require.NoError(t, err)
	build := exec.CommandContext(t.Context(), "go", "build", "-tags", "fts5 sqlite_vec", "-o", binary, "./cmd/msgvault")
	build.Dir = repoRoot
	output, err := build.CombinedOutput()
	require.NoError(t, err, "build real msgvault binary: %s", output)
	return binary
}

func TestServeFlagsOverrideMalformedEnvironment(t *testing.T) { //nolint:paralleltest // process environment and logger
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("MSGVAULT_BIND_ADDR", "")
	t.Setenv("MSGVAULT_API_PORT", "invalid")
	root := newRootCommand()
	var got *config.Config
	leaf := &cobra.Command{Use: "serve", RunE: func(cmd *cobra.Command, _ []string) error {
		got = invocationFromCommand(cmd).cfg
		return nil
	}}
	addServeConfigFlags(leaf)
	root.AddCommand(leaf)
	root.SetArgs([]string{"--home", t.TempDir(), "serve", "--bind", "127.0.0.1", "--port", "8181"})
	require.NoError(root.Execute())
	require.NotNil(got)
	assert.Equal("127.0.0.1", got.Server.BindAddr)
	assert.Equal(8181, got.Server.APIPort)
	assert.Equal("--bind", got.BindAddressSource())
	if inv := invocationFromCommand(root); inv != nil && inv.logResult != nil {
		inv.logResult.Close()
	}
}

func testDaemonSubprocessesPreserveEffectiveServeConfig(t *testing.T, binary string) {
	t.Helper()
	requirements := require.New(t)
	savedResolver := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return binary, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = savedResolver })

	home := t.TempDir()
	requirements.NoError(os.WriteFile(filepath.Join(home, "config.toml"), []byte("[server]\ndaemon_auto_start = false\n[analytics]\nengine = 'sql'\n"), 0o600))
	t.Setenv("MSGVAULT_API_PORT", "invalid")
	t.Setenv("MSGVAULT_BIND_ADDR", "")
	t.Setenv("MSGVAULT_REMOTE_URL", "")
	cfg, err := config.LoadWithOverrides("", home, config.RuntimeOverrides{BindAddr: new("127.0.0.1"), APIPort: new(8181)})
	requirements.NoError(err)
	requirements.NoError(prepareServeConfig(cfg))
	for _, tc := range []struct {
		name, bind string
		cache      bool
	}{
		{"cli flags", "127.0.0.1", false},
		{"cache flags", "127.0.0.1", true},
		{"cli default bind", "", false},
		{"cache default bind", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			childConfig := *cfg
			childConfig.Server.BindAddr = tc.bind
			ctx := testInvocationContext(t.Context(), &childConfig, invocationOptions{homeDir: home})
			var command *exec.Cmd
			var err error
			if !tc.cache {
				command, err = newDaemonCLISubprocessCommand(ctx, []string{"repair-encoding"}, nil, "")
			} else {
				command, err = newBuildCacheSubprocessCommand(ctx, buildCacheModeDefault)
				require.NoError(err)
				// os.Executable returns the test runner here; keep the production
				// command's arguments and environment but run the branch binary.
				command.Path, command.Args[0] = binary, binary
			}
			require.NoError(err)
			output, err := command.CombinedOutput()
			require.NoError(err, "%s", output)
		})
	}
}

func TestServeBindSourceUsesConfiguredField(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, tc := range []struct {
		content string
		want    string
	}{
		{"[web]\ntheme = 'dark'\n", "default"},
		{"[server]\nbind_addr = '127.0.0.1'\n", path},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.content), 0o600))
		cfg, err := config.Load(path, "")
		require.NoError(t, err)
		assert.Equal(t, tc.want, cfg.BindAddressSource())
	}
}

func TestServeResolvesRealLoopbackInterface(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	interfaces, err := net.Interfaces()
	require.NoError(err)
	var name string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 && iface.Flags&net.FlagUp != 0 {
			name = iface.Name
			break
		}
	}
	if name == "" {
		t.Skip("no active loopback interface")
	}
	bind, err := resolveServeBind("iface:" + name)
	require.NoError(err)
	require.NotNil(net.ParseIP(bind))
	assert.True(net.ParseIP(bind).IsLoopback())
	listener, err := listenServeAPI(t.Context(), "iface:"+name, 0)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(listener.Close()) })
	addr, ok := listener.Addr().(*net.TCPAddr)
	require.True(ok, "listener address should be TCP")
	assert.True(addr.IP.IsLoopback())
}

func TestServeSavePreservesInterfaceSelector(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	interfaces, err := net.Interfaces()
	require.NoError(err)
	var name string
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback != 0 && iface.Flags&net.FlagUp != 0 {
			name = iface.Name
			break
		}
	}
	if name == "" {
		t.Skip("no active loopback interface")
	}

	selector := "iface:" + name
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Server.BindAddr = selector
	require.NoError(prepareServeConfig(cfg))
	assert.NotEqual(selector, cfg.Server.BindAddr, "runtime bind should be resolved")
	cfg.Accounts = []config.AccountSchedule{{Email: "person@example.com", Enabled: true}}
	require.NoError(cfg.Save())

	reloaded, err := config.Load("", cfg.HomeDir)
	require.NoError(err)
	assert.Equal(selector, reloaded.Server.BindAddr, "saved config should retain the interface selector")
}

func TestServeUnknownInterfaceFailsBeforeMinting(t *testing.T) {
	t.Parallel()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Server.BindAddr = "iface:msgvault-nonexistent-test-interface"
	cfg.Data.DataDir = cfg.HomeDir
	require.Error(t, prepareServeConfig(cfg))
	_, err := os.Stat(cfg.ServerKeyFilePath())
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestServeEnvironmentOnlyMintsAndReusesKey(t *testing.T) { //nolint:paralleltest // process environment
	assert := assert.New(t)
	require := require.New(t)
	home := t.TempDir()
	t.Setenv("MSGVAULT_BIND_ADDR", "0.0.0.0")
	cfg, err := config.Load("", home)
	require.NoError(err)
	clientConfig, err := config.Load("", home)
	require.NoError(err)
	require.NoError(clientConfig.ResolveServerKey())
	assert.Empty(clientConfig.Server.AuthenticationKey())
	require.NoError(prepareServeConfig(cfg))
	assert.Empty(cfg.Server.AuthenticationKey(), "replacement validation must leave key creation to startup")
	_, err = os.Stat(cfg.ServerKeyFilePath())
	require.ErrorIs(err, os.ErrNotExist)
	require.NoError(cfg.PrepareServerKey())
	key := cfg.Server.AuthenticationKey()
	assert.Len(key, 43)
	assert.Empty(cfg.Server.APIKey, "runtime keys stay out of TOML")
	require.NoError(cfg.Server.ValidateSecure())
	restarted, err := config.Load("", home)
	require.NoError(err)
	require.NoError(prepareServeConfig(restarted))
	assert.Equal(key, restarted.Server.AuthenticationKey())
	_, err = os.Stat(filepath.Join(home, "config.toml"))
	require.ErrorIs(err, os.ErrNotExist)
	// An already-loaded client sees a key minted by its child daemon.
	rt := &DaemonRuntime{}
	rt.Record.Metadata = map[string]string{runtimeAuthFingerprint: daemonAPIKeyFingerprint(key)}
	require.NoError(localDaemonAuthIdentityError("http://127.0.0.1:8080", rt, clientConfig))
	assert.Equal(key, clientConfig.Server.AuthenticationKey())
}

func TestServeExplicitSecretFailureDoesNotMint(t *testing.T) {
	t.Parallel()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Server.BindAddr = "0.0.0.0"
	cfg.Server.APIKeyFile = filepath.Join(cfg.HomeDir, "missing-key")
	cfg.Data.DataDir = cfg.HomeDir
	require.Error(t, prepareServeConfig(cfg))
	_, err := os.Stat(cfg.ServerKeyFilePath())
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestServeExplicitInsecureDoesNotReadOrMintDefaultKey(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Server.BindAddr = "0.0.0.0"
	cfg.Server.AllowInsecure = true
	cfg.Data.DataDir = cfg.HomeDir
	require.NoError(os.MkdirAll(filepath.Dir(cfg.ServerKeyFilePath()), 0o700))
	require.NoError(os.WriteFile(cfg.ServerKeyFilePath(), nil, 0o600))
	require.NoError(prepareServeConfig(cfg))
	assert.Empty(cfg.Server.AuthenticationKey())
	data, err := os.ReadFile(cfg.ServerKeyFilePath())
	require.NoError(err)
	assert.Empty(data)
}
