package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
)

func TestRuntimeRemoteEnvironmentUsesSelectedFile(t *testing.T) { //nolint:paralleltest // process environment
	assert := assert.New(t)
	require := require.New(t)
	keyFile := filepath.Join(t.TempDir(), "remote-key")
	require.NoError(fileutil.SecureWriteFile(keyFile, []byte("remote-file-key\n"), 0o600))
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("remote-file-key", r.Header.Get("X-Api-Key"))
		assert.NoError(json.NewEncoder(w).Encode(map[string]any{"status": "ok", "api_schema_version": api.APISchemaVersion}))
	}))
	t.Cleanup(daemon.Close)
	t.Setenv("MSGVAULT_REMOTE_URL", daemon.URL)
	t.Setenv("MSGVAULT_REMOTE_API_KEY_FILE", keyFile)
	t.Setenv("MSGVAULT_REMOTE_ALLOW_INSECURE", "true")
	t.Setenv("MSGVAULT_API_KEY_FILE", filepath.Join(t.TempDir(), "unused-missing-server-key"))
	cfg, err := config.Load("", t.TempDir())
	require.NoError(err)
	ctx := withStoreResolverConfig(t, cfg)
	client, info, err := OpenHTTPStore(ctx)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(client.Close()) })
	assert.Equal(HTTPStoreConfiguredRemote, info.Kind)
	assert.Equal(daemon.URL, info.URL)
	_, err = client.Health(ctx)
	require.NoError(err)
}

func TestRuntimeLocalIgnoresUnusedRemoteSecret(t *testing.T) { //nolint:paralleltest // process environment and invocation options
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("MSGVAULT_REMOTE_URL", "https://archive.example.test")
	t.Setenv("MSGVAULT_REMOTE_API_KEY_FILE", filepath.Join(t.TempDir(), "unused-missing-remote-key"))
	cfg, err := config.Load("", t.TempDir())
	require.NoError(err)
	disabled := false
	cfg.Server.DaemonAutoStart = &disabled
	ctx := withStoreResolverConfig(t, cfg)
	invocationFromContext(ctx).options.useLocal = true
	_, _, err = OpenHTTPStore(ctx)
	require.Error(err)
	assert.NotContains(err.Error(), "remote API key")
	assert.NotContains(err.Error(), "credential file")
}
