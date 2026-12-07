package api

import (
	"context"
	"net/http"
	"net/http/httptest"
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

func TestShutdownLeavesARequestThatMayChangeTheArchive(t *testing.T) {
	t.Parallel()
	// The tag and archive routes skip the operation gate for previews and
	// change the mailbox in their handler.
	for _, path := range []string{"/api/v1/cli/run", "/api/v1/messages/7/tags", "/api/v1/messages/7/archive"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Logger: testLogger(),
			})
			entered := make(chan struct{})
			release := make(chan struct{})
			ended := make(chan error, 1)
			handler := srv.shutdownReadsMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				close(entered)
				<-release
				ended <- r.Context().Err()
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{}`))
			go handler.ServeHTTP(httptest.NewRecorder(), req)
			<-entered

			require.NoError(t, srv.Shutdown(t.Context()))
			close(release)

			assert.NoError(t, <-ended, "shutdown ended a request whose caller is waiting on its result")
		})
	}
}
