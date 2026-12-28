package cmd

import (
	"context"
	"net/http"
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
		wantStops                        int
		oldEndpoint                      bool
	}{
		{name: "old server after installation", executable: "installed", version: "1", model: "nomic-embed-text", wantStops: 1},
		{name: "old server before installation", version: "1", model: embedlocal.Granite30MModel},
		{name: "current server", executable: "installed", version: embedlocal.Version, model: embedlocal.Granite30MModel},
		{name: "newer server", executable: "installed", version: "999", model: embedlocal.Granite30MModel},
		{name: "unknown server", executable: "installed", version: "future", model: embedlocal.Granite30MModel},
		{name: "Nomic keeps old server", version: "1", model: "nomic-embed-text", oldEndpoint: true},
		{name: "versioned Nomic keeps old server", version: "1", model: "nomic-embed-text:v1.5", oldEndpoint: true},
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
			t.Cleanup(func() {
				stopLocalEmbeddingServer, localEmbeddingEndpoint = oldStop, oldEndpoint
			})
			stops := 0
			stopLocalEmbeddingServer = func(_ context.Context, _ string, pid int) error {
				assert.Equal(t, os.Getpid(), pid)
				stops++
				return nil
			}
			localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:1/v1", nil }
			endpoint, err := localEmbeddingEndpointRestarting(t.Context(), embedlocal.Options{DataDir: dir, Executable: tc.executable, Model: tc.model, SkipOllama: true})
			require.NoError(t, err)
			want := "http://127.0.0.1:1/v1"
			if tc.oldEndpoint {
				want = server.URL + "/v1"
			}
			assert.Equal(t, want, endpoint)
			assert.Equal(t, tc.wantStops, stops)
		})
	}
}

func TestLocalVisualEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		wantStops int
	}{
		{name: "server cannot read the photo model", status: http.StatusFailedDependency, wantStops: 1},
		{name: "server has the photo model", status: http.StatusOK},
		{name: "server is failing", status: http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: embedlocal.Service, Version: embedlocal.Version}))
			mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.NoError(t, err)
			_, err = (daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}).Write(daemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, ep))
			require.NoError(t, err)
			oldStop, oldEndpoint := stopLocalEmbeddingServer, localEmbeddingEndpoint
			t.Cleanup(func() {
				stopLocalEmbeddingServer, localEmbeddingEndpoint = oldStop, oldEndpoint
			})
			stops := 0
			stopLocalEmbeddingServer = func(context.Context, string, int) error {
				stops++
				return nil
			}
			localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) {
				if stops > 0 {
					return "http://127.0.0.1:1/v1", nil
				}
				return server.URL + "/v1", nil
			}
			endpoint, err := localVisualEndpoint(t.Context(), server.Client(), embedlocal.Options{DataDir: dir, Executable: "installed", SkipOllama: true})
			require.NoError(t, err)
			want := server.URL + "/v1"
			if tc.wantStops > 0 {
				want = "http://127.0.0.1:1/v1"
			}
			assert.Equal(t, want, endpoint)
			assert.Equal(t, tc.wantStops, stops)
		})
	}
}
