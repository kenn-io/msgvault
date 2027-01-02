package api

import (
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSearchPlainDatesUseConfiguredActivityTimezone(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)

	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	src, err := st.GetOrCreateSource("gmail", "ny@example.test")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "thread-ny", "Evening Thread")
	require.NoError(t, err)
	senderID, err := st.EnsureParticipant("alice@example.test", "Alice", "")
	require.NoError(t, err)

	// June 3 at 22:30 EDT is June 4 at 02:30 UTC.
	evening := time.Date(2026, 6, 3, 22, 30, 0, 0, ny)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "ny-evening",
		MessageType:     "email",
		SenderID:        sql.NullInt64{Int64: senderID, Valid: true},
		Subject:         sql.NullString{String: "Late evening update", Valid: true},
		Snippet:         sql.NullString{String: "Arrived at 22:30 EDT", Valid: true},
		SentAt:          sql.NullTime{Time: evening, Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(msgID, sql.NullString{String: "Arrived at 22:30 EDT", Valid: true}, sql.NullString{}))
	require.NoError(t, st.ReplaceMessageRecipients(msgID, "from", []int64{senderID}, []string{"Alice"}))
	require.NoError(t, st.RefreshStoredMessageFTSContext(ctx, msgID))

	cfg := &config.Config{
		Server:   config.ServerConfig{APIPort: 8080},
		Activity: config.ActivityConfig{Timezone: "America/New_York"},
	}
	srv := NewServer(cfg, st, nil, testLogger())
	srv.SetAnalyticsEngine(query.NewEngine(st.DB(), st.IsPostgreSQL()), "sqlite")

	getTotal := func(path, q string) int64 {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path+"?q="+url.QueryEscape(q), nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, "path=%s q=%s body=%s", path, q, w.Body.String())
		var resp struct {
			Total      int64 `json:"total"`
			TotalCount int64 `json:"total_count"`
			Count      int64 `json:"count"`
			Messages   []any `json:"messages"`
			Results    []any `json:"results"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		if len(resp.Results) > 0 {
			return int64(len(resp.Results))
		}
		if len(resp.Messages) > 0 {
			return int64(len(resp.Messages))
		}
		return max(resp.Total, resp.TotalCount, resp.Count)
	}

	for _, path := range []string{
		"/api/v1/cli/search",
		"/api/v1/search",
		"/api/v1/search/fast",
		"/api/v1/search/deep",
	} {
		assert.Equal(t, int64(1), getTotal(path, "after:2026-06-03 before:2026-06-04"), "path=%s June 3 local range", path)
		assert.Equal(t, int64(0), getTotal(path, "after:2026-06-04"), "path=%s June 4 local boundary", path)
		// Explicit UTC offset overrides configured timezone.
		assert.Equal(t, int64(1), getTotal(path, "after:2026-06-04T00:00:00Z"), "path=%s explicit UTC", path)
	}

	// Empty operator value with a space returns 400 rather than widening the search.
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q="+url.QueryEscape("subject: plan"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "subject:")
}
