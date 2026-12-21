package api

import (
	"context"
	"encoding/json"
	"errors"
	"go.kenn.io/msgvault/internal/sourcescope"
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
			assert.Contains(t, w.Body.String(), "types present: email, imessage")
		})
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
	apiErr := srv.absentMessageTypesError(scoped, []string{"imessage"}, false)
	require.NotNil(t, apiErr)
	assert.NotContains(t, apiErr.Message, "types present: email")
	_, apiErr = srv.similarSearchFilter(httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?message_type=whatsapp", nil))
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.status)
}

type messageTypesFailureStore struct {
	MessageStore
	calls int
}

func (s *messageTypesFailureStore) MessageTypesContext(context.Context, bool) ([]string, error) {
	s.calls++
	return nil, errors.New("inventory unavailable")
}
func TestAbsentMessageTypesInventoryFailure(t *testing.T) {
	st := &messageTypesFailureStore{}
	srv := &Server{store: st, logger: testLogger()}
	for _, types := range [][]string{nil, {" "}, {"email"}, {" EMAIL "}} {
		assert.Nil(t, srv.absentMessageTypesError(t.Context(), types, false))
	}
	assert.Zero(t, st.calls)
	err := srv.absentMessageTypesError(t.Context(), []string{"sms"}, false)
	require.NotNil(t, err)
	assert.Equal(t, http.StatusInternalServerError, err.status)
	assert.Equal(t, 1, st.calls)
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
