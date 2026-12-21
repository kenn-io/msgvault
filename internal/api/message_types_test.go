package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSearchRejectsMessageTypeWithNoMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "room")
	require.NoError(t, err)
	for _, typ := range []string{"email", "imessage"} {
		_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message-" + typ, MessageType: typ})
		require.NoError(t, err)
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, path := range []string{
		"/api/v1/search?q=message_type:whatsapp",
		"/api/v1/search/domains?domains=example.test&message_type=whatsapp",
		"/api/v1/search?q=message_type:teams%20%7C%20message_type:mms",
		"/api/v1/cli/search?q=message_type:whatsapp",
		"/api/v1/search/fast?q=message_type:whatsapp",
		"/api/v1/search/deep?q=message_type:whatsapp",
		"/api/v1/messages/filter?message_type=whatsapp",
	} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "unknown_message_type")
		})
	}

	t.Run("explore", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", bytes.NewBufferString(`{"query":"message_type:whatsapp","search_mode":"full_text"}`))
		r.Header.Set("X-Api-Key", "key")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		var result ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		assert.Equal(t, "unknown_message_type", result.Error)
	})
	t.Run("similar search", func(t *testing.T) {
		_, apiErr := srv.similarSearchFilter(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?message_type=whatsapp", nil))
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.status)
		assert.Equal(t, "unknown_message_type", apiErr.ErrorResponse.Error)
	})
}

type messageTypesFailureStore struct {
	MessageStore

	calls        int
	existenceErr bool
	found        bool
}

func (s *messageTypesFailureStore) MessageTypesContext(context.Context) ([]string, error) {
	s.calls++
	return nil, errors.New("inventory unavailable")
}
func (s *messageTypesFailureStore) HasMessageTypeContext(context.Context, string) (bool, error) {
	s.calls++
	if s.existenceErr {
		return false, errors.New("check unavailable")
	}
	return s.found, nil
}
func TestAbsentMessageTypesInventoryFailure(t *testing.T) {
	st := &messageTypesFailureStore{}
	srv := &Server{store: st, logger: testLogger()}
	for _, types := range [][]string{nil, {" "}, {""}} {
		assert.Nil(t, srv.absentMessageTypesError(t.Context(), types))
	}
	assert.Zero(t, st.calls)
	err := srv.absentMessageTypesError(t.Context(), []string{"sms"})
	require.NotNil(t, err)
	assert.Equal(t, http.StatusInternalServerError, err.status)
	assert.Equal(t, "internal_error", err.ErrorResponse.Error)
	st.existenceErr = true
	err = srv.absentMessageTypesError(t.Context(), []string{"email"})
	require.NotNil(t, err)
	assert.Equal(t, http.StatusInternalServerError, err.status)
	assert.Equal(t, "internal_error", err.ErrorResponse.Error)
	st.existenceErr = false
	st.found = true
	assert.Nil(t, srv.absentMessageTypesError(t.Context(), []string{"email"}))
	t.Run("empty archive", func(t *testing.T) {
		srv := &Server{store: testutil.NewTestStore(t), logger: testLogger()}
		assert.Nil(t, srv.absentMessageTypesError(t.Context(), []string{"email"}))
	})
	t.Run("email absent from nonempty archive", func(t *testing.T) {
		st := testutil.NewTestStore(t)
		chat, err := st.GetOrCreateSource("chat", "chat@example.test")
		require.NoError(t, err)
		room, err := st.EnsureConversation(t.Context(), chat.ID, "room", "room")
		require.NoError(t, err)
		_, err = st.UpsertMessage(&store.Message{SourceID: chat.ID, ConversationID: room, SourceMessageID: "chat", MessageType: "imessage"})
		require.NoError(t, err)
		srv := &Server{store: st, logger: testLogger()}
		apiErr := srv.absentMessageTypesError(t.Context(), []string{"email"})
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.status)
		assert.Equal(t, "unknown_message_type", apiErr.ErrorResponse.Error)
		assert.Equal(t, `message_type "email" matches no messages you can search (types present: imessage)`, apiErr.Message)

		mail, err := st.GetOrCreateSource("gmail", "mail@example.test")
		require.NoError(t, err)
		mailRoom, err := st.EnsureConversation(t.Context(), mail.ID, "mail", "mail")
		require.NoError(t, err)
		_, err = st.UpsertMessage(&store.Message{SourceID: mail.ID, ConversationID: mailRoom, SourceMessageID: "mail", MessageType: "email"})
		require.NoError(t, err)
		assert.Nil(t, srv.absentMessageTypesError(t.Context(), []string{"email"}))
		apiErr = srv.absentMessageTypesError(sourcescope.WithSourceIDs(t.Context(), []int64{chat.ID}), []string{"email"})
		require.NotNil(t, apiErr)
		assert.Equal(t, http.StatusBadRequest, apiErr.status)
		assert.Equal(t, "unknown_message_type", apiErr.ErrorResponse.Error)
	})
}

func TestSearchEmailAbsentFromNonemptyArchive(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("chat", "owner@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "room")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "chat", MessageType: "imessage"})
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}, Store: st, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	w := httptest.NewRecorder()
	_, _, ok := srv.resolveExploreSearch(t.Context(), w, ExploreHTTPRequest{Query: "hello message_type:email", SearchMode: exploreSearchModeSemantic})
	assert.False(t, ok)
	require.Equal(t, http.StatusBadRequest, w.Code)
	var result ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.Equal(t, "unknown_message_type", result.Error)
}

func TestSearchEmailFiltersOnChatOnlyArchiveButQueryRejectsEmail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	src, err := st.GetOrCreateSource("chat", "owner@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "room")
	require.NoError(t, err)
	for _, typ := range []string{"sms", "imessage"} {
		_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: typ, MessageType: typ, Subject: sql.NullString{String: "hello", Valid: true}})
		require.NoError(t, err)
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	engine := query.NewLiveExploreEngine(st.DB(), path)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	srv.SetAnalyticsEngine(engine, AnalyticsModeSQLFallback)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	t.Run("similar search structured filter", func(t *testing.T) {
		_, apiErr := srv.similarSearchFilter(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?message_type=email", nil))
		assert.Nil(t, apiErr)
	})
	for _, path := range []string{
		"/api/v1/search?mode=fts&q=hello&message_type=email",
		"/api/v1/search/fast?q=hello&message_type=email",
		"/api/v1/search/deep?q=hello&message_type=email",
		"/api/v1/messages/filter?message_type=email",
		"/api/v1/search/domains?domains=example.test&message_type=email",
	} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var result map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			if _, ok := result["results"]; ok {
				result["messages"] = result["results"]
			}
			require.Contains(t, result, "messages")
			var messages []json.RawMessage
			require.NoError(t, json.Unmarshal(result["messages"], &messages))
			assert.Empty(t, messages)
		})
	}
	t.Run("cli explicit email filter rejects email", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello&message_type=email", nil)
		r.Header.Set("X-Api-Key", "key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		var result ErrorResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		assert.Equal(t, "unknown_message_type", result.Error)
	})
	t.Run("explore structured filter", func(t *testing.T) {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", bytes.NewBufferString(`{"filters":[{"dimension":"message_type","values":["email"]}]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Api-Key", "key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var result map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		require.Contains(t, result, "rows")
		var rows []json.RawMessage
		require.NoError(t, json.Unmarshal(result["rows"], &rows))
		assert.Empty(t, rows)
	})
	for _, path := range []string{"/api/v1/search/fast", "/api/v1/search", "/api/v1/cli/search"} {
		t.Run(path+" query rejects email", func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+"?q=message_type:email", nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			var result ErrorResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			assert.Equal(t, "unknown_message_type", result.Error)
		})
	}
}
