package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDeduplicateOutputFailureDoesNotHideMessages(t *testing.T) {
	binary := buildNativeCLI(t)
	previous := daemonCLIExecutableResolver
	daemonCLIExecutableResolver = func() (string, error) { return binary, nil }
	t.Cleanup(func() { daemonCLIExecutableResolver = previous })
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("[data]\ndata_dir = %q\n", dir)), 0600))
	cfg, err := config.Load(configPath, "")
	require.NoError(t, err)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	src, err := st.GetOrCreateSource("gmail", "user@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Subject")
	require.NoError(t, err)
	for _, id := range []string{"one", "two"} {
		messageID, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: id, RFC822MessageID: sql.NullString{String: "message@example.test", Valid: true}, MessageType: "email", SizeEstimate: 1000})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageRaw(messageID, []byte("Message-ID: <message@example.test>\r\n\r\nBody")))
	}
	deadline, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	ctx := testInvocationContext(deadline, cfg, invocationOptions{cfgFile: configPath, cfgFileChanged: true})
	outputErr := errors.New("output closed")
	var output strings.Builder
	seen, release := make(chan struct{}), make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- runDaemonCLISubprocessStreamWithEnv(ctx, []string{"deduplicate", "--yes", "--no-backup", "--delete-dups-from-source-server"}, nil, "", func(stream, data string) error {
			if stream == cliStreamStdout || stream == "dedup-undo" {
				output.WriteString(data)
				if strings.Contains(output.String(), "To undo:") {
					close(seen)
					select {
					case <-release:
					case <-ctx.Done():
						return ctx.Err()
					}
					return outputErr
				}
			}
			return nil
		})
	}()
	select {
	case <-seen:
	case err := <-result:
		require.NoError(t, err)
		require.FailNow(t, "undo output was not sent")
	case <-ctx.Done():
		require.NoError(t, ctx.Err())
	}
	var hidden int
	err = st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE deleted_at IS NOT NULL").Scan(&hidden)
	close(release)
	require.NoError(t, err)
	assert.Zero(t, hidden)
	err = <-result
	require.ErrorIs(t, err, outputErr)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM messages WHERE deleted_at IS NOT NULL").Scan(&hidden))
	assert.Zero(t, hidden)
}
