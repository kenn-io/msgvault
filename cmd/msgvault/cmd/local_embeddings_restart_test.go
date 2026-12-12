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
			oldStop, oldEndpoint := stopLocalEmbeddingServer, localEmbeddingEndpoint
			t.Cleanup(func() { stopLocalEmbeddingServer, localEmbeddingEndpoint = oldStop, oldEndpoint })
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

func TestStopLocalEmbeddingServerRefusesWhenNoServerMatches(t *testing.T) {
	err := stopLocalEmbeddingServerInDir(t.Context(), t.TempDir(), 42)
	require.ErrorContains(t, err, "changed")
}
