package api

import (
	"context"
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
	"go.kenn.io/msgvault/internal/store"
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
		var response ErrorResponse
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
	srv, _, _ := seedConversation(t, "beeper", 1)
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
	assert.Equal(t, "pending", w.Header().Get("X-Msgvault-Archive-Upgrade"))
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/health", nil))
	var health HealthResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &health))
	assert.True(t, health.ArchiveUpgradePending)
	w = httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/deletions", strings.NewReader(`{}`))
	request.Header.Set("Content-Type", "application/json")
	srv.Router().ServeHTTP(w, request)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "pending", w.Header().Get("X-Msgvault-Archive-Upgrade"))
	assert.NotEmpty(t, w.Header().Get("Retry-After"))
}

func TestChatDiscoveryPendingFindsMessageMembersAcrossRetries(t *testing.T) {
	requirements := require.New(t)
	srv, _, _ := seedConversation(t, "beeper", 1)
	st := srv.store.(*store.Store)
	source, err := st.GetOrCreateSource("beeper", "pending@example.test")
	requirements.NoError(err)
	sender, err := st.EnsureParticipant("sender@example.test", "SenderUnique", "example.test")
	requirements.NoError(err)
	recipient, err := st.EnsureParticipant("recipient@example.test", "MemberUnique", "example.test")
	requirements.NoError(err)
	for i := range 3 {
		conversation, err := st.EnsureConversationWithType(source.ID, fmt.Sprintf("pending-%d", i), "group_chat", "")
		requirements.NoError(err)
		message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: fmt.Sprintf("msg-%d", i), MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
		requirements.NoError(err)
		requirements.NoError(st.ReplaceMessageRecipients(message, "to", []int64{recipient}, []string{"RecipientUnique"}))
	}
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM chat_members; DELETE FROM chat_members_dirty; DELETE FROM chat_anchors`)
	requirements.NoError(err)
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	srv.archiveUpgradePendingFunc = func() bool { return true }
	srv.router = srv.setupRouter()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	requirements.True(ok)
	search := func(name string, count int) {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q="+name, nil))
		requirements.Equal(http.StatusOK, w.Code, w.Body.String())
		var page store.ChatDiscoveryPage
		requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
		requirements.Len(page.Results, count)
	}
	search("SenderUnique", 3)
	search("RecipientUnique", 3)
	release()
	conversation, err := st.EnsureConversationWithType(source.ID, "pending-new", "group_chat", "")
	requirements.NoError(err)
	message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "new", MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(message, "to", []int64{recipient}, []string{"RecipientUnique"}))
	search("SenderUnique", 4)
	search("RecipientUnique", 4)
}

func TestChatDiscoveryHTTPDirtyMembershipCannotWriteDuringBackupFreeze(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	oldLimit := operationGateWaitLimit
	operationGateWaitLimit = 20 * time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = oldLimit })
	srv, conversationID, _ := seedConversation(t, "beeper", 1)
	st, ok := srv.store.(*store.Store)
	require.True(ok)
	srv.operationGate = NewSerialOperationGate()
	dirtyCount := func() int {
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM chat_members_dirty").Scan(&count))
		return count
	}
	require.Equal(1, dirtyCount())
	token := beginBackupFreeze(t, srv)
	t.Cleanup(func() {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, endBackupFreeze(t, token))
	})
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	require.Equal(http.StatusServiceUnavailable, w.Code, w.Body.String())
	var response ErrorResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal("operation_in_progress", response.Error)
	assert.Contains(response.Message, "backup freeze")
	assert.Equal(1, dirtyCount(), "freeze must leave membership writes queued")
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, endBackupFreeze(t, token))
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var page store.ChatDiscoveryPage
	require.NoError(json.Unmarshal(w.Body.Bytes(), &page))
	require.Len(page.Results, 1)
	assert.Equal(conversationID, page.Results[0].ConversationID)
	assert.Zero(dirtyCount(), "membership refresh resumes after freeze ends")
}

type chatDiscoveryScanStore struct {
	MessageStore
	ChatDiscoveryStore

	gate *SerialOperationGate
	t    *testing.T
}

func (s *chatDiscoveryScanStore) SearchChatsMetadataContext(ctx context.Context, q store.ChatDiscoveryQuery) (*store.ChatDiscoveryPage, error) {
	_, _, held := s.gate.Holder()
	assert.False(s.t, held, "metadata scan must release the mutation gate")
	return s.ChatDiscoveryStore.SearchChatsMetadataContext(ctx, q)
}

func TestChatDiscoveryHTTPReleasesGateBeforeMetadataScan(t *testing.T) {
	srv, _, _ := seedConversation(t, "beeper", 1)
	gate := NewSerialOperationGate()
	srv.operationGate = gate
	st, ok := srv.store.(*store.Store)
	require.True(t, ok)
	srv.store = &chatDiscoveryScanStore{MessageStore: st, ChatDiscoveryStore: st, gate: gate, t: t}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/conversations/search?q=synthetic", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}
