package cmd

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/testutil/storetest"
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
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.Execute(), "Execute")
	require.NotContains(t, out.String(), "attachments left out")
	out.Reset()
	require.NoError(t, os.WriteFile(input, []byte(largeMMSBackup()), 0o600))
	require.NoError(t, cmd.Execute())
	require.Contains(t, out.String(), "Messages with attachments left out for being over 25 MiB: 1")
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

func largeMMSBackup() string {
	var xml strings.Builder
	xml.WriteString(`<smses count="7"><sms address="+15551234567" date="1717214400000" type="1" body="first"/><mms date="1717214460000" msg_box="1" m_id="video"><parts><part ct="video/mp4" cl="video.mp4" data="`)
	xml.WriteString(base64.StdEncoding.EncodeToString(make([]byte, 26<<20)))
	xml.WriteString(`"/></parts><addrs><addr address="+15551234567" type="137"/></addrs></mms>`)
	for n := range 5 {
		fmt.Fprintf(&xml, `<sms address="+15551234567" date="%d" type="1" body="later %d"/>`, 1717214500000+n, n)
	}
	xml.WriteString("</smses>")
	return xml.String()
}

func TestSynctechLargeMMSBackup(t *testing.T) {
	backup := largeMMSBackup()
	for _, mode := range []string{"file", "drive"} {
		t.Run(mode, func(t *testing.T) {
			st := storetest.New(t).Store
			opts := synctechsms.ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), IncludeSMS: true, IncludeMMS: true, IncludeAttachments: true}
			imp := synctechsms.NewImporter(st, opts)
			src, err := st.GetOrCreateSource(synctechsms.SourceType, opts.OwnerPhone)
			require.NoError(t, err)
			dir := t.TempDir()
			path := filepath.Join(dir, "sms.xml")
			run := func() (synctechsms.ImportSummary, error) { return imp.ImportPath(t.Context(), path) }
			if mode == "drive" {
				client := fakeSynctechDriveClient{downloads: map[string]string{"first": backup, "second": backup + "\n"}}
				for _, id := range []string{"first", "second"} {
					client.files = append(client.files, synctechsms.DriveFile{ID: id, Name: id + ".xml", Checksum: id, ModifiedTime: time.Now().Add(-time.Hour)})
				}
				run = func() (synctechsms.ImportSummary, error) {
					return imp.ImportDriveFolder(t.Context(), client, src.ID, "folder", "1m", dir)
				}
			} else {
				require.NoError(t, os.WriteFile(path, []byte(backup), 0o600))
			}
			summary, err := run()
			require.NoError(t, err)
			require.Equal(t, 6, summary.SMSImported)
			require.Equal(t, 1, summary.MMSImported)
			require.Equal(t, 1, summary.AttachmentsTooLarge)
			require.Len(t, summary.MessageIDs, 7)
			require.Equal(t, store.SyncStatusCompleted, getOnlySyncRun(t, st, src.ID).Status)
			refs, err := st.MessageMIMEAttachmentsContext(t.Context(), summary.MessageIDs[1])
			require.NoError(t, err)
			require.Len(t, refs, 1)
			require.Equal(t, attachmentpolicy.StateSkipped, refs[0].State)
			require.Equal(t, attachmentpolicy.SkipSizeCap, refs[0].SkipReason)
			require.Equal(t, "video.mp4", refs[0].Filename)
			require.Equal(t, "video/mp4", refs[0].MimeType)
			require.Equal(t, 26<<20, refs[0].Size)
			require.Empty(t, refs[0].ContentHash)
			require.Empty(t, refs[0].StoragePath)
			check := func() {
				t.Helper()
				assertSourceMessageCount(t, st, src.ID, 7)
				pending, err := st.SummarizeUnresolved(t.Context(), src.ID)
				require.NoError(t, err)
				require.Equal(t, []store.UnresolvedItemGroup{{Cause: "attachments_too_large", Count: 1, Examples: []string{"+15551234567 · 2024-06-01"}}}, pending.Groups)
			}
			check()
			if mode == "drive" {
				require.Equal(t, 2, summary.FilesImported)
			}
			summary, err = run()
			require.NoError(t, err)
			require.Empty(t, summary.MessageIDs)
			if mode == "drive" {
				require.Zero(t, summary.FilesSeen)
			} else {
				require.Equal(t, 1, summary.AttachmentsTooLarge)
			}
			check()
		})
	}
}
