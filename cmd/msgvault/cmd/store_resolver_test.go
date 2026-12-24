package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestOpenHTTPStoreUsesConfiguredRemoteWithoutDaemonAutostart(t *testing.T) {
	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{
			URL:           "http://daemonclient.example:8080",
			AllowInsecure: true,
		},
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow(t, "configured remote must not start a local daemon")
		return nil, errors.New("unreachable")
	})

	st, info, err := OpenHTTPStore(testCtx)
	require.NoError(t, err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })

	assert.Equal(t, HTTPStoreConfiguredRemote, info.Kind)
	assert.Equal(t, "http://daemonclient.example:8080", info.URL)
}

func TestOpenHTTPStoreDisabledAutoStartKeepsConfiguredRemote(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{
			URL:           "http://daemonclient.example:8080",
			AllowInsecure: true,
		},
		Server: config.ServerConfig{DaemonAutoStart: new(false)},
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("configured remote must not start a local daemon")
		return nil, errors.New("unreachable")
	})

	st, info, err := OpenHTTPStore(testCtx)
	require.NoError(err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })

	assert.Equal(HTTPStoreConfiguredRemote, info.Kind)
	assert.Equal("http://daemonclient.example:8080", info.URL)
}

func TestOpenHTTPStoreUsesCLIModeForConfiguredRemote(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var marker atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/health", r.URL.Path)
		assert.Equal("remote-daemon-secret", r.Header.Get("X-Api-Key"))
		marker.Store(r.Header.Get(apiprotocol.ClientClassHeader))
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"status":"ok"}`))
		assert.NoError(err, "write health response")
	}))
	t.Cleanup(srv.Close)

	testCtx := withStoreResolverConfig(t, &config.Config{
		Remote: config.RemoteConfig{
			URL:           srv.URL,
			APIKey:        "remote-daemon-secret",
			AllowInsecure: true,
		},
	})

	st, _, err := OpenHTTPStore(testCtx)
	require.NoError(err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })

	assert.Zero(st.Timeout(), "configured remote operations use caller duration")
	_, err = st.GetHealth(testCtx)
	require.NoError(err, "GetHealth")
	assert.Equal(apiprotocol.ClientClassCLI, marker.Load())
}

func TestOpenHTTPStoreRootContextCancelsLocalDaemonRequest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var marker atomic.Value
	requestStarted := make(chan struct{}, 1)
	requestCanceled := make(chan struct{})
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"status":"ok"}`))
		assert.NoError(err, "write health response")
	})
	mux.HandleFunc("/api/v1/stats", func(_ http.ResponseWriter, r *http.Request) {
		marker.Store(r.Header.Get(apiprotocol.ClientClassHeader))
		requestStarted <- struct{}{}
		<-r.Context().Done()
		close(requestCanceled)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	rt := daemonRuntimeForHTTPServer(t, srv, daemonAPIKeyFingerprint(""))
	_, err := daemonRuntimeStore(dataDir).Write(rt.Record)
	require.NoError(err, "write daemon runtime")

	ctx, cancel := context.WithCancel(testCtx)
	t.Cleanup(cancel)
	st, _, err := OpenHTTPStore(ctx)
	require.NoError(err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })
	assert.Zero(st.Timeout(), "local daemon operations use caller duration")

	done := make(chan error, 1)
	go func() {
		_, err := st.GetStats()
		done <- err
	}()
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		require.FailNow("stats request did not start")
	}
	cancel()
	select {
	case <-requestCanceled:
	case <-time.After(2 * time.Second):
		require.FailNow("root cancellation did not reach stats request")
	}
	assert.Equal(apiprotocol.ClientClassCLI, marker.Load())
	require.Error(<-done, "canceled stats request")
}

func TestOpenHTTPStoreStartsLocalDaemonWhenNoRemoteConfigured(t *testing.T) {
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	waitCh := make(chan error)
	var started bool
	stubStartServeBackgroundProcess(t, func(c *config.Config, _ backgroundServeStartOptions) (*backgroundServeProcess, error) {
		started = true
		assert.Equal(dataDir, c.Data.DataDir)
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: "/tmp/msgvault-serve.log",
			Wait:    waitCh,
		}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		ctx context.Context,
		gotDataDir string,
		_ <-chan error,
		timeout time.Duration,
	) (*DaemonRuntime, bool, error) {
		assert.Equal(dataDir, gotDataDir)
		assert.Greater(timeout, 30*time.Second)
		require.NoError(t, ctx.Err())
		return &DaemonRuntime{
			Record: daemon.RuntimeRecord{PID: 4242},
			Host:   "127.0.0.1",
			Port:   9911,
			API:    daemonAPIVersion,
		}, true, nil
	})

	st, info, err := OpenHTTPStore(testCtx)
	require.NoError(t, err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })
	assert.True(started, "local daemon should be started")
	assert.Equal(HTTPStoreLocalDaemon, info.Kind)
	assert.Equal("http://127.0.0.1:9911", info.URL)
}

func TestOpenHTTPStoreUsesMintedKeyAfterLocalDaemonStartup(t *testing.T) { //nolint:paralleltest // process environment and daemon startup hooks
	unsetServerKeyEnvironmentForTest(t)
	dataDir := t.TempDir()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, err := providercredentials.ReadSecretFile(filepath.Join(dataDir, "tokens", providercredentials.ServerKeyFilename))
		if err != nil || r.Header.Get("X-Api-Key") != key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	t.Cleanup(server.Close)

	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.BindAddr = "0.0.0.0"
	testCtx := withStoreResolverConfig(t, cfg)
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(c *config.Config, _ backgroundServeStartOptions) (*backgroundServeProcess, error) {
		_, err := providercredentials.EnsureServerKey(filepath.Dir(c.ServerKeyFilePath()))
		require.NoError(t, err)
		return &backgroundServeProcess{PID: 4242, LogPath: "/tmp/msgvault-serve.log", Wait: waitCh}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		ctx context.Context,
		_ string,
		_ <-chan error,
		_ time.Duration,
	) (*DaemonRuntime, bool, error) {
		require.NoError(t, ctx.Err())
		key, err := providercredentials.ReadSecretFile(filepath.Join(dataDir, "tokens", providercredentials.ServerKeyFilename))
		require.NoError(t, err)
		return daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(key)), true, nil
	})

	st, info, err := OpenHTTPStore(testCtx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.True(t, info.StartedLocalDaemon)
	_, err = st.GetHealth(testCtx)
	require.NoError(t, err, "the CLI client must use the key minted by the daemon")
}

func unsetServerKeyEnvironmentForTest(t *testing.T) {
	t.Helper()
	for _, name := range []string{"MSGVAULT_API_KEY", "MSGVAULT_API_KEY_FILE", "MSGVAULT_API_KEY_ENV"} {
		envName := name
		original, _ := os.LookupEnv(envName)
		t.Setenv(envName, original)
		require.NoError(t, os.Unsetenv(envName))
	}
}

func TestOpenHTTPStoreDisabledAutoStartDoesNotStartDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.DaemonAutoStart = new(false)
	testCtx := withStoreResolverConfig(t, c)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("disabled auto-start must not start a local daemon")
		return nil, errors.New("unreachable")
	})
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.FailNow("disabled auto-start must not stop a daemon")
		return errors.New("unreachable")
	})

	st, _, err := OpenHTTPStore(testCtx)
	assert.Nil(st)
	require.ErrorIs(err, errLocalDaemonAutoStartDisabled)
	assert.Contains(err.Error(), dataDir)
	assert.Contains(err.Error(), "msgvault daemon start")

	held, err := daemonOwnerLockHeld(dataDir)
	require.NoError(err, "check daemon ownership")
	assert.False(held, "disabled auto-start must leave daemon ownership free")
	owner, err := claimServeOwnership(testCtx, c, "127.0.0.1", 8123, "v-test")
	require.NoError(err, "supervised serve should claim ownership")
	require.NoError(owner.Close(), "release supervised ownership")
}

func TestOpenHTTPStoreDisabledAutoStartReportsIncompatibleDaemonWithoutStopping(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	withTestVersion(t, "v1.1.0")
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Server.DaemonAutoStart = new(false)
	c.Server.DaemonAutoRestart = config.DaemonAutoRestartAlways
	testCtx := withStoreResolverConfig(t, c)
	ping := httptestPingDaemon(t)
	portText := strconv.Itoa(ping.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(ping.Host, portText),
		Service: daemonService,
		Version: "v1.0.0",
		Metadata: map[string]string{
			runtimeHost:             ping.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion - 1),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime")

	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.FailNow("disabled auto-start must not stop an incompatible daemon")
		return errors.New("unreachable")
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("disabled auto-start must not start over an incompatible daemon")
		return nil, errors.New("unreachable")
	})

	st, info, err := OpenHTTPStore(testCtx)
	assert.Nil(st)
	require.Error(err, "OpenHTTPStore")
	assert.Equal(HTTPStoreInfo{}, info)
	assert.Contains(err.Error(), "incompatible daemon is already running")
	assert.Contains(err.Error(), "daemon API version")
	assert.Contains(err.Error(), "restart or upgrade the supervised service")
	assert.NotContains(err.Error(), "msgvault daemon stop")
	assert.NotContains(err.Error(), "--local")
}

func TestOpenHTTPStoreDisabledAutoStartWaitsForStartingDaemon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		c := lifecycleTestConfig(dataDir)
		c.Server.DaemonAutoStart = new(false)
		testCtx := withStoreResolverConfig(t, c)
		_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:     os.Getpid(),
			Network: daemon.NetworkTCP,
			Address: "127.0.0.1:1",
			Service: daemonService,
			Version: Version,
			Metadata: map[string]string{
				runtimeHost:             "127.0.0.1",
				runtimePort:             "1",
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: api.APISchemaVersion,
			},
		})
		require.NoError(err, "write runtime")

		stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
			require.FailNow("disabled auto-start must wait instead of starting a daemon")
			return nil, errors.New("unreachable")
		})

		ctx, cancel := context.WithTimeout(testCtx, 300*time.Millisecond)
		t.Cleanup(cancel)
		var st *daemonclient.Client
		var info HTTPStoreInfo
		var openErr error
		stderr := captureStderrDuring(t, func() {
			st, info, openErr = OpenHTTPStore(ctx)
		})
		assert.Nil(st)
		assert.Equal(HTTPStoreInfo{}, info)
		require.ErrorIs(openErr, context.DeadlineExceeded)
		assert.Contains(stderr, "Another msgvault daemon start is in progress")
		launchLock, ok := acquireBackgroundLaunchLock(dataDir)
		require.True(ok, "disabled auto-start must release the launch lock after waiting")
		require.NoError(launchLock.Unlock())
	})
}

func TestOpenHTTPStoreDisabledAutoStartLocalFlagStaysLocal(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Remote.URL = "http://daemonclient.example:8080"
	c.Remote.AllowInsecure = true
	c.Server.DaemonAutoStart = new(false)
	ctx := testInvocationContext(t.Context(), c, invocationOptions{useLocal: true})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("--local must not start a daemon when auto-start is disabled")
		return nil, errors.New("unreachable")
	})

	st, info, err := OpenHTTPStore(ctx)
	assert.Nil(st)
	require.ErrorIs(err, errLocalDaemonAutoStartDisabled)
	assert.Equal(HTTPStoreInfo{}, info)
}

func TestOpenHTTPStoreReportsFulfilledStartupCacheBuild(t *testing.T) {
	assert := assert.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	waitCh := make(chan error)
	var gotIntent startupCacheBuildIntent
	stubStartServeBackgroundProcess(t, func(
		_ *config.Config,
		opts backgroundServeStartOptions,
	) (*backgroundServeProcess, error) {
		gotIntent = opts.CacheBuildIntent
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: filepath.Join(dataDir, "serve.log"),
			Wait:    waitCh,
		}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		context.Context,
		string,
		<-chan error,
		time.Duration,
	) (*DaemonRuntime, bool, error) {
		_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:     4242,
			Network: daemon.NetworkTCP,
			Address: "127.0.0.1:9911",
			Service: daemonService,
			Version: Version,
			Metadata: map[string]string{
				runtimeStartupCacheBuildOutcome: string(startupCacheBuildOutcomeFulfilled),
			},
		})
		require.NoError(t, err, "write fresh startup outcome")
		return &DaemonRuntime{
			// Readiness may have loaded this record before the daemon wrote
			// the outcome, then blocked on the reserved listener until ready.
			Record: daemon.RuntimeRecord{PID: 4242},
			Host:   "127.0.0.1",
			Port:   9911,
			API:    daemonAPIVersion,
		}, true, nil
	})

	var st *daemonclient.Client
	var info HTTPStoreInfo
	var err error
	captureStderrDuring(t, func() {
		st, info, err = openHTTPStoreWithStartupCacheIntent(
			testCtx, startupCacheBuildIntentDefault,
		)
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	assert.Equal(startupCacheBuildIntentDefault, gotIntent)
	assert.True(info.StartedLocalDaemon)
	assert.Equal(startupCacheBuildOutcomeFulfilled, info.StartupCacheBuildOutcome)
	assert.Equal(filepath.Join(dataDir, "serve.log"), info.DaemonLogPath)
}

func TestWaitForStartupCacheBuildOutcomeWaitsAfterHTTPReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		dataDir := t.TempDir()
		record := daemon.RuntimeRecord{
			PID:      os.Getpid(),
			Network:  daemon.NetworkTCP,
			Address:  "127.0.0.1:1",
			Service:  daemonService,
			Version:  Version,
			Metadata: map[string]string{},
		}
		_, err := daemonRuntimeStore(dataDir).Write(record)
		require.NoError(err)
		rt := &DaemonRuntime{Record: record}

		go func() {
			synctest.Sleep(50 * time.Millisecond)
			updated := record
			updated.Metadata = map[string]string{
				runtimeStartupCacheBuildOutcome: string(startupCacheBuildOutcomeFulfilled),
			}
			_, _ = daemonRuntimeStore(dataDir).Write(updated)
		}()

		gotRT, outcome, err := waitForStartupCacheBuildOutcome(
			t.Context(), dataDir, &backgroundServeProcess{}, rt, time.Second,
		)
		require.NoError(err)
		require.NotNil(gotRT)
		assert.Equal(startupCacheBuildOutcomeFulfilled, outcome)
	})
}

func TestWaitForStartupCacheBuildOutcomeReportsProcessExit(t *testing.T) {
	waitCh := make(chan error, 1)
	waitCh <- errors.New("server exited")
	_, _, err := waitForStartupCacheBuildOutcome(
		t.Context(), t.TempDir(), &backgroundServeProcess{Wait: waitCh},
		&DaemonRuntime{}, time.Second,
	)
	require.Error(t, err)
	assert.ErrorContains(t, err, "server exited")
}

func TestWaitForStartupCacheBuildOutcomeConsumesFatalResultAfterDaemonExit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	owner, err := claimServeOwnership(t.Context(), c, "127.0.0.1", 8123, "v-test")
	require.NoError(err, "claim serve ownership")
	record := owner.record
	require.NoError(
		owner.SetStartupCacheBuildOutcome(startupCacheBuildOutcomeFatal),
		"publish fatal startup outcome",
	)
	require.NoError(owner.Close(), "close serve ownership")

	waitCh := make(chan error, 1)
	waitCh <- errors.New("server exited")
	gotRT, outcome, err := waitForStartupCacheBuildOutcome(
		t.Context(), dataDir, &backgroundServeProcess{Wait: waitCh},
		&DaemonRuntime{Record: record}, time.Second,
	)
	require.NoError(err,
		"durable fatal outcome must win over the process-exit notification")
	require.NotNil(gotRT)
	assert.Equal(startupCacheBuildOutcomeFatal, outcome)
	assert.Equal(startupCacheBuildOutcomeFatal, startupCacheBuildOutcomeFromRuntime(gotRT))
	_, statErr := os.Stat(durableStartupCacheBuildOutcomePath(dataDir, record))
	assert.ErrorIs(statErr, os.ErrNotExist, "the parent must consume the one-shot result")
}

func TestOpenHTTPStoreReportsLocalDaemonStartupToStderr(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: "/tmp/msgvault-serve.log",
			Wait:    waitCh,
		}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		context.Context,
		string,
		<-chan error,
		time.Duration,
	) (*DaemonRuntime, bool, error) {
		return &DaemonRuntime{
			Record: daemon.RuntimeRecord{PID: 4242},
			Host:   "127.0.0.1",
			Port:   9911,
			API:    daemonAPIVersion,
		}, true, nil
	})

	var st *daemonclient.Client
	var err error
	stderr := captureStderrDuring(t, func() {
		st, _, err = OpenHTTPStore(testCtx)
	})
	require.NoError(err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })

	assert.Contains(stderr, "Starting local msgvault daemon")
	assert.Contains(stderr, "pid 4242")
	assert.Contains(stderr, "Logs: /tmp/msgvault-serve.log")
	assert.NotContains(stderr, "Waiting for the daemon to become ready",
		"fast startups must not print the slow-start preamble")
}

func TestOpenHTTPStoreIncludesLastDaemonLogWhenStartupExits(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	logPath := filepath.Join(dataDir, "serve.log")
	require.NoError(os.WriteFile(logPath, []byte("Error: API server address unavailable at 127.0.0.1:8080\nhint: check daemon status\n"), 0o600), "write serve log")
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: logPath,
			Wait:    waitCh,
		}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		context.Context,
		string,
		<-chan error,
		time.Duration,
	) (*DaemonRuntime, bool, error) {
		return nil, false, errors.New("exit status 1")
	})

	st, _, err := OpenHTTPStore(testCtx)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.Error(err, "OpenHTTPStore")
	assert.Contains(err.Error(), "exit status 1")
	assert.Contains(err.Error(), "Last log: Error: API server address unavailable at 127.0.0.1:8080")
	assert.NotContains(err.Error(), "hint:")
	assert.Contains(err.Error(), "Logs: "+logPath)
}

func TestDaemonStartupDiagnostic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "serve.log")
	const previous = "Error: stale failure\nhint: stale advice\n--- msgvault serve background start 2026-01-01T00:00:00Z ---\n"
	longError := "Error: open " + strings.Repeat("archive/", 32) + "messages.db: permission denied"
	for _, tt := range []struct{ output, want string }{
		{"level=ERROR msg=unavailable", "unavailable"},
		{"Error: connection failed\n  host one\n  host two\nhint: retry\n", "Error: connection failed\n  host one\n  host two"},
		{"Error: first\nhint: retry\nError: last\n", "Error: last"},
		{longError + "\nhint: retry\n", longError},
	} {
		require.NoError(t, os.WriteFile(path, []byte(previous+tt.output), 0o600))
		assert.Equal(t, tt.want, daemonStartupDiagnostic(path))
	}
}

func TestCommandAwareDaemonAutostartCancellationStopsStartedDaemon(t *testing.T) {
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	waitCh := make(chan error)
	proc := &backgroundServeProcess{
		PID:     4242,
		LogPath: filepath.Join(dataDir, "serve.log"),
		Wait:    waitCh,
	}
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return proc, nil
	})
	ctx, cancel := context.WithCancel(testCtx)
	stubWaitForBackgroundServeReady(t, func(
		context.Context,
		string,
		<-chan error,
		time.Duration,
	) (*DaemonRuntime, bool, error) {
		cancel()
		return nil, false, context.Canceled
	})
	stopped := false
	oldStop := stopBackgroundServeStartupForRun
	stopBackgroundServeStartupForRun = func(got *backgroundServeProcess) error {
		stopped = true
		assert.Same(t, proc, got)
		return nil
	}
	t.Cleanup(func() { stopBackgroundServeStartupForRun = oldStop })

	st, _, err := openHTTPStoreWithStartupCacheIntent(ctx, startupCacheBuildIntentDefault)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.ErrorIs(t, err, context.Canceled)
	assert.True(t, stopped, "canceling command-aware startup must stop the daemon it launched")
}

func TestOrdinaryDaemonAutostartCancellationLeavesDetachedDaemonRunning(t *testing.T) {
	dataDir := t.TempDir()
	testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: filepath.Join(dataDir, "serve.log"),
			Wait:    waitCh,
		}, nil
	})
	ctx, cancel := context.WithCancel(testCtx)
	stubWaitForBackgroundServeReady(t, func(
		context.Context,
		string,
		<-chan error,
		time.Duration,
	) (*DaemonRuntime, bool, error) {
		cancel()
		return nil, false, context.Canceled
	})
	oldStop := stopBackgroundServeStartupForRun
	stopBackgroundServeStartupForRun = func(*backgroundServeProcess) error {
		require.FailNow(t, "ordinary autostart must retain detached-daemon cancellation semantics")
		return errors.New("unreachable startup stop")
	}
	t.Cleanup(func() { stopBackgroundServeStartupForRun = oldStop })

	st, _, err := OpenHTTPStore(ctx)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.ErrorIs(t, err, context.Canceled)
}

func TestOpenHTTPStoreTakesOverWhenConcurrentDaemonStartExits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		testCtx := withStoreResolverConfig(t, lifecycleTestConfig(dataDir))
		heldLock, ok := acquireBackgroundLaunchLock(dataDir)
		require.True(ok, "test should hold background launch lock")
		t.Cleanup(func() { _ = heldLock.Unlock() })
		time.AfterFunc(50*time.Millisecond, func() {
			_ = heldLock.Unlock()
		})

		started := make(chan struct{})
		waitCh := make(chan error)
		stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
			close(started)
			return &backgroundServeProcess{
				PID:     4242,
				LogPath: filepath.Join(dataDir, "serve.log"),
				Wait:    waitCh,
			}, nil
		})
		stubWaitForBackgroundServeReady(t, func(
			context.Context,
			string,
			<-chan error,
			time.Duration,
		) (*DaemonRuntime, bool, error) {
			return &DaemonRuntime{
				Record: daemon.RuntimeRecord{PID: 4242},
				Host:   "127.0.0.1",
				Port:   9911,
				API:    daemonAPIVersion,
			}, true, nil
		})

		ctx, cancel := context.WithTimeout(testCtx, 2*time.Second)
		defer cancel()
		st, info, err := OpenHTTPStore(ctx)
		require.NoError(err, "OpenHTTPStore")
		t.Cleanup(func() { _ = st.Close() })

		assert.Equal(HTTPStoreLocalDaemon, info.Kind)
		select {
		case <-started:
		case <-ctx.Done():
			require.Fail("local daemon was not started after launch lock released")
		}
	})
}

func TestOpenHTTPStoreUsesServerAPIKeyForLocalDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(
		t)

	dataDir := t.TempDir()
	localCfg := lifecycleTestConfig(dataDir)
	localCfg.Server.APIKey = "local-daemon-secret"
	testCtx := withStoreResolverConfig(t, localCfg)

	var gotAPIKey string
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		if gotAPIKey != localCfg.Server.APIKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total_messages":7}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(
		err, "split listener address")

	port, err := strconv.Atoi(portText)
	require.NoError(
		err, "parse listener port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeAuthFingerprint:  daemonAPIKeyFingerprint(localCfg.Server.APIKey),
			runtimeCreateTime:       matchingProcessCreateTime(t),
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(
		err, "write runtime")

	st, info, err := OpenHTTPStore(testCtx)
	require.NoError(
		err, "OpenHTTPStore")

	t.Cleanup(func() { _ = st.Close() })

	stats, err := st.GetStats()
	require.NoError(
		err, "GetStats")

	assert.Equal(HTTPStoreLocalDaemon, info.Kind)
	assert.Equal(int64(7), stats.MessageCount)
	assert.Equal(localCfg.Server.APIKey, gotAPIKey)
}

func TestOpenHTTPStoreReadsFromProvedDaemonWithMismatchedCreateTime(t *testing.T) {
	for _, apiKey := range []string{"", "local-daemon-secret"} {
		name := "keyless"
		if apiKey != "" {
			name = "keyed"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			localCfg := lifecycleTestConfig(dataDir)
			localCfg.Server.APIKey = apiKey
			testCtx := withStoreResolverConfig(t, localCfg)
			stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })
			stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
				require.FailNow("proved clock-stepped daemon must not be restarted")
				return nil, errors.New("unreachable")
			})

			const runtimeSecret = "private-runtime-secret"
			var proofReceivedAPIKey atomic.Bool
			mux := http.NewServeMux()
			mux.HandleFunc(api.DaemonIdentityPath, func(w http.ResponseWriter, r *http.Request) {
				proofReceivedAPIKey.Store(r.Header.Get("X-Api-Key") != "")
				proof, err := daemonauth.Proof(runtimeSecret,
					r.Header.Get(api.DaemonIdentityChallengeHeader), os.Getpid())
				if err != nil {
					http.Error(w, "invalid challenge", http.StatusBadRequest)
					return
				}
				w.Header().Set(api.DaemonIdentityProofHeader, proof)
				w.WriteHeader(http.StatusNoContent)
			})
			mux.Handle(daemon.DefaultPingPath, daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService,
				Version: Version,
			}))
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != apiKey {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"ok"}`))
			})
			mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != apiKey {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"total_messages":7}`))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(err, "split listener address")

			_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
				PID:     os.Getpid(),
				Network: daemon.NetworkTCP,
				Address: net.JoinHostPort(host, portText),
				Service: daemonService,
				Version: Version,
				Metadata: map[string]string{
					runtimeHost:             host,
					runtimePort:             portText,
					runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
					runtimeAPISchemaVersion: api.APISchemaVersion,
					runtimeAuthFingerprint:  daemonAPIKeyFingerprint(apiKey),
					runtimeCreateTime:       "10000",
					runtimeShutdownToken:    runtimeSecret,
				},
			})
			require.NoError(err, "write runtime")

			st, info, err := OpenHTTPStore(testCtx)
			require.NoError(err, "OpenHTTPStore")
			t.Cleanup(func() { _ = st.Close() })
			stats, err := st.GetStats()
			require.NoError(err, "GetStats")

			assert.Equal(HTTPStoreLocalDaemon, info.Kind)
			assert.Equal(int64(7), stats.MessageCount)
			assert.False(proofReceivedAPIKey.Load(), "identity proof does not disclose the configured API key")
		})
	}
}

func TestOpenHTTPStoreRejectsLocalDaemonWithStaleServerAPIKey(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	localCfg := lifecycleTestConfig(dataDir)
	localCfg.Server.APIKey = "new-local-daemon-secret"
	testCtx := withStoreResolverConfig(t, localCfg)

	var statsCalled bool
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		statsCalled = true
		assert.Equal(localCfg.Server.APIKey, r.Header.Get("X-Api-Key"), "auth probe uses current server api key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Invalid or missing API key"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")
	port, err := strconv.Atoi(portText)
	require.NoError(err, "parse listener port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeAuthFingerprint:  daemonAPIKeyFingerprint(localCfg.Server.APIKey),
			runtimeCreateTime:       matchingProcessCreateTime(t),
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(err, "write runtime")

	st, _, err := OpenHTTPStore(testCtx)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.Error(err, "OpenHTTPStore should reject a daemon using stale authentication")
	assert.Contains(err.Error(), "api_key", "error names the key mismatch")
	assert.Contains(err.Error(), "msgvault daemon restart", "error gives a daemon lifecycle remedy")
	assert.True(statsCalled, "runtime reuse should probe an authenticated endpoint")
}

func TestOpenHTTPStoreRejectsLocalDaemonWithChangedServerAPIKeyFingerprint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	localCfg := lifecycleTestConfig(dataDir)
	localCfg.Server.APIKey = "new-local-daemon-secret"
	testCtx := withStoreResolverConfig(t, localCfg)

	var statsCalled bool
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		statsCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")
	port, err := strconv.Atoi(portText)
	require.NoError(err, "parse listener port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeAuthFingerprint:  daemonAPIKeyFingerprint("old-local-daemon-secret"),
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime")

	st, _, err := OpenHTTPStore(testCtx)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.Error(err, "OpenHTTPStore should reject a daemon started with a different api key")
	assert.Contains(err.Error(), "api_key", "error names the key mismatch")
	assert.Contains(err.Error(), "msgvault daemon restart", "error gives a daemon lifecycle remedy")
	assert.False(statsCalled, "runtime reuse should reject stale auth metadata before routed requests")
}

func TestOpenHTTPStoreRejectsLegacyLocalDaemonAfterServerAPIKeyRemoved(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	localCfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, localCfg)

	var statsCalled bool
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		statsCalled = true
		assert.Empty(r.Header.Get("X-Api-Key"), "removed api key should probe without credentials")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized","message":"Invalid or missing API key"}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")
	port, err := strconv.Atoi(portText)
	require.NoError(err, "parse listener port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(err, "write runtime")

	st, _, err := OpenHTTPStore(testCtx)
	if st != nil {
		t.Cleanup(func() { _ = st.Close() })
	}

	require.Error(err, "OpenHTTPStore should reject a legacy daemon that still requires an api key")
	assert.Contains(err.Error(), "api_key", "error names the key mismatch")
	assert.Contains(err.Error(), "msgvault daemon restart", "error gives a daemon lifecycle remedy")
	assert.True(statsCalled, "missing auth metadata should be verified with a live probe")
}

func TestProbeLocalDaemonAuthDoesNotWaitForStats(t *testing.T) {
	var healthCalled atomic.Bool
	var statsCalled atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		healthCalled.Store(true)
		assert.Equal(t, "secret", r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/api/v1/stats", func(_ http.ResponseWriter, r *http.Request) {
		statsCalled.Store(true)
		<-r.Context().Done()
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint("secret"))
	c := lifecycleTestConfig(t.TempDir())
	c.Server.APIKey = "secret"

	require.NoError(t, probeLocalDaemonAuth(t.Context(), rt, c))
	assert.True(t, healthCalled.Load(), "auth probe checks the lightweight health endpoint")
	assert.False(t, statsCalled.Load(), "auth probe never performs archive statistics")
}

func TestProbeLocalDaemonAuthDoesNotSendAPIKeyToUnprovenEndpoint(t *testing.T) {
	for _, tt := range []struct {
		name       string
		createTime string
	}{
		{name: "unknown create time", createTime: "unreadable"},
		{name: "mismatched create time", createTime: "1"},
		{name: "daemon still draining after it closed its port", createTime: matchingProcessCreateTime(t)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var gotAPIKey atomic.Value
			var proofRequests atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc(api.DaemonIdentityPath, func(w http.ResponseWriter, r *http.Request) {
				proofRequests.Add(1)
				gotAPIKey.Store(r.Header.Get("X-Api-Key"))
				http.NotFound(w, r)
			})
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
				gotAPIKey.Store(r.Header.Get("X-Api-Key"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status":"ok"}`))
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)

			rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint("configured-api-key"))
			server.Config.Handler = mux // without the proof that the helper adds
			rt.Record.Metadata[runtimeCreateTime] = tt.createTime
			rt.Record.Metadata[runtimeShutdownToken] = "private-runtime-secret"
			c := lifecycleTestConfig(t.TempDir())
			c.Server.APIKey = "configured-api-key"

			err := probeLocalDaemonAuth(t.Context(), rt, c)

			require.Error(t, err, "a key needs endpoint proof")
			assert.Positive(t, proofRequests.Load(), "unconfirmed endpoint is challenged")
			if got := gotAPIKey.Load(); got != nil {
				assert.Empty(t, got, "API key must not be transmitted before endpoint possession is proved")
			}
		})
	}
}

func TestProbeLocalDaemonAuthRespectsParentDeadline(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/health", func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * localDaemonAuthProbeTimeout):
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	rt := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint("secret"))
	c := lifecycleTestConfig(t.TempDir())
	c.Server.APIKey = "secret"
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the health handler blocks until the request ends
	t.Cleanup(cancel)

	err := probeLocalDaemonAuth(ctx, rt, c)
	require.Error(t, err)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Contains(t, err.Error(), "probe local daemon authentication")
}

func daemonRuntimeForHTTPServer(t *testing.T, server *httptest.Server, authFingerprint string) *DaemonRuntime {
	t.Helper()
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err, "split listener address")
	port, err := strconv.Atoi(portText)
	require.NoError(t, err, "parse listener port")

	return &DaemonRuntime{
		Record: daemon.RuntimeRecord{
			PID:     os.Getpid(),
			Network: daemon.NetworkTCP,
			Address: net.JoinHostPort(host, portText),
			Service: daemonService,
			Version: Version,
			Metadata: map[string]string{
				runtimeHost:             host,
				runtimePort:             portText,
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: api.APISchemaVersion,
				runtimeAuthFingerprint:  authFingerprint,
				runtimeCreateTime:       matchingProcessCreateTime(t),
				runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
			},
		},
		Host: host,
		Port: port,
		API:  daemonAPIVersion,
	}
}

type openHTTPStoreDaemonVersionCase struct {
	name, cli, daemon         string
	disabled, replace, notice bool
	persistent                bool
	incompatible              bool
	olderSchema               bool
	policy                    string
}

func TestOpenHTTPStoreDaemonVersionPolicy(t *testing.T) {
	for _, tt := range []openHTTPStoreDaemonVersionCase{
		{name: "same base source stays", cli: "v0.23.0-45-gabc", daemon: "v0.23.0-46-gdef", notice: true, policy: config.DaemonAutoRestartNewer},
		{name: "older API schema is replaced", olderSchema: true, cli: "v0.23.0-45-gabc", daemon: "v0.23.0-46-gdef", replace: true, policy: config.DaemonAutoRestartNewer},
		{name: "persistent source replacement", persistent: true, cli: "v0.23.0-45-gabc", daemon: "v0.23.0", replace: true, policy: config.DaemonAutoRestartNewer},
		{name: "persistent incompatible replacement", persistent: true, incompatible: true, cli: "v0.23.0-45-gabc", daemon: "v0.23.0", replace: true, policy: config.DaemonAutoRestartNewer},
		{name: "source replaces release", cli: "v0.23.0-45-gabc", daemon: "v0.23.0", replace: true, policy: config.DaemonAutoRestartNewer},
		{name: "never keeps release", cli: "v0.23.0-45-gabc", daemon: "v0.23.0", notice: true, policy: config.DaemonAutoRestartNever},
		{name: "disabled auto-start keeps release", cli: "v0.23.0-45-gabc", daemon: "v0.23.0", disabled: true, notice: true, policy: config.DaemonAutoRestartAlways},
	} {
		t.Run(tt.name, func(t *testing.T) { testOpenHTTPStoreDaemonVersionPolicy(t, tt) })
	}
}

func testOpenHTTPStoreDaemonVersionPolicy(t *testing.T, tt openHTTPStoreDaemonVersionCase) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(
		t)

	withTestVersion(t, tt.cli)
	dataDir := t.TempDir()
	localCfg := lifecycleTestConfig(dataDir)
	localCfg.Server.DaemonAutoRestart = tt.policy
	if tt.disabled {
		localCfg.Server.DaemonAutoStart = new(false)
	}
	testCtx := withStoreResolverConfig(t, localCfg)

	newServer := func(version string) *httptest.Server {
		mux := http.NewServeMux()
		mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
			Service: daemonService,
			Version: version,
		}))
		mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_messages":9}`))
		})
		mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		return server
	}
	server := newServer(tt.daemon)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(
		err, "split listener address")

	port, err := strconv.Atoi(portText)
	require.NoError(
		err, "parse listener port")

	apiVersion := daemonAPIVersion
	if tt.incompatible {
		apiVersion--
	}
	schemaVersion := api.APISchemaVersion
	if tt.olderSchema {
		schemaVersion = "5.1.0"
	}
	idleTimeout := "20m0s"
	if tt.persistent {
		idleTimeout = "0s"
	}
	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: tt.daemon,
		Metadata: map[string]string{
			runtimePersistent:       strconv.FormatBool(tt.persistent),
			runtimeIdleTimeout:      idleTimeout,
			runtimeBackground:       "true",
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(apiVersion),
			runtimeAPISchemaVersion: schemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(
		err, "write runtime")

	successorServer := newServer(tt.cli)
	successor := daemonRuntimeForHTTPServer(t, successorServer, daemonAPIKeyFingerprint(""))
	successor.Record.Version = tt.cli
	stopped, started := false, false
	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.True(tt.replace, "retained daemon must not stop")
		stopped = true
		return nil
	})
	stubStartServeBackgroundProcess(t, func(_ *config.Config, opts backgroundServeStartOptions) (*backgroundServeProcess, error) {
		assert.Equal(tt.persistent, opts.Persistent)
		require.True(tt.replace, "retained daemon must not start")
		started = true
		return &backgroundServeProcess{PID: os.Getpid(), Wait: make(chan error)}, nil
	})
	stubWaitForBackgroundServeReady(t, func(context.Context, string, <-chan error, time.Duration) (*DaemonRuntime, bool, error) {
		return successor, true, nil
	})
	var st *daemonclient.Client
	var info HTTPStoreInfo
	stderr := captureStderrDuring(t, func() { st, info, err = OpenHTTPStore(testCtx) })

	require.NoError(
		err, "OpenHTTPStore")

	t.Cleanup(func() { _ = st.Close() })

	stats, err := st.GetStats()
	require.NoError(
		err, "GetStats")

	assert.Equal(HTTPStoreLocalDaemon, info.Kind)
	assert.Equal(int64(9), stats.MessageCount)
	assert.Equal(tt.replace, info.StartedLocalDaemon)
	wantURL := server.URL
	if tt.replace {
		assert.True(stopped)
		assert.True(started)
		wantURL = successorServer.URL
	}
	assert.Equal(wantURL, info.URL)
	if tt.notice {
		assert.Contains(stderr, "to use this version")
	} else if tt.replace {
		assert.Contains(stderr, "Starting local msgvault daemon")
	} else {
		assert.Empty(stderr)
	}
}

func TestOpenHTTPStoreLocalFlagUsesLocalDaemonInsteadOfConfiguredRemote(t *testing.T) {
	assert := assert.New(t)

	dataDir := t.TempDir()
	c := lifecycleTestConfig(dataDir)
	c.Remote.URL = "http://daemonclient.example:8080"
	c.Remote.AllowInsecure = true
	ctx := testInvocationContext(t.Context(), c, invocationOptions{useLocal: true})

	waitCh := make(chan error)
	var started bool
	stubStartServeBackgroundProcess(t, func(got *config.Config, _ backgroundServeStartOptions) (*backgroundServeProcess, error) {
		started = true
		assert.Equal(dataDir, got.Data.DataDir)
		return &backgroundServeProcess{
			PID:     4242,
			LogPath: "/tmp/msgvault-serve.log",
			Wait:    waitCh,
		}, nil
	})
	stubWaitForBackgroundServeReady(t, func(
		ctx context.Context,
		gotDataDir string,
		_ <-chan error,
		timeout time.Duration,
	) (*DaemonRuntime, bool, error) {
		assert.Equal(dataDir, gotDataDir)
		assert.Greater(timeout, 30*time.Second)
		require.NoError(t, ctx.Err())
		return &DaemonRuntime{
			Record: daemon.RuntimeRecord{PID: 4242},
			Host:   "127.0.0.1",
			Port:   9911,
			API:    daemonAPIVersion,
		}, true, nil
	})

	st, info, err := OpenHTTPStore(ctx)
	require.NoError(t, err, "OpenHTTPStore")
	t.Cleanup(func() { _ = st.Close() })
	assert.True(started, "--local should start/use the local daemon")
	assert.Equal(HTTPStoreLocalDaemon, info.Kind)
	assert.Equal("http://127.0.0.1:9911", info.URL)
}

func TestWaitForUsableBackgroundRuntimeReturnsLockWhenNoDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()

	rt, lock, err := waitForUsableBackgroundRuntimeOrLaunchLock(
		t.Context(), dataDir, config.DaemonAutoRestartNewer, time.Second,
	)
	require.NoError(err, "wait should not error when no daemon is running")
	assert.Nil(rt, "no runtime")
	require.NotNil(lock, "should acquire launch lock when no daemon is starting")
	_ = lock.Unlock()
}

func TestWaitForUsableBackgroundRuntimeWaitsWhileChildInitializing(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()

	// A live process (this test) owns a runtime record whose recorded
	// endpoint is not answering the daemon ping — i.e. a `daemon start`
	// child that is still initializing after its parent released the lock.
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             "127.0.0.1",
			runtimePort:             "1",
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
		},
	})
	require.NoError(err, "write runtime record")

	rt, lock, err := waitForUsableBackgroundRuntimeOrLaunchLock(
		t.Context(), dataDir, config.DaemonAutoRestartNewer, 750*time.Millisecond, //nolint:kennlint // deadlinetest: the wait must expire while the live child has no usable endpoint
	)
	require.NoError(err, "wait should reach the timeout path without error")
	assert.Nil(rt, "initializing child is not yet usable")
	assert.Nil(lock, "must not hand out the launch lock while a child is starting")
}

// TestDaemonStartInProgressDetectsInitializingChild verifies the predicate the
// launch-lock guard relies on: a live process holding a runtime record that is
// not answering the daemon ping (a `daemon start` child still initializing)
// reports in-progress, so both the direct and waited launch-lock acquisition
// paths refuse to spawn a duplicate daemon. An empty data dir reports false.
func TestDaemonStartInProgressDetectsInitializingChild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	empty := t.TempDir()
	inProgress, err := daemonStartInProgress(t.Context(), empty)
	require.NoError(err, "no records should not error")
	assert.False(inProgress, "no runtime records means no start in progress")

	dataDir := t.TempDir()
	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             "127.0.0.1",
			runtimePort:             "1",
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
		},
	})
	require.NoError(err, "write runtime record")

	inProgress, err = daemonStartInProgress(t.Context(), dataDir)
	require.NoError(err, "live-but-unready record should not error")
	assert.True(inProgress, "an initializing child must report a start in progress")
}

func TestWaitForUsableBackgroundRuntimeTakesOverUpgradeEligibleDaemon(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	withTestVersion(t, "v1.1.0")
	dataDir := t.TempDir()
	ping := httptestPingDaemon(t)

	// An older, ping-responding daemon is eligible for upgrade under the
	// "newer" policy, so takeover is allowed and a lock is returned.
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(ping.Host, strconv.Itoa(ping.Port)),
		Service: daemonService,
		Version: "v1.0.0",
		Metadata: map[string]string{
			runtimeHost:             ping.Host,
			runtimePort:             strconv.Itoa(ping.Port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime record")

	rt, lock, err := waitForUsableBackgroundRuntimeOrLaunchLock(
		t.Context(), dataDir, config.DaemonAutoRestartNewer, time.Second,
	)
	require.NoError(err, "wait should not error")
	assert.Nil(rt, "upgrade-eligible daemon must not be returned as usable")
	require.NotNil(lock, "ping-responding upgrade-eligible daemon should allow takeover")
	_ = lock.Unlock()
}

func withStoreResolverConfig(t *testing.T, c *config.Config) context.Context {
	t.Helper()
	return testInvocationContext(t.Context(), c, invocationOptions{})
}

func captureStderrDuring(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err, "create stderr pipe")
	os.Stderr = w
	t.Cleanup(func() { os.Stderr = old })

	fn()

	require.NoError(t, w.Close(), "close stderr writer")
	os.Stderr = old
	var buf bytes.Buffer
	_, err = io.Copy(&buf, r)
	require.NoError(t, err, "read stderr")
	require.NoError(t, r.Close(), "close stderr reader")
	return buf.String()
}

func TestLocalCommandWorksWhileOthersGuessTheKey(t *testing.T) {
	const key, token = "hunter2", "runtime-token"
	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.APIKey, cfg.Server.RateLimitRPS, cfg.Server.RateLimitBurst = key, 0.001, 2
	st := testutil.NewTestStore(t)
	apiServer := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: st}, Engine: &querytest.MockEngine{}, Logger: slog.New(slog.DiscardHandler), ShutdownToken: token,
	})
	t.Cleanup(func() { require.NoError(t, apiServer.Shutdown(context.WithoutCancel(t.Context()))) })
	server := httptest.NewServer(apiServer.Router())
	t.Cleanup(server.Close)
	runtime := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint(key))
	runtime.Record.Metadata[runtimeShutdownToken] = token
	server.Config.Handler = apiServer.Router() // the daemon itself proves its identity
	for range 3 {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/api/v1/health", nil)
		require.NoError(t, err)
		request.Header.Set("X-Api-Key", "guess")
		response, err := http.DefaultClient.Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
	}

	require.NoError(t, probeLocalDaemonAuth(t.Context(), runtime, cfg))
	client, err := newLocalDaemonClient(t.Context(), cfg, runtime)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.GetStats()
	require.NoError(t, err)
	health := fetchDaemonHealthEndpoint(t.Context(), localDaemonHTTPClient, server.URL, key, token, false)
	require.NotNil(t, health, "the status command keeps its details")
	recovered, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: key, LocalDaemonToken: token, AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = recovered.Close() })
	recovered.EnableLocalDaemonRecovery(func(context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		return daemonclient.LocalDaemonEndpoint{}, errors.New("unexpected discovery")
	})
	_, err = recovered.GetStats()
	require.NoError(t, err, "a client that can follow a restart still proves itself before one")

	command := &cobra.Command{Use: "serve"}
	addServeConfigFlags(command)
	require.NoError(t, installServeMCP(t.Context(), command, apiServer, &invocation{cfg: cfg}))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_stats","arguments":{}}}`))
	request.RemoteAddr = "192.0.2.7:4321"
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	apiServer.Router().ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"result":`)
}
