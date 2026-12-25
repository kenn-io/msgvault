package cmd

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/daemonauth"
)

const testDaemonSecret = "test-daemon-runtime-secret"

// proveTestDaemon lets a fake daemon prove its identity like a real one with the
// process ID in its runtime record. The record needs the returned secret as
// runtimeShutdownToken.
func proveTestDaemon(t *testing.T, server *httptest.Server, pid int) string {
	t.Helper()
	server.Config.Handler = proofWithSecret(server.Config.Handler, testDaemonSecret, pid)
	return testDaemonSecret
}

func proofWithSecret(next http.Handler, secret string, pid int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api.DaemonIdentityPath {
			next.ServeHTTP(w, r)
			return
		}
		proof, err := daemonauth.Proof(secret, r.Header.Get(api.DaemonIdentityChallengeHeader), pid)
		if err != nil {
			http.Error(w, "invalid challenge", http.StatusBadRequest)
			return
		}
		w.Header().Set(api.DaemonIdentityProofHeader, proof)
		w.WriteHeader(http.StatusNoContent)
	})
}

func TestLocalDaemonClientSendsNothingPrivateToAnotherProcess(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	const key = "owner-key"
	var served atomic.Int32
	daemonHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(key, r.Header.Get("X-Api-Key"))
		served.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"total_messages":7}`)
	})
	first := httptest.NewServer(daemonHandler)
	t.Cleanup(first.Close)
	address := first.Listener.Addr().String()
	listenAgain := func(handler http.Handler) *httptest.Server {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
		require.NoError(err)
		server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}} //nolint:gosec // A local test server.
		server.Start()
		t.Cleanup(server.Close)
		return server
	}

	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIKey = key
	client, err := newLocalDaemonClient(t.Context(), cfg, daemonRuntimeForHTTPServer(t, first, daemonAPIKeyFingerprint(key)))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.GetStats()
	require.NoError(err)

	// The daemon stops, and another user's process takes the port.
	first.Close()
	var requests atomic.Int32
	other := listenAgain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(api.DaemonIdentityPath, r.URL.Path)
		assert.Empty(r.Header.Get("X-Api-Key"))
		assert.Empty(r.Header.Get(apiprotocol.DaemonRuntimeTokenHeader))
		w.WriteHeader(http.StatusNoContent)
	}))
	_, err = client.GetStats()
	require.ErrorIs(err, errDaemonConnectionUnproved)
	assert.Positive(requests.Load())

	// The daemon comes back on the same port with a new secret.
	other.Close()
	restarted := listenAgain(daemonHandler)
	record := daemonRuntimeForHTTPServer(t, restarted, daemonAPIKeyFingerprint(key)).Record
	record.Metadata[runtimeShutdownToken] = "secret-after-restart"
	restarted.Config.Handler = proofWithSecret(daemonHandler, "secret-after-restart", os.Getpid())
	_, err = daemonRuntimeStore(cfg.Data.DataDir).Write(record)
	require.NoError(err)
	_, err = client.GetStats()
	require.NoError(err)
	assert.EqualValues(2, served.Load())
}

// A command can end while a connection to the daemon is still being dialed, so
// proving one must not re-create a data directory that has since been removed.
func TestLocalDaemonConnectionLeavesRemovedDataDirAlone(t *testing.T) {
	require := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"total_messages":7}`)
	}))
	t.Cleanup(server.Close)
	cfg := lifecycleTestConfig(filepath.Join(t.TempDir(), "data"))
	client, err := newLocalDaemonClient(t.Context(), cfg, daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint("")))
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })

	_, err = client.GetStats()

	require.NoError(err)
	assert.NoDirExists(t, cfg.Data.DataDir)
}

func TestOldDaemonTokenDoesNotProveIdentity(t *testing.T) {
	var private atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "" {
			private.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	}))
	t.Cleanup(server.Close)
	runtime := daemonRuntimeForHTTPServer(t, server, daemonAPIKeyFingerprint("owner-key"))
	runtime.Record.Version = "0.18.1"
	fetchDaemonOperation(runtime.Record, "owner-key")
	assert.Zero(t, private.Load(), "the token was sent without a proof before, so it proves nothing")
}
