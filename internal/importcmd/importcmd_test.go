package importcmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestResolveSignalInput(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "database.sqlite")
	require.NoError(os.WriteFile(dbPath, []byte("db"), 0o600))
	otherFiles := t.TempDir()

	gotDB, gotFiles, err := resolveSignalInput(dir, "")
	require.NoError(err)
	assert.Equal(dbPath, gotDB)
	assert.Equal(dir, gotFiles)

	gotDB, gotFiles, err = resolveSignalInput(dbPath, otherFiles)
	require.NoError(err)
	assert.Equal(dbPath, gotDB)
	assert.Equal(otherFiles, gotFiles)

	_, _, err = resolveSignalInput(t.TempDir(), "")
	require.ErrorContains(err, "no database.sqlite")
	_, _, err = resolveSignalInput(dbPath, filepath.Join(dir, "missing"))
	require.ErrorContains(err, "attachments directory not found")
}

func TestSlackdumpMediaPolicyPreservesWorkspaceRulesAndOverridesOnlySize(t *testing.T) {
	cfg := config.NewDefaultConfig()
	disabled := false
	cfg.Slack = config.SlackConfig{
		Media:                &disabled,
		MediaScope:           "direct",
		MediaMaxParticipants: 4,
		MaxMediaMB:           11,
		AccountsConfig:       map[string]config.MediaAccountConfig{"T001": {MaxMediaMB: 7}},
	}
	want := attachmentpolicy.Policy{
		Scope:           attachmentpolicy.ScopeDirect,
		MaxParticipants: 4,
		MaxBytes:        7 << 20,
		DisabledReason:  attachmentpolicy.SkipPolicyScope,
	}
	assert.Equal(t, want, slackdumpMediaPolicy("T001", 0, cfg))
	want.MaxBytes = 3 << 20
	assert.Equal(t, want, slackdumpMediaPolicy("T001", 3, cfg))
}

func iMessageSummary(summary imessage.ImportSummary, opts IMessageOptions) string {
	var out bytes.Buffer
	Archive{Out: &out}.printIMessageSummary(&summary, time.Now(), opts)
	return out.String()
}

func TestIMessageSummaryReportsCountersAndClearedDates(t *testing.T) {
	assert := assert.New(t)
	output := iMessageSummary(imessage.ImportSummary{BodiesUndecoded: 2, DatesCleared: 2, MessagesImported: 3, MessagesAdded: 1, MessagesUpdated: 2}, IMessageOptions{})
	assert.Contains(output, "  Unreadable text:  2 errors\n")
	assert.Contains(output, "  Dates cleared:    2\n")
	assert.Contains(output, "3 imported, 1 added, 2 updated")
	assert.NotContains(iMessageSummary(imessage.ImportSummary{}, IMessageOptions{}), "Dates cleared")
	assert.Contains(iMessageSummary(imessage.ImportSummary{BodiesUndecoded: 1}, IMessageOptions{}), "  Unreadable text:  1 error\n")
}

func TestIMessageSummaryPointsAtMessagesRootForCustomDatabase(t *testing.T) {
	assert := assert.New(t)
	unavailable := imessage.ImportSummary{AttachmentsUnavailable: 1}
	skipped := imessage.ImportSummary{AttachmentsSkipped: 1}
	custom := IMessageOptions{DBPath: "/copy/chat.db"}
	withRoot := IMessageOptions{DBPath: "/copy/chat.db", MessagesRoot: "/copy"}

	output := iMessageSummary(unavailable, custom)
	assert.Contains(output, "--messages-root")
	assert.Contains(output, "msgvault daemon restart")
	assert.NotContains(iMessageSummary(unavailable, IMessageOptions{}), "--messages-root")
	assert.Contains(iMessageSummary(skipped, custom), "--messages-root")
	assert.NotContains(iMessageSummary(skipped, withRoot), "--messages-root")
}

func TestPrintNotImportedListsThreeFilesUnderRoot(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("eml", "me@example.com")
	require.NoError(t, err)
	run, err := st.StartSync(source.ID, "import-eml")
	require.NoError(t, err)
	root := t.TempDir()
	for _, item := range []struct{ path, kind string }{
		{filepath.Join(root, "Inbox.mailbox", "a.eml"), "directory_read_error"},
		{filepath.Join(root, "Inbox.mailbox", "b.eml"), "directory_too_large+remote_image"},
		{filepath.Join(root, "Sent.mailbox", "c.eml"), "directory_attachment_remote_image"},
		{filepath.Join(root, "Sent.mailbox", "d.eml"), "directory_read_error"},
		{filepath.Join(t.TempDir(), "other.eml"), "directory_read_error"},
	} {
		require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: item.path, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: item.kind}))
	}
	var out bytes.Buffer

	require.NoError(t, Archive{Store: st, Out: &out}.printNotImported(t.Context(), source.ID, root))

	assert.Equal(t, "Not imported:\n"+
		"  "+filepath.Join("Inbox.mailbox", "a.eml")+": couldn't read the file\n"+
		"  "+filepath.Join("Inbox.mailbox", "b.eml")+": over the size limit\n"+
		"  "+filepath.Join("Sent.mailbox", "c.eml")+": missing attachments and images\n"+
		"  and 1 more\n", out.String())
}

func TestPrintImportResultKeepsFileNameOnOneASCIILine(t *testing.T) {
	name := "All mail\n\u2028 100% a=b.mbox"
	var out bytes.Buffer
	Archive{Out: &out}.printImportResult(filepath.Join("mail", name), 1240, true)
	line := strings.TrimSuffix(out.String(), "\n")
	assert.NotContains(t, line, "\n")
	for _, r := range line {
		assert.Less(t, r, rune(0x80), "non-ASCII rune in %q", line)
	}
	prefix := "Result: added=1240 with_errors=true file="
	require.True(t, strings.HasPrefix(line, prefix), line)
	file, err := url.PathUnescape(strings.TrimPrefix(line, prefix))
	require.NoError(t, err)
	assert.Equal(t, name, file)
}

func TestPrintPstSummary(t *testing.T) {
	const (
		restart     = "import the PST again with --no-resume and no --skip-folder"
		attachments = "Leave out --no-attachments"
		images      = "Turn on [sync] archive_remote_images"
		complete    = "Import complete."
		partial     = "Import complete (with errors)."
	)
	for _, tc := range []struct {
		name                    string
		summary                 importer.PstImportSummary
		cancelled               bool
		header                  string
		withErrors              bool
		restart, storage, image bool
	}{
		{name: "nothing left out", summary: importer.PstImportSummary{MessagesAdded: 2}, header: complete},
		{name: "counted error only", summary: importer.PstImportSummary{MessagesAdded: 2, Errors: 1}, header: partial, withErrors: true},
		{name: "hard errors only", summary: importer.PstImportSummary{MessagesAdded: 2, HardErrors: true}, header: partial, withErrors: true},
		{name: "message left out", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}}, header: partial, withErrors: true, restart: true},
		{name: "attachments missing", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsAttachments: true}, header: partial, withErrors: true, restart: true, storage: true},
		{name: "images missing", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsImages: true}, header: partial, withErrors: true, restart: true, storage: true, image: true},
		{name: "interrupted", summary: importer.PstImportSummary{MessagesAdded: 2, NotImported: []string{"a"}, NeedsImages: true}, cancelled: true, header: "Import interrupted. Run again to resume.", withErrors: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			Archive{Out: &out}.printPstSummary(tc.cancelled, "a.pst", &tc.summary, false)
			lines := strings.Split(out.String(), "\n")
			assert.Equal(t, tc.header, lines[0], "header")
			assert.Equal(t, fmt.Sprintf("Result: added=2 with_errors=%t file=a.pst", tc.withErrors), lines[1], "Result line")
			assert.Equal(t, tc.restart, bytes.Contains(out.Bytes(), []byte(restart)), "restart steps")
			assert.Equal(t, tc.storage, bytes.Contains(out.Bytes(), []byte(attachments)), "attachment storage")
			assert.Equal(t, tc.image, bytes.Contains(out.Bytes(), []byte(images)), "image archiving")
		})
	}
}

func TestInputNotFoundError(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing.mbox")
	_, statErr := os.Stat(missing)

	t.Run("missing input", func(t *testing.T) {
		cause := fmt.Errorf("export file: %w", statErr)
		got := InputNotFoundError(missing, cause)
		assert.Equal(t, `file not found: "missing.mbox": `+cause.Error(), got.Error())
		require.ErrorIs(t, got, fs.ErrNotExist)
	})

	t.Run("relative input opened by absolute path", func(t *testing.T) {
		t.Chdir(tmp)
		abs, err := filepath.Abs("gone.pst")
		require.NoError(t, err)
		_, openErr := os.Open(abs)
		got := InputNotFoundError("gone.pst", fmt.Errorf("fingerprint pst: %w", openErr))
		assert.True(t, strings.HasPrefix(got.Error(), `file not found: "gone.pst": fingerprint pst: open `), got.Error())
	})

	t.Run("path through a regular file", func(t *testing.T) {
		file := filepath.Join(tmp, "plain")
		require.NoError(t, os.WriteFile(file, nil, 0o600))
		under := filepath.Join(file, "x.mbox")
		_, err := os.Stat(under)
		assert.True(t, strings.HasPrefix(InputNotFoundError(under, err).Error(), `file not found: "x.mbox": `))
	})

	t.Run("other failures pass through", func(t *testing.T) {
		assert := assert.New(t)
		_, otherErr := os.Stat(filepath.Join(tmp, "imports", "x"))
		for name, err := range map[string]error{
			"different path":    fmt.Errorf("create extracted file: %w", otherErr),
			"permission denied": &fs.PathError{Op: "open", Path: missing, Err: fs.ErrPermission},
			"no path error":     fmt.Errorf("wrapped: %w", fs.ErrNotExist),
		} {
			assert.Same(err, InputNotFoundError(missing, err), name)
		}
	})

	t.Run("unix file names", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("backslash, newline, and quotes are not valid in Windows file names")
		}
		for path, name := range map[string]string{
			filepath.Join(tmp, `2026\backup.mbox`): `2026\backup.mbox`,
			filepath.Join(tmp, "a\nb.mbox"):        "a\nb.mbox",
			`"mail.mbox"`:                          `"mail.mbox"`,
		} {
			_, err := os.Stat(path)
			first, _, _ := strings.Cut(InputNotFoundError(path, err).Error(), ": stat ")
			quoted, ok := strings.CutPrefix(first, "file not found: ")
			require.True(t, ok, first)
			require.NotContains(t, quoted, "\n")
			var decoded string
			require.NoError(t, json.Unmarshal([]byte(quoted), &decoded))
			assert.Equal(t, name, decoded)
		}
	})
}
