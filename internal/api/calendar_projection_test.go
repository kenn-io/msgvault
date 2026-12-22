package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// A cancellation recorded before any details were seen keeps every calendar
// field in the response, as null, so a client can tell unknown from false.
func TestHandleGetMessageCalendarProjection(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv, mock := newTestServerWithMockStore(t)
	status := "cancelled"
	mock.messages[0].MessageType = "calendar_event"
	mock.messages[0].Calendar = &store.CalendarProjection{Status: &status}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var resp map[string]any
	decoder := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	decoder.UseNumber()
	require.NoError(t, decoder.Decode(&resp))
	assert.Equal(map[string]any{"status": "cancelled", "sequence": nil, "start": nil, "end": nil, "all_day": nil, "time_zone": nil, "ical_uid": nil}, resp["calendar"])
}

func TestAllDayEventInExploreAndConversation(t *testing.T) {
	t.Parallel()
	srv, st, _ := liveExploreTestServer(t)
	srv.store = st
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET message_type = 'calendar_event',
		metadata = '{"start":"2026-10-31","all_day":true}', sent_at = '2026-10-31T00:00:00Z' WHERE id = 2`)
	require.NoError(t, err)

	page := postExploreJSON(t, srv, "/api/v1/explore", `{}`)
	require.Equal(t, http.StatusOK, page.Code, page.Body.String())
	var entries ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(page.Body.Bytes(), &entries))
	require.Len(t, entries.Rows, 2)
	assert.Equal(t, "2026-10-31", entries.Rows[0].AllDayDate)
	assert.Empty(t, entries.Rows[1].AllDayDate)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/1?anchor=2&before=0&after=0", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var thread ConversationResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &thread))
	require.Len(t, thread.Messages, 1)
	require.NotNil(t, thread.Messages[0].Calendar)
	assert.Equal(t, new(true), thread.Messages[0].Calendar.AllDay)
	assert.Equal(t, new("2026-10-31"), thread.Messages[0].Calendar.Start)
}
