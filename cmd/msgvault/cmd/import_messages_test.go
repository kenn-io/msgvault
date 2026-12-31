package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMessagesCommandImportsFile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newDaemonImportFixture(t)
	dir := t.TempDir()
	photo := filepath.Join(dir, "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))
	line := func(externalID, extra string) string {
		return `{"source": {"identifier": "chat-log", "account_email": "user@example.com"}, ` +
			`"message": {"external_id": "` + externalID + `", "message_type": "chat_line", ` +
			`"conversation": {"external_id": "room-1"}, "sender": {"name": "Example Sender"}, ` +
			`"sent_at": "2026-11-07T10:00:00Z", "body_text": "hello"}` + extra + "}\n"
	}
	path := filepath.Join(dir, "messages.jsonl")
	require.NoError(os.WriteFile(path, []byte(
		line("m-1", `, "attachments": [{"path": `+strconv.Quote(photo)+`}]`)+line("m-2", "")), 0o600))

	out, _, err := f.run(t.Context(), "import-messages", path)
	require.NoError(err)
	assert.Contains(out, "chat-log: 2 created, 0 updated, 0 unchanged\n"+
		"Messages: 2 created, 0 updated, 0 unchanged, 0 lines skipped\n"+
		"Attachments: 1 stored, 0 not stored\n")

	require.NoError(os.WriteFile(path, []byte(line("m-1", "")+"not json\n"+line("m-3", "")), 0o600))
	out, errOut, err := f.run(t.Context(), "import-messages", path)
	require.ErrorContains(err, "1 line was not imported")
	assert.Contains(errOut, "line 2: ")
	assert.Contains(out, "Messages: 1 created, 0 updated, 1 unchanged, 1 line skipped\n")

	var attachments, messages int
	require.NoError(f.store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*), COUNT(DISTINCT message_id) FROM attachments`).Scan(&attachments, &messages))
	assert.Equal(1, attachments)
	assert.Equal(1, messages)
}

func TestImportMessagesCommandFirstInvocationWhileDaemonBuildsCache(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Server.APIPort = 0
	cfg.Vector.Enabled = false
	// The client resolves its own server key while the daemon starts MCP.
	clientCfg := *cfg
	t.Setenv(daemonStartupCacheBuildEnv, "")
	buildStarted := make(chan struct{})
	startBuild := make(chan struct{})
	buildRunning := make(chan struct{})
	var started, running sync.Once
	stubBuildCacheSubprocess(t, func(ctx context.Context, _ bool) error {
		started.Do(func() { close(buildStarted) })
		select {
		case <-startBuild:
		case <-ctx.Done():
			return ctx.Err()
		}
		running.Do(func() { close(buildRunning) })
		_, err := cachebuild.BuildAuto(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir())
		return err
	})

	serveCtx, cancelServe := context.WithCancel(t.Context())
	serveCommand := &cobra.Command{Use: serveCmd.Use}
	serveCommand.SetContext(testInvocationContext(serveCtx, cfg, invocationOptions{}))
	serveErr := make(chan error, 1)
	serveDone := make(chan error, 1)
	go func() {
		err := runServe(serveCommand, nil)
		serveErr <- err
		serveDone <- err
	}()
	t.Cleanup(func() {
		cancelServe()
		select {
		case err := <-serveDone:
			assert.NoError(err, "runServe")
		case <-time.After(10 * time.Second):
			assert.Fail("runServe did not stop after context cancellation")
		}
	})

	select {
	case <-buildStarted:
	case err := <-serveErr:
		require.FailNow("runServe exited before analytics cache build started", "%v", err)
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not start")
	}
	waitForServeHealth(t, cfg.Data.DataDir, serveErr)

	path := filepath.Join(t.TempDir(), "one.jsonl")
	require.NoError(os.WriteFile(path, []byte(
		`{"source":{"identifier":"north","account_email":"north@example.test"},`+
			`"message":{"external_id":"m-1","message_type":"chat_line",`+
			`"conversation":{"external_id":"room"},"sender":{"name":"Mira Vale"},`+
			`"sent_at":"2026-03-01T10:00:00Z","title":"North",`+
			`"body_text":"north marigold"}}`+"\n"), 0o600))

	previous := streamCacheBuild
	streamCacheBuild = func(ctx context.Context, _ buildCacheMode, _ func(api.CLICacheBuildEvent) error) error {
		_, err := cachebuild.BuildAuto(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir())
		return err
	}
	t.Cleanup(func() { streamCacheBuild = previous })
	cmd := newImportMessagesCmd(forwardImport)
	var out bytes.Buffer
	cmd.SetContext(testInvocationContext(t.Context(), &clientCfg, invocationOptions{}))
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard) // says so when it has to wait for the build
	cmd.SetArgs([]string{path})
	close(startBuild)
	select {
	case <-buildRunning:
	case <-time.After(serveLifecycleTestTimeout):
		require.FailNow("analytics cache build did not resume")
	}
	require.NoError(cmd.Execute())
	assert.Equal("north: 1 created, 0 updated, 0 unchanged\n"+
		"Messages: 1 created, 0 updated, 0 unchanged, 0 lines skipped\n", out.String())

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	var messages int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	assert.Equal(1, messages)
}
