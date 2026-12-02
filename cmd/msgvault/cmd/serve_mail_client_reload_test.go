package cmd

import (
	"database/sql"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/microsoft"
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

func TestDaemonGraphMailManagersUseSavedMicrosoftClient(t *testing.T) {
	home := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "custom.toml")
	require.NoError(t, os.WriteFile(configPath, nil, 0600))
	cfg, err := config.Load(configPath, home)
	require.NoError(t, err)
	state := testInvocationWithConfig(cfg)
	state.liveMailClients = true
	require.NoError(t, os.WriteFile(configPath, []byte("[microsoft]\nclient_id = 'saved-client'\n"), 0600))
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		require.NoError(t, req.ParseForm())
		clientID := req.Form.Get("client_id")
		if clientID == "" {
			clientID, _, _ = req.BasicAuth()
		}
		assert.Equal(t, "saved-client", clientID)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"fresh","token_type":"Bearer","expires_in":3600}`))}, nil
	})
	for _, tc := range []struct {
		email       string
		makeManager func(*invocation, *store.Source) (*microsoft.GraphManager, error)
	}{{"read@example.com", newGraphMailManager}, {"write@example.com", newGraphMailWriteManager}} {
		mgr, err := tc.makeManager(state, nil)
		require.NoError(t, err)
		path := mgr.TokenPath(tc.email)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(`{"access_token":"expired","refresh_token":"refresh","expiry":"2000-01-01T00:00:00Z"}`), 0600))
		token, err := mgr.TokenSource(t.Context(), tc.email)
		require.NoError(t, err)
		value, err := token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "fresh", value)
	}
}
