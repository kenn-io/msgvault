package config

import (
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteCertificateRequiresOnlyCertificates(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	t.Cleanup(server.Close)
	cert := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	key := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("synthetic")}))
	for _, invalid := range []string{
		" ", "garbage", key, cert + key, key + cert, cert + "garbage", "garbage\n" + cert,
		"-----BEGIN CERTIFICATE-----\ninvalid\n" + cert,
		"-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n" + cert,
	} {
		pool, err := (RemoteConfig{Certificate: invalid}).CertificatePool()
		require.ErrorContains(t, err, "remote certificate")
		assert.Nil(t, pool)
	}
}

func TestEditRemoteReplacesCompleteTable(t *testing.T) {
	for _, original := range []string{
		"[remote]\nurl='https://old.example.test'\n[remote.delegation]\narchive_id='old'\n",
		"remote.url='https://old.example.test'\nremote.api_key_env='OLD_KEY'\n",
		"remote = { url='https://old.example.test', credential_provider=['old'] }\n",
		"[Remote]\nurl='https://old.example.test'\ncertificate='''\nold\n'''\n",
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		const unrelated = `# Other settings
[remotes.work]
url = "https://work.example.test"

[[accounts]]
email = "reader@example.test"

[extension]
note = """
[remote]
this is text
"""
`
		require.NoError(t, os.WriteFile(path, []byte(original+unrelated), 0o600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		require.NoError(t, EditRemote(before, &RemoteConfig{URL: "https://mail.example.test", APIKeyFile: "remote.key"}))
		updated, err := ReadConfigFile(path)
		require.NoError(t, err)
		assert.Contains(t, string(updated.Content), unrelated)
		cfg, err := LoadConfigFile(updated, "")
		require.NoError(t, err)
		assert.Equal(t, RemoteConfig{URL: "https://mail.example.test", APIKeyFile: filepath.Join(filepath.Dir(path), "remote.key")}, cfg.Remote)
		require.Len(t, cfg.Accounts, 1)
		assert.Equal(t, "reader@example.test", cfg.Accounts[0].Email)
		assert.Equal(t, "https://work.example.test", cfg.Remotes["work"].URL)
		require.ErrorIs(t, EditRemote(before, nil), ErrConfigConflict)
		require.NoError(t, EditRemote(updated, nil))
		after, err := ReadConfigFile(path)
		require.NoError(t, err)
		assert.Equal(t, unrelated, string(after.Content))
	}
}

func TestRemoteOriginOverride(t *testing.T) {
	home := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(`[remote]
url = "https://mail.example.test"
credential_provider = ["example-helper"]
[remotes.work]
url = "https://work.example.test"
credential_provider = ["example-helper"]
`), 0o600))
	t.Setenv("MSGVAULT_REMOTE_URL", "https://mail.example.test:8443")
	cfg, err := Load("", home)
	require.NoError(t, err)
	_, err = cfg.RemoteEndpoint()
	require.ErrorContains(t, err, "another origin")
	require.NoError(t, cfg.SelectRemote("work"))
	selected, err := cfg.RemoteEndpoint()
	require.NoError(t, err)
	assert.Equal(t, "work.example.test", selected.Host)
}
