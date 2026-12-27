package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/pack"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/api/inlinecache"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/muesli"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const ordinaryQueryCeiling = 20 * time.Millisecond

// stubEmbedder is an EmbeddingClient placeholder for tests where the
// engine never reaches the embed step (e.g. ResolveActiveForFingerprint
// fails first). Calling Embed signals a test bug — guard with a t.Fatal-
// style failure rather than returning silently.
type stubEmbedder struct{}

func (stubEmbedder) Embed(_ context.Context, _ []string) ([][]float32, error) {
	return nil, errors.New("stubEmbedder.Embed should not be called in this test")
}

func newTestServerWithMockStore(t *testing.T) (*Server, *mockStore) {
	t.Helper()

	store := &mockStore{
		stats: &StoreStats{
			MessageCount:       10,
			SourceDeletedCount: 4,
			ThreadCount:        5,
			SourceCount:        1,
			LabelCount:         3,
			AttachmentCount:    2,
			DatabaseSize:       1024,
		},
		messages: []APIMessage{
			{
				ID:             1,
				Subject:        "Test Subject",
				From:           "sender@example.com",
				To:             []string{"recipient@example.com"},
				SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				Snippet:        "This is a test message snippet",
				Labels:         []string{"INBOX"},
				HasAttachments: false,
				SizeEstimate:   1024,
				Body:           "This is the full message body text.",
				Attachments:    nil,
			},
		},
		total: 1,
	}

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Accounts: []config.AccountSchedule{
			{Email: "test@gmail.com", Schedule: "0 2 * * *", Enabled: true},
		},
	}

	sched := newMockScheduler()
	sched.scheduled["test@gmail.com"] = true

	srv := NewServer(cfg, store, sched, testLogger())
	return srv, store
}

func newCLIHandlerTestServer(st *mockStore) *Server {
	return NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
}

func servePOSTTestRequest(ctx context.Context, srv *Server, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp
}

func requireNDJSONResponse(t *testing.T, resp *httptest.ResponseRecorder) {
	t.Helper()

	require.Equal(t, http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Contains(t, resp.Header().Get("Content-Type"), "application/x-ndjson", "content type")
}

func decodeNDJSONEvents[T any](t *testing.T, body io.Reader) []T {
	t.Helper()

	var events []T
	dec := json.NewDecoder(body)
	for {
		var event T
		err := dec.Decode(&event)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err, "decode event")
		events = append(events, event)
	}
	return events
}

func TestHandleStats(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	bodyBytes := w.Body.Bytes()

	var resp StatsResponse
	require.NoError(json.Unmarshal(bodyBytes, &resp), "failed to decode response")

	assert.Equal(int64(10), resp.TotalMessages, "total_messages")
	assert.Equal(int64(10), resp.ActiveMessages, "active_messages")
	assert.Equal(int64(4), resp.SourceDeletedMessages, "source_deleted_messages")
	assert.Equal(int64(1), resp.TotalAccounts, "total_accounts")

	// No backend wired → vector_search field must be ABSENT, not
	// null. Re-decode into raw RawMessage so we distinguish the two:
	// `omitempty` plus a nil pointer drops the key entirely, while
	// any encoder bug that emits `"vector_search": null` would still
	// leave resp.VectorSearch == nil.
	var raw map[string]json.RawMessage
	require.NoError(json.Unmarshal(bodyBytes, &raw), "decode raw")
	_, exists := raw["vector_search"]
	assert.False(exists, "vector_search key present in JSON; want omitted entirely (raw=%s)", string(raw["vector_search"]))
	for _, size := range []int64{0, 1024} {
		body, err := json.Marshal(statsResponseFromStore(&store.Stats{DatabaseSize: size}))
		require.NoError(err)
		require.NoError(json.Unmarshal(body, &raw))
		assert.JSONEq(strconv.FormatInt(size, 10), string(raw["database_size_bytes"]))
	}
}

func TestHandleCLIStatsCollectionScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	_, err = st.CreateCollection("Important", "important mail", []int64{src.ID})
	require.NoError(err, "CreateCollection")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/stats?collection=Important", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp cliStatsResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("Important", resp.ScopeLabel, "scope label")
	assert.Equal(1, resp.ScopeSourceCount, "scope source count")
	assert.Equal(int64(1), resp.Stats.TotalAccounts, "scoped account count")
	assert.Equal(int64(0), resp.Stats.TotalMessages, "scoped message count")
}

func TestHandleCLIStatsAccountScopeIncludesAssociatedCalendarSources(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	gmail, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource gmail")
	calendar, err := st.GetOrCreateSource(gcal.SourceType, "alice@example.com/primary")
	require.NoError(err, "GetOrCreateSource calendar")
	require.NotEqual(gmail.ID, calendar.ID, "fixture source IDs")
	calendarConfig, err := json.Marshal(map[string]string{
		"account_email": "alice@example.com",
		"calendar_id":   "primary",
	})
	require.NoError(err, "marshal calendar config")
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), calendar.ID, string(calendarConfig)), "UpdateSourceSyncConfig")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/stats?account=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp cliStatsResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("alice@example.com", resp.ScopeLabel, "scope label")
	assert.Equal(2, resp.ScopeSourceCount, "scope source count")
	assert.Equal(int64(2), resp.Stats.TotalAccounts, "scoped account count")
}

func TestHandleCLIStatsAccountLookupErrorReturnsInternal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newTestServerWithMockStore(t)
	st.sourcesByLookupErr = errors.New("source index unavailable")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/stats?account=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusInternalServerError, w.Code, "status: %s", w.Body.String())

	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error response")
	assert.Equal("internal_error", resp.Error, "error code")
	assert.Equal("Failed to resolve CLI scope", resp.Message, "error message")
}

func TestMarkedCLIGlobalStatsCancellationInterruptsStore(t *testing.T) {
	t.Parallel()
	testMarkedCLIStatsCancellationInterruptsStore(t, "/api/v1/cli/stats", false)
}

func TestMarkedCLIScopedStatsCancellationInterruptsStore(t *testing.T) {
	t.Parallel()
	testMarkedCLIStatsCancellationInterruptsStore(
		t,
		"/api/v1/cli/stats?collection=Important",
		true,
	)
}

func testMarkedCLIStatsCancellationInterruptsStore(t *testing.T, target string, scoped bool) {
	t.Helper()
	require := require.New(t)
	assert := assert.New(t)

	callStarted := make(chan struct{})
	callReturned := make(chan struct{})
	releaseLegacyCall := make(chan struct{})
	handlerDone := make(chan struct{})

	legacyCall := func() {
		close(callStarted)
		<-releaseLegacyCall
		close(callReturned)
	}
	contextCall := func(ctx context.Context) error {
		close(callStarted)
		<-ctx.Done()
		close(callReturned)
		return ctx.Err()
	}

	st := &mockStore{
		collections: map[string]*store.CollectionWithSources{
			"Important": {
				Collection: store.Collection{Name: "Important"},
				SourceIDs:  []int64{7},
			},
		},
	}
	if scoped {
		st.getScopedStatsFunc = func([]int64) {
			legacyCall()
		}
		st.getScopedStatsCtxFunc = func(ctx context.Context, _ []int64) error {
			return contextCall(ctx)
		}
	} else {
		st.getStatsFunc = legacyCall
		st.getStatsContextFunc = contextCall
	}

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{
			APIPort: 8080,
			APIKey:  cliTimeoutTestAPIKey,
		}},
		Store:  st,
		Logger: testLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil).WithContext(ctx)
	req.Header.Set("X-Api-Key", cliTimeoutTestAPIKey)
	req.Header.Set(apiprotocol.ClientClassHeader, apiprotocol.ClientClassCLI)
	resp := httptest.NewRecorder()
	go func() {
		srv.Router().ServeHTTP(resp, req)
		close(handlerDone)
	}()
	t.Cleanup(func() {
		close(releaseLegacyCall)
		select {
		case <-handlerDone:
		case <-time.After(time.Second):
			assert.Fail("CLI stats handler did not finish during cleanup")
		}
	})

	select {
	case <-callStarted:
	case <-time.After(time.Second):
		require.FailNow("CLI stats store call did not start")
	}
	cancel()

	select {
	case <-callReturned:
	case <-time.After(time.Second):
		require.FailNow("CLI stats store call continued after marked request cancellation")
	}
	select {
	case <-handlerDone:
	case <-time.After(time.Second):
		require.FailNow("CLI stats handler did not return after store cancellation")
	}

	require.Equal(http.StatusServiceUnavailable, resp.Code, "status (body: %s)", resp.Body.String())
	var errResp ErrorResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&errResp), "decode error response")
	assert.Equal("query_canceled", errResp.Error, "error code")
}

func TestHandleCLICreateDeletionManifest(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	manifest := deletion.NewManifest("tui selection", []string{"gid1", "gid2"})
	manifest.CreatedBy = "tui"
	var saved *deletion.Manifest
	st := &mockStore{
		saveManifestFunc: func(_ context.Context, got *deletion.Manifest) error {
			saved = got
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)
	body, err := json.Marshal(manifest)
	require.NoError(err, "marshal manifest")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deletion-manifests", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	require.NotNil(saved, "saved manifest")
	assert.Equal(manifest.ID, saved.ID)
	assert.Equal("tui selection", saved.Description)
	assert.Equal([]string{"gid1", "gid2"}, saved.GmailIDs)
	assert.Equal(deletion.StatusPending, saved.Status)

	var decoded CLIDeletionManifestResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &decoded), "decode response")
	assert.Equal(manifest.ID, decoded.ID)
	assert.Equal(2, decoded.MessageCount)
}

func TestHandleCLICreateDeletionManifestRejectsTraversalID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	manifest := deletion.NewManifest("tui selection", []string{"gid1"})
	manifest.ID = "../../tokens/escape"
	saveCalled := false
	st := &mockStore{
		saveManifestFunc: func(_ context.Context, _ *deletion.Manifest) error {
			saveCalled = true
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)
	body, err := json.Marshal(manifest)
	require.NoError(err, "marshal manifest")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deletion-manifests", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
	assert.False(saveCalled, "save must not run for an invalid manifest ID")

	var decoded ErrorResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &decoded), "decode error response")
	assert.Equal("invalid_manifest_id", decoded.Error, "error code")
}

func TestHandleCLIIdentities(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource alice")
	oldMbox, err := st.GetOrCreateSource("mbox", "old-mbox")
	require.NoError(err, "GetOrCreateSource old mbox")
	require.NoError(st.AddAccountIdentity(alice.ID, "alice@example.com", "manual"), "AddAccountIdentity")
	_, err = st.CreateCollection("IdentityScope", "identity test", []int64{alice.ID, oldMbox.ID})
	require.NoError(err, "CreateCollection")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/identities?collection=IdentityScope", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp cliIdentitiesResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Rows, 2, "rows")

	assert.Equal("alice@example.com", resp.Rows[0].Account, "identity account")
	assert.Equal(alice.ID, resp.Rows[0].SourceID, "identity source ID")
	assert.Equal("gmail", resp.Rows[0].SourceType, "identity source type")
	assert.Equal("alice@example.com", resp.Rows[0].Identifier, "identity identifier")
	assert.Equal([]string{"manual"}, resp.Rows[0].Signals, "identity signals")
	require.NotNil(resp.Rows[0].ConfirmedAt, "identity confirmed_at")
	assert.False(resp.Rows[0].None, "identity none")

	assert.Equal("old-mbox", resp.Rows[1].Account, "none account")
	assert.Equal(oldMbox.ID, resp.Rows[1].SourceID, "none source ID")
	assert.Equal("mbox", resp.Rows[1].SourceType, "none source type")
	assert.Empty(resp.Rows[1].Identifier, "none identifier")
	assert.Empty(resp.Rows[1].Signals, "none signals")
	assert.Nil(resp.Rows[1].ConfirmedAt, "none confirmed_at")
	assert.True(resp.Rows[1].None, "none flag")
}

func TestHandleCLIIdentitiesPrimaryOnlyAccount(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource alice")
	cal, err := st.GetOrCreateSource(gcal.SourceType, "alice@example.com/primary")
	require.NoError(err, "GetOrCreateSource calendar")
	calendarConfig, err := json.Marshal(map[string]string{
		"account_email": "alice@example.com",
		"calendar_id":   "primary",
	})
	require.NoError(err, "marshal calendar config")
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), cal.ID, string(calendarConfig)), "UpdateSourceSyncConfig")
	require.NoError(st.AddAccountIdentity(alice.ID, "alice@example.com", "manual"), "AddAccountIdentity alice")
	require.NoError(st.AddAccountIdentity(cal.ID, "calendar-self@example.com", "manual"), "AddAccountIdentity calendar")

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/api/v1/cli/identities?account=alice@example.com&primary_only=true",
		nil,
	)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())
	var resp cliIdentitiesResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Rows, 1, "rows")
	assert.Equal(alice.ID, resp.Rows[0].SourceID, "primary source ID")
	assert.Equal("alice@example.com", resp.Rows[0].Account, "primary account")
	assert.Equal("alice@example.com", resp.Rows[0].Identifier, "primary identifier")
}

func TestHandleCLIIdentityAddAndRemove(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource alice")

	addReq := strings.NewReader(`{
		"account": "alice@example.com",
		"identifier": "extra@example.com",
		"signal": "manual"
	}`)
	addHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/identities", addReq)
	addResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(addResp, addHTTPReq)

	assert.Equal(http.StatusOK, addResp.Code, "add status: %s", addResp.Body.String())
	var addOut cliIdentityAddResponse
	require.NoError(json.NewDecoder(addResp.Body).Decode(&addOut), "decode add response")
	assert.Equal("alice@example.com", addOut.Account, "add account")
	assert.Equal("extra@example.com", addOut.Identifier, "add identifier")
	assert.Equal("manual", addOut.Signal, "add signal")
	assert.Equal("added", addOut.Outcome, "add outcome")

	identities, err := st.ListAccountIdentities(alice.ID)
	require.NoError(err, "ListAccountIdentities after add")
	require.Len(identities, 1, "identities after add")
	assert.Equal("extra@example.com", identities[0].Address, "stored address")

	removeReq := strings.NewReader(`{
		"account": "alice@example.com",
		"identifier": "extra@example.com"
	}`)
	removeHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/cli/identities", removeReq)
	removeResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(removeResp, removeHTTPReq)

	assert.Equal(http.StatusOK, removeResp.Code, "remove status: %s", removeResp.Body.String())
	var removeOut cliIdentityRemoveResponse
	require.NoError(json.NewDecoder(removeResp.Body).Decode(&removeOut), "decode remove response")
	assert.Equal("alice@example.com", removeOut.Account, "remove account")
	assert.Equal("extra@example.com", removeOut.Identifier, "remove identifier")
	assert.Equal(int64(1), removeOut.Removed, "removed")
	assert.True(removeOut.NoIdentity, "no identity warning flag")

	identities, err = st.ListAccountIdentities(alice.ID)
	require.NoError(err, "ListAccountIdentities after remove")
	assert.Empty(identities, "identities after remove")
}

func TestHandleCLICollectionMutations(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	alice, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource alice")
	bob, err := st.GetOrCreateSource("imap", "bob@example.com")
	require.NoError(err, "GetOrCreateSource bob")

	createReq := strings.NewReader(`{
		"name": "Team",
		"accounts": ["alice@example.com"]
	}`)
	createHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/collections", createReq)
	createResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(createResp, createHTTPReq)

	assert.Equal(http.StatusOK, createResp.Code, "create status: %s", createResp.Body.String())
	var createOut struct {
		Name        string `json:"name"`
		SourceCount int    `json:"source_count"`
	}
	require.NoError(json.NewDecoder(createResp.Body).Decode(&createOut), "decode create response")
	assert.Equal("Team", createOut.Name, "create name")
	assert.Equal(1, createOut.SourceCount, "create source count")

	coll, err := st.GetCollectionByName("Team")
	require.NoError(err, "GetCollectionByName after create")
	assert.Equal([]int64{alice.ID}, coll.SourceIDs, "created sources")

	addReq := strings.NewReader(`{"accounts":["bob@example.com"]}`)
	addHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/v1/cli/collections/Team/sources", addReq)
	addResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(addResp, addHTTPReq)

	assert.Equal(http.StatusOK, addResp.Code, "add status: %s", addResp.Body.String())
	var addOut struct {
		Name        string `json:"name"`
		SourceCount int    `json:"source_count"`
	}
	require.NoError(json.NewDecoder(addResp.Body).Decode(&addOut), "decode add response")
	assert.Equal("Team", addOut.Name, "add name")
	assert.Equal(1, addOut.SourceCount, "add source count")

	coll, err = st.GetCollectionByName("Team")
	require.NoError(err, "GetCollectionByName after add")
	assert.Equal([]int64{alice.ID, bob.ID}, coll.SourceIDs, "sources after add")

	removeReq := strings.NewReader(`{"accounts":["alice@example.com"]}`)
	removeHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/cli/collections/Team/sources", removeReq)
	removeResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(removeResp, removeHTTPReq)

	assert.Equal(http.StatusOK, removeResp.Code, "remove status: %s", removeResp.Body.String())
	var removeOut struct {
		Name        string `json:"name"`
		SourceCount int    `json:"source_count"`
	}
	require.NoError(json.NewDecoder(removeResp.Body).Decode(&removeOut), "decode remove response")
	assert.Equal("Team", removeOut.Name, "remove name")
	assert.Equal(1, removeOut.SourceCount, "remove source count")

	coll, err = st.GetCollectionByName("Team")
	require.NoError(err, "GetCollectionByName after remove")
	assert.Equal([]int64{bob.ID}, coll.SourceIDs, "sources after remove")

	rename := func(body string, status int) {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/api/v1/cli/collections", strings.NewReader(body))
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		require.Equal(status, resp.Code, "%s: %s", body, resp.Body.String())
		if status == http.StatusOK {
			assert.JSONEq(`{"name":"Archive"}`, resp.Body.String())
		}
	}
	rename(`{"name":"Team","new_name":"Archive","dry_run":true}`, http.StatusUnprocessableEntity)
	unchanged, err := st.GetCollectionByName("Team")
	require.NoError(err)
	assert.Equal(coll, unchanged)

	rename(`{"name":"Team","new_name":" Archive "}`, http.StatusOK)
	renamed, err := st.GetCollectionByName("Archive")
	require.NoError(err)
	assert.Equal(coll.ID, renamed.ID)
	assert.Equal(coll.SourceIDs, renamed.SourceIDs)

	_, err = st.CreateCollection("Work", "", []int64{alice.ID})
	require.NoError(err)
	rename(`{"name":"Archive","new_name":"Work"}`, http.StatusBadRequest)
	rename(`{"name":"Team","new_name":"Team"}`, http.StatusNotFound)

	deleteHTTPReq := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/cli/collections/Archive", nil)
	deleteResp := httptest.NewRecorder()

	srv.Router().ServeHTTP(deleteResp, deleteHTTPReq)

	assert.Equal(http.StatusOK, deleteResp.Code, "delete status: %s", deleteResp.Body.String())
	var deleteOut struct {
		Name string `json:"name"`
	}
	require.NoError(json.NewDecoder(deleteResp.Body).Decode(&deleteOut), "decode delete response")
	assert.Equal("Archive", deleteOut.Name, "delete name")

	_, err = st.GetCollectionByName("Archive")
	require.ErrorIs(err, store.ErrCollectionNotFound, "collection deleted")
}

func TestDocsPageDisabledOpenAPISpecStillServed(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	docs := httptest.NewRecorder()
	srv.Router().ServeHTTP(docs, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/docs", nil))
	assert.Equal(http.StatusNotFound, docs.Code, "docs status: %s", docs.Body.String())
	assert.NotContains(docs.Body.String(), "unpkg.com", "docs response must not reference CDN scripts")

	spec := httptest.NewRecorder()
	srv.Router().ServeHTTP(spec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openapi.json", nil))
	require.Equal(http.StatusOK, spec.Code, "openapi status: %s", spec.Body.String())
	var doc map[string]any
	require.NoError(json.NewDecoder(spec.Body).Decode(&doc), "decode openapi")
	assert.Equal("3.1.0", doc["openapi"], "openapi version")
}

func TestOpenAPIExportsServerRouteTable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/openapi.json", nil)
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "openapi status: %s", resp.Body.String())
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	require.NoError(json.NewDecoder(resp.Body).Decode(&doc), "decode openapi")

	expected := map[string][]string{
		"/health":                                {"get", "head"},
		daemon.DefaultPingPath:                   {"get"},
		"/api/v1/health":                         {"get"},
		"/api/v1/stats":                          {"get"},
		"/api/v1/cli/init-db":                    {"post"},
		"/api/v1/cli/stats":                      {"get"},
		"/api/v1/cli/search":                     {"get"},
		"/api/v1/cli/accounts":                   {"get"},
		"/api/v1/cli/build-cache":                {"post"},
		"/api/v1/cli/cache-stats":                {"get"},
		"/api/v1/cli/sync":                       {"post"},
		"/api/v1/cli/sync-full":                  {"post"},
		"/api/v1/cli/verify":                     {"post"},
		"/api/v1/cli/repair-encoding":            {"post"},
		"/api/v1/cli/message":                    {"get"},
		"/api/v1/cli/message/raw":                {"get"},
		"/api/v1/cli/message/original":           {"get"},
		"/api/v1/cli/message/thread":             {"get"},
		"/api/v1/cli/attachment":                 {"get"},
		"/api/v1/cli/collections":                {"get", "post", "patch"},
		"/api/v1/cli/collections/{name}":         {"delete"},
		"/api/v1/cli/collections/{name}/sources": {"patch", "delete"},
		"/api/v1/cli/collection":                 {"get"},
		"/api/v1/cli/identities":                 {"get", "post", "delete"},
		"/api/v1/cli/deduplicate/plan":           {"post"},
		"/api/v1/cli/delete-deduped":             {"post"},
		"/api/v1/cli/delete-deduped/plan":        {"post"},
		"/api/v1/cli/rebuild-fts":                {"post"},
		"/api/v1/messages":                       {"get"},
		"/api/v1/messages/{id}":                  {"get"},
		"/api/v1/messages/{id}/inline":           {"get"},
		"/api/v1/messages/{id}/recordings":       {"get"},
		"/api/v1/search":                         {"get"},
		"/api/v1/query":                          {"post"},
		"/api/v1/aggregates":                     {"get"},
		"/api/v1/aggregates/sub":                 {"get"},
		"/api/v1/messages/filter":                {"get"},
		"/api/v1/messages/changes":               {"get"},
		"/api/v1/messages/gmail-ids":             {"get"},
		"/api/v1/stats/total":                    {"get"},
		"/api/v1/search/fast":                    {"get"},
		"/api/v1/search/deep":                    {"get"},
		"/api/v1/accounts":                       {"get", "post"},
		"/api/v1/sources/status":                 {"get"},
		"/api/v1/sync/{account}":                 {"post"},
		"/api/v1/scheduler/status":               {"get"},
		"/api/v1/auth/token/{email}":             {"post"},
	}

	for path, methods := range expected {
		operations, ok := doc.Paths[path]
		require.True(ok, "path %s present", path)
		for _, method := range methods {
			require.Contains(operations, method, "%s %s present", method, path)
		}
	}

	successResponses := map[string]map[string][]string{
		"/api/v1/accounts": {
			"post": {"200", "201"},
		},
		"/api/v1/sync/{account}": {
			"post": {"202"},
		},
		"/api/v1/auth/token/{email}": {
			"post": {"201"},
		},
	}
	for path, methods := range successResponses {
		operations := doc.Paths[path]
		for method, statuses := range methods {
			op, ok := operations[method].(map[string]any)
			require.True(ok, "%s %s operation object", method, path)
			responses, ok := op["responses"].(map[string]any)
			require.True(ok, "%s %s responses object", method, path)
			for _, status := range statuses {
				require.Contains(responses, status, "%s %s success status", method, path)
			}
		}
	}

	collectionCreate, ok := doc.Paths["/api/v1/cli/collections"]["post"].(map[string]any)
	require.True(ok, "collection create operation object")
	responses, ok := collectionCreate["responses"].(map[string]any)
	require.True(ok, "collection create responses object")
	require.Contains(responses, "404", "collection create unresolved account response")
}

func TestCLIInitDBRunsStartupMigrationsAndReturnsStats(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	cfg := &config.Config{
		Identity: config.IdentityConfig{Addresses: []string{"alice@example.com"}},
		Server:   config.ServerConfig{APIPort: 8080},
	}
	srv := NewServer(cfg, st, nil, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/init-db", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "init-db status: %s", resp.Body.String())

	var out cliInitDBResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode response")
	assert.Contains(out.Notice, "legacy [identity] config", "migration notice")
	assert.Equal(int64(0), out.Stats.TotalMessages, "messages")
	assert.Equal(int64(0), out.Stats.TotalThreads, "threads")
	assert.Equal(int64(0), out.Stats.TotalAccounts, "accounts")
}

func TestCLICacheStatsReportsMissingCacheThroughDaemon(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	cfg := &config.Config{
		Data:   config.DataConfig{DataDir: t.TempDir()},
		Server: config.ServerConfig{APIPort: 8080},
	}
	srv := NewServer(cfg, st, nil, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/cache-stats", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "cache-stats status: %s", resp.Body.String())
	var out cliCacheStatsResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode response")
	assert.Equal("no_cache_files", out.Status, "status")
}

func TestCLICacheStatsReportsInterruptedCacheThroughDaemon(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	dataDir := t.TempDir()
	analyticsDir := filepath.Join(dataDir, "analytics")
	require.NoError(os.MkdirAll(filepath.Join(analyticsDir, "messages"), 0o755))
	require.NoError(os.WriteFile(filepath.Join(analyticsDir, "messages", "broken.parquet"), []byte("not parquet"), 0o600))
	cfg := &config.Config{
		Data:   config.DataConfig{DataDir: dataDir},
		Server: config.ServerConfig{APIPort: 8080},
	}
	srv := NewServer(cfg, st, nil, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/cache-stats", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "cache-stats status: %s", resp.Body.String())
	var out cliCacheStatsResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode response")
	assert.Equal(cacheops.StatusInterrupted, out.Status, "status")
}

func TestHandleCLIBuildCacheStreamsOutput(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotFullRebuild bool
	st := &mockStore{
		buildCacheFunc: func(_ context.Context, fullRebuild bool, emit func(CLICacheBuildEvent) error) error {
			gotFullRebuild = fullRebuild
			require.NoError(emit(CLICacheBuildEvent{Type: "stdout", Data: "Building cache...\n"}), "emit stdout")
			require.NoError(emit(CLICacheBuildEvent{Type: "stderr", Data: "Warning: using CSV fallback\n"}), "emit stderr")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/build-cache?full_rebuild=true")

	requireNDJSONResponse(t, resp)
	assert.True(gotFullRebuild, "full rebuild")

	events := decodeNDJSONEvents[CLICacheBuildEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal(CLICacheBuildEvent{Type: "stdout", Data: "Building cache...\n"}, events[0], "stdout event")
	assert.Equal(CLICacheBuildEvent{Type: "stderr", Data: "Warning: using CSV fallback\n"}, events[1], "stderr event")
	assert.Equal(CLICacheBuildEvent{Type: cliStreamEventTypeComplete}, events[2], "complete event")
}

func TestHandleCLISyncFullStreamsOutput(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLISyncRequest
	st := &mockStore{
		syncFunc: func(_ context.Context, req CLISyncRequest, emit func(CLISyncEvent) error) error {
			gotReq = req
			require.NoError(emit(CLISyncEvent{Type: "stdout", Data: "Starting full sync\n"}), "emit stdout")
			require.NoError(emit(CLISyncEvent{Type: "stderr", Data: "sync warning\n"}), "emit stderr")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(
		t.Context(),
		srv,
		"/api/v1/cli/sync-full?email=alice@example.com&query=from%3Abob&after=2024-01-01&before=2024-12-31&limit=25&noresume=true",
	)

	requireNDJSONResponse(t, resp)
	assert.Equal(CLISyncRequest{
		Full:     true,
		Email:    "alice@example.com",
		Query:    "from:bob",
		NoResume: true,
		Before:   "2024-12-31",
		After:    "2024-01-01",
		Limit:    25,
	}, gotReq, "sync request")

	events := decodeNDJSONEvents[CLISyncEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal(CLISyncEvent{Type: "stdout", Data: "Starting full sync\n"}, events[0], "stdout event")
	assert.Equal(CLISyncEvent{Type: "stderr", Data: "sync warning\n"}, events[1], "stderr event")
	assert.Equal(CLISyncEvent{Type: cliStreamEventTypeComplete}, events[2], "complete event")
}

func TestHandleCLISyncRecoveryOption(t *testing.T) {
	var got CLISyncRequest
	st := &mockStore{syncFunc: func(_ context.Context, req CLISyncRequest, _ func(CLISyncEvent) error) error { got = req; return nil }}
	resp := servePOSTTestRequest(t.Context(), newCLIHandlerTestServer(st), "/api/v1/cli/sync?source_id=42&recover_expired_history=true")
	requireNDJSONResponse(t, resp)
	assert.True(t, got.RecoverExpiredHistory)
	assert.Equal(t, int64(42), got.SourceID)
}

func TestHandleCLISyncAcceptsFolderFilters(t *testing.T) {
	t.Parallel()
	var gotReq CLISyncRequest
	st := &mockStore{
		syncFunc: func(_ context.Context, req CLISyncRequest, _ func(CLISyncEvent) error) error {
			gotReq = req
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(
		t.Context(),
		srv,
		"/api/v1/cli/sync?email=alice@example.com&folder=INBOX&folder=Archive&skip-folder=Trash",
	)

	requireNDJSONResponse(t, resp)
	assert.Equal(t, CLISyncRequest{
		Email:       "alice@example.com",
		Folders:     []string{"INBOX", "Archive"},
		SkipFolders: []string{"Trash"},
	}, gotReq)
}

func TestHandleCLISyncParsesExactSourceID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLISyncRequest
	st := &mockStore{
		syncFunc: func(_ context.Context, req CLISyncRequest, _ func(CLISyncEvent) error) error {
			gotReq = req
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/sync?source_id=42")
	requireNDJSONResponse(t, resp)
	assert.Equal(int64(42), gotReq.SourceID)
	assert.True(gotReq.SourceIDSet)
	events := decodeNDJSONEvents[map[string]any](t, resp.Body)
	require.Len(events, 1)
	assert.Equal(cliStreamEventTypeComplete, events[0]["type"])
	assert.NotContains(events[0], "applied_source_id")
}

func TestHandleCLISyncRejectsInvalidSourceID(t *testing.T) {
	t.Parallel()
	srv := newCLIHandlerTestServer(&mockStore{})
	for _, path := range []string{
		"/api/v1/cli/sync?source_id=0",
		"/api/v1/cli/sync?source_id=wat",
		"/api/v1/cli/sync?source_id=42&email=alice@example.test",
	} {
		resp := servePOSTTestRequest(t.Context(), srv, path)
		assert.Equal(t, http.StatusBadRequest, resp.Code, "path: %s", path)
	}
}

func TestHandleCLIVerifyStreamsOutput(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIVerifyRequest
	st := &mockStore{
		verifyFunc: func(_ context.Context, req CLIVerifyRequest, emit func(CLIVerifyEvent) error) error {
			gotReq = req
			require.NoError(emit(CLIVerifyEvent{Type: "stdout", Data: "Verifying archive\n"}), "emit stdout")
			require.NoError(emit(CLIVerifyEvent{Type: "stderr", Data: "verify warning\n"}), "emit stderr")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(
		t.Context(),
		srv,
		"/api/v1/cli/verify?email=alice@example.com&sample=25&skip_db_check=true&json=true",
	)

	requireNDJSONResponse(t, resp)
	assert.Equal(CLIVerifyRequest{
		Email:       "alice@example.com",
		SampleSize:  25,
		SkipDBCheck: true,
		JSON:        true,
	}, gotReq, "verify request")

	events := decodeNDJSONEvents[CLIVerifyEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal(CLIVerifyEvent{Type: "stdout", Data: "Verifying archive\n"}, events[0], "stdout event")
	assert.Equal(CLIVerifyEvent{Type: "stderr", Data: "verify warning\n"}, events[1], "stderr event")
	assert.Equal(CLIVerifyEvent{Type: cliStreamEventTypeComplete}, events[2], "complete event")
}

func TestHandleCLIRepairEncodingStreamsOutput(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &mockStore{
		repairFunc: func(_ context.Context, emit func(CLIRepairEncodingEvent) error) error {
			require.NoError(emit(CLIRepairEncodingEvent{Type: "stdout", Data: "Scanning messages\n"}), "emit stdout")
			require.NoError(emit(CLIRepairEncodingEvent{Type: "stderr", Data: "repair warning\n"}), "emit stderr")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/repair-encoding")

	requireNDJSONResponse(t, resp)
	events := decodeNDJSONEvents[CLIRepairEncodingEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal(CLIRepairEncodingEvent{Type: "stdout", Data: "Scanning messages\n"}, events[0], "stdout event")
	assert.Equal(CLIRepairEncodingEvent{Type: "stderr", Data: "repair warning\n"}, events[1], "stderr event")
	assert.Equal(CLIRepairEncodingEvent{Type: cliStreamEventTypeComplete}, events[2], "complete event")
}

func TestHandleCLIRunStreamsGenericCommandOutput(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIRunRequest
	st := &mockStore{
		runFunc: func(_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
			gotReq = req
			require.NoError(emit(CLIRunEvent{Type: "stdout", Data: "Removing account\n"}), "emit stdout")
			require.NoError(emit(CLIRunEvent{Type: "stderr", Data: "remove warning\n"}), "emit stderr")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"args":["remove-account","alice@example.com","--yes"],"env":{"MSGVAULT_IMAP_PASSWORD":"secret"},"cwd":"/caller"}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	requireNDJSONResponse(t, resp)
	assert.Equal(CLIRunRequest{
		Args: []string{"remove-account", "alice@example.com", "--yes"},
		Env:  map[string]string{"MSGVAULT_IMAP_PASSWORD": "secret"},
		Cwd:  "/caller",
	}, gotReq, "run request")

	events := decodeNDJSONEvents[CLIRunEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal(CLIRunEvent{Type: "stdout", Data: "Removing account\n"}, events[0], "stdout event")
	assert.Equal(CLIRunEvent{Type: "stderr", Data: "remove warning\n"}, events[1], "stderr event")
	assert.Equal(CLIRunEvent{Type: cliStreamEventTypeComplete}, events[2], "complete event")
}

func TestHandleCLIRunRejectsEmbeddingsStatusWatch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	runs := 0
	st := &mockStore{runFunc: func(context.Context, CLIRunRequest, func(CLIRunEvent) error) error {
		runs++
		return nil
	}}
	srv := newCLIHandlerTestServer(st)
	for _, args := range []string{
		`["embeddings","status","--watch"]`,
		`["embeddings","--watch=true","status"]`,
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":`+args+`}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(http.StatusBadRequest, resp.Code, args)
		assert.Contains(resp.Body.String(), "invalid_args", args)
	}
	assert.Zero(runs, "a proxied watch must not start a subprocess")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", strings.NewReader(`{"args":["embeddings","status","--json"]}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	assert.Equal(http.StatusOK, resp.Code)
	assert.Equal(1, runs, "a single status read still runs")
}

func TestHandleCLIRunProtectsAddAccountGrantDecision(t *testing.T) {
	t.Parallel()
	t.Run("caller supplied flag is rejected", func(t *testing.T) {
		runs := 0
		st := &mockStore{runFunc: func(
			context.Context, CLIRunRequest, func(CLIRunEvent) error,
		) error {
			runs++
			return nil
		}}
		srv := newCLIHandlerTestServer(st)

		body := strings.NewReader(`{"args":["add-account","user@example.com","--readonly","--grant-decided"]}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)

		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Contains(t, resp.Body.String(), "invalid_args")
		assert.Zero(t, runs, "rejected flag must not reach the runner")
	})

	t.Run("daemon runtime proof records a server owned decision", func(t *testing.T) {
		require := require.New(t)
		var gotReq CLIRunRequest
		st := &mockStore{runFunc: func(
			_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error,
		) error {
			gotReq = req
			return emit(CLIRunEvent{Type: cliStreamEventTypeComplete})
		}}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         st,
			Logger:        testLogger(),
			ShutdownToken: "runtime-secret",
		})

		body := strings.NewReader(`{"args":["add-account","user@example.com","--readonly"]}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(apiprotocol.DaemonRuntimeTokenHeader, "runtime-secret")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)

		require.Equal(http.StatusOK, resp.Code, "body: %s", resp.Body.String())
		assert.Equal(t, []string{"add-account", "user@example.com", "--readonly"}, gotReq.Args)
		assert.True(t, gotReq.GrantDecided)
	})

	t.Run("invalid runtime proof is rejected", func(t *testing.T) {
		runs := 0
		st := &mockStore{runFunc: func(
			context.Context, CLIRunRequest, func(CLIRunEvent) error,
		) error {
			runs++
			return nil
		}}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         st,
			Logger:        testLogger(),
			ShutdownToken: "runtime-secret",
		})

		body := strings.NewReader(`{"args":["add-account","user@example.com","--readonly"]}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(apiprotocol.DaemonRuntimeTokenHeader, "forged")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)

		assert.Equal(t, http.StatusBadRequest, resp.Code)
		assert.Contains(t, resp.Body.String(), "invalid_grant_preflight")
		assert.Zero(t, runs, "invalid proof must not reach the runner")
	})
}

func TestHandleCLIRunAllowsLegacyBuildEmbeddingsCommand(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIRunRequest
	st := &mockStore{
		runFunc: func(_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
			gotReq = req
			require.NoError(emit(CLIRunEvent{Type: "stdout", Data: "Building generation 2\n"}), "emit stdout")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"args":["build-embeddings","--backstop"]}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	requireNDJSONResponse(t, resp)
	assert.Equal(CLIRunRequest{
		Args: []string{"build-embeddings", "--backstop"},
	}, gotReq, "run request")

	events := decodeNDJSONEvents[CLIRunEvent](t, resp.Body)
	require.Len(events, 2, "events")
	assert.Equal(CLIRunEvent{Type: "stdout", Data: "Building generation 2\n"}, events[0], "stdout event")
	assert.Equal(CLIRunEvent{Type: cliStreamEventTypeComplete}, events[1], "complete event")
}

func TestHandleCLIRunAllowsLogsCommand(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIRunRequest
	st := &mockStore{
		runFunc: func(_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
			gotReq = req
			require.NoError(emit(CLIRunEvent{Type: "stdout", Data: "recent log\n"}), "emit stdout")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"args":["logs","--lines=10"]}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	requireNDJSONResponse(t, resp)
	assert.Equal(CLIRunRequest{
		Args: []string{"logs", "--lines=10"},
	}, gotReq, "run request")

	events := decodeNDJSONEvents[CLIRunEvent](t, resp.Body)
	require.Len(events, 2, "events")
	assert.Equal(CLIRunEvent{Type: "stdout", Data: "recent log\n"}, events[0], "stdout event")
	assert.Equal(CLIRunEvent{Type: cliStreamEventTypeComplete}, events[1], "complete event")
}

func TestHandleCLIRunBypassesStandardRequestTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		canceled := false
		st := &mockStore{
			runFunc: func(ctx context.Context, req CLIRunRequest, emit func(CLIRunEvent) error) error {
				assert.Equal([]string{"deduplicate", "--dry-run"}, req.Args, "args")
				synctest.Sleep(40 * time.Millisecond)
				if err := ctx.Err(); err != nil {
					canceled = true
					return err
				}
				return emit(CLIRunEvent{Type: cliStreamEventTypeComplete})
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:          st,
			Logger:         testLogger(),
			RequestTimeout: 5 * time.Millisecond,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		body := strings.NewReader(`{"args":["deduplicate","--dry-run"]}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)

		require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
		assert.False(canceled, "cli runner context should not use the standard request timeout")
		assert.Contains(resp.Body.String(), `"type":"complete"`, "body")
	})
}

func TestHandleQueryEnforcesQueryTimeout(t *testing.T) {
	t.Parallel()
	for _, path := range []string{queryEndpointPath, archiveQueryEndpointPath} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				started := make(chan struct{})
				waitForCancellation := func(ctx context.Context) error {
					close(started)
					<-ctx.Done() // simulate a runaway query that only stops on cancellation
					return ctx.Err()
				}
				srv := NewServerWithOptions(ServerOptions{
					Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
					Logger: testLogger(),
					SQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
						return nil, nil, waitForCancellation(ctx)
					},
					ArchiveSQLQueryRunner: func(ctx context.Context, _ string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
						return nil, nil, waitForCancellation(ctx)
					},
				})
				defer func() { require.NoError(srv.Shutdown(t.Context())) }()
				// Test seam: shrink the query ceiling so the timeout fires immediately.
				srv.queryTimeout = ordinaryQueryCeiling

				body := strings.NewReader(`{"sql":"SELECT 1"}`)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, body)
				req.Header.Set("Content-Type", "application/json")
				resp := httptest.NewRecorder()

				done := make(chan struct{})
				go func() {
					srv.Router().ServeHTTP(resp, req)
					close(done)
				}()

				select {
				case <-started:
				case <-time.After(2 * time.Second):
					require.FailNow("query runner never started")
				}
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					require.FailNow("request did not return after query timeout")
				}

				require.Equal(http.StatusServiceUnavailable, resp.Code, "body: %s", resp.Body.String())
				assert.Contains(resp.Body.String(), "query_timeout")
			})
		})
	}
}

func TestMarkedCLIQueryCancellationInterruptsDuckDB(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine, err := analytics.Open(t.Context(), "", "", nil)
	require.NoError(err, "NewDuckDBEngine")
	t.Cleanup(func() { _ = engine.Close() })

	queryStarted := make(chan struct{})
	queryReturned := make(chan struct{})
	queryErr := make(chan error, 1)
	queryHasDeadline := make(chan bool, 1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{
			APIPort: 8080,
			APIKey:  cliTimeoutTestAPIKey,
		}},
		Logger: testLogger(),
		SQLQueryRunner: func(ctx context.Context, sql string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			_, hasDeadline := ctx.Deadline()
			queryHasDeadline <- hasDeadline
			close(queryStarted)
			result, err := engine.QuerySQL(ctx, sql)
			queryErr <- err
			close(queryReturned)
			return result, nil, err
		},
	})
	srv.queryTimeout = ordinaryQueryCeiling //nolint:kennlint // deadlinetest: the blocked DuckDB query must outlive the ordinary ceiling before caller cancellation
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)

	const slowSQL = `SELECT COUNT(*) FROM range(1000000) a, range(1000000) b
		WHERE (a.range * b.range) % 7 = 0`
	body := strings.NewReader(`{"sql":` + strconv.Quote(slowSQL) + `}`)
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, httpServer.URL+queryEndpointPath, body)
	require.NoError(err, "NewRequestWithContext")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", cliTimeoutTestAPIKey)
	req.Header.Set(apiprotocol.ClientClassHeader, apiprotocol.ClientClassCLI)

	requestDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		requestDone <- err
	}()

	select {
	case <-queryStarted:
	case <-time.After(2 * time.Second):
		require.FailNow("DuckDB query did not start")
	}
	assert.False(<-queryHasDeadline, "marked query context must not have a server deadline")
	assert.Never(func() bool {
		select {
		case <-queryReturned:
			return true
		default:
			return false
		}
	}, 3*ordinaryQueryCeiling, 5*time.Millisecond,
		"marked query survives the 20ms ordinary query ceiling")

	cancel()
	select {
	case <-queryReturned:
		require.Error(<-queryErr, "DuckDB returns cancellation")
	case <-time.After(5 * time.Second):
		require.FailNow("DuckDB continued after marked HTTP cancellation")
	}
	require.Error(<-requestDone, "client observes cancellation")
}

func TestHandleCLIRunRejectsDisallowedEnv(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	st := &mockStore{
		runFunc: func(context.Context, CLIRunRequest, func(CLIRunEvent) error) error {
			require.FailNow(t, "disallowed env should not reach runner")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"args":["add-imap"],"env":{"PATH":"/tmp/bin"}}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
	assert.Contains(resp.Body.String(), "env_not_allowed", "error body")
}

func TestHandleCLIRunEnforcesPersonEnrichmentCommandEnvironments(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	checks := assert.New(t)
	var runs []CLIRunRequest
	st := &mockStore{runFunc: func(
		_ context.Context, req CLIRunRequest, _ func(CLIRunEvent) error,
	) error {
		runs = append(runs, req)
		return nil
	}}
	srv := newCLIHandlerTestServer(st)
	srv.cfg.People.Enrichment.SuppressionKeyEnv = "ENRICHMENT_SUPPRESSION_KEY"
	srv.cfg.People.Enrichment.Providers = []personenrichment.ProviderConfig{
		{Name: "exa-primary", Enabled: true, APIKeyEnv: "EXA_PRIMARY_KEY"},
		{Name: "exa-secondary", Enabled: true, APIKeyEnv: "EXA_SECONDARY_KEY"},
	}

	request := func(args []string, env map[string]string) *httptest.ResponseRecorder {
		body, err := json.Marshal(CLIRunRequest{Args: args, Env: env})
		requirements.NoError(err)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		return resp
	}

	run := []string{"person", "enrichment", "run", "--person=7", "--provider=exa-primary", "--idempotency-key=run-1"}
	allowed := request(run, map[string]string{
		"ENRICHMENT_SUPPRESSION_KEY": "synthetic-suppression-key",
		"EXA_PRIMARY_KEY":            "synthetic-provider-key",
	})
	checks.Equal(http.StatusOK, allowed.Code, allowed.Body.String())
	requirements.Len(runs, 1)
	checks.Equal("synthetic-provider-key", runs[0].Env["EXA_PRIMARY_KEY"])

	rejected := request(run, map[string]string{"EXA_SECONDARY_KEY": "wrong-provider-key"})
	checks.Equal(http.StatusBadRequest, rejected.Code, rejected.Body.String())
	checks.Contains(rejected.Body.String(), "env_not_allowed")
	checks.Len(runs, 1, "rejected environment must not reach the CLI runner")

	suppress := []string{"person", "enrichment", "suppress", "--person=7", "--reason=data_subject_request"}
	allowed = request(suppress, map[string]string{"ENRICHMENT_SUPPRESSION_KEY": "synthetic-suppression-key"})
	checks.Equal(http.StatusOK, allowed.Code, allowed.Body.String())
	checks.Len(runs, 2)
	rejected = request(suppress, map[string]string{"EXA_PRIMARY_KEY": "synthetic-provider-key"})
	checks.Equal(http.StatusBadRequest, rejected.Code, rejected.Body.String())
	checks.Len(runs, 2, "provider credentials must not reach person suppression")
}

func TestHandleCLIAddCalendarPlanReturnsPrompt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIAddCalendarPlanRequest
	st := &mockStore{
		planCalendarFunc: func(_ context.Context, req CLIAddCalendarPlanRequest) (CLIAddCalendarPlanResponse, error) {
			gotReq = req
			return CLIAddCalendarPlanResponse{
				NeedsScopeEscalation: true,
				Headline:             "CALENDAR ACCESS REQUIRED",
				BodyLines:            []string{"Calendar sync needs read-only Calendar access."},
				CancelHint:           "Cancelled. Calendar was not added.",
			}, nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"email":"alice@example.com","oauth_app":"acme","oauth_app_explicit":true,"headless":false}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/add-calendar/plan", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Equal(CLIAddCalendarPlanRequest{
		Email:            "alice@example.com",
		OAuthApp:         "acme",
		OAuthAppExplicit: true,
		Headless:         false,
	}, gotReq, "plan request")

	var got CLIAddCalendarPlanResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&got), "decode response")
	assert.True(got.NeedsScopeEscalation, "needs scope escalation")
	assert.Equal("CALENDAR ACCESS REQUIRED", got.Headline, "headline")
	assert.Equal([]string{"Calendar sync needs read-only Calendar access."}, got.BodyLines, "body lines")
	assert.Equal("Cancelled. Calendar was not added.", got.CancelHint, "cancel hint")
}

func TestHandleCLIEmbeddingsPlanReturnsPrompt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIEmbeddingsPlanRequest
	st := &mockStore{
		planEmbedsFunc: func(_ context.Context, req CLIEmbeddingsPlanRequest) (CLIEmbeddingsPlanResponse, error) {
			gotReq = req
			return CLIEmbeddingsPlanResponse{
				NeedsConfirmation: true,
				Prompt:            "Activate generation 2 (fp)? ",
			}, nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"operation":"activate","generation_id":2,"force":true}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/embeddings/plan", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Equal(CLIEmbeddingsPlanRequest{
		Operation:    "activate",
		GenerationID: 2,
		Force:        true,
	}, gotReq, "plan request")

	var got CLIEmbeddingsPlanResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&got), "decode response")
	assert.True(got.NeedsConfirmation, "needs confirmation")
	assert.Equal("Activate generation 2 (fp)? ", got.Prompt, "prompt")
}

func TestHandleCLIDeleteStagedPlanReturnsPrompt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIDeleteStagedPlanRequest
	st := &mockStore{
		planDeleteFunc: func(_ context.Context, req CLIDeleteStagedPlanRequest) (CLIDeleteStagedPlanResponse, error) {
			gotReq = req
			return CLIDeleteStagedPlanResponse{
				Stdout:                    "Deletion Summary:\n",
				NeedsExecution:            true,
				NeedsConfirmation:         true,
				ConfirmationMode:          "trash",
				PlannedBatchIDs:           []string{"batch-123"},
				PlanFingerprint:           "fp-handler",
				NeedsScopeEscalation:      true,
				ScopeEscalationHeadline:   "PERMISSION UPGRADE REQUIRED",
				ScopeEscalationBodyLines:  []string{"Batch deletion requires elevated Gmail permissions."},
				ScopeEscalationCancelHint: "Cancelled.",
				RemoteDeleteEnvVar:        "MSGVAULT_ENABLE_REMOTE_DELETE",
			}, nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"batch_id":"batch-123","permanent":false,"yes":false,"dry_run":false,"list":false,"account":"alice@example.com","source_id":42,"remote_delete_enabled":true}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/delete-staged/plan", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Equal(CLIDeleteStagedPlanRequest{
		BatchID:             "batch-123",
		Account:             "alice@example.com",
		SourceID:            func() *int64 { value := int64(42); return &value }(),
		RemoteDeleteEnabled: true,
	}, gotReq, "plan request")

	var got CLIDeleteStagedPlanResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&got), "decode response")
	assert.Equal("Deletion Summary:\n", got.Stdout, "stdout")
	assert.True(got.NeedsExecution, "needs execution")
	assert.True(got.NeedsConfirmation, "needs confirmation")
	assert.Equal("trash", got.ConfirmationMode, "confirmation mode")
	assert.Equal([]string{"batch-123"}, got.PlannedBatchIDs, "planned batch ids")
	assert.Equal("fp-handler", got.PlanFingerprint, "plan fingerprint")
	assert.True(got.NeedsScopeEscalation, "needs scope escalation")
	assert.Equal("PERMISSION UPGRADE REQUIRED", got.ScopeEscalationHeadline, "scope headline")
	assert.Equal([]string{"Batch deletion requires elevated Gmail permissions."}, got.ScopeEscalationBodyLines, "scope body")
	assert.Equal("Cancelled.", got.ScopeEscalationCancelHint, "scope cancel hint")
	assert.Equal("MSGVAULT_ENABLE_REMOTE_DELETE", got.RemoteDeleteEnvVar, "remote delete env")
}

func TestHandleCLIDeduplicatePlanReturnsItems(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotReq CLIDeduplicatePlanRequest
	st := &mockStore{
		planDedupFunc: func(_ context.Context, req CLIDeduplicatePlanRequest) (CLIDeduplicatePlanResponse, error) {
			gotReq = req
			return CLIDeduplicatePlanResponse{
				PrefixStdout: "No --account specified; deduping each source independently.\n\n",
				Items: []CLIDeduplicatePlanItem{
					{
						SourceID:             42,
						ScopeLabel:           "alice@example.com",
						Stdout:               "Duplicate groups found: 1\n",
						DuplicateMessages:    2,
						PendingBackfillCount: 3,
						PlanFingerprint:      "fp-dedup",
						NeedsConfirmation:    true,
					},
				},
			}, nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"plan_protocol":"explicit-backfill-v1","account":"alice@example.com","prefer":"gmail,mbox","content_hash":true,"delete_dups_from_source_server":true}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deduplicate/plan", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Equal(CLIDeduplicatePlanRequest{
		PlanProtocol:               "explicit-backfill-v1",
		Account:                    "alice@example.com",
		Prefer:                     "gmail,mbox",
		ContentHash:                true,
		DeleteDupsFromSourceServer: true,
	}, gotReq, "plan request")

	var got CLIDeduplicatePlanResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&got), "decode response")
	assert.Equal("No --account specified; deduping each source independently.\n\n", got.PrefixStdout, "prefix")
	require.Len(got.Items, 1, "items")
	assert.Equal(int64(42), got.Items[0].SourceID, "source id")
	assert.Equal("fp-dedup", got.Items[0].PlanFingerprint, "fingerprint")
	assert.Equal(int64(3), got.Items[0].PendingBackfillCount, "pending backfill count")
	assert.True(got.Items[0].NeedsConfirmation, "needs confirmation")
}

func TestHandleCLIDeduplicatePlanRejectsMissingProtocol(t *testing.T) {
	t.Parallel()
	called := false
	st := &mockStore{
		planDedupFunc: func(context.Context, CLIDeduplicatePlanRequest) (CLIDeduplicatePlanResponse, error) {
			called = true
			return CLIDeduplicatePlanResponse{}, nil
		},
	}
	srv := newCLIHandlerTestServer(st)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/deduplicate/plan",
		strings.NewReader(`{"account":"alice@example.com"}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.False(t, called, "missing protocol must fail before planning")
}

func TestHandleCLIDeduplicatePlanRequestErrorUsesAPIEnvelope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &mockStore{
		planDedupFunc: func(context.Context, CLIDeduplicatePlanRequest) (CLIDeduplicatePlanResponse, error) {
			return CLIDeduplicatePlanResponse{}, opserr.NotFound(errors.New(`no account found for "missing@example.com"`))
		},
	}
	srv := newCLIHandlerTestServer(st)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/deduplicate/plan",
		strings.NewReader(`{"plan_protocol":"explicit-backfill-v1","account":"missing@example.com"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
	assert.Contains(resp.Header().Get("Content-Type"), "application/json", "content type")
	assert.NotContains(resp.Header().Get("Content-Type"), "application/problem+json", "problem details must not leak")

	var out ErrorResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode error response")
	assert.Equal("deduplicate_plan_failed", out.Error, "error code")
	assert.Equal(`no account found for "missing@example.com"`, out.Message, "error message")
}

func TestHandleCLIDeduplicatePlanInvalidCollectionUsesAPIEnvelope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &mockStore{
		planDedupFunc: func(context.Context, CLIDeduplicatePlanRequest) (CLIDeduplicatePlanResponse, error) {
			return CLIDeduplicatePlanResponse{}, opserr.Invalid(errors.New(`--collection "calendars" has no member accounts`))
		},
	}
	srv := newCLIHandlerTestServer(st)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/deduplicate/plan",
		strings.NewReader(`{"plan_protocol":"explicit-backfill-v1","collection":"calendars"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
	assert.Contains(resp.Header().Get("Content-Type"), "application/json", "content type")

	var out ErrorResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode error response")
	assert.Equal("deduplicate_plan_failed", out.Error, "error code")
	assert.Equal(`--collection "calendars" has no member accounts`, out.Message, "error message")
}

func TestHandleCLIRunRejectsDisallowedCommand(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	st := &mockStore{
		runFunc: func(context.Context, CLIRunRequest, func(CLIRunEvent) error) error {
			require.FailNow(t, "disallowed command should not reach runner")
			return nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	body := strings.NewReader(`{"args":["serve","restart"]}`)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", body)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "status")
	assert.Contains(resp.Body.String(), "command is not allowed", "error")
}

func TestHandleCLIRunBackupSubcommandAdmission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		args    []string
		allowed bool
	}{
		{"backup create allowed", []string{"backup", "create"}, true},
		{"backup init rejected", []string{"backup", "init"}, false},
		{"backup verify rejected", []string{"backup", "verify"}, false},
		{"backup with no subcommand rejected", []string{"backup"}, false},
		{"backup unknown subcommand rejected", []string{"backup", "restore"}, false},
		{"logs still allowed", []string{"logs"}, true},
		{"gc allowed", []string{"gc", "--yes"}, true},
		{"import-maildir allowed", []string{"import-maildir", "--identifier", "me@example.test", "dir"}, true},
		{"import-ics allowed", []string{"import-ics", "--identifier", "example-export", "example.ics"}, true},
		{"import-eml allowed", []string{"import-eml", "--identifier", "me@example.test", "dir"}, true},
		{"remove-account still allowed", []string{"remove-account", "alice@example.com", "--yes"}, true},
		{"purge excluded media dry-run allowed", []string{"purge-excluded-media", "--dry-run"}, true},
		{"pack-attachments allowed", []string{"pack-attachments"}, true},
		{"repair-attachment-roles allowed", []string{"repair-attachment-roles"}, true},
		{"repair-dates apply allowed", []string{"repair-dates", "--apply"}, true},
		{"repair-labels apply allowed", []string{"repair-labels", "--apply"}, true},
		{"repair list IDs apply allowed", []string{"repair-list-ids", "--apply"}, true},
		{"repair-senders apply allowed", []string{"repair-senders", "--apply"}, true},
		{"repack-attachments allowed", []string{"repack-attachments"}, true},
		{"add-chatwoot allowed", []string{"add-chatwoot", "support"}, true},
		{"sync-chatwoot allowed", []string{"sync-chatwoot", "support"}, true},
		{"add-discord allowed", []string{"add-discord"}, true},
		{"sync-discord allowed", []string{"sync-discord", "113456789012345678"}, true},
		{"export-discord allowed", []string{"export-discord", "113456789012345678"}, true},
		{"diagnose-gmail-inventory allowed", []string{"diagnose-gmail-inventory", "--source-id", "1", "--json"}, true},
		{"export-messages allowed", []string{"export-messages", "--start", "2026-07-20T00:00:00Z", "--end", "2026-07-21T00:00:00Z"}, true},
		{"backfill-discord-media allowed", []string{"backfill-discord-media", "113456789012345678"}, true},
		{"unpack-attachments rejected", []string{"unpack-attachments"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			st := &mockStore{
				runFunc: func(_ context.Context, _ CLIRunRequest, emit func(CLIRunEvent) error) error {
					return emit(CLIRunEvent{Type: cliStreamEventTypeComplete})
				},
			}
			srv := newCLIHandlerTestServer(st)

			body, err := json.Marshal(CLIRunRequest{Args: tc.args})
			require.NoError(err, "marshal request")
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)

			if tc.allowed {
				assert.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
			} else {
				assert.Equal(http.StatusBadRequest, resp.Code, "status: %s", resp.Body.String())
				assert.Contains(resp.Body.String(), "command_not_allowed", "error body")
			}
		})
	}
}

func TestHandleCLIRunAcceptsDiscordTokenEnvWithoutExposingSecret(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const secret = "synthetic-discord-secret"
	runs := 0
	st := &mockStore{runFunc: func(
		_ context.Context, req CLIRunRequest, emit func(CLIRunEvent) error,
	) error {
		runs++
		assert.Equal(map[string]string{clirun.EnvDiscordToken: secret}, req.Env)
		if err := emit(CLIRunEvent{Type: "stdout", Data: "Discord setup started\n"}); err != nil {
			return err
		}
		return errors.New("synthetic Discord runner failure")
	}}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, logger)

	body, err := json.Marshal(CLIRunRequest{
		Args: []string{"add-discord"}, Env: map[string]string{clirun.EnvDiscordToken: secret},
	})
	require.NoError(err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	assert.Contains(resp.Body.String(), "synthetic Discord runner failure")
	assert.Contains(logs.String(), "synthetic Discord runner failure")
	assert.NotContains(resp.Body.String(), secret)
	assert.NotContains(logs.String(), secret)
	assert.Equal(1, runs)

	badBody, err := json.Marshal(CLIRunRequest{
		Args: []string{"add-discord"}, Env: map[string]string{"UNSAFE_ENV": "value"},
	})
	require.NoError(err)
	badReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(badBody))
	badReq.Header.Set("Content-Type", "application/json")
	badResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(badResp, badReq)
	assert.Equal(http.StatusBadRequest, badResp.Code)
	assert.Contains(badResp.Body.String(), "env_not_allowed")
	assert.NotContains(badResp.Body.String(), secret)
	assert.NotContains(logs.String(), secret)
	assert.Equal(1, runs, "rejected environment must not reach runner")
}

func TestCLIDeleteDedupedPlansAndExecutesThroughDaemon(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	keepA := createAPIDedupMessage(t, f, "keep-a", "dedup-api-a")
	dropA := createAPIDedupMessage(t, f, "drop-a", "dedup-api-a")
	keepB := createAPIDedupMessage(t, f, "keep-b", "dedup-api-b")
	dropB := createAPIDedupMessage(t, f, "drop-b", "dedup-api-b")
	_, err := f.Store.MergeDuplicates(t.Context(), keepA, []int64{dropA}, "batch-a")
	require.NoError(err, "merge batch-a")
	_, err = f.Store.MergeDuplicates(t.Context(), keepB, []int64{dropB}, "batch-b")
	require.NoError(err, "merge batch-b")

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, f.Store, nil, testLogger())

	planReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped/plan",
		strings.NewReader(`{"batch_ids":["batch-a","batch-b"]}`),
	)
	planReq.Header.Set("Content-Type", "application/json")
	planResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(planResp, planReq)

	require.Equal(http.StatusOK, planResp.Code, "plan status: %s", planResp.Body.String())
	var plan cliDeleteDedupedPlanResponse
	require.NoError(json.NewDecoder(planResp.Body).Decode(&plan), "decode plan")
	assert.Equal(int64(2), plan.Total, "plan total")
	assert.Equal(int64(2), plan.BatchCount, "plan batch count")
	require.Len(plan.Batches, 2, "plan batches")
	assert.Equal("batch-a", plan.Batches[0].ID, "batch-a id")
	assert.Equal(int64(1), plan.Batches[0].Count, "batch-a count")
	assert.Equal("batch-b", plan.Batches[1].ID, "batch-b id")
	assert.Equal(int64(1), plan.Batches[1].Count, "batch-b count")

	executeReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped",
		strings.NewReader(`{
			"batch_ids":["batch-a","batch-b"],
			"no_backup": true,
			"expected_total": 2,
			"expected_batch_count": 2,
			"expected_batches": [
				{"id":"batch-a", "count": 1},
				{"id":"batch-b", "count": 1}
			]
		}`),
	)
	executeReq.Header.Set("Content-Type", "application/json")
	executeResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(executeResp, executeReq)

	require.Equal(http.StatusOK, executeResp.Code, "execute status: %s", executeResp.Body.String())
	var executed cliDeleteDedupedExecuteResponse
	require.NoError(json.NewDecoder(executeResp.Body).Decode(&executed), "decode execute")
	assert.Equal(int64(2), executed.Deleted, "deleted")
	assert.Equal(int64(2), executed.BatchCount, "execute batch count")

	var count int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM messages WHERE id IN (?, ?)"),
		dropA,
		dropB,
	).Scan(&count)
	require.NoError(err, "count deleted rows")
	assert.Equal(0, count, "deduped rows should be deleted")
}

func TestCLIDeleteDedupedRejectsChangedBatchPlan(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	keepA := createAPIDedupMessage(t, f, "keep-a", "dedup-api-change-a")
	dropA := createAPIDedupMessage(t, f, "drop-a", "dedup-api-change-a")
	keepB := createAPIDedupMessage(t, f, "keep-b", "dedup-api-change-b")
	dropB := createAPIDedupMessage(t, f, "drop-b", "dedup-api-change-b")
	_, err := f.Store.MergeDuplicates(t.Context(), keepA, []int64{dropA}, "batch-a")
	require.NoError(err, "merge batch-a")
	_, err = f.Store.MergeDuplicates(t.Context(), keepB, []int64{dropB}, "batch-b")
	require.NoError(err, "merge batch-b")

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, f.Store, nil, testLogger())

	executeReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped",
		strings.NewReader(`{
			"batch_ids":["batch-a","batch-b"],
			"no_backup": true,
			"expected_total": 2,
			"expected_batch_count": 2,
			"expected_batches": [
				{"id":"batch-a", "count": 2},
				{"id":"batch-b", "count": 0}
			]
		}`),
	)
	executeReq.Header.Set("Content-Type", "application/json")
	executeResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(executeResp, executeReq)

	assert.Equal(http.StatusConflict, executeResp.Code, "execute status: %s", executeResp.Body.String())

	var count int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM messages WHERE id IN (?, ?)"),
		dropA,
		dropB,
	).Scan(&count)
	require.NoError(err, "count rows after rejected execute")
	assert.Equal(2, count, "deduped rows should remain when plan changes")
}

func TestCLIDeleteDedupedRequiresExpectedBatchesForBatchExecute(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := storetest.New(t)
	keepA := createAPIDedupMessage(t, f, "keep-a", "dedup-api-require-a")
	dropA := createAPIDedupMessage(t, f, "drop-a", "dedup-api-require-a")
	keepB := createAPIDedupMessage(t, f, "keep-b", "dedup-api-require-b")
	dropB := createAPIDedupMessage(t, f, "drop-b", "dedup-api-require-b")
	_, err := f.Store.MergeDuplicates(t.Context(), keepA, []int64{dropA}, "batch-a")
	require.NoError(err, "merge batch-a")
	_, err = f.Store.MergeDuplicates(t.Context(), keepB, []int64{dropB}, "batch-b")
	require.NoError(err, "merge batch-b")

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, f.Store, nil, testLogger())

	executeReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/delete-deduped",
		strings.NewReader(`{
			"batch_ids":["batch-a","batch-b"],
			"no_backup": true,
			"expected_total": 2,
			"expected_batch_count": 2
		}`),
	)
	executeReq.Header.Set("Content-Type", "application/json")
	executeResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(executeResp, executeReq)

	assert.Equal(http.StatusBadRequest, executeResp.Code, "execute status: %s", executeResp.Body.String())

	var count int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT COUNT(*) FROM messages WHERE id IN (?, ?)"),
		dropA,
		dropB,
	).Scan(&count)
	require.NoError(err, "count rows after rejected execute")
	assert.Equal(2, count, "deduped rows should remain without expected batch counts")
}

func createAPIDedupMessage(t *testing.T, f *storetest.Fixture, sourceMessageID, rfc822ID string) int64 {
	t.Helper()
	id, err := f.Store.UpsertMessage(&store.Message{
		ConversationID:  f.ConvID,
		SourceID:        f.Source.ID,
		SourceMessageID: sourceMessageID,
		RFC822MessageID: sql.NullString{String: rfc822ID, Valid: rfc822ID != ""},
		MessageType:     "email",
		SizeEstimate:    1000,
	})
	require.NoError(t, err, "upsert dedup test message")
	return id
}

func TestHandleCLIIdentityAddPreservesErrorEnvelope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/identities",
		strings.NewReader(`{"identifier":"extra@example.com","signal":"manual"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "add error status: %s", resp.Body.String())
	assert.Contains(resp.Header().Get("Content-Type"), "application/json", "content type")
	assert.NotContains(resp.Header().Get("Content-Type"), "application/problem+json", "problem details must not leak")

	var out ErrorResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode error response")
	assert.Equal("invalid_identity", out.Error, "error code")
	assert.Equal("account or source ID is required", out.Message, "error message")
}

func TestHandleCLIIdentityAddMissingAccountUsesNotFoundCode(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/identities",
		strings.NewReader(`{
			"account":"missing@example.com",
			"identifier":"extra@example.com",
			"signal":"manual"
		}`),
	)
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(http.StatusBadRequest, resp.Code, "add error status: %s", resp.Body.String())
	var out ErrorResponse
	require.NoError(json.NewDecoder(resp.Body).Decode(&out), "decode error response")
	assert.Equal("identity_not_found", out.Error, "error code")
	assert.Contains(out.Message, `no account found for "missing@example.com"`, "error message")
}

func TestOperationErrorPoliciesDocumentNotFoundStatus(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv := &Server{logger: testLogger()}

	collectionErr := srv.operationError(
		opserr.Wrap(opserr.KindNotFound, errors.New("missing collection")),
		collectionOperationErrorPolicy,
		"collection failed",
	)
	assert.Equal(http.StatusNotFound, collectionErr.GetStatus(), "collection not found status")
	assert.Equal("not_found", collectionErr.ErrorResponse.Error, "collection error code")
	assert.Equal("missing collection", collectionErr.Message, "collection message")

	identityErr := srv.operationError(
		opserr.Wrap(opserr.KindNotFound, errors.New("missing identity")),
		identityOperationErrorPolicy,
		"identity failed",
	)
	assert.Equal(http.StatusBadRequest, identityErr.GetStatus(), "identity not found status")
	assert.Equal("identity_not_found", identityErr.ErrorResponse.Error, "identity error code")
	assert.Equal("missing identity", identityErr.Message, "identity message")

	scopeErr := srv.operationError(
		opserr.Wrap(opserr.KindNotFound, errors.New("missing scope")),
		scopeOperationErrorPolicy,
		"scope failed",
	)
	assert.Equal(http.StatusBadRequest, scopeErr.GetStatus(), "scope not found status")
	assert.Equal("invalid_scope", scopeErr.ErrorResponse.Error, "scope error code")
	assert.Equal("missing scope", scopeErr.Message, "scope message")
}

func TestResolveCLIStatsScopeRejectsMutuallyExclusiveScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	_, err := resolveCLIStatsScope(t.Context(), st, "alice@example.com", "team")

	require.Error(err, "resolveCLIStatsScope")
	assert.Equal(opserr.KindInvalid, opserr.KindOf(err), "error kind")
	assert.Equal("account and collection are mutually exclusive", err.Error(), "error message")
}

func TestHandleCLISearchCollectionScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})
	defer func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) }()

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	_, err = st.CreateCollection("Important", "important mail", []int64{src.ID})
	require.NoError(err, "CreateCollection")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?collection=Important&limit=10", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp struct {
		Results          []json.RawMessage `json:"results"`
		ScopeLabel       string            `json:"scope_label"`
		ScopeSourceCount int               `json:"scope_source_count"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("Important", resp.ScopeLabel, "scope label")
	assert.Equal(1, resp.ScopeSourceCount, "scope source count")
	assert.Empty(resp.Results, "results")
}

// TestHandleCLISearchDoesNotBlockOnIndexBuild is the core cold-start UX
// contract: a search must return results immediately even while the FTS
// completeness probe (a minute on a large archive) or a backfill is running,
// reporting the background work's state instead of waiting on it.
func TestHandleCLISearchDoesNotBlockOnIndexBuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		probeRelease := make(chan struct{})
		backfillEntered := make(chan struct{})
		backfillRelease := make(chan struct{})
		var probeReleaseOnce sync.Once
		releaseProbe := func() { probeReleaseOnce.Do(func() { close(probeRelease) }) }
		var backfillReleaseOnce sync.Once
		releaseBackfill := func() { backfillReleaseOnce.Do(func() { close(backfillRelease) }) }
		st := &mockStore{
			needsFTSBackfillFunc: func() bool { <-probeRelease; return true },
			backfillFTSFunc: func(func(done, total int64)) (int64, error) {
				close(backfillEntered)
				<-backfillRelease
				return 12, nil
			},
		}
		engine := &querytest.MockEngine{
			SearchFunc: func(ctx context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				return []query.MessageSummary{{ID: 1, Subject: "match"}}, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st, Engine: engine, Logger: testLogger(), RequestTimeout: 5 * time.Millisecond,
		})
		defer func() {
			releaseProbe()
			releaseBackfill()
			require.NoError(srv.Shutdown(t.Context()), "shutdown")
			synctest.Wait()
		}()
		searchIndexState := func() string {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello&limit=10", nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())
			var resp struct {
				Results []struct {
					Subject string `json:"subject"`
				} `json:"results"`
				IndexBuilt bool   `json:"index_built"`
				IndexState string `json:"index_state"`
			}
			require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
			require.Len(resp.Results, 1, "results")
			assert.Equal("match", resp.Results[0].Subject, "subject")
			assert.False(resp.IndexBuilt, "index_built is a pre-0.18 synchronous-build field")
			return resp.IndexState
		}
		assert.Equal("checking", searchIndexState(), "state while the probe runs")
		releaseProbe()
		synctest.Wait()
		<-backfillEntered
		assert.Equal("building", searchIndexState(), "state while the backfill runs")
		releaseBackfill()
		synctest.Wait()
		assert.True(srv.ftsIndexComplete.Load(), "backfill completion must set the memo flag")
		assert.Empty(searchIndexState(), "state once the index is complete")
	})
}

func TestHandleCLISearchDeletionScope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		rawScope  string
		sort      string
		wantScope search.DeletionScope
	}{
		{name: "date", sort: "date", wantScope: search.DeletionScopeActive},
		{name: "relevance", sort: "relevance", wantScope: search.DeletionScopeActive},
		{name: "wrong", sort: "wrong"},
		{name: "default_active", wantScope: search.DeletionScopeActive},
		{name: "explicit_active", rawScope: "active", wantScope: search.DeletionScopeActive},
		{name: "deleted", rawScope: "deleted", wantScope: search.DeletionScopeDeleted},
		{name: "any", rawScope: "any", wantScope: search.DeletionScopeAny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got *search.Query
			engine := &querytest.MockEngine{
				SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
					got = q
					return nil, nil
				},
			}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
			})
			srv.ftsIndexComplete.Store(true)
			target := "/api/v1/cli/search?q=scope"
			if tt.rawScope != "" {
				target += "&deletion_scope=" + tt.rawScope
			}
			if tt.sort != "" {
				target += "&sort=" + tt.sort
			}
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
			if tt.sort == "wrong" {
				assert.Equal(t, http.StatusBadRequest, resp.Code)
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tt.sort == "relevance", got.SortRelevance)
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			assert.Equal(t, tt.wantScope, got.DeletionScope)
		})
	}
}

func TestHandleCLISearchHasMore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		matches  int
		wantMore bool
	}{
		{name: "exact_50", matches: 50},
		{name: "overflow_50", matches: 51, wantMore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			engine := &querytest.MockEngine{
				SearchFunc: func(_ context.Context, _ *search.Query, limit, _ int) ([]query.MessageSummary, error) {
					assert.Equal(51, limit, "probe one row past the page")
					rows := make([]query.MessageSummary, tc.matches)
					for i := range rows {
						rows[i].ID = int64(i + 1)
					}
					return rows, nil
				},
			}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
			})
			srv.ftsIndexComplete.Store(true)
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=scope&limit=50", nil))
			require.Equal(http.StatusOK, resp.Code, resp.Body.String())
			var page struct {
				Results []json.RawMessage `json:"results"`
				HasMore bool              `json:"has_more"`
			}
			require.NoError(json.Unmarshal(resp.Body.Bytes(), &page))
			assert.Len(page.Results, 50)
			assert.Equal(tc.wantMore, page.HasMore)
		})
	}
}

func TestHandleCLISearchRejectsInvalidDeletionScope(t *testing.T) {
	t.Parallel()
	called := false
	engine := &querytest.MockEngine{
		SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			called = true
			return nil, nil
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{}, Engine: engine, Logger: testLogger(),
	})
	srv.ftsIndexComplete.Store(true)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/cli/search?q=scope&deletion_scope=bogus", nil))

	assert.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	assert.False(t, called, "invalid scope must be rejected before search")
}

// TestHandleCLISearchProbeDiscardsResultStaleAfterRebuild reproduces the
// probe/rebuild race (roborev finding on f91f6cb): the ensure worker's
// completeness probe runs outside the operation gate, so a rebuild-fts can
// invalidate the index while the probe scans the pre-rebuild state. A
// "complete" observation from before the rebuild must be discarded — here
// the rebuild fails, so re-memoizing complete=true would make later searches
// trust an index the rebuild left partial.
func TestHandleCLISearchProbeDiscardsResultStaleAfterRebuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseProbe) }) }
		st := &mockStore{
			needsFTSBackfillFunc: func() bool {
				close(probeEntered)
				<-releaseProbe
				return false // observed the PRE-rebuild, complete index
			},
			rebuildFTSFunc: func(func(done, total int64)) (int64, error) {
				return 0, errors.New("rebuild exploded mid-batch")
			},
		}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return nil, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st,
			Engine: engine,
			Logger: testLogger(),
		})
		defer func() { release(); require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		// First search spawns the ensure worker, which blocks inside the probe.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusOK, w.Code, "search status: %s", w.Body.String())
		synctest.Wait()
		<-probeEntered

		// A rebuild starts and fails while the probe is still scanning.
		resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/rebuild-fts")
		requireNDJSONResponse(t, resp)
		_ = decodeNDJSONEvents[cliRebuildFTSEvent](t, resp.Body)
		require.False(srv.ftsIndexComplete.Load(),
			"precondition: a failed rebuild leaves the completeness flag cleared")

		// The probe finishes with its pre-rebuild observation; the worker must
		// discard it rather than re-memoize complete=true over the failed rebuild.
		release()
		synctest.Wait()
		require.False(srv.ftsEnsureRunning.Load(), "ensure worker must finish")
		assert.False(srv.ftsIndexComplete.Load(),
			"a probe result observed before a rebuild must not be memoized")
	})
}

// TestHandleCLISearchProbeRefusesMemoizeDuringRebuild covers the second
// probe/rebuild interleaving (roborev finding on a7752aa): the ensure worker
// starts AFTER a rebuild is already mid-flight (generation bumped to odd),
// and its probe's read snapshot may still predate the rebuild's index clear.
// A "complete" observation under an odd generation must not be memoized —
// here the rebuild is still running when the probe finishes, then fails.
func TestHandleCLISearchProbeRefusesMemoizeDuringRebuild(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		rebuildEntered := make(chan struct{})
		releaseRebuild := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseRebuild) }) }
		st := &mockStore{
			needsFTSBackfill: false, // probe sees the pre-clear "complete" index
			rebuildFTSFunc: func(func(done, total int64)) (int64, error) {
				close(rebuildEntered)
				<-releaseRebuild
				return 0, errors.New("rebuild exploded mid-batch")
			},
		}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return nil, nil
			},
		}
		srv := newCLIHandlerTestServer(st)
		srv.SetAnalyticsEngine(engine, srv.AnalyticsMode())
		defer func() { release(); require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		rebuildDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rebuildDone <- servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/rebuild-fts")
		}()
		synctest.Wait()
		<-rebuildEntered

		// A search arrives while the rebuild is mid-flight; its ensure worker
		// probes the (snapshot-wise still complete) index.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusOK, w.Code, "search status: %s", w.Body.String())
		synctest.Wait()
		require.False(srv.ftsEnsureRunning.Load(), "ensure worker must finish")

		assert.False(srv.ftsIndexComplete.Load(),
			"a probe observation made while a rebuild is mid-flight must not be memoized")

		release()
		synctest.Wait()
		resp := <-rebuildDone
		requireNDJSONResponse(t, resp)
		assert.False(srv.ftsIndexComplete.Load(),
			"the failed rebuild must leave the completeness flag cleared")
	})
}

// TestHandleCLISearchQuickCheckReportsBuildingImmediately verifies that when
// the cheap tail-check already knows the index is stale, the very first
// search reports index_state="building" — so the CLI warns about incomplete
// results right away instead of staying silent for the minutes the full
// completeness probe can take (roborev finding on 2328a4f).
func TestHandleCLISearchQuickCheckReportsBuildingImmediately(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	probeRelease := make(chan struct{})
	t.Cleanup(func() { close(probeRelease) })
	st := &mockStore{
		needsFTSBackfillQuick: true,
		needsFTSBackfillFunc: func() bool {
			<-probeRelease // full probe stays busy for the whole test
			return false
		},
	}
	engine := &querytest.MockEngine{
		SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			return nil, nil
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp struct {
		IndexState string `json:"index_state"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal(t, "building", resp.IndexState,
		"a stale tail must be reported as building on the first response")
}

type recordingBackfillStoreBackend interface {
	MessageStore
	CLIStore
	ContextCLIStore
	searchMetadataProvider
}

type recordingBackfillStore struct {
	recordingBackfillStoreBackend

	started  chan struct{}
	postgres bool
}

func (s *recordingBackfillStore) IsPostgreSQL() bool { return s.postgres }

func (s *recordingBackfillStore) NeedsFTSBackfillQuick() bool {
	return s.NeedsFTSBackfillQuickContext(context.Background())
}
func (s *recordingBackfillStore) NeedsFTSBackfillQuickContext(ctx context.Context) bool {
	return true
}
func (*recordingBackfillStore) NeedsFTSBackfillContext(ctx context.Context) (bool, error) {
	return true, ctx.Err()
}
func (s *recordingBackfillStore) BackfillFTSContext(ctx context.Context, _ func(int64, int64)) (int64, error) {
	s.started <- struct{}{}
	<-ctx.Done()
	return 0, ctx.Err()
}

func TestStartupSearchRepair(t *testing.T) {
	for _, postgres := range []bool{false, true} {
		t.Run(strconv.FormatBool(postgres), func(t *testing.T) {
			require := require.New(t)
			st := &recordingBackfillStore{recordingBackfillStoreBackend: testutil.NewTestStore(t), started: make(chan struct{}, 1), postgres: postgres}
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger()})
			listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(err)
			done := make(chan error, 1)
			go func() { done <- srv.StartOnListener(listener) }()
			t.Cleanup(func() {
				_ = srv.Shutdown(context.WithoutCancel(t.Context()))
				<-done
			})
			require.NoError(srv.WaitStarted(t.Context()))
			if postgres {
				require.Eventually(func() bool { return len(st.started) == 1 }, 5*time.Second, time.Millisecond)
			}
			require.NoError(srv.Shutdown(context.WithoutCancel(t.Context())))
			if !postgres {
				assert.Empty(t, st.started)
			}
		})
	}
}

func TestSearchRepairBlocksIdleAndStopsOnShutdown(t *testing.T) {
	base := testutil.NewTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		gate := NewSerialOperationGate()
		fired := make(chan struct{}, 1)
		tracker := idletrack.New(20*time.Millisecond, func() { fired <- struct{}{} })
		st := &recordingBackfillStore{recordingBackfillStoreBackend: base, started: make(chan struct{}, 1)}
		srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger(), OperationGate: gate, IdleTracker: tracker})
		defer srv.cancelImports()
		srv.ensureCLISearchIndexAsync(bindCLIStoreContext(t.Context(), st), true)
		synctest.Wait()
		require.NotEmpty(st.started, "backfill did not start")
		go tracker.Run(t.Context())
		select {
		case <-fired:
			require.FailNow("idle fired while search repair was active")
		case <-time.After(35 * time.Millisecond):
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		require.NoError(srv.Shutdown(ctx), "shutdown must cancel the running backfill")
		select {
		case <-fired:
		case <-time.After(80 * time.Millisecond):
			require.FailNow("idle did not fire after search repair")
		}
	})
}

func TestHandleCLISearchBackfillUsesOperationGate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		gate := NewSerialOperationGate()
		releaseGate, ok := gate.BeginWork()
		require.True(ok, "occupy operation gate")

		backfillStarted := make(chan struct{}, 1)
		st := &mockStore{
			needsFTSBackfill: true,
			backfillFTSFunc: func(func(done, total int64)) (int64, error) {
				backfillStarted <- struct{}{}
				return 1, nil
			},
		}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{{ID: 1, Subject: "match"}}, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         st,
			Engine:        engine,
			Logger:        testLogger(),
			OperationGate: gate,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		// The search itself must not queue behind the held gate.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello&limit=10", nil)
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, req)
		assert.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())

		synctest.Wait()
		assert.Empty(backfillStarted, "backfill started while operation gate was occupied")

		// The full probe found a gap, but rebuilding still waits for sync.
		queuedReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
		queuedResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(queuedResp, queuedReq)
		require.Equal(http.StatusOK, queuedResp.Code)
		var queued struct {
			IndexState string `json:"index_state"`
		}
		require.NoError(json.NewDecoder(queuedResp.Body).Decode(&queued))
		assert.Equal("building", queued.IndexState, "known gaps must be visible while rebuilding is queued")

		releaseGate()
		synctest.Wait()
		assert.NotEmpty(backfillStarted, "backfill did not start after gate release")
		assert.True(srv.ftsIndexComplete.Load(), "backfill completion must set the memo flag")
	})
}

// TestHandleCLISearchMemoizesFTSComplete verifies that once the FTS index is
// confirmed complete, subsequent CLI searches do not re-run the expensive
// NeedsFTSBackfill probe (an anti-join that scans every message on a healthy
// index). This is the fix for the CLI-search-slow-vs-fast-search divergence.
func TestHandleCLISearchMemoizesFTSComplete(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		st := &mockStore{needsFTSBackfill: false}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{{ID: 1, Subject: "match"}}, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st,
			Engine: engine,
			Logger: testLogger(),
		})
		defer func() { require.NoError(t, srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		doSearch := func() {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello&limit=10", nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())
		}

		doSearch()
		// The probe runs in a background worker now; wait for it to confirm
		// completeness before checking that later searches skip it.
		synctest.Wait()
		assert.True(srv.ftsIndexComplete.Load(), "probe must confirm the index complete")
		doSearch()
		doSearch()

		assert.Equal(int32(1), st.needsFTSBackfillCalls.Load(),
			"NeedsFTSBackfill should be probed once, then memoized")
	})
}

// TestHandleCLISearchReportsProbeInAuthenticatedHealth verifies that while
// the background worker spawned by the first search runs the expensive FTS
// completeness probe, authenticated /health tells clients what the daemon is
// doing instead of reporting it idle.
func TestHandleCLISearchReportsProbeInAuthenticatedHealth(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		probeEntered := make(chan struct{})
		releaseProbe := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseProbe) }) }
		st := &mockStore{needsFTSBackfillFunc: func() bool {
			close(probeEntered)
			<-releaseProbe
			return false
		}}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return nil, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080, APIKey: "secret-key"}},
			Store:  st,
			Engine: engine,
			Logger: testLogger(),
		})
		defer func() { release(); require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		// The first search spawns the probe worker and returns without waiting.
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
		req.Header.Set("X-Api-Key", "secret-key")
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		assert.Equal(http.StatusOK, w.Code, "search status: %s", w.Body.String())

		synctest.Wait()

		healthReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/health", nil)
		healthReq.Header.Set("X-Api-Key", "secret-key")
		healthResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(healthResp, healthReq)
		require.Equal(http.StatusOK, healthResp.Code, "health status")
		var health HealthResponse
		require.NoError(json.Unmarshal(healthResp.Body.Bytes(), &health), "decode health body")
		require.NotNil(health.Operation, "health must report the running probe")
		assert.True(health.Operation.Busy, "probe must report busy")
		assert.Equal("checking the search index", health.Operation.Label, "probe label")
		assert.NotNil(health.Operation.StartedAt, "probe start time")

		release()
		synctest.Wait()
		_, _, active := srv.currentActivity()
		assert.False(active, "activity must clear once the probe finishes")
		assert.True(srv.ftsIndexComplete.Load(), "probe must set the memo flag")
	})
}

// TestHandleCLISearchBackfillProgressUpdatesActivityLabel verifies the
// background FTS backfill mirrors its progress into the health activity
// label, so clients polling /health see live counts rather than a static
// gate label.
func TestHandleCLISearchBackfillProgressUpdatesActivityLabel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		st := &mockStore{needsFTSBackfill: true}
		engine := &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				return nil, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:  st,
			Engine: engine,
			Logger: testLogger(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		var labelDuringBackfill string
		st.backfillFTSFunc = func(progress func(done, total int64)) (int64, error) {
			progress(2, 4)
			labelDuringBackfill, _, _ = srv.currentActivity()
			return 4, nil
		}

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/search?q=hello", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)
		require.Equal(http.StatusOK, w.Code, "search status: %s", w.Body.String())

		synctest.Wait()
		require.True(srv.ftsIndexComplete.Load(), "background backfill must complete")
		assert.Equal("building the search index (2/4 messages)", labelDuringBackfill,
			"activity label must carry backfill progress")
		_, _, active := srv.currentActivity()
		assert.False(active, "activity must be cleared once the backfill finishes")
	})
}

func TestHandleCLIRebuildFTSStreamsProgress(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := &mockStore{
		rebuildFTSFunc: func(progress func(done, total int64)) (int64, error) {
			progress(2, 4)
			progress(4, 4)
			return 3, nil
		},
	}
	srv := newCLIHandlerTestServer(st)

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/rebuild-fts")

	requireNDJSONResponse(t, resp)
	events := decodeNDJSONEvents[cliRebuildFTSEvent](t, resp.Body)
	require.Len(events, 3, "events")
	assert.Equal("progress", events[0].Type, "first event type")
	assert.Equal(int64(2), events[0].Done, "first done")
	assert.Equal(int64(4), events[0].Total, "first total")
	assert.Equal("progress", events[1].Type, "second event type")
	assert.Equal(int64(4), events[1].Done, "second done")
	assert.Equal(int64(4), events[1].Total, "second total")
	assert.Equal(cliStreamEventTypeComplete, events[2].Type, "final event type")
	assert.Equal(int64(3), events[2].Indexed, "indexed")
}

// TestHandleCLIRebuildFTSInvalidatesCompletenessCache verifies the memoized
// "FTS index complete" flag is cleared while a rebuild runs (so concurrent CLI
// searches re-probe instead of trusting a stale cache) and re-set only after a
// successful rebuild.
func TestHandleCLIRebuildFTSInvalidatesCompletenessCache(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	var duringRebuild bool
	st := &mockStore{}
	srv := newCLIHandlerTestServer(st)
	// The FTS index was previously confirmed complete.
	srv.ftsIndexComplete.Store(true)
	// Capture the flag state observed at the start of the rebuild.
	st.rebuildFTSFunc = func(progress func(done, total int64)) (int64, error) {
		duringRebuild = srv.ftsIndexComplete.Load()
		progress(1, 1)
		return 1, nil
	}

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/rebuild-fts")
	requireNDJSONResponse(t, resp)
	_ = decodeNDJSONEvents[cliRebuildFTSEvent](t, resp.Body)

	assert.False(duringRebuild, "completeness flag must be cleared before the rebuild runs")
	assert.True(srv.ftsIndexComplete.Load(), "flag must be re-set after a successful rebuild")
}

// TestHandleCLIRebuildFTSFailureLeavesCacheInvalidated verifies a failed
// rebuild leaves the completeness flag cleared, so later CLI searches re-detect
// the (possibly incomplete) index instead of trusting a stale cache.
func TestHandleCLIRebuildFTSFailureLeavesCacheInvalidated(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	st := &mockStore{
		rebuildFTSFunc: func(func(done, total int64)) (int64, error) {
			return 0, errors.New("rebuild exploded mid-batch")
		},
	}
	srv := newCLIHandlerTestServer(st)
	srv.ftsIndexComplete.Store(true)

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/cli/rebuild-fts")
	requireNDJSONResponse(t, resp)
	_ = decodeNDJSONEvents[cliRebuildFTSEvent](t, resp.Body)

	assert.False(srv.ftsIndexComplete.Load(),
		"a failed rebuild must not leave the completeness flag set")
}

func TestHandleCLIRebuildFTSFlushesProgressThroughMiddleware(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	releaseComplete := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			close(releaseComplete)
		})
	}
	defer release()

	st := &mockStore{
		rebuildFTSFunc: func(progress func(done, total int64)) (int64, error) {
			progress(2, 4)
			<-releaseComplete
			progress(4, 4)
			return 3, nil
		},
	}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	httpSrv := httptest.NewServer(srv.Router())
	t.Cleanup(httpSrv.Close)

	respCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpSrv.URL+"/api/v1/cli/rebuild-fts", nil)
		if err != nil {
			errCh <- err
			return
		}
		request.Header.Set("Content-Type", "application/json")
		//nolint:bodyclose // The test closes the streaming body after decoding it.
		resp, err := http.DefaultClient.Do(request)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- resp
	}()

	var resp *http.Response
	select {
	case resp = <-respCh:
	case err := <-errCh:
		require.NoError(err, "post rebuild-fts")
	case <-time.After(5 * time.Second):
		require.FailNow("rebuild-fts response did not flush before completion")
	}
	defer func() { _ = resp.Body.Close() }()
	assert.Equal(http.StatusOK, resp.StatusCode, "status")

	decodeCh := make(chan cliRebuildFTSEvent, 1)
	decodeErrCh := make(chan error, 1)
	dec := json.NewDecoder(resp.Body)
	go func() {
		var event cliRebuildFTSEvent
		if err := dec.Decode(&event); err != nil {
			decodeErrCh <- err
			return
		}
		decodeCh <- event
	}()

	var event cliRebuildFTSEvent
	select {
	case event = <-decodeCh:
	case err := <-decodeErrCh:
		require.NoError(err, "decode first progress event")
	case <-time.After(5 * time.Second):
		require.FailNow("rebuild-fts progress event was not flushed before completion")
	}
	assert.Equal("progress", event.Type, "event type")
	assert.Equal(int64(2), event.Done, "done")
	assert.Equal(int64(4), event.Total, "total")

	release()
	for {
		var next cliRebuildFTSEvent
		err := dec.Decode(&next)
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(err, "decode remaining event")
		if next.Type == "complete" {
			assert.Equal(int64(3), next.Indexed, "indexed")
			return
		}
	}
	require.FailNow("missing complete event")
}

func TestHandleCLIRebuildFTSBypassesStandardRequestTimeoutWhileQueued(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		gate := NewSerialOperationGate()
		releaseGate, ok := gate.BeginWork()
		require.True(ok, "occupy operation gate")
		t.Cleanup(releaseGate)

		st := &mockStore{
			rebuildFTSFunc: func(progress func(done, total int64)) (int64, error) {
				progress(1, 1)
				return 1, nil
			},
		}
		srv := NewServerWithOptions(ServerOptions{
			Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:          st,
			Logger:         testLogger(),
			OperationGate:  gate,
			RequestTimeout: 5 * time.Millisecond,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/rebuild-fts", nil)
		resp := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			srv.Router().ServeHTTP(resp, req)
			close(done)
		}()

		synctest.Wait()
		synctest.Sleep(6 * time.Millisecond)
		releaseGate()
		synctest.Wait()
		<-done
		assert.Equal(http.StatusOK, resp.Code, "status: %s", resp.Body.String())
	})
}

func TestHandleCLIAccountsReturnsSourceCounts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	require.NoError(st.UpdateSourceDisplayName(src.ID, "Alice"), "UpdateSourceDisplayName")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "")
	require.NoError(err, "EnsureConversation")
	_, err = st.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "msg-1",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Hello", Valid: true},
	})
	require.NoError(err, "UpsertMessage")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/accounts", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp struct {
		Accounts []struct {
			ID           int64  `json:"id"`
			Email        string `json:"email"`
			Type         string `json:"type"`
			DisplayName  string `json:"display_name"`
			MessageCount int64  `json:"message_count"`
		} `json:"accounts"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Accounts, 1, "accounts")
	assert.Equal(src.ID, resp.Accounts[0].ID, "ID")
	assert.Equal("alice@example.com", resp.Accounts[0].Email, "Email")
	assert.Equal("gmail", resp.Accounts[0].Type, "Type")
	assert.Equal("Alice", resp.Accounts[0].DisplayName, "DisplayName")
	assert.Equal(int64(1), resp.Accounts[0].MessageCount, "MessageCount")
}

func TestHandleCLIAccountsReturnsOAuthApp(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	named, err := st.GetOrCreateSource("gmail", "acme@example.com")
	require.NoError(err, "GetOrCreateSource named")
	require.NoError(
		st.UpdateSourceOAuthApp(t.Context(), named.ID, sql.NullString{String: "acme", Valid: true}),
		"UpdateSourceOAuthApp",
	)
	_, err = st.GetOrCreateSource("gmail", "default@example.com")
	require.NoError(err, "GetOrCreateSource default")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/accounts", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp struct {
		Accounts []struct {
			Email    string `json:"email"`
			OAuthApp string `json:"oauth_app"`
		} `json:"accounts"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")

	byEmail := map[string]string{}
	for _, a := range resp.Accounts {
		byEmail[a.Email] = a.OAuthApp
	}
	assert.Equal("acme", byEmail["acme@example.com"], "named account oauth_app")
	assert.Empty(byEmail["default@example.com"], "default account oauth_app empty")
}

func TestHandleCLIUpdateAccountDisplayName(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/account",
		strings.NewReader(`{"email":"alice@example.com","display_name":"Work"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("alice@example.com", resp.Email, "email")
	assert.Equal("Work", resp.DisplayName, "display name")

	updated, err := st.GetSourceByID(src.ID)
	require.NoError(err, "GetSourceByID")
	assert.True(updated.DisplayName.Valid, "stored display name valid")
	assert.Equal("Work", updated.DisplayName.String, "stored display name")
}

func TestHandleCLIUpdateAccountTargetsExactSourceID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := testutil.NewTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	first, err := st.GetOrCreateSource("gmail", "shared@example.test")
	require.NoError(err)
	second, err := st.GetOrCreateSource("imap", "shared@example.test")
	require.NoError(err)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/account",
		strings.NewReader(fmt.Sprintf(`{"source_id":%d,"display_name":"Primary"}`, first.ID)),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())

	updated, err := st.GetSourceByID(first.ID)
	require.NoError(err)
	assert.Equal("Primary", updated.DisplayName.String)
	untouched, err := st.GetSourceByID(second.ID)
	require.NoError(err)
	assert.False(untouched.DisplayName.Valid)
}

func TestHandleCLIUpdateAccountResolvesCurrentDisplayName(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	require.NoError(st.UpdateSourceDisplayName(src.ID, "Personal"), "UpdateSourceDisplayName")

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodPost,
		"/api/v1/cli/account",
		strings.NewReader(`{"email":"Personal","display_name":"Work"}`),
	)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status: %s", w.Body.String())

	var resp struct {
		Email       string `json:"email"`
		DisplayName string `json:"display_name"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("alice@example.com", resp.Email, "email")
	assert.Equal("Work", resp.DisplayName, "display name")

	updated, err := st.GetSourceByIdentifier(t.Context(), "alice@example.com")
	require.NoError(err, "GetSourceByIdentifier")
	assert.Equal("Work", updated.DisplayName.String, "stored display name")
}

func TestHandleCLIMessageResolvesSourceMessageID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "")
	require.NoError(err, "EnsureConversation")
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "gmail-42",
			RFC822MessageID: sql.NullString{String: "Case-ID@example.test", Valid: true},
			MessageType:     "email",
			Subject:         sql.NullString{String: "Hello", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		},
		BodyText: sql.NullString{String: "Body text", Valid: true},
	})
	require.NoError(err, "PersistMessage")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id=gmail-42", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp struct {
		ID              int64  `json:"id"`
		SourceMessageID string `json:"source_message_id"`
		RFC822MessageID string `json:"rfc822_message_id"`
		Subject         string `json:"subject"`
		BodyText        string `json:"body_text"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal(int64(1), resp.ID, "ID")
	assert.Equal("gmail-42", resp.SourceMessageID, "SourceMessageID")
	assert.Equal("Case-ID@example.test", resp.RFC822MessageID)
	assert.Equal("Hello", resp.Subject, "Subject")
	assert.Equal("Body text", resp.BodyText, "BodyText")
}

func TestHandleCLIMessageInvalidUTF8SnippetReturnsCompleteJSON(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("PostgreSQL rejects invalid UTF-8")
	}
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-utf8", "")
	require.NoError(err)
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID: src.ID, ConversationID: convID, SourceMessageID: "gmail-utf8",
			MessageType: "email",
			Subject:     sql.NullString{String: "Lunch", Valid: true},
			SentAt:      sql.NullTime{Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		},
		BodyText: sql.NullString{String: "Body text", Valid: true},
	})
	require.NoError(err)
	// "Calendar: lunch " followed by the first two bytes of a four-byte emoji.
	_, err = st.DB().ExecContext(
		t.Context(),
		`UPDATE messages SET snippet = CAST(X'43616c656e6461723a206c756e636820f09f' AS TEXT) WHERE source_message_id = ?`,
		"gmail-utf8")
	require.NoError(err)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id=gmail-utf8", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code)
	var resp struct {
		Snippet  string `json:"snippet"`
		BodyText string `json:"body_text"`
	}
	require.NoError(json.Unmarshal(w.Body.Bytes(), &resp), "body: %q", w.Body.String())
	assert.Equal("Calendar: lunch ��", resp.Snippet)
	assert.Equal("Body text", resp.BodyText)
}

func TestHandleCLIMessageRawResolvesSourceMessageID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-raw", "")
	require.NoError(err, "EnsureConversation")
	raw := []byte("From: alice@example.com\r\nSubject: Raw\r\n\r\nBody")
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "gmail-raw",
			MessageType:     "email",
			Subject:         sql.NullString{String: "Raw", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		},
		RawMIME: raw,
	})
	require.NoError(err, "PersistMessage")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/raw?id=gmail-raw", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")
	assert.Equal("message/rfc822", w.Header().Get("Content-Type"), "Content-Type")
	assert.Equal("gmail-raw", w.Header().Get("X-Msgvault-Source-Message-Id"), "SourceMessageID")
	assert.Equal(raw, w.Body.Bytes(), "raw")
}

func TestHandleCLIMessageRawMissingMessageUsesStableErrorCode(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/raw?id=missing", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusNotFound, w.Code, "status")
	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("message_not_found", resp.Error, "error code")
}

func TestHandleCLIMessageRawMissingRawUsesStableErrorCode(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})

	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-no-raw", "")
	require.NoError(err, "EnsureConversation")
	_, err = st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			SourceID:        src.ID,
			ConversationID:  convID,
			SourceMessageID: "gmail-no-raw",
			MessageType:     "email",
			Subject:         sql.NullString{String: "No raw", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC), Valid: true},
		},
	})
	require.NoError(err, "PersistMessage")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message/raw?id=gmail-no-raw", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusNotFound, w.Code, "status")
	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("raw_message_not_found", resp.Error, "error code")
}

func TestHandleCLIAttachmentReturnsContentAddressedBytes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	contentHash := "61ccf192b5bd358738802dc2676d3ceab856f47d26dd29681ac3d335bfd5bbd0"
	data := []byte("attachment bytes")
	attachmentDir := filepath.Join(dataDir, "attachments", contentHash[:2])
	require.NoError(os.MkdirAll(attachmentDir, 0o755), "create attachment dir")
	require.NoError(os.WriteFile(filepath.Join(attachmentDir, contentHash), data, 0o600), "write attachment")

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{
			Data: config.DataConfig{DataDir: dataDir},
		},
		Logger: testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/attachment?content_hash="+contentHash, nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")
	assert.Equal("application/octet-stream", w.Header().Get("Content-Type"), "Content-Type")
	assert.Equal(contentHash, w.Header().Get("X-Msgvault-Content-Hash"), "ContentHash")
	assert.Equal(data, w.Body.Bytes(), "data")
}

// buildTestPack seals content into a single-blob pack under
// attachmentsDir/packs/ and returns the resulting store index entry.
func buildTestPack(t *testing.T, attachmentsDir string, content []byte) store.PackIndexEntry {
	t.Helper()
	require := require.New(t)
	staging := t.TempDir()
	w, err := pack.NewWriter(staging, pack.WriterOptions{})
	require.NoError(err, "NewWriter")
	_, err = w.Append(content)
	require.NoError(err, "Append")
	packID := w.ID()
	final := filepath.Join(attachmentsDir, "packs", packID[:2], packID+packstore.PackExt)
	require.NoError(os.MkdirAll(filepath.Dir(final), 0o700), "create pack dir")
	sealed, err := w.Seal(final)
	require.NoError(err, "Seal")
	require.Len(sealed, 1, "sealed entries")

	return store.PackIndexEntry{
		BlobHash:  sealed[0].ID.String(),
		PackID:    packID,
		Offset:    int64(sealed[0].Offset),
		StoredLen: int64(sealed[0].StoredLen),
		RawLen:    int64(sealed[0].RawLen),
		Flags:     uint8(sealed[0].Flags),
		CRC32C:    sealed[0].CRC32C,
	}
}

// TestCLIAttachmentServesPackedBlob covers the daemon attachment endpoint's
// blobstore-backed path: a packed blob is served from a sealed pack, an
// unknown hash 404s, and a loose file is still served through the same
// BlobStore-configured server (the nil-BlobStore path is exercised
// separately by TestHandleCLIAttachmentReturnsContentAddressedBytes).
func TestCLIAttachmentServesPackedBlob(t *testing.T) {
	t.Parallel()
	must := require.New(t)
	dataDir := t.TempDir()
	attachmentsDir := filepath.Join(dataDir, "attachments")

	content := []byte("packed attachment bytes")
	entry := buildTestPack(t, attachmentsDir, content)

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	must.NoError(err, "GetOrCreateSource")
	convID, err := st.EnsureConversation(t.Context(), src.ID, "packed-thread", "Packed Thread")
	must.NoError(err, "EnsureConversation")
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID: convID, SourceID: src.ID,
		SourceMessageID: "packed-message", MessageType: "email",
	})
	must.NoError(err, "UpsertMessage")
	must.NoError(st.UpsertAttachment(t.Context(), msgID, "packed.bin", "application/octet-stream",
		entry.BlobHash[:2]+"/"+entry.BlobHash, entry.BlobHash, len(content)), "UpsertAttachment packed")
	must.NoError(st.RecordPackedBlobs(t.Context(), store.PackRecord{
		PackID:      entry.PackID,
		EntryCount:  1,
		StoredBytes: entry.StoredLen,
		CreatedAt:   time.Now(),
	}, []store.PackIndexEntry{entry}), "RecordPackedBlobs")

	bs, err := attachmentstore.New(packcatalog.New(st), attachmentsDir)
	require.NoError(t, err)
	// Close cached pack readers before t.TempDir cleanup; Windows cannot
	// delete the .mvpack file while a reader holds it open.
	t.Cleanup(func() { assert.NoError(t, bs.Close(), "close blob store") })

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{
			Data: config.DataConfig{DataDir: dataDir},
		},
		Logger:    testLogger(),
		BlobStore: bs,
		Engine:    query.NewEngine(st.DB(), st.IsPostgreSQL()),
	})

	t.Run("packed blob returns 200 with body", func(t *testing.T) {
		assert := assert.New(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/attachment?content_hash="+entry.BlobHash, nil)
		w := httptest.NewRecorder()

		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusOK, w.Code, "status")
		assert.Equal("application/octet-stream", w.Header().Get("Content-Type"), "Content-Type")
		assert.Equal(entry.BlobHash, w.Header().Get("X-Msgvault-Content-Hash"), "ContentHash")
		assert.Equal(content, w.Body.Bytes(), "data")
	})

	t.Run("public content endpoint serves packed blob", func(t *testing.T) {
		assert := assert.New(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+entry.BlobHash+"/content", nil)
		w := httptest.NewRecorder()

		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		assert.Equal("application/octet-stream", w.Header().Get("Content-Type"), "Content-Type")
		assert.Equal(`attachment; filename="packed.bin"`, w.Header().Get("Content-Disposition"), "Content-Disposition")
		assert.Equal(content, w.Body.Bytes(), "data")
	})

	t.Run("public content endpoint serves legacy namespaced loose blob", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		hash := "5bc8e75b9fa9867b99fe7498fcb611a46ab49326ff94a96b2a6f68a723f46d91"
		legacyContent := []byte("legacy namespaced attachment")
		storagePath := filepath.Join("synctech-sms", hash[:2], hash)
		require.NoError(st.UpsertAttachment(t.Context(), msgID, "legacy.bin", "application/octet-stream",
			storagePath, hash, len(legacyContent)), "UpsertAttachment legacy")
		require.NoError(os.MkdirAll(filepath.Join(attachmentsDir, filepath.Dir(storagePath)), 0o700), "create legacy dir")
		require.NoError(os.WriteFile(filepath.Join(attachmentsDir, storagePath), legacyContent, 0o600), "write legacy attachment")

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		assert.Equal(legacyContent, w.Body.Bytes(), "data")
	})

	t.Run("public content endpoint tries every duplicate hash path", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		hash := "80c92207dd517f7edb6479ca8694460ed21ddf969f52e17e2ba7808f706cce74"
		availableContent := []byte("available duplicate attachment")
		availablePath := filepath.Join("synctech-sms", hash[:2], hash)

		require.NoError(st.UpsertAttachment(t.Context(), msgID, "missing.bin", "application/x-missing",
			filepath.Join("missing", hash), hash, len(availableContent)), "UpsertAttachment missing duplicate")
		availableMsgID, err := st.UpsertMessage(&store.Message{
			ConversationID: convID, SourceID: src.ID,
			SourceMessageID: "available-duplicate-message", MessageType: "email",
		})
		require.NoError(err, "UpsertMessage available duplicate")
		require.NoError(st.UpsertAttachment(t.Context(), availableMsgID, "available.bin", "text/plain",
			availablePath, hash, len(availableContent)), "UpsertAttachment available duplicate")
		require.NoError(os.MkdirAll(filepath.Join(attachmentsDir, filepath.Dir(availablePath)), 0o700), "create available duplicate dir")
		require.NoError(os.WriteFile(filepath.Join(attachmentsDir, availablePath), availableContent, 0o600), "write available duplicate")

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		assert.Equal("text/plain", w.Header().Get("Content-Type"), "Content-Type")
		assert.Equal(`attachment; filename="available.bin"`, w.Header().Get("Content-Disposition"), "Content-Disposition")
		assert.Equal(availableContent, w.Body.Bytes(), "data")
	})

	t.Run("unknown hash returns 404", func(t *testing.T) {
		assert := assert.New(t)
		unknownHash := "bf0803740e367e2f5e45f0813f62b9c4c09a44e8a649a39970295a9322859048"
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/attachment?content_hash="+unknownHash, nil)
		w := httptest.NewRecorder()

		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusNotFound, w.Code, "status")
	})

	t.Run("loose file fallback still served", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		looseHash := "220a1f4bfb5bd7d3fc13a5b9475afc62f88b94bbd7177ea4581e8049288a6bd2"
		looseContent := []byte("loose fallback bytes")
		require.NoError(st.UpsertAttachment(t.Context(), msgID, "loose.bin", "application/octet-stream",
			looseHash[:2]+"/"+looseHash, looseHash, len(looseContent)), "UpsertAttachment loose")
		looseDir := filepath.Join(attachmentsDir, looseHash[:2])
		require.NoError(os.MkdirAll(looseDir, 0o755), "create loose dir")
		require.NoError(os.WriteFile(filepath.Join(looseDir, looseHash), looseContent, 0o600), "write loose attachment")

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/attachment?content_hash="+looseHash, nil)
		w := httptest.NewRecorder()

		srv.Router().ServeHTTP(w, req)

		assert.Equal(http.StatusOK, w.Code, "status")
		assert.Equal("application/octet-stream", w.Header().Get("Content-Type"), "Content-Type")
		assert.Equal(looseContent, w.Body.Bytes(), "data")
	})
}

func TestHandleListMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	messages, ok := resp["messages"].([]any)
	require.True(ok, "expected messages array in response")
	assert.NotEmpty(messages, "expected at least 1 message")

	// Check first message structure
	msg, ok := messages[0].(map[string]any)
	require.True(ok, "message is map[string]any")
	assert.Equal("Test Subject", msg["subject"], "subject")

	// Verify RFC3339 time format
	sentAt, ok := msg["sent_at"].(string)
	require.True(ok, "sent_at is string")
	_, err := time.Parse(time.RFC3339, sentAt)
	assert.NoError(err, "sent_at %q is not RFC3339", sentAt)
}

// TestPageSizeClamping verifies that /messages and /search clamp an
// over-max page_size to the max (100) rather than collapsing it to the
// default (20), while absent/too-small values fall back to the default and
// non-numeric values are rejected with 400.
func TestPageSizeClamping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		query        string
		wantStatus   int
		wantPageSize int
	}{
		{"over_max_clamps", "page_size=101", http.StatusOK, 100},
		{"far_over_max_clamps", "page_size=100000", http.StatusOK, 100},
		{"at_max_unchanged", "page_size=100", http.StatusOK, 100},
		{"in_range_unchanged", "page_size=5", http.StatusOK, 5},
		{"absent_default", "", http.StatusOK, 20},
		{"zero_default", "page_size=0", http.StatusOK, 20},
		{"negative_default", "page_size=-1", http.StatusOK, 20},
		{"garbage_rejected", "page_size=abc", http.StatusBadRequest, 0},
	}

	endpoints := []struct {
		name string
		path string
	}{
		{"messages", "/api/v1/messages"},
		{"search", "/api/v1/search?q=test"},
	}

	for _, ep := range endpoints {
		t.Run(ep.name, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					srv, _ := newTestServerWithMockStore(t)
					sep := "?"
					if strings.Contains(ep.path, "?") {
						sep = "&"
					}
					reqURL := ep.path
					if tc.query != "" {
						reqURL += sep + tc.query
					}
					req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, reqURL, nil)
					w := httptest.NewRecorder()
					srv.Router().ServeHTTP(w, req)

					assert.Equal(t, tc.wantStatus, w.Code, "status")
					if tc.wantStatus != http.StatusOK {
						return
					}
					var resp map[string]any
					require.NoError(t, json.NewDecoder(w.Body).Decode(&resp),
						"decode response")
					assert.InDelta(t, float64(tc.wantPageSize),
						resp["page_size"], 1e-9, "page_size")
				})
			}
		})
	}
}

func TestHandleSourceStatus(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.scheduled["alice@example.com"] = true
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	gmail, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "GetOrCreateSource gmail")
	require.NoError(st.UpdateSourceDisplayName(gmail.ID, "Alice"), "UpdateSourceDisplayName")
	require.NoError(st.UpdateSourceSyncCursor(gmail.ID, "history-1"), "UpdateSourceSyncCursor")

	completedID, err := st.StartSync(gmail.ID, "full")
	require.NoError(err, "StartSync completed")
	require.NoError(st.UpdateSyncCheckpoint(completedID, &store.Checkpoint{
		PageToken:         "page-1",
		MessagesProcessed: 10,
		MessagesAdded:     8,
		MessagesUpdated:   2,
	}), "UpdateSyncCheckpoint")

	require.NoError(st.RecordSyncRunItem(store.SyncRunItem{
		SyncRunID:       completedID,
		SourceMessageID: "gmail-missing",
		Phase:           "fetch",
		Status:          store.SyncRunItemStatusSkipped,
		ErrorKind:       "gmail_not_found",
		ErrorMessage:    "not found: /messages/gmail-missing",
	}), "RecordSyncRunItem skipped")

	require.NoError(st.RecordSyncRunItem(store.SyncRunItem{
		SyncRunID:       completedID,
		SourceMessageID: "gmail-error",
		Phase:           "ingest",
		Status:          store.SyncRunItemStatusError,
		ErrorKind:       "ingest_error",
		ErrorMessage:    "parse MIME: malformed header",
	}), "RecordSyncRunItem error")

	require.NoError(st.CompleteSync(completedID, "history-2"), "CompleteSync")

	runningID, err := st.StartSync(gmail.ID, "incremental")
	require.NoError(err, "StartSync running")

	_, err = st.GetOrCreateSource("imap", "imaps://mail.example.com/alice")
	require.NoError(err, "GetOrCreateSource imap")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=gmail", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 1, "sources")

	got := resp.Sources[0]
	assert.Equal(gmail.ID, got.ID, "ID")
	assert.Equal("gmail", got.SourceType, "SourceType")
	assert.Equal("alice@example.com", got.Identifier, "Identifier")
	require.NotNil(got.DisplayName, "DisplayName")
	assert.Equal("Alice", *got.DisplayName, "DisplayName")
	require.NotNil(got.LastSyncAt, "LastSyncAt")
	assert.NotEmpty(*got.LastSyncAt, "LastSyncAt")
	assert.NotEmpty(got.UpdatedAt, "UpdatedAt")
	assert.False(got.CanSync, "active source cannot start a conflicting sync")
	assert.Equal("sync_already_running", got.SyncUnavailableReason)

	require.NotNil(got.ActiveSync, "ActiveSync")
	assert.Equal(runningID, got.ActiveSync.ID, "ActiveSync.ID")
	assert.Equal(store.SyncStatusRunning, got.ActiveSync.Status, "ActiveSync.Status")

	require.NotNil(got.LatestSync, "LatestSync")
	assert.Equal(runningID, got.LatestSync.ID, "LatestSync.ID")

	require.NotNil(got.LastSuccessfulSync, "LastSuccessfulSync")
	assert.Equal(completedID, got.LastSuccessfulSync.ID, "LastSuccessfulSync.ID")
	assert.Equal(store.SyncStatusCompleted, got.LastSuccessfulSync.Status, "LastSuccessfulSync.Status")
	assert.Equal(int64(10), got.LastSuccessfulSync.MessagesProcessed, "LastSuccessfulSync.MessagesProcessed")
	assert.Equal(int64(1), got.LastSuccessfulSync.SkippedCount, "LastSuccessfulSync.SkippedCount")
	require.Len(got.LastSuccessfulSync.ItemErrors, 1, "LastSuccessfulSync.ItemErrors")
	assert.Equal("gmail-error", got.LastSuccessfulSync.ItemErrors[0].SourceMessageID, "LastSuccessfulSync.ItemErrors[0].SourceMessageID")
	assert.Equal("ingest", got.LastSuccessfulSync.ItemErrors[0].Phase, "LastSuccessfulSync.ItemErrors[0].Phase")
	assert.Equal("ingest_error", got.LastSuccessfulSync.ItemErrors[0].ErrorKind, "LastSuccessfulSync.ItemErrors[0].ErrorKind")
	assert.Equal("parse MIME: malformed header", got.LastSuccessfulSync.ItemErrors[0].ErrorMessage, "LastSuccessfulSync.ItemErrors[0].ErrorMessage")
	assert.NotEmpty(got.LastSuccessfulSync.ItemErrors[0].CreatedAt, "LastSuccessfulSync.ItemErrors[0].CreatedAt")
}

func TestHandleSourceStatusSummarizesUnresolvedMail(t *testing.T) {
	for _, tc := range []struct {
		sourceType, syncType string
		want                 bool
	}{
		{"mbox", "import-mbox", true},
		{"hey", "import-mbox", true},
		{"maildir", "import-maildir", true},
		{"yahoo", "import-mbox", true},
		{"pst", "import-pst", true},
		{"gmail", "full", true},
		{"", "full", true},
		{"discord", "full", false},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
			source, err := st.GetOrCreateSource(tc.sourceType, "me@example.com")
			require.NoError(t, err)
			run, err := st.StartSync(source.ID, tc.syncType)
			require.NoError(t, err)
			require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "m1", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "fetch_error"}))
			require.NoError(t, st.CompleteSync(run, ""))
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
			require.Equal(t, http.StatusOK, w.Code)
			var resp SourceStatusResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
			require.Len(t, resp.Sources, 1)
			if !tc.want {
				assert.Nil(t, resp.Sources[0].Unresolved)
				return
			}
			assert.Equal(t, &UnresolvedSummary{Total: 1, Groups: []UnresolvedGroup{{Cause: "download", Count: 1, Examples: []string{}}}, AttachmentsDir: srv.cfg.AttachmentsDir(), FromSyncs: true}, resp.Sources[0].Unresolved)
		})
	}
}

func TestHandleSourceStatusUsesLastErrorFreeRun(t *testing.T) {
	for _, sourceType := range []string{"discord", "slack"} {
		t.Run(sourceType, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
			source, err := st.GetOrCreateSource(sourceType, "workspace")
			require.NoError(t, err)
			good, err := st.StartSync(source.ID, "incremental")
			require.NoError(t, err)
			require.NoError(t, st.CompleteSync(good, "good"))
			partial, err := st.StartSync(source.ID, "incremental")
			require.NoError(t, err)
			require.NoError(t, st.UpdateSyncCheckpointContext(t.Context(), partial, &store.Checkpoint{ErrorsCount: 1}))
			require.NoError(t, st.CompleteSync(partial, "partial"))
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type="+sourceType, nil))
			require.Equal(t, http.StatusOK, w.Code)
			var resp SourceStatusResponse
			require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
			require.Len(t, resp.Sources, 1)
			require.NotNil(t, resp.Sources[0].LastSuccessfulSync)
			want := good
			if sourceType == "slack" {
				want = partial
			}
			assert.Equal(t, want, resp.Sources[0].LastSuccessfulSync.ID)
			assert.Equal(t, partial, resp.Sources[0].LatestSync.ID)
		})
	}
}

func TestHandleSourceStatusDoesNotRecoverUnownedRun(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	dbPath := filepath.Join(t.TempDir(), "status-read-only.db")
	first, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	require.NoError(first.InitSchema())
	source, err := first.GetOrCreateSource("gmail", "unowned@example.com")
	require.NoError(err)
	runID, err := first.StartSync(source.ID, "full")
	require.NoError(err)
	require.NoError(first.Close())

	second, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = second.Close() })
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, second, newMockScheduler(), testLogger())
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
	require.Equal(http.StatusOK, w.Code)

	var status string
	require.NoError(second.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs WHERE id = ?`, runID).Scan(&status))
	assert.Equal(store.SyncStatusRunning, status)
}

func TestHandleSourceStatusStopsWaitingForDatabaseAfterCancellation(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, newMockScheduler(), testLogger())
	db := st.DB()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	require.NoError(err)
	t.Cleanup(func() { _ = conn.Close() })
	initialWaits := db.Stats().WaitCount

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil).WithContext(ctx))
	}()

	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for db.Stats().WaitCount == initialWaits {
		select {
		case <-deadline.C:
			_ = conn.Close()
			require.FailNow("status request did not wait for the held database connection")
		case <-poll.C:
		}
	}
	cancel()
	select {
	case <-done:
		require.Empty(w.Body.String())
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		<-done
		require.FailNow("cancelled status request remained blocked on the database connection")
	}
}

func TestHandleSourceStatusExposesServerAuthorizedSyncCapability(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.scheduled["ready@example.com"] = true
	sched.statuses = []AccountStatus{{
		Email: "ready@example.com", Schedule: "0 */6 * * *",
		NextRun: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), LastError: "previous timeout",
	}}
	_, err := st.GetOrCreateSource("gmail", "ready@example.com")
	requirements.NoError(err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var response SourceStatusResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	requirements.Len(response.Sources, 1)
	assertions.True(response.Sources[0].CanSync)
	assertions.Empty(response.Sources[0].SyncUnavailableReason)
	assertions.True(response.Sources[0].Scheduled)
	assertions.Equal("0 */6 * * *", response.Sources[0].Schedule)
	requirements.NotNil(response.Sources[0].NextSyncAt)
	assertions.Equal("2026-07-20T00:00:00Z", *response.Sources[0].NextSyncAt)
	assertions.Equal("previous timeout", response.Sources[0].SchedulerLastError)
}

func TestHandleSourceStatusDisablesSyncWhileSchedulerReportsAccountRunning(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.scheduled["running@example.com"] = true
	sched.statuses = []AccountStatus{{
		Email: "running@example.com", Running: true, Schedule: "0 */6 * * *",
	}}
	_, err := st.GetOrCreateSource("gmail", "running@example.com")
	requirements.NoError(err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var response SourceStatusResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	requirements.Len(response.Sources, 1)
	assertions.False(response.Sources[0].CanSync)
	assertions.Equal("sync_already_running", response.Sources[0].SyncUnavailableReason)
}

func TestHandleSourceStatusNoSyncRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())

	source, err := st.GetOrCreateSource("gmail", "empty@example.com")
	require.NoError(err, "GetOrCreateSource")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 1, "sources")
	assert.Equal(source.ID, resp.Sources[0].ID, "ID")
	assert.Nil(resp.Sources[0].ActiveSync, "ActiveSync")
	assert.Nil(resp.Sources[0].LatestSync, "LatestSync")
	assert.Nil(resp.Sources[0].LastSuccessfulSync, "LastSuccessfulSync")
	assert.False(resp.Sources[0].CanSync)
	assert.Equal("scheduler_unavailable", resp.Sources[0].SyncUnavailableReason)
}

// A webhook run records one change between polling syncs, so it must not hide
// a failing polling sync behind a recent success.
func TestHandleSourceStatusLeavesOutWebhookRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	ctx := t.Context()
	run := func(sourceID int64, syncType string, complete bool) int64 {
		t.Helper()
		id, err := st.StartSyncContext(ctx, sourceID, syncType)
		require.NoError(err)
		if complete {
			require.NoError(st.CompleteSyncContext(ctx, id, ""))
		} else {
			require.NoError(st.FailSyncContext(ctx, id, "synthetic Graph failure"))
		}
		return id
	}

	succeeded, err := st.GetOrCreateSource(meta.SourceType, "app:1:page:2")
	require.NoError(err)
	succeededRun := run(succeeded.ID, "incremental", true)
	succeededFailedRun := run(succeeded.ID, "incremental", false)
	run(succeeded.ID, meta.WebhookSyncType, true)
	run(succeeded.ID, meta.WebhookSyncType, true)

	neverSucceeded, err := st.GetOrCreateSource(meta.SourceType, "app:1:page:3")
	require.NoError(err)
	neverSucceededRun := run(neverSucceeded.ID, "full", false)
	run(neverSucceeded.ID, meta.WebhookSyncType, true)

	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sources/status?source_type="+meta.SourceType, nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code, "status")
	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	byID := map[int64]SourceStatus{}
	for _, s := range resp.Sources {
		byID[s.ID] = s
	}
	require.Len(byID, 2, "sources")

	got := byID[succeeded.ID]
	require.NotNil(got.LatestSync, "LatestSync")
	assert.Equal(succeededFailedRun, got.LatestSync.ID, "LatestSync.ID")
	assert.Equal(store.SyncStatusFailed, got.LatestSync.Status, "LatestSync.Status")
	require.NotNil(got.LastSuccessfulSync, "LastSuccessfulSync")
	assert.Equal(succeededRun, got.LastSuccessfulSync.ID, "LastSuccessfulSync.ID")

	got = byID[neverSucceeded.ID]
	require.NotNil(got.LatestSync, "LatestSync")
	assert.Equal(neverSucceededRun, got.LatestSync.ID, "LatestSync.ID")
	assert.Nil(got.LastSuccessfulSync, "LastSuccessfulSync")
}

// Sources backed by a scheduler job report its schedule and next run,
// and allow syncing while the job is idle.
func TestHandleSourceStatusMappedJobScheduled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ sourceType, identifier, job string }{
		{"granola", "acct-1", "granola:acct-1"},
		{"whatsapp", "+15550000000", "whatsapp:+15550000000"},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			sched := newMockScheduler()
			sched.jobStatuses = []JobStatus{{
				Name:     tc.job,
				Schedule: "0 */6 * * *",
				NextRun:  time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC),
			}}
			source, err := st.GetOrCreateSource(tc.sourceType, tc.identifier)
			require.NoError(err, "GetOrCreateSource %s", tc.sourceType)
			srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var resp SourceStatusResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
			require.Len(resp.Sources, 1, "sources")

			got := resp.Sources[0]
			assert.Equal(source.ID, got.ID, "ID")
			assert.True(got.Scheduled, "Scheduled")
			assert.Equal("0 */6 * * *", got.Schedule, "Schedule")
			require.NotNil(got.NextSyncAt, "NextSyncAt")
			assert.Equal("2026-07-20T00:00:00Z", *got.NextSyncAt, "NextSyncAt")
			assert.True(got.CanSync, "idle scheduled generic-job source can sync")
			assert.Empty(got.SyncUnavailableReason, "SyncUnavailableReason")
		})
	}
}

// TestHandleSourceStatusGenericJobRunning covers the running branch of the
// same generic-job path: a running matching job must report
// sync_already_running and CanSync=false, exactly like a running account job.
func TestHandleSourceStatusGenericJobRunning(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.jobStatuses = []JobStatus{{
		Name:      "synctech-sms:+15551234567",
		Schedule:  "*/30 * * * *",
		Running:   true,
		LastError: "previous timeout",
	}}
	_, err := st.GetOrCreateSource(synctechsms.SourceType, "+15551234567")
	require.NoError(err, "GetOrCreateSource synctech-sms")
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 1, "sources")

	got := resp.Sources[0]
	assert.True(got.Scheduled, "Scheduled")
	assert.Equal("previous timeout", got.SchedulerLastError, "SchedulerLastError")
	assert.False(got.CanSync, "a running generic job cannot start a conflicting sync")
	assert.Equal("sync_already_running", got.SyncUnavailableReason)
}

// TestHandleSourceStatusGenericJobUnscheduled asserts an unscheduled
// generic-job-type source (no matching job registered) still reports
// sync_not_configured, rather than falling through to some other reason.
func TestHandleSourceStatusGenericJobUnscheduled(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ sourceType, identifier string }{
		{circleback.SourceType, "acct-2"},
		{"whatsapp", "+15550000000"},
	} {
		t.Run(tc.sourceType, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			sched := newMockScheduler()
			_, err := st.GetOrCreateSource(tc.sourceType, tc.identifier)
			require.NoError(err)
			srv := NewServer(config.NewDefaultConfig(), st, sched, testLogger())

			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var resp SourceStatusResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp))
			require.Len(resp.Sources, 1)
			status := resp.Sources[0]
			assert.False(status.Scheduled)
			assert.False(status.CanSync)
			assert.Equal("sync_not_configured", status.SyncUnavailableReason)
			if tc.sourceType == "whatsapp" {
				response := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+tc.identifier+"?source_type="+tc.sourceType)
				assert.Equal(http.StatusNotFound, response.Code)
			}
		})
	}
}

// TestHandleSourceStatusBeeperSharesSingleJob covers the beeper N:1 fan-in:
// every beeper store source (one per beeper AccountID) is driven by the same
// singleton "beeper" scheduler job, so two beeper sources must both surface
// that one job's scheduled/running state.
func TestHandleSourceStatusBeeperSharesSingleJob(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.jobStatuses = []JobStatus{{
		Name:     BeeperJobName,
		Schedule: "*/30 * * * *",
	}}
	_, err := st.GetOrCreateSource("beeper", "beeper-account-1")
	require.NoError(err, "GetOrCreateSource beeper account 1")
	_, err = st.GetOrCreateSource("beeper", "beeper-account-2")
	require.NoError(err, "GetOrCreateSource beeper account 2")
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=beeper", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 2, "sources")

	for _, got := range resp.Sources {
		assert.True(got.Scheduled, "Scheduled for %s", got.Identifier)
		assert.Equal("*/30 * * * *", got.Schedule, "Schedule for %s", got.Identifier)
		assert.True(got.CanSync, "CanSync for %s", got.Identifier)
	}
}

func TestMailScheduleLabelStatusAndTrigger(t *testing.T) {
	for _, alias := range []bool{false, true} {
		t.Run(fmt.Sprintf("alias=%t", alias), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			mail, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "person@example.test")
			require.NoError(t, err)
			label := "Work"
			if alias {
				_, err = st.UpdateSourceSettingsContext(t.Context(), mail.ID, store.SourceSettingsUpdate{Alias: &label})
			} else {
				err = st.UpdateSourceDisplayNameContext(t.Context(), mail.ID, label)
				teams, createErr := st.GetOrCreateSourceContext(t.Context(), "teams", "team@example.test")
				require.NoError(t, createErr)
				require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), teams.ID, label))
			}
			require.NoError(t, err)
			sched := newMockScheduler()
			sched.scheduled[label] = true
			sched.statuses = []AccountStatus{{Email: label, Schedule: "0 2 * * *"}}
			var triggered string
			sched.triggerFn = func(email string, _ bool) error { triggered = email; return nil }
			srv := NewServer(config.NewDefaultConfig(), st, sched, testLogger())
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=gmail", nil))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var response SourceStatusResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			require.Len(t, response.Sources, 1)
			assert.True(t, response.Sources[0].CanSync)
			assert.Equal(t, "0 2 * * *", response.Sources[0].Schedule)
			w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/person@example.test?source_type=gmail")
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			assert.Equal(t, label, triggered)
			triggered = ""
			w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/person@example.test")
			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			assert.Equal(t, label, triggered)
			if !alias {
				triggered = ""
				w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/team@example.test?source_type=teams")
				require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
				assert.Equal(t, label, triggered)
			}
		})
	}
}

type countingScheduleStoreBackend interface {
	MessageStore
	SourceStatusStore
	scheduleSourceResolver
}

type countingScheduleStore struct {
	countingScheduleStoreBackend

	lookups int
}

func (s *countingScheduleStore) GetSourcesByIdentifierOrDisplayNameContext(ctx context.Context, label string) ([]*store.Source, error) {
	s.lookups++
	return s.countingScheduleStoreBackend.GetSourcesByIdentifierOrDisplayNameContext(ctx, label)
}

func TestMailScheduleLabelSelectsOnlyFirstSourceOfType(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "first@example.test")
	require.NoError(t, err)
	second, err := st.GetOrCreateSourceContext(t.Context(), "gmail", "second@example.test")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), first.ID, "Work"))
	require.NoError(t, st.UpdateSourceDisplayNameContext(t.Context(), second.ID, "Work"))
	sched := newMockScheduler()
	sched.scheduled["Work"] = true
	sched.statuses = []AccountStatus{{Email: "Work", Schedule: "0 2 * * *"}}
	countingStore := &countingScheduleStore{countingScheduleStoreBackend: st}
	srv := NewServer(config.NewDefaultConfig(), countingStore, sched, testLogger())
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=gmail", nil))
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, countingStore.lookups)
	var response SourceStatusResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Sources, 2)
	for _, source := range response.Sources {
		assert.Equal(t, source.ID == first.ID, source.CanSync)
	}
	w = servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/second@example.test?source_type=gmail")
	assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
}

// TestHandleTriggerSyncGenericSource is a regression test for a MEDIUM finding:
// sourceStatus reports CanSync=true for generic (non-account) sources, but the
// trigger endpoint only recognized account jobs, so "Sync Now" for a granola /
// gcal / synctech / circleback / beeper source returned 404. The caller now
// passes source_type explicitly, so the handler resolves the generic job name
// authoritatively (no store scan) and starts it asynchronously via StartJob.
func TestHandleTriggerSyncGenericSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{"granola:acct-1": true}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, nil, sched, testLogger())

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/acct-1?source_type=granola")

	require.Equal(http.StatusAccepted, resp.Code, resp.Body.String())
	assert.Equal([]string{"granola:acct-1"}, sched.startedJobs, "started generic job")
	assert.Empty(sched.triggeredJobs, "TriggerJob must not be used for the async trigger path")
}

// TestHandleTriggerSyncGenericDisposition proves the 202 body reports what the
// trigger did, and never says "started" when the job was already running.
func TestHandleTriggerSyncGenericDisposition(t *testing.T) {
	t.Parallel()
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{"granola:acct-1": true}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, nil, sched, testLogger())
	for _, disp := range []scheduler.JobDisposition{scheduler.JobStarted, scheduler.JobPending, scheduler.JobCoalesced} {
		t.Run(string(disp), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			sched.startJobFn = func(_ string, _ bool) (scheduler.JobDisposition, error) {
				return disp, nil
			}

			resp, request := httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:8080/api/v1/sync/acct-1?source_type=granola", nil)
			request.Header.Set("Origin", "http://localhost:8080")
			srv.Router().ServeHTTP(resp, request)

			require.Equal(http.StatusAccepted, resp.Code, resp.Body.String())
			var body TriggerSyncResponse
			require.NoError(json.Unmarshal(resp.Body.Bytes(), &body))
			assert.Equal(string(disp), body.Disposition)
			assert.Equal("accepted", body.Status)
			if disp == scheduler.JobStarted {
				assert.Contains(body.Message, "started")
			} else {
				assert.NotContains(body.Message, "started")
			}
			if disp == scheduler.JobCoalesced {
				assert.Contains(body.Message, "no additional run")
				assert.NotContains(body.Message, "running", "a queued initial run is not running yet")
			}
		})
	}
}

// TestHandleTriggerSyncBeeperSource confirms a beeper source (one of many under
// the singleton "beeper" job) starts that shared job.
func TestHandleTriggerSyncBeeperSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{BeeperJobName: true}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, nil, sched, testLogger())

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/beeper-account-1?source_type=beeper")

	require.Equal(http.StatusAccepted, resp.Code, resp.Body.String())
	assert.Equal([]string{BeeperJobName}, sched.startedJobs, "started beeper job")
}

// TestHandleTriggerSyncGenericSourceNotScheduled confirms a generic source
// whose job is not scheduled still returns 404 and starts nothing.
func TestHandleTriggerSyncGenericSourceNotScheduled(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	sched := newMockScheduler() // no scheduledJobs
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, nil, sched, testLogger())

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/acct-2?source_type=circleback")

	require.Equal(http.StatusNotFound, resp.Code, resp.Body.String())
	assert.Empty(sched.startedJobs, "no job started")
}

// TestHandleTriggerSyncGenericIdentifierCollidesWithScheduledAccount is a
// regression test for the wrong-scheduler-resolution bug: a granola source
// whose store identifier happens to equal a scheduled account email must
// still trigger the GRANOLA job via source_type dispatch, never the account
// scheduler's TriggerSync for that email.
func TestHandleTriggerSyncGenericIdentifierCollidesWithScheduledAccount(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const collidingIdentifier = "shared@example.com"
	sched := newMockScheduler()
	sched.scheduled[collidingIdentifier] = true // an account is also scheduled under this identifier
	sched.scheduledJobs = map[string]bool{"granola:" + collidingIdentifier: true}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, nil, sched, testLogger())

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+collidingIdentifier+"?source_type=granola")

	require.Equal(http.StatusAccepted, resp.Code, resp.Body.String())
	assert.Equal([]string{"granola:" + collidingIdentifier}, sched.startedJobs, "started the granola job")
	assert.Empty(sched.triggeredJobs, "must not touch the account scheduler's TriggerJob path")
}

// TestHandleSourceStatusGenericIdentifierCollidesWithScheduledAccount is the
// sourceStatus counterpart of the wrong-scheduler-resolution regression: a
// granola source whose identifier equals a scheduled account email must
// report the generic job's state, not the account scheduler's.
func TestHandleSourceStatusGenericIdentifierCollidesWithScheduledAccount(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const collidingIdentifier = "shared@example.com"
	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.scheduled[collidingIdentifier] = true
	sched.statuses = []AccountStatus{{
		Email:    collidingIdentifier,
		Schedule: "0 3 * * *",
		Running:  true,
	}}
	sched.jobStatuses = []JobStatus{{
		Name:     "granola:" + collidingIdentifier,
		Schedule: "*/15 * * * *",
		Running:  false,
	}}
	_, err := st.GetOrCreateSource(granola.SourceType, collidingIdentifier)
	require.NoError(err, "GetOrCreateSource granola")
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=granola", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Sources, 1, "sources")

	got := resp.Sources[0]
	assert.Equal("*/15 * * * *", got.Schedule, "must report the generic job's schedule")
	assert.True(got.CanSync, "generic job is scheduled and not running")
}

func TestMeetingImportIdentifierCollisionDoesNotEnableAccountSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const collidingIdentifier = "shared@example.com"

	st := testutil.NewTestStore(t)
	sched := newMockScheduler()
	sched.scheduled[collidingIdentifier] = true
	sched.statuses = []AccountStatus{{
		Email:    collidingIdentifier,
		Schedule: "0 3 * * *",
	}}
	_, err := st.GetOrCreateSource(meetingimport.SourceType, collidingIdentifier)
	require.NoError(err, "GetOrCreateSource meeting import")
	srv := NewServer(
		&config.Config{Server: config.ServerConfig{APIPort: 8080}},
		st,
		sched,
		testLogger(),
	)

	statusReq := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/api/v1/sources/status?source_type="+meetingimport.SourceType,
		nil,
	)
	statusResp := httptest.NewRecorder()
	srv.Router().ServeHTTP(statusResp, statusReq)

	require.Equal(http.StatusOK, statusResp.Code, statusResp.Body.String())
	var status SourceStatusResponse
	require.NoError(json.NewDecoder(statusResp.Body).Decode(&status), "decode response")
	require.Len(status.Sources, 1, "sources")
	assert.False(status.Sources[0].Scheduled, "meeting imports are not scheduler jobs")
	assert.False(status.Sources[0].CanSync, "meeting imports cannot be synced")
	assert.Equal("source_not_schedulable", status.Sources[0].SyncUnavailableReason)

	triggerResp := servePOSTTestRequest(
		t.Context(),
		srv,
		"/api/v1/sync/"+collidingIdentifier+"?source_type="+meetingimport.SourceType,
	)

	assert.Equal(http.StatusBadRequest, triggerResp.Code, triggerResp.Body.String())
	assert.Empty(sched.startedJobs, "must not start a generic job")
	assert.Empty(sched.triggeredJobs, "must not trigger the colliding account")
}

func TestAccountScheduledSourceTypesSupportStatusAndTrigger(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		sourceType string
		identifier string
	}{
		{"teams", "teams", "alice@example.com"},
		{"discord", "discord", "113456789012345678"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			sched := newMockScheduler()
			sched.scheduled[tc.identifier] = true
			sched.statuses = []AccountStatus{{
				Email:    tc.identifier,
				Schedule: "0 */6 * * *",
			}}
			var triggeredIdentifier string
			sched.triggerFn = func(identifier string, _ bool) error {
				triggeredIdentifier = identifier
				return nil
			}

			source, err := st.GetOrCreateSource(tc.sourceType, tc.identifier)
			require.NoError(err, "GetOrCreateSource")
			srv := NewServer(
				&config.Config{Server: config.ServerConfig{APIPort: 8080}},
				st,
				sched,
				testLogger(),
			)

			statusReq := httptest.NewRequestWithContext(
				t.Context(),
				http.MethodGet,
				"/api/v1/sources/status?source_type="+tc.sourceType,
				nil,
			)
			statusResp := httptest.NewRecorder()
			srv.Router().ServeHTTP(statusResp, statusReq)

			require.Equal(http.StatusOK, statusResp.Code, statusResp.Body.String())
			var status SourceStatusResponse
			require.NoError(json.NewDecoder(statusResp.Body).Decode(&status), "decode response")
			require.Len(status.Sources, 1, "sources")
			assert.Equal(source.ID, status.Sources[0].ID, "source ID")
			assert.True(status.Sources[0].Scheduled, "Scheduled")
			assert.Equal("0 */6 * * *", status.Sources[0].Schedule, "Schedule")
			assert.True(status.Sources[0].CanSync, "CanSync")
			assert.Empty(status.Sources[0].SyncUnavailableReason, "SyncUnavailableReason")

			triggerResp := servePOSTTestRequest(
				t.Context(),
				srv,
				"/api/v1/sync/"+tc.identifier+"?source_type="+tc.sourceType,
			)

			require.Equal(http.StatusAccepted, triggerResp.Code, triggerResp.Body.String())
			assert.Equal(tc.identifier, triggeredIdentifier, "triggered account identifier")
			assert.Empty(sched.startedJobs, "must not start a generic scheduler job")
		})
	}
}

// TestSchedulerJobNameForSource covers every generic-job source type plus an
// account-scheduler type (gmail), which must report ok=false since it's
// governed by the account scheduler, not a generic job.
func TestSchedulerJobNameForSource(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	cases := []struct {
		name       string
		sourceType string
		identifier string
		wantName   string
		wantOK     bool
	}{
		{"synctech-sms", synctechsms.SourceType, "+15551234567", "synctech-sms:+15551234567", true},
		{"gcal", gcal.SourceType, "alice@example.com/primary", "gcal:alice@example.com", true},
		{"gcal no calendar id", gcal.SourceType, "alice@example.com", "", false},
		{"granola", granola.SourceType, "acct-1", "granola:acct-1", true},
		{"omi", "omi", "omi-work", "omi:omi-work", true},
		{"circleback", circleback.SourceType, "acct-2", "circleback:acct-2", true},
		{"notion meetings", notionmeetings.SourceType, "acct-3", "notion-meetings:acct-3", true},
		{"muesli", muesli.SourceType, "mac", "muesli:mac", true},
		{"bland", bland.SourceType, "work", "bland:work", true},
		{"plaud", "plaud", "work", "plaud:work", true},
		{"pocket", "pocket", "personal", "pocket:personal", true},
		{"twenty", "twenty", "work", "twenty:work", true},
		{"beeper", "beeper", "beeper-account-1", "beeper", true},
		{"matrix", "matrix", "@archive:example.org", "matrix", true},
		{"telegram sync", "telegram_sync", "user123", "telegram-sync", true},
		{"github", "github", "123", "github", true},
		{"parcel", "parcel", "user@example.test", "parcel", true},
		{"telegram export", "telegram", "user123", "", false},
		{"slack", "slack", "T01:U01", "slack", true},
		{"account scheduler type", "gmail", "alice@example.com", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotName, gotOK := SchedulerJobNameForSource(tc.sourceType, tc.identifier)
			assert.Equal(tc.wantOK, gotOK, "ok")
			assert.Equal(tc.wantName, gotName, "name")
		})
	}
}

func TestMessageRawVersions(t *testing.T) {
	t.Parallel()
	f := newCLIOriginalFixture(t)
	paths := []string{fmt.Sprintf("/api/v1/messages/%d", f.withRaw), "/api/v1/cli/message?id=provider-original"}
	read := func(path string) map[string]json.RawMessage {
		t.Helper()
		w := f.get(t, path)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var resp map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
		return resp
	}
	for _, path := range paths {
		assert.NotContains(t, read(path), "raw_versions")
	}
	require.NoError(t, f.st.UpsertMessageRaw(f.withRaw, []byte("Subject: Edited\r\n\r\nCurrent body")))
	for _, path := range paths {
		var versions []map[string]string
		require.NoError(t, json.Unmarshal(read(path)["raw_versions"], &versions))
		require.Len(t, versions, 1)
		assert.Len(t, versions[0], 2)
		assert.Equal(t, "mime", versions[0]["raw_format"])
		_, err := time.Parse(time.RFC3339, versions[0]["replaced_at"])
		assert.NoError(t, err)
	}
}

func TestHandleGetMessage(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv, mock := newTestServerWithMockStore(t)
	mock.messages[0].ReplyToMessageID = new(int64(41))
	mock.messages[0].RelatedMessageID = new(int64(43))
	mock.messages[0].ConversationTitle = "Team chat"
	mock.messages[0].RawVersions = []store.MessageRawVersion{{RawFormat: "mime", ReplacedAt: time.Unix(42, 0).UTC()}}
	mock.messages[0].HiddenTextPresent = true

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status")

	var resp MessageDetail
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal(int64(1), resp.ID, "id")
	assert.Equal(new(int64(41)), resp.ReplyToMessageID)
	assert.Equal(new(int64(43)), resp.RelatedMessageID)
	assert.Equal("Test Subject", resp.Subject, "subject")
	assert.Equal("Team chat", resp.ConversationTitle, "conversation title")
	assert.Equal(mock.messages[0].RawVersions, resp.RawVersions)
	assert.Equal("This is the full message body text.", resp.Body, "body")
	assert.True(resp.HiddenTextPresent)
}

func TestHandleGetMessageNotFound(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/99999", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "status")
}

func TestHandleGetMessageInvalidID(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/invalid", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status")
}

func TestHandleGetMessage_EngineBodyHTMLAndRelatedID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			42: {
				ID:               42,
				ReplyToMessageID: new(int64(41)), IsEdited: true, Reactions: []store.MessageReaction{{Type: "emoji", Value: "👍"}},
				RelatedMessageID:  new(int64(43)),
				SourceMessageID:   "source-42",
				Subject:           "HTML Email",
				IsFromMe:          true,
				From:              []query.Address{{Email: "sender@example.com", Name: "Sender"}},
				To:                []query.Address{{Email: "rcpt@example.com"}},
				SentAt:            time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC),
				Labels:            []string{"INBOX"},
				BodyText:          "plain fallback",
				BodyHTML:          "<p>Hello</p>",
				HiddenTextPresent: true,
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/42", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode")
	assert.Equal("plain fallback", resp["body"], "body")
	assert.Equal("<p>Hello</p>", resp["body_html"], "body_html")
	assert.Equal(true, resp["hidden_text_present"])
	assert.Equal("source-42", resp["source_message_id"], "source_message_id")
	assert.Equal("HTML Email", resp["subject"], "subject")
	assert.Equal("Sender <sender@example.com>", resp["from"], "from")
	assert.Equal(true, resp["is_from_me"], "is_from_me")
	assert.InDelta(41, resp["reply_to_message_id"], 0)
	assert.Equal(true, resp["is_edited"])
	assert.Equal([]any{map[string]any{"type": "emoji", "value": "👍"}}, resp["reactions"])
	assert.InDelta(43, resp["related_message_id"], 0)
	assert.NotContains(resp, "deleted_at", "deleted_at should be omitted for live message")
}

// TestHandleGetMessage_EngineDeletedAt verifies the engine path surfaces
// deleted_at in the response when the underlying message has a
// deleted_from_source_at timestamp.
func TestHandleGetMessage_EngineDeletedAt(t *testing.T) {
	t.Parallel()
	deletedAt := time.Date(2024, 7, 1, 9, 30, 0, 0, time.UTC)
	engine := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			42: {
				ID:        42,
				Subject:   "Deleted",
				From:      []query.Address{{Email: "sender@example.com"}},
				SentAt:    time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC),
				DeletedAt: &deletedAt,
				BodyText:  "hello",
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/42", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode")
	want := deletedAt.Format(time.RFC3339)
	assert.Equal(t, want, resp["deleted_at"], "deleted_at")
}

func TestHandleSearchMissingQuery(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status")
}

func TestHandleSearch(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=Test", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "status")

	var resp SearchResult
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal(t, "Test", resp.Query, "query")
}

// TestHandleSearchListIDUsesStructuredStoreQuery catches list-only HTTP
// searches being routed through the raw full-text path instead of the Store
// predicate that owns List-Id matching.
func TestHandleSearchListIDUsesStructuredStoreQuery(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "list-search@example.test")
	require.NoError(err, "create source")
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "list-search-thread", "List search")
	require.NoError(err, "create conversation")
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID:        source.ID,
		SourceMessageID: "list-search-message",
		ConversationID:  conversationID,
		MessageType:     store.MessageTypeEmail,
		ListID:          sql.NullString{String: "<alerts.example.test>", Valid: true},
	})
	require.NoError(err, "create list message")

	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q="+url.QueryEscape("list:alerts.example.test"), nil)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	require.Equal(http.StatusOK, response.Code, "status: %s", response.Body.String())
	var body SearchResult
	require.NoError(json.NewDecoder(response.Body).Decode(&body), "decode response")
	require.Equal(int64(1), body.Total, "total")
	require.Len(body.Messages, 1, "messages")
	assert.Equal(t, messageID, body.Messages[0].ID, "List-Id result")
}

func TestHandleSearchInvalidOperatorValueReturns400(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		query     string
		wantValue string
	}{
		{"bad_date", "test before:2025-13-45", "2025-13-45"},
		{"bad_size", "larger:5X", "5X"},
		{"bad_age", "older_than:99q", "99q"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			srv, st := newTestServerWithMockStore(t)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search?q="+url.QueryEscape(tc.query), nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
			assert.Equal(int32(0), st.searchMessagesCalls.Load(), "SearchMessages must not run")
			assert.Equal(int32(0), st.searchMessagesQueryCalls.Load(), "SearchMessagesQuery must not run")

			var resp ErrorResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error body")
			assert.Equal("invalid_query", resp.Error, "error code")
			assert.Contains(resp.Message, tc.wantValue, "message names bad value")
		})
	}
}

func TestHandleSearchPlainTextAccountScopeUsesStructuredSearch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newTestServerWithMockStore(t)
	st.sourcesByLookup = map[string][]*store.Source{
		"alice@example.com": {
			{ID: 77, SourceType: "gmail", Identifier: "alice@example.com"},
		},
	}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=lunch&account=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(int32(0), st.searchMessagesCalls.Load(), "SearchMessages calls")
	assert.Equal(int32(1), st.searchMessagesQueryCalls.Load(), "SearchMessagesQuery calls")
	require.NotNil(st.searchMessagesQueryLast, "structured query")
	assert.Equal([]int64{77}, st.searchMessagesQueryLast.AccountIDs, "AccountIDs")
}

func TestHandleSearchAccountLookupErrorReturnsInternal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newTestServerWithMockStore(t)
	st.sourcesByLookupErr = errors.New("source index unavailable")

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=lunch&account=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusInternalServerError, w.Code, "status: %s", w.Body.String())

	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error response")
	assert.Equal("internal_error", resp.Error, "error code")
	assert.Equal("Failed to resolve CLI scope", resp.Message, "error message")
}

func TestHandleTriggerSyncManualAttributionAcrossAuthModes(t *testing.T) {
	t.Parallel()
	assert, require := assert.New(t), require.New(t)
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080, APIKey: testSessionAPIKey},
		Accounts: []config.AccountSchedule{
			{Email: "test@example.com", Schedule: "0 2 * * *", Enabled: true},
		},
	}

	sched := newMockScheduler()
	sched.scheduled["test@example.com"] = true
	sched.scheduledJobs = map[string]bool{"granola:test@example.com": true}
	var reserved bool
	sched.triggerFn = func(email string, manual bool) error {
		assert.Equal("test@example.com", email)
		reserved = manual
		return nil
	}
	sched.startJobFn = func(name string, manual bool) (scheduler.JobDisposition, error) {
		assert.Equal("granola:test@example.com", name)
		reserved = manual
		return scheduler.JobStarted, nil
	}

	srv := NewServer(cfg, nil, sched, testLogger())

	browser := loginSavedViewSession(t, srv)
	for _, test := range []struct {
		mode    AuthMode
		headers http.Header
	}{
		{AuthModeSession, browser.mutationHeaders()},
		{AuthModeAPIKey, http.Header{"X-Api-Key": {testSessionAPIKey}}},
		{AuthModeLoopback, http.Header{}},
	} {
		if test.mode == AuthModeLoopback {
			cfg.Server.APIKey = ""
		}
		for _, sourceType := range []string{"gmail", "granola"} {
			reserved = test.mode == AuthModeAPIKey
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:8080/api/v1/sync/test@example.com?source_type="+sourceType, nil)
			req.Header = test.headers
			req.Header.Set("Origin", "http://localhost:8080")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(http.StatusAccepted, w.Code, w.Body.String())
			assert.Equal(test.mode != AuthModeAPIKey, reserved, "%s/%s", test.mode, sourceType)
		}
	}
}

func TestHandleTriggerSyncNotFound(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}

	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sync/unknown@gmail.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "status")
}

func TestHandleTriggerSyncConflict(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}

	sched := newMockScheduler()
	sched.scheduled["test@gmail.com"] = true
	sched.triggerFn = func(email string, _ bool) error {
		return errors.New("sync already running for test@gmail.com")
	}

	srv := NewServer(cfg, nil, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sync/test@gmail.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusConflict, w.Code, "status")
}

func TestErrorResponseShape(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	// Test with invalid ID to get a 400 error
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/invalid", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	var resp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode error response")

	assert.NotEmpty(t, resp.Error, "expected error code in response")
	assert.NotEmpty(t, resp.Message, "expected error message in response")
}

func TestMessageSummaryNilSlices(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{
		messages: []APIMessage{
			{
				ID:      1,
				Subject: "No recipients",
				To:      nil,
				Labels:  nil,
			},
		},
		total: 1,
	}

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, store, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	// Verify nil slices become empty arrays, not null
	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	messages, ok := resp["messages"].([]any)
	require.True(ok, "messages is []any")
	msg, ok := messages[0].(map[string]any)
	require.True(ok, "message is map[string]any")

	// "to" should be an empty array, not null
	to, ok := msg["to"].([]any)
	require.True(ok, "expected 'to' to be an array, got %T", msg["to"])
	assert.Empty(to, "expected empty 'to' array")

	labels, ok := msg["labels"].([]any)
	require.True(ok, "expected 'labels' to be an array, got %T", msg["labels"])
	assert.Empty(labels, "expected empty 'labels' array")
}

func TestQueryMessageSummaryPreservesSourceIDAndZeroAttachmentCount(t *testing.T) {
	t.Parallel()
	summary := toMessageSummaryFromQuery(query.MessageSummary{ID: 1, SourceID: 42})

	assert.Equal(t, int64(42), summary.SourceID)
	assert.Equal(t, new(0), summary.AttachmentCount)
}

func TestMessageSummaryCcBccInResponse(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, ms := newTestServerWithMockStore(t)
	ms.messages[0].Cc = []string{"cc1@example.com", "cc2@example.com"}
	ms.messages[0].Bcc = []string{"bcc@example.com"}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status")

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")

	msgs, ok := resp["messages"].([]any)
	require.True(ok, "messages is []any")
	msg, ok := msgs[0].(map[string]any)
	require.True(ok, "message is map[string]any")

	ccRaw, ok := msg["cc"].([]any)
	require.True(ok, "expected 'cc' array, got %T", msg["cc"])
	var gotCc []string
	for _, v := range ccRaw {
		s, ok := v.(string)
		require.True(ok, "cc element is string, got %T", v)
		gotCc = append(gotCc, s)
	}
	slices.Sort(gotCc)
	wantCc := []string{"cc1@example.com", "cc2@example.com"}
	assert.Equal(wantCc, gotCc, "cc")

	bcc, ok := msg["bcc"].([]any)
	require.True(ok, "expected 'bcc' array, got %T", msg["bcc"])
	require.Len(bcc, 1, "bcc")
	assert.Equal("bcc@example.com", bcc[0], "bcc[0]")
}

func TestMessageSummaryCcBccOmittedWhenEmpty(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	// Parse raw JSON to check field presence
	var raw map[string]json.RawMessage
	require.NoError(json.Unmarshal(w.Body.Bytes(), &raw), "decode")

	var messages []json.RawMessage
	require.NoError(json.Unmarshal(raw["messages"], &messages), "decode messages")

	var msg map[string]json.RawMessage
	require.NoError(json.Unmarshal(messages[0], &msg), "decode message")

	assert.NotContains(msg, "cc", "expected 'cc' to be omitted from JSON when empty")
	assert.NotContains(msg, "bcc", "expected 'bcc' to be omitted from JSON when empty")
}

func TestGetMessageCcBccInResponse(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, ms := newTestServerWithMockStore(t)
	ms.messages[0].Cc = []string{"cc@example.com"}
	ms.messages[0].Bcc = []string{"bcc@example.com"}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status")

	var resp MessageDetail
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")

	require.Len(resp.Cc, 1, "cc")
	assert.Equal("cc@example.com", resp.Cc[0], "cc[0]")
	require.Len(resp.Bcc, 1, "bcc")
	assert.Equal("bcc@example.com", resp.Bcc[0], "bcc[0]")
}

func TestGetMessageIncludesAttachmentID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, ms := newTestServerWithMockStore(t)
	ms.messages[0].HasAttachments = true
	ms.messages[0].Attachments = []APIAttachment{{
		ID:          77,
		Filename:    "report.pdf",
		MimeType:    "application/pdf",
		Size:        1234,
		ContentHash: "hash-77",
		URL:         "/api/v1/attachments/77",
	}}

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status")

	var resp MessageDetail
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")

	require.Len(resp.Attachments, 1, "attachments")
	assert.Equal(int64(77), resp.Attachments[0].ID, "attachment id")
}

func TestHandleUploadToken(t *testing.T) {
	t.Parallel()
	// Create temp directory for tokens
	tmpDir := t.TempDir()

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Data:   config.DataConfig{DataDir: tmpDir},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	tokenJSON := `{
		"access_token": "ya29.test",
		"token_type": "Bearer",
		"refresh_token": "1//test-refresh-token",
		"expiry": "2024-12-31T23:59:59Z"
	}`

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/token/test@gmail.com", strings.NewReader(tokenJSON))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusCreated, w.Code, "status (body: %s)", w.Body.String())

	// Verify token file was created
	tokenPath := filepath.Join(tmpDir, "tokens", "test@gmail.com.json")
	_, statErr := os.Stat(tokenPath)
	assert.False(t, os.IsNotExist(statErr), "token file was not created at %s", tokenPath)
}

func TestHandleUploadToken_PreservesClientID(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	tmpDir := t.TempDir()

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Data:   config.DataConfig{DataDir: tmpDir},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	tokenJSON := `{
		"access_token": "ya29.test",
		"token_type": "Bearer",
		"refresh_token": "1//test-refresh-token",
		"client_id": "myapp.apps.googleusercontent.com"
	}`

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/token/test@gmail.com", strings.NewReader(tokenJSON))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusCreated, w.Code, "status (body: %s)", w.Body.String())

	// Read back the saved token and verify client_id was preserved
	tokenPath := filepath.Join(tmpDir, "tokens", "test@gmail.com.json")
	data, err := os.ReadFile(tokenPath)
	require.NoError(err, "read token file")

	var saved struct {
		ClientID string `json:"client_id"`
	}
	require.NoError(json.Unmarshal(data, &saved), "unmarshal saved token")
	assert.Equal(t, "myapp.apps.googleusercontent.com", saved.ClientID, "client_id")
}

func TestHandleUploadTokenInvalidJSON(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Data:   config.DataConfig{DataDir: tmpDir},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/token/test@gmail.com", strings.NewReader("not valid json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusBadRequest, w.Code, "status")

	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode error response")
	assert.Equal("invalid_json", resp.Error, "error")
}

func TestHandleUploadTokenMissingRefreshToken(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Data:   config.DataConfig{DataDir: tmpDir},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	// Token without refresh_token
	tokenJSON := `{
		"access_token": "ya29.test",
		"token_type": "Bearer"
	}`

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/token/test@gmail.com", strings.NewReader(tokenJSON))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusBadRequest, w.Code, "status")

	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode error response")
	assert.Equal("invalid_token", resp.Error, "error")
}

func TestHandleUploadTokenInvalidEmail(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	tokenJSON := `{"refresh_token": "test"}`

	tests := []struct {
		name  string
		email string
	}{
		{"no at sign", "testgmail.com"},
		{"no domain", "test@"},
		{"no dot", "test@gmailcom"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/auth/token/"+tc.email, strings.NewReader(tokenJSON))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			srv.Router().ServeHTTP(w, req)

			assert.Equal(t, http.StatusBadRequest, w.Code, "status for email %q", tc.email)
		})
	}
}

func TestHandleAddAccountPreservesSavedMailClients(t *testing.T) {
	srv, path := newSettingsTestServer(t, "")
	snapshot, cfg, err := srv.readPersistedSettings()
	require.NoError(t, err)
	_, err = config.EditConfigFilePrivate(path, snapshot.ETag, []config.Edit{{Key: "oauth.client_secrets", Value: filepath.Join(cfg.TokensDir(), "google_client_secret.json")}, {Key: "microsoft.client_id", Value: "00000000-0000-0000-0000-000000000001"}})
	require.NoError(t, err)
	response := performSettingsRequest(t, srv, http.MethodPost, "/api/v1/accounts", []byte(`{"email":"reader@example.com"}`), "", "")
	require.Equal(t, http.StatusCreated, response.Code, response.Body.String())
	saved, err := config.Load(path, "")
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(cfg.TokensDir(), "google_client_secret.json"), saved.OAuth.ClientSecrets)
	assert.Equal(t, "00000000-0000-0000-0000-000000000001", saved.Microsoft.ClientID)
}

func TestHandleAddAccount(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()

	cfg := &config.Config{
		Server:  config.ServerConfig{APIPort: 8080},
		HomeDir: tmpDir,
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	// An IMAP account's identifier is its server URL, and its host may have no dot.
	body := `{"email": "imaps://alice@mailhost:993"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusCreated, w.Code, "status (body: %s)", w.Body.String())
	require.Len(cfg.Accounts, 1, "expected 1 account")
	assert.Equal([]string{"imaps://alice@mailhost:993"}, sched.addedAccts, "scheduler.AddAccount accounts")
	var saved struct {
		Accounts []config.AccountSchedule `toml:"accounts"`
	}
	_, err := toml.DecodeFile(filepath.Join(tmpDir, "config.toml"), &saved)
	require.NoError(err)
	assert.Equal([]config.AccountSchedule{{Email: "imaps://alice@mailhost:993", Schedule: "0 2 * * *", Enabled: true}}, saved.Accounts)
}

func TestHandleAddAccountReportsRefusedSave(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	tmpDir := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(tmpDir, "config.toml"),
		[]byte("[integrations.kata]\nendpoint = '://invalid'\n"), 0o600))
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}, HomeDir: tmpDir}
	srv := NewServer(cfg, nil, newMockScheduler(), testLogger())

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(`{"email": "new@gmail.com"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusInternalServerError, w.Code, w.Body.String())
	require.Contains(w.Body.String(), "refusing to save config")
	require.Contains(w.Body.String(), "[integrations.kata]")
	require.Empty(cfg.Accounts)
}

func TestHandleAddAccountDuplicate(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		HomeDir: t.TempDir(),
		Server:  config.ServerConfig{APIPort: 8080},
		Accounts: []config.AccountSchedule{
			{Email: "existing@example.test", Schedule: "0 2 * * *", Enabled: true},
		},
	}
	require.NoError(t, os.WriteFile(filepath.Join(cfg.HomeDir, "config.toml"), []byte("[[accounts]]\nemail = \"existing@example.test\"\nschedule = \"0 2 * * *\"\nenabled = true\n"), 0600))
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	body := `{"email": "existing@example.test"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "status")

	var resp map[string]string
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal(t, "exists", resp["status"], "status")
}

func TestHandleAddAccountSchedulesEntryWithoutSchedule(t *testing.T) {
	t.Parallel()
	tmpDir := t.TempDir()
	cfg := &config.Config{
		Server:   config.ServerConfig{APIPort: 8080},
		HomeDir:  tmpDir,
		Accounts: []config.AccountSchedule{{Email: "filtered@example.com", GmailSkipSpamTrash: true}},
	}
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "config.toml"), []byte("[[accounts]]\nemail = \"filtered@example.com\"\ngmail_skip_spam_trash = true\n"), 0600))
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	body := `{"email": "filtered@example.com", "schedule": "0 3 * * *"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, []string{"filtered@example.com"}, sched.addedAccts)
	var saved struct {
		Accounts []config.AccountSchedule `toml:"accounts"`
	}
	_, err := toml.DecodeFile(filepath.Join(tmpDir, "config.toml"), &saved)
	require.NoError(t, err)
	assert.Equal(t, []config.AccountSchedule{
		{Email: "filtered@example.com", Schedule: "0 3 * * *", Enabled: true, GmailSkipSpamTrash: true},
	}, saved.Accounts)
}

func TestHandleAddAccountInvalidCron(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	body := `{"email": "new@gmail.com", "schedule": "not a cron"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())

	var resp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal(t, "invalid_schedule", resp.Error, "error")
}

func TestHandleAddAccountInvalidEmail(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServer(cfg, nil, sched, testLogger())

	tests := []struct {
		name string
		body string
		code int
	}{
		{"empty email", `{"email": ""}`, http.StatusBadRequest},
		{"no at sign", `{"email": "nope"}`, http.StatusBadRequest},
		{"no dot", `{"email": "nope@nope"}`, http.StatusBadRequest},
		{"IMAP without username", `{"email": "imaps://mailhost"}`, http.StatusBadRequest},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/accounts", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			assert.Equal(t, tt.code, w.Code, "status")
		})
	}
}

// newTestServerWithEngine creates a test server with both mock store and mock engine.
func newTestServerWithEngine(t *testing.T, engine query.Engine) *Server {
	t.Helper()

	store := &mockStore{
		stats: &StoreStats{
			MessageCount:    10,
			ThreadCount:     5,
			SourceCount:     1,
			LabelCount:      3,
			AttachmentCount: 2,
			DatabaseSize:    1024,
		},
		messages: []APIMessage{
			{
				ID:             1,
				Subject:        "Test Subject",
				From:           "sender@example.com",
				To:             []string{"recipient@example.com"},
				SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				Snippet:        "This is a test message snippet",
				Labels:         []string{"INBOX"},
				HasAttachments: false,
				SizeEstimate:   1024,
				Body:           "This is the full message body text.",
			},
		},
		total: 1,
	}

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()

	srv := NewServerWithOptions(ServerOptions{
		Config:    cfg,
		Store:     store,
		Engine:    engine,
		Scheduler: sched,
		Logger:    testLogger(),
	})
	return srv
}

func TestHandleAggregates(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateRows: []query.AggregateRow{
			{Key: "alice@example.com", Count: 100, TotalSize: 50000, AttachmentSize: 10000, AttachmentCount: 5},
			{Key: "bob@example.com", Count: 50, TotalSize: 25000, AttachmentSize: 5000, AttachmentCount: 2},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp AggregateResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal("senders", resp.ViewType, "view_type")
	require.Len(resp.Rows, 2, "rows count")
	assert.Equal("alice@example.com", resp.Rows[0].Key, "first row key")
}

// TestHandleAggregatesListsView catches API parsing or response conversion
// that rejects the Lists view or reports it as another aggregate dimension.
func TestHandleAggregatesListsView(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, &querytest.MockEngine{})
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=lists", nil))

	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var resp AggregateResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, "lists", resp.ViewType)
}

func TestHandleAggregatesCacheUnavailable(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateFunc: func(_ context.Context, viewType query.ViewType, _ query.AggregateOptions) ([]query.AggregateRow, error) {
			assert.Equal(query.ViewSenders, viewType)
			return nil, fmt.Errorf("aggregate: %w", cachepub.ErrCacheUnavailable)
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil))

	assert.Equal(http.StatusServiceUnavailable, w.Code, "body: %s", w.Body.String())
	var resp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal("analytical_cache_unavailable", resp.Error)
	assert.Equal("The committed analytical cache is unavailable", resp.Message)
}

func TestHandleAggregatesNoEngine(t *testing.T) {
	t.Parallel()
	// Server without engine
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServerWithOptions(ServerOptions{
		Config:    cfg,
		Store:     nil,
		Engine:    nil,
		Scheduler: sched,
		Logger:    testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?view_type=senders", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "status")
}

func TestHandleAggregatesInvalidViewType(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, &querytest.MockEngine{})
	for _, path := range []string{
		"/api/v1/aggregates?view_type=invalid",
		"/api/v1/aggregates/sub?view_type=invalid",
		"/api/v1/search/fast?q=test&view_type=invalid",
	} {
		t.Run(path, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

			assert.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
			assert.Contains(t, w.Body.String(), "lists",
				"validation must advertise every supported aggregate view")
		})
	}
}

func TestHandleSubAggregates(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		AggregateRows: []query.AggregateRow{
			{Key: "INBOX", Count: 80, TotalSize: 40000},
			{Key: "SENT", Count: 20, TotalSize: 10000},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates/sub?view_type=labels&sender=alice@example.com", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp AggregateResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal("labels", resp.ViewType, "view_type")
	assert.Len(resp.Rows, 2, "rows count")
}

func TestHandleFilteredMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		ListMessagesFunc: func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
			gotFilter = filter
			return []query.MessageSummary{{
				ID:             1,
				Subject:        "Test Email",
				MessageType:    "sms",
				FromEmail:      "alice@example.com",
				SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				Labels:         []string{"INBOX"},
				HasAttachments: false,
				SizeEstimate:   1024,
			}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/filter?sender=alice@example.com&message_type=sms&list_id=%3Cdev_1%40example.test%3E&limit=100", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	messages, ok := resp["messages"].([]any)
	require.True(ok, "expected messages array in response")
	assert.Len(messages, 1, "messages count")
	require.Equal("sms", gotFilter.MessageType, "message_type filter")
	require.Equal("<dev_1@example.test>", gotFilter.ListID, "list_id filter")
	msg, ok := messages[0].(map[string]any)
	require.True(ok, "message row = %#v, want object", messages[0])
	require.Equal("sms", msg["message_type"], "response message_type")
}

func TestHandleGmailIDsByFilterUsesQueryEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			gotFilter = filter
			return []query.DeletionTarget{
				{MessageID: 1, SourceID: 1, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-1"},
				{MessageID: 2, SourceID: 1, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-2"},
			}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/gmail-ids?sender=alice@example.com&message_type=email&list_id=%3Cdev_1%40example.test%3E", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("alice@example.com", gotFilter.Sender, "sender filter")
	assert.Equal("email", gotFilter.MessageType, "message type filter")
	assert.Equal("<dev_1@example.test>", gotFilter.ListID, "list_id filter")

	var resp struct {
		GmailIDs []string `json:"gmail_ids"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal([]string{"gm-1", "gm-2"}, resp.GmailIDs, "gmail_ids")
}

func TestHandleGmailIDsByFilterResolvesSearchAndFilterTogether(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	var calls int
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchFunc: func(_ context.Context, parsed *search.Query, filter query.MessageFilter, mode query.DeletionSearchMode) ([]query.DeletionTarget, error) {
			calls++
			assertions.Equal([]string{"invoice"}, parsed.TextTerms)
			assertions.Equal("alice@example.com", filter.Sender)
			assertions.Equal(query.DeletionSearchDeep, mode)
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 1, SourceType: "gmail",
				SourceIdentifier: "user@example.com", SourceMessageID: "gm-1",
			}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	srv.ftsIndexComplete.Store(true)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/gmail-ids?sender=alice@example.com&q=invoice&search_mode=deep", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp GmailIDsResponse
	requirements.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assertions.Equal(1, calls)
	assertions.Equal([]string{"gm-1"}, resp.GmailIDs)
	assertions.Equal("invoice", resp.SearchQuery)
	assertions.Equal("deep", resp.SearchMode)
}

func TestHandleGmailIDsByFilterUsesBoundedSearchResolver(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var calls int
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchBoundedFunc: func(_ context.Context, _ *search.Query, _ query.MessageFilter, _ query.DeletionSearchMode, maxResults int) ([]query.DeletionTarget, int, error) {
			calls++
			assertions.Equal(query.MaxDeletionTargetSearchResults, maxResults)
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 7, SourceType: "gmail",
				SourceIdentifier: "reader@example.test", SourceMessageID: "gmail-one",
			}}, 2, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/messages/gmail-ids?sender=alice@example.test&q=bodyneedle&search_mode=fast&max_results=100001", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp GmailIDsResponse
	requirements.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assertions.Equal(new(int64(2)), resp.MatchedCount)
	assertions.Equal(1, calls)
}

func TestHandleGmailIDsByFilterRejectsInvalidMaxResults(t *testing.T) {
	for _, tc := range []struct {
		name, parameters string
	}{
		{"empty", "q=subject:newsletter&search_mode=fast&max_results="},
		{"zero", "q=subject:newsletter&search_mode=fast&max_results=0"},
		{"over limit", "q=subject:newsletter&search_mode=fast&max_results=100002"},
		{"aggregate", "q=subject:newsletter&search_mode=aggregate&max_results=10"},
		{"without query", "max_results=10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			calls := 0
			engine := &querytest.MockEngine{
				GetDeletionTargetsBySearchBoundedFunc: func(context.Context, *search.Query, query.MessageFilter, query.DeletionSearchMode, int) ([]query.DeletionTarget, int, error) {
					calls++
					return nil, 0, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/gmail-ids?"+tc.parameters, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(http.StatusBadRequest, w.Code)
			var resp struct {
				Error string `json:"error"`
			}
			require.NoError(json.NewDecoder(w.Body).Decode(&resp))
			assert.Equal("invalid_max_results", resp.Error)
			assert.Zero(calls)
		})
	}
}

func TestHandleGmailIDsByFilterResolvesDisplayedAggregateSearch(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &querytest.MockEngine{
		GetDeletionTargetsByAggregateSearchFunc: func(
			_ context.Context, raw string, filter query.MessageFilter, view query.ViewType, key string,
		) ([]query.DeletionTarget, error) {
			assertions.Equal("invoice", raw)
			assertions.Equal("alice@example.com", filter.Sender)
			assertions.Equal(query.ViewSenders, view)
			assertions.Equal("alice@example.com", key)
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 1, SourceType: "gmail",
				SourceIdentifier: "user@example.com", SourceMessageID: "gm-1",
			}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	srv.ftsIndexComplete.Store(true)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/messages/gmail-ids?sender=alice@example.com&q=invoice&search_mode=aggregate&view_type=senders&aggregate_key=alice@example.com", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp GmailIDsResponse
	requirements.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assertions.Equal([]string{"gm-1"}, resp.GmailIDs)
	assertions.Equal("aggregate", resp.SearchMode)
}

func TestHandleGetAttachmentUsesQueryEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		Attachments: map[int64]*query.AttachmentInfo{
			42: {
				ID:          42,
				Filename:    "report.pdf",
				MimeType:    "application/pdf",
				Size:        12345,
				ContentHash: "hash-42",
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/42", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp AttachmentInfo
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal(int64(42), resp.ID, "id")
	assert.Equal("report.pdf", resp.Filename, "filename")
	assert.Equal("application/pdf", resp.MimeType, "mime_type")
	assert.Equal(int64(12345), resp.Size, "size")
	assert.Equal("hash-42", resp.ContentHash, "content_hash")
}

func TestHandleSearchByDomainsUsesQueryEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var gotDomains []string
	var gotAfter, gotBefore *time.Time
	var gotLimit, gotOffset int
	engine := &querytest.MockEngine{
		SearchByDomainsFunc: func(_ context.Context, domains []string, after, before *time.Time, limit, offset int, _ []int64) (query.DomainSearchResult, error) {
			gotDomains = domains
			gotAfter = after
			gotBefore = before
			gotLimit = limit
			gotOffset = offset
			return query.DomainSearchResult{
				Messages: []query.MessageSummary{
					{
						ID:        1,
						Subject:   "First",
						FromEmail: "alice@example.com",
						SentAt:    time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
					},
				},
				HasMore: true,
			}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(
		t.Context(),
		http.MethodGet,
		"/api/v1/search/domains?domains=example.com,%20test.org&after=2024-01-01&before=2024-02-01&limit=1&offset=3",
		nil,
	)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal([]string{"example.com", "test.org"}, gotDomains, "domains")
	require.NotNil(gotAfter, "after")
	assert.Equal("2024-01-01", gotAfter.Format("2006-01-02"), "after")
	require.NotNil(gotBefore, "before")
	assert.Equal("2024-02-01", gotBefore.Format("2006-01-02"), "before")
	assert.Equal(1, gotLimit, "the engine probes for more, so the handler asks for the page size")
	assert.Equal(3, gotOffset, "offset")

	var resp FilteredMessagesResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal(1, resp.Count, "count")
	assert.True(resp.HasMore, "has_more")
	assert.Equal(3, resp.Offset, "offset")
	assert.Equal(1, resp.Limit, "limit")
	require.Len(resp.Messages, 1, "messages")
	assert.Equal(int64(1), resp.Messages[0].ID, "message id")
}

func TestHandleFilteredMessagesIncludesDeletedAt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	deletedAt := time.Date(2026, 3, 18, 15, 0, 0, 0, time.UTC)
	engine := &querytest.MockEngine{
		ListResults: []query.MessageSummary{
			{
				ID:        1,
				Subject:   "Deleted Email",
				FromEmail: "alice@example.com",
				SentAt:    time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				DeletedAt: &deletedAt,
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/filter?limit=100", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	messages, ok := resp["messages"].([]any)
	require.True(ok, "messages = %#v, want array", resp["messages"])
	require.Len(messages, 1, "messages count")

	message, ok := messages[0].(map[string]any)
	require.True(ok, "message = %#v, want object", messages[0])

	require.Equal(deletedAt.Format(time.RFC3339), message["deleted_at"], "deleted_at")
}

func TestHandleFilteredMessagesFormatsPhoneBackedSMSParticipants(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	engine := &querytest.MockEngine{
		ListResults: []query.MessageSummary{
			{
				ID:          1,
				Subject:     "",
				MessageType: "sms",
				FromName:    "SMS Sender",
				FromPhone:   "+15551234567",
				To:          []query.Address{{Email: "+15557654321", Name: "Me"}},
				SentAt:      time.Date(2024, 4, 1, 8, 0, 0, 0, time.UTC),
				Snippet:     "known sms snippet",
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/filter?message_type=sms&limit=1", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp struct {
		Messages []MessageSummary `json:"messages"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Messages, 1, "messages count")
	require.Equal("SMS Sender <+15551234567>", resp.Messages[0].From, "from")
	require.Len(resp.Messages[0].To, 1, "to")
	require.Equal("Me <+15557654321>", resp.Messages[0].To[0], "to[0]")
}

func TestHandleFilteredMessagesFallsBackToContactNameWhenAddressMissing(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	engine := &querytest.MockEngine{
		ListResults: []query.MessageSummary{
			{
				ID:          1,
				Subject:     "",
				MessageType: "sms",
				FromName:    "ShortCode Alerts",
				// No email or phone — e.g. a short-code sender stored only via
				// participant_identifiers. Without the fallback the From
				// field would render empty.
				To:      []query.Address{{Name: "Me"}},
				SentAt:  time.Date(2024, 4, 1, 8, 0, 0, 0, time.UTC),
				Snippet: "your code is 123456",
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/filter?message_type=sms&limit=1", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp struct {
		Messages []MessageSummary `json:"messages"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	require.Len(resp.Messages, 1, "messages count")
	require.Equal("ShortCode Alerts", resp.Messages[0].From, "from")
	require.Len(resp.Messages[0].To, 1, "to")
	require.Equal("Me", resp.Messages[0].To[0], "to[0]")
}

func TestHandleTotalStats(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		Stats: &query.TotalStats{
			MessageCount:              1000,
			ActiveMessageCount:        700,
			SourceDeletedMessageCount: 300,
			TotalSize:                 5000000,
			AttachmentCount:           100,
			AttachmentSize:            1000000,
			LabelCount:                10,
			AccountCount:              2,
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats/total", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp TotalStatsResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal(int64(1000), resp.MessageCount, "message_count")
	assert.Equal(int64(700), resp.ActiveMessages, "active_messages")
	assert.Equal(int64(300), resp.SourceDeletedMessages, "source_deleted_messages")
	assert.Equal(int64(5000000), resp.TotalSize, "total_size")
}

func TestHandleTotalStatsSearchScope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		target          string
		wantSearchScope bool
		wantSourceIDs   []int64
		wantEchoScope   bool
	}{
		{
			name:            "search scope enabled",
			target:          "/api/v1/stats/total?search_query=meeting&search_scope=true&source_ids=8&source_ids=7&source_ids=8&sender_name=Alice&recipient_name=Bob&domain=example.com&label=Work&message_type=email&conversation_id=42&empty_targets=labels",
			wantSearchScope: true,
			wantSourceIDs:   []int64{7, 8},
			wantEchoScope:   true,
		},
		{
			name:   "search scope omitted",
			target: "/api/v1/stats/total?search_query=meeting",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			var gotOpts query.StatsOptions
			engine := &querytest.MockEngine{
				GetTotalStatsFunc: func(_ context.Context, opts query.StatsOptions) (*query.TotalStats, error) {
					gotOpts = opts
					return &query.TotalStats{}, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.target, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
			assert.Equal("meeting", gotOpts.SearchQuery, "search query")
			assert.Equal(tt.wantSearchScope, gotOpts.SearchScope, "search scope")
			assert.Equal(tt.wantSourceIDs, gotOpts.SourceIDs, "source IDs")
			if tt.wantSearchScope {
				require.NotNil(gotOpts.Filter)
				assert.Equal("Alice", gotOpts.Filter.SenderName)
				assert.Equal("Bob", gotOpts.Filter.RecipientName)
				assert.Equal("example.com", gotOpts.Filter.Domain)
				assert.Equal("Work", gotOpts.Filter.Label)
				assert.Equal("email", gotOpts.Filter.MessageType)
				require.NotNil(gotOpts.Filter.ConversationID)
				assert.Equal(int64(42), *gotOpts.Filter.ConversationID)
				assert.True(gotOpts.Filter.MatchesEmpty(query.ViewLabels))
			} else {
				assert.Nil(gotOpts.Filter)
			}

			var response map[string]any
			require.NoError(json.NewDecoder(w.Body).Decode(&response), "decode response")
			if tt.wantEchoScope {
				assert.Equal(true, response["applied_search_scope"], "search-scope echo")
				assert.Equal([]any{float64(7), float64(8)}, response["applied_source_ids"], "source IDs echo")
			} else {
				assert.NotContains(response, "applied_search_scope", "default response remains compatible")
				assert.NotContains(response, "applied_source_ids", "default response remains compatible")
			}
		})
	}
}

func TestHandleTotalStatsRejectsInvalidSearchQueryBeforeEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	called := false
	engine := &querytest.MockEngine{
		GetTotalStatsFunc: func(context.Context, query.StatsOptions) (*query.TotalStats, error) {
			called = true
			return &query.TotalStats{}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := doGet(t.Context(), srv, "/api/v1/stats/total?search_query="+url.QueryEscape("needle before:not-a-date"))

	require.Equal(http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal("invalid_query", resp.Error)
	assert.Contains(resp.Message, "before")
	assert.False(called, "invalid stats search must not reach engine")
}

func TestHandleFastSearch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		SearchFastResults: []query.MessageSummary{
			{
				ID:        1,
				Subject:   "Invoice 12345",
				FromEmail: "billing@example.com",
				SentAt:    time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
			},
		},
		Stats: &query.TotalStats{
			MessageCount: 1,
			TotalSize:    1024,
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/fast?q=invoice", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp SearchFastResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assert.Equal("invoice", resp.Query, "query")
	assert.Len(resp.Messages, 1, "messages count")
}

func TestHandleFastSearchReportsCacheEncodingError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		SearchFastWithStatsFunc: func(context.Context, *search.Query, string, query.MessageFilter, query.ViewType, int, int) (*query.SearchFastResult, error) {
			return nil, fmt.Errorf("materialize search matches: %s", `Invalid Input Error: Invalid string encoding found in Parquet file "x.parquet": value "a\xF0" is not valid UTF8!`)
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/fast?q=invoice", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusInternalServerError, w.Code)
	var got ErrorResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &got))
	assert.Equal("cache_encoding_error", got.Error)
	assert.NotContains(got.Message, "msgvault repair-encoding")
	assert.Contains(got.Message, "msgvault build-cache --full-rebuild")
}

func TestHandleFastSearchForwardsSourceIDs(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string,
			filter query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
			gotFilter = filter
			return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := doGet(t.Context(), srv, "/api/v1/search/fast?q=needle&source_ids=8&source_ids=7&source_ids=8&list_id=%3Cdev_1%40example.test%3E")

	require.Equal(http.StatusOK, w.Code, "body: %s", w.Body.String())
	assert.Equal([]int64{7, 8}, gotFilter.SourceIDs)
	assert.Equal("<dev_1@example.test>", gotFilter.ListID)
	var response map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	assert.Equal([]any{float64(7), float64(8)}, response["applied_source_ids"])
}

func TestHandleFastSearchMissingQuery(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/fast", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status")
}

func TestHandleFastSearchInvalidViewType(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/fast?q=test&view_type=invalid", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status")

	var errResp map[string]string
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "failed to decode error response")

	assert.Equal(t, "invalid_view_type", errResp["error"], "error")
}

func TestFastSearchPreservesCompleteMessageFilter(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		SearchFastWithStatsFunc: func(
			_ context.Context, _ *search.Query, _ string, filter query.MessageFilter,
			_ query.ViewType, _, _ int,
		) (*query.SearchFastResult, error) {
			gotFilter = filter
			return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search/fast?q=hello&sender_name=Alice&recipient_name=Bob&message_type=email&empty_targets=labels", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	requirements.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assertions.Equal("Alice", gotFilter.SenderName)
	assertions.Equal("Bob", gotFilter.RecipientName)
	assertions.Equal("email", gotFilter.MessageType)
	assertions.True(gotFilter.MatchesEmpty(query.ViewLabels))
}

func TestDeepBodySearchRejectsUnsupportedFilterParams(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		param string
	}{
		{name: "recipient", param: "recipient=alice%40example.com"},
		{name: "label", param: "label=Work"},
		{name: "domain wildcard", param: "domain=exa%25mple.com"},
		{name: "list ID", param: "list_id=%3Cdev%40example.test%3E"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestServerWithEngine(t, &querytest.MockEngine{})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search/deep?q=hello&scope=body&"+tt.param, nil)
			w := httptest.NewRecorder()

			srv.Router().ServeHTTP(w, req)

			require.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
			var errResp map[string]string
			require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode error")
			require.Equal(t, "unsupported_filter", errResp["error"], "error")
		})
	}
}

func TestDaemonAdapterListIDScopeReachesServerQueryEngine(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	db := dbtest.NewTestDB(t, "../store/schema.sql")
	db.SeedStandardDataSet()
	_, err := db.DB.ExecContext(t.Context(), `UPDATE messages SET list_id = CASE id
		WHEN 1 THEN '<dev@example.test>'
		WHEN 2 THEN '<other@example.test>'
	END WHERE id IN (1, 2)`)
	require.NoError(err, "seed list IDs")

	srv := newTestServerWithEngine(t, query.NewSQLiteEngine(db.DB))
	daemon := httptest.NewServer(srv.Router())
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{
		URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client(),
	})
	require.NoError(err, "create daemon client")

	messages, err := daemonclient.NewEngineAdapter(client).ListMessages(t.Context(), query.MessageFilter{
		ListID: "<DEV@EXAMPLE.TEST>",
	})

	require.NoError(err, "list remote messages")
	require.Len(messages, 1, "exact list filter must exclude the decoy row")
	assert.Equal(t, int64(1), messages[0].ID, "matching message")
}

func TestSearchParsedMessageTypeFilterReachesEngine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		path      string
		wantTypes [][]string
	}{
		{name: "fast", path: "/api/v1/search/fast?q=message_type:sms%20hello", wantTypes: [][]string{{"sms"}}},
		{name: "deep", path: "/api/v1/search/deep?q=message_type:sms%20hello", wantTypes: [][]string{{"sms"}}},
		{name: "fast OR", path: "/api/v1/search/fast?q=" + url.QueryEscape("message_type:sms hello | message_type:sms gamma"), wantTypes: [][]string{nil, {"sms"}, {"sms"}}},
		{name: "deep OR", path: "/api/v1/search/deep?q=" + url.QueryEscape("message_type:sms hello | message_type:sms gamma"), wantTypes: [][]string{nil, {"sms"}, {"sms"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &querytest.MockEngine{
				Stats: &query.TotalStats{},
				SearchFastWithStatsFunc: func(_ context.Context, q *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
					require.NoError(t, q.Err())
					gotTypes := [][]string{q.MessageTypes}
					for _, parsed := range q.Alternatives {
						gotTypes = append(gotTypes, parsed.MessageTypes)
					}
					assert.Equal(t, tc.wantTypes, gotTypes)
					return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
				},
				SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
					require.NoError(t, q.Err())
					gotTypes := [][]string{q.MessageTypes}
					for _, parsed := range q.Alternatives {
						gotTypes = append(gotTypes, parsed.MessageTypes)
					}
					assert.Equal(t, tc.wantTypes, gotTypes)
					return nil, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()

			srv.Router().ServeHTTP(w, req)

			require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		})
	}
}

func TestSearchConversationIDFilterParamReachesEngine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "fast", path: "/api/v1/search/fast?q=hello&conversation_id=42"},
		{name: "deep", path: "/api/v1/search/deep?q=hello&conversation_id=42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotConversationIDs []int64
			engine := &querytest.MockEngine{
				Stats: &query.TotalStats{},
				SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string, filter query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
					if filter.ConversationID != nil {
						gotConversationIDs = []int64{*filter.ConversationID}
					}
					return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
				},
				SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
					gotConversationIDs = append([]int64(nil), q.ConversationIDs...)
					return nil, nil
				},
				SearchDeepFunc: func(_ context.Context, _ *search.Query, filter query.MessageFilter, _, _ int) ([]query.MessageSummary, error) {
					if filter.ConversationID != nil {
						gotConversationIDs = []int64{*filter.ConversationID}
					}
					return nil, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)
			w := doGet(t.Context(), srv, tc.path)

			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			assert.Equal(t, []int64{42}, gotConversationIDs, "conversation scope")
		})
	}
}

// TestFastDeepSearchRejectInvalidOperatorValue verifies the fast and deep
// search endpoints reject a query with an invalid known-operator value with a
// 400 invalid_query instead of silently dropping the operator and running a
// widened query. Regression coverage for the fast/deep gap in the CLI/API
// search validation.
func TestFastDeepSearchRejectInvalidOperatorValue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "fast_bad_date", path: "/api/v1/search/fast?q=" + url.QueryEscape("before:not-a-date")},
		{name: "fast_bad_size", path: "/api/v1/search/fast?q=" + url.QueryEscape("larger:5X")},
		{name: "fast_parenthesized_list", path: "/api/v1/search/fast?q=" + url.QueryEscape("list:(alerts.example.test)")},
		{name: "deep_bad_date", path: "/api/v1/search/deep?q=" + url.QueryEscape("before:not-a-date")},
		{name: "deep_bad_size", path: "/api/v1/search/deep?q=" + url.QueryEscape("larger:5X")},
		{name: "deep_parenthesized_list", path: "/api/v1/search/deep?q=" + url.QueryEscape("list:(alerts.example.test)")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var searchRan, fastRan bool
			engine := &querytest.MockEngine{
				Stats: &query.TotalStats{},
				SearchFunc: func(_ context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
					searchRan = true
					return nil, nil
				},
				SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
					fastRan = true
					return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
			var resp ErrorResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error")
			assert.Equal("invalid_query", resp.Error, "error code")
			assert.False(searchRan, "deep search engine must not run")
			assert.False(fastRan, "fast search engine must not run")
		})
	}
}

// TestFastDeepSearchContextErrorReturns503 verifies that a context
// deadline/cancellation from the engine surfaces as a structured 503 rather
// than a generic 500 on the fast and deep search endpoints.
func TestFastDeepSearchContextErrorReturns503(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		path    string
		wantErr string
	}{
		{name: "fast", path: "/api/v1/search/fast?q=invoice", wantErr: "query_timeout"},
		{name: "deep", path: "/api/v1/search/deep?q=invoice", wantErr: "query_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			engine := &querytest.MockEngine{
				SearchFunc: func(_ context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
					return nil, context.DeadlineExceeded
				},
				SearchFastWithStatsFunc: func(_ context.Context, _ *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
					return nil, context.DeadlineExceeded
				},
			}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
			var resp ErrorResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error")
			assert.Equal(tc.wantErr, resp.Error, "error code")
		})
	}
}

// contextErrorTextEngine implements query.TextEngine with every method
// failing the same way a saturated DuckDB query slot does: a wrapped
// context error from acquireQuerySlot.
type contextErrorTextEngine struct {
	*querytest.MockEngine

	err error
}

func (e *contextErrorTextEngine) TextSnapshotRevision(context.Context, query.TextSnapshotScope) (string, error) {
	return "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationsSnapshot(context.Context, query.TextFilter) ([]query.ConversationRow, string, error) {
	return nil, "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationMessagesSnapshot(context.Context, int64, query.TextFilter) ([]query.MessageSummary, string, error) {
	return nil, "", fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversations(context.Context, query.TextFilter) ([]query.ConversationRow, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) TextAggregate(context.Context, query.TextViewType, query.TextAggregateOptions) ([]query.AggregateRow, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) ListConversationMessages(context.Context, int64, query.TextFilter) ([]query.MessageSummary, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) TextSearch(context.Context, string, *int64, int, int) ([]query.MessageSummary, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

func (e *contextErrorTextEngine) GetTextStats(context.Context, query.TextStatsOptions) (*query.TotalStats, error) {
	return nil, fmt.Errorf("acquire query slot: %w", e.err)
}

type textEngineWithoutSnapshot struct {
	*querytest.MockEngine
}

func (*textEngineWithoutSnapshot) ListConversations(context.Context, query.TextFilter) ([]query.ConversationRow, error) {
	return []query.ConversationRow{}, nil
}

func (*textEngineWithoutSnapshot) TextAggregate(context.Context, query.TextViewType, query.TextAggregateOptions) ([]query.AggregateRow, error) {
	return nil, nil
}

func (*textEngineWithoutSnapshot) ListConversationMessages(context.Context, int64, query.TextFilter) ([]query.MessageSummary, error) {
	return []query.MessageSummary{}, nil
}

func (*textEngineWithoutSnapshot) TextSearch(context.Context, string, *int64, int, int) ([]query.MessageSummary, error) {
	return nil, nil
}

func (*textEngineWithoutSnapshot) GetTextStats(context.Context, query.TextStatsOptions) (*query.TotalStats, error) {
	return &query.TotalStats{}, nil
}

func TestTextRevisionMissingCapabilityReturnsServiceUnavailable(t *testing.T) {
	t.Parallel()
	engine := &textEngineWithoutSnapshot{MockEngine: &querytest.MockEngine{}}
	srv := newTestServerWithEngine(t, engine)
	for _, path := range []string{
		"/api/v1/text/conversations",
		"/api/v1/text/conversations/1/messages",
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
		var body ErrorResponse
		require.NoError(t, json.NewDecoder(response.Body).Decode(&body))
		assert.Equal(t, "text_snapshot_unavailable", body.Error)
	}
}

func TestTextSearchDoesNotPublishConversationSnapshotRevision(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	engine := &textEngineWithoutSnapshot{MockEngine: &querytest.MockEngine{}}
	srv := newTestServerWithEngine(t, engine)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/text/search?q=hello", nil))

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body map[string]json.RawMessage
	require.NoError(json.NewDecoder(response.Body).Decode(&body))
	assert.NotContains(body, "cache_revision")
	assert.JSONEq(`[]`, string(body["messages"]))
}

// drillRecordingTextEngine records the drill each text query receives.
type drillRecordingTextEngine struct {
	textEngineWithoutSnapshot

	aggregate, stats query.TextDrill
}

func (e *drillRecordingTextEngine) TextAggregate(
	_ context.Context, _ query.TextViewType, opts query.TextAggregateOptions,
) ([]query.AggregateRow, error) {
	e.aggregate = opts.Drill
	return nil, nil
}

func (e *drillRecordingTextEngine) GetTextStats(
	_ context.Context, opts query.TextStatsOptions,
) (*query.TotalStats, error) {
	e.stats = opts.Drill
	return &query.TotalStats{}, nil
}

func TestTextEndpointsRejectInvalidTimePeriod(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, &contextErrorTextEngine{MockEngine: &querytest.MockEngine{}, err: context.Canceled})
	for _, path := range []string{
		"/api/v1/text/conversations?time_period=2026-02-30",
		"/api/v1/text/aggregates?view_type=contacts&time_period=week",
		"/api/v1/text/stats?time_period=2026-13",
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusBadRequest, response.Code, path)
		var errResp ErrorResponse
		require.NoError(t, json.NewDecoder(response.Body).Decode(&errResp))
		assert.Equal(t, "invalid_time_period", errResp.Error, path)
	}
}

func TestTextAggregatesAndStatsForwardDrill(t *testing.T) {
	t.Parallel()
	engine := &drillRecordingTextEngine{MockEngine: &querytest.MockEngine{}}
	srv := newTestServerWithEngine(t, engine)
	const drill = "contact_phone=%2B14155550001&contact_name=Ann&source_type=sms&label=Work&time_period=2026-01"
	for _, path := range []string{
		"/api/v1/text/aggregates?view_type=contacts&" + drill,
		"/api/v1/text/stats?" + drill,
	} {
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	}
	want := query.TextDrill{
		ContactPhone: "+14155550001", ContactName: "Ann",
		SourceType: "sms", Label: "Work", TimePeriod: "2026-01",
	}
	assert.Equal(t, want, engine.aggregate, "aggregates")
	assert.Equal(t, want, engine.stats, "stats")
}

// TestTextEndpointsContextErrorReturns503 verifies that a context
// deadline/cancellation from the text engine (e.g. a request timing out
// while waiting for a DuckDB query slot) surfaces as a structured 503
// instead of a generic 500 on every text endpoint.
func TestTextEndpointsContextErrorReturns503(t *testing.T) {
	t.Parallel()
	paths := []struct {
		name string
		path string
	}{
		{name: "conversations", path: "/api/v1/text/conversations"},
		{name: "aggregates", path: "/api/v1/text/aggregates?view_type=contacts"},
		{name: "conversation messages", path: "/api/v1/text/conversations/1/messages"},
		{name: "search", path: "/api/v1/text/search?q=hello"},
		{name: "stats", path: "/api/v1/text/stats"},
	}
	cases := []struct {
		name    string
		err     error
		wantErr string
	}{
		{name: "deadline", err: context.DeadlineExceeded, wantErr: "query_timeout"},
		{name: "canceled", err: context.Canceled, wantErr: "query_canceled"},
	}
	for _, tc := range cases {
		for _, p := range paths {
			t.Run(tc.name+"/"+p.name, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				engine := &contextErrorTextEngine{MockEngine: &querytest.MockEngine{}, err: tc.err}
				srv := newTestServerWithEngine(t, engine)

				req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, p.path, nil)
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, req)

				require.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
				var resp ErrorResponse
				require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error")
				assert.Equal(tc.wantErr, resp.Error, "error code")
			})
		}
	}
}

// TestSubAggregatesAcceptsAggregateSort verifies the sub-aggregate endpoint
// honors aggregate sort values (count, name, attachment_size) instead of
// rejecting them via the message-filter parser's message-sort validation.
func TestSubAggregatesAcceptsAggregateSort(t *testing.T) {
	t.Parallel()
	for _, sortVal := range []string{"count", "name", "attachment_size", "size"} {
		t.Run(sortVal, func(t *testing.T) {
			require := require.New(t)
			engine := &querytest.MockEngine{}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/aggregates/sub?view_type=labels&sender=alice@example.com&sort="+sortVal, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
		})
	}
}

func TestRemoteSearchParsedMessageTypeThroughAPI(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
			assert.Equal([]string{"sms"}, q.MessageTypes, "MessageTypes")
			assert.Equal([]string{"hello"}, q.TextTerms, "TextTerms")
			return []query.MessageSummary{{
				ID:          7,
				Subject:     "hello",
				MessageType: "sms",
				SentAt:      time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
			}}, nil
		},
		SearchFastWithStatsFunc: func(_ context.Context, q *search.Query, _ string, _ query.MessageFilter, _ query.ViewType, _, _ int) (*query.SearchFastResult, error) {
			assert.Equal([]string{"sms"}, q.MessageTypes, "fast MessageTypes")
			assert.Equal([]string{"hello"}, q.TextTerms, "fast TextTerms")
			return &query.SearchFastResult{
				Messages: []query.MessageSummary{{
					ID:          8,
					Subject:     "hello fast",
					MessageType: "sms",
					SentAt:      time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				}},
				TotalCount: 1,
				Stats:      &query.TotalStats{MessageCount: 1},
			}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	httpSrv := httptest.NewServer(srv.Router())
	defer httpSrv.Close()

	remoteEngine, err := daemonclient.NewEngine(daemonclient.Config{
		URL:           httpSrv.URL,
		AllowInsecure: true,
	})
	require.NoError(err, "NewEngine")

	results, err := remoteEngine.Search(t.Context(), &search.Query{
		TextTerms:    []string{"hello"},
		MessageTypes: []string{"sms"},
	}, 10, 0)
	require.NoError(err, "remote Search")
	require.Len(results, 1, "results")
	assert.Equal("sms", results[0].MessageType, "MessageType")

	fastResults, err := remoteEngine.SearchFast(t.Context(), &search.Query{
		TextTerms:    []string{"hello"},
		MessageTypes: []string{"sms"},
	}, query.MessageFilter{}, 10, 0)
	require.NoError(err, "remote SearchFast")
	require.Len(fastResults, 1, "fast results")
	assert.Equal("sms", fastResults[0].MessageType, "fast MessageType")
}

func TestHandleDeepSearch(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := &querytest.MockEngine{
		Stats: &query.TotalStats{MessageCount: 1, TotalSize: 250},
		SearchResults: []query.MessageSummary{
			{
				ID:        1,
				Subject:   "Meeting Notes",
				FromEmail: "team@example.com",
				SentAt:    time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/deep?q=agenda", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assertions.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	requirements.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")

	assertions.Equal("agenda", resp["query"], "query")
	assertions.InDelta(1, resp["total_count"], 0, "total count")
	requirements.NotNil(resp["stats"], "stats")
}

func TestHandleDeepSearchPreservesCompleteViewFilter(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		SearchDeepFunc: func(
			_ context.Context, _ *search.Query, filter query.MessageFilter, _, _ int,
		) ([]query.MessageSummary, error) {
			gotFilter = filter
			return nil, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search/deep?q=agenda&sender_name=Alice&recipient_name=Bob&message_type=email&empty_targets=labels", nil))

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	assertions.Equal("Alice", gotFilter.SenderName)
	assertions.Equal("Bob", gotFilter.RecipientName)
	assertions.Equal("email", gotFilter.MessageType)
	assertions.True(gotFilter.MatchesEmpty(query.ViewLabels))
}

func TestHandleDeepSearchPreservesHideDeletedCompatibility(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		query     string
		wantScope search.DeletionScope
	}{
		{name: "omitted includes retained source deletions", query: "", wantScope: search.DeletionScopeAny},
		{name: "false includes retained source deletions", query: "&hide_deleted=false", wantScope: search.DeletionScopeAny},
		{name: "true keeps active only", query: "&hide_deleted=true", wantScope: search.DeletionScopeActive},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotScope search.DeletionScope
			engine := &querytest.MockEngine{
				SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
					gotScope = q.DeletionScope
					return nil, nil
				},
			}
			srv := newTestServerWithEngine(t, engine)
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search/deep?q=agenda"+tt.query, nil))
			require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
			assert.Equal(t, tt.wantScope, gotScope)
		})
	}
}

type bodySearchTestEngine struct {
	*querytest.MockEngine

	searchMessageBodiesFunc func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error)
}

func (e *bodySearchTestEngine) SearchMessageBodies(
	ctx context.Context, q *search.Query, limit, offset int,
) (*query.SearchFastResult, error) {
	messages, err := e.searchMessageBodiesFunc(ctx, q, limit, offset)
	if err != nil {
		return nil, err
	}
	return &query.SearchFastResult{Messages: messages}, nil
}

func TestHandleDeepSearchBodyScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var genericCalled, bodyCalled bool
	engine := &bodySearchTestEngine{
		MockEngine: &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				genericCalled = true
				return []query.MessageSummary{{ID: 1, Subject: "generic false positive"}}, nil
			},
		},
		searchMessageBodiesFunc: func(_ context.Context, q *search.Query, limit, offset int) ([]query.MessageSummary, error) {
			bodyCalled = true
			assert.Equal([]string{"bodyneedle"}, q.TextTerms, "body TextTerms")
			assert.Equal(11, limit, "limit includes has_more probe")
			assert.Equal(3, offset, "offset")
			return []query.MessageSummary{{
				ID:                           2,
				Subject:                      "body hit",
				BodyContextSnippets:          []string{"exact body context"},
				BodyContextSnippetsTruncated: true,
			}}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search/deep?q=bodyneedle&scope=body&limit=10&offset=3", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.False(genericCalled, "generic Search must not handle scope=body")
	assert.True(bodyCalled, "SearchMessageBodies must handle scope=body")
	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.Equal("body", resp["scope"], "echoed scope")
	messages, ok := resp["messages"].([]any)
	require.True(ok, "messages response type")
	require.Len(messages, 1)
	message, ok := messages[0].(map[string]any)
	require.True(ok, "message response type")
	assert.InDelta(float64(2), message["id"], 0, "body hit ID")
	assert.NotContains(message, "context_snippets",
		"body search must preserve the shared MessageSummary schema")
	assert.NotContains(message, "context_snippets_truncated")
	contexts, ok := resp["body_contexts"].([]any)
	require.True(ok, "body_contexts response type")
	require.Len(contexts, 1)
	bodyContext, ok := contexts[0].(map[string]any)
	require.True(ok, "body context response type")
	assert.InDelta(float64(2), bodyContext["message_id"], 0, "body context message ID")
	assert.Equal([]any{"exact body context"}, bodyContext["context_snippets"])
	assert.Equal(true, bodyContext["context_snippets_truncated"])
}

func TestHandleDeepSearchBodyScopeEmptyPageHasUnknownTotal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	srv := newTestServerWithEngine(t, &querytest.MockEngine{})
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search/deep?q=bodyneedle&scope=body&limit=10&offset=20", nil))

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body DeepSearchResponse
	require.NoError(json.NewDecoder(response.Body).Decode(&body))
	assert.Empty(body.Messages)
	assert.False(body.HasMore)
	assert.Equal(int64(-1), body.TotalCount)
}

func TestHandleDeepSearchScopeValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		path       string
		engine     query.Engine
		wantStatus int
	}{
		{
			name:       "invalid scope",
			path:       "/api/v1/search/deep?q=needle&scope=metadata",
			engine:     &querytest.MockEngine{},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "body scope requires free text",
			path:       "/api/v1/search/deep?q=from%3Aalice%40example.com&scope=body",
			engine:     &bodySearchTestEngine{MockEngine: &querytest.MockEngine{}, searchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) { return nil, nil }},
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "body capability unavailable",
			path:       "/api/v1/search/deep?q=needle&scope=body",
			engine:     struct{ query.Engine }{Engine: &querytest.MockEngine{}},
			wantStatus: http.StatusNotImplemented,
		},
		{
			name: "body work limit is a client error",
			path: "/api/v1/search/deep?q=needle&scope=body",
			engine: &bodySearchTestEngine{
				MockEngine: &querytest.MockEngine{},
				searchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
					return nil, fmt.Errorf("%w: supports at most 32 free-text terms", bodycontext.ErrInvalidQuery)
				},
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestServerWithEngine(t, tc.engine)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			assert.Equal(t, tc.wantStatus, w.Code, "status (body: %s)", w.Body.String())
		})
	}
}

func TestHandleDeepSearchBodyReadinessErrorIsActionable(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &bodySearchTestEngine{
		MockEngine: &querytest.MockEngine{},
		searchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			return nil, fmt.Errorf("%w: run 'msgvault rebuild-fts' or complete the FTS backfill", bodycontext.ErrIndexStale)
		},
	}
	srv := newTestServerWithEngine(t, engine)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/deep?q=needle&scope=body", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode error")
	assert.Equal("body_search_index_unavailable", resp.Error, "error code")
	assert.Contains(resp.Message, "rebuild-fts", "actionable rebuild guidance")
	assert.Contains(resp.Message, "backfill", "actionable backfill guidance")
}

func TestHandleDeepSearchOmittedScopeUsesGenericSearch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var genericCalled bool
	engine := &bodySearchTestEngine{
		MockEngine: &querytest.MockEngine{
			SearchFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
				genericCalled = true
				return nil, nil
			},
		},
		searchMessageBodiesFunc: func(context.Context, *search.Query, int, int) ([]query.MessageSummary, error) {
			assert.Fail("SearchMessageBodies must not handle omitted scope")
			return nil, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/deep?q=needle", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.True(genericCalled, "generic Search handles omitted scope")
	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode response")
	assert.NotContains(resp, "scope", "omitted scope stays generic")
}

func TestHandleDeepSearchMissingQuery(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/deep", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status")
}

// mockSQLQueryEngine wraps MockEngine and adds SQLQuerier support.
type mockSQLQueryEngine struct {
	querytest.MockEngine

	queryResult *query.QueryResult
	queryErr    error
}

func (m *mockSQLQueryEngine) QuerySQL(_ context.Context, _ string) (*query.QueryResult, error) {
	return m.queryResult, m.queryErr
}

func TestArchiveQueryRequiresRestrictedRunner(t *testing.T) {
	t.Parallel()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{},
		Engine: &mockSQLQueryEngine{queryResult: &query.QueryResult{RowCount: 1}},
		Logger: testLogger(),
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query/archive", strings.NewReader(`{"sql":"SELECT 1"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	assert.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
}

func TestHandleQuery(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	engine := &mockSQLQueryEngine{
		queryResult: &query.QueryResult{
			Columns:  []string{"from_email"},
			Rows:     [][]any{{"alice@example.com"}},
			RowCount: 1,
		},
	}

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg,
		Engine: engine,
		Logger: testLogger(),
	})

	body := `{"sql": "SELECT from_email FROM v_senders LIMIT 1"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var result query.QueryResult
	require.NoError(json.NewDecoder(w.Body).Decode(&result), "failed to decode response")

	assert.Equal(1, result.RowCount, "row_count")
	require.Len(result.Columns, 1, "columns")
	assert.Equal("from_email", result.Columns[0], "columns[0]")
}

func TestHandleQueryUsesConfiguredRunnerWhenEngineDoesNotSupportSQL(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	var gotSQL string
	srv := NewServerWithOptions(ServerOptions{
		Config: cfg,
		Engine: &querytest.MockEngine{},
		Logger: testLogger(),
		SQLQueryRunner: func(_ context.Context, sql string, _ bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			gotSQL = sql
			return &query.QueryResult{
				Columns:  []string{"subject"},
				Rows:     [][]any{{"Hello"}},
				RowCount: 1,
			}, nil, nil
		},
	})

	body := `{"sql": "SELECT subject FROM messages LIMIT 1"}`
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("SELECT subject FROM messages LIMIT 1", gotSQL, "sql")

	var result query.QueryResult
	require.NoError(json.NewDecoder(w.Body).Decode(&result), "decode response")
	assert.Equal([]string{"subject"}, result.Columns, "columns")
	assert.Equal(1, result.RowCount, "row_count")
}

func TestHandleQueryAcceptsFreshBuildAndReportsStatus(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var gotFresh bool
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Engine: &querytest.MockEngine{}, Logger: testLogger(),
		SQLQueryRunner: func(_ context.Context, sql string, fresh bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			gotFresh = fresh
			return nil, &CacheBuildAccepted{Status: CacheBuildQueued, JobID: "synthetic-job"}, nil
		},
		CacheBuildStatusReader: func(id string) (CacheBuildStatus, bool) {
			if id != "synthetic-job" {
				return CacheBuildStatus{}, false
			}
			return CacheBuildStatus{JobID: id, Status: CacheBuildRunning}, true
		},
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query?fresh=true", strings.NewReader(`{"sql":"SELECT 1","fresh":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusAccepted, w.Code, w.Body.String())
	assert.True(gotFresh)
	var accepted CacheBuildAccepted
	require.NoError(json.NewDecoder(w.Body).Decode(&accepted))
	assert.Equal("synthetic-job", accepted.JobID)

	statusReq := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cache-builds/synthetic-job", nil)
	statusW := httptest.NewRecorder()
	srv.Router().ServeHTTP(statusW, statusReq)
	require.Equal(http.StatusOK, statusW.Code, statusW.Body.String())
	var status CacheBuildStatus
	require.NoError(json.NewDecoder(statusW.Body).Decode(&status))
	assert.Equal(CacheBuildRunning, status.Status)

	conflict := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query?fresh=false", strings.NewReader(`{"sql":"SELECT 1","fresh":true}`))
	conflict.Header.Set("Content-Type", "application/json")
	conflictW := httptest.NewRecorder()
	srv.Router().ServeHTTP(conflictW, conflict)
	assert.Equal(http.StatusBadRequest, conflictW.Code)
}

func TestParseCLISyncRequestCacheOverrides(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/cli/sync?build-cache=true&no-build-cache=false", nil)
	parsed, apiErr := parseCLISyncRequest(request, false)
	require.Nil(apiErr)
	assert.True(parsed.BuildCache)
	assert.False(parsed.NoBuildCache)

	conflict := httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		"/api/v1/cli/sync-full?build-cache=true&no-build-cache=true", nil)
	_, apiErr = parseCLISyncRequest(conflict, true)
	require.NotNil(apiErr)
	assert.Equal(http.StatusBadRequest, apiErr.status)
}

func TestHandleSearch_FTSModeUnchanged(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, _ := newTestServerWithMockStore(t)

	// mode=fts (or unset) should still return the legacy SearchResult shape.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=Test&mode=fts", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp SearchResult
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "failed to decode response")
	assert.Equal("Test", resp.Query, "query")
	// Legacy shape exposes page + page_size; hybrid shape would not.
	assert.NotZero(resp.Page, "expected page field in FTS response")
}

func TestHandleSearch_HybridModeNotConfigured(t *testing.T) {
	t.Parallel()
	// newTestServerWithMockStore does not inject a HybridEngine, so
	// the server must return 503 for any vector/hybrid query.
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=test&mode=hybrid", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "failed to decode error response")
	assert.Equal(t, "vector_not_enabled", errResp.Error, "error")
}

// newHybridServerForErrorTest constructs an API server with a real
// hybrid.Engine wired around a fakeVectorBackend in the supplied state.
// mainDB is nil because the test queries used here have no operators,
// so BuildFilter never touches it.
func newHybridServerForErrorTest(t *testing.T, backend vector.Backend) *Server {
	t.Helper()
	engine := hybrid.NewEngine(backend, nil, stubEmbedder{}, hybrid.Config{
		ExpectedFingerprint: "nomic-embed:768",
		RRFK:                60,
		KPerSignal:          10,
	})
	cfg := &config.Config{Server: config.ServerConfig{APIPort: 8080}}
	return NewServerWithOptions(ServerOptions{
		Config:       cfg,
		Store:        &mockStore{},
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})
}

// TestHandleSearch_HybridErrIndexBuilding regression-guards the API's
// translation of vector.ErrIndexBuilding from the hybrid engine into a
// 503 with error code "index_building". The engine returns this when
// no active generation exists yet but a build is in progress.
func TestHandleSearch_HybridErrIndexBuilding(t *testing.T) {
	t.Parallel()
	building := &vector.Generation{
		ID: 1, Model: "nomic-embed", Dimension: 768,
		Fingerprint: "nomic-embed:768", State: vector.GenerationBuilding,
	}
	backend := &fakeVectorBackend{building: building}
	srv := newHybridServerForErrorTest(t, backend)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=anything&mode=hybrid", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode")
	assert.Equal(t, "index_building", errResp.Error, "error")
}

// TestHandleSearch_HybridErrNotEnabled regression-guards the API's
// translation of vector.ErrNotEnabled from the hybrid engine into a
// 503 with error code "vector_not_enabled". The engine returns this
// when no generation exists at all (no active, no building).
func TestHandleSearch_HybridErrNotEnabled(t *testing.T) {
	t.Parallel()
	backend := &fakeVectorBackend{} // no active, no building
	srv := newHybridServerForErrorTest(t, backend)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=anything&mode=hybrid", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode")
	assert.Equal(t, "vector_not_enabled", errResp.Error, "error")
}

// realEmbedder returns a deterministic single vector per input. Used
// when the test exercises the end-to-end engine path (mode=vector hits
// backend.Search, which requires a query vector to have been produced).
type realEmbedder struct {
	dim int
}

func (e realEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i := range inputs {
		v := make([]float32, e.dim)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}

// blockingEmbedder waits for ctx cancellation, then returns ctx.Err().
// Used to simulate a slow embedder that must be cancelled by the
// request-scoped timeout to terminate.
type blockingEmbedder struct{}

func (blockingEmbedder) Embed(ctx context.Context, _ []string) ([][]float32, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestHandleSearch_HybridEmbeddingTimeoutReturnsStructuredError regresses the
// concern that request timeout handling could preempt our structured 503
// embedding_timeout response. The server timeout middleware must cancel the
// request context without using http.TimeoutHandler-style preemption. The
// handler sees ctx.DeadlineExceeded from the embed call, the engine wraps it as
// vector.ErrEmbeddingTimeout, and the handler writes 503 embedding_timeout JSON.
//
// The test sets a tight RequestTimeout so cancellation fires during the embed
// call. If http.TimeoutHandler-style preemption is introduced, this test will
// fail because the response would be a bare 504 instead of the structured 503.
func TestHandleSearch_HybridEmbeddingTimeoutReturnsStructuredError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		backend := &fakeVectorBackend{
			active: &vector.Generation{
				ID: 1, Model: "fake", Dimension: 4,
				Fingerprint: "fake:4", State: vector.GenerationActive,
			},
		}
		engine := hybrid.NewEngine(backend, nil, blockingEmbedder{}, hybrid.Config{
			ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
		})
		srv := NewServerWithOptions(ServerOptions{
			Config:         &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:          &mockStore{},
			HybridEngine:   engine,
			Backend:        backend,
			Logger:         testLogger(),
			RequestTimeout: 100 * time.Millisecond,
		})
		defer func() { require.NoError(t, srv.Shutdown(t.Context())) }()

		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=meeting&mode=hybrid", nil)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, req)

		require.Equal(t, http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
		var errResp ErrorResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode")
		assert.Equal(t, "embedding_timeout", errResp.Error,
			"error (timeout handling may have preempted with a bare 504)")
	})
}

// TestHandleSearch_HybridFilterOnlyReturnsBadRequest regression-guards
// the spec contract that mode=vector|hybrid requires at least one
// free-text term to embed. A query containing only operators (e.g.
// `from:alice@example.com`) parses to an empty TextTerms slice; the
// handler must reject this with 400 missing_free_text rather than
// passing an empty string into the embedder.
func TestHandleSearch_HybridFilterOnlyReturnsBadRequest(t *testing.T) {
	t.Parallel()
	// Construct a real engine so the handler progresses past the
	// "vector_not_enabled" check before evaluating freeText.
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
	}
	engine := hybrid.NewEngine(backend, nil, stubEmbedder{}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        &mockStore{},
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=from:alice@example.com&mode=vector", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode")
	assert.Equal(t, "missing_free_text", errResp.Error, "error")
}

func TestEmbeddingBodyText_HTMLOnlyUsesEmbeddingCorpus(t *testing.T) {
	t.Parallel()
	msg := &APIMessage{
		Body:     "<p>semantic <strong>needle</strong></p>",
		BodyHTML: "<p>semantic <strong>needle</strong></p>",
	}

	assert.Equal(t, "semantic needle", embeddingBodyText(msg))
}

func TestHandleSearch_VectorMessageTypeParamReachesFilter(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		messages: []APIMessage{{
			ID:          42,
			Subject:     "Lunch",
			MessageType: "sms",
			Snippet:     "grab lunch",
		}},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&mode=vector&message_type=sms", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, []string{"sms"}, backend.searchFilter.MessageTypes, "MessageTypes")
}

func TestHandleSearch_VectorAccountParamReachesFilter(t *testing.T) {
	t.Parallel()
	store := &mockStore{
		messages: []APIMessage{{ID: 42, Subject: "Lunch"}},
		sourcesByLookup: map[string][]*store.Source{
			"alice@example.com": {
				{ID: 77, SourceType: "gmail", Identifier: "alice@example.com"},
			},
		},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&mode=vector&account=alice@example.com", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, []int64{77}, backend.searchFilter.SourceIDs, "SourceIDs")
}

func TestHandleSearch_VectorSourceIDParamReachesFilterExactly(t *testing.T) {
	t.Parallel()
	store := testutil.NewTestStore(t)
	src, err := store.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err)
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/search?q=lunch&mode=vector&source_id=%d", src.ID), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, []int64{src.ID}, backend.searchFilter.SourceIDs, "SourceIDs")
}

func TestHandleSearch_FTSRejectsStructuredSemanticFilters(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)
	filters := []string{
		"sender=alice%40example.test",
		"recipient=bob%40example.test",
		"domain=example.test",
		"label=work",
		"list_id=%3Cdev%40example.test%3E",
		"time_period=week",
		"time_granularity=day",
		"source_id=77",
		"attachments_only=true",
		"after=2026-01-01",
		"before=2026-02-01",
	}

	for _, filter := range filters {
		t.Run(strings.SplitN(filter, "=", 2)[0], func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
				"/api/v1/search?q=lunch&mode=fts&"+filter, nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			require.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
			var errResp ErrorResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&errResp), "decode")
			assert.Equal("unsupported_filter_mode", errResp.Error, "error")
			assert.Contains(errResp.Message, strings.SplitN(filter, "=", 2)[0], "parameter name")
			assert.Contains(errResp.Message, "mode=vector or mode=hybrid", "supported modes")
		})
	}
}

func TestHandleSearch_DefaultFTSRejectsStructuredSemanticFilter(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&source_id=77", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "decode")
	assert.Equal(t, "unsupported_filter_mode", errResp.Error, "error")
}

func TestHandleSearch_FTSAppliesConversationIDParam(t *testing.T) {
	t.Parallel()
	srv, st := newTestServerWithMockStore(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&mode=fts&conversation_id=42", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	require.NotNil(t, st.searchMessagesQueryLast, "structured query")
	assert.Equal(t, []int64{42}, st.searchMessagesQueryLast.ConversationIDs)
}

func TestHandleSearch_VectorRejectsInvalidTimePeriod(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, _ := newTestServerWithMockStore(t)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&mode=vector&time_period=this-week", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&errResp), "decode")
	assert.Equal("invalid_time_period", errResp.Error, "error")
	assert.Contains(errResp.Message, "YYYY, YYYY-MM, or YYYY-MM-DD", "accepted formats")
}

type searchCollectionLookupStore struct {
	*mockStore

	fullLookups int
}

func (s *searchCollectionLookupStore) GetCollectionByName(name string) (*store.CollectionWithSources, error) {
	s.fullLookups++
	return s.mockStore.GetCollectionByName(name)
}

func TestHandleSearch_VectorCollectionParamReachesFilter(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	st := &searchCollectionLookupStore{mockStore: &mockStore{
		messages:        []APIMessage{{ID: 42, Subject: "Lunch"}},
		sourcesByLookup: map[string][]*store.Source{"account": {{ID: 99, Identifier: "account"}}},
		collections: map[string]*store.CollectionWithSources{
			"Important": {
				Collection: store.Collection{
					ID:   3,
					Name: "Important",
				},
				SourceIDs: []int64{77, 88},
			},
		},
	}}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        st,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=lunch&mode=vector&collection=Important", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, []int64{77, 88}, backend.searchFilter.SourceIDs, "SourceIDs")
	assertions.Zero(st.fullLookups)
	for _, tc := range []struct {
		name    string
		status  int
		message string
	}{
		{"account", http.StatusBadRequest, "is an account, not a collection"},
		{"missing", http.StatusBadRequest, "no collection named"},
	} {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=lunch&mode=vector&collection="+tc.name, nil))
		assertions.Equal(tc.status, rec.Code)
		assertions.Contains(rec.Body.String(), tc.message)
	}
}

// TestHandleSearch_HybridResponseItemShape regression-guards the
// hybrid response item shape: each result must be a MessageSummary
// (snake-case fields shared with /api/v1/search FTS mode), not a
// bespoke object that diverges from the legacy summary surface.
// Catches regressions where the embedded type or omitempty rules
// drift away from MessageSummary.
func TestHandleSearch_HybridResponseItemShape(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	deletedAt := time.Date(2024, 1, 20, 0, 0, 0, 0, time.UTC)
	store := &mockStore{
		messages: []APIMessage{{
			ID:             42,
			ConversationID: 7,
			Subject:        "Quarterly Plan",
			From:           "Alice <alice@example.com>",
			FromEmail:      "alice@example.com",
			FromName:       "Alice",
			To:             []string{"bob@example.com"},
			Cc:             []string{"carol@example.com"},
			SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 123456789, time.UTC),
			DeletedAt:      &deletedAt,
			Snippet:        "discussion of Q1 priorities",
			Labels:         []string{"INBOX", "Work"},
			HasAttachments: true,
			SizeEstimate:   2048,
		}},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=quarterly&mode=vector", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	// Decode into a raw map so we can verify field names (snake-case
	// keys) and that no unexpected wrapper is present.
	var resp struct {
		Mode    string           `json:"mode"`
		Results []map[string]any `json:"results"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal("vector", resp.Mode, "mode")
	require.Len(resp.Results, 1, "results len")
	got := resp.Results[0]
	// Required MessageSummary fields. Score must be ABSENT (no explain=1).
	wantKeys := []string{
		"id", "conversation_id", "subject", "from", "to", "cc",
		"from_email", "from_name",
		"sent_at", "deleted_at", "snippet", "labels",
		"has_attachments", "size_bytes",
	}
	for _, k := range wantKeys {
		assert.Contains(got, k, "missing key %q in hybrid result item, got keys: %v", k, mapKeys(got))
	}
	assert.Equal("2024-01-15T10:30:00.123456789Z", got["sent_at"])
	assert.NotContains(got, "score", "'score' key present without explain=1, got %v", got["score"])
	// Spot-check a couple of values to make sure it's the same message.
	id, _ := got["id"].(float64)
	assert.Equal(int64(42), int64(id), "id")
	subj, _ := got["subject"].(string)
	assert.Equal("Quarterly Plan", subj, "subject")
	fromEmail, _ := got["from_email"].(string)
	assert.Equal("alice@example.com", fromEmail, "from_email")
	fromName, _ := got["from_name"].(string)
	assert.Equal("Alice", fromName, "from_name")
	hasA, _ := got["has_attachments"].(bool)
	assert.True(hasA, "has_attachments")
	assert.NotContains(got, "attachment_count")
	assert.NotContains(got, "attachment_names")
}

func TestHandleSearch_VectorExplainAcceptsBooleanQueryValue(t *testing.T) {
	t.Parallel()
	require := require.
		New(t)

	store := &mockStore{
		messages: []APIMessage{{
			ID:             42,
			ConversationID: 7,
			Subject:        "Quarterly Plan",
			FromEmail:      "alice@example.com",
			SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		}},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{{MessageID: 42, Score: 0.9, Rank: 1}},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=quarterly&mode=vector&explain=true", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(
		json.NewDecoder(w.Body).Decode(&resp), "decode")

	require.Len(resp.Results, 1, "results")
	assert.Contains(t, resp.Results[0], "score", "explain=true should include score breakdown")
}

// TestHandleSearch_HybridUsesBulkHydration regresses the N+1 bug
// where each hit triggered its own GetMessage call (which fetches
// body, all four recipient sets, labels, and attachments per id —
// roughly 7 queries per hit). Hybrid search must instead make a
// single GetMessagesSummariesByIDs call carrying every hit's id.
func TestHandleSearch_HybridUsesBulkHydration(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{
		messages: []APIMessage{
			{ID: 1, Subject: "first", From: "a@x", Snippet: "..."},
			{ID: 2, Subject: "second", From: "b@x", Snippet: "..."},
			{ID: 3, Subject: "third", From: "c@x", Snippet: "..."},
		},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{
			{MessageID: 1, Score: 0.9, Rank: 1},
			{MessageID: 2, Score: 0.8, Rank: 2},
			{MessageID: 3, Score: 0.7, Rank: 3},
		},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=test&mode=vector", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(int32(0), store.getMessageCalls.Load(),
		"GetMessage call count, want 0 (must use bulk hydration, not per-hit)")
	assert.Equal(int32(1), store.getSummariesByIDsCalls.Load(),
		"GetMessagesSummariesByIDs call count, want 1 (single bulk lookup)")
	wantIDs := []int64{1, 2, 3}
	require.Equal(wantIDs, store.getSummariesByIDsLastIDs, "getSummariesByIDs last ids")
}

func TestHandleSearch_VectorMatchEnrichmentIsOptInAndPageAware(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{
		messages: []APIMessage{
			{ID: 1, Subject: "first", Body: "first body"},
			{ID: 2, Subject: "second", Body: "second body"},
			{ID: 3, Subject: "third", Body: "third body"},
			{ID: 4, Subject: "probe", Body: "probe body"},
		},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		searchHits: []vector.Hit{
			{MessageID: 1, Score: 0.95, Rank: 1},
			{MessageID: 2, Score: 0.90, Rank: 2},
			{MessageID: 3, Score: 0.85, Rank: 3},
			{MessageID: 4, Score: 0.80, Rank: 4},
		},
		chunkHits: map[int64][]vector.ChunkHit{
			2: {{ChunkCharStart: 0, ChunkCharEnd: 11, Score: 0.9}},
			3: {{ChunkCharStart: 0, ChunkCharEnd: 10, Score: 0.7}},
			4: {{ChunkCharStart: 0, ChunkCharEnd: 10, Score: 0.95}},
		},
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/search?q=body&mode=vector&offset=1&page_size=2&include_matches=true&min_score=0.8", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp struct {
		HasMore bool `json:"has_more"`
		Results []struct {
			ID      int64 `json:"id"`
			Matches []struct {
				Snippet string  `json:"snippet"`
				Score   float64 `json:"score"`
			} `json:"matches"`
		} `json:"results"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.True(resp.HasMore, "probe hit should set has_more")
	require.Len(resp.Results, 2, "page results")
	assert.Equal(int64(2), resp.Results[0].ID, "first page id")
	assert.Equal(int64(3), resp.Results[1].ID, "second page id")
	require.Len(resp.Results[0].Matches, 1, "high-score excerpts")
	assert.InDelta(0.9, resp.Results[0].Matches[0].Score, 0.001, "match score")
	assert.Empty(resp.Results[1].Matches, "low-score excerpts")
	assert.Equal([]int64{2, 3}, store.getSummariesByIDsLastIDs, "summary hydration ids")
	assert.Equal(int32(2), store.getMessageCalls.Load(), "body hydration calls")
	assert.Equal([]int64{2, 3}, backend.chunkScoreIDs, "chunk scoring ids")
	assert.Equal(4, backend.searchLimit, "ranking prefix includes one probe")
}

func TestSimilarSearchFilterSelectsOneSource(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("mbox", "alice@example.com")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger()})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/search/similar?message_id=1&source_id=%d", src.ID), nil)
	filter, apiErr := srv.similarSearchFilter(req)
	require.Nil(t, apiErr)
	assert.Equal(t, []int64{src.ID}, filter.SourceIDs)
}

func TestHandleSimilarSearchUsesVectorBackend(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{
		messages: []APIMessage{
			{ID: 1, Subject: "seed", From: "seed@example.com", Snippet: "..."},
			{ID: 2, Subject: "second", From: "a@example.com", Snippet: "..."},
			{ID: 3, Subject: "third", From: "b@example.com", Snippet: "..."},
		},
	}
	cfg := vector.Config{
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 7, Model: "fake", Dimension: 4,
			Fingerprint: cfg.GenerationFingerprint(), State: vector.GenerationActive,
		},
		loadVec: []float32{1, 0, 0, 0},
		searchHits: []vector.Hit{
			{MessageID: 1, Score: 1, Rank: 1},
			{MessageID: 2, Score: 0.9, Rank: 2},
			{MessageID: 3, Score: 0.8, Rank: 3},
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config:    &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:     store,
		VectorCfg: cfg,
		Backend:   backend,
		Logger:    testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1&limit=2&message_type=sms&has_attachment=true", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal([]string{"sms"}, backend.searchFilter.MessageTypes, "message types")
	require.NotNil(backend.searchFilter.HasAttachment, "has attachment filter")
	assert.True(*backend.searchFilter.HasAttachment, "has attachment filter")
	assert.Equal(int32(1), store.getSummariesByIDsCalls.Load(), "bulk hydration calls")
	assert.Equal([]int64{2, 3}, store.getSummariesByIDsLastIDs, "hydrated ids")

	var resp struct {
		SeedMessageID int64 `json:"seed_message_id"`
		Returned      int   `json:"returned"`
		Generation    struct {
			ID int64 `json:"id"`
		} `json:"generation"`
		Messages []MessageSummary `json:"messages"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal(int64(1), resp.SeedMessageID, "seed_message_id")
	assert.Equal(2, resp.Returned, "returned")
	assert.Equal(int64(7), resp.Generation.ID, "generation id")
	require.Len(resp.Messages, 2, "messages")
	assert.Equal(int64(2), resp.Messages[0].ID, "first result")
	assert.Equal(int64(3), resp.Messages[1].ID, "second result")
}

func TestHandleSimilarSearchHasAttachmentFalseDoesNotFilter(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{
		messages: []APIMessage{
			{ID: 1, Subject: "seed", From: "seed@example.com", Snippet: "..."},
			{ID: 2, Subject: "second", From: "a@example.com", Snippet: "..."},
		},
	}
	cfg := vector.Config{
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 7, Model: "fake", Dimension: 4,
			Fingerprint: cfg.GenerationFingerprint(), State: vector.GenerationActive,
		},
		loadVec: []float32{1, 0, 0, 0},
		searchHits: []vector.Hit{
			{MessageID: 1, Score: 1, Rank: 1},
			{MessageID: 2, Score: 0.9, Rank: 2},
		},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config:    &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:     store,
		VectorCfg: cfg,
		Backend:   backend,
		Logger:    testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1&has_attachment=false", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Nil(backend.searchFilter.HasAttachment, "false leaves the attachment-only filter unset")
}

func TestHandleSimilarSearchRejectsInvalidHasAttachment(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := NewServerWithOptions(ServerOptions{
		Config:    &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:     &mockStore{},
		VectorCfg: vector.Config{Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4}},
		Backend:   &fakeVectorBackend{},
		Logger:    testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search/similar?message_id=1&has_attachment=maybe", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
	var errResp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&errResp), "decode error response")
	assert.Equal("invalid_has_attachment", errResp.Error, "error")
	assert.Contains(errResp.Message, "has_attachment", "message names parameter")
}

// TestHandleStats_ContextErrorReturns503 verifies a stats read that overran
// its context budget surfaces as a structured 503, not a generic 500.
func TestHandleStats_ContextErrorReturns503(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	store := &mockStore{statsErr: context.DeadlineExceeded}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store,
		Logger: testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
	var resp ErrorResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal("query_timeout", resp.Error, "error code")
}

// TestSearchReportsHydrationErrors verifies that hybrid and similar search
// answer with an error when they cannot read their hits, instead of a 200 with
// missing results.
func TestSearchReportsHydrationErrors(t *testing.T) {
	t.Parallel()
	cfg := vector.Config{Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4}}
	for _, path := range []string{"/api/v1/search?q=test&mode=vector", "/api/v1/search/similar?message_id=1&limit=2"} {
		for _, tc := range []struct {
			err    error
			status int
			code   string
		}{
			{context.Canceled, http.StatusServiceUnavailable, "query_canceled"},
			{errors.New("disk I/O error"), http.StatusInternalServerError, "internal_error"},
		} {
			t.Run(tc.code+" "+path, func(t *testing.T) {
				backend := &fakeVectorBackend{
					active: &vector.Generation{
						ID: 7, Model: "fake", Dimension: 4,
						Fingerprint: cfg.GenerationFingerprint(), State: vector.GenerationActive,
					},
					loadVec:    []float32{1, 0, 0, 0},
					searchHits: []vector.Hit{{MessageID: 1, Score: 1, Rank: 1}, {MessageID: 2, Score: 0.9, Rank: 2}},
				}
				srv := NewServerWithOptions(ServerOptions{
					Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
					Store:  &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}}, summariesErr: tc.err},
					HybridEngine: hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
						ExpectedFingerprint: cfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10,
					}),
					VectorCfg: cfg,
					Backend:   backend,
					Logger:    testLogger(),
				})
				w := httptest.NewRecorder()
				srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))

				require.Equal(t, tc.status, w.Code, w.Body.String())
				var resp ErrorResponse
				require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
				assert.Equal(t, tc.code, resp.Error)
			})
		}
	}
}

type deadlineMarksStore struct{ *mockStore }

func (deadlineMarksStore) LoadMessageMarks(context.Context, []int64) (map[int64]store.MessageMarks, error) {
	return nil, context.DeadlineExceeded
}

func TestHandleSearch_MarksDeadlineReportsHydration(t *testing.T) {
	t.Parallel()
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 1, Model: "fake", Dimension: 4, Fingerprint: "fake:4", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: 0.9, Rank: 1}},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{},
		Store:        deadlineMarksStore{&mockStore{messages: []APIMessage{{ID: 1}}}},
		HybridEngine: hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10}),
		Backend:      backend,
		Logger:       testLogger(),
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=test&mode=vector", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	var resp SearchErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal(t, "query_timeout", resp.Error)
	require.NotNil(t, resp.Details)
	assert.Equal(t, "hydration", resp.Details.Phase)
}

// TestHandleSearch_HybridPoolSaturatedAlwaysEmitted regression-guards
// the wire-level contract that pool_saturated is always present on a
// successful hybrid response (never omitted, never null). Without an
// explicit test, an `omitempty` slip on the response struct would
// silently drop the field for false values — clients that read
// "pool not saturated" as a positive signal would break.
func TestHandleSearch_HybridPoolSaturatedAlwaysEmitted(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	store := &mockStore{}
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID: 1, Model: "fake", Dimension: 4,
			Fingerprint: "fake:4", State: vector.GenerationActive,
		},
		// No hits → pool_saturated will be false (len(hits) < limit).
		searchHits: nil,
	}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})
	srv := NewServerWithOptions(ServerOptions{
		Config:       &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:        store,
		HybridEngine: engine,
		Backend:      backend,
		Logger:       testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&mode=vector", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var raw map[string]json.RawMessage
	require.NoError(json.Unmarshal(w.Body.Bytes(), &raw), "decode raw")
	val, exists := raw["pool_saturated"]
	require.True(exists, "pool_saturated key missing from successful response; want present (raw=%s)", w.Body.String())
	assert.Equal("false", string(val), "pool_saturated")
	var timings map[string]int64
	require.NoError(json.Unmarshal(raw["timings"], &timings), "decode timings")
	assert.Contains(timings, "query_embedding_ms")
	assert.Contains(timings, "retrieval_ms")
	assert.Contains(timings, "hydration_ms")
}

func TestHandleSearch_HybridRankingLimitReached(t *testing.T) {
	t.Parallel()
	srv, store := newTestServerWithMockStore(t)
	backend := &fakeVectorBackend{active: &vector.Generation{
		ID: 1, Model: "fake", Dimension: 4, Fingerprint: "fake:4", State: vector.GenerationActive,
	}}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{
		ExpectedFingerprint: "fake:4", RRFK: 60, KPerSignal: 10,
	})

	store.messages = []APIMessage{{ID: 1}, {ID: 2}, {ID: 3}}
	srv.SetVectorFeatures(engine, nil, backend, vector.Config{
		Search: vector.SearchConfig{MaxPageSizeHybrid: new(2)},
	})
	for _, tc := range []struct {
		name    string
		hits    []vector.Hit
		wantCap int
	}{
		{name: "complete", hits: []vector.Hit{{MessageID: 1}, {MessageID: 2}}, wantCap: 0},
		{name: "overflow", hits: []vector.Hit{{MessageID: 1}, {MessageID: 2}, {MessageID: 3}}, wantCap: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			backend.searchHits = tc.hits
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=hello&mode=vector&offset=1&page_size=1", nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var page hybridSearchResponse
			require.NoError(json.Unmarshal(w.Body.Bytes(), &page))
			assert.False(page.HasMore, "stop pagination at the configured cap")
			require.Len(page.Results, 1)
			assert.Equal(int64(2), page.Results[0].ID)
			assert.Equal(3, backend.searchLimit, "probe beyond the returned page")
			assert.Equal(tc.wantCap, page.RankingLimitReached)
		})
	}
}

// mapKeys returns the keys of a map[string]interface{} for use in
// assertion error messages.
func mapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestHandleSearch_HybridModePaginationUnsupported(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=test&mode=vector&page=2", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "failed to decode error response")
	assert.Equal(t, "pagination_unsupported", errResp.Error, "error")
}

func TestHandleSearch_UnknownMode(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=test&mode=bogus", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())

	var errResp ErrorResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&errResp), "failed to decode error response")
	assert.Equal(t, "invalid_mode", errResp.Error, "error")
}

func TestHandleQuery_EngineUnavailable503(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		engine  query.Engine
		mode    string
		message string
	}{
		{
			name:    "PostgreSQL",
			engine:  query.NewPostgreSQLEngine(nil),
			mode:    AnalyticsModePostgres,
			message: "SQL queries require a SQLite archive; this archive uses PostgreSQL",
		},
		{
			name:    "SQLite",
			engine:  query.NewSQLiteEngine(nil),
			message: ErrSQLQueryEngineUnavailable.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServerWithOptions(ServerOptions{
				Config:        &config.Config{},
				Engine:        tc.engine,
				AnalyticsMode: tc.mode,
				Logger:        testLogger(),
			})

			w := postExploreJSON(t, srv, "/api/v1/query", `{"sql":"SELECT 1"}`)
			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			resp := decodeErrorEnvelope(t, w)
			assert.Equal(t, "engine_unavailable", resp.Error)
			assert.Equal(t, tc.message, resp.Message)
		})
	}
}

func TestHandleQuery_DuckDBInitializing503(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{AnalyticsModeInitializing, AnalyticsModeSQLFallback} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			cfg := &config.Config{
				Server: config.ServerConfig{APIPort: 8080},
			}
			runnerCalled := false
			srv := NewServerWithOptions(ServerOptions{
				Config:                        cfg,
				Engine:                        &querytest.MockEngine{},
				AnalyticsMode:                 mode,
				AnalyticsInitializationActive: true,
				SQLQueryRunner: func(context.Context, string, bool) (*query.QueryResult, *CacheBuildAccepted, error) {
					runnerCalled = true
					return &query.QueryResult{}, nil, nil
				},
				Logger: testLogger(),
			})

			body := `{"sql": "SELECT 1"}`
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/query", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()

			srv.Router().ServeHTTP(w, req)

			assert.Equal(http.StatusServiceUnavailable, w.Code, "status (body: %s)", w.Body.String())
			var errResp ErrorResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&errResp), "failed to decode error response")
			assert.Equal("engine_unavailable", errResp.Error, "error")
			assert.Equal(AnalyticsInitializingMessage, errResp.Message)
			assert.False(runnerCalled, "initializing DuckDB must not fall through to the SQLite query runner")
		})
	}
}

// fakeVectorBackend is a test stub implementing vector.Backend. Tests
// that need canned ANN hits set searchHits/searchErr; Stats and the
// generation-resolution paths use the other fields.
type fakeVectorBackend struct {
	active        *vector.Generation
	building      *vector.Generation
	stats         vector.Stats
	loadVec       []float32
	loadErr       error
	searchHits    []vector.Hit
	searchErr     error
	searchFilter  vector.Filter
	searchLimit   int
	chunkHits     map[int64][]vector.ChunkHit
	chunkScoreIDs []int64
	rejected      int64
}

func (f *fakeVectorBackend) CreateGeneration(_ context.Context, _ string, _ int, _ string) (vector.GenerationID, error) {
	return 0, errors.New("not implemented")
}
func (f *fakeVectorBackend) ActivateGeneration(_ context.Context, _ vector.GenerationID, _ bool) error {
	return errors.New("not implemented")
}
func (f *fakeVectorBackend) RetireGeneration(_ context.Context, _ vector.GenerationID, _ bool) error {
	return errors.New("not implemented")
}
func (f *fakeVectorBackend) ActiveGeneration(_ context.Context) (vector.Generation, error) {
	if f.active == nil {
		return vector.Generation{}, vector.ErrNoActiveGeneration
	}
	return *f.active, nil
}
func (f *fakeVectorBackend) BuildingGeneration(_ context.Context) (*vector.Generation, error) {
	return f.building, nil
}
func (f *fakeVectorBackend) Upsert(_ context.Context, _ vector.GenerationID, _ []vector.Chunk) error {
	return errors.New("not implemented")
}
func (f *fakeVectorBackend) Search(
	_ context.Context, _ vector.GenerationID, _ []float32, limit int, filter vector.Filter,
) ([]vector.Hit, error) {
	f.searchFilter = filter
	f.searchLimit = limit
	return f.searchHits, f.searchErr
}
func (f *fakeVectorBackend) ScoreMessageChunks(
	_ context.Context, _ vector.GenerationID, messageID int64, _ []float32,
) ([]vector.ChunkHit, error) {
	f.chunkScoreIDs = append(f.chunkScoreIDs, messageID)
	return f.chunkHits[messageID], nil
}
func (f *fakeVectorBackend) Delete(_ context.Context, _ vector.GenerationID, _ []int64) error {
	return errors.New("not implemented")
}
func (f *fakeVectorBackend) Stats(_ context.Context, _ vector.GenerationID) (vector.Stats, error) {
	return f.stats, nil
}
func (f *fakeVectorBackend) LoadVector(_ context.Context, _ int64) ([]float32, error) {
	return f.loadVec, f.loadErr
}
func (f *fakeVectorBackend) ResetWatermarkBelow(_ context.Context, _ int64) error {
	return nil
}
func (f *fakeVectorBackend) EmbeddedMessageCount(_ context.Context, _ vector.GenerationID) (int64, error) {
	return 0, errors.New("not implemented")
}
func (f *fakeVectorBackend) CountRejectedPersons(_ context.Context, _ vector.GenerationID) (int64, error) {
	return f.rejected, nil
}
func (f *fakeVectorBackend) Close() error { return nil }

func TestHandleStats_VectorEnabledWithActive(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	backend := &fakeVectorBackend{
		active: &vector.Generation{
			ID:          5,
			Model:       "nomic-embed",
			Dimension:   768,
			Fingerprint: "nomic-embed:768",
			State:       vector.GenerationActive,
		},
		stats:    vector.Stats{EmbeddingCount: 100, PendingCount: 7, StorageBytes: 4096},
		rejected: 3,
	}

	store := &mockStore{
		stats: &StoreStats{
			MessageCount: 100,
			ThreadCount:  50,
			SourceCount:  1,
		},
	}
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
	}
	sched := newMockScheduler()
	srv := NewServerWithOptions(ServerOptions{
		Config:    cfg,
		Store:     store,
		Backend:   backend,
		Scheduler: sched,
		Logger:    testLogger(),
	})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	w := httptest.NewRecorder()

	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())

	var resp map[string]any
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")

	vs, ok := resp["vector_search"].(map[string]any)
	require.True(ok, "expected 'vector_search' object, got %T: %v", resp["vector_search"], resp["vector_search"])

	assert.Equal(true, vs["enabled"], "enabled")
	assert.InDelta(float64(7), vs["missing_embeddings_total"], 1e-9, "missing_embeddings_total")
	assert.InDelta(float64(3), vs["person_coverage_rejected"], 1e-9, "person_coverage_rejected")

	active, ok := vs["active_generation"].(map[string]any)
	require.True(ok, "expected 'vector_search.active_generation' object, got %T", vs["active_generation"])

	assert.InDelta(float64(100), active["message_count"], 1e-9, "message_count")
	assert.Equal("nomic-embed", active["model"], "model")
	assert.InDelta(float64(5), active["id"], 1e-9, "id")
	assert.InDelta(float64(768), active["dimension"], 1e-9, "dimension")
	assert.Equal("nomic-embed:768", active["fingerprint"], "fingerprint")
	assert.Equal("active", active["state"], "state")

	assert.NotContains(vs, "building_generation",
		"expected 'building_generation' to be absent when there is no building generation")
}

// inlineURL builds the inline endpoint URL for a given message ID and CID,
// URL-encoding the CID so values with reserved characters (including `/`)
// round-trip correctly.
func inlineURL(id int64, cid string) string {
	return fmt.Sprintf("/api/v1/messages/%d/inline?cid=%s", id, url.QueryEscape(cid))
}

// rawMIMEWithImagePart returns a multipart MIME message containing a single
// image part with the given Content-ID, content type, and Content-Disposition
// (typically "inline" or "attachment").
func rawMIMEWithImagePart(cid, contentType, disposition string, body []byte) []byte {
	boundary := "test-boundary-123"
	var b strings.Builder
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: multipart/related; boundary=\"" + boundary + "\"\r\n")
	b.WriteString("Subject: test\r\n")
	b.WriteString("\r\n")
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/html; charset=utf-8\r\n\r\n")
	b.WriteString("<html><body><img src=\"cid:" + cid + "\"></body></html>\r\n")
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: " + contentType + "\r\n")
	b.WriteString("Content-Disposition: " + disposition + "\r\n")
	b.WriteString("Content-ID: <" + cid + ">\r\n")
	b.WriteString("Content-Transfer-Encoding: base64\r\n")
	b.WriteString("\r\n")
	b.WriteString(base64.StdEncoding.EncodeToString(body))
	b.WriteString("\r\n--" + boundary + "--\r\n")
	return []byte(b.String())
}

// rawMIMEWithInlineImage is a convenience wrapper for the common inline case.
func rawMIMEWithInlineImage(cid, contentType string, body []byte) []byte {
	return rawMIMEWithImagePart(cid, contentType, "inline", body)
}

type archiveRawMessageStore struct {
	*mockStore

	raw []byte
}

func (s *archiveRawMessageStore) GetArchivedMessageRaw(context.Context, int64) ([]byte, error) {
	return append([]byte(nil), s.raw...), nil
}

func TestHandleMessageInlineUsesArchiveAwareRawAuthority(t *testing.T) {
	t.Parallel()
	raw := rawMIMEWithInlineImage("retained@example", "image/png", []byte("retained"))
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &archiveRawMessageStore{mockStore: &mockStore{stats: &StoreStats{}}, raw: raw},
		Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(7, "retained@example"), nil))

	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "retained", response.Body.String())
}

func TestHandleMessageInline_ImagePNG(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	imgData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	raw := rawMIMEWithInlineImage("logo@example", "image/png", imgData)

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "logo@example"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("image/png", w.Header().Get("Content-Type"), "Content-Type")
	cc := w.Header().Get("Cache-Control")
	assert.Contains(cc, "private", "Cache-Control should contain 'private'")
	assert.NotContains(cc, "public", "Cache-Control must not contain 'public'")
	assert.Equal("inline", w.Header().Get("Content-Disposition"), "Content-Disposition")
	assert.Equal(imgData, w.Body.Bytes(), "response body")
}

func TestHandleMessageInline_ReservedCharactersInContentID(t *testing.T) {
	t.Parallel()
	for _, cid := range []string{"part1.abc+def@x.example", "part1%20abc@x.example"} {
		t.Run(cid, func(t *testing.T) {
			t.Parallel()
			engine := &querytest.MockEngine{
				RawMessages: map[int64][]byte{1: rawMIMEWithInlineImage(cid, "image/png", []byte("png"))},
			}
			srv := newTestServerWithEngine(t, engine)

			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, cid), nil))

			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, "png", w.Body.String())
		})
	}

	t.Run("percent-encoded header matches unencoded cid fallback", func(t *testing.T) {
		t.Parallel()
		engine := &querytest.MockEngine{
			RawMessages: map[int64][]byte{1: rawMIMEWithInlineImage("part1.abc%2Bdef@x.example", "image/png", []byte("encoded-png"))},
		}
		srv := newTestServerWithEngine(t, engine)

		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "part1.abc+def@x.example"), nil))

		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "encoded-png", w.Body.String())
	})

	t.Run("exact Content-ID takes precedence over decoded fallback", func(t *testing.T) {
		t.Parallel()
		raw := []byte(
			"From: sender@example.org\r\n" +
				"To: recipient@example.org\r\n" +
				"Subject: Inline priority\r\n" +
				"MIME-Version: 1.0\r\n" +
				"Content-Type: multipart/related; boundary=\"prio-bound\"\r\n" +
				"\r\n" +
				"--prio-bound\r\n" +
				"Content-Type: text/html; charset=utf-8\r\n" +
				"\r\n" +
				"<img src=\"cid:part1.abc+def@x.example\"><img src=\"cid:part1.abc%2Bdef@x.example\">\r\n" +
				"--prio-bound\r\n" +
				"Content-Type: image/png\r\n" +
				"Content-Disposition: inline\r\n" +
				"Content-ID: <part1.abc%2Bdef@x.example>\r\n" +
				"\r\n" +
				"encoded-png\r\n" +
				"--prio-bound\r\n" +
				"Content-Type: image/png\r\n" +
				"Content-Disposition: inline\r\n" +
				"Content-ID: <part1.abc+def@x.example>\r\n" +
				"\r\n" +
				"literal-png\r\n" +
				"--prio-bound--\r\n",
		)
		engine := &querytest.MockEngine{RawMessages: map[int64][]byte{1: raw}}
		srv := newTestServerWithEngine(t, engine)

		wLiteral := httptest.NewRecorder()
		srv.Router().ServeHTTP(wLiteral, httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "part1.abc+def@x.example"), nil))
		require.Equal(t, http.StatusOK, wLiteral.Code, wLiteral.Body.String())
		assert.Equal(t, "literal-png", wLiteral.Body.String())

		wEncoded := httptest.NewRecorder()
		srv.Router().ServeHTTP(wEncoded, httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "part1.abc%2Bdef@x.example"), nil))
		require.Equal(t, http.StatusOK, wEncoded.Code, wEncoded.Body.String())
		assert.Equal(t, "encoded-png", wEncoded.Body.String())
	})
}

// TestHandleMessageInline_NonInlineSkipped ensures that a part with a matching
// Content-ID but Content-Disposition: attachment is not served via the inline
// endpoint — only parts flagged IsInline by the MIME parser should be reachable.
func TestHandleMessageInline_NonInlineSkipped(t *testing.T) {
	t.Parallel()
	imgData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	raw := rawMIMEWithImagePart("logo@example", "image/png", "attachment", imgData)

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "logo@example"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "status for non-inline attachment")
}

func TestHandleMessageInline_RejectsXHTML(t *testing.T) {
	t.Parallel()
	raw := rawMIMEWithInlineImage("evil@nasty", "application/xhtml+xml", []byte("<script>alert(1)</script>"))

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "evil@nasty"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnsupportedMediaType, w.Code, "status for application/xhtml+xml inline part")
}

func TestHandleMessageInline_RejectsSVG(t *testing.T) {
	t.Parallel()
	raw := rawMIMEWithInlineImage("vuln@svg", "image/svg+xml", []byte("<svg onload='alert(1)'/>"))

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "vuln@svg"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusUnsupportedMediaType, w.Code, "status for image/svg+xml inline part")
}

func TestHandleMessageInline_CIDNotFound(t *testing.T) {
	t.Parallel()
	raw := rawMIMEWithInlineImage("logo@example", "image/png", []byte{0x89, 'P', 'N', 'G'})

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "nonexistent@cid"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "status")
}

func TestHandleMessageInline_NoEngine(t *testing.T) {
	t.Parallel()
	srv, _ := newTestServerWithMockStore(t)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "any@cid"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusServiceUnavailable, w.Code, "status")
}

func TestHandleMessageInline_MessageNotFound(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(999, "any@cid"), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code, "status")
}

// TestHandleMessageInline_CIDWithSlash verifies that Content-IDs containing
// `/` round-trip correctly through the query parameter.
func TestHandleMessageInline_CIDWithSlash(t *testing.T) {
	t.Parallel()
	cid := "path/with/slashes@example.com"
	imgData := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	raw := rawMIMEWithInlineImage(cid, "image/png", imgData)

	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: raw},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, cid), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal(t, imgData, w.Body.Bytes(), "response body")
}

// TestHandleMessageInline_MissingCID verifies that a request without the
// `cid` query parameter returns 400.
func TestHandleMessageInline_MissingCID(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{
		RawMessages: map[int64][]byte{1: rawMIMEWithInlineImage("logo@example", "image/png", []byte{0x89})},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1/inline", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "status for missing cid")
}

// TestHandleMessageInline_UnsupportedEngine verifies that engines which
// can't fetch raw MIME (Postgres scaffold, remote engine) surface a stable
// 501 instead of a generic 500.
func TestHandleMessageInline_UnsupportedEngine(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"ErrNotImplemented", query.ErrNotImplemented},
		{"ErrNotSupported", daemonclient.ErrNotSupported},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			engine := &querytest.MockEngine{
				GetMessageRawFunc: func(_ context.Context, _ int64) ([]byte, error) {
					return nil, tc.err
				},
			}
			srv := newTestServerWithEngine(t, engine)

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(1, "logo@example"), nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)

			assert.Equal(t, http.StatusNotImplemented, w.Code, "status")
		})
	}
}

// inlineImagePart describes one inline image for a multi-CID MIME fixture.
type inlineImagePart struct {
	cid         string
	contentType string
	body        []byte
}

// rawMIMEWithInlineImages builds a multipart/related message whose HTML body
// references each part by cid and carries every part as an inline attachment.
// This exercises the fan-out path where opening one message triggers many
// per-cid requests.
func rawMIMEWithInlineImages(parts []inlineImagePart) []byte {
	boundary := "test-boundary-multi"
	var b strings.Builder
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: multipart/related; boundary=\"" + boundary + "\"\r\n")
	b.WriteString("Subject: test\r\n\r\n")
	b.WriteString("--" + boundary + "\r\n")
	b.WriteString("Content-Type: text/html; charset=utf-8\r\n\r\n<html><body>")
	for _, p := range parts {
		b.WriteString("<img src=\"cid:" + p.cid + "\">")
	}
	b.WriteString("</body></html>\r\n")
	for _, p := range parts {
		b.WriteString("--" + boundary + "\r\n")
		b.WriteString("Content-Type: " + p.contentType + "\r\n")
		b.WriteString("Content-Disposition: inline\r\n")
		b.WriteString("Content-ID: <" + p.cid + ">\r\n")
		b.WriteString("Content-Transfer-Encoding: base64\r\n\r\n")
		b.WriteString(base64.StdEncoding.EncodeToString(p.body))
		b.WriteString("\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return []byte(b.String())
}

// countingRawEngine wraps a raw-MIME map and counts how many times the raw
// bytes are loaded, which is a faithful proxy for how many times the handler
// parses the message: the parse-once cache loads and parses together inside a
// single singleflight call, so a load count of 1 proves a single parse.
type countingRawEngine struct {
	querytest.MockEngine

	raw   []byte
	loads atomic.Int64
}

func (e *countingRawEngine) GetMessageRaw(ctx context.Context, id int64) ([]byte, error) {
	if e.GetMessageRawFunc != nil {
		return e.GetMessageRawFunc(ctx, id)
	}
	e.loads.Add(1)
	return append([]byte(nil), e.raw...), nil
}

func inlineImageFixture(n int) []inlineImagePart {
	parts := make([]inlineImagePart, n)
	for i := range parts {
		parts[i] = inlineImagePart{
			cid:         fmt.Sprintf("img%d@example", i),
			contentType: "image/png",
			body:        fmt.Appendf(nil, "PNG-DATA-%d", i),
		}
	}
	return parts
}

// inlineTestMessageID is the message id every inline-handler test fixture is
// stored under.
const inlineTestMessageID int64 = 1

func requestInline(t *testing.T, srv *Server, cid string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, inlineURL(inlineTestMessageID, cid), nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func TestHandleMessageInline_LegacyCSVRecovery(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	raw := testemail.LegacyCSV(true, testemail.LegacyCSVOptions{
		Body:      `<p>Example body<img src="cid:logo@example.org"></p>`,
		InlinePNG: true,
	})
	engine := &querytest.MockEngine{RawMessages: map[int64][]byte{1: raw}}
	srv := newTestServerWithEngine(t, engine)

	w := requestInline(t, srv, "logo@example.org")
	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, w.Body.Bytes())
}

// TestHandleMessageInline_ParseOnce verifies that fetching every distinct cid
// of one message loads and parses the raw MIME exactly once while each cid still
// returns its own bytes and content type.
func TestHandleMessageInline_ParseOnce(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	parts := inlineImageFixture(8)
	engine := &countingRawEngine{raw: rawMIMEWithInlineImages(parts)}
	srv := newTestServerWithEngine(t, engine)

	for _, p := range parts {
		w := requestInline(t, srv, p.cid)
		require.Equal(http.StatusOK, w.Code, "status for %s (body: %s)", p.cid, w.Body.String())
		assert.Equal("image/png", w.Header().Get("Content-Type"), "content type for %s", p.cid)
		assert.Equal(p.body, w.Body.Bytes(), "body for %s", p.cid)
	}
	assert.Equal(int64(1), engine.loads.Load(), "raw loads (parses) for 8 distinct cids")
}

// TestHandleMessageInline_ConcurrentSingleParse verifies that a burst of
// concurrent first-fetches for the same message collapses to one parse via
// singleflight, and every response is correct.
func TestHandleMessageInline_ConcurrentSingleParse(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parts := inlineImageFixture(4)
		engine := &countingRawEngine{raw: rawMIMEWithInlineImages(parts)}
		// Block the first load until all goroutines are in flight so they contend
		// on the same singleflight key rather than serializing behind a fast cache
		// fill.
		release := make(chan struct{})
		var gate sync.Once
		engine.GetMessageRawFunc = func(_ context.Context, _ int64) ([]byte, error) {
			gate.Do(func() { <-release })
			engine.loads.Add(1)
			return append([]byte(nil), engine.raw...), nil
		}
		srv := newTestServerWithEngine(t, engine)
		defer func() { require.NoError(t, srv.Shutdown(t.Context()), "shutdown"); synctest.Wait() }()

		const n = 16
		var wg sync.WaitGroup
		codes := make([]int, n)
		for i := range n {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				codes[idx] = requestInline(t, srv, parts[idx%len(parts)].cid).Code
			}(i)
		}
		// Wait until all request goroutines are blocked on the first load.
		synctest.Wait()
		close(release)
		wg.Wait()

		for i, code := range codes {
			assert.Equal(t, http.StatusOK, code, "status for request %d", i)
		}
		assert.Equal(t, int64(1), engine.loads.Load(), "raw loads (parses) under concurrent fan-out")
	})
}

// TestHandleMessageInline_RawTooLarge verifies that a raw message over the size
// cap is rejected before parsing with 413.
func TestHandleMessageInline_RawTooLarge(t *testing.T) {
	t.Parallel()
	oversized := bytes.Repeat([]byte("x"), inlinecache.MaxRawBytes+1)
	engine := &querytest.MockEngine{RawMessages: map[int64][]byte{1: oversized}}
	srv := newTestServerWithEngine(t, engine)

	w := requestInline(t, srv, "any@cid")
	assert.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "status for oversized raw")
}

// TestHandleMessageInline_TooManyParts verifies that a message carrying more
// than the distinct-part cap is denied wholesale.
func TestHandleMessageInline_TooManyParts(t *testing.T) {
	t.Parallel()
	parts := inlineImageFixture(inlinecache.MaxPartsPerMessage + 1)
	engine := &querytest.MockEngine{RawMessages: map[int64][]byte{1: rawMIMEWithInlineImages(parts)}}
	srv := newTestServerWithEngine(t, engine)

	w := requestInline(t, srv, parts[0].cid)
	assert.Equal(t, http.StatusUnprocessableEntity, w.Code, "status for too many inline parts")
}

// TestHandleMessageInline_TwoCIDsHappyPath verifies the ordinary small-message
// case: both cids serve their own bytes.
func TestHandleMessageInline_TwoCIDsHappyPath(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	parts := []inlineImagePart{
		{cid: "a@example", contentType: "image/png", body: []byte{0x89, 'P', 'N', 'G'}},
		{cid: "b@example", contentType: "image/gif", body: []byte("GIF89a-data")},
	}
	engine := &querytest.MockEngine{RawMessages: map[int64][]byte{1: rawMIMEWithInlineImages(parts)}}
	srv := newTestServerWithEngine(t, engine)

	first := requestInline(t, srv, "a@example")
	require.Equal(http.StatusOK, first.Code, "status for a@example (body: %s)", first.Body.String())
	assert.Equal("image/png", first.Header().Get("Content-Type"), "content type a")
	assert.Equal(parts[0].body, first.Body.Bytes(), "body a")

	second := requestInline(t, srv, "b@example")
	require.Equal(http.StatusOK, second.Code, "status for b@example (body: %s)", second.Body.String())
	assert.Equal("image/gif", second.Header().Get("Content-Type"), "content type b")
	assert.Equal(parts[1].body, second.Body.Bytes(), "body b")

	unknown := requestInline(t, srv, "missing@example")
	assert.Equal(http.StatusNotFound, unknown.Code, "status for unknown cid")
}

// TestHandleGetMessage_EngineUnsupportedFallsBackToStore verifies that when
// the configured engine reports the operation is unsupported, the handler
// falls through to the store path so engine-only errors don't break detail
// responses for engines that don't implement GetMessage.
func TestHandleGetMessage_EngineUnsupportedFallsBackToStore(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{
		GetMessageFunc: func(_ context.Context, _ int64) (*query.MessageDetail, error) {
			return nil, query.ErrNotImplemented
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal(t, "Test Subject", resp["subject"], "subject (store path response)")
}

// newAttachmentTestServer builds a Server whose config points at a temp data
// dir, so AttachmentsDir() resolves to a writable location for seeding files.
func newAttachmentTestServer(t *testing.T, engine *querytest.MockEngine) (*Server, *config.Config) {
	t.Helper()
	cfg := &config.Config{
		Server: config.ServerConfig{APIPort: 8080},
		Data:   config.DataConfig{DataDir: t.TempDir()},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config:    cfg,
		Store:     &mockStore{},
		Engine:    engine,
		Scheduler: newMockScheduler(),
		Logger:    testLogger(),
	})
	return srv, cfg
}

// seedAttachmentFile writes content to the content-addressed path under the
// attachments dir (attachmentsDir/<hash[:2]>/<hash>).
func seedAttachmentFile(t *testing.T, cfg *config.Config, hash string, content []byte) {
	t.Helper()
	dir := filepath.Join(cfg.AttachmentsDir(), hash[:2])
	require.NoError(t, os.MkdirAll(dir, 0o755), "mkdir attachment dir")
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash), content, 0o644), "write attachment file")
}

func TestHandleGetAttachmentContent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hash := strings.Repeat("a1", 32) // 64 hex chars
	content := []byte("hello attachment world")

	engine := &querytest.MockEngine{
		AttachmentsByHash: map[string][]query.AttachmentInfo{
			hash: {{ID: 7, Filename: "report.pdf", MimeType: "application/pdf", Size: int64(len(content)), ContentHash: hash}},
		},
	}
	srv, cfg := newAttachmentTestServer(t, engine)
	seedAttachmentFile(t, cfg, hash, content)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("application/pdf", w.Header().Get("Content-Type"), "Content-Type")
	assert.Equal(`attachment; filename="report.pdf"`, w.Header().Get("Content-Disposition"), "Content-Disposition")
	assert.Equal(strconv.Itoa(len(content)), w.Header().Get("Content-Length"), "Content-Length")
	assert.Equal("no-store", w.Header().Get("Cache-Control"), "Cache-Control")
	assert.Equal(content, w.Body.Bytes(), "body")
}

func TestHandleGetAttachmentContent_HashlessAliasFallback(t *testing.T) {
	for _, provider := range []string{"slack"} {
		t.Run(provider, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
			content := []byte("retained attachment bytes")
			hash := fmt.Sprintf("%x", sha256.Sum256(content))
			path := hash[:2] + "/" + hash
			donor := f.CreateMessage("donor")
			require.NoError(f.Store.UpsertAttachment(t.Context(), donor, "donor.bin", "application/octet-stream", path, hash, len(content)))
			require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), f.CreateMessage("alias"), store.AttachmentWrite{
				SourceAttachmentID: provider + ":alias", Filename: "retained.pdf", MIMEType: "application/pdf",
				StoragePath: path, Size: int64(len(content)),
			}))
			seedAttachmentFile(t, cfg, hash, content)
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM messages WHERE id=?`), donor)
			require.NoError(err)
			bs, err := attachmentstore.New(packcatalog.New(f.Store), cfg.AttachmentsDir())
			require.NoError(err)
			t.Cleanup(func() { assert.NoError(bs.Close()) })
			_, _, err = bs.OpenStream(t.Context(), hash)
			require.ErrorIs(err, os.ErrNotExist)
			srv := NewServerWithOptions(ServerOptions{
				Config: cfg, Store: f.Store, BlobStore: bs,
				Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()), Logger: testLogger(),
			})
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(http.StatusOK, w.Code, w.Body.String())
			assert.Equal("application/pdf", w.Header().Get("Content-Type"))
			assert.Equal(`attachment; filename="retained.pdf"`, w.Header().Get("Content-Disposition"))
			assert.Equal(strconv.Itoa(len(content)), w.Header().Get("Content-Length"))
			assert.Equal(content, w.Body.Bytes())
		})
	}
}

func TestHandleGetAttachmentContent_MissingMimeAndFilename(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hash := strings.Repeat("bc", 32)
	content := []byte{0x00, 0x01, 0x02}

	engine := &querytest.MockEngine{
		AttachmentsByHash: map[string][]query.AttachmentInfo{
			hash: {{ID: 8, Size: int64(len(content)), ContentHash: hash}}, // no Filename, no MimeType
		},
	}
	srv, cfg := newAttachmentTestServer(t, engine)
	seedAttachmentFile(t, cfg, hash, content)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("application/octet-stream", w.Header().Get("Content-Type"), "Content-Type")
	assert.Equal("attachment", w.Header().Get("Content-Disposition"), "Content-Disposition")
}

func TestHandleGetAttachmentContent_InvalidHash(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	srv, _ := newAttachmentTestServer(t, &querytest.MockEngine{})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/not-a-valid-hash/content", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusBadRequest, w.Code, "status (body: %s)", w.Body.String())
}

func TestHandleGetAttachmentContent_UnknownHash(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	// Valid hash shape, but no metadata row for it.
	srv, _ := newAttachmentTestServer(t, &querytest.MockEngine{})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+strings.Repeat("de", 32)+"/content", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusNotFound, w.Code, "status (body: %s)", w.Body.String())
}

func TestHandleGetAttachmentContent_MetadataButFileMissing(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	hash := strings.Repeat("ef", 32)
	engine := &querytest.MockEngine{
		AttachmentsByHash: map[string][]query.AttachmentInfo{
			hash: {{ID: 9, Filename: "gone.bin", MimeType: "application/octet-stream", Size: 10, ContentHash: hash}},
		},
	}
	srv, _ := newAttachmentTestServer(t, engine) // note: no seedAttachmentFile

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/attachments/"+hash+"/content", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	assert.Equal(http.StatusNotFound, w.Code, "status (body: %s)", w.Body.String())
}

func TestResolveRecordedAttachmentPathRejectsUnsafePaths(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	attachmentsDir := t.TempDir()

	for _, storagePath := range []string{
		"../outside.bin",
		filepath.Join(string(filepath.Separator), "absolute.bin"),
		"https://example.com/attachment.bin",
	} {
		_, err := resolveRecordedAttachmentPath(attachmentsDir, storagePath)
		assert.Error(err, "storage path %q", storagePath)
	}
}

// TestHandleGetMessage_ExposesAttachmentContentHash verifies the message
// detail response carries each attachment's content_hash, so a client can
// discover the hash to pass to GET /api/v1/attachments/{hash}/content.
func TestHandleGetMessage_ExposesAttachmentContentHash(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	hash := strings.Repeat("ab", 32)
	engine := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			1: {
				ID:             1,
				Subject:        "With attachment",
				SentAt:         time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
				HasAttachments: true,
				Attachments: []query.AttachmentInfo{
					{ID: 5, Filename: "report.pdf", MimeType: "application/pdf", Size: 1234, ContentHash: hash},
				},
			},
		},
	}
	srv := newTestServerWithEngine(t, engine)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/1", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp struct {
		Attachments []map[string]any `json:"attachments"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	require.Len(resp.Attachments, 1, "attachments")
	assert.Equal(hash, resp.Attachments[0]["content_hash"], "content_hash")
}

// TestStatsReportsTextLaneSeparatelyFromMultimodal verifies a multimodal-only
// daemon does not advertise text-vector capability: the shared status is
// ready (the visual lane works), but vector_text_status is disabled so MCP
// text-tool registration can consult the lane that actually backs it.
func TestStatsReportsTextLaneSeparatelyFromMultimodal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &mockStore{},
		Logger: testLogger(),
	})
	srv.SetVectorFeatures(nil, nil, nil, vector.Config{Multimodal: vector.MultimodalConfig{Enabled: true}})
	srv.SetVisualSearch(&visual.SearchService{})

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(http.StatusOK, w.Code, w.Body.String())
	var resp struct {
		VectorStatus       string `json:"vector_status"`
		VectorTextStatus   string `json:"vector_text_status"`
		VectorVisualStatus string `json:"vector_visual_status"`
	}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp))
	assert.Equal("ready", resp.VectorStatus)
	assert.Equal("disabled", resp.VectorTextStatus,
		"a multimodal-only daemon must not advertise text-vector capability")
	assert.Equal("ready", resp.VectorVisualStatus,
		"the visual lane reports its own readiness for MCP capability probes")
}

func TestHandleAggregatesEchoesNormalizedSourceIDs(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, &querytest.MockEngine{})
	w := doGet(t.Context(), srv, "/api/v1/aggregates?view_type=senders&source_id=99&source_ids=8,7&source_ids=8")

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var response map[string]any
	require.NoError(t, json.NewDecoder(w.Body).Decode(&response))
	assert.Equal(t, []any{float64(7), float64(8)}, response["applied_source_ids"])
}

func TestHandleFilteredMessagesUsesSourceIDsAndEchoesThem(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	var captured query.MessageFilter
	engine := &querytest.MockEngine{
		ListMessagesFunc: func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
			captured = filter
			return []query.MessageSummary{}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := doGet(t.Context(), srv, "/api/v1/messages/filter?source_id=99&source_ids=8,7&source_ids=8")

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.Equal([]int64{7, 8}, captured.SourceIDs)
	requirements.NotNil(captured.SourceID)
	assertions.Equal(int64(99), *captured.SourceID)
	var response map[string]any
	requirements.NoError(json.NewDecoder(w.Body).Decode(&response))
	assertions.Equal([]any{float64(7), float64(8)}, response["applied_source_ids"])
}

func TestHandleDeepSearchRejectsSourceIDs(t *testing.T) {
	t.Parallel()
	called := false
	engine := &querytest.MockEngine{
		SearchFunc: func(_ context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
			called = true
			return nil, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := doGet(t.Context(), srv, "/api/v1/search/deep?q=needle&source_ids=7,8")

	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.False(t, called)
}

func TestHandleGmailIDsEchoesSourceIDs(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	var captured query.MessageFilter
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			captured = filter
			return []query.DeletionTarget{}, nil
		},
	}
	srv := newTestServerWithEngine(t, engine)
	w := doGet(t.Context(), srv, "/api/v1/messages/gmail-ids?source_ids=8,7")

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.Equal([]int64{7, 8}, captured.SourceIDs)
	var response map[string]any
	requirements.NoError(json.NewDecoder(w.Body).Decode(&response))
	assertions.Equal([]any{float64(7), float64(8)}, response["applied_source_ids"])
}

func TestDaemonTextSearchScopesBeforePagination(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	db := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := db.DB.ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES
			(1, 'imessage', 'first@example.com'), (2, 'imessage', 'second@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
			(1, 1, 'chat-1', 'direct_chat'), (2, 2, 'chat-2', 'direct_chat');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject) VALUES
			(1, 1, 1, 'message-1', 'imessage', '2026-01-01 10:00:00', 'hello first'),
			(2, 2, 2, 'message-2', 'imessage', '2026-01-01 11:00:00', 'hello second');
		CREATE VIRTUAL TABLE messages_fts USING fts5(subject, body);
		INSERT INTO messages_fts (rowid, subject, body) VALUES
			(1, 'hello first', ''), (2, 'hello second', '');
	`)
	require.NoError(err)

	srv := newTestServerWithEngine(t, query.NewSQLiteEngine(db.DB))
	daemon := httptest.NewServer(srv.Router())
	t.Cleanup(daemon.Close)
	engine, err := daemonclient.NewEngine(daemonclient.Config{
		URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client(),
	})
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	messages, err := engine.TextSearch(t.Context(), "hello", new(int64(1)), 1, 0)
	require.NoError(err)
	require.Len(messages, 1)
	assert.Equal(t, int64(1), messages[0].ID)

	messages, err = engine.TextSearch(t.Context(), "hello", nil, 1, 0)
	require.NoError(err)
	require.Len(messages, 1)
	assert.Equal(t, int64(2), messages[0].ID)
}

func TestHandleSourceStatusDisablesSyncForQueuedJobs(t *testing.T) {
	for _, sourceType := range []string{"gmail", "granola"} {
		t.Run(sourceType, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			sched := newMockScheduler()
			identifier := "queued@example.com"
			queuedAt := time.Date(2026, 10, 1, 15, 4, 0, 0, time.UTC)
			_, err := st.GetOrCreateSource(sourceType, identifier)
			require.NoError(err)
			if sourceType == "gmail" {
				sched.scheduled[identifier] = true
				sched.statuses = []AccountStatus{{Email: identifier, Queued: true, QueuedAt: queuedAt}}
			} else {
				sched.jobStatuses = []JobStatus{{Name: "granola:" + identifier, Queued: true, QueuedAt: queuedAt}}
			}
			srv := NewServer(&config.Config{}, st, sched, testLogger())
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
			require.Equal(http.StatusOK, w.Code)
			var response SourceStatusResponse
			require.NoError(json.Unmarshal(w.Body.Bytes(), &response))
			require.Len(response.Sources, 1)
			assert.True(response.Sources[0].SchedulerQueued)
			require.NotNil(response.Sources[0].SchedulerQueuedAt)
			assert.Equal("2026-10-01T15:04:00Z", *response.Sources[0].SchedulerQueuedAt)
			assert.False(response.Sources[0].CanSync)
			assert.Equal("sync_already_running", response.Sources[0].SyncUnavailableReason)
		})
	}
}

// TestOperationGateStillGatesAccountSyncTrigger pins that only generic-source
// triggers bypass the gate: an account sync trigger keeps its gate behaviour.
func TestOperationGateStillGatesAccountSyncTrigger(t *testing.T) { //nolint:paralleltest // swaps the package-level operationGateWaitLimit
	require := require.New(t)
	gate := NewSerialOperationGate()
	sched := newMockScheduler()
	sched.scheduled["test@gmail.com"] = true
	srv := NewServerWithOptions(ServerOptions{
		Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Scheduler:     sched,
		Logger:        testLogger(),
		OperationGate: gate,
	})
	holderDone, ok := gate.BeginLabeledWorkContext(t.Context(), "holder")
	require.True(ok)
	defer holderDone()
	orig := operationGateWaitLimit
	operationGateWaitLimit = time.Millisecond
	t.Cleanup(func() { operationGateWaitLimit = orig })

	resp := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/test@gmail.com")

	require.Equal(http.StatusServiceUnavailable, resp.Code, resp.Body.String())
}

func TestHandleSourceStatusPaused(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("omi", "synthetic-paused")
	require.NoError(err)
	complete, err := st.StartSync(src.ID, "omi")
	require.NoError(err)
	require.NoError(st.CompleteSync(complete, "synthetic-watermark"))
	paused, err := st.StartSync(src.ID, "omi")
	require.NoError(err)
	require.NoError(st.PauseSyncWithCheckpoint(t.Context(), paused, &store.Checkpoint{PageToken: "synthetic-checkpoint", MessagesProcessed: 3, MessagesAdded: 2}))
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, newMockScheduler(), testLogger())
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=omi", nil))
	require.Equal(http.StatusOK, w.Code)
	var response SourceStatusResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&response))
	require.Len(response.Sources, 1)
	got := response.Sources[0]
	assert.Nil(got.ActiveSync)
	require.NotNil(got.LatestSync)
	assert.Equal(store.SyncStatusPaused, got.LatestSync.Status)
	assert.Empty(got.LatestSync.ErrorMessage)
	assert.Zero(got.LatestSync.ErrorsCount)
	require.NotNil(got.LastSuccessfulSync)
	assert.Equal(complete, got.LastSuccessfulSync.ID)
	operationServer := newOperationTestServer(st, newOperationArchiveRealStore(st, operationTestArchiveUID))
	history := doGet(t.Context(), operationServer, "/api/v1/operations/runs?state=paused&limit=25")
	require.Equalf(http.StatusOK, history.Code, "%s", history.Body.String())
	var runs OperationRunsResponse
	require.NoError(json.Unmarshal(history.Body.Bytes(), &runs))
	require.Len(runs.Runs, 1)
	assert.Equal("paused", string(runs.Runs[0].State))
}

func TestCLISearchIncludeSnippetBoolean(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.org", "message-1", "Plan", "needle context")
	require.NoError(t, err)
	require.NoError(t, st.UpsertAttachment(t.Context(), id, "plan.pdf", "application/pdf", "synthetic", "", 10))
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	for _, tc := range []struct {
		value   string
		status  int
		excerpt bool
	}{
		{"true", http.StatusOK, true}, {"1", http.StatusOK, true},
		{"false", http.StatusOK, false}, {"0", http.StatusOK, false},
		{"invalid", http.StatusBadRequest, false}, {"", http.StatusBadRequest, false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			w := doGet(t.Context(), srv, "/api/v1/cli/search?q=needle&include_snippet="+tc.value)
			require.Equal(tc.status, w.Code, w.Body.String())
			if tc.status != http.StatusOK {
				return
			}
			var response struct {
				Results []struct {
					AttachmentNames []string `json:"attachment_names"`
					MatchSnippet    string   `json:"match_snippet"`
				} `json:"results"`
			}
			require.NoError(json.Unmarshal(w.Body.Bytes(), &response))
			require.Len(response.Results, 1)
			assert.Equal([]string{"plan.pdf"}, response.Results[0].AttachmentNames)
			// Match excerpts use SQLite FTS5.
			assert.Equal(tc.excerpt && !st.IsPostgreSQL(), response.Results[0].MatchSnippet != "")
		})
	}
}

func TestCLISearchSnippetPrefersProse(t *testing.T) {
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("match excerpts use SQLite FTS5")
	}
	req := require.New(t)
	link := "<HTTPS://hello.needle.example.org/unsubscribe?token=" + strings.Repeat("x", 200) + ">"
	body := link + "\n" + strings.Repeat("padding ", 25) + "The needle arrives tomorrow."
	_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.org", "message-1", "Plan", body)
	req.NoError(err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })

	for _, tc := range []struct{ query, want string }{
		{"archive", "archive@example.org"},
		{"needle", "needle arrives tomorrow"},
		{"hello", "hello.needle.example.org"}, // Only the URL matches.
		{"unsubscribe", "unsubscribe"},        // Path hits remain searchable.
	} {
		w := doGet(t.Context(), srv, "/api/v1/cli/search?q="+tc.query+"&include_snippet=true")
		req.Equal(http.StatusOK, w.Code, w.Body.String())
		var response struct {
			Results []struct {
				MatchSnippet string `json:"match_snippet"`
			} `json:"results"`
		}
		req.NoError(json.Unmarshal(w.Body.Bytes(), &response))
		req.Len(response.Results, 1)
		snippet := response.Results[0].MatchSnippet
		assert.Contains(t, snippet, tc.want)
		assert.NotContains(t, snippet, "token=")
		assert.NotContains(t, snippet, "\x01")
		assert.NotContains(t, snippet, "\x02")
	}
}

type hybridHintBackend struct {
	fakeVectorBackend

	db *sql.DB
}

func (b *hybridHintBackend) ActiveGeneration(ctx context.Context) (vector.Generation, error) {
	var one int
	if err := store.ReadDBContext(ctx, b.db).QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return vector.Generation{}, err
	}
	return b.fakeVectorBackend.ActiveGeneration(ctx)
}

type hybridHintEngine struct {
	querytest.MockEngine
}

func (*hybridHintEngine) SearchConversations(context.Context, *search.Query, int, int) (*query.SearchFastResult, error) {
	return &query.SearchFastResult{}, nil
}

func TestCLISearchHybridHintAvailability(t *testing.T) {
	f := storetest.New(t)
	for _, tc := range []struct {
		name, q, scope string
		active, want   bool
		offset         int
		stale, scoped  bool
		grouped        bool
	}{
		{name: "usable generation", q: "intent", active: true, want: true},
		{name: "grouped conversations", q: "intent", active: true, grouped: true, want: true},
		{name: "account filter", q: "intent account:archive@example.org", active: true},
		{name: "received filter", q: "intent received:archive@example.org", active: true},
		{name: "no generation", q: "intent"},
		{name: "filters only", q: "from:sender@example.com", active: true},
		{name: "deleted scope", q: "intent", scope: "deleted", active: true},
		{name: "later page", q: "intent", active: true, offset: 50},
		{name: "stale generation", q: "intent", active: true, stale: true},
		{name: "scoped index without matching type", q: "intent", active: true, scoped: true},
		{name: "scoped index with matching type", q: "intent message_type:sms", active: true, scoped: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &hybridHintBackend{db: f.Store.DB()}
			vectorCfg := vector.Config{}
			if tc.scoped {
				vectorCfg.Embed.Scope.MessageTypes = []string{"sms"}
			}
			if tc.active {
				fingerprint := vectorCfg.GenerationFingerprint()
				if tc.stale {
					fingerprint = "synthetic-stale-generation"
				}
				backend.active = &vector.Generation{ID: 1, State: vector.GenerationActive, Fingerprint: fingerprint}
			}
			engine := hybrid.NewEngine(backend, nil, stubEmbedder{}, hybrid.Config{})
			srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: f.Store, Engine: &hybridHintEngine{}, HybridEngine: engine, Backend: backend, VectorCfg: vectorCfg, Logger: testLogger()})
			// Cleanup runs after t.Context() is canceled.
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			path := "/api/v1/cli/search?q=" + url.QueryEscape(tc.q) + "&deletion_scope=" + tc.scope + "&offset=" + strconv.Itoa(tc.offset)
			if tc.grouped {
				path += "&group_by=conversation"
			}
			w := doGet(t.Context(), srv, path)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var out struct {
				HybridAvailable bool `json:"hybrid_available"`
			}
			require.NoError(t, json.NewDecoder(w.Body).Decode(&out))
			assert.Equal(t, tc.want, out.HybridAvailable)
		})
	}
}

func TestHybridSearchAttachmentMetadataJSON(t *testing.T) {
	zero, three := 0, 3
	for _, tc := range []struct {
		name  string
		count *int
		names []string
	}{
		{name: "known empty", count: &zero, names: []string{}},
		{name: "partial names", count: &three, names: []string{"plan.pdf", "budget.csv"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			writeJSON(w, http.StatusOK, hybridSearchItem{AttachmentCount: tc.count, AttachmentNames: tc.names})
			var got map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
			assert.InDelta(t, float64(*tc.count), got["attachment_count"], 0)
			names := make([]any, len(tc.names))
			for i, name := range tc.names {
				names[i] = name
			}
			assert.Equal(t, names, got["attachment_names"])
		})
	}
}

func TestParseAggregateOptionsInvalidSearchValues(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"alpha | before:invalid", "YYYY-MM-DD"},
		{"alpha before:invalid", "YYYY-MM-DD"},
		{"alpha is:unread", "see label:"},
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?search_query="+url.QueryEscape(tc.text), nil)
		_, err := parseAggregateOptions(request)
		require.ErrorContains(t, err, tc.want)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/text/aggregates?search_query=after:02/05/2026", nil)
	_, err := parseTextAggregateOptions(r)
	require.ErrorContains(t, err, "search_query")
}

func TestHandleSearchPipeLiteralModes(t *testing.T) {
	srv := newReviewSemanticServer(t)
	response := doGet(t.Context(), srv, "/api/v1/search?q=alpha%20%7C%20gamma&mode=vector")
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	called := false
	srv = newTestServerWithEngine(t, &querytest.MockEngine{
		SearchMessageBodiesFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
			called = true
			assert.False(t, q.HasOR())
			assert.Equal(t, []string{"alpha", "|", "gamma"}, q.TextTerms)
			return nil, nil
		},
	})
	response = doGet(t.Context(), srv, "/api/v1/search/deep?q=alpha%20%7C%20gamma&scope=body")
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.True(t, called)
}

func TestSearchLiteralORWarning(t *testing.T) {
	srv, _ := newTestServerWithMockStore(t)
	for _, tc := range []struct {
		query string
		warn  bool
	}{
		{"from:@a.example OR from:@b.example", true},
		{`"OR"`, false},
		{"or", false},
		{"WORD", false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q="+url.QueryEscape(tc.query), nil))
			require.Equal(t, http.StatusOK, w.Code)
			var result SearchResult
			require.NoError(t, json.NewDecoder(w.Body).Decode(&result))
			assert.Equal(t, tc.warn, len(result.Warnings) > 0)
		})
	}
}

func (*fakeVectorBackend) EmbeddingCheckpoints() vector.EmbeddingCheckpoints {
	return vector.EmbeddingCheckpoints{}
}

func TestAppleSourceSchedulingAndTrigger(t *testing.T) {
	for _, tc := range []struct {
		name         string
		identifiers  []string
		merged       bool
		trigger      string
		wantCode     int
		wantSelected string
	}{
		{name: "first import", trigger: "local", wantCode: http.StatusAccepted},
		{name: "local source", identifiers: []string{"local"}, trigger: "local", wantCode: http.StatusAccepted, wantSelected: "local"},
		{name: "selected source accepts trigger", identifiers: []string{"older", "selected", "local"}, trigger: "selected", wantCode: http.StatusAccepted, wantSelected: "selected"},
		{name: "unselected", identifiers: []string{"local", "selected"}, trigger: "local", wantCode: http.StatusBadRequest, wantSelected: "selected"},
		{name: "merged newest", identifiers: []string{"local", "selected", "retired"}, merged: true, trigger: "retired", wantCode: http.StatusBadRequest, wantSelected: "selected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			var sources []*store.Source
			for _, id := range tc.identifiers {
				src, err := st.GetOrCreateSource("apple_messages", id)
				require.NoError(err)
				sources = append(sources, src)
			}
			if tc.merged {
				_, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: sources[2].ID, IntoSourceID: sources[1].ID})
				require.NoError(err)
			}
			sources, err := st.ListSourcesContext(t.Context(), "apple_messages")
			require.NoError(err)
			sched := newMockScheduler()
			sched.scheduledJobs = map[string]bool{"apple-messages": true}
			sched.jobStatuses = []JobStatus{{Name: "apple-messages", Schedule: "0 */6 * * *", NextRun: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC)}}
			srv := NewServer(config.NewDefaultConfig(), st, sched, testLogger())
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
			require.Equal(http.StatusOK, w.Code, w.Body.String())
			var resp generated.SourceStatusResponse
			require.NoError(json.NewDecoder(w.Body).Decode(&resp))
			require.Len(resp.Sources, len(sources))
			var wantIDs, gotIDs []int64
			for _, src := range sources {
				wantIDs = append(wantIDs, src.ID)
			}
			for _, status := range resp.Sources {
				gotIDs = append(gotIDs, status.ID)
				if status.Identifier == "retired" {
					assert.Equal(new(true), status.Retired)
				} else {
					assert.Nil(status.Retired, status.Identifier)
				}
				assert.Equal(status.Identifier == tc.wantSelected, status.CanSync, status.Identifier)
				if status.Identifier != tc.wantSelected {
					assert.Equal(new("source_not_schedulable"), status.SyncUnavailableReason)
				}
				if tc.name == "local source" {
					assert.Equal(sources[0].ID, status.ID)
					assert.True(status.Scheduled)
					assert.Equal(new("0 */6 * * *"), status.Schedule)
					require.NotNil(status.NextSyncAt)
					assert.Equal("2026-07-20T00:00:00Z", *status.NextSyncAt)
					assert.Empty(status.SyncUnavailableReason)
				}
			}
			assert.ElementsMatch(wantIDs, gotIDs)

			response := servePOSTTestRequest(t.Context(), srv, "/api/v1/sync/"+tc.trigger+"?source_type=apple_messages")
			assert.Equal(tc.wantCode, response.Code, response.Body.String())
			if tc.wantCode == http.StatusAccepted {
				assert.Equal([]string{"apple-messages"}, sched.startedJobs)
			} else {
				assert.Empty(sched.startedJobs)
			}
		})
	}
}

func TestAppleSourceStatusReusesLoadedSources(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newAgentReadGateStore(testutil.NewTestStore(t))
	for _, identifier := range []string{"local", "selected"} {
		_, err := st.Store.GetOrCreateSource("apple_messages", identifier)
		require.NoError(err)
	}
	_, err := st.Store.GetOrCreateSource("whatsapp", "+15550000000")
	require.NoError(err)
	sched := newMockScheduler()
	sched.scheduledJobs = map[string]bool{"apple-messages": true}
	sched.jobStatuses = []JobStatus{{Name: "apple-messages", Schedule: "*/10 * * * *"}}
	srv := NewServer(config.NewDefaultConfig(), st, sched, testLogger())
	for _, query := range []string{"", "?source_type=apple_messages"} {
		st.sourceLists.Store(0)
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status"+query, nil))
		require.Equal(http.StatusOK, w.Code)
		assert.Equal(int32(1), st.sourceLists.Load())
	}
}

func TestCLIAccountsIncludeIMAPAuthMethod(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, tc := range []struct{ kind, identifier, syncConfig string }{
		{"imap", "imaps://user@example.com@outlook.office365.com:993", `{"host":"outlook.office365.com","username":"user@example.com","auth_method":"xoauth2"}`},
		{"imap", "imaps://other@example.com@outlook.office365.com:993", `{"host":"outlook.office365.com","username":"other@example.com"}`},
		{"gmail", "gmail@example.com", ""},
	} {
		src, err := st.GetOrCreateSource(tc.kind, tc.identifier)
		require.NoError(t, err)
		if tc.syncConfig != "" {
			require.NoError(t, st.UpdateSourceSyncConfig(t.Context(), src.ID, tc.syncConfig))
		}
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st, Logger: testLogger()})
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/accounts", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var resp struct {
		Accounts []struct {
			Identifier string  `json:"identifier"`
			AuthMethod *string `json:"auth_method"`
		} `json:"accounts"`
	}
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	methods := map[string]*string{}
	for _, account := range resp.Accounts {
		methods[account.Identifier] = account.AuthMethod
	}
	require.Len(t, methods, 3)
	require.NotNil(t, methods["imaps://user@example.com@outlook.office365.com:993"])
	assert.Equal(t, "xoauth2", *methods["imaps://user@example.com@outlook.office365.com:993"])
	require.NotNil(t, methods["imaps://other@example.com@outlook.office365.com:993"])
	assert.Equal(t, "password", *methods["imaps://other@example.com@outlook.office365.com:993"])
	assert.Nil(t, methods["gmail@example.com"])
}

func TestCLICollectionMembers(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "members@example.test")
	require.NoError(err)
	_, err = st.CreateCollection("work", "", []int64{source.ID})
	require.NoError(err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	for _, tc := range []struct {
		query  string
		status int
		name   string
		ids    []int64
	}{
		{"?name=work", http.StatusOK, "work", []int64{source.ID}},
		{"?name=missing", http.StatusNotFound, "", nil},
		{"", http.StatusBadRequest, "", nil},
	} {
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/collection/members"+tc.query, nil))
		assert.Equal(tc.status, rec.Code)
		if tc.status == http.StatusOK {
			var got cliCollectionMembersResponse
			require.NoError(json.NewDecoder(rec.Body).Decode(&got))
			assert.Equal(tc.name, got.Name)
			assert.Equal(tc.ids, got.SourceIDs)
		}
	}
}

func TestSemanticEmptyCollectionReadinessAndFilter(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("imap", "empty@example.test")
	require.NoError(err)
	_, err = st.CreateCollection("empty", "", []int64{source.ID})
	require.NoError(err)
	require.NoError(st.RemoveSourcesFromCollection("empty", []int64{source.ID}))
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	rec := httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=fixture&mode=hybrid&collection=empty", nil))
	assert.Equal(http.StatusServiceUnavailable, rec.Code)
	assert.Contains(rec.Body.String(), "vector_not_enabled")
	backend := &fakeVectorBackend{active: &vector.Generation{ID: 1, Fingerprint: "ready", State: vector.GenerationActive}}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{ExpectedFingerprint: "ready"})
	srv = NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, HybridEngine: engine, Backend: backend, Logger: testLogger()})
	rec = httptest.NewRecorder()
	srv.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=fixture&mode=vector&collection=empty", nil))
	assert.Equal(http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal([]int64{-1}, backend.searchFilter.ConversationIDs)
}

func TestHandleSourceStatusIncludesPersistedDiscordSkips(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, newMockScheduler(), testLogger())

	source, err := st.GetOrCreateSource("discord_package", "synthetic-discord-package")
	require.NoError(err)
	unresolvedRunID, err := st.StartSync(source.ID, "import-discord-package")
	require.NoError(err)

	for _, item := range []store.SyncRunItem{
		{
			SyncRunID:       unresolvedRunID,
			SourceMessageID: "",
			Phase:           "Messages/c200000000000000001/messages.json",
			Status:          store.SyncRunItemStatusSkipped,
			ErrorKind:       "missing_id",
			ErrorMessage:    "record 1",
		},
		{
			SyncRunID:       unresolvedRunID,
			SourceMessageID: "message-2",
			Phase:           "Messages/c200000000000000001/messages.json",
			Status:          store.SyncRunItemStatusSkipped,
			ErrorKind:       "empty_record",
			ErrorMessage:    "record 2",
		},
	} {
		require.NoError(st.RecordSyncRunItem(item))
	}
	require.NoError(st.CompleteSync(unresolvedRunID, ""))
	latestRunID, err := st.StartSync(source.ID, "import-discord-package")
	require.NoError(err)
	require.NoError(st.CompleteSync(latestRunID, ""))

	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status?source_type=discord_package", nil)
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)

	assert.Equal(http.StatusOK, response.Code)
	var status SourceStatusResponse
	require.NoError(json.NewDecoder(response.Body).Decode(&status))
	require.Len(status.Sources, 1)
	got := status.Sources[0]
	require.NotNil(got.LatestSync)
	require.NotNil(got.LastSuccessfulSync)
	assert.Equal(latestRunID, got.LatestSync.ID)
	assert.Zero(got.LatestSync.SkippedCount)
	assert.Equal(latestRunID, got.LastSuccessfulSync.ID)
	require.NotNil(got.Unresolved)
	assert.Equal(int64(2), got.Unresolved.Total)
	require.Len(got.Unresolved.Groups, 1)
	assert.Equal("discord_skipped_rows", got.Unresolved.Groups[0].Cause)
	assert.Equal(int64(2), got.Unresolved.Groups[0].Count)
	assert.Equal([]string{
		"Messages/c200000000000000001/messages.json · record 1: missing id",
		"Messages/c200000000000000001/messages.json · record 2: empty record",
	}, got.Unresolved.Groups[0].Examples)
}

func TestQueryMessageSentAt(t *testing.T) {
	sentAt := time.Date(2026, 1, 1, 12, 0, 0, 123456789, time.UTC)
	const want = "2026-01-01T12:00:00.123456789Z"
	assert.Equal(t, want, messageDetailFromQuery(&query.MessageDetail{SentAt: sentAt}).SentAt)
	assert.Equal(t, want, toMessageSummaryFromQuery(query.MessageSummary{SentAt: sentAt}).SentAt)
}

func TestHandleCLIExactSource(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("mbox", "alice@example.com")
	require.NoError(t, err)
	other, err := st.GetOrCreateSource("maildir", src.Identifier)
	require.NoError(t, err)
	want := map[int64][]string{src.ID: {"invoice one"}, other.ID: {"invoice two", "invoice three"}}
	for id, subjects := range want {
		for _, subject := range subjects {
			conv, err := st.EnsureConversation(t.Context(), id, subject, "")
			require.NoError(t, err)
			_, err = st.UpsertMessage(&store.Message{
				SourceID: id, ConversationID: conv, SourceMessageID: subject,
				MessageType: "email", Subject: sql.NullString{String: subject, Valid: true},
			})
			require.NoError(t, err)
		}
	}
	_, err = st.BackfillFTS(nil)
	require.NoError(t, err)
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	defer func() { _ = engine.Close() }()
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: engine, Logger: testLogger()})
	defer func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) }()
	router := srv.Router()
	for _, mode := range []string{"vector", "hybrid"} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=invoice&mode="+mode+"&source_id=999999", nil))
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
		assert.Contains(t, w.Body.String(), "source not found")
	}
	for _, path := range []string{"/api/v1/cli/stats?", "/api/v1/cli/search?q=invoice&"} {
		get := func(selector string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path+selector, nil))
			return w
		}
		w := get("account=" + src.Identifier)
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "--source-id")
		for id, subjects := range want {
			w = get(fmt.Sprintf("source_id=%d", id))
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			if path == "/api/v1/cli/stats?" {
				var resp cliStatsResponse
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, 1, resp.ScopeSourceCount)
				assert.Equal(t, int64(len(subjects)), resp.Stats.TotalMessages)
			} else {
				var resp struct {
					ScopeSourceCount int `json:"scope_source_count"`
					Results          []struct {
						Subject string `json:"subject"`
					} `json:"results"`
				}
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
				assert.Equal(t, 1, resp.ScopeSourceCount)
				var got []string
				for _, msg := range resp.Results {
					got = append(got, msg.Subject)
				}
				assert.ElementsMatch(t, subjects, got)
			}
		}
		assert.Equal(t, http.StatusBadRequest, get("source_id=0").Code)
		assert.Equal(t, http.StatusBadRequest, get("source_id=1&account=alice").Code)
	}
}

func TestHandleGmailIDsByFilterRefusesIndexRebuiltDuringSearch(t *testing.T) {
	t.Parallel()
	var srv *Server
	targets := []query.DeletionTarget{{MessageID: 1, SourceID: 1, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-1"}}
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchFunc: func(context.Context, *search.Query, query.MessageFilter, query.DeletionSearchMode) ([]query.DeletionTarget, error) {
			srv.ftsRebuildGen.Add(2) // a whole rebuild ran while the search did
			return targets, nil
		},
		GetDeletionTargetsByAggregateSearchFunc: func(context.Context, string, query.MessageFilter, query.ViewType, string) ([]query.DeletionTarget, error) {
			srv.ftsRebuildGen.Add(2)
			return targets, nil
		},
	}
	srv = newTestServerWithEngine(t, engine)
	srv.ftsIndexComplete.Store(true)
	for mode, want := range map[string]int{
		"deep": http.StatusConflict, "aggregate&view_type=senders&aggregate_key=a%40example.com": http.StatusConflict, "fast": http.StatusOK,
	} {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/gmail-ids?q=-invoice&search_mode="+mode, nil))
		assert.Equal(t, want, w.Code, "%s: %s", mode, w.Body.String())
		if want == http.StatusConflict {
			assert.Contains(t, w.Body.String(), "search_index_incomplete")
		}
	}
}

func TestHandleSearchQuotedPhrase(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "phrase@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "phrase", "Plans")
	require.NoError(t, err)
	for _, subject := range []string{"the annual plan", "the plan is annual"} {
		id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: subject, MessageType: store.MessageTypeEmail, Subject: sql.NullString{String: subject, Valid: true}})
		require.NoError(t, err)
		require.NoError(t, st.UpsertFTS(id, subject, "", "", "", ""))
	}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	for _, tc := range []struct {
		q    string
		want int
	}{{`"annual plan"`, 1}, {`""`, 0}, {"include:cold", 2}, {"annual\tplan", 2}, {"annual\nplan", 2}, {"annual\u00a0plan", 2}, {"\"annual\tplan\"", 1}} {
		resp := httptest.NewRecorder()
		srv.Router().ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q="+url.QueryEscape(tc.q), nil))
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		var body SearchResult
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&body))
		require.Len(t, body.Messages, tc.want)
		if tc.want == 1 {
			assert.Equal(t, "the annual plan", body.Messages[0].Subject)
		}
	}
}

func TestSearchDraftState(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, draft, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "one", "proposal", "proposal")
	require.NoError(t, err)
	_, sent, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "two", "proposal", "proposal")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sources SET source_type='imap' WHERE id=?"), src.ID)
	require.NoError(t, err)
	labels, err := st.EnsureLabelsBatch(ctx, src.ID, map[string]store.LabelInfo{
		"drafts": {Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts},
		"sent":   {Name: "Sent", Type: "system", SystemRole: store.LabelSystemRoleSent},
		"legacy": {Name: "DRAFT", Type: "user"},
	})
	require.NoError(t, err)
	require.NoError(t, st.AddMessageLabels(ctx, draft, []int64{labels["drafts"]}))
	require.NoError(t, st.AddMessageLabels(ctx, sent, []int64{labels["drafts"], labels["sent"], labels["legacy"]}))
	conv, err := st.EnsureConversation(ctx, src.ID, "thread", "Synthetic")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET reply_to_message_id=?, is_edited=TRUE WHERE id=?"), sent, draft)
	require.NoError(t, err)
	require.NoError(t, st.UpsertAttachment(ctx, draft, "draft.pdf", "application/pdf", "aa/draft", "aa-draft", 10))
	cfg := vector.Config{Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4}}
	backend := &fakeFusingBackend{fusedHits: []vector.FusedHit{{MessageID: draft, RRFScore: .9, VectorScore: .9}, {MessageID: sent, RRFScore: .8, VectorScore: .8}}, fakeVectorBackend: &fakeVectorBackend{loadVec: []float32{1, 0, 0, 0}, active: &vector.Generation{ID: 1, Model: "fake", Dimension: 4, Fingerprint: cfg.GenerationFingerprint(), State: vector.GenerationActive}, searchHits: []vector.Hit{{MessageID: draft, Score: 0.9, Rank: 1}, {MessageID: sent, Score: 0.8, Rank: 2}}}}
	engine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{ExpectedFingerprint: cfg.GenerationFingerprint(), RRFK: 60, KPerSignal: 10})
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), HybridEngine: engine, Backend: backend, VectorCfg: cfg, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	for _, path := range []string{"/search?q=proposal", "/cli/search?q=proposal", "/search?q=proposal&mode=vector", "/messages/filter", "/messages", "/search/fast?q=proposal", "/search/deep?q=proposal", "/search?q=proposal&mode=hybrid", fmt.Sprintf("/cli/message/thread?id=%d", draft), fmt.Sprintf("/conversations/%d?anchor=%d", conv, draft), fmt.Sprintf("/search/similar?message_id=%d", sent)} {
		t.Run(path, func(t *testing.T) {
			w := doGet(ctx, srv, "/api/v1"+path)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var resp struct {
				Messages []map[string]any `json:"messages"`
				Results  []map[string]any `json:"results"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			rows := slices.Concat(resp.Messages, resp.Results)
			require.NotEmpty(t, rows, w.Body.String())
			found := false
			for _, row := range rows {
				if row["id"] == float64(draft) {
					found = true
					assert.Equal(t, true, row["is_edited"])
					assert.InDelta(t, sent, row["reply_to_message_id"], 0)
					if !strings.HasPrefix(path, "/conversations/") {
						assert.Equal(t, []any{"draft.pdf"}, row["attachment_names"])
					}
				}
				assert.Equal(t, row["id"] == float64(draft), row["is_draft"] == true, "%v", row)
			}
			assert.True(t, found, w.Body.String())
		})
	}
}

func TestTextReadsMarkDrafts(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("text reads need the SQLite query engine")
	}
	source, id, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "one", "proposal", "proposal")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sources SET source_type='linkedin' WHERE id=?"), source.ID)
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, source.ID, "thread", "Synthetic")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET message_type='linkedin', is_sent=FALSE WHERE id=?"), id)
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	for _, path := range []string{fmt.Sprintf("/text/conversations/%d/messages", conv), "/text/search?q=proposal"} {
		t.Run(path, func(t *testing.T) {
			w := doGet(ctx, srv, "/api/v1"+path)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var page struct {
				Messages []query.MessageSummary `json:"messages"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
			require.Len(t, page.Messages, 1)
			assert.True(t, page.Messages[0].IsDraft)
		})
	}
}

type reindexBeforeExcerptStore struct {
	*store.Store
}

func (s reindexBeforeExcerptStore) GetSearchMetadata(ctx context.Context, ids []int64, q *search.Query, snippet bool) (map[int64]store.SearchMetadata, error) {
	// Simulate a sync updating the index after ranking but before excerpt lookup.
	if err := s.UpsertFTSContext(store.WithoutReadSnapshotContext(ctx), ids[0], "Budget", "revised project", "", "", ""); err != nil {
		return nil, err
	}
	return s.Store.GetSearchMetadata(ctx, ids, q, snippet)
}

func TestConversationSearchOwnerExcerptSnapshot(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	_, _, err := testutil.CreateIndexedSourceMessage(ctx, st, "writer@example.org", "1", "Budget", "original project")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{HomeDir: t.TempDir()}, Store: reindexBeforeExcerptStore{st},
		Engine: query.NewEngine(st.DB(), false), Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	srv.ftsIndexComplete.Store(true)
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/cli/search?q=project&group_by=conversation", nil)
	w := &agentStreamBarrier{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), resume: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.Router().ServeHTTP(w, req)
	}()
	select {
	case <-w.started:
		assert.Zero(t, st.DB().Stats().InUse, "a slow client must not hold the search snapshot")
		close(w.resume)
		<-done
	case <-done:
		require.FailNow(t, "missing search response body")
	}
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "original project")
	assert.NotContains(t, w.Body.String(), "revised project")
}

func TestConversationSearchHTTP(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	for i, account := range []string{"first@example.org", "second@example.org"} {
		_, _, err := testutil.CreateIndexedSourceMessage(ctx, st, account, strconv.Itoa(i), "Budget", "a project estimate")
		require.NoError(t, err)
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir()}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: testLogger()})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	srv.ftsIndexComplete.Store(true)
	for _, path := range []string{"/api/v1/cli/search?q=project", "/api/v1/search/fast?q=budget", "/api/v1/search/deep?q=project&scope=body"} {
		for _, value := range []string{"subject", "", "conversation&group_by=subject"} {
			bad := doGet(ctx, srv, path+"&group_by="+value)
			require.Equal(t, http.StatusBadRequest, bad.Code, "%s group_by=%s", path, value)
			assert.Contains(t, bad.Body.String(), "invalid_group_by")
		}
		w := doGet(ctx, srv, path+"&group_by=conversation&limit=1")
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		var page struct {
			Conversations []ConversationHit      `json:"conversations"`
			HasMore       bool                   `json:"has_more"`
			Results       []query.MessageSummary `json:"results"`
			Messages      []query.MessageSummary `json:"messages"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(t, page.Conversations, 1)
		hit := page.Conversations[0]
		assert.Equal(t, int64(1), hit.MessageCount)
		assert.True(t, page.HasMore)
		last := doGet(ctx, srv, path+"&group_by=conversation&limit=1&offset=1")
		require.Equal(t, http.StatusOK, last.Code, last.Body.String())
		var final struct {
			HasMore       bool              `json:"has_more"`
			Conversations []ConversationHit `json:"conversations"`
		}
		require.NoError(t, json.Unmarshal(last.Body.Bytes(), &final))
		require.Len(t, final.Conversations, 1)
		assert.False(t, final.HasMore)
		if strings.Contains(path, "/cli/") {
			assert.Equal(t, []query.MessageSummary{}, page.Results)
			if !st.IsPostgreSQL() {
				assert.Contains(t, hit.Message.MatchSnippet, "project")
			}
		} else {
			assert.Equal(t, []query.MessageSummary{}, page.Messages)
		}
	}
	for _, value := range []string{"limit=-1", "limit=0", "view_type=senders"} {
		bad := doGet(ctx, srv, "/api/v1/search/fast?q=budget&group_by=conversation&"+value)
		require.Equal(t, http.StatusBadRequest, bad.Code, value)
		assert.Contains(t, bad.Body.String(), "invalid_group_by")
	}
	assert.Equal(t, http.StatusOK, doGet(ctx, srv, "/api/v1/search/fast?q=budget&limit=-1").Code)
}

func TestConversationSearchUnavailable(t *testing.T) {
	// The analytics engine advertises grouped search but needs a direct engine.
	st := testutil.NewSQLiteTestStore(t)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{HomeDir: t.TempDir()}, Store: st,
		Engine: &query.DuckDBEngine{}, Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	srv.ftsIndexComplete.Store(true)
	for _, path := range []string{"/api/v1/cli/search?q=project", "/api/v1/search/fast?q=project", "/api/v1/search/deep?q=project&scope=body"} {
		w := doGet(t.Context(), srv, path+"&group_by=conversation")
		require.Equal(t, http.StatusNotImplemented, w.Code, "%s: %s", path, w.Body.String())
		assert.Contains(t, w.Body.String(), "conversation_search_unavailable")
	}
}

func TestHandleSourceStatusLargeMMS(t *testing.T) {
	st := testutil.NewTestStore(t)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, st, nil, testLogger())
	path := filepath.Join(t.TempDir(), "messages.xml")
	require.NoError(t, os.WriteFile(path, []byte(`<smses><mms date="1717214460000" msg_box="2" m_id="large"><parts><part ct="video/mp4" data="aGVsbG8="/></parts><addrs><addr address="+15551234567" type="151"/></addrs></mms></smses>`), 0o600))
	imp := synctechsms.NewImporter(st, synctechsms.ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), MaxAttachmentBytes: 1, IncludeMMS: true, IncludeAttachments: true})
	_, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/sources/status", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var resp SourceStatusResponse
	require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
	require.Len(t, resp.Sources, 1)
	require.NotNil(t, resp.Sources[0].LatestSync)
	assert.Empty(t, resp.Sources[0].LatestSync.ItemErrors, "a saved message is not a failed item")
	pending := resp.Sources[0].Unresolved
	require.NotNil(t, pending)
	assert.Equal(t, int64(1), pending.Total)
	require.Len(t, pending.Groups, 1)
	assert.Equal(t, "attachments_too_large", pending.Groups[0].Cause)
	assert.Equal(t, int64(1), pending.Groups[0].Count)
}
