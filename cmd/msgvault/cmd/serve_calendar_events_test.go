package cmd

import (
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/testutil"
)

// Message 2 has the shape of a stored cancellation: no start in its metadata,
// only the original date in calendar_events.
func TestAllDayDatesThroughProductionAdapter(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	_, err := st.DB().ExecContext(t.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.test');
		INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'thread','email_thread');
		INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,metadata,sent_at,size_estimate) VALUES
		(1,1,'live',1,'calendar_event','{"start":"2026-10-31","all_day":true}','2026-10-31T00:00:00Z',0),
		(2,1,'cancelled',1,'calendar_event','{"status":"cancelled","all_day":true}','2026-11-03T00:00:00Z',0);
		INSERT INTO calendar_events(message_id,projection_version,content_hash,original_start_date) VALUES(2,4,'','2026-11-03')`)
	require.NoError(t, err)
	engine := analytics.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Engine: engine, Logger: slog.New(slog.DiscardHandler)})
	srv.SetAnalyticsEngine(engine, api.AnalyticsModeSQLFallback)
	call := func(method, target, body string, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		srv.Router().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
	}

	var entries api.ExploreHTTPResponse
	call(http.MethodPost, "/api/v1/explore", `{}`, &entries)
	require.Len(t, entries.Rows, 2)
	assert.Equal(t, "2026-11-03", entries.Rows[0].AllDayDate)
	assert.Equal(t, "2026-10-31", entries.Rows[1].AllDayDate)

	var thread api.ConversationResponse
	call(http.MethodGet, "/api/v1/conversations/1?anchor=2&before=1&after=0", "", &thread)
	require.Len(t, thread.Messages, 2)
	var single api.MessageDetail
	call(http.MethodGet, "/api/v1/messages/2", "", &single)
	stored, err := st.GetMessageContext(t.Context(), 2)
	require.NoError(t, err)

	require.NotNil(t, thread.Messages[0].Calendar)
	assert.Equal(t, new("2026-10-31"), thread.Messages[0].Calendar.Start)
	for _, calendar := range []any{thread.Messages[1].Calendar, single.Calendar, stored.Calendar} {
		encoded, err := json.Marshal(calendar)
		require.NoError(t, err)
		assert.JSONEq(t, `{"status":"cancelled","sequence":null,"start":"2026-11-03","end":null,"all_day":true,"time_zone":null,"ical_uid":null}`, string(encoded))
	}
}
