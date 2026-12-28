//go:build windows

package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/backup"
	"golang.org/x/sys/windows"

	"go.kenn.io/msgvault/internal/backupapp"
)

func TestRestoreSecuresSettingsWithoutTokens(t *testing.T) {
	cfg, dbPath, attachments := backupTokenFixture(t)
	names := []string{restoredConfigName, "client_secret" + "_test.json"}
	for _, name := range names {
		require.NoError(t, os.WriteFile(filepath.Join(cfg.Data.DataDir, name), []byte("[data]\n"), 0o600))
	}
	repo, err := backup.Init(filepath.Join(t.TempDir(), "repo"))
	require.NoError(t, err)
	_, err = backup.Create(t.Context(), repo, backupapp.New("test"), backup.CreateOptions{
		DBPath: dbPath, ContentDir: attachments, DataDir: cfg.Data.DataDir,
		Extras: backup.ExtrasSpec{
			Files: []backup.ExtrasFileSpec{{Path: filepath.Join(cfg.Data.DataDir, restoredConfigName), RecordAs: restoredConfigName}},
			Globs: []backup.ExtrasGlobSpec{{Pattern: clientSecretsGlob}},
		},
	})
	require.NoError(t, err)
	prepareBackupTokenRestore(t)
	target := filepath.Join(t.TempDir(), "restored")
	output, err := runBackupTokenRestore(t, cfg, repo, "--target", target)
	require.NoError(t, err)
	assert.Contains(t, output, "Configuration: ")
	for _, name := range names {
		descriptor, err := windows.GetNamedSecurityInfo(filepath.Join(target, name), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		require.NoError(t, err)
		control, _, err := descriptor.Control()
		require.NoError(t, err)
		assert.NotZero(t, control&windows.SE_DACL_PROTECTED, "%s must not inherit the access of its folder", name)
	}
}
