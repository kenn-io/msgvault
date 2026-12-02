package config

import (
	"os"
	"path/filepath"
	"testing"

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
			input := "[[accounts]]\nemail = \"Mail Alias\"\nschedule = \"0 2 * * *\" # keep\nenabled = true\n\n[sync]\n" + tc.folderConfig + "\n"
			require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
			before, err := ReadConfigFile(path)
			require.NoError(t, err)
			folders := []string{"Junk", "A,B"}
			written, err := EditMailAccountSync(path, before.ETag, "Mail Alias", "imaps://mail.example", MailAccountSync{Schedule: "0 3 * * *", Enabled: true, SkipFolders: &folders})
			require.NoError(t, err)
			cfg, err := LoadConfigFile(written, "")
			require.NoError(t, err)
			assert.Equal(t, "Mail Alias", cfg.Accounts[0].Email)
			assert.Equal(t, "0 3 * * *", cfg.Accounts[0].Schedule)
			assert.Equal(t, folders, cfg.Sync.IMAPSkipFolders["imaps://mail.example"])
			assert.Equal(t, []string{"Old"}, cfg.Sync.IMAPSkipFolders["imaps://other.example"])
			assert.Contains(t, string(written.Content), "# keep")
			folders = []string{}
			written, err = EditMailAccountSync(path, written.ETag, "Mail Alias", "imaps://mail.example", MailAccountSync{Schedule: "0 3 * * *", SkipFolders: &folders})
			require.NoError(t, err)
			cfg, err = LoadConfigFile(written, "")
			require.NoError(t, err)
			assert.NotContains(t, cfg.Sync.IMAPSkipFolders, "imaps://mail.example")
		})
	}
}

func TestEditMailAccountRefusesInlineArray(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := `accounts = [{ email = "reader@example.test", enabled = false }]` + "\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	snapshot, err := ReadConfigFile(path)
	require.NoError(t, err)
	_, err = EditMailAccountSync(path, snapshot.ETag, "reader@example.test", "reader@example.test", MailAccountSync{Enabled: true, Schedule: "0 2 * * *"})
	require.ErrorIs(t, err, ErrAmbiguousConfigTarget)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(after))
}
