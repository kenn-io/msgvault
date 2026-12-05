package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
)

func TestDirectoryImportReportsOmittedPaths(t *testing.T) {
	for _, format := range []string{"eml", "maildir"} {
		t.Run(format, func(t *testing.T) {
			cfg := lifecycleTestConfig(t.TempDir())
			t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
			cmd := newImportRawDirectoryCommand(format, func(context.Context, *store.Store, string, importer.EMLImportOptions) (*importer.EMLImportSummary, error) {
				return &importer.EMLImportSummary{Errors: 4, HardErrors: true, NotImported: []importer.DirectoryImportFailure{
					{Path: "/mail/one", Cause: "disk full"}, {Path: "/mail/two", Cause: "permission denied"}, {Path: "/mail/three", Cause: "couldn't read file"},
				}}, nil
			})
			var out bytes.Buffer
			cmd.SetContext(withStoreResolverConfig(t, cfg))
			cmd.SetOut(&out)
			cmd.SetArgs([]string{"/mail", "--identifier", "user@example.com"})
			require.Error(t, cmd.Execute())
			assert.Contains(t, out.String(), "Not imported:\n  /mail/one: disk full\n  /mail/two: permission denied\n  /mail/three: couldn't read file\n  and 1 more")
		})
	}
}

func TestImportMaildirCommandArchivesMail(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dataDir := t.TempDir()
	testCfg := lifecycleTestConfig(dataDir)
	testCtx := withStoreResolverConfig(t, testCfg)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	root := filepath.Join(dataDir, "mail")
	for _, dir := range []string{"new", "cur", "tmp"} {
		require.NoError(os.MkdirAll(filepath.Join(root, dir), 0700))
	}
	require.NoError(os.WriteFile(filepath.Join(root, "new", "one"), []byte("From: alice@example.com\r\nSubject: Maildir CLI\r\n\r\nbody"), 0600))
	command := newImportMaildirCommand()
	command.SetContext(testCtx)
	command.SetOut(io.Discard)
	command.SetErr(io.Discard)
	command.SetArgs([]string{root, "--identifier", "alice@example.com"})
	require.NoError(command.Execute())
	st, err := store.Open(testCfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	var subject, sourceType string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT m.subject,s.source_type FROM messages m JOIN sources s ON s.id=m.source_id`).Scan(&subject, &sourceType))
	assert.Equal("Maildir CLI", subject)
	assert.Equal("maildir", sourceType)
}
