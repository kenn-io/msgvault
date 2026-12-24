//go:build !windows

package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"

	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRestoreSecuresCredentialsAndNamesSettingsToCheck(t *testing.T) {
	const configText = `
[data]
database_url = "postgres://user:synthetic-password@old.example.test/archive"
[sync]
Alert_Command = ["old-notifier", "--now"]
[oauth.apps.work]
client_secrets_command = ["old-helper"]
[oauth]
client_secrets_command = []
[server]
api_port = 8080
`
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "msgvault.db")
	require.NoError(t, testutil.NewSQLiteTestStoreAt(t, dbPath).Close())
	attachments := filepath.Join(dataDir, "attachments")
	require.NoError(t, os.MkdirAll(attachments, 0o700))
	clientFile := "client_secret" + "_test.json"
	files := map[string]string{
		"config.toml":           configText,
		clientFile:              "{}",
		"tokens/account.json":   "{}",
		"tokens/apps/work.json": "{}",
	}
	for name, content := range files {
		path := filepath.Join(dataDir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		// A snapshot from Windows records this mode for a private file.
		require.NoError(t, os.Chmod(path, 0o666)) //nolint:gosec // The test needs an open file.
	}
	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	_, err = backup.Create(t.Context(), repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachments, DataDir: dataDir,
		Extras: backup.ExtrasSpec{
			Files: []backup.ExtrasFileSpec{{Path: filepath.Join(dataDir, "config.toml"), RecordAs: "config.toml"}},
			Dirs:  []backup.ExtrasDirSpec{{Name: "tokens"}},
			Globs: []backup.ExtrasGlobSpec{{Pattern: clientSecretsGlob}},
		},
	})
	require.NoError(t, err)

	target := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(target, "tokens"), 0o755)) //nolint:gosec // The test needs an open directory.
	resetBackupRestoreFlags()
	t.Cleanup(resetBackupRestoreFlags)
	backupRestoreRepo, backupRestoreTarget, backupRestoreOverwrite = repo.Root(), target, true
	cfg := &config.Config{Data: config.DataConfig{DataDir: filepath.Join(t.TempDir(), "live")}}
	command := &cobra.Command{Use: "restore"}
	command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	var output bytes.Buffer
	command.SetOut(&output)
	require.NoError(t, runBackupRestore(command, nil))

	for name := range files {
		info, err := os.Stat(filepath.Join(target, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), name)
	}
	info, err := os.Stat(filepath.Join(target, "tokens"))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	assert.Contains(t, output.String(), "Configuration: "+filepath.Join(target, "config.toml")+` was restored; check it before you run other commands
  "data.database_url" can lead to another archive
  "oauth.apps.work.client_secrets_command" runs a program: ["old-helper"]
  "sync.Alert_Command" runs a program: ["old-notifier" "--now"]
`)
	assert.NotContains(t, output.String(), "synthetic-password")
}
