package api

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type rawErrEngine struct {
	query.Engine

	err error
}

func (e rawErrEngine) GetMessageRaw(context.Context, int64) ([]byte, error) {
	return nil, e.err
}

func TestHandleMessageInlineMissingMessageReturns404(t *testing.T) {
	t.Run("real store", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
			Store:  st,
			Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()),
			Logger: testLogger(),
		})
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/999999/inline?cid=a", nil)
		req.SetPathValue("id", "999999")
		rec := httptest.NewRecorder()
		srv.handleMessageInline(rec, req)
		require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"not_found"`)
	})

	for _, tc := range []struct {
		name        string
		err         error
		wantMessage string
	}{
		{name: "store not found", err: store.ErrMessageNotFound, wantMessage: "Message not found"},
		{name: "sql no rows", err: sql.ErrNoRows, wantMessage: "Message raw data not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
				Engine: rawErrEngine{err: tc.err},
				Logger: testLogger(),
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/999999/inline?cid=a", nil)
			req.SetPathValue("id", "999999")
			rec := httptest.NewRecorder()
			srv.handleMessageInline(rec, req)
			require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), `"not_found"`)
			assert.Contains(t, rec.Body.String(), tc.wantMessage)
		})
	}
}
