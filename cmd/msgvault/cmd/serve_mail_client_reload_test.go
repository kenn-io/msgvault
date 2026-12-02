package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestDaemonOAuthManagerCacheLoadsSavedClient(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "custom.toml")
	require.NoError(t, os.WriteFile(configPath, nil, 0600))
	cfg, err := config.Load(configPath, home)
	require.NoError(t, err)
	state := testInvocationWithConfig(cfg)
	state.liveMailClients = true
	cached := oauthManagerCache(state)
	secretPath := filepath.Join(home, "client.json")
	require.NoError(t, os.WriteFile(secretPath, []byte(`{"installed":{"client_id":"new-google","client_secret":"secret","auth_uri":"https://example.com/auth","token_uri":"https://example.com/token","redirect_uris":["http://localhost"]}}`), 0600))
	require.NoError(t, os.WriteFile(configPath, []byte("[oauth]\nclient_secrets = '"+secretPath+"'\n"), 0600))
	_, err = cached(t.Context(), "")
	require.NoError(t, err)
}
