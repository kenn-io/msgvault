//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/store"
)

// A deletion run that the user interrupts must continue at the message it had
// not finished: no message is trashed twice at the provider, and none is left
// behind. This walks the built CLI, the daemon's command route, the child
// process, the Gmail client and the deletion checkpoint.
func TestInterruptedDeleteStagedContinuesAtTheUnfinishedMessage(t *testing.T) {
	binary := e2eBinary(t)
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	// The provider holds the first request to trash "two" until the child
	// gives up on it, so the interrupt always arrives with "one" trashed and
	// "two" in flight.
	held := make(chan struct{}, 1)
	var trashMu sync.Mutex
	var trashRequests []string
	startFakeGmail(ctx, t, root, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/gmail/v1/users/me/messages/"), "/trash")
		if r.Method != http.MethodPost || !ok {
			http.Error(w, "unexpected provider request", http.StatusNotFound)
			return
		}
		trashMu.Lock()
		trashRequests = append(trashRequests, id)
		first := len(trashRequests) == 2
		trashMu.Unlock()
		if first {
			held <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "labelIds": []string{"TRASH"}})
	}))

	daemon := newE2EDaemon(t, binary, root)
	st := daemon.store
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(ctx, source.ID, "thread", "")
	require.NoError(t, err)
	gmailIDs := []string{"one", "two", "three"}
	for _, id := range gmailIDs {
		_, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: id, MessageType: "email"})
		require.NoError(t, err)
	}
	manager, err := deletion.NewManager(filepath.Join(daemon.config.Data.DataDir, "deletions"))
	require.NoError(t, err)
	staged := deletion.NewManifestForSource("interrupted run", gmailIDs, deletion.SourceReference{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier})
	require.NoError(t, manager.SaveManifest(staged))

	commandDone := make(chan struct{}, 2)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/cli/run" {
			defer func() { commandDone <- struct{}{} }()
		}
		daemon.router.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	cliHome := e2eCLIHome(t, root, httpServer.URL)

	// The environment variable is the user's consent to change the mailbox.
	t.Setenv(remoteDeleteEnvVar, "1")
	deleteStaged := func() *exec.Cmd {
		return exec.CommandContext(ctx, binary, "--home", cliHome, "delete-staged", "--yes")
	}
	cli := deleteStaged()
	var output bytes.Buffer
	cli.Stdout, cli.Stderr = &output, &output
	require.NoError(t, cli.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cli.Process.Kill()
			_ = cli.Wait()
		}
	}()
	select {
	case <-held:
	case <-ctx.Done():
		require.FailNow(t, "provider did not receive the second trash request", "%s", output.String())
	}
	require.NoError(t, cli.Process.Signal(os.Interrupt))
	_ = cli.Wait()
	waited = true
	select {
	case <-commandDone:
	case <-ctx.Done():
		require.FailNow(t, "daemon did not finish the interrupted command", "%s", output.String())
	}

	_, status, err := manager.GetManifestWithStatus(staged.ID)
	require.NoError(t, err)
	require.Equal(t, deletion.StatusInProgress, status, "%s", output.String())

	rerun, err := deleteStaged().CombinedOutput()
	require.NoError(t, err, "%s", rerun)
	select {
	case <-commandDone:
	case <-ctx.Done():
		require.FailNow(t, "daemon did not finish the second run")
	}

	trashMu.Lock()
	defer trashMu.Unlock()
	assert.Equal(t, []string{"one", "two", "two", "three"}, trashRequests)
	manifest, status, err := manager.GetManifestWithStatus(staged.ID)
	require.NoError(t, err)
	assert.Equal(t, deletion.StatusCompleted, status)
	assert.Equal(t, 3, manifest.Execution.Succeeded)
	assert.Zero(t, manifest.Execution.Failed)
	var deleted int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_id = ? AND deleted_from_source_at IS NOT NULL`, source.ID).Scan(&deleted))
	assert.Equal(t, 3, deleted)
}
