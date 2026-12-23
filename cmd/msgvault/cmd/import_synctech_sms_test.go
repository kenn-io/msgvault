package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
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

func TestSynctechSMSRejectsInvalidOwnerPhone(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	for _, name := range []string{"import-synctech-sms", "add-synctech-sms-drive"} {
		t.Run(name, func(t *testing.T) {
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			for _, phone := range []string{"4155551234", "+1415-555-1234", "+0123456789", "+123", "+1234567890123456"} {
				cmd := newTestRootCmd()
				cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
				cmd.AddCommand(newImportSynctechSMSCmd(), newAddSynctechSMSDriveCmd())
				args := []string{name, "backup", "--owner-phone", phone}
				if name == "add-synctech-sms-drive" {
					args = append(args, "--folder-id", "folder", "--google-account", "user@example.com", "--skip-auth-for-test")
				}
				cmd.SetArgs(args)
				err := cmd.Execute()
				require.ErrorContains(t, err, "--owner-phone must be an E.164 phone number (e.g., +447700900000); if you imported before, pass the number exactly as shown by 'msgvault list-accounts'", phone)
			}
		})
	}
}

func TestAddSynctechSMSDriveLeavesInvalidOwnerPhoneToDaemon(t *testing.T) {
	// With no OAuth client configured, any sign-in attempt in this process
	// fails before the daemon can check the number.
	server, requests := newDaemonCLIRunnerTestServer(t, nil)
	dir := t.TempDir()
	writeStatsHTTPDaemonRuntime(t, dir, server)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir

	cmd := newTestRootCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.AddCommand(newAddSynctechSMSDriveCmd())
	cmd.SetArgs([]string{"add-synctech-sms-drive", "pixel", "--owner-phone", "4155551234", "--folder-id", "folder", "--google-account", "user@example.com"})
	require.NoError(t, cmd.Execute())
	require.Equal(t, int32(1), requests.Load(), "daemon run requests")
}

func TestSynctechSMSExistingOwnerPhone(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	cfg, st := openTestDaemonAnalyticsStore(t)
	const phone = "4155551234"
	source, err := st.GetOrCreateSource(synctechsms.SourceType, phone)
	require.NoError(t, err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "message", MessageType: "sms",
	})
	require.NoError(t, err)
	require.NoError(t, st.MarkMessageDeleted(source.ID, "message"))

	input := filepath.Join(t.TempDir(), "sms.xml")
	require.NoError(t, os.WriteFile(input, []byte(`<smses count="0"/>`), 0o600))
	for _, args := range [][]string{
		{"import-synctech-sms", input},
		{"add-synctech-sms-drive", "pixel", "--folder-id", "folder", "--google-account", "user@example.com", "--skip-auth-for-test"},
	} {
		cmd := newTestRootCmd()
		cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		cmd.AddCommand(newImportSynctechSMSCmd(), newAddSynctechSMSDriveCmd())
		cmd.SetArgs(append(args, "--owner-phone", phone))
		require.NoError(t, cmd.Execute())
	}
	saved, err := config.Load(cfg.ConfigFilePath(), cfg.HomeDir)
	require.NoError(t, err)
	require.Equal(t, phone, saved.GetSynctechSMSSource("pixel").OwnerPhone)
	ids, err := st.ListAccountIdentities(source.ID)
	require.NoError(t, err)
	require.Len(t, ids, 1)
	require.Equal(t, "+14155551234", ids[0].Address)
}

func TestSynctechSMSRejectsEmptySourceOwnerPhone(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	require := require.New(t)
	cfg, st := openTestDaemonAnalyticsStore(t)
	const phone = "4155551234"
	_, err := st.GetOrCreateSource(synctechsms.SourceType, phone)
	require.NoError(err)

	cmd := newTestRootCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", "backup", "--owner-phone", phone})
	err = cmd.Execute()
	require.ErrorContains(err, "--owner-phone must be an E.164 phone number")
}

func TestSynctechSMSFailedIdentitySave(t *testing.T) {
	markDaemonCLISubprocessForTest(t)
	cfg, st := openTestDaemonAnalyticsStore(t)
	if st.IsPostgreSQL() {
		t.Skip("SQLite trigger")
	}
	const phone = "4155551234"
	source, err := st.GetOrCreateSource(synctechsms.SourceType, phone)
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: "message", MessageType: "sms"})
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_normalized BEFORE INSERT ON account_identities WHEN NEW.address = '+14155551234' BEGIN SELECT RAISE(ABORT, 'save failed'); END`)
	require.NoError(t, err)
	input := filepath.Join(t.TempDir(), "sms.xml")
	require.NoError(t, os.WriteFile(input, []byte(`<smses count="0"/>`), 0o600))
	cmd := newTestRootCmd()
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	cmd.AddCommand(newImportSynctechSMSCmd())
	cmd.SetArgs([]string{"import-synctech-sms", input, "--owner-phone", phone})
	require.NoError(t, cmd.Execute())
	ids, err := st.ListAccountIdentities(source.ID)
	require.NoError(t, err)
	require.Empty(t, ids)
}
