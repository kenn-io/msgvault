package cmd

import (
	"bytes"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
)

func TestUnpackAttachmentsReportsRepairStats(t *testing.T) {
	var out bytes.Buffer
	writeUnpackAttachmentsStats(&out, packstore.UnpackStats{MappingsPruned: 2})

	require.Contains(t, out.String(), "Pruned 2 stale packed blob mapping(s).")
}

// TestRefuseUnpackWithLiveDaemon pins the unpack preflight: unlike the SQLite
// write lock (which acquireDirectSQLiteWriteLock skips for PostgreSQL DSNs),
// this guard rejects unpack on every backend while any responding daemon owns
// the archive — including one whose API version is incompatible with this
// client, since it holds pack files open all the same.
func TestRefuseUnpackWithLiveDaemon(t *testing.T) {
	require := require.New(t)
	dataDir := t.TempDir()

	require.NoError(refuseUnpackWithLiveDaemon(dataDir),
		"no daemon: unpack preflight passes")

	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "v-test",
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err, "split listener address")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: "v-test",
		Metadata: map[string]string{
			runtimeHost: host,
			runtimePort: portText,
			// An API version this client considers incompatible: the daemon
			// still holds pack files open, so it must be refused all the same.
			runtimeAPIVersion: strconv.Itoa(daemonAPIVersion + 1),
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(err, "write runtime record")
	require.Nil(findDaemonRuntime(t.Context(), dataDir),
		"precondition: the daemon reads as incompatible to this client")

	err = refuseUnpackWithLiveDaemon(dataDir)
	require.ErrorContains(err, "msgvault daemon stop",
		"live daemon (even incompatible) must be refused with actionable guidance")
}

func TestRunUnpackAttachmentsLocalRejectsConfiguredRemote(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})

	dataDir := t.TempDir()
	cfg = &config.Config{
		Data:   config.DataConfig{DataDir: dataDir},
		Remote: config.RemoteConfig{URL: "https://vault.example.com"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)

	err := runUnpackAttachmentsLocal(cmd)
	require.ErrorContains(err, "local-only")
	require.ErrorContains(err, "archive host")
	_, statErr := os.Stat(cfg.DatabaseDSN())
	require.ErrorIs(statErr, os.ErrNotExist,
		"remote refusal must happen before initializing a local archive")
	_, statErr = os.Stat(cliarchive.DaemonOwnerLockPath(dataDir))
	require.ErrorIs(statErr, os.ErrNotExist,
		"remote refusal must happen before claiming local daemon ownership")
}

func TestRunUnpackAttachmentsLocalHoldsDaemonLeaseBeforePostgresStoreOpen(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	savedHook := unpackAttachmentsAfterDaemonLock
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		unpackAttachmentsAfterDaemonLock = savedHook
	})

	dataDir := t.TempDir()
	cfg = &config.Config{Data: config.DataConfig{
		DataDir:     dataDir,
		DatabaseURL: "postgres://user:pass@example.com:5432/msgvault",
	}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false
	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "v-test",
	}))
	t.Cleanup(server.Close)
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(err)
	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID: os.Getpid(), Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText), Service: daemonService, Version: "v-test",
		Metadata: map[string]string{
			runtimeHost:       host,
			runtimePort:       portText,
			runtimeCreateTime: matchingProcessCreateTime(t),
		},
	})
	require.NoError(err)

	claimed := make(chan struct{})
	release := make(chan struct{})
	unpackAttachmentsAfterDaemonLock = func() {
		close(claimed)
		<-release
	}
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)
	errCh := make(chan error, 1)
	go func() { errCh <- runUnpackAttachmentsLocal(cmd) }()
	<-claimed

	contender, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	assert.Nil(t, contender)
	require.ErrorAs(err, &cliarchive.DaemonOwnerLockHeldError{},
		"simulated daemon startup must lose while unpack owns daemon.lock")
	close(release)
	require.ErrorContains(<-errCh, "msgvault daemon stop",
		"runtime ping remains defense in depth after ownership is claimed")

	contender, err = cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err, "unpack must release daemon.lock on return")
	require.NoError(contender.Close())
}

func TestRunUnpackAttachmentsLocalReportsHeldDaemonLease(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	t.Cleanup(func() {
		cfg = savedCfg
		useLocal = savedUseLocal
	})
	dataDir := t.TempDir()
	cfg = &config.Config{Data: config.DataConfig{
		DataDir:     dataDir,
		DatabaseURL: "postgres://user:pass@example.com:5432/msgvault",
	}}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = false
	owner, err := cliarchive.TryAcquireDaemonOwnerLock(dataDir)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(owner.Close()) })
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetOut(io.Discard)

	err = runUnpackAttachmentsLocal(cmd)
	require.Error(err)
	require.ErrorAs(err, &cliarchive.DaemonOwnerLockHeldError{})
	require.ErrorContains(err, "msgvault daemon stop")
}
