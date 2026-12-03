package config

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestEditMailAccountSync(t *testing.T) {
	t.Run("preserves inline folder comments", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.toml")
		input := "[sync]\nimap_skip_folders = {\n  # Keep other folders\n  other = [\"Old\"],\n  \"imap://example.test\" = [\"Spam\"] # Account rule\n}\n"
		require.NoError(t, os.WriteFile(path, []byte(input), 0600))
		before, err := ReadConfigFile(path)
		require.NoError(t, err)
		folders := []string{"Junk"}
		written, err := EditMailAccountSync(path, before.ETag, "imap://example.test", MailAccountSync{KeepSchedule: true, SkipFolders: &folders})
		require.NoError(t, err)
		assert.Equal(t, "[sync]\nimap_skip_folders = {\n  # Keep other folders\n  other = [\"Old\"],\n  \"imap://example.test\" = [\"Junk\"] # Account rule\n}\n", string(written.Content))
		cfg, err := LoadConfigFile(written, "")
		require.NoError(t, err)
		assert.Equal(t, folders, cfg.Sync.IMAPSkipFolders["imap://example.test"])
		assert.Equal(t, []string{"Old"}, cfg.Sync.IMAPSkipFolders["other"])
	})
	t.Run("adds and removes inline folder entries", func(t *testing.T) {
		for _, tc := range []struct {
			name, input, identifier string
			folders                 []string
			want                    map[string][]string
		}{
			{"add", "[sync]\nimap_skip_folders = {\n # retained\n other = [\"Old, #1\"] # another\n}\n", "imap://new.example.test", []string{"Junk"}, map[string][]string{"other": {"Old, #1"}, "imap://new.example.test": {"Junk"}}},
			{"remove first", "[sync]\nimap_skip_folders = {\n # retained\n a = [\"Old\"], b = [\"Keep\"]\n}\n", "a", nil, map[string][]string{"b": {"Keep"}}},
			{"remove last", "[sync]\nimap_skip_folders = {\n # retained\n a = [\"Keep\"], b = [\"Old\"]\n}\n", "b", nil, map[string][]string{"a": {"Keep"}}},
			{"remove only", "[sync]\nimap_skip_folders = {\n # retained\n a = [\"Old\"]\n}\n", "a", nil, map[string][]string{}},
			{"edit commented array", "[sync]\nimap_skip_folders = { a = [\n # retained\n \"Old\"\n] }\n", "a", []string{"New"}, map[string][]string{"a": {"New"}}},
			{"remove commented array", "[sync]\nimap_skip_folders = { a = [\n # retained\n \"Old\"\n] }\n", "a", nil, map[string][]string{}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(tc.input), 0600))
				before, err := ReadConfigFile(path)
				require.NoError(t, err)
				written, err := EditMailAccountSync(path, before.ETag, tc.identifier, MailAccountSync{KeepSchedule: true, SkipFolders: &tc.folders})
				require.NoError(t, err)
				assert.Contains(t, string(written.Content), "# retained")
				if tc.name == "add" {
					assert.Contains(t, string(written.Content), `other = ["Old, #1"], # another`)
				}
				cfg, err := LoadConfigFile(written, "")
				require.NoError(t, err)
				assert.Equal(t, tc.want, cfg.Sync.IMAPSkipFolders)
			})
		}
	})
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
	t.Run("disabling schedules checks account format", func(t *testing.T) {
		for _, tc := range []struct {
			name, input string
			wantError   bool
		}{
			{"inline accounts", "accounts = [{ email = \"x@example.test\", schedule = \"0 2 * * *\", enabled = true }]\n", true},
			{"unmatched array table", "[[accounts]]\nemail = \"other@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.toml")
				require.NoError(t, os.WriteFile(path, []byte(tc.input), 0600))
				before, err := ReadConfigFile(path)
				require.NoError(t, err)
				_, err = EditMailAccountSync(path, before.ETag, "x@example.test", MailAccountSync{ScheduleLabels: []string{"x@example.test"}})
				if tc.wantError {
					require.ErrorContains(t, err, "accounts must use array tables")
				} else {
					require.NoError(t, err)
				}
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, tc.input, string(after))
			})
		}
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
