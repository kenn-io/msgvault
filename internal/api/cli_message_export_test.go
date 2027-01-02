package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"testing/synctest"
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
				w := &stalledRecorder{ResponseRecorder: httptest.NewRecorder(), stalled: stalled}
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

// slowRecorder is a client that takes a while for each write, and it cuts
// the connection when a deadline has passed.
type slowRecorder struct {
	deadlineClearingRecorder

	wait func()
}

func (w *slowRecorder) Write(data []byte) (int, error) {
	w.wait()
	if deadline := w.writeDeadlines[len(w.writeDeadlines)-1]; !time.Now().Before(deadline) {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := w.ResponseRecorder.Write(data)
	return n, err //nolint:wrapcheck // The recorder never fails.
}

func TestExportLimitAppliesToEachWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		perWrite := exportStallLimit - time.Second
		w := &slowRecorder{ResponseRecorder: httptest.NewRecorder(), wait: func() { time.Sleep(perWrite) }}
		stream := &progressWriter{w: w, controller: http.NewResponseController(w)}
		for range 5 {
			_, err := stream.Write([]byte("x"))
			require.NoError(t, err, "a slow client that keeps reading must get the whole export")
		}
		assert.Equal(t, "xxxxx", w.Body.String())
		perWrite = exportStallLimit
		_, err := stream.Write([]byte("x"))
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	})
}

func TestRemoteMessageExportsAreLimited(t *testing.T) {
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}, Server: config.ServerConfig{
		APIKey: "owner-key", RemoteClients: []config.RemoteClientConfig{{ClientID: "reader", APIKey: "reader-key"}},
	}}, Store: st, Logger: testLogger()})
	require.True(t, srv.messageExportSlots.TryAcquire(1))
	status := func(t *testing.T, key string) int {
		t.Helper()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/messages/export?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z", nil)
		r.RemoteAddr = "127.0.0.1:4242"
		r.Header.Set("X-Api-Key", key)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w.Code
	}
	assert.Equal(t, http.StatusOK, status(t, "owner-key"))
	// The remote request waits for a free place and never reaches the database.
	synctest.Test(t, func(t *testing.T) {
		assert.Equal(t, http.StatusTooManyRequests, status(t, "reader-key"))
	})
}

func TestMessageExportUnknownAndEmptyPerson(t *testing.T) {
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}},
		Store:  st,
		Logger: testLogger(),
	})

	// Unknown person ID returns 404 person_not_found rather than 500.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/cli/messages/export?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z&person_id=999999", nil)
	rec := httptest.NewRecorder()
	srv.handleCLIMessageExport(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"person_not_found"`)

	// Existing person with no bound participants returns 200 with an empty stream.
	var personID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`), "empty-export-person").Scan(&personID))
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/cli/messages/export?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z&person_id=%d", personID), nil)
	rec = httptest.NewRecorder()
	srv.handleCLIMessageExport(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), `"complete"`)
	assert.Contains(t, rec.Body.String(), fmt.Sprintf(`"person_id":%d`, personID))
}
