package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReloadMailClients(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		t.Run(map[bool]string{false: "saved clients", true: "malformed config"}[malformed], func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(t.TempDir(), "custom.toml")
			initial := "[oauth]\nclient_secrets = 'startup.json'\n[microsoft]\nclient_id = 'startup-client'\ntenant_id = 'startup-tenant'\n"
			require.NoError(t, os.WriteFile(path, []byte(initial), 0600))
			cfg, err := Load(path, home)
			require.NoError(t, err)
			content := "[oauth]\nclient_secrets = 'new.json'\n[microsoft]\nclient_id = 'new-client'\ntenant_id = 'pending-tenant'\n"
			if malformed {
				content = "[oauth\n"
			}
			require.NoError(t, os.WriteFile(path, []byte(content), 0600))
			current := cfg.ReloadMailClients()
			credentials, err := current.OAuth.CredentialsFor("")
			require.NoError(t, err)
			app, err := current.Microsoft.App("")
			require.NoError(t, err)
			if malformed {
				assert.Equal(t, cfg.OAuth.ClientSecrets, credentials.ClientSecrets)
				assert.Equal(t, "startup-client", app.ClientID)
			} else {
				assert.Equal(t, filepath.Join(home, "new.json"), credentials.ClientSecrets)
				assert.Equal(t, "new-client", app.ClientID)
			}
			assert.Equal(t, "startup-tenant", app.EffectiveTenantID())
			assert.Equal(t, home, current.HomeDir)
		})
	}
}

func TestReloadMailClientsReportsInvalidSettings(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[oauth]\n"), 0600))
	cfg, err := Load(path, "")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("[oauth\n"), 0600))
	assert.Same(t, cfg, cfg.ReloadMailClients())
	assert.Contains(t, logs.String(), "failed to reload mail clients")
}
