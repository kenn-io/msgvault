package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/fileutil"
)

func TestParcelConfig(t *testing.T) {
	require.Equal(t, ParcelConfig{}, loadConfigText(t, "").Parcel)
	cfg := loadConfigText(t, `
[parcel]
enabled = true
schedule = "*/30 * * * *"
account_email = " Owner@Example.test "
api_key_env = "PARCEL_TEST_KEY"
`)
	assert.Equal(t, ParcelConfig{
		Enabled: true, Schedule: "*/30 * * * *",
		AccountEmail: "owner@example.test", APIKeyEnv: "PARCEL_TEST_KEY",
	}, cfg.Parcel)

	cfg = loadConfigText(t, `
[parcel]
account_email = "owner@example.test"
enroll_from_mail_source_id = 12
`)
	assert.Equal(t, int64(12), cfg.Parcel.EnrollFromMailSourceID)
	assert.False(t, cfg.Parcel.Enabled)

	for _, tc := range []struct{ name, settings, wantError string }{
		{"missing account", "enabled = true", "parcel.account_email"},
		{"invalid account", `account_email = "Owner <owner@example.test>"`, "parcel.account_email"},
		{"invalid schedule", `schedule = "@hourly"`, "parcel.schedule"},
		{"invalid source ID", "enroll_from_mail_source_id = -2", "parcel.enroll_from_mail_source_id"},
		{"ambiguous credentials", "api_key_env = 'PARCEL_TEST_KEY'\napi_key_file = 'parcel-key'", "not both"},
		{"invalid key variable", "api_key_env = 'invalid name'", "parcel.api_key_env"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorContains(t, loadConfigTextError(t, "[parcel]\n"+tc.settings+"\n"), tc.wantError)
		})
	}
}

func TestParcelAPIKey(t *testing.T) {
	t.Setenv(DefaultParcelAPIKeyEnv, " synthetic-default \n")
	t.Setenv("PARCEL_TEST_KEY", "synthetic-named")
	t.Run("default environment", func(t *testing.T) {
		key, err := loadConfigText(t, "").ParcelAPIKey()
		require.NoError(t, err)
		assert.Equal(t, "synthetic-default", key)
	})
	t.Run("configured environment", func(t *testing.T) {
		key, err := loadConfigText(t, "[parcel]\napi_key_env = 'PARCEL_TEST_KEY'").ParcelAPIKey()
		require.NoError(t, err)
		assert.Equal(t, "synthetic-named", key)
	})
	t.Run("file relative to config", func(t *testing.T) {
		dir := t.TempDir()
		require.NoError(t, fileutil.SecureWriteFile(filepath.Join(dir, "parcel-key"), []byte("synthetic-file\n"), 0o600))
		path := filepath.Join(dir, "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[parcel]\napi_key_file = 'parcel-key'\n"), 0o600))
		cfg, err := Load(path, "")
		require.NoError(t, err)
		key, err := cfg.ParcelAPIKey()
		require.NoError(t, err)
		assert.Equal(t, "synthetic-file", key)
	})
	t.Run("missing configured environment", func(t *testing.T) {
		t.Setenv("PARCEL_TEST_KEY", "")
		key, err := loadConfigText(t, "[parcel]\napi_key_env = 'PARCEL_TEST_KEY'").ParcelAPIKey()
		require.ErrorContains(t, err, "PARCEL_TEST_KEY")
		assert.Empty(t, key)
	})
}
