package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.uber.org/fx"
)

// A component that asks for a type nothing provides fails here with
// "missing type", before any daemon tries to start with it.
func TestServeGraphProvidesEveryDependency(t *testing.T) {
	var exit *serveExit
	require.NoError(t, fx.ValidateApp(
		fx.NopLogger,
		fx.Supply(serveFlags{}, &serveLifetime{}),
		serveComponents,
		fx.Populate(&exit),
	))
}

func TestRunServeRunsNoWorkerWhenTheAPICannotStart(t *testing.T) {
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIPort = freeTCPPort(t)
	cfg.Analytics.Engine = config.AnalyticsEngineSQL

	listenFailure := errors.New("injected listener failure")
	oldStart := startServeAPIServer
	startServeAPIServer = func(*api.Server, net.Listener) error { return listenFailure }
	t.Cleanup(func() { startServeAPIServer = oldStart })

	// Vector init is a background worker in every configuration.
	var workerRan atomic.Bool
	oldVector := newServeVectorInit
	newServeVectorInit = func(context.Context, *store.Store, string, scheduler.WorkTracker, *api.Server, *scheduler.Scheduler, ...visual.StreamOpener) *vectorInitHandle {
		return &vectorInitHandle{done: make(chan struct{}), work: func() { workerRan.Store(true) }}
	}
	t.Cleanup(func() { newServeVectorInit = oldVector })

	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	err := runServe(cmd, nil)

	require.ErrorIs(t, err, listenFailure)
	assert.False(t, workerRan.Load(), "a background worker ran on a daemon that never served")
	held, lockErr := daemonOwnerLockHeld(cfg.Data.DataDir)
	require.NoError(t, lockErr)
	assert.False(t, held, "the failed daemon kept the archive")
}

// startServeForTest runs the daemon on a temporary archive and returns once
// it serves. stop asks it to stop; done carries what the serve command
// returned.
func startServeForTest(t *testing.T, cfg *config.Config) (stop context.CancelFunc, done <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	result := make(chan error, 1)
	go func() { result <- runServe(cmd, nil) }()
	waitForServeHealth(t, cfg.Server.APIPort, result)
	return cancel, result
}

func serveStopped(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "the daemon did not stop")
		return nil
	}
}

func serveTestConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIPort = freeTCPPort(t)
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	return cfg
}

// Before the stop deadline was one deadline, a read still running ten
// seconds into a stop made the daemon exit with an error and leave the
// archive database open.
func TestRunServeStopEndsAReadStillRunningAfterTheGracePeriod(t *testing.T) {
	cfg := serveTestConfig(t)
	oldGrace := serveReadGrace
	serveReadGrace = time.Millisecond
	t.Cleanup(func() { serveReadGrace = oldGrace })
	reading := make(chan struct{})
	engine := &querytest.MockEngine{GetMessageFunc: func(ctx context.Context, _ int64) (*query.MessageDetail, error) {
		close(reading)
		<-ctx.Done() // a read that only stops on cancellation
		return nil, ctx.Err()
	}}
	oldPrepare := prepareServeAnalyticsEngine
	prepareServeAnalyticsEngine = func(context.Context, *config.Config, *store.Store, startupCacheBuildIntent) (query.Engine, string, startupCacheBuildOutcome, bool, error) {
		return engine, api.AnalyticsModeSQL, startupCacheBuildOutcomeNone, false, nil
	}
	t.Cleanup(func() { prepareServeAnalyticsEngine = oldPrepare })
	stop, done := startServeForTest(t, cfg)

	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
			fmt.Sprintf("http://127.0.0.1:%d/api/v1/messages/1", cfg.Server.APIPort), nil)
		if err != nil {
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-reading:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "the read never reached the engine")
	}
	stop()

	require.NoError(t, serveStopped(t, done))
	held, err := daemonOwnerLockHeld(cfg.Data.DataDir)
	require.NoError(t, err)
	assert.False(t, held, "the stopped daemon kept the archive")
}

func TestRunServeStopLetsAnArchiveOperationFinish(t *testing.T) {
	cfg := serveTestConfig(t)
	oldGrace := serveReadGrace
	serveReadGrace = time.Millisecond
	t.Cleanup(func() { serveReadGrace = oldGrace })
	// A read that only ends when the grace period for reads has passed.
	reading, readEnded := make(chan struct{}), make(chan struct{})
	engine := &querytest.MockEngine{GetMessageFunc: func(ctx context.Context, _ int64) (*query.MessageDetail, error) {
		close(reading)
		<-ctx.Done()
		close(readEnded)
		return nil, ctx.Err()
	}}
	oldPrepare := prepareServeAnalyticsEngine
	prepareServeAnalyticsEngine = func(context.Context, *config.Config, *store.Store, startupCacheBuildIntent) (query.Engine, string, startupCacheBuildOutcome, bool, error) {
		return engine, api.AnalyticsModeSQL, startupCacheBuildOutcomeNone, false, nil
	}
	t.Cleanup(func() { prepareServeAnalyticsEngine = oldPrepare })
	stop, done := startServeForTest(t, cfg)
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.APIPort)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+"/api/v1/messages/1", nil)
		if err != nil {
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-reading:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "the read never reached the engine")
	}

	// The request holds the operation gate while the daemon reads its body.
	body, send := io.Pipe()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+"/api/v1/saved-views", body)
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	status := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			status <- 0
			return
		}
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	require.Eventually(t, func() bool {
		health := fetchDaemonHealth(t.Context(), baseURL)
		return health != nil && health.Operation != nil && health.Operation.Label == "msgvault saved-views"
	}, serveLifecycleTestTimeout, 10*time.Millisecond, "the request never took the operation gate")

	stop()
	// The operation outlasts the grace period that ends reads.
	select {
	case <-readEnded:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "the grace period for reads never ended")
	}
	_, err = send.Write([]byte(`{"name":"kept","canonical_state":{"query":"invoice","search_mode":"full_text","presentation":"table"},"schema_version":1}`))
	require.NoError(t, err)
	require.NoError(t, send.Close())

	assert.Equal(t, http.StatusCreated, <-status, "the stop ended an archive operation its caller was waiting on")
	require.NoError(t, serveStopped(t, done))
}

func TestRunServeNamesWhatIsStillRunningAtTheStopDeadline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the daemon keeps the archive open, which blocks removing the test directory")
	}
	cfg := serveTestConfig(t)
	oldTimeout := serveStopTimeout
	serveStopTimeout = 200 * time.Millisecond
	t.Cleanup(func() { serveStopTimeout = oldTimeout })
	running, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	oldVector := newServeVectorInit
	newServeVectorInit = func(context.Context, *store.Store, string, scheduler.WorkTracker, *api.Server, *scheduler.Scheduler, ...visual.StreamOpener) *vectorInitHandle {
		// A worker that ignores cancellation.
		return &vectorInitHandle{done: make(chan struct{}), work: func() {
			close(running)
			<-release
		}}
	}
	t.Cleanup(func() { newServeVectorInit = oldVector })
	stop, done := startServeForTest(t, cfg)
	select {
	case <-running:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow(t, "the worker never started")
	}

	stop()
	err := serveStopped(t, done)

	require.ErrorContains(t, err, "vector-init")
	held, lockErr := daemonOwnerLockHeld(cfg.Data.DataDir)
	require.NoError(t, lockErr)
	assert.True(t, held, "the daemon released the archive while a worker could still be using it")
}

// backgroundTask reads one background task from the daemon's health report.
// It is the zero value when the daemon lists no task by that name.
func backgroundTask(t *testing.T, cfg *config.Config, name string) api.BackgroundTaskHealth {
	t.Helper()
	health := fetchDaemonHealth(t.Context(), fmt.Sprintf("http://127.0.0.1:%d", cfg.Server.APIPort))
	if health == nil {
		return api.BackgroundTaskHealth{}
	}
	for _, task := range health.Background {
		if task.Name == name {
			return task
		}
	}
	return api.BackgroundTaskHealth{}
}

func TestRunServeReportsAWorkerThatWaitsForTheArchiveUpgrade(t *testing.T) {
	cfg := serveTestConfig(t)
	finishUpgrade := make(chan struct{})
	oldSchema := prepareServeSchema
	prepareServeSchema = func(ctx context.Context, s *store.Store) (func(context.Context) error, error) {
		if _, err := oldSchema(ctx, s); err != nil {
			return nil, err
		}
		return func(ctx context.Context) error {
			select {
			case <-finishUpgrade:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}, nil
	}
	t.Cleanup(func() { prepareServeSchema = oldSchema })
	oldVector := newServeVectorInit
	newServeVectorInit = func(context.Context, *store.Store, string, scheduler.WorkTracker, *api.Server, *scheduler.Scheduler, ...visual.StreamOpener) *vectorInitHandle {
		return &vectorInitHandle{done: make(chan struct{}), work: func() {}}
	}
	t.Cleanup(func() { newServeVectorInit = oldVector })
	stop, done := startServeForTest(t, cfg)

	// The daemon answers while the upgrade runs.
	require.Eventually(t, func() bool {
		return backgroundTask(t, cfg, "archive-upgrade").State == api.BackgroundTaskRunning
	}, serveLifecycleTestTimeout, 10*time.Millisecond, "the archive upgrade never ran")
	waiting := backgroundTask(t, cfg, "vector-init")
	assert.Equal(t, api.BackgroundTaskPending, waiting.State)
	assert.Equal(t, "waiting for the archive upgrade", waiting.Reason)
	assert.Nil(t, waiting.StartedAt)
	status := &cobra.Command{Use: "status"}
	var report bytes.Buffer
	status.SetOut(&report)
	status.SetContext(t.Context())
	require.NoError(t, runServeStatus(status, cfg.Data.DataDir))
	assert.Contains(t, report.String(), "  pending: vector-init (waiting for the archive upgrade)\n")

	close(finishUpgrade)
	require.Eventually(t, func() bool {
		return backgroundTask(t, cfg, "vector-init").State == api.BackgroundTaskCompleted
	}, serveLifecycleTestTimeout, 10*time.Millisecond, "the worker did not run once the upgrade finished")
	stop()
	require.NoError(t, serveStopped(t, done))
}

func TestRunServeStopsWithTheFailureOfAWorkerThatPanics(t *testing.T) {
	cfg := serveTestConfig(t)
	oldVector := newServeVectorInit
	newServeVectorInit = func(context.Context, *store.Store, string, scheduler.WorkTracker, *api.Server, *scheduler.Scheduler, ...visual.StreamOpener) *vectorInitHandle {
		return &vectorInitHandle{done: make(chan struct{}), work: func() { panic("index is corrupt") }}
	}
	t.Cleanup(func() { newServeVectorInit = oldVector })
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()

	err := serveStopped(t, done)

	require.ErrorContains(t, err, "worker vector-init: panic: index is corrupt")
	held, lockErr := daemonOwnerLockHeld(cfg.Data.DataDir)
	require.NoError(t, lockErr)
	assert.False(t, held, "the stopped daemon kept the archive")
}

func TestRunServeReleasesTheArchiveWhenTheAPICannotStartDuringAnArchiveUpgrade(t *testing.T) {
	cfg := serveTestConfig(t)
	oldTimeout := serveStopTimeout
	serveStopTimeout = 200 * time.Millisecond
	t.Cleanup(func() { serveStopTimeout = oldTimeout })
	listenFailure := errors.New("injected listener failure")
	oldStart := startServeAPIServer
	startServeAPIServer = func(*api.Server, net.Listener) error { return listenFailure }
	t.Cleanup(func() { startServeAPIServer = oldStart })
	oldSchema := prepareServeSchema
	prepareServeSchema = func(ctx context.Context, s *store.Store) (func(context.Context) error, error) {
		if _, err := oldSchema(ctx, s); err != nil {
			return nil, err
		}
		return func(context.Context) error { return nil }, nil
	}
	t.Cleanup(func() { prepareServeSchema = oldSchema })
	cmd := &cobra.Command{Use: serveCmd.Use}
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))

	err := runServe(cmd, nil)

	require.ErrorIs(t, err, listenFailure)
	held, lockErr := daemonOwnerLockHeld(cfg.Data.DataDir)
	require.NoError(t, lockErr)
	assert.False(t, held, "the failed daemon kept the archive")
}
