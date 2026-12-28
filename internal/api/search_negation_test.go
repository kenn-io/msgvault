package api_test

import (
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestHandleSearchUnicodeSubjectHTTP(t *testing.T) {
	f := storetest.New(t)
	accent := f.NewMessage().WithSubject("ÉCOLE résumé").Create(t, f.Store)
	greek := f.NewMessage().WithSubject("ΣΧΟΛΕΙΟ").Create(t, f.Store)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  f.Store,
		Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()),
		Logger: slog.New(slog.DiscardHandler),
	})
	for _, tc := range []struct {
		query string
		ids   []int64
	}{
		{"subject:école", []int64{accent}},
		{"subject:ÉCOLE", []int64{accent}},
		{"subject:σχολειο", []int64{greek}},
		{"-subject:école", []int64{greek}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			u := "/api/v1/search?mode=fts&q=" + url.QueryEscape(tc.query)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, u, nil))
			require.Equal(http.StatusOK, rec.Code, rec.Body.String())

			var resp api.SearchResult
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
			ids := make([]int64, len(resp.Messages))
			for i, msg := range resp.Messages {
				ids[i] = msg.ID
			}
			assert.ElementsMatch(tc.ids, ids)
			assert.Equal(int64(len(tc.ids)), resp.Total)
		})
	}
}

func TestHandleSearchNegationHTTP(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-neg", "Negation Thread")
	require.NoError(err)
	alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err)
	bob, err := st.EnsureParticipant("bob@example.com", "Bob", "example.com")
	require.NoError(err)
	spamLbl, err := st.EnsureLabel(t.Context(), src.ID, "SPAM", "SPAM", "system")
	require.NoError(err)
	inboxLbl, err := st.EnsureLabel(t.Context(), src.ID, "INBOX", "INBOX", "system")
	require.NoError(err)

	seed := func(sourceMsgID, subject, snippet, body string, sender int64, labels []int64, sentAt time.Time) int64 {
		id, err := st.UpsertMessage(&store.Message{
			ConversationID:  convID,
			SourceID:        src.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     "email",
			Subject:         sql.NullString{String: subject, Valid: true},
			Snippet:         sql.NullString{String: snippet, Valid: true},
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			SizeEstimate:    500,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{sender}, nil))
		if len(labels) > 0 {
			require.NoError(st.AddMessageLabels(t.Context(), id, labels))
		}
		return id
	}

	t1 := time.Date(2025, 1, 10, 12, 0, 0, 0, time.UTC)
	m1 := seed("api-neg-1", "Project kickoff", "Project kickoff with sam", "Project kickoff notes from sam", alice, []int64{spamLbl, inboxLbl}, t1)
	m2 := seed("api-neg-2", "Project kickoff", "Project kickoff clean", "Project kickoff notes for team", bob, []int64{inboxLbl}, t1.Add(time.Hour))
	m3 := seed("api-neg-3", "Project kickoff", "Project kickoff archive", "Project kickoff notes archived", bob, nil, t1.Add(2*time.Hour))
	_, err = st.RebuildFTSContext(t.Context(), nil)
	require.NoError(err)

	eng := query.NewSQLiteEngine(st.DB())
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: eng,
		Logger: slog.New(slog.DiscardHandler),
	})

	cases := []struct {
		query   string
		wantIDs []int64
	}{
		{"project kickoff", []int64{m1, m2, m3}},
		{"project kickoff -sam", []int64{m2, m3}},
		{"project kickoff -label:SPAM", []int64{m2, m3}},
		{"project kickoff -label:INBOX", []int64{m3}},
		{"project kickoff -from:alice@example.com", []int64{m2, m3}},
		{"-sam", []int64{m2, m3}},
		{"-label:SPAM", []int64{m2, m3}},
	}

	for _, tc := range cases {
		t.Run("search/"+tc.query, func(t *testing.T) {
			u := "/api/v1/search?mode=fts&q=" + url.QueryEscape(tc.query)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, u, nil))
			require.Equal(http.StatusOK, rec.Code, rec.Body.String())

			var resp api.SearchResult
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
			got := make([]int64, len(resp.Messages))
			for i, m := range resp.Messages {
				got[i] = m.ID
			}
			assert.ElementsMatch(t, tc.wantIDs, got)
			assert.Equal(t, int64(len(tc.wantIDs)), resp.Total)
		})

		t.Run("search_fast/"+tc.query, func(t *testing.T) {
			u := "/api/v1/search/fast?q=" + url.QueryEscape(tc.query)
			rec := httptest.NewRecorder()
			srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, u, nil))
			require.Equal(http.StatusOK, rec.Code, rec.Body.String())

			var resp api.SearchFastResponse
			require.NoError(json.Unmarshal(rec.Body.Bytes(), &resp))
			got := make([]int64, len(resp.Messages))
			for i, m := range resp.Messages {
				got[i] = m.ID
			}
			assert.ElementsMatch(t, tc.wantIDs, got)
			assert.Equal(t, int64(len(tc.wantIDs)), resp.TotalCount)
		})
	}

	t.Run("invalid negated include:cold returns 400", func(t *testing.T) {
		u := "/api/v1/search?mode=fts&q=" + url.QueryEscape("-include:cold")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, u, nil))
		require.Equal(http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "cannot be negated")
	})
}
