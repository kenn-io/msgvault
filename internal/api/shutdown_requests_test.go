package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
)

func TestShutdownEndsAQueryInFlight(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	ended := make(chan error, 1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger: testLogger(),
		SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			close(started)
			<-ctx.Done() // a runaway query that only stops on cancellation
			ended <- context.Cause(ctx)
			return nil, nil, ctx.Err()
		},
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, queryEndpointPath, strings.NewReader(`{"sql":"SELECT 1"}`))
	req.Header.Set("Content-Type", "application/json")
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		srv.Router().ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "query runner never started")
	}

	require.NoError(t, srv.Shutdown(t.Context()))

	select {
	case cause := <-ended:
		require.ErrorIs(t, cause, errServerShuttingDown)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "shutdown left the read running")
	}
	<-returned
}

// serveForShutdownTest serves srv on a loopback listener and returns its URL.
// Shutdown waits for the requests of a listening server, which is what these
// tests observe.
func serveForShutdownTest(t *testing.T, srv *Server) string {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- srv.StartOnListener(listener) }()
	require.NoError(t, srv.WaitStarted(t.Context()))
	t.Cleanup(func() {
		// Ends what a failed test left running: a shutdown that gives up
		// waiting ends every request.
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stopCtx)
		assert.ErrorIs(t, <-served, http.ErrServerClosed)
	})
	return "http://" + listener.Addr().String()
}

// runCommandForShutdownTest asks the daemon to run a CLI command and returns
// the events it streamed back.
func runCommandForShutdownTest(t *testing.T, baseURL string, args ...string) <-chan string {
	t.Helper()
	body, err := json.Marshal(CLIRunRequest{Args: args})
	require.NoError(t, err)
	events := make(chan string, 1)
	go func() {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, baseURL+cliRunEndpointPath, bytes.NewReader(body))
		if !assert.NoError(t, err) {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			events <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		streamed, _ := io.ReadAll(resp.Body)
		events <- string(streamed)
	}()
	return events
}

func TestShutdownEndsACommandThatChangesTheArchiveAtOnce(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	ended := make(chan error, 1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger: testLogger(),
		Store: &mockStore{runFunc: func(ctx context.Context, _ CLIRunRequest, _ func(CLIRunEvent) error) error {
			close(started)
			<-ctx.Done() // an import that only stops on cancellation
			ended <- context.Cause(ctx)
			return ctx.Err()
		}},
		// No grace period ends during the test, so only the shutdown itself
		// can end the command.
		ShutdownReadGrace: time.Hour,
	})
	events := runCommandForShutdownTest(t, serveForShutdownTest(t, srv), "import-mbox", "reader@example.test", "export.mbox")
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the command never started")
	}

	// Bounded, so a shutdown that waits for the command fails the test.
	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, srv.Shutdown(stopCtx), "the shutdown waited for the command")

	require.ErrorIs(t, <-ended, errServerShuttingDown)
	assert.Contains(t, <-events, `"type":"error"`, "the caller is told the command did not finish")
}

func TestShutdownLetsACommandThatOnlyReadsFinishInTheGracePeriod(t *testing.T) {
	t.Parallel()
	started := make(chan string, 2)
	changeEnded := make(chan struct{})
	finishRead := make(chan struct{})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger: testLogger(),
		Store: &mockStore{runFunc: func(ctx context.Context, req CLIRunRequest, _ func(CLIRunEvent) error) error {
			started <- req.Args[0]
			if req.Args[0] == "import-mbox" {
				<-ctx.Done()
				close(changeEnded)
				return ctx.Err()
			}
			<-finishRead
			return ctx.Err()
		}},
		ShutdownReadGrace: time.Hour,
	})
	baseURL := serveForShutdownTest(t, srv)
	readEvents := runCommandForShutdownTest(t, baseURL, "list-folders", "reader@example.test")
	runCommandForShutdownTest(t, baseURL, "import-mbox", "reader@example.test", "export.mbox")
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "the commands never started")
		}
	}

	stopCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- srv.Shutdown(stopCtx) }()
	// The shutdown has begun once it has ended the import.
	select {
	case <-changeEnded:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the shutdown never ended the import")
	}
	close(finishRead)

	require.NoError(t, <-stopped)
	assert.Contains(t, <-readEvents, `"type":"complete"`, "the shutdown ended a read inside its grace period")
}

// A handler blocked on its connection does not see a cancelled context, so
// the end of the grace period must also end the reads and writes of the
// connection.
func TestShutdownEndsARequestBlockedOnItsConnection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		request string
		handle  func(http.ResponseWriter, *http.Request) error
	}{
		{
			name:    "a download whose client stopped reading",
			request: "GET /api/v1/files/1/content HTTP/1.1\r\nHost: daemon\r\n\r\n",
			handle: func(w http.ResponseWriter, _ *http.Request) error {
				chunk := make([]byte, 64<<10)
				for {
					if _, err := w.Write(chunk); err != nil {
						return err
					}
				}
			},
		},
		{
			name:    "an upload whose client stopped sending",
			request: "POST /api/v1/meetings/import HTTP/1.1\r\nHost: daemon\r\nContent-Length: 1024\r\n\r\nstart",
			handle: func(_ http.ResponseWriter, r *http.Request) error {
				_, err := io.Copy(io.Discard, r.Body)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Logger: testLogger(),
			})
			entered := make(chan struct{})
			returned := make(chan error, 1)
			// The handlers ignore the request context, as a copy to or from
			// the connection does.
			daemon := httptest.NewServer(srv.shutdownRequestsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				returned <- tc.handle(w, r)
			})))
			t.Cleanup(daemon.Close)
			client, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", daemon.Listener.Addr().String())
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			_, err = io.WriteString(client, tc.request)
			require.NoError(t, err)
			<-entered

			require.NoError(t, srv.Shutdown(t.Context()))

			select {
			case err := <-returned:
				require.ErrorIs(t, err, os.ErrDeadlineExceeded)
			case <-time.After(10 * time.Second):
				require.FailNow(t, "the request outlived the shutdown")
			}
		})
	}
}
