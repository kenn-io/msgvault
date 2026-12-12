package cmd

import (
	"context"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

func TestLocalEmbeddingEndpointRestarting(t *testing.T) {
	for _, tc := range []struct {
		name, executable, version string
		wantStops                 int
	}{
		{"old server after installation", "installed", "1", 1},
		{"old server before installation", "", "1", 0},
		{"current server", "installed", embedlocal.Version, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: tc.version}))
			t.Cleanup(server.Close)
			ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.NoError(t, err)
			_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, tc.version, ep))
			require.NoError(t, err)
			oldStop, oldEndpoint, oldInspect := stopLocalEmbeddingServer, localEmbeddingEndpoint, inspectLocalEmbeddingInstallation
			t.Cleanup(func() {
				stopLocalEmbeddingServer, localEmbeddingEndpoint, inspectLocalEmbeddingInstallation = oldStop, oldEndpoint, oldInspect
			})
			inspectLocalEmbeddingInstallation = func(context.Context, embedlocal.Options) (embedlocal.Status, error) { return embedlocal.Status{}, nil }
			stops := 0
			stopLocalEmbeddingServer = func(_ context.Context, _ string, pid int) error {
				assert.Equal(t, os.Getpid(), pid)
				stops++
				return nil
			}
			localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:1/v1", nil }
			endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: dir, Executable: tc.executable})
			require.NoError(t, err)
			assert.Equal(t, "http://127.0.0.1:1/v1", endpoint)
			assert.Equal(t, tc.wantStops, stops)
		})
	}
}

func TestOldLocalEmbeddingServerRemainsAvailable(t *testing.T) {
	dir := t.TempDir()
	server := httptest.NewServer(daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: "1"}))
	t.Cleanup(server.Close)
	ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, "1", ep))
	require.NoError(t, err)
	endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: dir, Model: "nomic-embed-text", SkipOllama: true})
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/v1", endpoint)

	oldInspect := inspectLocalEmbeddingInstallation
	t.Cleanup(func() { inspectLocalEmbeddingInstallation = oldInspect })
	inspectLocalEmbeddingInstallation = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
		return embedlocal.Status{DownloadBytes: 1}, nil
	}
	_, err = localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: dir, Model: "nomic-embed-text", Executable: "old-server"})
	require.ErrorContains(t, err, "upgrade is incomplete")
}

func TestStopLocalEmbeddingServerRefusesWhenNoServerMatches(t *testing.T) {
	err := stopLocalEmbeddingServerInDir(t.Context(), t.TempDir(), 42)
	require.ErrorContains(t, err, "changed")
}
