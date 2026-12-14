//go:build !windows

package taskclient

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

func TestLocalKataDiscoveryAndProject(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.Chmod(home, 0700))
	t.Setenv("KATA_HOME", home)
	t.Setenv("KATA_DSN", "")
	t.Setenv("KATA_DB", "")
	hash := sha256.Sum256([]byte(filepath.Join(home, "kata.db")))
	dir := filepath.Join(home, "runtime", fmt.Sprintf("%x", hash[:6]))
	_, err := DiscoverLocalKata(t.Context())
	require.ErrorIs(t, err, ErrUnreachable)
	_, err = os.Stat(dir)
	assert.True(t, os.IsNotExist(err))

	listener, err := net.Listen("unix", filepath.Join(home, "kata.sock"))
	require.NoError(t, err)
	require.NoError(t, os.Chmod(listener.Addr().String(), 0600))
	created := false
	posts := 0
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/ping":
			writeTestJSON(t, w, map[string]any{"ok": true, "service": "kata", "pid": os.Getpid()})
		case "/api/v1/health":
			writeTestJSON(t, w, map[string]any{"api_schema_version": "0.21.0"})
		case "/api/v1/projects":
			if r.Method == http.MethodPost {
				posts++
				var body struct {
					Name  string `json:"name"`
					Actor string `json:"actor"`
				}
				require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
				assert.Equal(t, "msgvault", body.Name)
				assert.Equal(t, "msgvault", body.Actor)
				created = true
				writeTestJSON(t, w, map[string]any{})
				return
			}
			http.NotFound(w, r)
		case "/api/v1/projects/resolve":
			assert.Equal(t, http.MethodPost, r.Method)
			var body struct {
				Name string `json:"name"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			if !created || body.Name != "msgvault" {
				http.NotFound(w, r)
				return
			}
			writeTestJSON(t, w, map[string]any{"project": map[string]any{"id": 1, "uid": "p", "name": "msgvault", "active": true}})
		default:
			http.NotFound(w, r)
		}
	}))
	require.NoError(t, server.Listener.Close())
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	store := daemon.RuntimeStore{Dir: dir}
	record := daemon.NewRuntimeRecord("kata", "", daemon.Endpoint{Network: "unix", Address: listener.Addr().String()})
	recordPath, err := store.Write(record)
	require.NoError(t, err)

	_, err = ConnectKata(t.Context(), IntegrationConfig{Enabled: true, DefaultProject: "todos"})
	require.ErrorIs(t, err, ErrWrongProject)
	assert.Zero(t, posts)
	_, err = ConnectKata(t.Context(), IntegrationConfig{Enabled: true, Endpoint: "unix://" + listener.Addr().String(), DefaultProject: "msgvault"})
	require.ErrorIs(t, err, ErrWrongProject)
	assert.Zero(t, posts)
	_, err = ConnectKata(t.Context(), IntegrationConfig{Enabled: true, DefaultProject: "msgvault"})
	require.NoError(t, err)
	assert.Equal(t, 1, posts)
	require.NoError(t, os.Remove(recordPath))
	record.PID = 99999999
	_, err = store.Write(record)
	require.NoError(t, err)
	_, err = DiscoverLocalKata(t.Context())
	require.ErrorIs(t, err, ErrUnreachable)
}

func TestLocalKataTCPCreateRaceAndStatus(t *testing.T) {
	for _, tc := range []struct {
		name         string
		created      bool
		createStatus int
		healthStatus int
		wantErr      error
	}{
		{name: "create succeeds", created: true, createStatus: http.StatusCreated},
		{name: "concurrent create after server error", created: true, createStatus: http.StatusInternalServerError},
		{name: "server error and project missing", createStatus: http.StatusInternalServerError, wantErr: ErrUnreachable},
		{name: "health server error", healthStatus: http.StatusInternalServerError, wantErr: ErrUnreachable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("KATA_HOME", home)
			t.Setenv("KATA_DSN", "")
			t.Setenv("KATA_DB", "")
			attempted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/ping":
					writeTestJSON(t, w, map[string]any{"ok": true, "service": "kata", "pid": os.Getpid()})
				case "/api/v1/health":
					if tc.healthStatus != 0 {
						w.WriteHeader(tc.healthStatus)
						return
					}
					writeTestJSON(t, w, map[string]any{"api_schema_version": "0.21.0"})
				case "/api/v1/projects/resolve":
					if !attempted || !tc.created {
						http.NotFound(w, r)
						return
					}
					writeTestJSON(t, w, map[string]any{"project": map[string]any{"id": 1, "name": "msgvault", "active": true}})
				case "/api/v1/projects":
					attempted = true
					w.WriteHeader(tc.createStatus)
					if tc.createStatus == http.StatusCreated {
						writeTestJSON(t, w, map[string]any{})
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			hash := sha256.Sum256([]byte(filepath.Join(home, "kata.db")))
			store := daemon.RuntimeStore{Dir: filepath.Join(home, "runtime", fmt.Sprintf("%x", hash[:6]))}
			record := daemon.NewRuntimeRecord("kata", "", daemon.Endpoint{Network: "tcp", Address: server.Listener.Addr().String()})
			_, err := store.Write(record)
			require.NoError(t, err)
			cfg := IntegrationConfig{Enabled: true, DefaultProject: "msgvault"}
			_, err = ConnectKata(t.Context(), IntegrationConfig{Enabled: true, Endpoint: server.URL, DefaultProject: "msgvault"})
			require.ErrorIs(t, err, ErrAuthenticationRequired)
			client, err := ConnectKata(t.Context(), cfg)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				var statusErr *httpStatusError
				require.True(t, errors.As(err, &statusErr))
				assert.Equal(t, http.StatusInternalServerError, statusErr.statusCode)
				assert.NotContains(t, EvaluateKata(t.Context(), cfg).Message, "No Kata is running on this computer")
			} else {
				require.NoError(t, err)
				assert.Equal(t, EndpointLoopbackHTTP, client.transport.EndpointKind())
				assert.False(t, client.transport.HasAuthentication())
			}
		})
	}
}

func TestLocalKataDatabaseSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KATA_HOME", home)
	defaultDB := filepath.Join(home, "kata.db")
	configuredDB := filepath.Join(home, "configured.db")
	legacyDB := filepath.Join(home, "legacy.db")
	envDB := filepath.Join(home, "env.db")
	servers := make(map[string]string)
	for _, db := range []string{defaultDB, configuredDB, legacyDB, envDB} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeTestJSON(t, w, map[string]any{"ok": true, "service": "kata", "pid": os.Getpid()})
		}))
		t.Cleanup(server.Close)
		hash := sha256.Sum256([]byte(db))
		store := daemon.RuntimeStore{Dir: filepath.Join(home, "runtime", fmt.Sprintf("%x", hash[:6]))}
		_, err := store.Write(daemon.NewRuntimeRecord("kata", "", daemon.Endpoint{Network: "tcp", Address: server.Listener.Addr().String()}))
		require.NoError(t, err)
		servers[db] = server.URL
	}
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("[storage]\ndsn = %q\n", " sqlite://"+configuredDB+" ")), 0600))
	for _, tc := range []struct {
		name, dsn, legacy, want string
	}{
		{"config overrides default", "", "", configuredDB},
		{"legacy overrides config", "", " sqlite://" + legacyDB + " ", legacyDB},
		{"dsn overrides legacy and config", " sqlite://" + envDB + " ", legacyDB, envDB},
		{"postgres does not fall back", "postgres://localhost/kata", "", ""},
		{"unknown scheme does not fall back", "mysql://localhost/kata", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KATA_DSN", tc.dsn)
			t.Setenv("KATA_DB", tc.legacy)
			endpoint, err := DiscoverLocalKata(t.Context())
			if tc.want == "" {
				require.ErrorIs(t, err, ErrUnreachable)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, servers[tc.want], endpoint)
		})
	}
}
