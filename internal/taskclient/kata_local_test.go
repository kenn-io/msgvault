//go:build !windows

package taskclient

import (
	"crypto/sha256"
	"encoding/json"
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
			projects := []any{}
			if created {
				projects = append(projects, map[string]any{"id": 1, "uid": "p", "name": "msgvault", "active": true})
			}
			writeTestJSON(t, w, map[string]any{"projects": projects})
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
