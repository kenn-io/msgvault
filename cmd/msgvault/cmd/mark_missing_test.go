package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

// The owner has to see which messages a run hides, because a later gc removes
// them for good.
func TestMarkMissingNamesTheMessages(t *testing.T) {
	useRealCacheRebuild(t)
	cfg := lifecycleTestConfig(t.TempDir())
	ctx := withStoreResolverConfig(t, cfg)
	markDaemonCLISubprocessForTest(t)

	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	for i := range 22 {
		raw := fmt.Sprintf("From: alice@example.com\r\nTo: bob@example.com\r\nDate: Thu, 05 Mar 2026 12:00:00 +0000\r\nSubject: note-%02d\x1b[2J\r\nMessage-ID: <n%d@example.com>\r\n\r\nBody.\r\n", i, i)
		require.NoError(t, os.WriteFile(filepath.Join(root, "new", fmt.Sprintf("n%02d", i)), []byte(raw), 0o600))
	}
	_, err := importer.ImportMaildir(t.Context(), st, root, importer.MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("maildir", "alice@example.com")
	require.NoError(t, err)
	require.NoError(t, st.Close())
	_, err = cachebuild.Build(t.Context(), cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(t, err)

	listing := filepath.Join(t.TempDir(), "present.txt")
	require.NoError(t, os.WriteFile(listing, []byte("id:n0@example.com\n"), 0o600))
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newMarkMissingCmd()
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{listing, "--source-id", strconv.FormatInt(src.ID, 10)}, args...))
		err := cmd.ExecuteContext(ctx)
		return out.String(), err
	}
	marked := func() (n int) {
		st, err := store.Open(cfg.DatabaseDSN())
		require.NoError(t, err)
		defer func() { _ = st.Close() }()
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NOT NULL`).Scan(&n))
		return n
	}

	out, err := run()
	require.ErrorIs(t, err, importer.ErrTooManyMissing)
	assert.Contains(t, out, "and 1 more")
	assert.Zero(t, marked())

	out, err = run("--dry-run", "--max-fraction=1")
	require.NoError(t, err)
	assert.Contains(t, out, "maildir alice@example.com")
	assert.Equal(t, 21, strings.Count(out, "2026-03-05  note-"), "a dry run names every message")
	assert.NotContains(t, out, "note-00")
	assert.NotContains(t, out, "\x1b", "a subject cannot control the terminal")
	assert.Zero(t, marked())

	out, err = run("--max-fraction=1")
	require.NoError(t, err)
	assert.Contains(t, out, "and 1 more")
	assert.Contains(t, out, "22 live messages (0 without a usable Message-ID); marked 21 deleted, restored 0")
	assert.Equal(t, 21, marked())

	engine, err := analytics.Open(t.Context(), cfg.AnalyticsDir(), "", nil)
	require.NoError(t, err)
	result, err := engine.QuerySQL(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_from_source_at IS NULL`)
	require.NoError(t, errors.Join(err, engine.Close()))
	require.Len(t, result.Rows, 1)
	assert.EqualValues(t, 1, result.Rows[0][0], "views built from the cache stop counting the marked messages")
}
