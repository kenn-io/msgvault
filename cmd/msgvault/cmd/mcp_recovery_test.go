package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/fileutil"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func publishMCPRecoveryDaemon(t *testing.T, cfg *config.Config, count int) *httptest.Server {
	t.Helper()
	requirements := require.New(t)
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, cfg.Server.AuthenticationKey(), r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
	})
	mux.HandleFunc("/api/v1/cli/accounts", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"accounts": []any{}}))
	})
	mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"total_messages": count}))
	})
	mux.HandleFunc("/api/v1/stats/total", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"message_count": count}))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(cfg.Server.AuthenticationKey()))
	_, err := daemonRuntimeStore(cfg.Data.DataDir).Write(rt.Record)
	requirements.NoError(err)
	return server
}

func TestMCPLocalRecoveryUsesCurrentRuntime(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	clearServerKeyEnvironment(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)
	ctx := withStoreResolverConfig(t, cfg)
	initial := publishMCPRecoveryDaemon(t, cfg, 1)
	client, info, err := openMCPHTTPStore(ctx, nil)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	assertions.Equal(HTTPStoreLocalDaemon, info.Kind)
	initial.Close()
	publishMCPRecoveryDaemon(t, cfg, 7)
	stats, err := client.GetStats()
	requirements.NoError(err)
	assertions.Equal(int64(7), stats.MessageCount)
}

func TestMCPHTTPRecoveryUpdatesStatusBackendURL(t *testing.T) {
	clearServerKeyEnvironment(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)
	t.Setenv("MSGVAULT_HOME", cfg.HomeDir)
	initial := publishMCPRecoveryDaemon(t, cfg, 1)
	setMCPTokenTestFlags(t, nil)
	mcpHTTPAddr = "127.0.0.1:0"
	previous := serveMCPHTTPWithOptions
	t.Cleanup(func() { serveMCPHTTPWithOptions = previous })
	stopped := errors.New("capture complete")
	serveMCPHTTPWithOptions = func(ctx context.Context, opts mcpserver.ServeOptions, httpOpts mcpserver.HTTPOptions) error {
		cleanup, err := mcpdiscovery.Publish(httpOpts.DiscoveryDirectory, "127.0.0.1:9876", httpOpts.APIKey, httpOpts.BackendURL)
		require.NoError(t, err)
		defer func() { assert.NoError(t, cleanup()) }()
		initial.Close()
		replacement := publishMCPRecoveryDaemon(t, cfg, 9)
		_, err = opts.Engine.GetTotalStats(ctx, query.StatsOptions{})
		require.NoError(t, err)
		command := newMCPStatusCommand()
		command.SetArgs([]string{"--json"})
		var output bytes.Buffer
		command.SetOut(&output)
		require.NoError(t, command.Execute())
		var rows []mcpdiscovery.Endpoint
		require.NoError(t, json.Unmarshal(output.Bytes(), &rows))
		require.Len(t, rows, 1)
		assert.Equal(t, replacement.URL, rows[0].BackendURL)
		assert.Equal(t, "http://127.0.0.1:9876/mcp", rows[0].URL)
		return stopped
	}
	mcpCmd.SetContext(withStoreResolverConfig(t, cfg))
	require.ErrorIs(t, mcpCmd.RunE(mcpCmd, nil), stopped)
}

func TestMCPHTTPStopsWhenTheOwnerReplacedTheKey(t *testing.T) {
	for _, tc := range []struct {
		name, before, after string
		ownKey              bool
		stops               bool
	}{
		{"replaced", "old-key", "new-key", false, true},
		{"first key", "", "new-key", false, true},
		{"same key", "old-key", "old-key", false, false},
		{"listener with a key of its own", "old-key", "new-key", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearServerKeyEnvironment(t)
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Server.DaemonAutoStart = new(false)
			t.Setenv("MSGVAULT_HOME", cfg.HomeDir)
			writeKey := func(key string) {
				t.Helper()
				if key != "" {
					path := filepath.Join(cfg.Data.DataDir, "tokens", "server-api-key")
					require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
					require.NoError(t, fileutil.SecureReplaceFile(path, []byte(key), 0o600))
				}
				require.NoError(t, cfg.ResolveServerKey())
				require.Equal(t, key, cfg.Server.AuthenticationKey(), "test setup")
			}
			writeKey(tc.before)
			initial := publishMCPRecoveryDaemon(t, cfg, 1)
			flags := map[string]string{}
			if tc.ownKey {
				t.Setenv("MCP_TEST_INBOUND_KEY", "inbound-key")
				flags["http-token-env"] = "MCP_TEST_INBOUND_KEY"
			}
			setMCPTokenTestFlags(t, flags)
			mcpHTTPAddr = "127.0.0.1:0"
			previous := serveMCPHTTPWithOptions
			t.Cleanup(func() { serveMCPHTTPWithOptions = previous })
			serveMCPHTTPWithOptions = func(ctx context.Context, opts mcpserver.ServeOptions, _ mcpserver.HTTPOptions) error {
				initial.Close()
				writeKey(tc.after)
				publishMCPRecoveryDaemon(t, cfg, 9)
				stats, err := opts.Engine.GetTotalStats(ctx, query.StatsOptions{})
				if !tc.stops {
					require.NoError(t, err)
					assert.Equal(t, int64(9), stats.MessageCount)
					require.NoError(t, ctx.Err())
					return nil
				}
				require.Error(t, err, "a caller with the old key gets nothing from the new daemon")
				require.Error(t, ctx.Err(), "the listener stops")
				return nil
			}
			mcpCmd.SetContext(withStoreResolverConfig(t, cfg))
			err := mcpCmd.RunE(mcpCmd, nil)
			if tc.stops {
				require.ErrorIs(t, err, errMCPServerKeyChanged)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestMCPLocalRecoveryHonorsDisabledAutostart(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	clearServerKeyEnvironment(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)
	initial := publishMCPRecoveryDaemon(t, cfg, 1)
	client, _, err := openMCPHTTPStore(withStoreResolverConfig(t, cfg), nil)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	initial.Close()
	// The fixture uses this test process; mimic the runtime cleanup on daemon exit.
	removeDaemonRuntime(cfg.Data.DataDir)
	_, err = client.GetStats()
	var unavailable *daemonclient.LocalDaemonUnavailableError
	requirements.ErrorAs(err, &unavailable)
	requirements.ErrorContains(err, "daemon_unavailable")
	assertions.ErrorContains(err, "retry the tool call or check msgvault daemon status")
}

func TestMCPRecoveryLeavesConfiguredRemoteFixed(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)
	initial := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(initial.Close)
	cfg.Remote = config.RemoteConfig{URL: initial.URL, AllowInsecure: true}
	client, info, err := openMCPHTTPStore(withStoreResolverConfig(t, cfg), nil)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	assertions.Equal(HTTPStoreConfiguredRemote, info.Kind)
	// Bind the local daemon while the remote still owns its port. Otherwise the
	// local fixture can reuse that port and answer the fixed remote URL.
	publishMCPRecoveryDaemon(t, cfg, 8)
	initial.Close()
	_, err = client.GetStats()
	requirements.Error(err)
	var unavailable *daemonclient.LocalDaemonUnavailableError
	assertions.NotErrorAs(err, &unavailable)
}

func TestMCPLocalRecoveryStartsReplacementDaemon(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	clearServerKeyEnvironment(t)
	home := t.TempDir()
	dataDir := t.TempDir()
	path := filepath.Join(t.TempDir(), "custom.toml")
	contents := "[server]\napi_port=0\ndaemon_auto_restart='never'\n[analytics]\nengine='sql'\n[data]\ndata_dir='" + filepath.ToSlash(dataDir) + "'\n"
	requirements.NoError(os.WriteFile(path, []byte(contents), 0o600))
	cfg, err := config.Load(path, home)
	requirements.NoError(err)
	assertions.Equal(filepath.Clean(dataDir), filepath.Clean(cfg.Data.DataDir))
	initial := publishMCPRecoveryDaemon(t, cfg, 1)
	ctx := withStoreResolverConfig(t, cfg)
	invocationFromContext(ctx).options = invocationOptions{cfgFile: path, cfgFileChanged: true}
	client, _, err := openMCPHTTPStore(ctx, nil)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	initial.Close()
	// The fixture uses this test process; mimic the runtime cleanup on daemon exit.
	removeDaemonRuntime(cfg.Data.DataDir)
	daemonCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	started := false
	t.Cleanup(func() {
		cancel()
		if started {
			select {
			case err := <-done:
				assert.NoError(t, err)
			case <-time.After(serveLifecycleTestTimeout):
				assert.Fail(t, "replacement daemon did not stop")
			}
		}
	})
	stubStartServeBackgroundProcess(t, func(_ *config.Config, options backgroundServeStartOptions) (*backgroundServeProcess, error) {
		if options.Invocation == nil || !options.Invocation.cfgFileChanged || options.Invocation.cfgFile != path {
			return nil, errors.New("recovery did not preserve the original --config option")
		}
		owner, err := config.Load(options.Invocation.cfgFile, home)
		if err != nil {
			return nil, err
		}
		if filepath.Clean(owner.Data.DataDir) != filepath.Clean(dataDir) {
			return nil, errors.New("recovery selected a different archive directory")
		}
		command := &cobra.Command{Use: "serve"}
		command.SetContext(testInvocationContext(daemonCtx, owner, invocationOptions{}))
		launched := make(chan error, 1)
		started = true
		go func() { err := runServe(command, nil); launched <- err; done <- err }()
		return &backgroundServeProcess{PID: os.Getpid(), Wait: launched}, nil
	})
	requestCtx, cancelRequest := context.WithCancel(t.Context())
	defer cancelRequest()
	assertions.Nil(invocationFromContext(requestCtx), "an MCP tool request has no CLI invocation metadata")
	response, err := client.DoGeneratedRequestWithContext(requestCtx, http.MethodGet, "/api/v1/stats", &generated.RunCLIRequestOptions{})
	requirements.NoError(err)
	defer func() { requirements.NoError(response.Body.Close()) }()
	var stats struct {
		TotalMessages int64 `json:"total_messages"`
	}
	requirements.NoError(json.NewDecoder(response.Body).Decode(&stats))
	assertions.Zero(stats.TotalMessages)
	assertions.True(started)
}

func TestMCPStoreFailsFastOnOperationInProgress(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	clearServerKeyEnvironment(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.DaemonAutoStart = new(false)

	var hits int
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
	})
	mux.HandleFunc("/api/v1/media/search", func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"msgvault activity has been running for 9m26s"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(cfg.Server.AuthenticationKey()))
	_, err := daemonRuntimeStore(cfg.Data.DataDir).Write(rt.Record)
	requirements.NoError(err)

	client, _, err := openMCPHTTPStore(withStoreResolverConfig(t, cfg), nil)
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })

	_, err = client.SearchMedia(t.Context(), daemonclient.MediaSearchOptions{Query: "quartz", Mode: "lexical", Limit: 20})
	requirements.Error(err)
	busy, ok := errors.AsType[*daemonclient.OperationInProgressError](err)
	requirements.True(ok, "expected OperationInProgressError, got %T: %v", err, err)
	assertions.Equal("msgvault activity has been running for 9m26s", busy.Message)
	assertions.Equal(1, hits, "MCP client must not retry operation_in_progress")
}

func mcpUpgradeFixture(t *testing.T) (*config.Config, *daemonOwnerLock, *httptest.Server) {
	t.Helper()
	clearServerKeyEnvironment(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = t.TempDir()
	lock, err := tryAcquireDaemonOwnerLock(cfg.Data.DataDir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, lock.Close()) })
	withTestVersion(t, "v1.0.0")
	old := publishMCPRecoveryDaemon(t, cfg, 1)
	withTestVersion(t, "v1.1.0")
	return cfg, lock, old
}

func TestMCPConnectsDuringDaemonUpgrade(t *testing.T) {
	cfg, lock, old := mcpUpgradeFixture(t)
	stopping, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithTimeout(withStoreResolverConfig(t, cfg), 10*time.Second)
	defer cancel()
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		close(stopping)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		old.Close()
		removeDaemonRuntime(cfg.Data.DataDir)
		return lock.Close()
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{PID: os.Getpid(), Wait: make(chan error)}, nil
	})
	stubWaitForBackgroundServeReady(t, func(context.Context, string, <-chan error, time.Duration) (*DaemonRuntime, bool, error) {
		publishMCPRecoveryDaemon(t, cfg, 4321)
		return findDaemonRuntime(ctx, cfg.Data.DataDir), true, nil
	})
	cmd := &cobra.Command{Use: "mcp"}
	cmd.SetContext(ctx)
	previous := serveMCPStdioWithOptions
	defer func() { serveMCPStdioWithOptions = previous }()
	serveMCPStdioWithOptions = func(ctx context.Context, opts mcpserver.ServeOptions) error {
		session, closeSession := archiveMCPSession(t, opts)
		defer closeSession()
		require.Contains(t, mcpDraftToolNames(t, session), "get_stats")
		select {
		case <-stopping:
		case <-ctx.Done():
			require.NoError(t, ctx.Err())
		}
		result := make(chan *sdkmcp.CallToolResult, 1)
		go func() {
			r, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "get_stats"})
			assert.NoError(t, err)
			result <- r
		}()
		close(release)
		r := <-result
		require.NotNil(t, r)
		assert.Contains(t, mcpDraftResultText(t, r), "4321")
		return nil
	}
	require.NoError(t, mcpCmd.RunE(cmd, nil))
}

func TestMCPDisconnectWaitsForDaemonUpgrade(t *testing.T) {
	cfg, _, _ := mcpUpgradeFixture(t)
	ctx, cancel := context.WithTimeout(withStoreResolverConfig(t, cfg), 10*time.Second)
	defer cancel()
	stopping, disconnected := make(chan struct{}), make(chan struct{})
	failure := errors.New("upgrade failed after disconnect")
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		close(stopping)
		select {
		case <-disconnected:
			return failure
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	cmd := &cobra.Command{Use: "mcp"}
	cmd.SetContext(ctx)
	previous := serveMCPStdioWithOptions
	defer func() { serveMCPStdioWithOptions = previous }()
	serveMCPStdioWithOptions = func(ctx context.Context, _ mcpserver.ServeOptions) error {
		select {
		case <-stopping:
			close(disconnected)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	assert.ErrorIs(t, mcpCmd.RunE(cmd, nil), failure)
}

func TestMCPFirstCallAfterUpgradeRestart(t *testing.T) {
	cfg, lock, old := mcpUpgradeFixture(t)
	ctx, cancel := context.WithCancelCause(withStoreResolverConfig(t, cfg))
	defer cancel(nil)
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		old.Close()
		removeDaemonRuntime(cfg.Data.DataDir)
		return lock.Close()
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{PID: os.Getpid(), Wait: make(chan error)}, nil
	})
	stubWaitForBackgroundServeReady(t, func(context.Context, string, <-chan error, time.Duration) (*DaemonRuntime, bool, error) {
		first := publishMCPRecoveryDaemon(t, cfg, 1)
		rt := findDaemonRuntime(ctx, cfg.Data.DataDir)
		first.Close()
		publishMCPRecoveryDaemon(t, cfg, 9876)
		return rt, true, nil
	})
	client, wait, err := openUpgradingMCPStore(ctx, cancel)
	require.NoError(t, err)
	wait()
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	stats, err := client.GetStats()
	require.NoError(t, err)
	assert.Equal(t, int64(9876), stats.MessageCount)
}

func TestMCPUpgradeRecognizesProvedOwner(t *testing.T) {
	cfg, _, _ := mcpUpgradeFixture(t)
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1000, true })
	assert.True(t, mcpDaemonUpgradePending(t.Context(), cfg))
}

func TestMCPDaemonUpgradeFailure(t *testing.T) {
	cfg, _, _ := mcpUpgradeFixture(t)
	failure := errors.New("cannot stop old daemon")
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error { return failure })
	ctx, cancel := context.WithTimeout(withStoreResolverConfig(t, cfg), 10*time.Second)
	defer cancel()
	cmd := &cobra.Command{Use: "mcp"}
	cmd.SetContext(ctx)
	previous := serveMCPStdioWithOptions
	t.Cleanup(func() { serveMCPStdioWithOptions = previous })
	serveMCPStdioWithOptions = func(ctx context.Context, _ mcpserver.ServeOptions) error { <-ctx.Done(); return ctx.Err() }
	err := mcpCmd.RunE(cmd, nil)
	assert.ErrorIs(t, err, failure)
	assert.ErrorContains(t, err, "open daemon")
}

func TestMCPDaemonUpgradeRequiresOlderOwner(t *testing.T) {
	cfg, _, old := mcpUpgradeFixture(t)
	cfg.Server.DaemonAutoRestart = config.DaemonAutoRestartNever
	assert.False(t, mcpDaemonUpgradePending(t.Context(), cfg))
	cfg.Server.DaemonAutoRestart = config.DaemonAutoRestartNewer
	old.Close()
	removeDaemonRuntime(cfg.Data.DataDir)
	assert.False(t, mcpDaemonUpgradePending(t.Context(), cfg))
	current := publishMCPRecoveryDaemon(t, cfg, 1)
	assert.False(t, mcpDaemonUpgradePending(t.Context(), cfg))
	current.Close()
	assert.False(t, mcpDaemonUpgradePending(t.Context(), cfg))
}

type departingOwnerContext struct {
	context.Context
	release func()
}

func (c departingOwnerContext) Err() error {
	c.release()
	return c.Context.Err()
}

func TestMCPUpgradeOwnerLeavesBeforeListing(t *testing.T) {
	cfg, lock, _ := mcpUpgradeFixture(t)
	ctx := departingOwnerContext{t.Context(), func() { require.NoError(t, lock.Close()) }}
	assert.False(t, mcpDaemonUpgradePending(ctx, cfg))
}
