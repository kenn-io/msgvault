package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestWhatsAppTextRejectsRemoteDaemon(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
	ctx := configureRemoteDaemonForTest(t, server.URL)
	command := &cobra.Command{Use: "test"}
	command.SetContext(ctx)
	command.AddCommand(newImportWhatsAppCmd(forwardImport))
	command.SetArgs([]string{"import-whatsapp", filepath.Join(t.TempDir(), "chat.txt"), "--format", "text", "--phone", "+12025550123", "--chat-id", "garden", "--chat-type", "group", "--timezone", "UTC", "--date-order", "dmy"})
	require.ErrorContains(t, command.Execute(), "run it on the daemon host with --local")
	assert.Zero(t, requests.Load())
}

func TestWhatsAppTextCommand(t *testing.T) {
	t.Run("complete", func(t *testing.T) {
		assert := assert.New(t)
		f := newDaemonImportFixture(t)
		path := filepath.Join(t.TempDir(), "chat.txt")
		require.NoError(t, os.WriteFile(path, []byte("13/6/26, 10:00 - Mira: asters\n13/6/26, 10:00 - Mira: asters\n"), 0600))
		out, stderr, err := f.run(t.Context(), append(whatsappTextArgs("--no-default-identity"), path)...)
		require.NoError(t, err, stderr)
		assert.Contains(out, "Import complete: 2 records")
		assert.Contains(out, "2 added")
		assert.Contains(out, "Indistinguishable duplicates: 1\n")
		assert.Zero(f.count(t, "account_identities"))
	})
	t.Run("incomplete", func(t *testing.T) {
		testutil.SkipIfPostgres(t, "uses a SQLite trigger to inject an attachment failure")
		assert, require := assert.New(t), require.New(t)
		f := newDaemonImportFixture(t)
		_, err := f.store.DB().ExecContext(t.Context(), "CREATE TRIGGER reject_text_media BEFORE INSERT ON attachments BEGIN SELECT RAISE(FAIL, 'fictional attachment failure'); END")
		require.NoError(err)
		// The media directory is relative to the caller, like the chat file.
		dir := t.TempDir()
		testutil.WriteFile(t, dir, "chat.txt", []byte("13/6/26, 10:00 - Mira: <attached: note.txt>\n"))
		testutil.WriteFile(t, dir, "media/note.txt", []byte("fictional seed list"))
		out, _, err := f.runIn(t.Context(), dir, append(whatsappTextArgs("--media-dir=media"), "chat.txt")...)
		require.ErrorContains(err, "fictional attachment failure")
		assert.Contains(out, "Import incomplete: 1 records")
		assert.Contains(out, "1 added, 0 unchanged")
		assert.Contains(out, "Media: 0 stored")
	})
}

func whatsappTextArgs(extra ...string) []string {
	return append([]string{"import-whatsapp", "--format=text", "--phone=+12025550123", "--chat-id=garden", "--chat-type=group", "--timezone=UTC", "--date-order=dmy"}, extra...)
}

func TestWhatsAppTextCommandPreflightArchive(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := newDaemonImportFixture(t)
	path := filepath.Join(t.TempDir(), "chat.txt")
	run := func(payload string) (string, error) {
		require.NoError(os.WriteFile(path, []byte(payload), 0600))
		out, _, err := f.run(t.Context(), append(whatsappTextArgs(), path)...)
		return out, err
	}
	const malformed = "13/6/26, 10:00 - Mira: one\n13/6/26, 10:01: Ivo: two\n"
	for _, want := range []int{0, 2} {
		out, err := run(malformed)
		require.ErrorContains(err, "line 2: unsupported or malformed TXT header")
		assert.NotContains(out, "Import complete:")
		assert.NotContains(out, "Import incomplete:")
		assert.Equal(want, f.count(t, "messages"), "a malformed file must not change the archive")
		assert.Equal(want/2, f.count(t, "sync_runs"))
		if want == 0 {
			_, err := run("13/6/26, 10:00 - Mira: one\n13/6/26, 10:01 - Ivo: two\n")
			require.NoError(err)
		}
	}
}

func TestWhatsAppTextFlagValidation(t *testing.T) {
	validText := []string{"--format", "text", "--chat-id", "garden", "--chat-type", "group", "--date-order", "dmy", "--timezone", "UTC"}
	for _, tc := range []struct {
		name  string
		flags []string
		want  string
	}{
		{"unknown-format", []string{"--format", "unknown"}, "--format must be database or text"},
		{"limit", append(append([]string{}, validText...), "--limit", "1"), "--limit is not supported"},
		{"contacts", append(append([]string{}, validText...), "--contacts", "contacts.vcf"), "--contacts is not supported"},
		{"after", append(append([]string{}, validText...), "--after", "2026-01-01"), "--after is not supported"},
		{"full", append(append([]string{}, validText...), "--full"), "--full is not supported"},
		{"database-chat", []string{"--format", "database", "--chat-id", "garden"}, "--chat-id requires --format text"},
		{"no-country-code", []string{"--phone", "2025550123"}, "phone number must be in E.164 format"},
		{"bad-date", []string{"--after", "01/02/2026"}, "invalid --after date"},
		{"reversed-dates", []string{"--after", "2026-02-03", "--before", "2026-01-02"}, "must be earlier than --before"},
		{"database-me", []string{"--format", "database", "--me", "Mira"}, "--me requires --format text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			command := &cobra.Command{Use: "test"}
			command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			command.AddCommand(newImportWhatsAppCmd(forwardImport))
			command.SetArgs(append([]string{"import-whatsapp", "fictional.txt", "--phone", "+12025550123"}, tc.flags...))
			require.ErrorContains(t, command.Execute(), tc.want)
		})
	}
}

func TestImportWhatsAppNoBuildCacheSkipsCacheRefresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.txt")
	require.NoError(t, os.WriteFile(path, []byte("13/6/26, 10:00 - Mira: hello\n"), 0o600))
	for name, args := range map[string][]string{
		"text":     append(whatsappTextArgs("--no-build-cache"), path),
		"database": {"import-whatsapp", "--phone=" + whatsappIdentityTestPhone, "--no-build-cache", createWhatsAppIdentityFixture(t, false, false)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDaemonImportFixture(t)
			_, stderr, err := f.run(t.Context(), args...)
			require.NoError(t, err, stderr)
			assert.Equal(t, 1, f.count(t, "messages"))
			assert.Empty(t, f.builds)
		})
	}
}
