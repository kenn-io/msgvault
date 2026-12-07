package cmd

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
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
		fx.Supply(serveFlags{}, &serveLifetime{}, &serveRun{}),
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
