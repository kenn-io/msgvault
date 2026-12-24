package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportSynctechSMSRequiresOwnerPhone(t *testing.T) {
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cmd := newTestRootCmd()
	cmd.SetContext(testCtx)
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", dir})
	err := cmd.Execute()
	require.Error(t, err)
	require.ErrorContains(t, err, "--owner-phone is required")
}

func TestImportSynctechSMSCommandRuns(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	input := filepath.Join(t.TempDir(), "sms.xml")
	err := os.WriteFile(input, []byte(`<smses count="1"><sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1"/></smses>`), 0o600)
	require.NoError(t, err, "write fixture")
	cmd := newImportSynctechSMSCmd()
	cmd.SetArgs([]string{"--owner-phone", "+15550000001", input})
	require.NoError(t, cmd.ExecuteContext(testInvocationContext(t.Context(), cfg, invocationOptions{})))
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(t, err)
	defer func() { require.NoError(t, st.Close()) }()
	var runType string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT sync_type FROM sync_runs").Scan(&runType))
	require.Equal(t, "import-synctech-sms", runType)
}

func TestImportSynctechSMSNoBackup(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	input := filepath.Join(t.TempDir(), "other.xml")
	require.NoError(t, os.WriteFile(input, []byte("<other/>"), 0600))
	for _, path := range []string{input, t.TempDir()} {
		cfg := config.NewDefaultConfig()
		cfg.HomeDir = t.TempDir()
		cfg.Data.DataDir = cfg.HomeDir
		cmd := newTestRootCmd()
		cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		cmd.AddCommand(newImportSynctechSMSCmd())
		cmd.SetArgs([]string{"import-synctech-sms", "--owner-phone", "+15550000001", path})
		require.ErrorContains(t, cmd.Execute(), "no SMS Backup & Restore backup found in "+path)
	}
}
