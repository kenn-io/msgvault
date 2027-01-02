package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestChatDiscoveryHTTPReadsRealArchive(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	srv, id, _ := seedConversation(t, "beeper", 2)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic&limit=1", nil))
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var page store.ChatDiscoveryPage
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
	requirements.Len(page.Results, 1)
	assertions.Equal(id, page.Results[0].ConversationID)
	assertions.Equal("no-store", w.Header().Get("Cache-Control"))
	for _, path := range []string{
		"/api/v1/conversations/search",
		"/api/v1/conversations/search?q=name&limit=0",
		"/api/v1/conversations/search?q=name&limit=bad",
		"/api/v1/conversations/search?q=name&source_id=0",
		"/api/v1/conversations/search?q=name&source_id=",
		"/api/v1/conversations/search?q=name&limit=",
	} {
		w = httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		assertions.Equal(http.StatusBadRequest, w.Code, path)
	}
	for _, parameter := range []string{"source_id=%GG", "source_id=1;2", "limit=%GG", "limit=1;2"} {
		w = httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic&"+parameter, nil))
		assertions.Equal(http.StatusBadRequest, w.Code, parameter)
		var response apiwire.ErrorResponse
		requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
		assertions.Equal("invalid_query", response.Error, parameter)
	}
}

func TestChatDiscoveryHTTPDeniesMissingOwnerAuthentication(t *testing.T) {
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIKey: "owner-key"}}, nil, nil, testLogger())
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestChatDiscoveryReadsWhileUpgradeHoldsGate(t *testing.T) {
	requirements := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	srv, conversation, _ := seedConversation(t, "beeper", 1)
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	srv.archiveUpgradePendingFunc = func() bool { return true }
	srv.router = srv.setupRouter()
	done, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	requirements.True(ok)
	defer done()
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var page store.ChatDiscoveryPage
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
	requirements.Len(page.Results, 1)
	assert.Equal(t, conversation, page.Results[0].ConversationID)
}

// seedDirtyChat stores an untitled chat whose only match is its sender's name,
// so a search finds it only by reading membership.
func seedDirtyChat(t *testing.T) (*Server, *store.Store, int64) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "archive@example.com")
	requirements.NoError(err)
	sender, err := st.EnsureParticipant("sender@example.test", "SenderUnique", "example.test")
	requirements.NoError(err)
	chat, err := st.EnsureConversationWithType(source.ID, "pending-room", "group_chat", "")
	requirements.NoError(err)
	_, err = st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: chat, SourceMessageID: "pending-message", MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	requirements.NoError(err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	srv.operationGate = NewSerialOperationGate()
	return srv, st, chat
}

func chatMembersDirty(t *testing.T, st *store.Store) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM chat_members_dirty").Scan(&count))
	return count
}

func searchChatsHTTP(t *testing.T, srv *Server, query string) []int64 {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q="+query, nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var page store.ChatDiscoveryPage
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	ids := []int64{}
	for _, result := range page.Results {
		ids = append(ids, result.ConversationID)
	}
	return ids
}

type noRequestWaitOperationGate struct {
	*SerialOperationGate

	requestWaitCalls atomic.Int32
}

func (g *noRequestWaitOperationGate) BeginRequestWorkContext(ctx context.Context, label string) (func(), bool) {
	g.requestWaitCalls.Add(1)
	return g.SerialOperationGate.BeginRequestWorkContext(ctx, label)
}

func TestChatDiscoveryHTTPReadsLiveMembershipWhileImportHoldsGate(t *testing.T) {
	cases := []struct {
		name         string
		refreshFirst bool
		check        func(t *testing.T, st *store.Store, gate *noRequestWaitOperationGate, lastQuery store.ChatDiscoveryQuery)
	}{
		{
			name: "queued updates",
			check: func(t *testing.T, st *store.Store, gate *noRequestWaitOperationGate, _ store.ChatDiscoveryQuery) {
				t.Helper()
				assert.Equal(t, 1, chatMembersDirty(t, st), "a busy gate must leave membership writes queued")
				assert.Zero(t, gate.requestWaitCalls.Load(), "chat discovery refresh must not use request-priority gate waiting")
			},
		},
		{
			name:         "no queued updates",
			refreshFirst: true,
			check: func(t *testing.T, _ *store.Store, _ *noRequestWaitOperationGate, lastQuery store.ChatDiscoveryQuery) {
				t.Helper()
				assert.False(t, lastQuery.LiveMembership, "a clean projection must search the index without live membership")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, st, chat := seedDirtyChat(t)
			if tc.refreshFirst {
				require.NoError(t, st.RefreshChatMembersContext(t.Context()))
				require.Zero(t, chatMembersDirty(t, st))
			}
			var lastQuery store.ChatDiscoveryQuery
			srv.store = &chatDiscoveryScanStore{
				MessageStore:       st,
				ChatDiscoveryStore: st,
				onSearch: func(q store.ChatDiscoveryQuery) {
					lastQuery = q
				},
			}
			innerGate, ok := srv.operationGate.(*SerialOperationGate)
			require.True(t, ok)
			gate := &noRequestWaitOperationGate{SerialOperationGate: innerGate}
			srv.operationGate = gate
			done, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault import-emlx")
			require.True(t, ok)
			defer done()
			assert.Equal(t, []int64{chat}, searchChatsHTTP(t, srv, "SenderUnique"))
			tc.check(t, st, gate, lastQuery)
		})
	}
}

func TestChatDiscoveryHTTPHeldDuringBackupFreezeThenRefreshes(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	assert := assert.New(t)
	require := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	srv, st, chat := seedDirtyChat(t)
	require.Equal(1, chatMembersDirty(t, st))
	token := beginBackupFreeze(t, srv)
	t.Cleanup(func() {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, endBackupFreeze(t, token))
	})
	frozenResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(frozenResp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=SenderUnique", nil))
	require.Equal(http.StatusServiceUnavailable, frozenResp.Code, frozenResp.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(json.Unmarshal(frozenResp.Body.Bytes(), &errResp))
	assert.Equal("operation_in_progress", errResp.Error)
	assert.Contains(errResp.Message, "backup freeze")
	assert.Equal(1, chatMembersDirty(t, st), "freeze must leave membership writes queued")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, endBackupFreeze(t, token))
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	assert.Equal([]int64{chat}, searchChatsHTTP(t, srv, "SenderUnique"))
	assert.Zero(chatMembersDirty(t, st), "membership refresh resumes after freeze ends")
}

type chatDiscoveryScanStore struct {
	MessageStore
	ChatDiscoveryStore

	onSearch func(store.ChatDiscoveryQuery)
}

func (s *chatDiscoveryScanStore) SearchChatsMetadataContext(ctx context.Context, q store.ChatDiscoveryQuery) (*store.ChatDiscoveryPage, error) {
	if s.onSearch != nil {
		s.onSearch(q)
	}
	return s.ChatDiscoveryStore.SearchChatsMetadataContext(ctx, q)
}

func TestChatDiscoveryHTTPReleasesGateBeforeMetadataScan(t *testing.T) {
	srv, _, _ := seedConversation(t, "beeper", 1)
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	st, ok := srv.store.(*store.Store)
	require.True(t, ok)
	srv.store = &chatDiscoveryScanStore{
		MessageStore:       st,
		ChatDiscoveryStore: st,
		onSearch: func(store.ChatDiscoveryQuery) {
			_, _, held := gate.Holder()
			assert.False(t, held, "metadata scan must release the mutation gate")
		},
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestChatDiscoveryHTTPRejectsCleanSearchWhileDraining(t *testing.T) {
	srv, st, _ := seedDirtyChat(t)
	require.NoError(t, st.RefreshChatMembersContext(t.Context()))
	require.Zero(t, chatMembersDirty(t, st))
	gate, ok := srv.operationGate.(*SerialOperationGate)
	require.True(t, ok)
	gate.StartDrain()
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=SenderUnique", nil))
	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	var errResp apiwire.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errResp))
	assert.Equal(t, "server_busy", errResp.Error)
}
