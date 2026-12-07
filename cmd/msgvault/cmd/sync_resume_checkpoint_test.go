//go:build !windows

package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

// This walks the built CLI, daemon stream, child process, Gmail client and checkpoint.
func TestInterruptedSyncCopiedCommandResumesCheckpoint(t *testing.T) {
	binary := e2eBinary(t)
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	query := "subject:first\nsecond\x1b[31m 'quoted' $HOME;echo\n"
	secondPage := make(chan struct{}, 1)
	type searchRequest struct{ query, token string }
	var queries []searchRequest
	var queriesMu sync.Mutex
	var pageRequests atomic.Int32
	startFakeGmail(ctx, t, root, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/gmail/v1/users/me/profile":
			_, _ = io.WriteString(w, `{"emailAddress":"reader@example.test","messagesTotal":2,"historyId":"1000"}`)
		case "/gmail/v1/users/me/labels":
			_, _ = io.WriteString(w, `{"labels":[]}`)
		case "/gmail/v1/users/me/messages":
			queriesMu.Lock()
			queries = append(queries, searchRequest{r.URL.Query().Get("q"), r.URL.Query().Get("pageToken")})
			queriesMu.Unlock()
			if r.URL.Query().Get("pageToken") == "" {
				_, _ = io.WriteString(w, `{"messages":[{"id":"one","threadId":"one"}],"nextPageToken":"page_1","resultSizeEstimate":2}`)
			} else if pageRequests.Add(1) == 1 {
				secondPage <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-ctx.Done():
				}
			} else {
				_, _ = io.WriteString(w, `{"messages":[{"id":"two","threadId":"two"}],"resultSizeEstimate":2}`)
			}
		case "/gmail/v1/users/me/messages/one", "/gmail/v1/users/me/messages/two":
			id := filepath.Base(r.URL.Path)
			data := base64.RawURLEncoding.EncodeToString(testemail.NewMessage().Bytes())
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "threadId": id, "raw": data, "internalDate": "1700000000000", "historyId": "1000"})
		default:
			http.Error(w, "unexpected provider request", http.StatusNotFound)
		}
	}))
	daemon := newE2EDaemon(t, binary, root)
	st := daemon.store
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	require.NoError(t, err)
	done := make(chan struct{}, 2)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/cli/sync-full" {
			defer func() { done <- struct{}{} }()
		}
		daemon.router.ServeHTTP(w, r)
	}))
	t.Cleanup(httpServer.Close)
	cliHome := e2eCLIHome(t, root, httpServer.URL)
	cli := exec.CommandContext(ctx, binary, "--home", cliHome, "sync-full", "--no-build-cache", "--query", query, "reader@example.test")
	var stdout, stderr bytes.Buffer
	cli.Stdout, cli.Stderr = &stdout, &stderr
	require.NoError(t, cli.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cli.Process.Kill()
			_ = cli.Wait()
		}
	}()
	select {
	case <-secondPage:
	case <-ctx.Done():
		require.FailNow(t, "provider did not receive the second page")
	}
	require.NoError(t, cli.Process.Signal(os.Interrupt))
	err = cli.Wait()
	waited = true
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	require.Equal(t, 130, exitErr.ExitCode(), "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "daemon sync handler did not finish")
	}
	checkpoint, err := st.GetLatestCheckpointedSyncContext(ctx, source.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, checkpoint.Status)
	require.Equal(t, "page_1", checkpoint.CursorBefore.String)
	require.Equal(t, int64(1), checkpoint.MessagesProcessed)
	lines := strings.Split(stderr.String(), "\n")
	var copied string
	for i, line := range lines {
		if strings.Contains(line, "Sync interrupted. To run it again, run:") && i+1 < len(lines) {
			copied = strings.TrimSpace(lines[i+1])
		}
	}
	require.NotEmpty(t, copied, "%s", stderr.String())
	require.Contains(t, copied, cliHome, "%s", stderr.String())
	replay := exec.CommandContext(ctx, "sh", "-c", copied)
	output, err := replay.CombinedOutput()
	require.NoError(t, err, "%s", output)
	select {
	case <-done:
	case <-ctx.Done():
		require.FailNow(t, "replayed sync handler did not finish")
	}
	var tokens []string
	queriesMu.Lock()
	defer queriesMu.Unlock()
	for _, request := range queries {
		assert.Equal(t, query, request.query)
		tokens = append(tokens, request.token)
	}
	assert.Equal(t, []string{"", "page_1", "page_1"}, tokens)
	count, err := st.CountMessagesForSourceContext(ctx, source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), count)
	assert.Equal(t, int32(2), pageRequests.Load())
}
