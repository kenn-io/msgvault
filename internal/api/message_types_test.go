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
	"strings"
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
	ids := map[string]int64{}
	for _, typ := range []string{"email", "imessage", ""} {
		ids[typ], err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "message-" + typ, MessageType: typ})
		require.NoError(t, err)
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, path := range []string{
		"/api/v1/search?q=message_type:whatsapp",
		"/api/v1/search/domains?domains=example.test&message_type=whatsapp",
		"/api/v1/search?q=message_type:teams%20%7C%20message_type:mms",
		"/api/v1/search?q=hello&message_type=whatsapp",
		"/api/v1/cli/search?q=message_type:whatsapp",
		"/api/v1/search/fast?q=message_type:whatsapp",
		"/api/v1/search/deep?q=message_type:whatsapp",
		"/api/v1/search/deep?q=hello&message_type=whatsapp",
		"/api/v1/messages/filter?message_type=whatsapp",
	} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "unknown_message_type")
			var result struct{ Message string }
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			types := `"whatsapp"`
			if strings.Contains(path, "teams") {
				types = `"teams", "mms"`
			}
			assert.Equal(t, "message_type "+types+" matches no messages you can search (types present: email, imessage)", result.Message)
		})
	}

	for _, body := range []string{
		`{"filters":[{"dimension":"message_type","values":["whatsapp"]}]}`,
		`{"query":"message_type:whatsapp","search_mode":"full_text"}`,
		`{"query":"message_type:teams | message_type:mms","search_mode":"full_text"}`,
		`{"query":"hello","search_mode":"full_text","filters":[{"dimension":"message_type","values":["whatsapp"]}]}`,
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/explore", bytes.NewBufferString(body))
		r.Header.Set("X-Api-Key", "key")
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		var result struct {
			Error   string
			Message string
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		assert.Equal(t, "unknown_message_type", result.Error)
		types := `"whatsapp"`
		if strings.Contains(body, "teams") {
			types = `"teams", "mms"`
		}
		assert.Equal(t, "message_type "+types+" matches no messages you can search (types present: email, imessage)", result.Message)
	}
	for _, path := range []string{"/api/v1/search?q=message_type:EMAIL", "/api/v1/search?q=message_type:imessage", "/api/v1/stats/total?message_type=email"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.Header.Set("X-Api-Key", "key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
		if path == "/api/v1/search?q=message_type:EMAIL" || path == "/api/v1/search?q=message_type:imessage" {
			var result SearchResult
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			var got []int64
			for _, msg := range result.Messages {
				got = append(got, msg.ID)
			}
			if path == "/api/v1/search?q=message_type:EMAIL" {
				assert.ElementsMatch(t, []int64{ids["email"], ids[""]}, got)
			} else {
				assert.Equal(t, []int64{ids["imessage"]}, got)
			}
		}
	}
	scoped := sourcescope.WithSourceIDs(t.Context(), []int64{})
	apiErr := srv.absentMessageTypesError(scoped, []string{"imessage"})
	require.Nil(t, apiErr)

	other, err := st.GetOrCreateSource("chat", "other@example.test")
	require.NoError(t, err)
	otherRoom, err := st.EnsureConversation(t.Context(), other.ID, "other", "other")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: other.ID, ConversationID: otherRoom, SourceMessageID: "other", MessageType: "imessage"})
	require.NoError(t, err)
	apiErr = srv.absentMessageTypesError(sourcescope.WithSourceIDs(t.Context(), []int64{other.ID}), []string{"email"})
	require.NotNil(t, apiErr)
	assert.Equal(t, `message_type "email" matches no messages you can search (types present: imessage)`, apiErr.Message)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM messages WHERE source_id=? AND message_type='imessage'"), src.ID)
	require.NoError(t, err)
	apiErr = srv.absentMessageTypesError(sourcescope.WithSourceIDs(t.Context(), []int64{src.ID}), []string{"imessage"})
	require.NotNil(t, apiErr)
	assert.Equal(t, `message_type "imessage" matches no messages you can search (types present: email)`, apiErr.Message)
	_, apiErr = srv.similarSearchFilter(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?message_type=whatsapp", nil))
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.status)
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
	assert.Equal(t, 2, st.calls)
	st.existenceErr = true
	err = srv.absentMessageTypesError(t.Context(), []string{"email"})
	require.NotNil(t, err)
	assert.Equal(t, http.StatusInternalServerError, err.status)
	assert.Equal(t, "internal_error", err.ErrorResponse.Error)
	assert.Equal(t, 3, st.calls)
	st.existenceErr = false
	st.found = true
	assert.Nil(t, srv.absentMessageTypesError(t.Context(), []string{"email"}))
	assert.Equal(t, 4, st.calls)

}

func TestSearchEmailOnEmptyAndLegacyArchives(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run(map[bool]string{false: "empty", true: "legacy"}[legacy], func(t *testing.T) {
			st := testutil.NewTestStore(t)
			var want []int64
			if legacy {
				src, err := st.GetOrCreateSource("gmail", "owner@example.test")
				require.NoError(t, err)
				room, err := st.EnsureConversation(t.Context(), src.ID, "legacy", "legacy")
				require.NoError(t, err)
				id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "legacy"})
				require.NoError(t, err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET message_type='' WHERE id=?"), id)
				require.NoError(t, err)
				want = []int64{id}
			}
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}}, Store: st, Logger: testLogger()})
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=message_type:email", nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var result SearchResult
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			var got []int64
			for _, msg := range result.Messages {
				got = append(got, msg.ID)
			}
			assert.Equal(t, want, got)
		})
	}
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
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=message_type:email", nil)
	r.Header.Set("X-Api-Key", "key")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, r)
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	var result ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	assert.Equal(t, "unknown_message_type", result.Error)
	assert.Equal(t, `message_type "email" matches no messages you can search (types present: imessage)`, result.Message)
	for _, mode := range []string{exploreSearchModeFullText, exploreSearchModeSemantic, exploreSearchModeHybrid} {
		w := httptest.NewRecorder()
		_, _, ok := srv.resolveExploreSearch(t.Context(), w, ExploreHTTPRequest{Query: "hello message_type:email", SearchMode: mode})
		assert.False(t, ok)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
		assert.Equal(t, "unknown_message_type", result.Error)
		assert.Equal(t, `message_type "email" matches no messages you can search (types present: imessage)`, result.Message)
	}
}

func TestSearchEmailFiltersOnChatOnlyArchive(t *testing.T) {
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
	for _, path := range []string{
		"/api/v1/search/fast?q=hello&message_type=email",
		"/api/v1/search/deep?q=hello&message_type=email",
		"/api/v1/messages/filter?message_type=email",
		"/api/v1/search/domains?domains=example.test&message_type=email",
		"/api/v1/explore",
	} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			if path == "/api/v1/explore" {
				r = httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(`{"filters":[{"dimension":"message_type","values":["email"]}]}`))
				r.Header.Set("Content-Type", "application/json")
			}
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var result struct {
				Messages []json.RawMessage `json:"messages"`
				Rows     []json.RawMessage `json:"rows"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
			assert.Empty(t, result.Messages)
			assert.Empty(t, result.Rows)
		})
	}
	for _, path := range []string{"/api/v1/search?q=message_type:email", "/api/v1/cli/search?q=message_type:email", "/api/v1/search/fast?q=message_type:email", "/api/v1/search/deep?q=message_type:email"} {
		t.Run(path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			r.Header.Set("X-Api-Key", "key")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "unknown_message_type")
		})
	}
}
