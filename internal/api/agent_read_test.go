package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	msgexport "go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestAgentCLISearchOmitsHybridHint(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.com", "message", "Project plan", "")
	requirements.NoError(err)
	vectorCfg := vector.Config{}
	backend := &fakeVectorBackend{active: &vector.Generation{
		ID: 1, State: vector.GenerationActive, Fingerprint: vectorCfg.GenerationFingerprint(),
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}},
		Store:        st,
		Engine:       query.NewEngine(st.DB(), st.IsPostgreSQL()),
		HybridEngine: hybrid.NewEngine(backend, st.DB(), stubEmbedder{}, hybrid.Config{}),
		Backend:      backend,
		VectorCfg:    vectorCfg,
		Logger:       testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	requirements.NoError(err)

	for _, tc := range []struct {
		name, header, credential string
		wantHybridHint           bool
	}{
		{"owner", "X-Api-Key", "owner", true},
		{"agent", apiprotocol.AgentTokenHeader, token, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=missingterm", nil)
			req.Header.Set(tc.header, tc.credential)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			requirements.Equal(http.StatusOK, w.Code, w.Body.String())
			var response struct {
				Results         []json.RawMessage `json:"results"`
				HybridAvailable bool              `json:"hybrid_available"`
			}
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
			assertions.Empty(response.Results)
			assertions.Equal(tc.wantHybridHint, response.HybridAvailable)
		})
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=missingterm&mode=hybrid", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	requirements.Equal(http.StatusBadRequest, w.Code, w.Body.String())
	var response struct {
		Error string `json:"error"`
	}
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	assertions.Equal("unsupported_agent_scope", response.Error)
}

func TestAgentReadAuthorization(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	requestCount := 0
	st := testutil.NewTestStore(t)
	sources := make([]*store.Source, 2)
	ids := make([]int64, 2)
	for i, identifier := range []string{"allowed@example.test", "other@example.test"} {
		var err error
		sources[i], ids[i], err = testutil.CreateIndexedSourceMessage(t.Context(), st, identifier, strconv.Itoa(i), fmt.Sprintf("glacier source-%d", i), "")
		requirements.NoError(err)
		participant, err := st.EnsureParticipant(identifier, "", "example.test")
		requirements.NoError(err)
		requirements.NoError(st.ReplaceMessageRecipients(ids[i], "from", []int64{participant}, nil))
	}
	src, other := sources[0], sources[1]
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner-key", AgentAccess: true}}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, coll := range []struct {
		name string
		ids  []int64
	}{{"allowed", []int64{src.ID}}, {"mixed", []int64{src.ID, other.ID}}, {"empty", nil}} {
		members := coll.ids
		if len(members) == 0 {
			members = []int64{src.ID}
		}
		_, err := st.CreateCollectionContext(t.Context(), coll.name, "", members)
		requirements.NoError(err)
		if len(coll.ids) == 0 {
			requirements.NoError(st.RemoveSourcesFromCollectionContext(t.Context(), coll.name, members))
		}
	}
	requirements.NoError(os.MkdirAll(cfg.AttachmentsDir(), 0700))
	hash := strings.Repeat("a", 64)
	storagePath, err := msgexport.StoragePath(cfg.AttachmentsDir(), hash)
	requirements.NoError(err)
	requirements.NoError(os.MkdirAll(filepath.Dir(storagePath), 0700))
	requirements.NoError(os.WriteFile(storagePath, []byte("synthetic attachment"), 0600))
	requirements.NoError(os.WriteFile(filepath.Join(cfg.AttachmentsDir(), "sample.bin"), []byte("synthetic attachment"), 0600))
	requirements.NoError(st.UpsertAttachment(t.Context(), ids[0], "sample.bin", "application/octet-stream", "sample.bin", hash, 20))
	var attID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM attachments WHERE message_id=?"), ids[0]).Scan(&attID))
	outsideHash := strings.Repeat("b", 64)
	requirements.NoError(st.UpsertAttachment(t.Context(), ids[1], "outside.bin", "application/octet-stream", "outside.bin", outsideHash, 20))
	outsidePath, err := msgexport.StoragePath(cfg.AttachmentsDir(), outsideHash)
	requirements.NoError(err)
	requirements.NoError(os.MkdirAll(filepath.Dir(outsidePath), 0700))
	requirements.NoError(os.WriteFile(outsidePath, []byte("outside attachment"), 0600))
	for _, tc := range []struct{ path, permission string }{
		{"/api/v1/cli/accounts", "search.read"},
		{"/api/v1/cli/collections", "search.read"},
		{"/api/v1/cli/search?q=glacier", "search.read"},
		{"/api/v1/search?q=glacier", "search.read"},
		{"/api/v1/search/fast?q=glacier", "search.read"},
		{"/api/v1/aggregates", "search.read"},
		{"/api/v1/stats/total", "stats.read"},
		{"/api/v1/messages/filter", "search.read"},
		{"/api/v1/messages", "search.read"},
		{"/api/v1/aggregates/sub?view_type=senders&key=example.test", "search.read"},
		{"/api/v1/search/deep?q=glacier", "search.read"},
		{"/api/v1/search/domains?domains=example.test", "search.read"},
		{fmt.Sprintf("/api/v1/attachments/%d", attID), "attachment.read"},
		{"/api/v1/cli/attachment?content_hash=" + hash, "attachment.read"},
		{"/api/v1/attachments/" + hash + "/content", "attachment.read"},
		{fmt.Sprintf("/api/v1/cli/message/thread?id=%d", ids[0]), "message.read"},
		{"/api/v1/cli/stats", "stats.read"},
		{"/api/v1/stats", "stats.read"},
		{fmt.Sprintf("/api/v1/messages/%d", ids[0]), "message.read"},
		{fmt.Sprintf("/api/v1/cli/message?id=%d", ids[0]), "message.read"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			requirements := require.New(t)

			require.NoError(t, testutil.CheckMessageCodes(t.Context(), st))
			_, secret, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.Permission(tc.permission)}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
			requirements.NoError(err)
			for _, access := range []struct {
				name, token string
				code        int
			}{{"allowed", secret, 200}, {"missing permission", "", http.StatusForbidden}} {
				t.Run(access.name, func(t *testing.T) {
					assertions := assert.New(t)
					requirements := require.New(t)

					token := access.token
					if token == "" {
						_, token, _, err = srv.agentGrants.Issue("wrong", []agentgrant.Permission{agentgrant.PermissionDraftCreate}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
						requirements.NoError(err)
					}
					r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
					requestCount++
					r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1234", requestCount)
					r.Header.Set(apiprotocol.AgentTokenHeader, token)
					w := httptest.NewRecorder()
					srv.Router().ServeHTTP(w, r)
					assertions.Equal(access.code, w.Code, w.Body.String())
					if access.code == 200 {
						assertions.NotContains(w.Body.String(), "glacier source-1")
					}
					if access.code != 200 {
						assertions.Contains(w.Body.String(), tc.permission)
					}
				})
			}
		})
	}
	_, secret, _, err := srv.agentGrants.Issue("all reads", []agentgrant.Permission{"search.read", "stats.read", "message.read", "attachment.read"}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, tc := range []struct {
		path string
		code int
	}{
		{fmt.Sprintf("/api/v1/messages/%d", ids[1]), http.StatusNotFound},
		{fmt.Sprintf("/api/v1/cli/attachment?id=%d&content_hash=%s", attID, outsideHash), http.StatusNotFound},
		{"/api/v1/attachments/" + outsideHash + "/content", http.StatusNotFound},
		{"/api/v1/cli/attachment?content_hash=" + strings.Repeat("c", 64), http.StatusNotFound},
		{"/api/v1/attachments/" + strings.Repeat("c", 64) + "/content", http.StatusNotFound},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		requestCount++
		r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1234", requestCount)
		r.Header.Set(apiprotocol.AgentTokenHeader, secret)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		assertions.Equal(tc.code, w.Code, tc.path+": "+w.Body.String())
	}
	// An object outside the grant must be indistinguishable from a missing one.
	for _, pair := range [][2]string{
		{fmt.Sprintf("/api/v1/messages/%d", ids[1]), "/api/v1/messages/999999"},
		{"/api/v1/attachments/" + outsideHash + "/content", "/api/v1/attachments/" + strings.Repeat("c", 64) + "/content"},
		{"/api/v1/cli/attachment?content_hash=" + outsideHash, "/api/v1/cli/attachment?content_hash=" + strings.Repeat("c", 64)},
	} {
		bodies := [2]string{}
		for i, path := range pair {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
			requestCount++
			r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1234", requestCount)
			r.Header.Set(apiprotocol.AgentTokenHeader, secret)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			assertions.Equal(http.StatusNotFound, w.Code, path+": "+w.Body.String())
			bodies[i] = w.Body.String()
		}
		assertions.Equal(bodies[1], bodies[0], pair[0])
	}
	require.NoError(t, testutil.CheckMessageCodes(t.Context(), st))
	_, multiToken, _, err := srv.agentGrants.Issue("multiple sources", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}, {ID: other.ID, Type: other.SourceType, Identifier: other.Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, path := range []string{"/api/v1/cli/search?q=glacier", "/api/v1/cli/search?q=glacier&collection=mixed"} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, multiToken)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		requirements.Equal(http.StatusOK, w.Code, w.Body.String())
		assertions.Contains(w.Body.String(), "glacier source-0")
		assertions.Contains(w.Body.String(), "glacier source-1")
	}
}

func TestAgentReadSourceFilterPrecedence(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	sources := make([]*store.Source, 3)
	refs := make([]agentgrant.SourceRef, 2)
	for i := range sources {
		subject := fmt.Sprintf("glacier source-%d", i)
		source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, fmt.Sprintf("source-%d@example.test", i), "message", subject, subject)
		requirements.NoError(err)
		sources[i] = source
		participant, err := st.EnsureParticipant(source.Identifier, "", "example.test")
		requirements.NoError(err)
		requirements.NoError(st.ReplaceMessageRecipients(id, "from", []int64{participant}, nil))
		if i == 0 {
			conv, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Synthetic")
			requirements.NoError(err)
			extra, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: "second", MessageType: "email", Subject: sql.NullString{String: "glacier source-0-extra", Valid: true}})
			requirements.NoError(err)
			requirements.NoError(st.UpsertFTS(extra, "glacier source-0-extra", "", source.Identifier, "", ""))
		}
		if i < len(refs) {
			refs[i] = agentgrant.SourceRef{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}
		}
	}
	for _, coll := range []struct {
		name string
		ids  []int64
	}{{"allowed", []int64{sources[0].ID, sources[1].ID}}, {"one", []int64{sources[0].ID}}, {"mixed", []int64{sources[1].ID, sources[2].ID}}, {"empty", []int64{sources[0].ID}}} {
		_, err := st.CreateCollectionContext(t.Context(), coll.name, "", coll.ids)
		requirements.NoError(err)
	}
	requirements.NoError(st.RemoveSourcesFromCollectionContext(t.Context(), "empty", []int64{sources[0].ID}))
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	t.Cleanup(srv.agentGrants.Close)
	require.NoError(t, testutil.CheckMessageCodes(t.Context(), st))
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionStatsRead}, refs, time.Time{})
	requirements.NoError(err)
	requests := 0
	for _, route := range []struct {
		name, path, want string
		owner            bool
	}{
		{"CLI search", "/api/v1/cli/search?q=glacier", "glacier source-1", false},
		{"search", "/api/v1/search?q=glacier", "glacier source-1", false},
		{"fast search", "/api/v1/search/fast?q=glacier", "glacier source-1", true},
		{"deep search", "/api/v1/search/deep?q=glacier", "glacier source-1", false},
		{"filter", "/api/v1/messages/filter?limit=10", "glacier source-1", true},
		{"list", "/api/v1/messages?page=1", "glacier source-1", false},
		{"aggregates", "/api/v1/aggregates?view_type=senders", sources[1].Identifier, true},
		{"subaggregates", "/api/v1/aggregates/sub?view_type=senders", sources[1].Identifier, true},
		{"domains", "/api/v1/search/domains?domains=example.test", "glacier source-1", true},
		{"totals", "/api/v1/stats/total?hide_deleted=true", `"message_count":1`, true},
		{"stats", "/api/v1/stats?unused=1", `"total_messages":1`, false},
		{"CLI stats", "/api/v1/cli/stats?unused=1", `"total_messages":1`, false},
	} {
		t.Run(route.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, scope string
				status      int
			}{
				{"plural overrides scalar", fmt.Sprintf("source_id=%d&source_ids=%d", sources[0].ID, sources[1].ID), 200},
				{"ignored ungranted scalar", fmt.Sprintf("source_id=%d&source_ids=%d", sources[2].ID, sources[1].ID), 200},
				{"scalar", fmt.Sprintf("source_id=%d", sources[1].ID), 200},
				{"repeated plural", fmt.Sprintf("source_id=%d&source_ids=%d&source_ids=%d,%d", sources[0].ID, sources[1].ID, sources[1].ID, sources[1].ID), 200},
				{"malformed ignored scalar", fmt.Sprintf("source_id=bad&source_ids=%d", sources[1].ID), 400},
				{"scalar is not a list", fmt.Sprintf("source_id=%d,%d&source_ids=%d", sources[0].ID, sources[1].ID, sources[1].ID), 400},
				{"malformed plural", fmt.Sprintf("source_id=%d&source_ids=bad", sources[0].ID), 400},
				{"ungranted effective source", fmt.Sprintf("source_id=%d&source_ids=%d", sources[0].ID, sources[2].ID), 403},
				{"mixed collection cannot narrow", fmt.Sprintf("collection=mixed&source_ids=%d", sources[1].ID), 403},
				{"allowed collection narrowing", fmt.Sprintf("collection=allowed&source_id=%d&source_ids=%d", sources[0].ID, sources[1].ID), 200},
				{"ignored scalar outside collection", fmt.Sprintf("collection=allowed&source_id=%d&source_ids=%d", sources[2].ID, sources[1].ID), 200},
				{"ignored scalar outside account", fmt.Sprintf("account=%s&source_id=%d&source_ids=%d", sources[1].Identifier, sources[0].ID, sources[1].ID), 200},
				{"outside collection", fmt.Sprintf("collection=one&source_ids=%d", sources[1].ID), 403},
				{"outside account", fmt.Sprintf("account=%s&source_ids=%d", sources[0].Identifier, sources[1].ID), 403},
				{"empty collection cannot widen", fmt.Sprintf("collection=empty&source_ids=%d", sources[1].ID), 403},
			} {
				t.Run(tc.name, func(t *testing.T) {
					assertions := assert.New(t)
					requirements := require.New(t)
					for _, owner := range []bool{false, true} {
						if owner && (!route.owner || tc.name != "plural overrides scalar") {
							continue
						}
						req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, route.path+"&"+tc.scope, nil)
						requests++
						req.RemoteAddr = fmt.Sprintf("10.1.%d.%d:1234", requests/256, requests%256)
						if owner {
							req.Header.Set("Authorization", "Bearer owner")
						} else {
							req.Header.Set(apiprotocol.AgentTokenHeader, token)
						}
						w := httptest.NewRecorder()
						srv.Router().ServeHTTP(w, req)
						requirements.Equal(tc.status, w.Code, w.Body.String())
						switch tc.status {
						case 200:
							assertions.Contains(w.Body.String(), route.want)
							assertions.NotContains(w.Body.String(), "glacier source-0")
							assertions.NotContains(w.Body.String(), sources[0].Identifier)
							assertions.NotContains(w.Body.String(), sources[2].Identifier)
						case 400:
							assertions.Contains(w.Body.String(), "invalid_source")
						default:
							assertions.Contains(w.Body.String(), "permission_denied")
						}
					}
				})
			}
		})
	}
}

func TestAgentCollections(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("test", "scoped@example.test")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("test", "outside@example.test")
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceDisplayName(src.ID, "Selected archive"))
	conversation, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Synthetic")
	requirements.NoError(err)
	for _, key := range []string{"live", "deleted"} {
		_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conversation, SourceMessageID: key, MessageType: "email"})
		requirements.NoError(err)
	}
	requirements.NoError(st.MarkMessageDeleted(src.ID, "deleted"))
	for _, coll := range []struct {
		name string
		ids  []int64
	}{{"allowed", []int64{src.ID}}, {"mixed", []int64{src.ID, other.ID}}, {"empty", nil}} {
		members := coll.ids
		if len(members) == 0 {
			members = []int64{src.ID}
		}
		_, err := st.CreateCollectionContext(t.Context(), coll.name, "", members)
		requirements.NoError(err)
		if len(coll.ids) == 0 {
			requirements.NoError(st.RemoveSourcesFromCollectionContext(t.Context(), coll.name, members))
		}
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Stop the background search-index probe before the store and its directory are removed.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, secret, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{"search.read", "stats.read"}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, tc := range []struct {
		path string
		code int
	}{{"/api/v1/search/fast?q=glacier&collection=empty", 200}, {"/api/v1/cli/collections", 200}} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, secret)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		requirements.Equal(tc.code, w.Code, w.Body.String())
		if tc.code == 200 {
			assertions.NotContains(w.Body.String(), other.Identifier)
			assertions.NotContains(w.Body.String(), `"name":"mixed"`)
			if tc.path == "/api/v1/cli/collections" {
				assertions.NotContains(w.Body.String(), `"name":"empty"`)
				var response cliCollectionsResponse
				requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
				var allowed *cliCollectionResponse
				for i := range response.Collections {
					if response.Collections[i].Name == "allowed" {
						allowed = &response.Collections[i]
					}
				}
				requirements.NotNil(allowed)
				assertions.Equal(int64(1), allowed.MessageCount)
				assertions.Equal(int64(1), allowed.SourceDeletedCount)
				requirements.Len(allowed.Sources, 1)
				assertions.Equal("Selected archive", allowed.Sources[0].DisplayName)
			}
		}
	}
	requirements.NoError(st.AddSourcesToCollectionContext(t.Context(), "allowed", []int64{other.ID}))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats/total?collection=allowed", nil)
	r.Header.Set(apiprotocol.AgentTokenHeader, secret)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, r)
	assertions.Equal(http.StatusForbidden, w.Code, w.Body.String())
}

type agentThreadErrorEngine struct {
	query.Engine
	query.OriginalMessageReader

	err error
}

func (e *agentThreadErrorEngine) ListThread(context.Context, query.ThreadQuery) (*query.ThreadPage, error) {
	return nil, e.err
}

func TestAgentThreadErrors(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("test", "reader@example.test")
	require.NoError(t, err)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	originalReader, ok := engine.(query.OriginalMessageReader)
	require.True(t, ok)
	for _, tc := range []struct {
		name, path, code string
		status           int
		err              error
	}{
		{"invalid", "", "invalid_request", http.StatusBadRequest, nil},
		{"missing message", "?id=999999", "message_not_found", http.StatusNotFound, nil},
		{"missing thread", "?thread_id=missing", "thread_not_found", http.StatusNotFound, nil},
		{"backend", "?id=1", "internal_error", http.StatusInternalServerError, errors.New("synthetic backend failure")},
		{"cancelled", "?id=1", "query_canceled", http.StatusServiceUnavailable, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			reader := engine
			if tc.err != nil {
				reader = &agentThreadErrorEngine{Engine: engine, OriginalMessageReader: originalReader, err: tc.err}
			}
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: reader, Logger: testLogger()})
			t.Cleanup(srv.agentGrants.Close)
			_, secret, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
			requirements.NoError(err)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/thread"+tc.path, nil)
			r.Header.Set(apiprotocol.AgentTokenHeader, secret)
			w := httptest.NewRecorder()
			if tc.err == nil {
				srv.Router().ServeHTTP(w, r)
			} else {
				r = r.WithContext(context.WithValue(r.Context(), agentReadScopeKey{}, agentReadScope{ids: []int64{source.ID}}))
				srv.handleCLIMessageThread(w, r)
			}
			requireErrorCode(t, w, tc.status, tc.code)
			assertions.NotContains(w.Body.String(), "outside@example.test")
		})
	}
}

type observedThreadEngine struct {
	query.Engine
	query.OriginalMessageReader

	pages []*query.ThreadPage
}

func (e *observedThreadEngine) ListThread(ctx context.Context, q query.ThreadQuery) (*query.ThreadPage, error) {
	page, err := e.OriginalMessageReader.ListThread(ctx, q)
	if page != nil {
		e.pages = append(e.pages, page)
	}
	return page, err
}

func TestAgentThreadOutsideGrantLoadsNothing(t *testing.T) {
	requirements := require.New(t)
	f := newCLIOriginalFixture(t)
	allowed, err := f.st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	engine := f.srv.QueryEngine()
	originalReader, ok := engine.(query.OriginalMessageReader)
	requirements.True(ok)
	observed := &observedThreadEngine{Engine: engine, OriginalMessageReader: originalReader}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: f.st, Engine: observed, Logger: testLogger()})
	t.Cleanup(srv.agentGrants.Close)
	_, secret, grant, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: allowed.ID, Type: allowed.SourceType, Identifier: allowed.Identifier}}, time.Time{})
	requirements.NoError(err)

	owner := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/cli/message/thread?id=%d&all=true", f.withRaw), nil)
	owner.Header.Set("X-Api-Key", "owner")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, owner)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	requirements.Len(observed.pages, 1)
	requirements.Len(observed.pages[0].Messages, 2)

	for _, selector := range []string{
		fmt.Sprintf("id=%d&all=true", f.withRaw),
		fmt.Sprintf("id=%d&limit=500", f.withRaw),
		fmt.Sprintf("id=%d&limit=1&offset=1", f.withRaw),
		"source_message_id=provider-original&all=true",
		"thread_id=thread-original&all=true",
	} {
		t.Run(selector, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			observed.pages = nil
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/thread?"+selector, nil)
			r.Header.Set(apiprotocol.AgentTokenHeader, secret)
			requirements.Nil(srv.authorizeAgentRead(r, "getCLIMessageThread", &grant, agentgrant.PermissionMessageRead, 0, false))
			w := httptest.NewRecorder()
			srv.handleCLIMessageThread(w, r)
			code := cliErrorMessageNotFound
			if strings.HasPrefix(selector, "thread_id=") {
				code = "thread_not_found"
			}
			requireErrorCode(t, w, http.StatusNotFound, code)
			assertions.Empty(observed.pages, "an ungranted thread must not be loaded")
			assertions.NotContains(w.Body.String(), "provider-original")
		})
	}
}

func TestAgentTokenExpiryAPI(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	defer srv.agentGrants.Close()
	request := func(method, path, body, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		if token == "" {
			r.Header.Set("X-Api-Key", "owner")
		} else {
			r.Header.Set(apiprotocol.AgentTokenHeader, token)
		}
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w
	}
	future := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	var issued agentTokenIssueResponse
	for _, tc := range []struct {
		expires time.Time
		status  int
	}{{time.Time{}, 400}, {time.Now().Add(-time.Hour), 400}, {future, 201}} {
		body, err := json.Marshal(agentTokenIssueRequest{Label: "reader", Permissions: []string{"stats.read"}, SourceIDs: []int64{src.ID}, ExpiresAt: &tc.expires})
		requirements.NoError(err)
		w := request(http.MethodPost, agentTokensPath, string(body), "")
		requirements.Equal(tc.status, w.Code, w.Body.String())
		if tc.status == 201 {
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &issued))
			requirements.NotNil(issued.ExpiresAt)
			assertions.True(future.Equal(*issued.ExpiresAt))
		}
	}
	w := request(http.MethodGet, "/api/v1/cli/stats", "", issued.Secret)
	requirements.Equal(200, w.Code, w.Body.String())
	w = request(http.MethodGet, agentTokensPath, "", "")
	requirements.Equal(200, w.Code, w.Body.String())
	assertions.Contains(w.Body.String(), `"expires_at"`)
	w = request(http.MethodDelete, agentTokensPath+"/"+issued.ID, "", "")
	requirements.Equal(204, w.Code, w.Body.String())
	w = request(http.MethodGet, "/api/v1/cli/stats", "", issued.Secret)
	assertions.Equal(401, w.Code, "revocation must take effect immediately")
}

func TestAgentTokenSelf(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	t.Cleanup(srv.agentGrants.Close)
	ref := []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}
	readerID, reader, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, ref, time.Time{})
	requirements.NoError(err)
	_, drafter, _, err := srv.agentGrants.Issue("drafter", []agentgrant.Permission{agentgrant.PermissionDraftCreate}, ref, time.Time{})
	requirements.NoError(err)
	get := func(header, value string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, agentTokensPath+"/self", nil)
		r.Header.Set(header, value)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w
	}

	w := get(apiprotocol.AgentTokenHeader, reader)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var view agentTokenView
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &view))
	assertions.Equal(readerID, view.ID)
	assertions.Equal([]string{"message.read"}, view.Permissions)
	assertions.NotContains(w.Body.String(), reader, "the view must not echo the secret")

	w = get(apiprotocol.AgentTokenHeader, drafter)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.Contains(w.Body.String(), `"draft.create"`)
	assertions.NotContains(w.Body.String(), `"message.read"`)

	requireErrorCode(t, get("X-Api-Key", "owner"), http.StatusBadRequest, "agent_token_required")
	assertions.Equal(http.StatusUnauthorized, get(apiprotocol.AgentTokenHeader, "not-a-token").Code)
}

func TestAgentReadRetiredAccountWithoutSuccessor(t *testing.T) {
	st := testutil.NewTestStore(t)
	old, err := st.GetOrCreateSource("beeper", "old-bridge")
	require.NoError(t, err)
	current, err := st.GetOrCreateSource("beeper", "current-bridge")
	require.NoError(t, err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.ID, IntoSourceID: current.ID})
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, reader, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: old.ID, Type: old.SourceType, Identifier: old.Identifier}}, time.Time{})
	require.NoError(t, err)
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/accounts", nil)
	r.Header.Set(apiprotocol.AgentTokenHeader, reader)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, r)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var accounts cliAccountsResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &accounts))
	require.Len(t, accounts.Accounts, 1)
	assert.Equal(t, old.ID, accounts.Accounts[0].ID)
	assert.True(t, accounts.Accounts[0].Retired)
	assert.Zero(t, accounts.Accounts[0].MergedIntoSourceID)
}

func TestAgentReadScopeCounts(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("test", "stats@example.test")
	requirements.NoError(err)
	conv, err := st.EnsureConversationWithType(src.ID, "chat", "group_chat", "Synthetic")
	requirements.NoError(err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "chat-1", MessageType: "whatsapp"})
	requirements.NoError(err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "deleted-email", MessageType: "email"})
	requirements.NoError(err)
	requirements.NoError(st.MarkMessageDeleted(src.ID, "deleted-email"))
	requirements.NoError(st.UpdateSourceDisplayName(src.ID, "Reader archive"))
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: newExploreDuckDBFixture(t), Logger: testLogger()})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	get := func(path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w
	}

	// The list total counts the same message types the list returns.
	_, reader, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
	requirements.NoError(err)
	w := get("/api/v1/messages", reader)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var list MessageListResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &list))
	requirements.Len(list.Messages, 1)
	assertions.Equal(int64(1), list.Total)

	w = get("/api/v1/cli/accounts", reader)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var accounts cliAccountsResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &accounts))
	requirements.Len(accounts.Accounts, 1)
	assertions.Equal(src.ID, accounts.Accounts[0].ID)
	assertions.Equal(int64(1), accounts.Accounts[0].MessageCount)
	assertions.Equal(int64(1), accounts.Accounts[0].SourceDeletedCount)
	assertions.Equal("Reader archive", accounts.Accounts[0].DisplayName)

	// Discovery lists a source granted for any read permission.
	_, split, _, err := srv.agentGrants.Issue("split", []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionStatsRead}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}, {ID: other.ID, Type: other.SourceType, Identifier: other.Identifier}}, time.Time{})
	requirements.NoError(err)
	_, statsOnly, _, err := srv.agentGrants.Issue("stats only", []agentgrant.Permission{agentgrant.PermissionStatsRead}, []agentgrant.SourceRef{{ID: other.ID, Type: other.SourceType, Identifier: other.Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, token := range []string{split, statsOnly} {
		w = get("/api/v1/cli/accounts", token)
		requirements.Equal(http.StatusOK, w.Code, w.Body.String())
		assertions.Contains(w.Body.String(), other.Identifier)
	}

	// A grant whose sources no longer exist covers zero accounts, not one.
	_, gone, _, err := srv.agentGrants.Issue("gone", []agentgrant.Permission{agentgrant.PermissionStatsRead}, []agentgrant.SourceRef{{ID: 999, Type: "test", Identifier: "removed@example.test"}}, time.Time{})
	requirements.NoError(err)
	w = get("/api/v1/cli/stats", gone)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.NotContains(w.Body.String(), "scope_source_count")
	var cliStats cliStatsResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &cliStats))
	assertions.Zero(cliStats.Stats.TotalAccounts)
	w = get("/api/v1/stats", gone)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var plain StatsResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &plain))
	assertions.Zero(plain.TotalAccounts)
}

func TestAgentAttachmentCanonicalFallback(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	allowed, err := st.GetOrCreateSource("test", "reader@example.test")
	requirements.NoError(err)
	outside, err := st.GetOrCreateSource("test", "outside@example.test")
	requirements.NoError(err)
	hash := strings.Repeat("c", 64)
	var attachmentIDs []int64
	for _, source := range []*store.Source{outside, allowed} {
		conv, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Synthetic")
		requirements.NoError(err)
		id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: "message", MessageType: "email"})
		requirements.NoError(err)
		filename := "allowed.bin"
		if source.ID == outside.ID {
			filename = "private.bin"
		}
		requirements.NoError(st.UpsertAttachment(t.Context(), id, filename, "application/octet-stream", "cc/"+hash, hash, 8))
		var attachmentID int64
		requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM attachments WHERE message_id=?"), id).Scan(&attachmentID))
		attachmentIDs = append(attachmentIDs, attachmentID)
	}
	// Legacy canonical paths still identify blobs when content_hash is NULL or empty.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE attachments SET content_hash=NULL WHERE id=?"), attachmentIDs[1])
	requirements.NoError(err)
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	path, err := msgexport.StoragePath(cfg.AttachmentsDir(), hash)
	requirements.NoError(err)
	requirements.NoError(os.MkdirAll(filepath.Dir(path), 0700))
	requirements.NoError(os.WriteFile(path, []byte("fallback"), 0600))
	protected := newAgentReadGateStore(st)
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: protected, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	defer srv.agentGrants.Close()
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionAttachmentRead}, []agentgrant.SourceRef{{ID: allowed.ID, Type: allowed.SourceType, Identifier: allowed.Identifier}}, time.Time{})
	requirements.NoError(err)
	get := func(path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w
	}
	var privateMessageID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_id FROM attachments WHERE id=?"), attachmentIDs[0]).Scan(&privateMessageID))
	for i := range 24 {
		requirements.NoError(st.UpsertAttachment(t.Context(), privateMessageID, fmt.Sprintf("private-%d.bin", i), "application/octet-stream", "cc/"+hash, hash, 8))
	}
	for _, empty := range []any{nil, ""} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE attachments SET content_hash=? WHERE id=?"), empty, attachmentIDs[1])
		requirements.NoError(err)
		for _, path := range []string{"/api/v1/cli/attachment?content_hash=" + hash, "/api/v1/attachments/" + hash + "/content"} {
			before := protected.sourceLists.Load()
			w := get(path)
			assertions.Equal(before+1, protected.sourceLists.Load())
			assertions.Zero(protected.sourceLookups.Load())
			requirements.Equal(http.StatusOK, w.Code, w.Body.String())
			assertions.Equal("fallback", w.Body.String())
			assertions.NotContains(w.Header().Get("Content-Disposition"), "private.bin")
			if strings.Contains(path, "/content") {
				assertions.Contains(w.Header().Get("Content-Disposition"), "allowed.bin")
			}
		}
	}
	w := get(fmt.Sprintf("/api/v1/attachments/%d", attachmentIDs[0]))
	assertions.Equal(http.StatusNotFound, w.Code, w.Body.String())
	assertions.NotContains(w.Body.String(), "private.bin")
}

func TestAgentMessageReferenceScope(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	sources := make([]*store.Source, 2)
	ids := make([]int64, 2)
	for i, name := range []string{"outside@example.test", "allowed@example.test"} {
		var err error
		sources[i], err = st.GetOrCreateSource("test", name)
		requirements.NoError(err)
		conv, err := st.EnsureConversation(t.Context(), sources[i].ID, "thread", "Synthetic")
		requirements.NoError(err)
		ids[i], err = st.UpsertMessage(&store.Message{SourceID: sources[i].ID, ConversationID: conv, SourceMessageID: "shared", MessageType: "email"})
		requirements.NoError(err)
		participant, err := st.EnsureParticipant(name, "", "example.test")
		requirements.NoError(err)
		requirements.NoError(st.ReplaceMessageRecipients(ids[i], "from", []int64{participant}, nil))
	}
	outsideConv, err := st.EnsureConversation(t.Context(), sources[0].ID, "outside", "Synthetic")
	requirements.NoError(err)
	_, err = st.UpsertMessage(&store.Message{SourceID: sources[0].ID, ConversationID: outsideConv, SourceMessageID: "outside-only", MessageType: "email"})
	requirements.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), sources[1].ID, "numeric", "Synthetic")
	requirements.NoError(err)
	numericSourceMessage, err := st.UpsertMessage(&store.Message{SourceID: sources[1].ID, ConversationID: conv, SourceMessageID: strconv.FormatInt(ids[0], 10), MessageType: "email"})
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(srv.agentGrants.Close)
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: sources[1].ID, Type: sources[1].SourceType, Identifier: sources[1].Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, tc := range []struct {
		ref   string
		agent bool
		code  int
		id    int64
	}{
		{"shared", true, 200, ids[1]}, {"shared", false, 200, ids[0]},
		// An ungranted internal ID falls through to the granted message with that source ID.
		{strconv.FormatInt(ids[0], 10), true, 200, numericSourceMessage}, {strconv.FormatInt(ids[0], 10), false, 200, ids[0]},
		{"missing", true, 404, 0}, {"outside-only", true, 404, 0},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id="+tc.ref, nil)
		if tc.agent {
			req.Header.Set(apiprotocol.AgentTokenHeader, token)
		} else {
			req.Header.Set("Authorization", "Bearer owner")
		}
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requirements.Equal(tc.code, w.Code, w.Body.String())
		if tc.id != 0 {
			var response cliMessageResponse
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
			assertions.Equal(tc.id, response.ID)
		}
	}
	for i, tc := range []struct {
		path string
		code int
	}{
		{"source_message_id=shared", 200}, {"thread_id=thread", 200},
		{"source_message_id=outside-only", 404}, {"thread_id=outside", 404},
		{"id=999999&account=" + sources[1].Identifier, 404},
		{"source_message_id=missing&account=" + sources[1].Identifier, 404},
		{"thread_id=missing&account=" + sources[1].Identifier, 404},
		{"id=999999&account=unknown@example.test", 403},
		{"source_message_id=missing&account=unknown@example.test", 403},
		{"thread_id=missing&account=unknown@example.test", 403},
		{"id=999999&account=" + sources[0].Identifier, 403},
		{"source_message_id=missing&account=" + sources[0].Identifier, 403},
		{"thread_id=missing&account=" + sources[0].Identifier, 403},
		{"source_message_id=shared&account=" + sources[0].Identifier, 403},
		{"id=" + strconv.FormatInt(ids[0], 10), 404},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/thread?"+tc.path, nil)
		req.RemoteAddr = fmt.Sprintf("10.0.0.%d:1234", i+1)
		req.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requirements.Equal(tc.code, w.Code, w.Body.String())
		assertions.NotContains(w.Body.String(), sources[0].Identifier)
		if tc.code == 200 {
			var page struct {
				SourceID int64 `json:"source_id"`
				Messages []struct {
					ID int64 `json:"id"`
				} `json:"messages"`
			}
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
			assertions.Equal(sources[1].ID, page.SourceID)
			requirements.Len(page.Messages, 1)
			assertions.Equal(ids[1], page.Messages[0].ID)
		}
	}
	_, both, _, err := srv.agentGrants.Issue("both", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: sources[0].ID, Type: sources[0].SourceType, Identifier: sources[0].Identifier}, {ID: sources[1].ID, Type: sources[1].SourceType, Identifier: sources[1].Identifier}}, time.Time{})
	requirements.NoError(err)
	for _, ref := range []string{"source_message_id=shared", "thread_id=thread"} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/thread?"+ref, nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, both)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requireErrorCode(t, w, 409, "message_ambiguous")
		assertions.NotContains(w.Body.String(), sources[0].Identifier)
		assertions.NotContains(w.Body.String(), sources[1].Identifier)
	}
	for _, scope := range []struct {
		path string
		id   int64
	}{
		{"source_id=" + strconv.FormatInt(sources[0].ID, 10), ids[0]},
		{"source_id=" + strconv.FormatInt(sources[0].ID, 10) + "&source_ids=" + strconv.FormatInt(sources[1].ID, 10), ids[1]},
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/domains?domains=example.test&"+scope.path, nil)
		req.Header.Set("Authorization", "Bearer owner")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		requirements.Equal(200, w.Code, w.Body.String())
		var response FilteredMessagesResponse
		requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
		requirements.Len(response.Messages, 1)
		assertions.Equal(scope.id, response.Messages[0].ID)
	}
}

func TestAgentIncomingSenderScopesReads(t *testing.T) {
	requirementsForTest := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("test", "owner@example.test")
	requirementsForTest.NoError(err)
	_, err = st.EnsureConversation(t.Context(), src.ID, "thread", "private code")
	requirementsForTest.NoError(err)
	_, denied, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.test", "denied", "private code", "")
	requirementsForTest.NoError(err)
	_, allowed, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.test", "allowed", "allowed code", "")
	requirementsForTest.NoError(err)
	for _, entry := range []struct {
		id      int64
		address string
	}{{allowed, "codes@example.test"}, {denied, "other@example.test"}} {
		participant, err := st.EnsureParticipant(entry.address, "", "example.test")
		requirementsForTest.NoError(err)
		msg, err := st.GetMessage(entry.id)
		requirementsForTest.NoError(err)
		_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: src.ID, ConversationID: msg.ConversationID, SourceMessageID: msg.SourceMessageID, MessageType: "email", Subject: sql.NullString{String: msg.Subject, Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{participant}, EmailAddresses: []string{entry.address}}}})
		requirementsForTest.NoError(err)
		if entry.id == allowed {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE participants SET email_address = ? WHERE id = ?"), "changed@example.test", participant)
			requirementsForTest.NoError(err)
		}
	}
	_, err = st.CreateCollectionContext(t.Context(), "sender-scoped", "", []int64{src.ID})
	requirementsForTest.NoError(err)
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner-key", AgentAccess: true}}
	hash, content := strings.Repeat("b", 64), "synthetic private attachment"
	path, err := msgexport.StoragePath(cfg.AttachmentsDir(), hash)
	requirementsForTest.NoError(err)
	requirementsForTest.NoError(os.MkdirAll(filepath.Dir(path), 0700))
	requirementsForTest.NoError(os.WriteFile(path, []byte(content), 0600))
	requirementsForTest.NoError(st.UpsertAttachment(t.Context(), denied, "private.bin", "application/octet-stream", filepath.Join(hash[:2], hash), hash, len(content)))
	var deniedAttachment int64
	requirementsForTest.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM attachments WHERE message_id = ?"), denied).Scan(&deniedAttachment))
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { requirementsForTest.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	contentRoute := "/api/v1/attachments/" + hash + "/content"
	contentRequest := httptest.NewRequestWithContext(t.Context(), http.MethodGet, contentRoute, nil)
	contentRequest.Header.Set("X-Api-Key", "owner-key")
	contentResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(contentResponse, contentRequest)
	requirementsForTest.Equal(http.StatusOK, contentResponse.Code, contentResponse.Body.String())
	requirementsForTest.Equal(content, contentResponse.Body.String())
	body := fmt.Sprintf(`{"label":"reader","permissions":["search.read","message.read","stats.read","attachment.read","verification.read"],"source_ids":[%d],"incoming_senders":{"%d":["codes@example.test"]}}`, src.ID, src.ID)
	issue := httptest.NewRequestWithContext(t.Context(), http.MethodPost, agentTokensPath, strings.NewReader(body))
	issue.Header.Set("X-Api-Key", "owner-key")
	issue.Header.Set("Content-Type", "application/json")
	issued := httptest.NewRecorder()
	srv.Router().ServeHTTP(issued, issue)
	requirementsForTest.Equal(http.StatusCreated, issued.Code, issued.Body.String())
	var grant agentTokenIssueResponse
	requirementsForTest.NoError(json.Unmarshal(issued.Body.Bytes(), &grant))
	token := grant.Secret
	for _, tc := range []struct {
		path               string
		status             int
		contains, excludes string
	}{
		{"/api/v1/messages", http.StatusOK, "allowed code", "private code"},
		{"/api/v1/search?q=code", http.StatusOK, "allowed code", "private code"},
		{"/api/v1/messages/filter", http.StatusOK, "allowed code", "private code"},
		{"/api/v1/stats", http.StatusOK, `"total_messages":1`, `"total_messages":2`},
		{"/api/v1/stats/total", http.StatusOK, `"message_count":1`, `"message_count":2`},
		{"/api/v1/cli/stats", http.StatusOK, `"total_messages":1`, `"total_messages":2`},
		{"/api/v1/cli/accounts", http.StatusOK, `"message_count":1`, `"message_count":2`},
		{"/api/v1/cli/collections", http.StatusOK, `"message_count":1`, `"message_count":2`},
		{"/api/v1/aggregates?view=sender", http.StatusOK, `"key":"changed@example.test","count":1`, `"other@example.test"`},
		{fmt.Sprintf("/api/v1/cli/message/thread?id=%d", allowed), http.StatusOK, "allowed code", "private code"},
		{fmt.Sprintf("/api/v1/cli/message/thread?id=%d", denied), http.StatusNotFound, "", "private code"},
		{fmt.Sprintf("/api/v1/attachments/%d", deniedAttachment), http.StatusNotFound, "", "private.bin"},
		{contentRoute, http.StatusNotFound, "", content},
		{fmt.Sprintf("/api/v1/messages/%d", allowed), http.StatusOK, "allowed code", "private code"},
		{fmt.Sprintf("/api/v1/messages/%d", denied), http.StatusNotFound, "", "private code"},
		{"/api/v1/messages/changes", http.StatusForbidden, "permission_denied", "allowed code"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			r.Header.Set(apiprotocol.AgentTokenHeader, token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), tc.contains)
			assert.NotContains(t, w.Body.String(), tc.excludes)
		})
	}

	other, err := st.GetOrCreateSource("test", "other-account@example.test")
	requirementsForTest.NoError(err)
	_, err = st.EnsureConversation(t.Context(), other.ID, "thread", "other account title")
	requirementsForTest.NoError(err)
	_, otherID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "other-account@example.test", "other-message", "other subject", "")
	requirementsForTest.NoError(err)
	_, mixedToken, _, err := srv.agentGrants.Issue("mixed", []agentgrant.Permission{agentgrant.PermissionMessageRead, agentgrant.PermissionVerificationRead}, []agentgrant.SourceRef{
		{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier, IncomingSenderKeys: []string{"codes@example.test"}},
		{ID: other.ID, Type: other.SourceType, Identifier: other.Identifier},
	}, time.Time{})
	requirementsForTest.NoError(err)
	for _, tc := range []struct {
		id            int64
		want, exclude string
	}{{allowed, "allowed code", "private code"}, {otherID, "other account title", "private code"}} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", tc.id), nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, mixedToken)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		requirementsForTest.Equal(http.StatusOK, w.Code, w.Body.String())
		requirementsForTest.Contains(w.Body.String(), tc.want)
		requirementsForTest.NotContains(w.Body.String(), tc.exclude)
	}
}

func TestAgentReadUsesFallbackWhileFTSSearchNotReady(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite-specific deferred FTS search readiness test")
	requirements := require.New(t)
	assertions := assert.New(t)
	ctx := t.Context()

	dbPath := filepath.Join(t.TempDir(), "agent-fts-readiness.db")
	seed := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, msgID, err := testutil.CreateIndexedSourceMessage(ctx, seed, "agent-fts@example.test", "msg-agent-fts", "AgentFallbackSubject", "AgentBodyOnlyNeedle")
	requirements.NoError(err)
	require.NoError(t, testutil.CheckMessageCodes(t.Context(), seed))
	_, err = seed.DB().ExecContext(ctx, `
		DROP TABLE IF EXISTS messages_fts;
		DELETE FROM archive_metadata WHERE key = 'metadata_fts_version';
	`)
	requirements.NoError(err)
	requirements.NoError(seed.Close())

	st, err := store.OpenForTest(ctx, dbPath)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(st.Close()) })
	finish, err := st.PrepareSchemaForDaemonContext(ctx)
	requirements.NoError(err)
	requirements.NotNil(finish)
	requirements.False(st.FTSSearchReady())

	eng := query.NewSQLiteEngine(st.DB())
	eng.SetFTSSearchReady(st.FTSSearchReady)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}},
		Store:  st,
		Engine: eng,
		Logger: testLogger(),
	})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, grant, err := srv.agentGrants.Issue("agent", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
	requirements.NoError(err)

	// While deferred FTS backfill is pending, a delegated CLI search uses the
	// per-request scoped SQLiteEngine (agent_read.go -> newScopedSQLEngine) and
	// must fall back to subject/snippet matching while messages_fts is empty.
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q=AgentFallbackSubject", nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var fallbackResp struct {
		Results []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	}
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &fallbackResp))
	requirements.Len(fallbackResp.Results, 1, "agent CLI search must find subject via fallback while messages_fts is empty")
	assertions.Equal(msgID, fallbackResp.Results[0].ID)

	// Start both a delegated agent CLI search and a caller-scoped CLI search
	// before deferred FTS backfill finishes, pinning their SQLite WAL read
	// snapshots to the pre-backfill state where messages_fts is still empty.
	spanningAgentReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q=AgentFallbackSubject", nil)
	releaseAgentSpanning, apiErr := srv.beginAgentRead(spanningAgentReq, "searchCLI", &grant, agentgrant.PermissionSearchRead)
	requirements.Nil(apiErr)
	defer releaseAgentSpanning()

	spanningCallerReq := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q=AgentFallbackSubject", nil)
	releaseCallerSpanning, apiErr := srv.beginCallerRead(spanningCallerReq)
	requirements.Nil(apiErr)
	defer releaseCallerSpanning()
	// Execute one read to pin the deferred SQLite WAL read snapshot before finish runs.
	_, err = st.ListSourcesContext(spanningCallerReq.Context(), "")
	requirements.NoError(err)

	// Finish deferred backfill while both snapshots remain open.
	requirements.NoError(finish(ctx))
	requirements.True(st.FTSSearchReady())

	// Both in-flight requests must keep using fallback search against their
	// pre-backfill snapshots instead of querying empty messages_fts.
	wAgentSpanning := httptest.NewRecorder()
	srv.handleCLISearch(wAgentSpanning, spanningAgentReq)
	requirements.Equal(http.StatusOK, wAgentSpanning.Code, wAgentSpanning.Body.String())
	var spanningAgentResp struct {
		Results []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	}
	requirements.NoError(json.Unmarshal(wAgentSpanning.Body.Bytes(), &spanningAgentResp))
	requirements.Len(spanningAgentResp.Results, 1, "in-flight agent CLI search spanning FTS completion must keep fallback search")
	assertions.Equal(msgID, spanningAgentResp.Results[0].ID)
	storeSpanningMatches, _, err := st.SearchMessagesContext(spanningAgentReq.Context(), "AgentFallbackSubject", 0, 10)
	requirements.NoError(err)
	requirements.Len(storeSpanningMatches, 1, "store search inside a pre-backfill read snapshot must keep fallback search")
	assertions.Equal(msgID, storeSpanningMatches[0].ID)
	releaseAgentSpanning()

	wCallerSpanning := httptest.NewRecorder()
	srv.handleCLISearch(wCallerSpanning, spanningCallerReq)
	releaseCallerSpanning()
	requirements.Equal(http.StatusOK, wCallerSpanning.Code, wCallerSpanning.Body.String())
	var spanningCallerResp struct {
		Results []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	}
	requirements.NoError(json.Unmarshal(wCallerSpanning.Body.Bytes(), &spanningCallerResp))
	requirements.Len(spanningCallerResp.Results, 1, "in-flight caller-scoped CLI search spanning FTS completion must keep fallback search")
	assertions.Equal(msgID, spanningCallerResp.Results[0].ID)

	// Subsequent requests opened after backfill finishes use FTS5 and match body-only terms.
	req2 := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q=AgentBodyOnlyNeedle", nil)
	req2.Header.Set(apiprotocol.AgentTokenHeader, token)
	w2 := httptest.NewRecorder()
	srv.Router().ServeHTTP(w2, req2)
	requirements.Equal(http.StatusOK, w2.Code, w2.Body.String())
	var ftsResp struct {
		Results []struct {
			ID int64 `json:"id"`
		} `json:"results"`
	}
	requirements.NoError(json.Unmarshal(w2.Body.Bytes(), &ftsResp))
	requirements.Len(ftsResp.Results, 1, "agent CLI search must switch to FTS once backfill finishes")
	assertions.Equal(msgID, ftsResp.Results[0].ID)
}

func TestAgentChangeFeedScopeAndCursor(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	a, aID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "feed-a@example.test", "a", "allowed feed", "")
	requirements.NoError(err)
	setChangesWatermark(t, st, "2020-01-01 00:00:00.000", aID)
	b, bID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "feed-b@example.test", "b", "private feed", "")
	requirements.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), b.ID, "outside", "Outside")
	requirements.NoError(err)
	const testScanBudget = 4
	tx, err := st.DB().BeginTx(t.Context(), nil)
	requirements.NoError(err)
	defer func() { _ = tx.Rollback() }()
	for i := 0; i <= testScanBudget; i++ {
		_, err = tx.ExecContext(t.Context(), st.Rebind(`INSERT INTO messages (source_id, conversation_id, source_message_id, message_type) VALUES (?, ?, ?, ?)`), b.ID, conv, fmt.Sprintf("outside-%d", i), "email")
		requirements.NoError(err)
	}
	_, err = tx.ExecContext(t.Context(), st.Rebind(`UPDATE messages SET content_changed_at = ? WHERE source_id = ?`), "2019-01-01 00:00:00.000", b.ID)
	requirements.NoError(err)
	requirements.NoError(tx.Commit())
	participant, err := st.EnsureParticipant("outside-person@example.test", "Outside", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(bID, "to", []int64{participant}, nil))
	person, _, err := st.CreatePersonFromParticipant(participant)
	requirements.NoError(err)
	wrapped := &changeFeedProbeStore{changeFeedProbeTestStore: st}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner-key", AgentAccess: true}}, Store: wrapped, Logger: testLogger()})
	srv.changesScanBudget = testScanBudget
	t.Cleanup(srv.agentGrants.Close)
	relaxChangeFeedRateLimit(t, srv)
	ref := func(s *store.Source) agentgrant.SourceRef {
		return agentgrant.SourceRef{ID: s.ID, Type: s.SourceType, Identifier: s.Identifier}
	}
	issue := func(perms []agentgrant.Permission, refs []agentgrant.SourceRef) string {
		_, token, _, err := srv.agentGrants.Issue("feed", perms, refs, time.Time{})
		requirements.NoError(err)
		return token
	}
	one := issue([]agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{ref(a)})
	same := issue([]agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{ref(a)})
	wider := issue([]agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{ref(a), ref(b)})
	denied := issue([]agentgrant.Permission{agentgrant.PermissionStatsRead}, []agentgrant.SourceRef{ref(a)})
	get := func(token, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/changes"+query, nil)
		if token == "owner" {
			req.Header.Set("Authorization", "Bearer owner-key")
		} else {
			req.Header.Set(apiprotocol.AgentTokenHeader, token)
		}
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	assertions.Equal(http.StatusBadRequest, get(one, "?limit=bad").Code)
	assertions.Zero(wrapped.probes.Load())
	response := get(one, "?limit=1")
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Contains(response.Body.String(), "allowed feed")
	var page ChangesResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &page))
	requirements.Len(page.Messages, 1)
	assertions.Equal(aID, page.Messages[0].ID)
	assertions.Equal(1, page.Count)
	assertions.False(page.HasMore)
	position, err := decodeChangesCursor(page.NextCursor)
	requirements.NoError(err)
	after, hasID := position.cursor.AfterID()
	requirements.True(hasID)
	assertions.Equal(aID, after)
	cursor := "?cursor=" + url.QueryEscape(page.NextCursor)
	caughtUp := get(one, cursor)
	requirements.Equal(http.StatusOK, caughtUp.Code)
	var emptyPage ChangesResponse
	requirements.NoError(json.Unmarshal(caughtUp.Body.Bytes(), &emptyPage))
	assertions.Empty(emptyPage.Messages)
	assertions.False(emptyPage.HasMore)
	advanced, err := decodeChangesCursor(emptyPage.NextCursor)
	requirements.NoError(err)
	assertions.True(advanced.cursor.At().After(position.cursor.At()))
	_, hasID = advanced.cursor.AfterID()
	assertions.False(hasID)
	emptyGrant := issue([]agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: 999999, Type: "test", Identifier: "gone@example.test"}})
	emptyResponse := get(emptyGrant, "")
	requirements.Equal(http.StatusOK, emptyResponse.Code)
	requirements.NoError(json.Unmarshal(emptyResponse.Body.Bytes(), &emptyPage))
	assertions.Empty(emptyPage.Messages)
	assertions.Zero(emptyPage.Count)
	assertions.False(emptyPage.HasMore)
	emptyPosition, err := decodeChangesCursor(emptyPage.NextCursor)
	requirements.NoError(err)
	_, hasID = emptyPosition.cursor.AfterID()
	assertions.False(hasID)
	assertions.Equal(http.StatusOK, get(same, cursor).Code)
	assertions.Equal(http.StatusBadRequest, get(wider, cursor).Code)
	assertions.Equal(http.StatusBadRequest, get("owner", cursor).Code)
	ownerPage := get("owner", "")
	requirements.Equal(http.StatusOK, ownerPage.Code)
	var ownerChanges ChangesResponse
	requirements.NoError(json.Unmarshal(ownerPage.Body.Bytes(), &ownerChanges))
	assertions.Equal(http.StatusOK, get(one, "?cursor="+url.QueryEscape(ownerChanges.NextCursor)).Code)
	assertions.Equal(http.StatusForbidden, get(denied, "").Code)
	assertions.Equal(http.StatusForbidden, get(one, fmt.Sprintf("?source_id=%d", b.ID)).Code)
	assertions.Equal(http.StatusForbidden, get(one, fmt.Sprintf("?source_id=%d&source_id=%d", a.ID, b.ID)).Code)
	assertions.Equal(http.StatusOK, get(one, fmt.Sprintf("?source_id=%d&source_id=%d", a.ID, a.ID)).Code)
	assertions.Equal(http.StatusBadRequest, get(one, "?source_id="+strings.TrimSuffix(strings.Repeat(strconv.FormatInt(b.ID, 10)+",", 51), ",")).Code)
	outside := get(one, fmt.Sprintf("?person_id=%d", person.ID))
	missing := get(one, "?person_id=999999999")
	assertions.Equal(http.StatusForbidden, outside.Code)
	assertions.Equal(outside.Body.String(), missing.Body.String())
	_, _, err = st.RemoveSourceSerialized(t.Context(), a.ID)
	requirements.NoError(err)
	replacement, replacementID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, a.Identifier, "replacement", "replacement feed", "")
	requirements.NoError(err)
	assertions.NotEqual(a.ID, replacement.ID)
	setChangesWatermark(t, st, "2020-01-02 00:00:00.000", replacementID)
	replayed := get(one, cursor)
	assertions.Equal(http.StatusOK, replayed.Code)
	assertions.Contains(replayed.Body.String(), "replacement feed")
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{context.Canceled, http.StatusServiceUnavailable, "query_canceled"},
		{context.DeadlineExceeded, http.StatusServiceUnavailable, "query_timeout"},
		{errors.New("bound failed"), http.StatusInternalServerError, "internal_error"},
	} {
		wrapped.beginErr = tc.err
		w := get(one, "")
		assertions.Equal(tc.status, w.Code)
		assertions.Contains(w.Body.String(), tc.code)
	}
}

func TestChangeFeedGrantDigestUsesStableSourceReferences(t *testing.T) {
	assertions := assert.New(t)
	a := agentgrant.SourceRef{ID: 1, Type: "gmail", Identifier: "a@example.com", SenderKeys: []string{"old"}}
	b := agentgrant.SourceRef{ID: 2, Type: "gmail", Identifier: "b@example.com"}
	filter := func(refs ...agentgrant.SourceRef) changesFilter {
		var f changesFilter
		f = f.bindGrant(&agentgrant.Grant{Sources: refs})
		return f
	}
	original := filter(a, b)
	a.ID = 99
	a.SenderKeys = []string{"new"}
	same := filter(b, a)
	assertions.NotEmpty(original.digest())
	assertions.Equal(original.digest(), same.digest())
	assertions.NotEqual(original.digest(), filter(a).digest())
	assertions.NotEqual(original.digest(), (changesFilter{}).digest())
	emptyGrant := filter()
	assertions.NotEmpty(emptyGrant.digest())
	assertions.NotEqual(emptyGrant.digest(), (changesFilter{}).digest())
	assertions.NotEqual(emptyGrant.digest(), original.digest())
}

func TestAgentCLISourceOnly(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "message", "Project plan", "")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	t.Cleanup(srv.agentGrants.Close)
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead}, []agentgrant.SourceRef{{ID: src.ID, Type: src.SourceType, Identifier: src.Identifier}}, time.Time{})
	require.NoError(t, err)
	get := func(params string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?"+params, nil)
		req.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		return w
	}
	w := get(fmt.Sprintf("source_id=%d", src.ID))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "Project plan")
	w = get("q=Project&source_id=")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
}

func TestAccountMergeWaitsForRunningAgentReads(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.com", "message", "subject", "body")
	require.NoError(t, err)
	protected := newAgentReadGateStore(st)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: protected, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(srv.agentGrants.Close)
	_, token, _, err := srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier}}, time.Time{})
	require.NoError(t, err)
	get := func() int {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", id), nil)
		r.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w.Code
	}
	from := &store.Source{SourceType: source.SourceType, Identifier: "history@example.com"}
	var during error
	protected.onSources = func() {
		ended, cancel := context.WithCancel(t.Context())
		cancel()
		_, during = srv.endWidenedGrants(ended, from, source, false)
	}
	assert.Equal(t, http.StatusOK, get())
	require.ErrorIs(t, during, agentgrant.ErrInUse, "the read was still running")
	protected.onSources = nil

	finish, err := srv.endWidenedGrants(t.Context(), from, source, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"reader"}, finish(true))
	assert.Equal(t, http.StatusUnauthorized, get())
}

func TestAgentReadsLeaveOutContactDetailsOfOtherAccounts(t *testing.T) {
	t.Run("same address", func(t *testing.T) { testContactDetailsOfOtherAccounts(t, "alice@example.net") })
	t.Run("another address on the message", func(t *testing.T) { testContactDetailsOfOtherAccounts(t, "old@example.org") })
}

// recorded is the address of the contact on the message in the granted account.
func testContactDetailsOfOtherAccounts(t *testing.T, recorded string) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	granted, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "work@example.com", "message", "glacier", "body")
	requirements.NoError(err)
	private, privateID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "home@example.com", "private", "other", "body")
	requirements.NoError(err)
	requirements.NotEqual(granted.ID, private.ID)
	alice, err := st.EnsureParticipant("alice@example.net", "Alice Private", "example.net")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET phone_number = '+15550100' WHERE id = ?`), alice)
	requirements.NoError(err)
	for message, address := range map[int64]string{id: recorded, privateID: "alice@example.net"} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), alice, message)
		requirements.NoError(err)
		for _, role := range []string{"from", "to"} {
			requirements.NoError(st.ReplaceMessageRecipients(message, role, []int64{alice}, nil))
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_recipients SET email_address = ? WHERE message_id = ?`), address, message)
			requirements.NoError(err)
		}
	}
	require.NoError(t, testutil.CheckMessageCodes(t.Context(), st))
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	withEngine := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: engine, Logger: testLogger()})
	withStore := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Logger: testLogger()})
	detail := fmt.Sprintf("/api/v1/messages/%d", id)
	for _, tc := range []struct {
		srv  *Server
		path string
	}{
		{withEngine, detail}, {withStore, detail}, {withEngine, "/api/v1/messages"}, {withEngine, "/api/v1/messages/filter"},
		{withEngine, "/api/v1/search?q=glacier"}, {withEngine, "/api/v1/search/fast?q=glacier"}, {withEngine, "/api/v1/cli/search?q=glacier"},
		{withEngine, fmt.Sprintf("/api/v1/cli/message?id=%d", id)}, {withEngine, fmt.Sprintf("/api/v1/cli/message/thread?id=%d", id)},
	} {
		t.Run(tc.path, func(t *testing.T) {
			get := func(header, value string) string {
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
				r.Header.Set(header, value)
				w := httptest.NewRecorder()
				tc.srv.Router().ServeHTTP(w, r)
				require.Equal(t, http.StatusOK, w.Code, w.Body.String())
				return w.Body.String()
			}
			_, token, _, err := tc.srv.agentGrants.Issue("reader", []agentgrant.Permission{agentgrant.PermissionSearchRead, agentgrant.PermissionMessageRead}, []agentgrant.SourceRef{{ID: granted.ID, Type: granted.SourceType, Identifier: granted.Identifier}}, time.Time{})
			require.NoError(t, err)
			agent := get(apiprotocol.AgentTokenHeader, token)
			assert.Contains(t, agent, recorded)
			if recorded != "alice@example.net" {
				assert.NotContains(t, agent, "alice@example.net")
			}
			assert.NotContains(t, agent, "Alice Private")
			assert.NotContains(t, agent, "15550100")
			assert.Contains(t, get("X-Api-Key", "owner"), "Alice Private", "the owner still sees the name")
		})
	}
	t.Cleanup(withEngine.agentGrants.Close)
	t.Cleanup(withStore.agentGrants.Close)
}

func TestCleanContactLabelKeepsWhatIsAllowed(t *testing.T) {
	st := testutil.NewTestStore(t)
	granted, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "work@example.com", "message", "glacier", "body")
	require.NoError(t, err)
	_, privateID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "home@example.com", "private", "other", "body")
	require.NoError(t, err)
	alice, err := st.EnsureParticipant("alice@example.net", "Alice\t", "example.net")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET display_name = ?, phone_number = '+15550100' WHERE id = ?`), "Alice\t", alice)
	require.NoError(t, err)
	for _, message := range []int64{id, privateID} {
		require.NoError(t, st.ReplaceMessageRecipients(message, "from", []int64{alice}, nil))
	}
	// Contacts of a chat service, whose names look like a name with an address.
	bob, err := st.EnsureParticipantByIdentifier("slack", "T1:U1", "Bob <bob@example.net>")
	require.NoError(t, err)
	carol, err := st.EnsureParticipantByIdentifier("slack", "T1:U2", "Carol <carol@example.net>")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipients(privateID, "to", []int64{bob, carol}, nil))
	require.NoError(t, st.ReplaceMessageRecipients(id, "to", []int64{bob, carol}, []string{"", "Carol <carol@example.net>"}))
	dave, err := st.EnsureParticipantByIdentifier("slack", "T1:U3", "Dave <dave@example.net>")
	require.NoError(t, err)
	daveMail, err := st.EnsureParticipant("dave@example.net", "Dave", "example.net")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipients(privateID, "cc", []int64{dave}, nil))
	require.NoError(t, st.ReplaceMessageRecipients(id, "cc", []int64{dave, daveMail}, nil))
	values, err := st.ForeignContactValuesContext(sourcescope.WithSourceIDs(t.Context(), []int64{granted.ID}), []int64{id})
	require.NoError(t, err)
	for label, want := range map[string]string{
		"Bob <bob@example.net>":       "",
		"Carol <carol@example.net>":   "Carol <carol@example.net>",
		"Dave <dave@example.net>":     "Dave <dave@example.net>",
		"Alice\t <alice@example.net>": "alice@example.net",
		"Alice <+15550100>":           "",
		"Work Name <+15550100>":       "Work Name",
		"Work Name <a@example.com>":   "Work Name <a@example.com>",
		"+15550100":                   "",
		"alice@example.net":           "alice@example.net",
	} {
		assert.Equal(t, want, values[id].CleanLabel(label), label)
	}
}

func TestCleanSenderUsesPhoneWithoutEmail(t *testing.T) {
	st := testutil.NewTestStore(t)
	granted, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "work@example.com", "message", "glacier", "body")
	require.NoError(t, err)
	_, privateID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "home@example.com", "private", "other", "body")
	require.NoError(t, err)
	private, err := st.EnsureParticipant("sam@example.net", "Sam", "example.net")
	require.NoError(t, err)
	caller, err := st.EnsureParticipant("caller@example.net", "Sam", "example.net")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET email_address = NULL, phone_number = '+15550100' WHERE id = ?`), caller)
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageRecipients(id, "from", []int64{caller}, nil))
	require.NoError(t, st.ReplaceMessageRecipients(id, "to", []int64{private}, nil))
	require.NoError(t, st.ReplaceMessageRecipients(privateID, "from", []int64{private}, nil))
	values, err := st.ForeignContactValuesContext(sourcescope.WithSourceIDs(t.Context(), []int64{granted.ID}), []int64{id})
	require.NoError(t, err)
	name, email, phone := "Sam", "", "+15550100"
	cleanSender(&name, &email, &phone, values[id])
	assert.Equal(t, []string{"Sam", "", "+15550100"}, []string{name, email, phone})
	name, email, phone = "Sam", "sam@example.net", ""
	cleanSender(&name, &email, &phone, values[id])
	assert.Equal(t, []string{"", "sam@example.net", ""}, []string{name, email, phone})
}

func TestAgentCalendarEventReadsNeedTheirOwnPermission(t *testing.T) {
	st := testutil.NewTestStore(t)
	calendar, err := st.GetOrCreateSource("gcal", "owner@example.com/team@example.com")
	require.NoError(t, err)
	id, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{SourceID: calendar.ID, SourceMessageID: "event", MessageType: gcal.MessageTypeCalendarEvent,
			Subject: sql.NullString{String: "Board meeting", Valid: true}},
		Conversation: &store.ConversationPersistData{SourceConversationID: "event", ConversationType: "calendar"},
		BodyText:     sql.NullString{String: "Agenda", Valid: true},
	})
	require.NoError(t, err)
	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	for name, options := range map[string]ServerOptions{
		"engine": {Config: cfg, Store: st, Engine: engine, Logger: testLogger()},
		"store":  {Config: cfg, Store: st, Logger: testLogger()},
	} {
		srv := NewServerWithOptions(options)
		t.Cleanup(srv.agentGrants.Close)
		paths := []string{fmt.Sprintf("/api/v1/messages/%d", id)}
		if name == "engine" {
			paths = append(paths, fmt.Sprintf("/api/v1/cli/message?id=%d", id), fmt.Sprintf("/api/v1/cli/message/thread?id=%d", id))
		}
		for _, path := range paths {
			t.Run(name+path, func(t *testing.T) {
				for _, allowed := range []bool{false, true} {
					permissions := []agentgrant.Permission{agentgrant.PermissionMessageRead}
					if allowed {
						permissions = append(permissions, agentgrant.PermissionCalendarEventRead)
					}
					_, token, _, err := srv.agentGrants.Issue("reader", permissions, []agentgrant.SourceRef{{ID: calendar.ID, Type: calendar.SourceType, Identifier: calendar.Identifier}}, time.Time{})
					require.NoError(t, err)
					r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
					r.Header.Set(apiprotocol.AgentTokenHeader, token)
					w := httptest.NewRecorder()
					srv.Router().ServeHTTP(w, r)
					if allowed {
						assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
						assert.Contains(t, w.Body.String(), "Board meeting")
						continue
					}
					assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
					assert.Contains(t, w.Body.String(), "calendar.event.read")
					assert.NotContains(t, w.Body.String(), "Board meeting")
				}
			})
		}
	}
}

func TestAgentCalendarEventsHiddenFromReadsWithoutPermission(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	mail, mailID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "mail@example.test", "mail-1", "glacier mail", "glacier email body")
	requirements.NoError(err)
	mailSender, err := st.EnsureParticipant("mail@example.test", "Mail Sender", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(mailID, "from", []int64{mailSender}, nil))

	calendar, err := st.GetOrCreateSource("gcal", "owner@example.test/team@example.test")
	requirements.NoError(err)
	eventID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        calendar.ID,
			SourceMessageID: "cal-event-1",
			MessageType:     gcal.MessageTypeCalendarEvent,
			Subject:         sql.NullString{String: "glacier board review", Valid: true},
			Snippet:         sql.NullString{String: "glacier private agenda", Valid: true},
		},
		Conversation: &store.ConversationPersistData{SourceConversationID: "cal-event-1", ConversationType: "calendar"},
		BodyText:     sql.NullString{String: "glacier private agenda", Valid: true},
	})
	requirements.NoError(err)
	organizer, err := st.EnsureParticipant("organizer@example.test", "Board Organizer", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(eventID, "from", []int64{organizer}, nil))
	requirements.NoError(st.UpsertFTS(eventID, "glacier board review", "glacier private agenda", "organizer@example.test", "", ""))

	cfg := &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}
	calHash := strings.Repeat("d", 64)
	calPath, err := msgexport.StoragePath(cfg.AttachmentsDir(), calHash)
	requirements.NoError(err)
	requirements.NoError(os.MkdirAll(filepath.Dir(calPath), 0700))
	requirements.NoError(os.WriteFile(calPath, []byte("secret board deck"), 0600))
	requirements.NoError(st.UpsertAttachment(t.Context(), eventID, "board-deck.pdf", "application/pdf", filepath.Join(calHash[:2], calHash), calHash, len("secret board deck")))
	var calAttID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id FROM attachments WHERE message_id = ?"), eventID).Scan(&calAttID))
	requirements.NoError(testutil.CheckMessageCodes(t.Context(), st))

	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	relaxChangeFeedRateLimit(t, srv)

	refs := []agentgrant.SourceRef{
		{ID: mail.ID, Type: mail.SourceType, Identifier: mail.Identifier},
		{ID: calendar.ID, Type: calendar.SourceType, Identifier: calendar.Identifier},
	}
	calRef := []agentgrant.SourceRef{{ID: calendar.ID, Type: calendar.SourceType, Identifier: calendar.Identifier}}
	basePerms := []agentgrant.Permission{
		agentgrant.PermissionSearchRead,
		agentgrant.PermissionMessageRead,
		agentgrant.PermissionStatsRead,
		agentgrant.PermissionAttachmentRead,
	}
	_, withoutCal, _, err := srv.agentGrants.Issue("no-calendar", basePerms, refs, time.Time{})
	requirements.NoError(err)
	_, withCal, _, err := srv.agentGrants.Issue("with-calendar", append(basePerms, agentgrant.PermissionCalendarEventRead), refs, time.Time{})
	requirements.NoError(err)
	_, withoutCalOnly, _, err := srv.agentGrants.Issue("no-calendar-single", basePerms, calRef, time.Time{})
	requirements.NoError(err)
	_, withCalOnly, _, err := srv.agentGrants.Issue("with-calendar-single", append(basePerms, agentgrant.PermissionCalendarEventRead), calRef, time.Time{})
	requirements.NoError(err)

	requestCount := 0
	get := func(token, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
		requestCount++
		r.RemoteAddr = fmt.Sprintf("10.2.%d.%d:1234", requestCount/256, requestCount%256)
		r.Header.Set(apiprotocol.AgentTokenHeader, token)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, r)
		return w
	}

	for _, tc := range []struct {
		name            string
		path            string
		singleSource    bool
		withoutStatus   int
		withoutContains string
		withoutExcludes string
		withStatus      int
		withContains    string
	}{
		{"CLI search", "/api/v1/cli/search?q=glacier", false, http.StatusOK, "glacier mail", "glacier board review", http.StatusOK, "glacier board review"},
		{"CLI search calendar type", "/api/v1/cli/search?q=message_type:calendar_event", false, http.StatusOK, `"results":[]`, "glacier board review", http.StatusOK, "glacier board review"},
		{"search", "/api/v1/search?q=glacier", false, http.StatusOK, "glacier mail", "glacier board review", http.StatusOK, "glacier board review"},
		{"fast search", "/api/v1/search/fast?q=glacier", false, http.StatusOK, "glacier mail", "glacier board review", http.StatusOK, "glacier board review"},
		{"deep search", "/api/v1/search/deep?q=glacier", true, http.StatusOK, `"messages":[]`, "glacier board review", http.StatusOK, "glacier board review"},
		{"list messages", "/api/v1/messages", false, http.StatusOK, `"total":1`, "glacier board review", http.StatusOK, "glacier board review"},
		{"filter messages", "/api/v1/messages/filter", false, http.StatusOK, "glacier mail", "glacier board review", http.StatusOK, "glacier board review"},
		{"filter calendar type", "/api/v1/messages/filter?message_type=calendar_event", false, http.StatusOK, `"messages":[]`, "glacier board review", http.StatusOK, "glacier board review"},
		{"change feed", "/api/v1/messages/changes", false, http.StatusOK, "glacier mail", "glacier board review", http.StatusOK, "glacier board review"},
		{"aggregates", "/api/v1/aggregates?view_type=senders&search_query=message_type:calendar_event", false, http.StatusOK, `"rows":[]`, "organizer@example.test", http.StatusOK, "organizer@example.test"},
		{"subaggregates", "/api/v1/aggregates/sub?view_type=senders&message_type=calendar_event", false, http.StatusOK, `"rows":[]`, "organizer@example.test", http.StatusOK, "organizer@example.test"},
		{"stats", "/api/v1/stats", false, http.StatusOK, `"total_messages":1`, `"total_messages":2`, http.StatusOK, `"total_messages":2`},
		{"CLI stats", "/api/v1/cli/stats", false, http.StatusOK, `"total_messages":1`, `"total_messages":2`, http.StatusOK, `"total_messages":2`},
		{"total stats", "/api/v1/stats/total?search_query=message_type:calendar_event", false, http.StatusOK, `"message_count":0`, `"message_count":1`, http.StatusOK, `"message_count":1`},
		{"attachment metadata", fmt.Sprintf("/api/v1/attachments/%d", calAttID), false, http.StatusNotFound, "", "board-deck.pdf", http.StatusOK, "board-deck.pdf"},
		{"attachment content", "/api/v1/attachments/" + calHash + "/content", false, http.StatusNotFound, "", "secret board deck", http.StatusOK, "secret board deck"},
		{"CLI attachment", "/api/v1/cli/attachment?content_hash=" + calHash, false, http.StatusNotFound, "", "secret board deck", http.StatusOK, "secret board deck"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deniedToken, allowedToken := withoutCal, withCal
			if tc.singleSource {
				deniedToken, allowedToken = withoutCalOnly, withCalOnly
			}
			wWithout := get(deniedToken, tc.path)
			require.Equal(t, tc.withoutStatus, wWithout.Code, wWithout.Body.String())
			if tc.withoutContains != "" {
				assert.Contains(t, wWithout.Body.String(), tc.withoutContains)
			}
			assert.NotContains(t, wWithout.Body.String(), tc.withoutExcludes)

			wWith := get(allowedToken, tc.path)
			require.Equal(t, tc.withStatus, wWith.Code, wWith.Body.String())
			assert.Contains(t, wWith.Body.String(), tc.withContains)
		})
	}

	// Account discovery counts exclude calendar events when calendar.event.read is absent.
	wAccounts := get(withoutCal, "/api/v1/cli/accounts")
	requirements.Equal(http.StatusOK, wAccounts.Code, wAccounts.Body.String())
	var accounts cliAccountsResponse
	requirements.NoError(json.Unmarshal(wAccounts.Body.Bytes(), &accounts))
	for _, acc := range accounts.Accounts {
		if acc.ID == calendar.ID {
			assert.Zero(t, acc.MessageCount)
		}
	}

	// Change-feed cursors are bound to whether calendar events are visible.
	wFeed := get(withoutCal, "/api/v1/messages/changes")
	requirements.Equal(http.StatusOK, wFeed.Code, wFeed.Body.String())
	var page ChangesResponse
	requirements.NoError(json.Unmarshal(wFeed.Body.Bytes(), &page))
	requirements.NotEmpty(page.NextCursor)
	wMismatched := get(withCal, "/api/v1/messages/changes?cursor="+url.QueryEscape(page.NextCursor))
	assert.Equal(t, http.StatusBadRequest, wMismatched.Code, wMismatched.Body.String())
}
