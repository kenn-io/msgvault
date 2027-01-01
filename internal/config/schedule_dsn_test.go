package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInvalidFeedsGitHubAndWhatsAppAppleSchedulesReportedInDaemonConfigError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		toml        string
		wantContain string
	}{
		{
			name: "feeds bad schedule",
			toml: `
[feeds]
enabled = true
schedule = "@hourly"
`,
			wantContain: `invalid schedule "@hourly" for feeds`,
		},
		{
			name: "github bad schedule",
			toml: `
[github]
enabled = true
schedule = "@hourly"
`,
			wantContain: `invalid schedule "@hourly" for github`,
		},
		{
			name: "whatsapp_apple bad schedule",
			toml: `
[[whatsapp_apple]]
name = "phone"
enabled = true
phone = "+12025550100"
schedule = "@hourly"
`,
			wantContain: `invalid schedule "@hourly" for whatsapp_apple "phone"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cfgPath := filepath.Join(home, "config.toml")
			require.NoError(t, os.WriteFile(cfgPath, []byte(tc.toml), 0o600))
			_, err := Load(cfgPath, home)
			require.ErrorContains(t, err, tc.wantContain)
			lenient, lenientErr := LoadClientWithOverrides(cfgPath, home, RuntimeOverrides{})
			require.NoError(t, lenientErr)
			require.ErrorContains(t, lenient.DaemonConfigError(), tc.wantContain)
		})
	}
}

func TestConfigDatabaseDSNQuestionMarkAndKeywordRedaction(t *testing.T) {
	t.Run("question mark in DataDir produces file URI", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "mail? alice")
		cfg := NewDefaultConfig()
		cfg.HomeDir = dir
		cfg.Data.DataDir = dir

		dsn := cfg.DatabaseDSN()
		assert.Contains(t, dsn, "file:")
		assert.Contains(t, dsn, "%3F")

		fsPath, err := cfg.DatabasePath()
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dir, "msgvault.db"), fsPath)
	})

	t.Run("keyword postgres DSN is redacted and preserved without trimming", func(t *testing.T) {
		cfg := NewDefaultConfig()
		raw := "host=127.0.0.1 port=5432 dbname=mail password=supersecret\\ "
		cfg.Data.DatabaseURL = raw
		assert.Equal(t, raw, cfg.DatabaseDSN())
		assert.NotContains(t, cfg.DatabaseLabel(), "supersecret")
		assert.Contains(t, cfg.DatabaseLabel(), "password=<redacted>")

		_, err := cfg.DatabasePath()
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "supersecret")
	})

	t.Run("URL-style DSNs are trimmed while paths with :// are preserved", func(t *testing.T) {
		dir := t.TempDir()
		cfg := NewDefaultConfig()
		cfg.HomeDir = dir
		cfg.Data.DataDir = dir

		cfg.Data.DatabaseURL = "  postgres://alice:secret@localhost/mail  "
		assert.Equal(t, "postgres://alice:secret@localhost/mail", cfg.DatabaseDSN())

		cfg.Data.DatabaseURL = "  file:/tmp/archive.db?mode=ro  "
		assert.Equal(t, "file:/tmp/archive.db?mode=ro", cfg.DatabaseDSN())

		rawWithColonSlash := dir + "/dir name://archive.db "
		cfg.Data.DatabaseURL = rawWithColonSlash
		assert.Equal(t, rawWithColonSlash, cfg.DatabaseDSN())

		// SQLite treats file: and :memory: case-sensitively, so uppercase forms
		// are ordinary filenames and must not be trimmed.
		cfg.Data.DatabaseURL = "FILE:archive.db "
		assert.Equal(t, "FILE:archive.db ", cfg.DatabaseDSN())
		cfg.Data.DatabaseURL = "FILE://archive.db "
		assert.Equal(t, "FILE://archive.db ", cfg.DatabaseDSN())
		cfg.Data.DatabaseURL = ":MEMORY: "
		assert.Equal(t, ":MEMORY: ", cfg.DatabaseDSN())
	})

	t.Run("config.Load keeps keyword postgres DSN unprefixed and redacted", func(t *testing.T) {
		home := t.TempDir()
		cfgPath := filepath.Join(home, "config.toml")
		toml := `[data]
database_url = "password=EXAMPLE host=localhost dbname=mail"
`
		require.NoError(t, os.WriteFile(cfgPath, []byte(toml), 0o600))
		cfg, err := Load(cfgPath, home)
		require.NoError(t, err)
		assert.Equal(t, "password=EXAMPLE host=localhost dbname=mail", cfg.DatabaseDSN())
		assert.NotContains(t, cfg.DatabaseDSN(), home)
		assert.NotContains(t, cfg.DatabaseLabel(), "EXAMPLE")
		assert.Contains(t, cfg.DatabaseLabel(), "password=<redacted>")
	})

	t.Run("config.Load preserves unicode keyword postgres DSN", func(t *testing.T) {
		home := t.TempDir()
		cfgPath := filepath.Join(home, "config.toml")
		toml := "[data]\ndatabase_url = \"host=localhost dbname=mail user=Åke\"\n"
		require.NoError(t, os.WriteFile(cfgPath, []byte(toml), 0o600))
		cfg, err := Load(cfgPath, home)
		require.NoError(t, err)
		assert.Equal(t, "host=localhost dbname=mail user=Åke", cfg.DatabaseDSN())
		assert.NotContains(t, cfg.DatabaseDSN(), home)
	})

	t.Run("whitespace-only database_url falls back to default archive path", func(t *testing.T) {
		dir := t.TempDir()
		cfg := NewDefaultConfig()
		cfg.HomeDir = dir
		cfg.Data.DataDir = dir
		cfg.Data.DatabaseURL = "   \t  "
		assert.Equal(t, filepath.Join(dir, "msgvault.db"), cfg.DatabaseDSN())
	})

	t.Run("non-empty SQLite filename with trailing space is preserved", func(t *testing.T) {
		dir := t.TempDir()
		cfg := NewDefaultConfig()
		cfg.HomeDir = dir
		cfg.Data.DataDir = dir
		cfg.Data.DatabaseURL = filepath.Join(dir, "archive.db ")
		assert.Equal(t, filepath.Join(dir, "archive.db "), cfg.DatabaseDSN())
	})
}
