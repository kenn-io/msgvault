package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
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
	sched := scheduler.New(nil)
	t.Cleanup(func() { <-sched.Stop().Done() })
	finished := make(chan error, 1)
	require.NoError(sched.AddJob(scheduler.Job{Name: activityProjectionJob, Run: func(ctx context.Context) error {
		st, err := store.Open(testCfg.DatabaseDSN())
		if err == nil {
			var projector *activity.Projector
			projector, err = activity.NewProjector(st, activity.Options{Timezone: "UTC"})
			if err == nil {
				_, err = projector.RunOnce(ctx)
			}
			err = errors.Join(err, st.Close())
		}
		finished <- err
		return err
	}}))
	adapter := &storeAPIAdapter{embeddingsScheduler: sched}
	require.NoError(adapter.runCLICommandWithRunner(testCtx, api.CLIRunRequest{Args: []string{"import-maildir", root}}, nil,
		func(context.Context, []string, map[string]string, string, func(string, string) error) error {
			return command.Execute()
		}))
	select {
	case err := <-finished:
		require.NoError(err)
	case <-time.After(10 * time.Second):
		require.FailNow("activity projection was not queued")
	}
	st, err := store.Open(testCfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	var subject, sourceType string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT m.subject,s.source_type FROM messages m JOIN sources s ON s.id=m.source_id`).Scan(&subject, &sourceType))
	assert.Equal("Maildir CLI", subject)
	assert.Equal("maildir", sourceType)
	result, err := timeline.Build(t.Context(), timeline.Sources{Store: st, Location: time.UTC, Clock: func() time.Time { return time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC) }}, timeline.Request{Scope: timeline.Scope{Owner: true}})
	require.NoError(err)
	require.Len(result.History, 1)
	assert.Equal("2026-10-01", result.History[0].Time.Format(time.DateOnly))
}
