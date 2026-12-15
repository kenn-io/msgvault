package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/timeline"
)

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
	require.NoError(os.WriteFile(filepath.Join(root, "new", "one"), []byte("From: alice@example.com\r\nSubject: Maildir CLI\r\nDate: Thu, 01 Oct 2026 12:00:00 +0000\r\n\r\nbody"), 0600))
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
	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	result, err := timeline.Build(t.Context(), timeline.Sources{Store: st, Location: time.UTC, Clock: func() time.Time { return time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC) }}, timeline.Request{Scope: timeline.Scope{Owner: true}})
	require.NoError(err)
	require.NotEmpty(result.Days)
	assert.Equal("2026-10-01", result.Window.To)
}
