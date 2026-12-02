package cmd

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestDaemonReadersUseSavedMailClients(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "custom.toml")
	require.NoError(t, os.WriteFile(configPath, []byte("[microsoft]\ntenant_id = 'startup-tenant'\n"), 0600))
	cfg, err := config.Load(configPath, home)
	require.NoError(t, err)
	state := testInvocationWithConfig(cfg)
	state.liveMailClients = true
	adapter := &storeAPIAdapter{config: cfg, logger: state.logger}
	cached := oauthManagerCache(state)
	secretPath := filepath.Join(home, "client.json")
	require.NoError(t, os.WriteFile(secretPath, []byte(`{"installed":{"client_id":"new-google","client_secret":"secret","auth_uri":"https://example.com/auth","token_uri":"https://example.com/token","redirect_uris":["http://localhost"]}}`), 0600))
	require.NoError(t, os.WriteFile(configPath, []byte("[oauth]\nclient_secrets = '"+secretPath+"'\n[microsoft]\nclient_id = '00000000-0000-0000-0000-000000000002'\ntenant_id = 'pending-tenant'\n"), 0600))
	_, err = cached(t.Context(), "")
	assert.NoError(t, err, "manager cache created before saving must load the saved client")
	t.Run("request", func(t *testing.T) {
		check := func(ctx context.Context) error {
			current := invocationFromContext(ctx)
			_, googleErr := oauthManagerCache(current)(ctx, "")
			assert.NoError(t, googleErr, "Google client saved after daemon startup")
			manager, msErr := newMicrosoftIMAPManager(current.cfg, current.logger, &store.Source{})
			require.NoError(t, msErr)
			var authURL string
			stop := errors.New("stop after URL")
			msErr = manager.WithAuthURLHandler(func(_ context.Context, value string) error { authURL = value; return stop }).Authorize(ctx, "reader@example.com")
			require.ErrorIs(t, msErr, stop)
			parsed, parseErr := url.Parse(authURL)
			require.NoError(t, parseErr)
			assert.Equal(t, "00000000-0000-0000-0000-000000000002", parsed.Query().Get("client_id"))
			assert.Contains(t, parsed.Path, "/startup-tenant/")
			return nil
		}
		require.NoError(t, check(adapter.invocationContext(t.Context())))
	})
}

func TestDaemonReadersKeepStartupMailClientsWhenConfigMalformed(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "custom.toml")
	secret := filepath.Join(home, "client.json")
	require.NoError(t, os.WriteFile(secret, []byte(`{"installed":{"client_id":"startup-google","client_secret":"secret","auth_uri":"https://example.com/auth","token_uri":"https://example.com/token","redirect_uris":["http://localhost"]}}`), 0600))
	require.NoError(t, os.WriteFile(path, []byte("[oauth]\nclient_secrets = '"+secret+"'\n"), 0600))
	cfg, err := config.Load(path, home)
	require.NoError(t, err)
	state := testInvocationWithConfig(cfg)
	state.liveMailClients = true
	resolver := oauthManagerCache(state)
	require.NoError(t, os.WriteFile(path, []byte("[oauth\n"), 0600))
	_, err = resolver(t.Context(), "")
	assert.NoError(t, err, "an invalid config edit should leave the startup client usable")
}
