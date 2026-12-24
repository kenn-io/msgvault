package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/testutil"
)

// stalledRecorder is a client that does not read. A write to it lasts until its
// deadline.
type stalledRecorder struct {
	deadlineClearingRecorder

	stalled bool
}

func (w *stalledRecorder) Write(data []byte) (int, error) {
	if w.stalled {
		if len(w.writeDeadlines) == 0 || w.writeDeadlines[len(w.writeDeadlines)-1].IsZero() {
			return 0, assert.AnError // This write would never return.
		}
		return 0, os.ErrDeadlineExceeded
	}
	n, err := w.ResponseRecorder.Write(data)
	return n, err //nolint:wrapcheck // The recorder never fails.
}

func TestMessageExportEndsWhenTheClientStopsReading(t *testing.T) {
	const target = "/api/v1/cli/messages/export?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z"
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "reader@example.test")
	require.NoError(t, err)
	home := t.TempDir()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Server: config.ServerConfig{
		APIKey: "owner-key", RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: "reader-key"}},
	}}, Store: st, Logger: testLogger()})
	embedded := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger()})
	for _, tc := range []struct {
		name    string
		handler http.Handler
		request func() *http.Request
	}{
		{"remote client", srv.Router(), func() *http.Request {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
			r.RemoteAddr = "127.0.0.1:4242"
			r.Header.Set("X-Api-Key", "reader-key")
			return r
		}},
		{"host with a source scope", embedded.Handler(nil), func() *http.Request {
			return httptest.NewRequestWithContext(sourcescope.WithSourceIDs(t.Context(), []int64{source.ID}), http.MethodGet, target, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			for _, stalled := range []bool{true, false} {
				w := &stalledRecorder{deadlineClearingRecorder: deadlineClearingRecorder{ResponseRecorder: httptest.NewRecorder()}, stalled: stalled}
				tc.handler.ServeHTTP(w, tc.request())
				require.Equal(http.StatusOK, w.Code, w.Body.String())
				assert.Zero(st.DB().Stats().InUse, "the export must give its connection back")
				assert.True(srv.messageExportSlots.TryAcquire(remoteExportConcurrency))
				srv.messageExportSlots.Release(remoteExportConcurrency)
				require.NotEmpty(w.writeDeadlines)
				limited := false
				for _, deadline := range w.writeDeadlines {
					limited = limited || !deadline.IsZero()
				}
				assert.True(limited, "each write needs a deadline")
				if !stalled {
					assert.Contains(w.Body.String(), `"complete"`)
					assert.True(w.writeDeadlines[len(w.writeDeadlines)-1].IsZero(), "the deadline must not reach the next response")
				}
			}
		})
	}
}

func TestRemoteMessageExportsAreLimited(t *testing.T) {
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Server: config.ServerConfig{
		APIKey: "owner-key", RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: "reader-key"}},
	}}, Store: st, Logger: testLogger()})
	srv.routeSlotWait = time.Nanosecond
	require.True(t, srv.messageExportSlots.TryAcquire(remoteExportConcurrency))
	for key, want := range map[string]int{"reader-key": http.StatusTooManyRequests, "owner-key": http.StatusOK} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/messages/export?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z", nil)
		r.RemoteAddr = "127.0.0.1:4242"
		r.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		assert.Equal(t, want, w.Code, w.Body.String())
	}
}
