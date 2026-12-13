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
		name, executable, version, model string
		downloadBytes                    int64
		wantStops                        int
		oldEndpoint, wantError           bool
	}{
		{name: "old server after installation", executable: "installed", version: "1", model: embedlocal.Granite30MModel, wantStops: 1},
		{name: "old server before installation", version: "1", model: embedlocal.Granite30MModel},
		{name: "current server", executable: "installed", version: embedlocal.Version, model: embedlocal.Granite30MModel},
		{name: "newer server", executable: "installed", version: "999", model: embedlocal.Granite30MModel},
		{name: "unknown server", executable: "installed", version: "future", model: embedlocal.Granite30MModel},
		{name: "Nomic keeps old server", version: "1", model: "nomic-embed-text", oldEndpoint: true},
		{name: "versioned Nomic keeps old server", version: "1", model: "nomic-embed-text:v1.5", oldEndpoint: true},
		{name: "incomplete upgrade", executable: "old-server", version: "1", model: "nomic-embed-text", downloadBytes: 1, wantError: true},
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
			inspectLocalEmbeddingInstallation = func(context.Context, embedlocal.Options) (embedlocal.Status, error) {
				return embedlocal.Status{DownloadBytes: tc.downloadBytes}, nil
			}
			stops := 0
			stopLocalEmbeddingServer = func(_ context.Context, _ string, pid int) error {
				assert.Equal(t, os.Getpid(), pid)
				stops++
				return nil
			}
			localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:1/v1", nil }
			endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: dir, Executable: tc.executable, Model: tc.model, SkipOllama: true})
			if tc.wantError {
				require.ErrorContains(t, err, "upgrade is incomplete")
			} else {
				require.NoError(t, err)
				want := "http://127.0.0.1:1/v1"
				if tc.oldEndpoint {
					want = server.URL + "/v1"
				}
				assert.Equal(t, want, endpoint)
			}
			assert.Equal(t, tc.wantStops, stops)
		})
	}
}

func TestStopLocalEmbeddingServerRefusesWhenNoServerMatches(t *testing.T) {
	err := stopLocalEmbeddingServerInDir(t.Context(), t.TempDir(), 42)
	require.ErrorContains(t, err, "changed")
}
