package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEditMailAccountSync(t *testing.T) {
	for _, tc := range []struct{ name, folderConfig string }{
		{"inline", `imap_skip_folders = { "imaps://other.example" = ["Old"] }`},
		{"table", "[sync.imap_skip_folders]\n\"imaps://other.example\" = [\"Old\"] # keep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			input := "[[accounts]]\nemail = \"Mail Alias\"\nsource_type = \"imap\"\nsource = \"imaps://mail.example\"\nschedule = \"0 2 * * *\" # keep\nenabled = true\n\n[sync]\n" + tc.folderConfig + "\n"
			require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
			before, err := ReadConfigFile(path)
			require.NoError(t, err)
			folders := []string{"Junk", "A,B"}
			written, err := EditMailAccountSync(path, before.ETag, "imap", "imaps://mail.example", MailAccountSync{Schedule: "0 3 * * *", Enabled: true, SkipFolders: &folders})
			require.NoError(t, err)
			cfg, err := LoadConfigFile(written, "")
			require.NoError(t, err)
			assert.Equal(t, "Mail Alias", cfg.Accounts[0].Email)
			assert.Equal(t, "0 3 * * *", cfg.Accounts[0].Schedule)
			assert.Equal(t, folders, cfg.Sync.IMAPSkipFolders["imaps://mail.example"])
			assert.Equal(t, []string{"Old"}, cfg.Sync.IMAPSkipFolders["imaps://other.example"])
			assert.Contains(t, string(written.Content), "# keep")
			folders = []string{}
			written, err = EditMailAccountSync(path, written.ETag, "imap", "imaps://mail.example", MailAccountSync{Schedule: "0 3 * * *", SkipFolders: &folders})
			require.NoError(t, err)
			cfg, err = LoadConfigFile(written, "")
			require.NoError(t, err)
			assert.NotContains(t, cfg.Sync.IMAPSkipFolders, "imaps://mail.example")
			assert.Equal(t, []string{"Old"}, cfg.Sync.IMAPSkipFolders["imaps://other.example"])
			if tc.name == "table" {
				assert.Contains(t, string(written.Content), "[sync.imap_skip_folders]")
			}
		})
	}
	t.Run("inline account array", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		original := `accounts = [
	  { email = "reader@example.test", source_type = "gmail", source = "reader@example.test", enabled = false, extra = "keep" }, # first account
	  { email = "other@example.test", schedule = "0 4 * * *" }, # other account
	] # retain` + "\n"
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
		snapshot, err := ReadConfigFile(path)
		require.NoError(t, err)
		written, err := EditMailAccountSync(path, snapshot.ETag, "gmail", "reader@example.test", MailAccountSync{Enabled: true, Schedule: "0 2 * * *"})
		require.NoError(t, err)
		var result struct {
			Accounts []map[string]any `toml:"accounts"`
		}
		_, err = toml.Decode(string(written.Content), &result)
		require.NoError(t, err)
		require.Len(t, result.Accounts, 2)
		assert.Equal(t, "keep", result.Accounts[0]["extra"])
		assert.Equal(t, "0 2 * * *", result.Accounts[0]["schedule"])
		assert.Equal(t, "0 4 * * *", result.Accounts[1]["schedule"])
		assert.Contains(t, string(written.Content), "# retain")
		assert.Contains(t, string(written.Content), "# first account")
		assert.Contains(t, string(written.Content), "# other account")
		written, err = EditMailAccountSync(path, written.ETag, "gmail", "new@example.test", MailAccountSync{Enabled: true, Schedule: "0 5 * * *"})
		require.NoError(t, err)
		_, err = toml.Decode(string(written.Content), &result)
		require.NoError(t, err)
		assert.Len(t, result.Accounts, 3)
		assert.Contains(t, string(written.Content), "# other account")
	})
	t.Run("folders without schedule", func(t *testing.T) {
		for _, initial := range []string{"", "[sync]\n", "[sync.imap_skip_folders]\n"} {
			t.Run(initial, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
				snapshot, err := ReadConfigFile(path)
				require.NoError(t, err)
				folders := []string{"Junk"}
				written, err := EditMailAccountSync(path, snapshot.ETag, "imap", "imap://example.test", MailAccountSync{KeepSchedule: true, SkipFolders: &folders})
				require.NoError(t, err)
				loaded, err := LoadConfigFile(written, "")
				require.NoError(t, err)
				assert.Empty(t, loaded.Accounts)
				assert.Equal(t, folders, loaded.Sync.IMAPSkipFolders["imap://example.test"])
				folders = []string{}
				written, err = EditMailAccountSync(path, written.ETag, "imap", "imap://example.test", MailAccountSync{KeepSchedule: true, SkipFolders: &folders})
				require.NoError(t, err)
				assert.NotContains(t, string(written.Content), "imap_skip_folders")
			})
		}
	})
	t.Run("default Gmail rule", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(t, os.WriteFile(path, []byte("# keep\n"), 0o600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		skip := false
		written, err := EditMailAccountSync(path, before.ETag, "gmail", "reader@example.test", MailAccountSync{KeepSchedule: true, SkipSpamTrash: &skip})
		require.NoError(t, err)
		assert.Equal(t, before.Content, written.Content)
		skip = true
		written, err = EditMailAccountSync(path, written.ETag, "gmail", "reader@example.test", MailAccountSync{KeepSchedule: true, SkipSpamTrash: &skip})
		require.NoError(t, err)
		skip = false
		written, err = EditMailAccountSync(path, written.ETag, "gmail", "reader@example.test", MailAccountSync{KeepSchedule: true, SkipSpamTrash: &skip})
		require.NoError(t, err)
		assert.Contains(t, string(written.Content), "gmail_skip_spam_trash = false")
		t.Run("duplicate bound accounts", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			input := "[[accounts]]\nemail = \"Mail\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = true\n[[accounts]]\nemail = \"reader@example.test\"\nsource_type = \"gmail\"\nsource = \"reader@example.test\"\ngmail_skip_spam_trash = true\n"
			require.NoError(t, os.WriteFile(path, []byte(input), 0600))
			snapshot, err := ReadConfigFile(path)
			require.NoError(t, err)
			skip := false
			written, err := EditMailAccountSync(path, snapshot.ETag, "gmail", "reader@example.test", MailAccountSync{KeepSchedule: true, SkipSpamTrash: &skip})
			require.NoError(t, err)
			loaded, err := LoadConfigFile(written, "")
			require.NoError(t, err)
			require.Len(t, loaded.Accounts, 2)
			assert.False(t, loaded.Accounts[1].GmailSkipSpamTrash)
		})
	})
	t.Run("inline sync", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		input := "sync = { rate_limit_qps = 5, imap_skip_folders = { \"other\" = [\"Old\"] } } # keep\n"
		require.NoError(t, os.WriteFile(path, []byte(input), 0600))
		snapshot, err := ReadConfigFile(path)
		require.NoError(t, err)
		folders := []string{"Junk"}
		written, err := EditMailAccountSync(path, snapshot.ETag, "imap", "reader@example.test", MailAccountSync{KeepSchedule: true, SkipFolders: &folders})
		require.NoError(t, err)
		loaded, err := LoadConfigFile(written, "")
		require.NoError(t, err)
		assert.Equal(t, []string{"Junk"}, loaded.Sync.IMAPSkipFolders["reader@example.test"])
		assert.Equal(t, []string{"Old"}, loaded.Sync.IMAPSkipFolders["other"])
		assert.Contains(t, string(written.Content), "# keep")
	})

}
