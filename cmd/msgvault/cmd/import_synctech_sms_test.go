package cmd

import (
	"encoding/base64"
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
	"go.kenn.io/msgvault/internal/testutil"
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
	cmd.AddCommand(newImportSynctechSMSCmd(forwardImport))
	cmd.SetArgs([]string{"import-synctech-sms", dir})
	err := cmd.Execute()
	require.Error(t, err)
	require.ErrorContains(t, err, "--owner-phone is required")
}

func TestImportSynctechSMSCommandRuns(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	input := filepath.Join(t.TempDir(), "sms.xml")
	require.NoError(os.WriteFile(input, []byte(`<smses count="1"><sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1"/></smses>`), 0o600))
	stdout, stderr, err := f.run(t.Context(), "import-synctech-sms", "--owner-phone=+15550000001", input)
	require.NoError(err, stderr)
	require.Empty(stdout)
	require.Contains(stderr, "Imported 1 SMS")
	require.NotContains(stderr, "attachments left out")
	require.NoError(os.WriteFile(input, []byte(largeMMSBackup(synctechsms.DefaultMaxAttachmentBytes+1)), 0o600))
	_, stderr, err = f.run(t.Context(), "import-synctech-sms", "--owner-phone=+15550000001", input)
	require.NoError(err, stderr)
	require.Contains(stderr, "Messages with attachments left out for being over 25 MiB: 1")
}

func TestImportSynctechSMSNoBackup(t *testing.T) {
	f := newDaemonImportFixture(t)
	input := filepath.Join(t.TempDir(), "other.xml")
	require.NoError(t, os.WriteFile(input, []byte("<other/>"), 0600))
	for _, path := range []string{input, t.TempDir()} {
		_, _, err := f.run(t.Context(), "import-synctech-sms", "--owner-phone=+15550000001", path)
		require.ErrorContains(t, err, "no SMS Backup & Restore backup found in "+path)
	}
}

func TestSynctechSMSRejectsInvalidOwnerPhone(t *testing.T) {
	const want = "--owner-phone must be an E.164 phone number (e.g., +447700900000); if you imported before, pass the number exactly as shown by 'msgvault list-accounts'"
	phones := []string{"4155551234", "+1415-555-1234", "+0123456789", "+123", "+1234567890123456"}
	t.Run("import-synctech-sms", func(t *testing.T) {
		f := newDaemonImportFixture(t)
		for _, phone := range phones {
			_, _, err := f.run(t.Context(), "import-synctech-sms", "--owner-phone="+phone, "backup")
			require.ErrorContains(t, err, want, phone)
		}
		require.Zero(t, f.count(t, "sources"))
	})
	t.Run("add-synctech-sms-drive", func(t *testing.T) {
		markDaemonCLISubprocessForTest(t)
		cfg := config.NewDefaultConfig()
		cfg.HomeDir = t.TempDir()
		cfg.Data.DataDir = cfg.HomeDir
		for _, phone := range phones {
			cmd := newTestRootCmd()
			cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			cmd.AddCommand(newAddSynctechSMSDriveCmd())
			cmd.SetArgs([]string{"add-synctech-sms-drive", "backup", "--owner-phone", phone, "--folder-id", "folder", "--google-account", "user@example.com", "--skip-auth-for-test"})
			require.ErrorContains(t, cmd.Execute(), want, phone)
		}
	})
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
	testutil.SkipIfPostgres(t, "the Drive command opens the SQLite archive itself")
	f := newDaemonImportFixture(t)
	st := f.store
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
	_, stderr, err := f.run(t.Context(), "import-synctech-sms", "--owner-phone="+phone, input)
	require.NoError(t, err, stderr)
	require.Equal(t, 1, f.count(t, "sources"), "the old key must not become a second source")

	markDaemonCLISubprocessForTest(t)
	cmd := newTestRootCmd()
	cmd.SetContext(testInvocationContext(t.Context(), f.cfg, invocationOptions{}))
	cmd.AddCommand(newAddSynctechSMSDriveCmd())
	cmd.SetArgs([]string{"add-synctech-sms-drive", "pixel", "--folder-id", "folder", "--google-account", "user@example.com", "--skip-auth-for-test", "--owner-phone", phone})
	require.NoError(t, cmd.Execute())
	saved, err := config.Load(f.cfg.ConfigFilePath(), f.cfg.HomeDir)
	require.NoError(t, err)
	require.Equal(t, phone, saved.GetSynctechSMSSource("pixel").OwnerPhone)
}

func TestSynctechSMSRejectsEmptySourceOwnerPhone(t *testing.T) {
	f := newDaemonImportFixture(t)
	const phone = "4155551234"
	_, err := f.store.GetOrCreateSource(synctechsms.SourceType, phone)
	require.NoError(t, err)
	_, _, err = f.run(t.Context(), "import-synctech-sms", "--owner-phone="+phone, "backup")
	require.ErrorContains(t, err, "--owner-phone must be an E.164 phone number")
}

func largeMMSBackup(size int) string {
	var xml strings.Builder
	xml.WriteString(`<smses count="3"><sms address="+15551234567" date="1717214400000" type="1" body="first"/><mms date="1717214460000" msg_box="1" m_id="video"><parts><part ct="video/mp4" cl="video.mp4" data="`)
	xml.WriteString(base64.StdEncoding.EncodeToString(make([]byte, size)))
	xml.WriteString(`"/></parts><addrs><addr address="+15551234567" type="137"/></addrs></mms>`)
	xml.WriteString(`<sms address="+15551234567" date="1717214500000" type="1" body="later"/></smses>`)
	return xml.String()
}

func TestSynctechLargeMMSBackup(t *testing.T) {
	backup := largeMMSBackup(2)
	for _, mode := range []string{"file", "drive"} {
		t.Run(mode, func(t *testing.T) {
			st := storetest.New(t).Store
			opts := synctechsms.ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), MaxAttachmentBytes: 1, IncludeSMS: true, IncludeMMS: true, IncludeAttachments: true}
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
			require.Equal(t, 2, summary.SMSImported)
			require.Equal(t, 1, summary.MMSImported)
			require.Equal(t, 1, summary.AttachmentsTooLarge)
			require.Len(t, summary.MessageIDs, 3)
			require.Equal(t, store.SyncStatusCompleted, getOnlySyncRun(t, st, src.ID).Status)
			refs, err := st.MessageMIMEAttachmentsContext(t.Context(), summary.MessageIDs[1])
			require.NoError(t, err)
			require.Len(t, refs, 1)
			require.Equal(t, attachmentpolicy.StateSkipped, refs[0].State)
			require.Equal(t, attachmentpolicy.SkipSizeCap, refs[0].SkipReason)
			require.Equal(t, "video.mp4", refs[0].Filename)
			require.Equal(t, "video/mp4", refs[0].MimeType)
			require.Equal(t, 2, refs[0].Size)
			require.Empty(t, refs[0].ContentHash)
			require.Empty(t, refs[0].StoragePath)
			check := func() {
				t.Helper()
				assertSourceMessageCount(t, st, src.ID, 3)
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
