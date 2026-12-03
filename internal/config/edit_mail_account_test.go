package config

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestEditMailAccountSync(t *testing.T) {
	t.Run("schedule and documented inline folders", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		input := "[[accounts]]\nemail = \"Work\"\nschedule = \"0 2 * * *\"\nenabled = true\n\n[sync]\nimap_skip_folders = { other = [\"Old\"] }\n"
		require.NoError(t, os.WriteFile(path, []byte(input), 0600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		folders := []string{"Junk"}
		written, err := EditMailAccountSync(path, before.ETag, "imap://example.test", MailAccountSync{ScheduleLabel: "Work", Schedule: "0 3 * * *", Enabled: true, SkipFolders: &folders})
		require.NoError(t, err)
		cfg, err := LoadConfigFile(written, "")
		require.NoError(t, err)
		require.Len(t, cfg.Accounts, 1)
		assert.Equal(t, "Work", cfg.Accounts[0].Email)
		assert.Equal(t, "0 3 * * *", cfg.Accounts[0].Schedule)
		assert.Equal(t, folders, cfg.Sync.IMAPSkipFolders["imap://example.test"])
		assert.Equal(t, []string{"Old"}, cfg.Sync.IMAPSkipFolders["other"])
	})
	t.Run("inline accounts refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("accounts = [{ email = \"x@example.test\" }]\n"), 0600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		_, err = EditMailAccountSync(path, before.ETag, "x@example.test", MailAccountSync{Schedule: "0 2 * * *", Enabled: true})
		require.ErrorContains(t, err, "accounts must use array tables")
	})
	t.Run("folders without schedule", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("[sync]\n"), 0600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		folders := []string{"Junk"}
		written, err := EditMailAccountSync(path, before.ETag, "imap://example.test", MailAccountSync{KeepSchedule: true, SkipFolders: &folders})
		require.NoError(t, err)
		cfg, err := LoadConfigFile(written, "")
		require.NoError(t, err)
		assert.Empty(t, cfg.Accounts)
		assert.Equal(t, folders, cfg.Sync.IMAPSkipFolders["imap://example.test"])
	})
}
