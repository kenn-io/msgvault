package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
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

	home := t.TempDir()
	input := filepath.Join(t.TempDir(), "sms.xml")
	err := os.WriteFile(input, []byte(`<smses count="1"><sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1"/></smses>`), 0o600)
	require.NoError(t, err, "write fixture")
	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	cmd := newTestRootCmd()
	cmd.SetContext(testCtx)
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", "--owner-phone", "+15550000001", input})
	require.NoError(t, cmd.Execute(), "Execute")
	var output bytes.Buffer
	cmd = newTestRootCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&output)
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", "--owner-phone", "+15550000001", input})
	require.NoError(t, cmd.Execute(), "repeat import")
	require.Contains(t, output.String(), "Imported 0 SMS, 0 MMS, 0 calls, 0 attachments from 1 files")
}
