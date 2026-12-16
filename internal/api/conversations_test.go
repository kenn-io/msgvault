package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func seedConversation(t *testing.T, messageType string, count int) (*Server, int64, []int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "archive@example.com")
	require.NoError(t, err)
	conversationType := map[bool]string{true: "direct_chat", false: "email_thread"}[messageType != "email"]
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "conversation-1", conversationType, "Synthetic conversation",
	)
	require.NoError(t, err)

	ids := make([]int64, 0, count)
	for i := range count {
		// Pairs deliberately share timestamps. The ID tiebreaker must keep paging stable.
		sentAt := time.Date(2026, time.January, i/2+1, 12, 0, 0, 0, time.UTC)
		id, upsertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: fmt.Sprintf("source-%02d", i),
			MessageType:     messageType,
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			Subject:         sql.NullString{String: fmt.Sprintf("Message %02d", i), Valid: true},
			Snippet:         sql.NullString{String: fmt.Sprintf("Preview %02d", i), Valid: true},
			IsFromMe:        i == 1,
		})
		require.NoError(t, upsertErr)
		ids = append(ids, id)
		require.NoError(t, st.UpsertMessageBody(id,
			sql.NullString{String: fmt.Sprintf("Body %02d", i), Valid: true},
			sql.NullString{String: fmt.Sprintf("<p>Body %02d</p>", i), Valid: true},
		))
	}

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	return srv, conversationID, ids
}

func TestConversationWindowRequiresAnchor(t *testing.T) {
	t.Parallel()
	srv, conversationID, _ := seedConversation(t, "email", 4)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/conversations/%d", conversationID), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestConversationWindowIsAnchoredBoundedAndChronological(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, conversationID, ids := seedConversation(t, "email", 8)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/conversations/%d?anchor=%d&before=2&after=2", conversationID, ids[3]), nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var response ConversationResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	assert.Equal(conversationID, response.ID)
	assert.Equal(ids[3], response.AnchorID)
	require.Len(response.Messages, 5)
	assert.Equal([]int64{ids[1], ids[2], ids[3], ids[4], ids[5]}, []int64{
		response.Messages[0].ID, response.Messages[1].ID, response.Messages[2].ID,
		response.Messages[3].ID, response.Messages[4].ID,
	})
	assert.True(response.HasBefore)
	assert.True(response.HasAfter)
	assert.Equal("Body 03", response.Messages[2].Body)
	assert.Equal("<p>Body 03</p>", response.Messages[2].BodyHTML)
}

func TestConversationWindowReturnsIndividualChatMessages(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, conversationID, ids := seedConversation(t, "imessage", 3)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/conversations/%d?anchor=%d&before=1&after=1", conversationID, ids[1]), nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var response ConversationResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	require.Len(response.Messages, 3)
	assert.Equal("imessage", response.Messages[0].MessageType)
	assert.True(response.Messages[1].IsFromMe)
	assert.Equal(ids[1], response.AnchorID)
}

func TestConversationWindowOnlyTitlesAnchor(t *testing.T) {
	srv, conversationID, ids := seedConversation(t, "email", 3)
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/conversations/%d?anchor=%d", conversationID, ids[1]), nil)
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response ConversationResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
	require.Len(t, response.Messages, 3)
	assert.Empty(t, response.Messages[0].TabTitle)
	assert.Equal(t, "Message 01", response.Messages[1].TabTitle)
	assert.Empty(t, response.Messages[2].TabTitle)
	for _, message := range response.Messages {
		assert.Empty(t, message.ConversationTitle)
	}
}

func TestMessageTabTitles(t *testing.T) {
	for _, tc := range []struct {
		name, conversationType, messageType, title, subject, body, want string
		html                                                            bool
	}{
		{"verification", "email_thread", "email", "Conversation", "Your verification code is 123456", "", "Verification message", false},
		{"verification in body", "email_thread", "email", "Conversation", "Account access", "Your verification code is 123456", "Verification message", false},
		{"large ordinary body", "email_thread", "email", "Conversation", "Quarterly update", strings.Repeat("a", 1<<20), "Quarterly update", false},
		{"large numeric subject", "email_thread", "email", "Conversation", "Quarterly sales 482913", strings.Repeat("a", 1<<20), "Quarterly sales 482913", false},
		{"large body with sign-in link subject", "email_thread", "email", "Conversation", "https://example.com/auth/Abcdef1234567890", "Sign in " + strings.Repeat("a", 1<<20), "Verification message", false},
		{"large body with embedded code", "email_thread", "email", "Conversation", "Account access", "Your verification code is 123456 " + strings.Repeat("a", 1<<20), "Verification message", false},
		{"large HTML with embedded code", "email_thread", "email", "Conversation", "Account access", "<p>Your verification code is 123456</p>" + strings.Repeat("a", 1<<20), "Verification message", true},
		{"large body with code cue", "email_thread", "email", "Conversation", "482913", "Your verification code " + strings.Repeat(" ", 1<<20), "Verification message", false},
		{"verification title", "email_thread", "email", "Your verification code is 123456", "", "", "Verification message", false},
		{"facebook", "public_comments", "facebook_comments", "Post text", "", "", "", false},
		{"linkedin", "public_comments", "linkedin", "Post text", "", "", "", false},
		{"tiktok", "public_comments", "tiktok_export", "https://example.com/video", "", "", "https://example.com/video", false},
		{"chat", "direct_chat", "linkedin", "Chat title", "", "", "Chat title", false},
		{"large HTML with code subject", "email_thread", "email", "Conversation", "482913", "Your verification code " + strings.Repeat(" ", 1<<20), "Verification message", true},
		{"large ordinary HTML", "email_thread", "email", "Conversation", "Quarterly update", strings.Repeat("a", 1<<20), "Quarterly update", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("test", "archive@example.com")
			require.NoError(t, err)
			conversationID, err := st.EnsureConversationWithType(source.ID, "conversation", tc.conversationType, tc.title)
			require.NoError(t, err)
			id, err := st.UpsertMessage(&store.Message{ConversationID: conversationID, SourceID: source.ID, SourceMessageID: "message", MessageType: tc.messageType, Subject: sql.NullString{String: tc.subject, Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}})
			require.NoError(t, err)
			text, html := sql.NullString{String: tc.body, Valid: true}, sql.NullString{}
			if tc.html {
				text, html = html, text
			}
			require.NoError(t, st.UpsertMessageBody(id, text, html))
			srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
			for _, engine := range []bool{false, true} {
				if engine {
					srv.SetAnalyticsEngine(query.NewEngine(st.DB(), st.IsPostgreSQL()), AnalyticsModeSQL)
				}
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", id), nil))
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				var raw map[string]any
				require.NoError(t, json.NewDecoder(w.Body).Decode(&raw))
				assert.Equal(t, tc.want, raw["tab_title"], "engine=%t", engine)
			}
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/conversations/%d?anchor=%d", conversationID, id), nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var response ConversationResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
			require.Len(t, response.Messages, 1)
			assert.Equal(t, tc.want, response.Messages[0].TabTitle)
		})
	}
}

func TestConversationWindowCapsInlineBodiesAndServesOmittedBodiesByID(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "archive@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "oversized-thread", "email_thread", "Oversized thread",
	)
	require.NoError(err)

	// Three bodies of just under half the budget each: the anchor (first) and
	// one more fit, the third exceeds the remaining budget.
	bodySize := store.ConversationInlineBodyBudget/2 - 16
	ids := make([]int64, 0, 3)
	for i := range 3 {
		id, upsertErr := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: fmt.Sprintf("oversized-%d", i),
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: time.Date(2026, time.January, i+1, 12, 0, 0, 0, time.UTC), Valid: true},
			Snippet:         sql.NullString{String: fmt.Sprintf("Preview %d", i), Valid: true},
		})
		require.NoError(upsertErr)
		require.NoError(st.UpsertMessageBody(id,
			sql.NullString{String: strings.Repeat("b", bodySize), Valid: true},
			sql.NullString{}))
		ids = append(ids, id)
	}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/conversations/%d?anchor=%d", conversationID, ids[0]), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code)
	// The wire response stays bounded: inline bodies never exceed the budget
	// (plus the always-inlined anchor), regardless of cumulative thread size.
	assert.Less(w.Body.Len(), store.ConversationInlineBodyBudget+bodySize+1<<16)
	var response ConversationResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	require.Len(response.Messages, 3)

	inlineTotal := 0
	for _, message := range response.Messages {
		inlineTotal += len(message.Body) + len(message.BodyHTML)
	}
	assert.LessOrEqual(inlineTotal, store.ConversationInlineBodyBudget+bodySize)

	assert.False(response.Messages[0].BodyOmitted, "anchor body is always inline")
	assert.Len(response.Messages[0].Body, bodySize)
	assert.False(response.Messages[1].BodyOmitted)
	assert.Len(response.Messages[1].Body, bodySize)
	assert.True(response.Messages[2].BodyOmitted)
	assert.Empty(response.Messages[2].Body)
	assert.Equal("Preview 2", response.Messages[2].Snippet)

	// The omitted body is fully served by the single-message PK lookup.
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", ids[2]), nil)
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code)
	var detail MessageDetail
	require.NoError(json.NewDecoder(w.Body).Decode(&detail))
	assert.Equal(strings.Repeat("b", bodySize), detail.Body)
	assert.False(detail.BodyOmitted)
}

func TestConversationWindowRejectsMissingOrForeignAnchor(t *testing.T) {
	t.Parallel()
	srv, conversationID, ids := seedConversation(t, "email", 2)

	for name, target := range map[string]struct {
		path string
		code string
	}{
		"missing conversation": {
			path: fmt.Sprintf("/api/v1/conversations/999999?anchor=%d", ids[0]),
			code: "conversation_not_found",
		},
		"foreign anchor": {
			path: fmt.Sprintf("/api/v1/conversations/%d?anchor=999999", conversationID),
			code: "conversation_anchor_not_found",
		},
	} {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target.path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code)
			var response ErrorResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
			assert.Equal(t, target.code, response.Error)
		})
	}
}

func TestConversationWindowValidatesBounds(t *testing.T) {
	t.Parallel()
	srv, conversationID, ids := seedConversation(t, "email", 1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/conversations/%d", conversationID), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code, "missing anchor")

	for _, query := range []string{
		"before=-1", "after=51",
		"start=not-a-time",
		"start=2026-01-02T00:00:00Z&end=2026-01-01T00:00:00Z",
		"start=2026-01-01T00:00:00Z&end=2026-01-01T00:00:00Z",
	} {
		req = httptest.NewRequestWithContext(t.Context(), http.MethodGet,
			fmt.Sprintf("/api/v1/conversations/%d?anchor=%d&%s", conversationID, ids[0], query), nil)
		w = httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		assert.Equal(t, http.StatusBadRequest, w.Code, query)
	}
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/conversations/%d?anchor=bad", conversationID), nil)
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(t, http.StatusBadRequest, w.Code, "anchor=bad")
}

// seedConversationAcrossDays creates count messages split across two UTC
// days (the first half on day one, the second half on day two) so tests can
// exercise start/end range scoping. Messages within a day get distinct
// minute offsets to keep chronological ordering stable.
func seedConversationAcrossDays(t *testing.T, count int) (*Server, int64, []int64, time.Time) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "archive@example.com")
	require.NoError(t, err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "conversation-ranged", "email_thread", "Ranged conversation",
	)
	require.NoError(t, err)

	day1 := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	day2 := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	ids := make([]int64, 0, count)
	for i := range count {
		day := day1
		if i >= count/2 {
			day = day2
		}
		sentAt := day.Add(time.Duration(i) * time.Minute)
		id, err := st.UpsertMessage(&store.Message{
			ConversationID:  conversationID,
			SourceID:        source.ID,
			SourceMessageID: fmt.Sprintf("ranged-%02d", i),
			MessageType:     "email",
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			Subject:         sql.NullString{String: fmt.Sprintf("Message %02d", i), Valid: true},
			Snippet:         sql.NullString{String: fmt.Sprintf("Preview %02d", i), Valid: true},
		})
		require.NoError(t, err)
		ids = append(ids, id)
	}

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	return srv, conversationID, ids, day2
}

func TestConversationWindowScopesToTimeRangeExcludingOtherDays(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, conversationID, ids, day2 := seedConversationAcrossDays(t, 6)

	start := day2.Truncate(24 * time.Hour)
	end := start.AddDate(0, 0, 1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"/api/v1/conversations/%d?anchor=%d&start=%s&end=%s",
		conversationID, ids[4], start.Format(time.RFC3339), end.Format(time.RFC3339),
	), nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	var response ConversationResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	assert.Equal(int64(3), response.Total)
	require.Len(response.Messages, 3)
	assert.Equal([]int64{ids[3], ids[4], ids[5]}, []int64{
		response.Messages[0].ID, response.Messages[1].ID, response.Messages[2].ID,
	})
	assert.False(response.HasBefore, "day-1 messages exist but are outside the requested range")
	assert.False(response.HasAfter)
}

func TestConversationWindowRejectsAnchorOutsideTimeRange(t *testing.T) {
	t.Parallel()
	srv, conversationID, ids, day2 := seedConversationAcrossDays(t, 6)

	start := day2.Truncate(24 * time.Hour)
	end := start.AddDate(0, 0, 1)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf(
		"/api/v1/conversations/%d?anchor=%d&start=%s&end=%s",
		conversationID, ids[0], start.Format(time.RFC3339), end.Format(time.RFC3339),
	), nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
	var response ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
	assert.Equal(t, "conversation_anchor_outside_range", response.Error)
}

func TestConversationWindowCarriesExactParticipantIdentities(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv := NewServer(&config.Config{}, &participantConversationStore{mockStore: &mockStore{}}, nil, testLogger())
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/7?anchor=42", nil))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var result struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &result))
	require.Len(result.Messages, 2)
	assert.JSONEq(`11`, string(result.Messages[0]["from_participant_id"]))
	assert.JSONEq(`[{"participant_id":22,"display":"Blair Example <blair@example.com>"}]`, string(result.Messages[0]["to_participants"]))
	assert.NotContains(result.Messages[1], "from_participant_id")
	assert.NotContains(result.Messages[1], "to_participants")
}

type participantConversationStore struct{ *mockStore }

func (*participantConversationStore) ConversationExists(int64) (bool, error) { return true, nil }
func (*participantConversationStore) GetConversationWindow(int64, int64, int, int) (*store.ConversationWindow, error) {
	return &store.ConversationWindow{Messages: []store.APIMessage{{ID: 42, ConversationID: 7, From: "Alex Example <alex@example.com>", FromParticipantID: 11, To: []string{"Blair Example <blair@example.com>"}, ToParticipants: []store.ParticipantDisplay{{ParticipantID: 22, Display: "Blair Example <blair@example.com>"}}}, {ID: 43, ConversationID: 7}}, Total: 2}, nil
}

func TestBeeperReplacementWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(ctx, "beeper", "fixture")
	require.NoError(t, err)
	var rooms, anchors []int64
	for _, key := range []string{"old", "new", "cold"} {
		id, err := st.EnsureConversationWithTypeContext(ctx, src.ID, key, "direct_chat", key)
		require.NoError(t, err)
		msg, err := st.UpsertMessageContext(ctx, &store.Message{SourceID: src.ID, ConversationID: id, SourceMessageID: key, MessageType: "beeper", SentAt: sql.NullTime{Valid: true, Time: time.Now().UTC()}})
		require.NoError(t, err)
		rooms = append(rooms, id)
		anchors = append(anchors, msg)
	}
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "cold", "cold"))
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: src.ID, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: rooms[0], NewID: rooms[1]}, {OldID: rooms[2], NewID: rooms[1]}}})
	require.NoError(t, err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	get := func(room, anchor int64) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("/api/v1/conversations/%d?anchor=%d&before=2&after=2", room, anchor), nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	w := get(rooms[1], anchors[0])
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var result ConversationResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&result))
	assert.Len(t, result.Messages, 2)
	w = get(rooms[2], anchors[2])
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.NoError(t, json.NewDecoder(w.Body).Decode(&result))
	require.Len(t, result.Messages, 1)
	assert.Equal(t, anchors[2], result.Messages[0].ID)
	w = get(rooms[1], anchors[2])
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "conversation_anchor_not_found")
}
