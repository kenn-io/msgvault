package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
	"golang.org/x/sys/unix"
)

// An import that the daemon cancels part way must leave an archive that the
// same command completes: mail archived before the cancel is not added twice,
// and mail after it is not lost. This walks the daemon's command route, the
// child process of the built CLI, the Apple Mail importer and the archive.
func TestCancelledImportIsCompletedByRunningItAgain(t *testing.T) {
	binary := e2eBinary(t)
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	daemon := newE2EDaemon(t, binary, root)

	// A write lease on the second message file makes the kernel hold the child
	// when it opens that file, and send this process SIGIO. The child is then
	// stopped with exactly one message archived, however fast it runs.
	account := filepath.Join(root, "Mail", "V10", "11111111-2222-3333-4444-555555555555")
	messages := filepath.Join(account, "Inbox.mbox", "Messages")
	require.NoError(t, os.MkdirAll(messages, 0o700))
	for i, subject := range []string{"first", "second", "third"} {
		raw := testemail.NewMessage().Subject(subject).Header("Message-ID", "<"+subject+"@example.test>").Bytes()
		require.NoError(t, os.WriteFile(filepath.Join(messages, fmt.Sprintf("%d.emlx", i+1)), fmt.Appendf(nil, "%d\n%s", len(raw), raw), 0o600))
	}
	held, err := os.Open(filepath.Join(messages, "2.emlx"))
	require.NoError(t, err)
	defer func() { _ = held.Close() }()
	childOpened := make(chan os.Signal, 1)
	signal.Notify(childOpened, syscall.SIGIO)
	defer signal.Stop(childOpened)
	_, err = unix.FcntlInt(held.Fd(), unix.F_SETLEASE, unix.F_WRLCK)
	require.NoError(t, err, "take a write lease on the second message file")

	// The daemon ends a command by cancelling its request. Cancelling it here,
	// with the client still connected, keeps the command's output readable.
	cancels := make(chan context.CancelFunc, 2)
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		commandCtx, cancelCommand := context.WithCancel(r.Context())
		defer cancelCommand()
		cancels <- cancelCommand
		daemon.router.ServeHTTP(w, r.WithContext(commandCtx))
	}))
	t.Cleanup(httpServer.Close)
	body, err := json.Marshal(api.CLIRunRequest{Args: []string{"import-emlx", "--identifier", "reader@example.test", account}})
	require.NoError(t, err)
	runImport := func() <-chan string {
		output := make(chan string)
		go func() {
			defer close(output)
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+"/api/v1/cli/run", bytes.NewReader(body))
			if !assert.NoError(t, err) {
				return
			}
			request.Header.Set("Content-Type", "application/json")
			response, err := http.DefaultClient.Do(request)
			if !assert.NoError(t, err) {
				return
			}
			defer func() { _ = response.Body.Close() }()
			lines := bufio.NewScanner(response.Body)
			for lines.Scan() {
				var event api.CLIRunEvent
				if assert.NoError(t, json.Unmarshal(lines.Bytes(), &event), "%s", lines.Text()) {
					output <- event.Data + event.Error
				}
			}
			assert.NoError(t, lines.Err())
		}()
		return output
	}
	archived := func() []string {
		rows, err := daemon.store.DB().QueryContext(ctx, `SELECT subject FROM messages ORDER BY id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var subjects []string
		for rows.Next() {
			var subject string
			require.NoError(t, rows.Scan(&subject))
			subjects = append(subjects, subject)
		}
		require.NoError(t, rows.Err())
		return subjects
	}

	output := runImport()
	select {
	case <-childOpened:
	case <-ctx.Done():
		require.FailNow(t, "the import did not reach the second message")
	}
	require.Equal(t, []string{"first"}, archived())
	(<-cancels)()
	// The child has seen the cancel once it says so. Only then may it go on,
	// or it could archive the rest before the cancel reaches it.
	var cancelled strings.Builder
	for text := range output {
		cancelled.WriteString(text)
		if strings.Contains(cancelled.String(), "Interrupted. Saving checkpoint...") {
			break
		}
	}
	_, err = unix.FcntlInt(held.Fd(), unix.F_SETLEASE, unix.F_UNLCK)
	require.NoError(t, err)
	for text := range output {
		cancelled.WriteString(text)
	}
	require.Contains(t, cancelled.String(), "Interrupted. Saving checkpoint...")
	require.Equal(t, []string{"first"}, archived(), "%s", cancelled.String())

	var rerun strings.Builder
	for text := range runImport() {
		rerun.WriteString(text)
	}
	assert.Equal(t, []string{"first", "second", "third"}, archived(), "%s", rerun.String())
}
