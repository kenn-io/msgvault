package cmd

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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

func TestScheduledIMAPUsesSavedMicrosoftClient(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "custom.toml")
	require.NoError(t, os.WriteFile(configPath, nil, 0600))
	cfg, err := config.Load(configPath, home)
	require.NoError(t, err)
	state := testInvocationWithConfig(cfg)
	state.liveMailClients = true
	require.NoError(t, os.WriteFile(configPath, []byte("[microsoft]\nclient_id = 'saved-client'\n"), 0600))
	src := &store.Source{SourceType: "imap", Identifier: "imaps://reader%40example.com@outlook.office365.com:993", SyncConfig: sql.NullString{String: `{"host":"outlook.office365.com","port":993,"tls":true,"username":"reader@example.com","auth_method":"xoauth2"}`, Valid: true}}
	_, err = runScheduledIMAPSync(withInvocation(t.Context(), state), src, testutil.NewTestStore(t), state)
	require.ErrorContains(t, err, "load Microsoft token")
	assert.Empty(t, state.cfg.Microsoft.ClientID)
}
