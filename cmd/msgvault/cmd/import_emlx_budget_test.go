package cmd

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/mime"
)

// Both option literals must reach the real merge: losing either CLI value
// prevents the operator from completing this previously archived message.
func TestImportEmlxCommandBudgetRetry(t *testing.T) {
	for _, mode := range []string{"manual", "auto"} {
		t.Run(mode, func(t *testing.T) {
			r, a := require.New(t), assert.New(t)
			home, err := filepath.EvalSymlinks(t.TempDir())
			r.NoError(err)
			mail := filepath.Join(home, "Mail")
			const guid = "11111111-2222-3333-4444-555555555555"
			account := filepath.Join(mail, "V10", guid)
			mbox := filepath.Join(account, "Inbox.mbox")
			raw := emlxBudgetPartial()
			oldPart, newPart := bytes.Repeat([]byte("a"), 200), bytes.Repeat([]byte("b"), 200)
			emlxBudgetWriteFile(t, mbox, "1.partial.emlx", raw)
			emlxBudgetWritePart(t, mbox, "1", "2", "one.bin", oldPart)
			budget := int64(len(raw) + 350)
			f := newDaemonImportFixture(t)
			seed, err := importer.ImportEmlxDir(t.Context(), f.store, account, importer.EmlxImportOptions{
				Identifier: "owner@example.test", AttachmentsDir: f.cfg.AttachmentsDir(), MaxMessageBytes: budget,
			})
			r.NoError(err)
			r.False(seed.HardErrors, "seed must actually archive the first part")
			r.Equal(int64(1), seed.MessagesAdded)
			emlxBudgetWriteFile(t, mbox, "2.partial.emlx", raw)
			emlxBudgetWritePart(t, mbox, "2", "3", "two.bin", newPart)

			run := f.emlx(t)
			args := []string{account, "--identifier", "owner@example.test"}
			if mode == "auto" {
				args = []string{mail, "--accounts-db", emlxBudgetAccountsDB(t, home, guid)}
			}
			output, err := run(append(args, "--max-message-bytes", strconv.FormatInt(budget, 10))...)
			r.EqualError(err, "import completed with 1 error")
			a.Contains(output, "Import complete (with errors).")
			emlxBudgetCheckArchive(t, f, oldPart, nil, 1)

			largeArgs := slices.Concat(args, []string{"--max-message-bytes", strconv.Itoa(len(raw) + 700)})
			_, err = run(largeArgs...)
			r.NoError(err, "a larger operator limit must complete the preserved-parts merge")
			emlxBudgetCheckArchive(t, f, oldPart, newPart, 2)
			output, err = run(largeArgs...)
			r.NoError(err)
			if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
				a.Contains(output, "Unchanged:      2 files (content reads avoided)")
			}
		})
	}
}

func TestImportEmlxCommandBudgetInvalidBeforeImport(t *testing.T) {
	f := newDaemonImportFixture(t)
	for _, value := range []string{"0", "-1", "9223372036854775807"} {
		_, err := f.emlx(t)("--identifier=owner@example.test", "--max-message-bytes="+value, t.TempDir())
		require.ErrorContains(t, err, "--max-message-bytes must be positive and at most 9223372036854775806 bytes")
	}
	assert.Zero(t, f.count(t, "sources"))
}

func TestImportEmlxCommandBudgetForwarding(t *testing.T) {
	for _, value := range []string{"4096", "9223372036854775806"} {
		t.Run(value, func(t *testing.T) {
			r, a := require.New(t), assert.New(t)
			command := newImportEmlxCmd(forwardImport)
			r.NoError(command.ParseFlags([]string{"--max-message-bytes", value}), "operator flag must be accepted")
			args, err := daemonCLIArgsFromCobra(command, []string{"Mail"})
			r.NoError(err)
			a.Equal([]string{"import-emlx", "--max-message-bytes=" + value, "Mail"}, args)
		})
	}
}

func TestImportEmlxCommandBudgetInvalidBeforeForwarding(t *testing.T) {
	for _, value := range []string{"0", "-1", "9223372036854775807"} {
		t.Run(value, func(t *testing.T) {
			server, requests := newDaemonCLIRunnerTestServer(t, nil, `{"type":"complete"}`)
			command := newImportEmlxCmd(forwardImport)
			command.SetContext(configureRemoteDaemonForTest(t, server.URL))
			command.SetArgs([]string{"--max-message-bytes=" + value, "Mail"})
			require.ErrorContains(t, command.Execute(), "--max-message-bytes must be positive and at most 9223372036854775806 bytes")
			assert.Zero(t, requests.Load(), "invalid values must fail in the caller before daemon forwarding")
		})
	}
}

// emlx runs the import with its output streams combined.
func (f *daemonImportFixture) emlx(t *testing.T) func(...string) (string, error) {
	t.Helper()
	return func(args ...string) (string, error) {
		stdout, stderr, err := f.run(t.Context(), append([]string{"import-emlx", "--no-default-identity"}, args...)...)
		return stdout + stderr, err
	}
}

func emlxBudgetPartial() []byte {
	return []byte("From: sender@example.test\nTo: owner@example.test\nSubject: Budget recovery\nMessage-ID: <budget-cli@example.test>\nMIME-Version: 1.0\nContent-Type: multipart/mixed; boundary=\"=-b\"\n\n" +
		"--=-b\nContent-Type: text/plain; charset=utf-8\n\nbudgetrecoveryneedle\n\n" +
		"--=-b\nContent-Transfer-Encoding: base64\nContent-Disposition: attachment; filename=\"one.bin\"\nContent-Type: application/octet-stream\nX-Apple-Content-Length: 12\n\n\n" +
		"--=-b\nContent-Transfer-Encoding: base64\nContent-Disposition: attachment; filename=\"two.bin\"\nContent-Type: application/octet-stream\nX-Apple-Content-Length: 12\n\n\n--=-b--\n")
}

func emlxBudgetWriteFile(t *testing.T, mbox, name string, raw []byte) {
	t.Helper()
	r := require.New(t)
	dir := filepath.Join(mbox, "Messages")
	r.NoError(os.MkdirAll(dir, 0700))
	r.NoError(os.WriteFile(filepath.Join(dir, name), fmt.Appendf(nil, "%d\n%s", len(raw), raw), 0600))
}

func emlxBudgetWritePart(t *testing.T, mbox, occurrence, part, name string, content []byte) {
	t.Helper()
	r := require.New(t)
	dir := filepath.Join(mbox, "Attachments", occurrence, part)
	r.NoError(os.MkdirAll(dir, 0700))
	r.NoError(os.WriteFile(filepath.Join(dir, name), content, 0600))
}

func emlxBudgetAccountsDB(t *testing.T, home, guid string) string {
	t.Helper()
	r := require.New(t)
	path := filepath.Join(home, "Accounts4.sqlite")
	db, err := sql.Open("sqlite3", path)
	r.NoError(err)
	defer func() { r.NoError(db.Close()) }()
	_, err = db.ExecContext(t.Context(), `CREATE TABLE ZACCOUNT (Z_PK INTEGER PRIMARY KEY, ZIDENTIFIER TEXT, ZUSERNAME TEXT, ZACCOUNTDESCRIPTION TEXT, ZPARENTACCOUNT INTEGER)`)
	r.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO ZACCOUNT VALUES (1, ?, 'owner@example.test', 'Synthetic account', NULL)`, guid)
	r.NoError(err)
	return path
}

func emlxBudgetCheckArchive(t *testing.T, f *daemonImportFixture, oldPart, newPart []byte, completed int) {
	t.Helper()
	r, a := require.New(t), assert.New(t)
	st := f.store
	var mid int64
	r.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE rfc822_message_id = 'budget-cli@example.test'`).Scan(&mid))
	raw, err := st.GetMessageRawContext(t.Context(), mid)
	r.NoError(err)
	parsed, err := mime.Parse(raw)
	r.NoError(err)
	r.Len(parsed.Attachments, 2)
	a.Equal(oldPart, parsed.Attachments[0].Content)
	if newPart == nil {
		a.Empty(parsed.Attachments[1].Content)
	} else {
		a.Equal(newPart, parsed.Attachments[1].Content)
		for _, part := range parsed.Attachments {
			var path string
			r.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT storage_path FROM attachments WHERE message_id = ? AND filename = ? AND COALESCE(content_hash, '') <> ''`), mid, part.Filename).Scan(&path))
			blob, err := os.ReadFile(filepath.Join(f.cfg.AttachmentsDir(), filepath.FromSlash(path)))
			r.NoError(err)
			a.Equal(part.Content, blob)
		}
	}
	labels, err := st.MessageLabelIDsContext(t.Context(), mid)
	r.NoError(err)
	a.Len(labels, 1)
	_, indexed, err := st.SearchMessages("budgetrecoveryneedle", 0, 10)
	r.NoError(err)
	a.EqualValues(1, indexed)
	receipts := f.count(t, "source_import_items WHERE provider = 'emlx-occurrence' AND status = 'imported'")
	// Platforms without filesystem fingerprints still complete receipts; they
	// only lack the signature that lets a rerun skip content reads.
	a.Equal(completed, receipts)
}
