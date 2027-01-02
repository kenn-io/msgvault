package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/store/operationlog"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestNativeOperationRecoveryRunsBeforeDaemonServices(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := lendTestArchive(t)
	source, err := st.GetOrCreateSource("gmail", "startup-recovery@example.test")
	require.NoError(err)
	_, err = st.StartSync(source.ID, "incremental")
	require.NoError(err)
	_, err = carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{
		AccountID: carddavrecord.DefaultAccountID,
		Trigger:   carddavrepo.SyncTriggerScheduled,
	})
	require.NoError(err)
	ledgers := []struct {
		kind  operations.Kind
		table string
	}{
		{operations.KindMessageEmbedding, "message_embedding_runs"},
		{operations.KindPersonEmbedding, "person_embedding_runs"},
		{operations.KindVisualEmbedding, "visual_embedding_runs"},
	}
	for index, ledger := range ledgers {
		_, err := operationlog.New(st).Begin(t.Context(), operations.InvocationSpec{
			Kind: ledger.kind, Key: "startup:" + strconv.Itoa(index),
			Trigger: operations.TriggerScheduled, StartedAt: time.Now().UTC(),
		})
		require.NoError(err)
	}

	require.NoError(recoverNativeOperationRunsAtStartup(
		t.Context(), st, slog.New(slog.DiscardHandler)))
	require.NoError(recoverNativeOperationRunsAtStartup(
		t.Context(), st, slog.New(slog.DiscardHandler)), "startup recovery must be idempotent")

	for _, table := range append([]string{"sync_runs", "carddav_sync_runs"},
		[]string{"message_embedding_runs", "person_embedding_runs",
			"visual_embedding_runs"}...) {
		stateColumn := "state"
		running := "running"
		if table == "sync_runs" {
			stateColumn = "status"
		}
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(),
			st.Rebind("SELECT COUNT(*) FROM "+table+" WHERE "+stateColumn+" = ?"), running).Scan(&count))
		assert.Zero(count, table)
	}
}

func TestDaemonAndServeStatusHaveIdenticalBehavior(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	oldCfg := cfg
	cfg = lifecycleTestConfig(dataDir)
	t.Cleanup(func() { cfg = oldCfg })
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	run := func(args ...string) (string, error) {
		root := newTestRootCmd()
		root.SetContext(testCtx)
		root.SilenceUsage = true
		root.AddCommand(newDaemonCommand())
		compatServe := &cobra.Command{Use: "serve"}
		addServeLifecycleCommands(compatServe)
		root.AddCommand(compatServe)
		var stdout bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(io.Discard)
		root.SetArgs(args)
		err := root.ExecuteContext(testCtx)
		return stdout.String(), err
	}

	daemonOut, daemonErr := run("daemon", "status")
	serveOut, serveErr := run("serve", "status")
	require.NoError(daemonErr)
	require.NoError(serveErr)
	assert.Equal(daemonOut, serveOut)
	assert.Equal("No msgvault daemon is running.\n", daemonOut)
}

func TestServeStatusLines(t *testing.T) {
	assert := assert.New(t)

	rt := &DaemonRuntime{
		Record: daemon.RuntimeRecord{
			PID:       4242,
			Version:   "v9.9.9",
			StartedAt: time.Now().Add(-90 * time.Second),
		},
		Host:             "127.0.0.1",
		Port:             8080,
		APISchemaVersion: api.APISchemaVersion,
	}

	out := strings.Join(serveStatusLines(rt), "\n")
	assert.Contains(out, "msgvault running at http://127.0.0.1:8080")
	assert.Contains(out, "pid:     4242")
	assert.Contains(out, "version: v9.9.9")
	assert.Contains(out, "api:     "+api.APISchemaVersion)
	assert.Contains(out, "uptime:")
}

func TestServeStatusPrintsVectorLine(t *testing.T) {
	tests := []struct {
		name     string
		health   string
		wantLine string
		wantNone bool
	}{
		{"initializing", `{"status":"ok","vector":{"status":"initializing"}}`,
			"vector:  initializing", false},
		{"error with detail", `{"status":"ok","vector":{"status":"error","error":"migration exploded"}}`,
			"vector:  error (migration exploded)", false},
		{"stale with detail", `{"status":"ok","vector":{"status":"stale","error":"active=\"old:1\" configured=\"new:2\""}}`,
			`vector:  stale (active="old:1" configured="new:2")`, false},
		{"disabled omits line", `{"status":"ok"}`, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("/api/v1/health", r.URL.Path)
				w.WriteHeader(http.StatusNotFound)
			})
			mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("/health", r.URL.Path)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.health))
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()

			health := fetchDaemonHealth(t.Context(), srv.URL)
			require.NotNil(health, "health response")
			lines := vectorStatusLines(health.Vector)
			if tt.wantNone {
				assert.Empty(lines)
				return
			}
			require.Len(lines, 1)
			assert.Contains(lines[0], tt.wantLine)
		})
	}
}

func TestRunServeStatusIncludesVectorHealth(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()

	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	startedAt := time.Now().Add(-14 * time.Minute).UTC().Format(time.RFC3339)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","vector":{"status":"initializing"},` +
			`"operation":{"busy":true,"label":"background embedding work","started_at":"` + startedAt + `"}}`))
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
		},
	})
	require.NoError(err, "write runtime record")

	cmd, stdout, stderr := lifecycleTestCommand(t)
	cmd.SetContext(t.Context())
	require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

	out := stdout.String()
	assert.Contains(out, "msgvault running at", "status shows the running daemon")
	assert.Contains(out, "vector:  initializing", "status includes daemon vector health")
	assert.Contains(out, "busy:    background embedding work (running for 14m",
		"status includes the active archive operation")
	assert.Empty(stderr.String(), "status must not write to stderr")
}

func TestServeStatusCommandUsesAuthenticatedHealthForOperationDetails(t *testing.T) {
	cfg := testConfigValue()

	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()

	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	startedAt := time.Now().Add(-14 * time.Minute).UTC().Format(time.RFC3339)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","operation":{"busy":true}}`))
	})
	var gotAPIKey string
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		if gotAPIKey != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","operation":{"busy":true,` +
			`"label":"background embedding work","started_at":"` + startedAt + `"}}`))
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
			runtimeAuthFingerprint:  daemonAPIKeyFingerprint("secret-key"),
			runtimeCreateTime:       matchingProcessCreateTime(t),
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(err, "write runtime record")

	oldCfg := cfg
	cfg = lifecycleTestConfig(dataDir)
	cfg.Server.APIKey = "secret-key"
	t.Cleanup(func() { cfg = oldCfg })

	cmd, stdout, stderr := lifecycleTestCommand(t)
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	statusCmd, _, err := serveCmd.Find([]string{"status"})
	require.NoError(err, "find serve status")
	require.NoError(statusCmd.RunE(cmd, nil), "serve status")

	out := stdout.String()
	assert.Equal("secret-key", gotAPIKey, "authenticated health API key")
	assert.Contains(out, "busy:    background embedding work (running for 14m",
		"status includes the detailed active archive operation")
	assert.NotContains(out, "archive operation in progress",
		"status must not fall back to redacted public health when authenticated health is available")
	assert.Empty(stderr.String(), "status must not write to stderr")
}

func TestDaemonStatusCheckReportsHealth(t *testing.T) {
	for _, tc := range []struct {
		name         string
		running      bool
		healthStatus int
		wantErr      bool
	}{
		{name: "healthy", running: true, healthStatus: http.StatusOK},
		{name: "health endpoint fails", running: true, healthStatus: http.StatusInternalServerError, wantErr: true},
		{name: "no daemon", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			dataDir := t.TempDir()
			if tc.running {
				mux := http.NewServeMux()
				mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
					Service: daemonService,
					Version: Version,
				}))
				mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.healthStatus)
					_, _ = w.Write([]byte(`{"status":"ok"}`))
				})
				server := httptest.NewServer(mux)
				t.Cleanup(server.Close)
				host, port, err := net.SplitHostPort(server.Listener.Addr().String())
				require.NoError(err)
				_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
					PID:     os.Getpid(),
					Network: daemon.NetworkTCP,
					Address: server.Listener.Addr().String(),
					Service: daemonService,
					Version: Version,
					Metadata: map[string]string{
						runtimeHost:             host,
						runtimePort:             port,
						runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
						runtimeAPISchemaVersion: api.APISchemaVersion,
						runtimeCreateTime:       matchingProcessCreateTime(t),
					},
				})
				require.NoError(err)
			}

			for _, check := range []bool{false, true} {
				cmd, _, _ := lifecycleTestCommand(t)
				cmd.SetContext(testInvocationContext(t.Context(), lifecycleTestConfig(dataDir), invocationOptions{}))
				statusCmd, _, err := newDaemonCommand().Find([]string{"status"})
				require.NoError(err)
				require.NoError(statusCmd.Flags().Set("check", strconv.FormatBool(check)))
				err = statusCmd.RunE(cmd, nil)
				if check && tc.wantErr {
					require.ErrorContains(err, "did not answer its health check")
				} else {
					require.NoError(err)
				}
			}
		})
	}
}

func TestDaemonStatusContinuesWhenServerAPIKeyFileIsUnavailable(t *testing.T) {
	clearServerKeyEnvironment(t)
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.APIKeyFile = filepath.Join(dataDir, "missing-api-key")

	var publicHealthRequests atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		publicHealthRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","vector":{"status":"initializing"}}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err)
	port, err := strconv.Atoi(portText)
	require.NoError(err)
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
		},
	})
	require.NoError(err)

	command, stdout, _ := lifecycleTestCommand(t)
	command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	status := newLifecycleCommand("status", false)
	require.NoError(status.RunE(command, nil))
	assert.Contains(stdout.String(), "msgvault running at")
	assert.Contains(stdout.String(), "vector:  initializing")
	assert.Positive(publicHealthRequests.Load(), "public health details remain available without the configured key")
}

func TestFetchDaemonOperationUsesAuthenticatedHealth(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","operation":{"busy":true}}`))
	})
	var gotAPIKey string
	startedAt := time.Now().Add(-14 * time.Minute).UTC().Format(time.RFC3339)
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("X-Api-Key")
		if gotAPIKey != "secret-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","operation":{"busy":true,` +
			`"label":"background embedding work","started_at":"` + startedAt + `"}}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")

	op := fetchDaemonOperation(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Metadata: map[string]string{
			runtimeHost:          host,
			runtimePort:          portText,
			runtimeShutdownToken: proveTestDaemon(t, server, os.Getpid()),
		},
	}, "secret-key")

	require.NotNil(op, "operation")
	assert.Equal("secret-key", gotAPIKey, "authenticated health API key")
	assert.True(op.Busy, "busy")
	assert.Equal("background embedding work", op.Label)
	require.NotNil(op.StartedAt, "started_at")
	assert.WithinDuration(time.Now().Add(-14*time.Minute), *op.StartedAt, time.Minute)
}

func TestRunServeStatusReportsStartupPhase(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Version: "v-test",
		Metadata: map[string]string{
			runtimeStartupPhase: "building analytics cache",
		},
	})
	require.NoError(err, "write starting runtime record")

	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

	assert.Contains(stdout.String(),
		"msgvault daemon starting (pid "+strconv.Itoa(os.Getpid())+"): building analytics cache",
		"starting line")
	assert.Contains(stdout.String(), "elapsed:", "elapsed line")
	assert.NotContains(stdout.String(), "not responding to daemon ping", "legacy unresponsive line")
	assert.Empty(stderr.String())
}

func TestRunServeStatusKeepsInitializingRecordWhenOwnershipHeldDespiteCreateTimeMismatch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "acquire daemon ownership")
	t.Cleanup(func() { require.NoError(owner.Close(), "release daemon ownership") })
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Version: "v-test",
		Metadata: map[string]string{
			runtimeCreateTime:   "10000",
			runtimeStartupPhase: "migrating archive schema",
		},
	})
	require.NoError(err, "write starting runtime record")

	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

	assert.Contains(stdout.String(),
		"msgvault daemon starting (pid "+strconv.Itoa(os.Getpid())+"): migrating archive schema",
		"held ownership keeps the initializing record visible")
	assert.Empty(stderr.String())
}

func TestRunServeStatusReportsIncompatibleDaemonVersion(t *testing.T) {
	execPath, err := os.Executable()
	require.NoError(t, err, "resolve test executable path")

	expectedRestartAdvice := func(args ...string) string {
		parts := append(append([]string{"msgvault"}, args...), "daemon", "restart")
		var cmd string
		if runtime.GOOS == "windows" {
			quoted := make([]string, 0, len(parts))
			for _, part := range parts {
				quoted = append(quoted, "'"+strings.ReplaceAll(part, "'", "''")+"'")
			}
			cmd = "& " + strings.Join(quoted, " ")
		} else {
			cmd = strings.Join(parts, " ")
		}
		return fmt.Sprintf("Another version of the daemon is running; run %s with the newer of the two versions (this CLI is %s).", cmd, Version)
	}

	t.Run("older incompatible daemon includes health and restart advice", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		mux := http.NewServeMux()
		mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
			Service: daemonService,
			Version: "v0.29.0",
		}))
		startedAt := time.Now().Add(-14 * time.Minute).UTC().Format(time.RFC3339)
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","operation":{"busy":true,` +
				`"label":"syncing gmail","started_at":"` + startedAt + `"}}`))
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
		require.NoError(err, "split listener address")
		port, err := strconv.Atoi(portText)
		require.NoError(err, "parse listener port")

		_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:       os.Getpid(),
			Network:   daemon.NetworkTCP,
			Address:   net.JoinHostPort(host, portText),
			Service:   daemonService,
			Version:   "v0.29.0",
			StartedAt: time.Now().Add(-2 * time.Minute),
			Metadata: map[string]string{
				runtimeHost:             host,
				runtimePort:             strconv.Itoa(port),
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: "5.122.0",
				runtimeCreateTime:       matchingProcessCreateTime(t),
			},
		})
		require.NoError(err, "write incompatible runtime record")

		cmd, stdout, stderr := lifecycleTestCommand(t)
		cmd.SetContext(t.Context())
		require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

		out := stdout.String()
		assert.Contains(out, "msgvault running at http://"+net.JoinHostPort(host, portText))
		assert.Contains(out, "version: v0.29.0")
		assert.Contains(out, "api:     5.122.0")
		assert.Contains(out, "busy:    syncing gmail (running for 14m")
		assert.Contains(out, expectedRestartAdvice())
		assert.NotContains(out, execPath)
		assert.NotContains(out, os.Args[0])
		assert.NotContains(out, "not responding")
		assert.Empty(stderr.String())
	})

	t.Run("restart advice preserves home and config selection", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		server := httptestPingDaemon(t)
		_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:       os.Getpid(),
			Network:   daemon.NetworkTCP,
			Address:   net.JoinHostPort(server.Host, strconv.Itoa(server.Port)),
			Service:   daemonService,
			Version:   "v0.29.0",
			StartedAt: time.Now().Add(-2 * time.Minute),
			Metadata: map[string]string{
				runtimeHost:             server.Host,
				runtimePort:             strconv.Itoa(server.Port),
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: "5.122.0",
				runtimeCreateTime:       matchingProcessCreateTime(t),
			},
		})
		require.NoError(err, "write incompatible runtime record")

		cfgPath := filepath.Join(dataDir, "archive.toml")
		homePath := filepath.Join(dataDir, "alt-home")
		cmd, stdout, stderr := lifecycleTestCommand(t)
		cmd.SetContext(testInvocationContext(t.Context(), nil, invocationOptions{
			cfgFile: cfgPath,
			homeDir: homePath,
		}))
		require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

		out := stdout.String()
		assert.Contains(out, "--config")
		assert.Contains(out, cfgPath)
		assert.Contains(out, "--home")
		assert.Contains(out, homePath)
		assert.Contains(out, expectedRestartAdvice("--config", cfgPath, "--home", homePath))
		assert.NotContains(out, execPath)
		assert.NotContains(out, os.Args[0])
		assert.Empty(stderr.String())
	})

	t.Run("newer major API version advises restarting with newer version", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		server := httptestPingDaemon(t)
		_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:       os.Getpid(),
			Network:   daemon.NetworkTCP,
			Address:   net.JoinHostPort(server.Host, strconv.Itoa(server.Port)),
			Service:   daemonService,
			Version:   "v99.0.0",
			StartedAt: time.Now().Add(-2 * time.Minute),
			Metadata: map[string]string{
				runtimeHost:             server.Host,
				runtimePort:             strconv.Itoa(server.Port),
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: "99.0.0",
				runtimeCreateTime:       matchingProcessCreateTime(t),
			},
		})
		require.NoError(err, "write newer runtime record")

		cmd, stdout, stderr := lifecycleTestCommand(t)
		cmd.SetContext(t.Context())
		require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

		out := stdout.String()
		assert.Contains(out, "api:     99.0.0")
		assert.Contains(out, expectedRestartAdvice())
		assert.NotContains(out, execPath)
		assert.NotContains(out, os.Args[0])
		assert.NotContains(out, "not responding")
		assert.Empty(stderr.String())
	})

	t.Run("compatible daemon has no version mismatch advice", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		server := httptestPingDaemon(t)
		_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:       os.Getpid(),
			Network:   daemon.NetworkTCP,
			Address:   net.JoinHostPort(server.Host, strconv.Itoa(server.Port)),
			Service:   daemonService,
			Version:   Version,
			StartedAt: time.Now().Add(-2 * time.Minute),
			Metadata: map[string]string{
				runtimeHost:             server.Host,
				runtimePort:             strconv.Itoa(server.Port),
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: api.APISchemaVersion,
				runtimeCreateTime:       matchingProcessCreateTime(t),
			},
		})
		require.NoError(err, "write compatible runtime record")

		cmd, stdout, stderr := lifecycleTestCommand(t)
		cmd.SetContext(t.Context())
		require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

		out := stdout.String()
		assert.Contains(out, "msgvault running at http://"+net.JoinHostPort(server.Host, strconv.Itoa(server.Port)))
		assert.NotContains(out, "Another version")
		assert.NotContains(out, "daemon restart")
		assert.NotContains(out, "not responding")
		assert.Empty(stderr.String())
	})

	t.Run("unresponsive or transiently failing ping probes once and does not claim another version", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		dataDir := t.TempDir()
		pingHandler := daemon.NewPingHandler(daemon.PingHandlerOptions{
			Service: daemonService,
			Version: Version,
		})
		var pingCount atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
			if pingCount.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			pingHandler.ServeHTTP(w, r)
		})
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
		require.NoError(err, "split listener address")
		port, err := strconv.Atoi(portText)
		require.NoError(err, "parse listener port")

		_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
			PID:       os.Getpid(),
			Network:   daemon.NetworkTCP,
			Address:   net.JoinHostPort(host, portText),
			Service:   daemonService,
			Version:   Version,
			StartedAt: time.Now().Add(-2 * time.Minute),
			Metadata: map[string]string{
				runtimeHost:             host,
				runtimePort:             strconv.Itoa(port),
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: api.APISchemaVersion,
				runtimeCreateTime:       matchingProcessCreateTime(t),
			},
		})
		require.NoError(err, "write runtime record")

		cmd, stdout, stderr := lifecycleTestCommand(t)
		cmd.SetContext(t.Context())
		require.NoError(runServeStatus(cmd, dataDir), "runServeStatus")

		out := stdout.String()
		assert.Equal(int32(1), pingCount.Load(), "unresponsive daemon should be pinged only once")
		assert.Contains(out, fmt.Sprintf("msgvault process running (pid %d) but not responding to daemon ping.", os.Getpid()))
		assert.NotContains(out, "Another version")
		assert.Empty(stderr.String())
	})
}

func TestStopTargetRequiresProcessIdentityDespiteRespondingPing(t *testing.T) {
	require := require.New(t)

	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	t.Cleanup(server.Close)
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })

	rec := daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: server.Listener.Addr().String(),
		Service: daemonService,
		Metadata: map[string]string{
			runtimeCreateTime: "10000",
		},
	}

	info, err := probeDaemonRuntimeRecord(t.Context(), rec)
	require.NoError(err, "precondition: recorded endpoint responds to daemon ping")
	require.Equal(rec.PID, info.PID, "precondition: ping claims the recorded pid")
	require.False(stopTargetConfirmed(rec),
		"unauthenticated ping must not authorize signaling a reused PID")
}

func startBlockingDaemonStandIn(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := helperProcessCommand(t.Context(), "block")
	require.NoError(t, cmd.Start(), "start blocking daemon stand-in")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// Windows refuses a normal window that opens a daemon started from an
// administrator window, while its create time and liveness stay readable.
func TestDaemonStopWhenProcessOpenFails(t *testing.T) {
	require := require.New(t)
	dataDir := t.TempDir()
	lock, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "hold daemon ownership")
	t.Cleanup(func() { _ = lock.Close() })
	standIn := startBlockingDaemonStandIn(t)
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })
	previousFind, previousShutdown := findDaemonProcessForRun, requestDaemonShutdownForRun
	t.Cleanup(func() {
		findDaemonProcessForRun, requestDaemonShutdownForRun = previousFind, previousShutdown
	})
	openErr := os.ErrPermission
	findDaemonProcessForRun = func(int) (*os.Process, error) { return nil, openErr }
	shutdownAccepted := false
	requestDaemonShutdownForRun = func(daemon.RuntimeRecord) (bool, error) {
		if !shutdownAccepted {
			return false, nil
		}
		require.NoError(standIn.Process.Kill(), "daemon stand-in exits")
		_ = standIn.Wait()
		require.NoError(lock.Close(), "release daemon ownership")
		return true, nil
	}
	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:      standIn.Process.Pid,
		Network:  daemon.NetworkTCP,
		Address:  "127.0.0.1:1",
		Service:  daemonService,
		Metadata: map[string]string{runtimeCreateTime: "1000"},
	})
	require.NoError(err, "write runtime record")
	cmd, stdout, _ := lifecycleTestCommand(t)

	err = runServeStopWithAPIKey(cmd, dataDir, "")
	require.ErrorContains(err, "shutdown endpoint is unavailable")
	require.ErrorIs(err, os.ErrPermission)
	require.True(daemon.ProcessAlive(standIn.Process.Pid), "daemon keeps running")

	openErr = os.ErrInvalid
	require.ErrorIs(runServeStopWithAPIKey(cmd, dataDir, ""), os.ErrInvalid)

	openErr, shutdownAccepted = os.ErrPermission, true
	require.NoError(runServeStopWithAPIKey(cmd, dataDir, ""))
	assert.Contains(t, stdout.String(), "Stopped msgvault")
}

func TestStopDaemonRuntimeRecordRejectsUnprovedCreateTimeMismatch(t *testing.T) {
	for _, tt := range []struct {
		name           string
		identityStatus int
	}{
		{name: "not found", identityStatus: http.StatusNotFound},
		{name: "method not allowed", identityStatus: http.StatusMethodNotAllowed},
		{name: "invalid proof", identityStatus: http.StatusNoContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			standIn := startBlockingDaemonStandIn(t)
			stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })
			owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
			require.NoError(err, "acquire daemon ownership")
			t.Cleanup(func() { require.NoError(owner.Close(), "release daemon ownership") })

			var proofRequests atomic.Int32
			var shutdownRequests atomic.Int32
			var privateHeaderSent atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "" || r.Header.Get(api.DaemonShutdownTokenHeader) != "" {
					privateHeaderSent.Store(true)
				}
				switch r.URL.Path {
				case api.DaemonIdentityPath:
					proofRequests.Add(1)
					w.WriteHeader(tt.identityStatus)
				case api.DaemonShutdownPath:
					shutdownRequests.Add(1)
					w.WriteHeader(http.StatusAccepted)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(err, "split listener address")
			rec := daemon.RuntimeRecord{
				PID:     standIn.Process.Pid,
				Network: daemon.NetworkTCP,
				Address: net.JoinHostPort(host, portText),
				Service: daemonService,
				Metadata: map[string]string{
					runtimeHost:          host,
					runtimePort:          portText,
					runtimeCreateTime:    "10000",
					runtimeShutdownToken: "private-runtime-secret",
				},
			}

			err = stopDaemonRuntimeRecord(io.Discard, dataDir, rec, "configured-api-key", 10*time.Millisecond, testDiscardLogger())

			require.ErrorIs(err, errDaemonIdentityUnconfirmed, "unproved mismatch must be rejected")
			assert.Positive(proofRequests.Load(), "mismatched endpoint is challenged")
			assert.Zero(shutdownRequests.Load(), "unproved mismatch never reaches shutdown")
			assert.False(privateHeaderSent.Load(), "proof failure discloses no API key or shutdown token")
			assert.True(daemon.ProcessAlive(standIn.Process.Pid), "unproved mismatch is never signaled or killed")
		})
	}
}

func TestStopLiveDaemonsUsesAuthenticatedHTTPWhenCreateTimeUnknown(t *testing.T) {
	testStopLiveDaemonsUsesAuthenticatedHTTP(t, "", 0, false, true)
}

func TestStopLiveDaemonsUsesAuthenticatedHTTPWhenCreateTimeSkewed(t *testing.T) {
	testStopLiveDaemonsUsesAuthenticatedHTTP(t, "6000", 5_000, true, true)
}

func TestStopLiveDaemonsUsesAuthenticatedHTTPWhenCreateTimeMismatch(t *testing.T) {
	testStopLiveDaemonsUsesAuthenticatedHTTP(t, "10000", 1_000, true, true)
}

func TestStopLiveDaemonsUsesLegacyShutdownWhenCreateTimeUnknown(t *testing.T) {
	testStopLiveDaemonsUsesAuthenticatedHTTP(t, "", 0, false, false)
}

func TestStopLiveDaemonsUsesLegacyShutdownWhenCreateTimeSkewed(t *testing.T) {
	testStopLiveDaemonsUsesAuthenticatedHTTP(t, "6000", 5_000, true, false)
}

func TestDaemonStopUsesRuntimeTokenWhenServerAPIKeyFileIsUnavailable(t *testing.T) {
	testStopLiveDaemons(t, "", 0, false, true, true)
}

func testStopLiveDaemonsUsesAuthenticatedHTTP(
	t *testing.T,
	recordedCreateTime string,
	liveCreateTime int64,
	liveCreateTimeOK bool,
	identityEndpointSupported bool,
) {
	t.Helper()
	testStopLiveDaemons(t, recordedCreateTime, liveCreateTime, liveCreateTimeOK,
		identityEndpointSupported, false)
}

func testStopLiveDaemons(
	t *testing.T,
	recordedCreateTime string,
	liveCreateTime int64,
	liveCreateTimeOK bool,
	identityEndpointSupported bool,
	serverAPIKeyFileUnavailable bool,
) {
	t.Helper()
	clearServerKeyEnvironment(t)
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return liveCreateTime, liveCreateTimeOK })
	const runtimeSecret = "private-runtime-secret"

	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "acquire daemon ownership")
	var releaseOwner sync.Once
	t.Cleanup(func() { releaseOwner.Do(func() { _ = owner.Close() }) })

	shutdownTokens := make(chan string, 1)
	var apiKeySent atomic.Bool
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" {
			apiKeySent.Store(true)
		}
		switch r.URL.Path {
		case daemon.DefaultPingPath:
			ping.ServeHTTP(w, r)
		case api.DaemonIdentityPath:
			if !identityEndpointSupported {
				http.NotFound(w, r)
				return
			}
			proof, proofErr := daemonauth.Proof(runtimeSecret,
				r.Header.Get(api.DaemonIdentityChallengeHeader), os.Getpid())
			if proofErr != nil {
				http.Error(w, "invalid challenge", http.StatusBadRequest)
				return
			}
			w.Header().Set(api.DaemonIdentityProofHeader, proof)
			w.WriteHeader(http.StatusNoContent)
		case api.DaemonShutdownPath:
			shutdownTokens <- r.Header.Get(api.DaemonShutdownTokenHeader)
			w.WriteHeader(http.StatusAccepted)
			go func() {
				time.Sleep(25 * time.Millisecond) //nolint:kennlint // sleeptest: holds the OS ownership lock past the reply
				releaseOwner.Do(func() { _ = owner.Close() })
			}()
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")
	metadata := map[string]string{
		runtimeHost:          host,
		runtimePort:          portText,
		runtimeAPIVersion:    strconv.Itoa(daemonAPIVersion),
		runtimeShutdownToken: runtimeSecret,
	}
	if recordedCreateTime != "" {
		metadata[runtimeCreateTime] = recordedCreateTime
	}

	version := Version
	if !identityEndpointSupported {
		version = "0.18.0" // the last release without the identity endpoint
	}
	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:      os.Getpid(),
		Network:  daemon.NetworkTCP,
		Address:  net.JoinHostPort(host, portText),
		Service:  daemonService,
		Version:  version,
		Metadata: metadata,
	})
	require.NoError(err, "write runtime record")
	cmd, stdout, _ := lifecycleTestCommand(t)
	cfg := lifecycleTestConfig(dataDir)
	if serverAPIKeyFileUnavailable {
		cfg.Server.APIKeyFile = filepath.Join(dataDir, "missing-api-key")
	} else {
		cfg.Server.APIKey = "configured-api-key"
	}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	stop := newLifecycleCommand("stop", false)
	require.NoError(stop.RunE(cmd, nil), "stop daemon with indeterminate process identity")

	select {
	case got := <-shutdownTokens:
		assert.Equal(runtimeSecret, got, "authenticated shutdown token")
	default:
		assert.Fail("shutdown endpoint was not called")
	}
	ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
	require.NoError(ownershipErr, "probe daemon ownership after stop")
	assert.False(ownershipHeld, "stop waits for daemon ownership release")
	assert.Contains(stdout.String(), "Stopped msgvault", "stop confirmation")
	if !identityEndpointSupported {
		assert.False(apiKeySent.Load(), "legacy shutdown must not transmit the API key")
	}
}

func TestStopDaemonRuntimeRecordNeverSignalsProvedCreateTimeMismatchOnShutdownFailure(t *testing.T) {
	for _, tt := range []struct {
		name           string
		shutdownStatus int
		wantError      string
	}{
		{name: "shutdown error", shutdownStatus: http.StatusInternalServerError, wantError: "request daemon shutdown"},
		{name: "ownership timeout", shutdownStatus: http.StatusAccepted, wantError: "ownership lock still held"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			standIn := startBlockingDaemonStandIn(t)
			stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })
			owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
			require.NoError(err, "acquire daemon ownership")
			t.Cleanup(func() { require.NoError(owner.Close(), "release daemon ownership") })
			const runtimeSecret = "private-runtime-secret"

			var proofRequests atomic.Int32
			var shutdownRequests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case api.DaemonIdentityPath:
					proofRequests.Add(1)
					proof, proofErr := daemonauth.Proof(runtimeSecret,
						r.Header.Get(api.DaemonIdentityChallengeHeader), standIn.Process.Pid)
					if proofErr != nil {
						http.Error(w, "invalid challenge", http.StatusBadRequest)
						return
					}
					w.Header().Set(api.DaemonIdentityProofHeader, proof)
					w.WriteHeader(http.StatusNoContent)
				case api.DaemonShutdownPath:
					shutdownRequests.Add(1)
					assert.Equal(runtimeSecret, r.Header.Get(api.DaemonShutdownTokenHeader), "shutdown token")
					w.WriteHeader(tt.shutdownStatus)
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(err, "split listener address")
			rec := daemon.RuntimeRecord{
				PID:     standIn.Process.Pid,
				Network: daemon.NetworkTCP,
				Address: net.JoinHostPort(host, portText),
				Service: daemonService,
				Metadata: map[string]string{
					runtimeHost:          host,
					runtimePort:          portText,
					runtimeCreateTime:    "10000",
					runtimeShutdownToken: runtimeSecret,
				},
			}

			err = stopDaemonRuntimeRecord(io.Discard, dataDir, rec, "configured-api-key", 10*time.Millisecond, testDiscardLogger())

			require.Error(err, "failed authenticated shutdown remains an error")
			require.ErrorContains(err, tt.wantError)
			assert.Positive(proofRequests.Load(), "mismatched endpoint is challenged")
			assert.Equal(int32(1), shutdownRequests.Load(), "shutdown is attempted exactly once")
			assert.True(daemon.ProcessAlive(standIn.Process.Pid), "proved mismatch is never signaled or killed")
		})
	}
}

func TestRunServeRestartDoesNotLaunchOverInitializingIdentityMismatch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	dataDir := t.TempDir()
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "acquire daemon ownership")
	t.Cleanup(func() { require.NoError(owner.Close(), "release daemon ownership") })
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1_000, true })

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: "127.0.0.1:1",
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeCreateTime:   "10000",
			runtimeStartupPhase: "migrating archive schema",
		},
	})
	require.NoError(err, "write starting runtime record")

	started := false
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		started = true
		return nil, errors.New("unexpected background launch")
	})
	cmd, _, _ := lifecycleTestCommand(t)

	err = runServeRestart(cmd, lifecycleTestConfig(dataDir))

	require.Error(err, "restart must stop when daemon ownership is already held")
	require.ErrorContains(err, "daemon lock", "error explains the ownership conflict")
	assert.False(started, "restart must not launch a duplicate daemon")
}

// A daemon that msgvault starts by itself exits after its idle limit.
func TestRunServeAutomaticDaemonExitsWhenIdle(t *testing.T) {
	t.Setenv(serveBackgroundChildEnv, "1")
	t.Setenv(servePersistentChildEnv, "false")
	t.Setenv(daemonIdleTimeoutEnv, "1ms")
	c := lifecycleTestConfig(t.TempDir())
	testutil.WriteSQLiteTestArchive(t, c.DatabaseDSN())
	c.Server.APIPort = 0
	c.Vector.Enabled = false
	c.Analytics.Engine = config.AnalyticsEngineSQL
	ctx, cancel := context.WithCancel(t.Context())
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(testInvocationContext(ctx, c, invocationOptions{}))
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil); close(done) }()
	t.Cleanup(func() { cancel(); <-done })

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "an idle automatic daemon must exit")
	}
}

func TestRunServeStatusNoDaemonWritesOnlyStdout(t *testing.T) {
	for _, tc := range []struct {
		name      string
		logExists bool
	}{
		{"no log", false},
		{"log exists", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			want := "No msgvault daemon is running.\n"
			if tc.logExists {
				logPath := filepath.Join(dataDir, "serve.log")
				require.NoError(t, os.WriteFile(logPath, []byte("Error: open database\n"), 0o600))
				want += "Logs: " + logPath + "\n"
			}
			cmd, stdout, stderr := lifecycleTestCommand(t)

			require.NoError(t, runServeStatus(cmd, dataDir))

			assert.Equal(t, want, stdout.String())
			assert.Empty(t, stderr.String())
		})
	}
}

func TestRunServeStartReportsThisAttemptsStartupError(t *testing.T) {
	for _, tc := range []struct {
		mode, want string
	}{
		{"startup-error", "Last log: Error: start API server: listen tcp 127.0.0.1:8080: bind: address already in use\n"},
		{"startup-no-error-line", "Last log: applying database upgrade\n"},
		{"startup-silent", ""},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			// Set these here because the launcher replaces the command's own
			// environment with a copy of the test process's.
			t.Setenv("GO_WANT_HELPER_PROCESS", "1")
			t.Setenv("GO_HELPER_MODE", tc.mode)
			stubStartServeBackgroundProcess(t, startServeBackgroundProcess)
			oldCommand := newServeBackgroundCommandForRun
			newServeBackgroundCommandForRun = func(string, ...string) *exec.Cmd {
				return helperProcessCommand(t.Context(), tc.mode)
			}
			t.Cleanup(func() { newServeBackgroundCommandForRun = oldCommand })

			dataDir := t.TempDir()
			logPath := filepath.Join(dataDir, "serve.log")
			require.NoError(t, os.WriteFile(logPath, []byte("Error: an earlier attempt\n"), 0o600))
			cmd, _, _ := lifecycleTestCommand(t)

			err := runServeStart(cmd, lifecycleTestConfig(dataDir))

			require.EqualError(t, err, "server exited before becoming ready: exit status 7\n"+
				tc.want+"Logs: "+logPath)
		})
	}
}

func TestRunServeStatusReturnsRuntimeListError(t *testing.T) {
	assert := assert.New(t)

	dataDir := runtimeDataDirFile(t)
	cmd, stdout, stderr := lifecycleTestCommand(t)

	err := runServeStatus(cmd, dataDir)

	require.Error(t, err, "status should surface runtime-store failures")
	assert.Contains(err.Error(), "list daemon runtimes", "runtime list error")
	assert.Empty(stdout.String())
	assert.Empty(stderr.String())
}

func TestStopLiveDaemonsReturnsRuntimeListError(t *testing.T) {
	assert := assert.New(t)

	dataDir := runtimeDataDirFile(t)
	cmd, stdout, stderr := lifecycleTestCommand(t)

	err := stopLiveDaemons(cmd, dataDir, false)

	require.Error(t, err, "stop should surface runtime-store failures")
	assert.Contains(err.Error(), "list daemon runtimes", "runtime list error")
	assert.Empty(stdout.String())
	assert.Empty(stderr.String())
}

func TestWaitForBackgroundServeReadyReturnsRuntimeListError(t *testing.T) {
	assert := assert.New(t)

	dataDir := runtimeDataDirFile(t)

	rt, ready, err := waitForBackgroundServeReady(
		t.Context(),
		dataDir,
		nil,
		time.Second,
	)

	require.Error(t, err, "wait should surface runtime-store failures")
	assert.Contains(err.Error(), "list daemon runtimes", "runtime list error")
	assert.False(ready, "ready")
	assert.Nil(rt, "runtime")
}

func TestWaitForDaemonRuntimeCancelsDuringProbe(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	prevProbeTimeout := daemonProbeTimeout
	daemonProbeTimeout = 30 * time.Second
	t.Cleanup(func() { daemonProbeTimeout = prevProbeTimeout })

	dataDir := t.TempDir()
	block := make(chan struct{})
	probeCanceled := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	var cancelProbe sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		cancelProbe.Do(func() {
			cancel()
		})
		select {
		case <-r.Context().Done():
			select {
			case probeCanceled <- struct{}{}:
			default:
			}
		case <-block:
		}
	}))
	t.Cleanup(func() {
		close(block)
		cancel()
		server.Close()
	})
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(
		err, "split server address")

	port, err := strconv.Atoi(portText)
	require.NoError(
		err, "parse server port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             strconv.Itoa(port),
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime record")

	type waitResult struct {
		rt    *DaemonRuntime
		ready bool
		err   error
	}
	done := make(chan waitResult, 1)
	go func() {
		rt, ready, err := waitForDaemonRuntime(ctx, dataDir, 30*time.Second, daemonRuntimeReady, nil)
		done <- waitResult{rt: rt, ready: ready, err: err}
	}()

	var res waitResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		require.FailNow("waitForDaemonRuntime did not abort promptly on cancellation")
	}
	require.ErrorIs(res.err, context.Canceled, "wait error")
	assert.False(res.ready, "ready")
	assert.Nil(res.rt, "runtime")
	select {
	case <-probeCanceled:
	case <-time.After(5 * time.Second):
		require.FailNow("in-flight HTTP probe was not cancelled")
	}
}

func TestWaitForRecordedDaemonExitRemovesRecordWhenGone(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	recordPath := filepath.Join(t.TempDir(), "runtime.json")
	require.NoError(
		os.WriteFile(recordPath, []byte("runtime"), 0o600), "write runtime record")

	rec := daemon.RuntimeRecord{SourcePath: recordPath}
	calls := 0

	exited := waitForRecordedDaemonExit(
		rec,
		100*time.Millisecond,
		time.Millisecond,
		func(daemon.RuntimeRecord) bool {
			calls++
			return calls < 3
		},
	)
	require.True(exited, "wait should observe daemon exit")
	assert.Equal(3, calls, "poll count")
	assert.NoFileExists(recordPath, "runtime record")
}

func TestRecordedDaemonStillPresentTreatsToleranceSkewAsLive(t *testing.T) {
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 5_000, true })
	rec := daemon.RuntimeRecord{
		PID: os.Getpid(),
		Metadata: map[string]string{
			runtimeCreateTime: "6000",
		},
	}

	assert.True(t, recordedDaemonStillPresent(rec),
		"timestamp jitter must not make a signaled daemon look exited")
}

func TestRunServeStartAlreadyRunningWritesOnlyStdout(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             server.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	cmd, stdout, stderr := lifecycleTestCommand(t)
	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.BindAddr = "0.0.0.0"
	require.NoError(runServeStart(cmd, cfg))
	_, err = os.Stat(cfg.ServerKeyFilePath())
	require.ErrorIs(err, os.ErrNotExist, "reusing a daemon must not mint a replacement key")
	assert.Equal(
		"msgvault already running at http://"+net.JoinHostPort(server.Host, portText)+
			" (pid "+strconv.Itoa(os.Getpid())+")\n",
		stdout.String())
	assert.Empty(stderr.String())
}

func TestRunServeStartRecognizesLegacyDaemonWithIndeterminateCreateTime(t *testing.T) {
	tests := []struct {
		name               string
		recordedCreateTime string
		liveCreateTime     int64
		liveCreateTimeOK   bool
	}{
		{name: "unknown", liveCreateTimeOK: false},
		{name: "skewed", recordedCreateTime: "6000", liveCreateTime: 5_000, liveCreateTimeOK: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			dataDir := t.TempDir()
			stubProcessCreateTimeMillis(t, func(int) (int64, bool) {
				return tt.liveCreateTime, tt.liveCreateTimeOK
			})

			owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
			require.NoError(err, "acquire daemon ownership")
			t.Cleanup(func() { _ = owner.Close() })

			var apiKeySent atomic.Bool
			ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService,
				Version: Version,
			})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("X-Api-Key") != "" {
					apiKeySent.Store(true)
				}
				if r.URL.Path == daemon.DefaultPingPath {
					ping.ServeHTTP(w, r)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
			require.NoError(err, "split listener address")
			metadata := map[string]string{
				runtimeHost:             host,
				runtimePort:             portText,
				runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
				runtimeAPISchemaVersion: api.APISchemaVersion,
				runtimeShutdownToken:    "private-runtime-secret",
			}
			if tt.recordedCreateTime != "" {
				metadata[runtimeCreateTime] = tt.recordedCreateTime
			}
			_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
				PID:      os.Getpid(),
				Network:  daemon.NetworkTCP,
				Address:  net.JoinHostPort(host, portText),
				Service:  daemonService,
				Version:  Version,
				Metadata: metadata,
			})
			require.NoError(err, "write runtime record")
			stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
				require.FailNow("start must reuse the legacy daemon")
				return nil, errors.New("unreachable")
			})

			cmd, stdout, _ := lifecycleTestCommand(t)
			require.NoError(runServeStart(cmd, lifecycleTestConfig(dataDir)))
			assert.Contains(stdout.String(), "msgvault already running")
			assert.False(apiKeySent.Load(), "legacy discovery must not transmit the API key")
		})
	}
}

func TestRunServeStartDoesNotDowngradeNewerDaemon(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	withTestVersion(t, "v1.0.0")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: "v1.1.0",
		Metadata: map[string]string{
			runtimeHost:             server.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.Fail("older CLI must not stop a newer daemon")
		return nil
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("older CLI must not start over a newer daemon")
		return nil, errors.New("unreachable")
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStart(cmd, lifecycleTestConfig(dataDir)))
	assert.Equal(
		"msgvault already running at http://"+net.JoinHostPort(server.Host, portText)+
			" (pid "+strconv.Itoa(os.Getpid())+")\n",
		stdout.String())
	assert.Empty(stderr.String())
}

func TestDaemonUpgradeProgressGoesToStderr(t *testing.T) {
	clearServerKeyEnvironment(t)
	restoreStopWaitPacing(t, 0, time.Second)
	rec := daemon.RuntimeRecord{PID: os.Getpid(), Metadata: map[string]string{runtimeCreateTime: "1000"}}
	stubProcessCreateTimeMillis(t, func(int) (int64, bool) { return 1000, true })
	previousShutdown := requestDaemonShutdownForRun
	t.Cleanup(func() { requestDaemonShutdownForRun = previousShutdown })
	requestDaemonShutdownForRun = func(daemon.RuntimeRecord) (bool, error) {
		// Keep the daemon present through the quiet window, then simulate PID reuse.
		created := int64(1000)
		stubProcessCreateTimeMillis(t, func(int) (int64, bool) {
			current := created
			created = 100000
			return current, true
		})
		return true, nil
	}

	stdout, stderr := captureStdout(t), captureStderr(t)
	err := stopDaemonRuntimeForUpgradeImpl(*lifecycleTestConfig(t.TempDir()), daemonRuntimeFromRecord(rec), testDiscardLogger())
	out, diagnostics := stdout(), stderr()
	require.NoError(t, err)
	assert.Empty(t, out)
	assert.Contains(t, diagnostics, "Waiting up to")
}

func TestRunServeStartUpgradesOlderDaemon(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	withTestVersion(t, "v1.1.0")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: "v1.0.0",
		Metadata: map[string]string{
			runtimeHost:             server.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	var stoppedPID int
	stubStopDaemonRuntimeForUpgrade(t, func(_ config.Config, rt *DaemonRuntime, _ *slog.Logger) error {
		stoppedPID = rt.Record.PID
		return nil
	})
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     777,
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
			Record: daemon.RuntimeRecord{PID: 777},
			Host:   "127.0.0.1",
			Port:   9090,
		}, true, nil
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStart(cmd, lifecycleTestConfig(dataDir)))
	assert.Equal(os.Getpid(), stoppedPID, "stopped older daemon")
	assert.Equal(
		"msgvault running at http://127.0.0.1:9090 (pid 777)\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(stderr.String())
}

func TestRunServeStartIgnoresDisabledDaemonAutoStart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	withTestVersion(t, "v1.1.0")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: "v1.0.0",
		Metadata: map[string]string{
			runtimeHost:             server.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime")

	var stoppedPID int
	stubStopDaemonRuntimeForUpgrade(t, func(_ config.Config, rt *DaemonRuntime, _ *slog.Logger) error {
		stoppedPID = rt.Record.PID
		return nil
	})
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(_ *config.Config, opts backgroundServeStartOptions) (*backgroundServeProcess, error) {
		assert.True(opts.Persistent)
		return &backgroundServeProcess{
			PID:     777,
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
			Record: daemon.RuntimeRecord{PID: 777},
			Host:   "127.0.0.1",
			Port:   9090,
		}, true, nil
	})
	c := lifecycleTestConfig(dataDir)
	c.Server.DaemonAutoStart = new(false)
	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStart(cmd, c))
	assert.Equal(os.Getpid(), stoppedPID, "explicit start still stops an older daemon")
	assert.Equal(
		"msgvault running at http://127.0.0.1:9090 (pid 777)\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(stderr.String())
}

func TestRunServeStartHonorsNeverAutoRestartPolicy(t *testing.T) {
	testRunServeStartReportsRetainedDaemon(t, false, "v0.23.0", config.DaemonAutoRestartNever)
}

func TestRunServeStartReportsRetainedDaemonWhileLaunchLocked(t *testing.T) {
	testRunServeStartReportsRetainedDaemon(t, true, "v0.23.0", config.DaemonAutoRestartNewer)
}

func TestRunServeStartKeepsSameBaseSourceDaemon(t *testing.T) {
	testRunServeStartReportsRetainedDaemon(t, false, "v0.23.0-46-gdef", config.DaemonAutoRestartNewer)
}

func testRunServeStartReportsRetainedDaemon(t *testing.T, contended bool, daemonVersion, policy string) {
	t.Helper()
	assert := assert.New(t)
	require :=
		require.New(t)

	withTestVersion(t, "v0.23.0-45-gabc")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: daemonVersion,
		Metadata: map[string]string{
			runtimeIdleTimeout:      "20m0s",
			runtimeBackground:       "true",
			runtimePersistent:       "false",
			runtimeHost:             server.Host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.FailNow("retained daemon must not stop")
		return errors.New("unreachable")
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("retained daemon must not start")
		return nil, errors.New("unreachable")
	})
	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.DaemonAutoRestart = policy
	if contended {
		lock, ok := acquireBackgroundLaunchLock(dataDir)
		require.True(ok)
		t.Cleanup(func() { _ = lock.Unlock() })
	}
	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStart(cmd, cfg))
	assert.Equal(
		"msgvault already running at http://"+net.JoinHostPort(server.Host, portText)+
			" (pid "+strconv.Itoa(os.Getpid())+")\n  Exits after 20m idle (started automatically)\n",
		stdout.String())
	assert.Contains(stderr.String(), "to use this version")
	assert.Equal(1, strings.Count(stdout.String()+stderr.String(), daemonRestartCommand(cmd.Context())))
}

func TestRunServeStartUpgradesOlderIncompatibleDaemon(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	withTestVersion(t, "v1.1.0")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: "v1.0.0",
		Metadata: map[string]string{
			runtimeHost:       server.Host,
			runtimePort:       portText,
			runtimeAPIVersion: strconv.Itoa(daemonAPIVersion - 1),
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	var stoppedPID int
	stubStopDaemonRuntimeForUpgrade(t, func(_ config.Config, rt *DaemonRuntime, _ *slog.Logger) error {
		stoppedPID = rt.Record.PID
		return nil
	})
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     779,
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
			Record: daemon.RuntimeRecord{PID: 779},
			Host:   "127.0.0.1",
			Port:   9092,
		}, true, nil
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)
	require.NoError(runServeStart(cmd, lifecycleTestConfig(dataDir)))
	assert.Equal(os.Getpid(), stoppedPID, "stopped older incompatible daemon")
	assert.Equal(
		"msgvault running at http://127.0.0.1:9092 (pid 779)\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(stderr.String())
}

func TestRunServeStartRefusesNewerIncompatibleDaemon(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	withTestVersion(t, "v1.0.0")
	dataDir := t.TempDir()
	server := httptestPingDaemon(t)
	portText := strconv.Itoa(server.Port)
	_, err := daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(server.Host, portText),
		Service: daemonService,
		Version: "v1.1.0",
		Metadata: map[string]string{
			runtimeHost:       server.Host,
			runtimePort:       portText,
			runtimeAPIVersion: strconv.Itoa(daemonAPIVersion + 1),
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(
		err, "write runtime")

	stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
		require.FailNow("older CLI must not stop a newer incompatible daemon")
		return errors.New("unreachable")
	})
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		require.FailNow("older CLI must not start over a newer incompatible daemon")
		return nil, errors.New("unreachable")
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)

	err = runServeStart(cmd, lifecycleTestConfig(dataDir))
	require.Error(err, "newer incompatible daemon must be refused")
	assert.Contains(err.Error(), "incompatible daemon is already running")
	assert.Contains(err.Error(), "msgvault daemon stop")
	assert.Empty(stdout.String())
	assert.Empty(stderr.String())
}

func TestReportBackgroundLaunchInProgressUsesCanonicalCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd, stdout, _ := lifecycleTestCommand(t)
	cmd.SetContext(ctx)

	reportBackgroundLaunchInProgress(cmd, t.TempDir())

	assert.Equal(t, "msgvault daemon start is already in progress.\n", stdout.String())
}

func TestRunServeRestartStartsWhenNoDaemonIsRunning(t *testing.T) {
	dataDir := t.TempDir()
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(_ *config.Config, opts backgroundServeStartOptions) (*backgroundServeProcess, error) {
		assert.True(t, opts.Persistent, "a restarted daemon has no idle limit")
		return &backgroundServeProcess{
			PID:     778,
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
			Record: daemon.RuntimeRecord{PID: 778},
			Host:   "127.0.0.1",
			Port:   9091,
		}, true, nil
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)

	require.NoError(t, runServeRestart(cmd, lifecycleTestConfig(dataDir)))

	assert.Equal(t,
		"msgvault running at http://127.0.0.1:9091 (pid 778)\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(t, stderr.String())
}

func TestDaemonReplacementRejectsInvalidConfigBeforeStopping(t *testing.T) {
	for _, tt := range []struct {
		name        string
		bind        string
		agentAccess bool
		upgrade     bool
		wantError   string
	}{
		{"restart missing interface", "iface:msgvault-nonexistent-restart-interface", false, false, "resolve bind interface"},
		{"restart missing agent key", "127.0.0.1", true, false, "agent_access"},
		{"upgrade missing agent key", "127.0.0.1", true, true, "agent_access"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			dataDir := t.TempDir()
			standIn := startBlockingDaemonStandIn(t)
			created, ok := processCreateTimeMillis(standIn.Process.Pid)
			require.True(ok, "read stand-in process create time")
			record := daemon.RuntimeRecord{
				PID:     standIn.Process.Pid,
				Network: daemon.NetworkTCP,
				Address: net.JoinHostPort("127.0.0.1", "1"),
				Service: daemonService,
				Version: Version,
				Metadata: map[string]string{
					runtimeHost:             "127.0.0.1",
					runtimePort:             "1",
					runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
					runtimeAPISchemaVersion: api.APISchemaVersion,
					runtimeCreateTime:       strconv.FormatInt(created, 10),
					runtimeShutdownToken:    "stand-in-shutdown-token",
				},
			}
			_, err := daemonRuntimeStore(dataDir).Write(record)
			require.NoError(err, "write live daemon runtime")

			var shutdownRequests atomic.Int32
			previousShutdown := requestDaemonShutdownForRun
			requestDaemonShutdownForRun = func(daemon.RuntimeRecord) (bool, error) {
				shutdownRequests.Add(1)
				if err := standIn.Process.Kill(); err != nil {
					return false, err
				}
				_ = standIn.Wait()
				return true, nil
			}
			t.Cleanup(func() { requestDaemonShutdownForRun = previousShutdown })
			stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
				return nil, errors.New("invalid replacement must not be launched")
			})
			cfg := lifecycleTestConfig(dataDir)
			cfg.Server.BindAddr = tt.bind
			cfg.Server.AgentAccess = tt.agentAccess
			if tt.upgrade {
				err = stopDaemonRuntimeForUpgradeImpl(*cfg, daemonRuntimeFromRecord(record), slog.New(slog.DiscardHandler))
			} else {
				cmd, _, _ := lifecycleTestCommand(t)
				err = runServeRestart(cmd, cfg)
			}
			require.ErrorContains(err, tt.wantError)
			assert.Zero(shutdownRequests.Load(), "reject an invalid replacement before stopping the daemon")
			assert.True(daemon.ProcessAlive(standIn.Process.Pid), "the existing daemon must keep running")
		})
	}
}

func TestRunServeStartNotReadyPrintsWebUIURLForFixedPort(t *testing.T) {
	dataDir := t.TempDir()
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     777,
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
		return nil, false, nil
	})
	cmd, stdout, stderr := lifecycleTestCommand(t)

	require.NoError(t, runServeStart(cmd, lifecycleTestConfig(dataDir)))

	assert.Equal(t,
		"msgvault starting in background (pid 777)\n"+
			"Web UI: http://127.0.0.1:8080\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(t, stderr.String())
}

func TestRunServeStartNotReadyPointsAtStatusForAutoPort(t *testing.T) {
	dataDir := t.TempDir()
	waitCh := make(chan error)
	stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
		return &backgroundServeProcess{
			PID:     776,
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
		return nil, false, nil
	})
	cfg := lifecycleTestConfig(dataDir)
	cfg.Server.APIPort = 0
	cmd, stdout, stderr := lifecycleTestCommand(t)

	require.NoError(t, runServeStart(cmd, cfg))

	assert.Equal(t,
		"msgvault starting in background (pid 776)\n"+
			"Web UI: run `msgvault daemon status` for the URL once ready\n"+
			"Logs: /tmp/msgvault-serve.log\n",
		stdout.String())
	assert.Empty(t, stderr.String())
}

func TestStopBackgroundServeStartupTerminatesProcess(t *testing.T) {
	cmd := helperProcessCommand(t.Context(), "block")
	require.NoError(t, cmd.Start(), "start blocking helper")
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	proc := &backgroundServeProcess{
		PID:     cmd.Process.Pid,
		Process: cmd.Process,
		Wait:    waitCh,
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	err := stopBackgroundServeStartup(proc, 2*time.Second)

	require.NoError(t, err)
}

type recordingBackgroundProcessTree struct {
	terminateCalls atomic.Int32
	closeCalls     atomic.Int32
	terminate      func() error
}

func (t *recordingBackgroundProcessTree) Attach(*os.Process) error {
	return nil
}

func (t *recordingBackgroundProcessTree) Terminate() error {
	t.terminateCalls.Add(1)
	return t.terminate()
}

func (t *recordingBackgroundProcessTree) Close() error {
	t.closeCalls.Add(1)
	return nil
}

func TestStartServeBackgroundProcessSetsLifetimeAndTransfersOwnership(t *testing.T) {
	for _, persistent := range []bool{false, true} {
		t.Run(strconv.FormatBool(persistent), func(t *testing.T) { testBackgroundProcessLifetimeEnvironment(t, persistent) })
	}
}

func testBackgroundProcessLifetimeEnvironment(t *testing.T, persistent bool) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("GO_HELPER_MODE", "block")
	t.Setenv(servePersistentChildEnv, strconv.FormatBool(!persistent))
	tree := &recordingBackgroundProcessTree{terminate: func() error { return nil }}
	oldCommand := newServeBackgroundCommandForRun
	oldConfigure := configureServeBackgroundCommandForRun
	newServeBackgroundCommandForRun = func(string, ...string) *exec.Cmd {
		return helperProcessCommand(t.Context(), "block")
	}
	configureServeBackgroundCommandForRun = func(cmd *exec.Cmd) (backgroundServeCommandConfig, error) {
		assert.Contains(cmd.Environ(), servePersistentChildEnv+"="+strconv.FormatBool(persistent))
		return backgroundServeCommandConfig{ProcessTree: tree}, nil
	}
	t.Cleanup(func() {
		newServeBackgroundCommandForRun = oldCommand
		configureServeBackgroundCommandForRun = oldConfigure
	})

	proc, err := startServeBackgroundProcess(
		lifecycleTestConfig(t.TempDir()),
		backgroundServeStartOptions{ExecutablePath: os.Args[0], Persistent: persistent},
	)
	require.NoError(err)
	t.Cleanup(func() {
		_ = proc.Process.Kill()
		select {
		case <-proc.Wait:
		case <-time.After(2 * time.Second):
		}
		_ = proc.releaseProcessTree()
	})

	assert.Zero(tree.closeCalls.Load(), "successful startup must transfer process-tree ownership")
	require.NoError(proc.releaseProcessTree())
	assert.Equal(int32(1), tree.closeCalls.Load(), "owner releases process-tree handle")
}

func TestStopBackgroundServeStartupTerminatesProcessTree(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	cmd := helperProcessCommand(t.Context(), "block")
	require.NoError(cmd.Start(), "start blocking helper")
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	tree := &recordingBackgroundProcessTree{terminate: cmd.Process.Kill}
	proc := &backgroundServeProcess{
		PID:         cmd.Process.Pid,
		Process:     cmd.Process,
		ProcessTree: tree,
		Wait:        waitCh,
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	require.NoError(stopBackgroundServeStartup(proc, 2*time.Second))
	assert.Equal(int32(1), tree.terminateCalls.Load(), "terminate process tree")
	assert.Equal(int32(1), tree.closeCalls.Load(), "close process tree handle")
}

func TestRequestDaemonShutdownUsesRuntimeToken(t *testing.T) {
	assert := assert.New(t)
	require :=
		require.New(t)

	var gotToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(api.DaemonShutdownPath, r.URL.Path, "path")
		assert.Equal(http.MethodPost, r.Method, "method")
		gotToken = r.Header.Get(api.DaemonShutdownTokenHeader)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(
		err, "split listener address")

	requested, err := requestDaemonShutdown(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeShutdownToken:    proveTestDaemon(t, server, os.Getpid()),
		},
	})
	require.NoError(
		err, "request shutdown")

	assert.True(requested, "shutdown requested")
	assert.Equal(testDaemonSecret, gotToken, "shutdown token")
}

func TestNewDaemonIdleTrackerDisabled(t *testing.T) {
	for _, tt := range []struct {
		name       string
		background string
		override   string
		persistent string
	}{
		{name: "foreground"},
		{name: "persistent child", background: "1", persistent: "true", override: "2s"},
		{name: "environment override", background: "1", override: "0s"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(serveBackgroundChildEnv, tt.background)
			t.Setenv(daemonIdleTimeoutEnv, tt.override)
			t.Setenv(servePersistentChildEnv, tt.persistent)
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Server.DaemonIdleTimeout = time.Second

			assert.Nil(t, newDaemonIdleTracker(cfg, nil, testDiscardLogger()))
		})
	}
}

func TestNewDaemonIdleTrackerUsesServerConfigTimeout(t *testing.T) {
	t.Setenv(serveBackgroundChildEnv, "1")
	t.Setenv(servePersistentChildEnv, "false")
	t.Setenv(daemonIdleTimeoutEnv, "")
	synctest.Test(t, func(t *testing.T) {
		cfg := lifecycleTestConfig(t.TempDir())
		cfg.Server.DaemonIdleTimeout = 20 * time.Millisecond
		fired := make(chan struct{})

		tracker := newDaemonIdleTracker(cfg, func() { close(fired) }, testDiscardLogger())
		require.NotNil(t, tracker)

		started := time.Now()
		go tracker.Run(t.Context())

		<-fired
		assert.Equal(t, cfg.Server.DaemonIdleTimeout, time.Since(started))
	})
}

func TestAutomaticDaemonReuseLifetime(t *testing.T) {
	savedResolver := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return "/tmp/msgvault", nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = savedResolver })
	for _, tc := range []struct {
		timeout, persistent, lifetime string
	}{
		{timeout: "2s", persistent: "false", lifetime: "  Exits after 2s idle (started automatically)"},
		{timeout: "0s", persistent: "false", lifetime: "  Stays running (started automatically)"},
		{timeout: "0s", persistent: "true", lifetime: "  Stays running until msgvault daemon stop"},
		{},
	} {
		t.Run(fmt.Sprintf("timeout=%s/persistent=%s", tc.timeout, tc.persistent), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			stubStopDaemonRuntimeForUpgrade(t, func(config.Config, *DaemonRuntime, *slog.Logger) error {
				require.FailNow("reuse must preserve the running daemon")
				return errors.New("unreachable")
			})
			stubStartServeBackgroundProcess(t, func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error) {
				require.FailNow("reuse must preserve the running daemon")
				return nil, errors.New("unreachable")
			})
			c := lifecycleTestConfig(t.TempDir())
			server := httptestPingDaemon(t)
			rec := daemon.RuntimeRecord{PID: os.Getpid(), Service: daemonService, Version: Version, Network: daemon.NetworkTCP, Address: net.JoinHostPort(server.Host, strconv.Itoa(server.Port)), Metadata: map[string]string{
				runtimeAPIVersion: strconv.Itoa(daemonAPIVersion), runtimeAPISchemaVersion: api.APISchemaVersion, runtimeCreateTime: matchingProcessCreateTime(t),
				runtimeBackground: "true", runtimePersistent: tc.persistent, runtimeIdleTimeout: tc.timeout,
			}}
			if tc.timeout == "" {
				delete(rec.Metadata, runtimePersistent)
				delete(rec.Metadata, runtimeIdleTimeout)
			}
			path, err := daemonRuntimeStore(c.Data.DataDir).Write(rec)
			require.NoError(err)
			before, err := os.ReadFile(path)
			require.NoError(err)
			cmd, stdout, stderr := lifecycleTestCommand(t)
			cmd.SetContext(testInvocationContext(t.Context(), c, invocationOptions{cfgFile: "/tmp/settings.toml", homeDir: "/tmp/messages"}))
			require.NoError(runServeStart(cmd, c))
			after, err := os.ReadFile(path)
			require.NoError(err)
			assert.Equal(before, after, "reuse preserves the runtime and its lifetime")
			assert.Contains(stdout.String(), "msgvault already running at http://"+rec.Address+" (pid "+strconv.Itoa(rec.PID)+")\n")
			if tc.lifetime != "" {
				assert.Contains(stdout.String(), tc.lifetime+"\n")
			}
			if tc.persistent != "true" {
				assert.Contains(stdout.String(), "keep it running until stopped.")
				for _, selection := range []string{"/tmp/msgvault", "/tmp/settings.toml", "/tmp/messages"} {
					assert.Contains(stdout.String(), selection, "restart advice preserves executable and archive selection")
				}
			} else {
				assert.NotContains(stdout.String(), "restart")
			}
			assert.Empty(stderr.String())
		})
	}
}

func TestServeStatusLifetime(t *testing.T) {
	for _, tc := range []struct{ persistent, background, timeout, want string }{
		{"true", "true", "0s", "  Stays running until msgvault daemon stop"},
		{"false", "true", "20m0s", "  Exits after 20m idle (started automatically)"},
		{"false", "true", "0s", "  Stays running (started automatically)"},
		{"", "", "0s", "  Stays running until msgvault daemon stop"},
		{"", "", "", ""},
	} {
		metadata := map[string]string{}
		for key, value := range map[string]string{runtimePersistent: tc.persistent, runtimeBackground: tc.background, runtimeIdleTimeout: tc.timeout} {
			if value != "" {
				metadata[key] = value
			}
		}
		rt := &DaemonRuntime{Host: "127.0.0.1", Port: 8123, Record: daemon.RuntimeRecord{PID: 123, Metadata: metadata}}
		want := []string{"msgvault running at http://127.0.0.1:8123"}
		if tc.want != "" {
			want = append(want, tc.want)
		}
		want = append(want, "  pid:     123")
		assert.Equal(t, want, serveStatusLines(rt))
	}
}

func TestDaemonLifetimeMetadata(t *testing.T) {
	for _, tc := range []struct{ persistent, timeout, wantTimeout string }{{"false", "2s", "2s"}, {"true", "2s", "0s"}} {
		t.Run("persistent="+tc.persistent+"/timeout="+tc.timeout, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			t.Setenv(serveBackgroundChildEnv, "1")
			t.Setenv(servePersistentChildEnv, tc.persistent)
			t.Setenv(daemonIdleTimeoutEnv, tc.timeout)
			owner, err := claimServeOwnership(t.Context(), lifecycleTestConfig(t.TempDir()), 8123, Version)
			require.NoError(err)
			t.Cleanup(func() { assert.NoError(owner.Close()) })
			assert.Equal(tc.wantTimeout, owner.record.Metadata[runtimeIdleTimeout])
		})
	}
}

func lifecycleTestCommand(t *testing.T) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	cmd := &cobra.Command{Use: "test"}
	cmd.SetContext(t.Context())
	stdout := &bytes.Buffer{}
	stderr := &bytes.Buffer{}
	cmd.SetOut(stdout)
	cmd.SetErr(stderr)
	return cmd, stdout, stderr
}

func clearServerKeyEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{"MSGVAULT_API_KEY", "MSGVAULT_API_KEY_FILE", "MSGVAULT_API_KEY_ENV"} {
		value, _ := os.LookupEnv(name)
		t.Setenv(name, value)
		require.NoError(t, os.Unsetenv(name), "clear %s", name)
	}
}

func runtimeDataDirFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data-file")
	require.NoError(t, os.WriteFile(path, []byte("not a directory"), 0o600), "write data dir file")
	return path
}

func withTestVersion(t *testing.T, version string) {
	t.Helper()
	old := Version
	Version = version
	t.Cleanup(func() { Version = old })
}

func stubStopDaemonRuntimeForUpgrade(
	t *testing.T,
	fn func(config.Config, *DaemonRuntime, *slog.Logger) error,
) {
	t.Helper()
	old := stopDaemonRuntimeForUpgrade
	stopDaemonRuntimeForUpgrade = fn
	t.Cleanup(func() { stopDaemonRuntimeForUpgrade = old })
}

func stubStartServeBackgroundProcess(
	t *testing.T,
	fn func(*config.Config, backgroundServeStartOptions) (*backgroundServeProcess, error),
) {
	t.Helper()
	old := startServeBackgroundProcessForRun
	startServeBackgroundProcessForRun = fn
	t.Cleanup(func() { startServeBackgroundProcessForRun = old })
}

func stubWaitForBackgroundServeReady(
	t *testing.T,
	fn func(context.Context, string, <-chan error, time.Duration) (*DaemonRuntime, bool, error),
) {
	t.Helper()
	old := waitForBackgroundServeReadyForRun
	waitForBackgroundServeReadyForRun = fn
	t.Cleanup(func() { waitForBackgroundServeReadyForRun = old })
}

type lifecyclePingServer struct {
	Host string
	Port int
}

func httptestPingDaemon(t *testing.T) lifecyclePingServer {
	t.Helper()
	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err, "split ping listener address")
	port, err := strconv.Atoi(portText)
	require.NoError(t, err, "parse ping listener port")
	return lifecyclePingServer{Host: host, Port: port}
}

func lifecycleTestConfig(dataDir string) *config.Config {
	return &config.Config{
		HomeDir: dataDir,
		Data: config.DataConfig{
			DataDir: dataDir,
		},
		Server: config.ServerConfig{
			BindAddr: "127.0.0.1",
			APIPort:  8080,
		},
		Analytics: config.AnalyticsConfig{
			Engine:         config.AnalyticsEngineAuto,
			AutoBuildCache: true,
		},
	}
}

func restoreStopWaitPacing(t *testing.T, quiet, interval time.Duration) {
	t.Helper()
	oldQuiet, oldInterval := serveStopQuietWindow, serveStopProgressInterval
	serveStopQuietWindow, serveStopProgressInterval = quiet, interval
	t.Cleanup(func() {
		serveStopQuietWindow, serveStopProgressInterval = oldQuiet, oldInterval
	})
}

func TestDescribeDaemonStopWaitWithOperation(t *testing.T) {
	assert := assert.New(t)
	startedAt := time.Now().Add(-14 * time.Minute)

	out := describeDaemonStopWait(4242, &api.OperationHealth{
		Busy:      true,
		Label:     "background embedding work",
		StartedAt: &startedAt,
	}, 31*time.Minute)

	assert.Contains(out, "pid 4242")
	assert.Contains(out, "background embedding work")
	assert.Contains(out, "running for 14m")
	assert.Contains(out, "31m0s")
	assert.Contains(out, "Ctrl+C")
}

func TestDescribeDaemonStopWaitWithoutOperation(t *testing.T) {
	assert := assert.New(t)

	out := describeDaemonStopWait(4242, nil, 31*time.Minute)

	assert.NotContains(out, "finishing")
	assert.Contains(out, "Waiting up to 31m0s")
	assert.Contains(out, "pid 4242")
}

func TestDescribeDaemonStopWaitWithGenericBusyOperation(t *testing.T) {
	assert := assert.New(t)

	out := describeDaemonStopWait(4242, &api.OperationHealth{Busy: true}, 31*time.Minute)

	assert.Contains(out, "pid 4242")
	assert.Contains(out, "finishing an archive operation")
	assert.Contains(out, "Waiting up to 31m0s")
}

func TestWaitForDaemonExitWithProgressExplainsLongStops(t *testing.T) {
	restoreStopWaitPacing(t, 10*time.Millisecond, 20*time.Millisecond)
	out := &bytes.Buffer{}
	startedAt := time.Now().Add(-time.Minute)
	op := &api.OperationHealth{
		Busy:      true,
		Label:     "background embedding work",
		StartedAt: &startedAt,
	}

	exited := waitForDaemonExitWithProgress(out, daemon.RuntimeRecord{PID: 4242}, op,
		5*time.Second, time.Millisecond,
		func(daemon.RuntimeRecord) bool {
			return !strings.Contains(out.String(), "Still waiting")
		})

	require.True(t, exited, "wait must observe daemon exit")
	assert.Contains(t, out.String(), "background embedding work")
	assert.Contains(t, out.String(), "Still waiting")
}

func TestWaitForDaemonExitWithProgressGivesUpAtGrace(t *testing.T) {
	restoreStopWaitPacing(t, 5*time.Millisecond, 10*time.Millisecond)
	out := &bytes.Buffer{}

	exited := waitForDaemonExitWithProgress(out, daemon.RuntimeRecord{PID: 4242}, nil,
		50*time.Millisecond, time.Millisecond,
		func(daemon.RuntimeRecord) bool { return true })

	assert.False(t, exited, "wait must give up at the grace deadline")
	assert.Contains(t, out.String(), "Waiting up to")
}

func TestWaitForDaemonExitWithProgressQuietOnFastExit(t *testing.T) {
	restoreStopWaitPacing(t, 50*time.Millisecond, 100*time.Millisecond)
	out := &bytes.Buffer{}

	exited := waitForDaemonExitWithProgress(out, daemon.RuntimeRecord{PID: 4242}, nil,
		time.Second, time.Millisecond,
		func(daemon.RuntimeRecord) bool { return false })

	require.True(t, exited, "wait must observe daemon exit")
	assert.Empty(t, out.String(), "fast exits must stay quiet")
}
