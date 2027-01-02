package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type optOutSyncRemote struct{ puts int }

func (*optOutSyncRemote) Discover(context.Context, string) (carddav.Discovery, error) {
	return carddav.Discovery{}, nil
}
func (*optOutSyncRemote) Pull(context.Context, carddavrecord.AddressBook, string, *carddav.Budget) (carddavrecord.SyncPlan, error) {
	return carddavrecord.SyncPlan{ReplaceAll: true}, nil
}
func (*optOutSyncRemote) Get(_ context.Context, href string) (carddavrecord.RemoteResource, bool, error) {
	return carddavrecord.RemoteResource{Href: href}, true, nil
}
func (r *optOutSyncRemote) Put(context.Context, string, []byte, string, bool) error {
	r.puts++
	return nil
}
func (*optOutSyncRemote) Delete(context.Context, string, string) error { return nil }
func (*optOutSyncRemote) CreateHref(book, uid string) (string, error)  { return book + uid, nil }
func (*optOutSyncRemote) Limits() (time.Duration, int64)               { return time.Minute, 1 << 20 }

func TestCardDAVMCPOptOutBeforeFirstPublication(t *testing.T) {
	ctx := t.Context()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.CardDAV = config.CardDAVConfig{BaseURL: "https://contacts.example/dav", Username: "synthetic@example.com"}
	st := lendEmptyArchive(t)
	account, books, err := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		PrincipalURL: "https://contacts.example/principal/", HomeURL: "https://contacts.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/one/", DisplayName: "One", CanCreate: new(true)}, {CanonicalURL: "https://contacts.example/books/two/", DisplayName: "Two", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	require.Len(t, books, 2)
	roles := store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true, PublishPolicy: "all"}
	require.NoError(t, st.SetCardDAVBookRolesContext(ctx, books[0].ID, roles, nil))
	require.NoError(t, carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, Password: cfg.CardDAV.Username + "-synthetic-secret", ConnectionGeneration: account.ConnectionGeneration}))
	controller, err := api.NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, CardDAV: controller, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(fixture.Router())
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		require.NoError(t, fixture.Shutdown(cleanup))
	})
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	caps, err := client.MCPCapabilities(ctx)
	require.NoError(t, err)
	backend := newDaemonMCPOperations(client, caps)
	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Synthetic Person", Source: store.ProvenanceUser})
	require.NoError(t, err)
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, _ *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	call := func() *sdkmcp.CallToolResult {
		result, callErr := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: "unpublish_carddav_person", Arguments: map[string]any{"person_id": person.ID}})
		require.NoError(t, callErr)
		return result
	}
	result := call()
	require.False(t, result.IsError, "%v", result.Content)
	remote := &optOutSyncRemote{}
	svc := carddav.NewRemoteService(st, remote).ForConnection("default", account.ConnectionGeneration)
	_, err = svc.Sync(ctx, carddav.SyncOptions{})
	require.NoError(t, err)
	assert.Zero(t, remote.puts)
	_, err = carddavrepo.New(st.Core()).GetPublication(ctx, person.ID)
	assert.ErrorIs(t, err, carddavrecord.ErrPublicationNotFound)
}

func cardDAVOperationFixture(t *testing.T, observe ...func(*http.Request, []byte)) (*daemonMCPOperations, int64, *store.Store) {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.CardDAV = config.CardDAVConfig{BaseURL: "https://contacts.example/default", Username: "default@example.com"}
	cfg.CardDAVConnections = map[string]config.CardDAVConfig{"work": {BaseURL: "https://contacts.example/dav", Username: "work@example.com", OAuthApp: "private-app"}}
	st := lendEmptyArchive(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{ConnectionName: "default", BaseURL: "https://contacts.example/default", Username: "default@example.com", PrincipalURL: "https://contacts.example/default/principal/", HomeURL: "https://contacts.example/default/books/", Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/default/books/one/", DisplayName: "Default", CanCreate: new(true)}}})
	require.NoError(t, err)
	account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{ConnectionName: "work", BaseURL: "https://contacts.example/dav", Username: "work@example.com", PrincipalURL: "https://contacts.example/principal/", HomeURL: "https://contacts.example/books/", Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/one/", DisplayName: "Example", CanCreate: new(true)}}})
	require.NoError(t, err)
	require.Len(t, books, 1)
	run, err := carddavrepo.New(st.Core()).StartSyncRun(t.Context(), carddavrepo.SyncRunStart{AccountID: account.ID, Trigger: carddavrepo.SyncTriggerManual})
	require.NoError(t, err)
	_, err = carddavrepo.New(st.Core()).FinishSyncRun(t.Context(), run.ID, carddavrepo.SyncRunFinish{State: carddavrepo.SyncRunFailed, ErrorCode: "synthetic", ErrorMessage: "private diagnostic"})
	require.NoError(t, err)
	controller, err := api.NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, CardDAV: controller, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(observe) > 0 {
			body, readErr := io.ReadAll(r.Body)
			if readErr == nil {
				observe[0](r, body)
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		fixture.Router().ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		require.NoError(t, fixture.Shutdown(ctx))
	})
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	caps, err := client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	backend := newDaemonMCPOperations(client, caps)
	return backend, books[0].ID, st
}

func TestCardDAVWritesSucceedThroughMCP(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	choices := make(chan string, 1)
	revisions := make(chan *int64, 1)
	deletes := make(chan string, 1)
	prompts := make(chan string, 2)
	fake := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/mcp/capabilities":
			caps := apiprotocol.MCPCapabilities{Version: 1, Routes: []apiprotocol.MCPRouteDescriptor{
				{OperationID: "listCardDAVBooks", Method: "GET", Path: "/api/v1/carddav/books", QueryParameters: []string{"connection"}},
				{OperationID: "getCardDAVConflict", Method: "GET", Path: "/api/v1/carddav/conflicts/{id}"},
				{OperationID: "resolveCardDAVConflict", Method: "POST", Path: "/api/v1/carddav/conflicts/{id}/resolve", RequestProperties: []string{"choice", "expected_review_revision", "discard_unsaved_details"}},
				{OperationID: "getCardDAVPublication", Method: "GET", Path: "/api/v1/carddav/publications/{person_id}"},
				{OperationID: "unpublishCardDAVPerson", Method: "DELETE", Path: "/api/v1/carddav/publications/{person_id}", QueryParameters: []string{"expected_address_book_id", "discard_unsaved_details", "expected_card_etag"}},
			}}
			data, err := json.Marshal(caps)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = w.Write(data)
		case "GET /api/v1/carddav/connections":
			_, _ = w.Write([]byte(`{"connections":[{"connection":"work","orphaned":false,"status":{}}]}`))
		case "GET /api/v1/carddav/books":
			_, _ = w.Write([]byte(`{"books":[{"id":9,"name":"Personal","connection":"work","url":"https://contacts.example/books/personal/","write_target":true,"subscribed":true,"lookup_source":false,"needs_full_reconcile":false}]}`))
		case "GET /api/v1/carddav/conflicts/7":
			_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"review_revision":4,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"present","display_name":"Local Example","emails":[],"phones":[]},"remote":{"state":"present","display_name":"Remote Example","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
		case "POST /api/v1/carddav/conflicts/7/resolve":
			var body struct {
				Choice                 string `json:"choice"`
				ExpectedReviewRevision *int64 `json:"expected_review_revision"`
			}
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
				return
			}
			choices <- body.Choice
			revisions <- body.ExpectedReviewRevision
			_, _ = w.Write([]byte(`{"id":7,"status":"resolved","resolution":"keep_remote"}`))
		case "GET /api/v1/carddav/publications/11":
			_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"}}`))
		case "DELETE /api/v1/carddav/publications/11":
			deletes <- r.URL.Query().Get("expected_address_book_id")
			_, _ = w.Write([]byte(`{"person_id":11,"state":"unpublished","desired":false,"address_book":{"id":9,"name":"Personal"}}`))
		default:
			http.NotFound(w, r)
		}
	})
	backend := &daemonMCPOperations{client: fake, supported: []string{"list_carddav_books", "get_carddav_conflict", "resolve_carddav_conflict", "unpublish_carddav_person"}}
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		prompts <- request.Params.Message
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "resolve_carddav_conflict", Arguments: map[string]any{"conflict_id": 7, "choice": "keep_remote"}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	requirements.Len(prompts, 1)
	<-prompts
	data, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var resolution generated.CardDAVConflictResolutionResponse
	requirements.NoError(json.Unmarshal(data, &resolution))
	assertions.Equal(int64(7), resolution.ID)
	assertions.Equal("resolved", string(resolution.Status))
	requirements.Len(choices, 1)
	assertions.Equal("keep_remote", <-choices)
	// The resolution is bound to the conflict revision the owner was shown.
	assertions.Equal(new(int64(4)), <-revisions)

	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "unpublish_carddav_person", Arguments: map[string]any{"person_id": 11}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	requirements.Len(prompts, 1)
	<-prompts
	data, err = json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var publication generated.CardDAVPublicationResponse
	requirements.NoError(json.Unmarshal(data, &publication))
	assertions.Equal(int64(11), publication.PersonID)
	assertions.Equal("unpublished", string(publication.State))
	requirements.Len(deletes, 1)
	// The unpublication is bound to the book the owner was shown.
	assertions.Equal("9", <-deletes)
}

func TestCardDAVRoleApprovalRefusesChangedRoles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend, workBook, st := cardDAVOperationFixture(t)
	book := func(id int64) carddavrecord.AddressBook {
		books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
		require.NoError(err)
		for _, b := range books {
			if b.ID == id {
				return b
			}
		}
		require.FailNow("book not found")
		return carddavrecord.AddressBook{}
	}
	all, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(all, 2)
	defaultBook := all[0].ID
	if defaultBook == workBook {
		defaultBook = all[1].ID
	}
	require.True(book(defaultBook).IsWriteTarget)
	// Another client changes the roles after the owner sees the approval
	// and before the daemon applies it.
	var shown string
	update := func(target, subscribed, lookup bool, meanwhile func()) *mcpserver.OperationResult {
		args := map[string]any{"book_id": workBook, "write_target": target, "subscribed": subscribed, "lookup_source": lookup}
		var err error
		shown, err = backend.OperationDisclosure(t.Context(), "update_carddav_book_roles", args)
		require.NoError(err)
		meanwhile()
		result, err := backend.ExecuteOperation(t.Context(), "update_carddav_book_roles", args)
		require.NoError(err)
		return result
	}

	// Work stays off the target, but the target it was shown is released first.
	result := update(false, false, true, func() {
		require.NoError(st.SetCardDAVBookRolesContext(t.Context(), defaultBook, store.CardDAVBookRoles{IsSubscribed: true, IsLookupSource: true}, nil))
	})
	assertLoopRefusal(t, result, "carddav_roles_changed", false)
	assert.Contains(shown, `"current_write_target":{"account_id":`)
	assert.Contains(shown, `"name":"Default"`)

	// With nothing changed, the owner's approval through a client applies.
	var prompt string
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		prompt = req.Params.Message
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	called, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "update_carddav_book_roles", Arguments: map[string]any{"book_id": workBook, "write_target": true, "subscribed": true, "lookup_source": true}})
	require.NoError(err)
	require.False(called.IsError)
	assert.Contains(prompt, `"current_write_target":"none"`)
	assert.Contains(prompt, "removing subscription can delete untouched imported local people")
	assert.True(book(workBook).IsWriteTarget)
}

func TestCardDAVSelectorProofUsesNativeDiscovery(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var syncRequests []generated.SyncCardDAVBody
	var syncDecodeErrors []error
	backend, bookID, _ := cardDAVOperationFixture(t, func(r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/carddav/sync" {
			return
		}
		var request generated.SyncCardDAVBody
		if err := json.Unmarshal(body, &request); err != nil {
			syncDecodeErrors = append(syncDecodeErrors, err)
			return
		}
		syncRequests = append(syncRequests, request)
	})
	for _, name := range []string{"list_carddav_connections", "list_carddav_books", "list_carddav_runs", "list_carddav_conflicts", "get_carddav_conflict", "update_carddav_book_roles", "resolve_carddav_conflict", "unpublish_carddav_person"} {
		assert.Contains(backend.capabilities(), name)
	}
	result, err := backend.ExecuteOperation(t.Context(), "list_carddav_connections", nil)
	require.NoError(err)
	require.NotNil(result)
	assert.False(result.IsError)
	data, err := json.Marshal(result.Output)
	require.NoError(err)
	assert.NotContains(string(data), "private-app")
	assert.NotContains(string(data), "oauth_app")
	result, err = backend.ExecuteOperation(t.Context(), "list_carddav_books", map[string]any{"connection": "work"})
	require.NoError(err)
	books := operationOutput[generated.CardDAVBooksResponse](t, result)
	require.Len(books.Books, 1)
	assert.Equal(bookID, books.Books[0].ID)
	result, err = backend.ExecuteOperation(t.Context(), "list_carddav_runs", map[string]any{"connection": "work", "limit": 1})
	require.NoError(err)
	runs := operationOutput[generated.CardDAVRunsResponse](t, result)
	require.Len(runs.Runs, 1)
	data, err = json.Marshal(runs)
	require.NoError(err)
	assert.NotContains(string(data), "private diagnostic")
	result, err = backend.ExecuteOperation(t.Context(), "get_carddav_conflict", map[string]any{"conflict_id": -1})
	require.NoError(err)
	assert.True(result.IsError)
	caps, err := backend.client.MCPCapabilities(t.Context())
	require.NoError(err)
	named := newDaemonMCPCardDAV(backend.client, caps)
	assert.True(named.SupportsCardDAVSelector())
	var prompts []string
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, req *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		prompts = append(prompts, req.Params.Message)
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	selectedStatus, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_carddav_sync_status", Arguments: map[string]any{"connection": "work"}})
	require.NoError(err)
	require.False(selectedStatus.IsError)
	encoded, err := json.Marshal(selectedStatus.StructuredContent)
	require.NoError(err)
	assert.Contains(string(encoded), "work@example.com")
	_, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sync_carddav", Arguments: map[string]any{"connection": "work"}})
	require.NoError(err)
	_, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "sync_carddav", Arguments: map[string]any{}})
	require.NoError(err)
	require.Len(prompts, 2)
	require.Empty(syncDecodeErrors)
	require.Len(syncRequests, 2)
	require.NotNil(syncRequests[0].Connection)
	assert.Equal("work", *syncRequests[0].Connection)
	assert.Nil(syncRequests[1].Connection)
	assert.Contains(prompts[0], `connection "work"`)
	assert.Contains(prompts[1], "Account details unavailable.")
	assert.NotContains(prompts[1], "private-app")
	assert.NotContains(prompts[1], "contacts.example")
	all, err := named.GetCardDAVSyncStatus(t.Context(), nil)
	require.NoError(err)
	assert.Nil(all.Account)
	// Neither disabled connection has a sync runtime; aggregate sync has no
	// eligible connections and the named sync also returns unavailable.
	_, err = named.SyncCardDAV(t.Context(), false, nil)
	require.ErrorContains(err, "API error (503)")
	_, err = named.SyncCardDAV(t.Context(), false, new("work"))
	require.ErrorContains(err, "API error (503)")
	for i := range caps.Routes {
		if caps.Routes[i].OperationID == "syncCardDAV" {
			caps.Routes[i].RequestProperties = slices.DeleteFunc(caps.Routes[i].RequestProperties, func(s string) bool { return s == "connection" })
		}
	}
	old := newDaemonMCPCardDAV(backend.client, caps)
	assert.False(old.SupportsCardDAVSelector())
	for i := range caps.Routes {
		if caps.Routes[i].OperationID == "syncCardDAV" {
			caps.Routes[i].RequestProperties = append(caps.Routes[i].RequestProperties, "connection")
		}
		if caps.Routes[i].OperationID == "getCardDAVStatus" {
			caps.Routes[i].QueryParameters = nil
		}
	}
	assert.False(newDaemonMCPCardDAV(backend.client, caps).SupportsCardDAVSelector())
	for i := range caps.Routes {
		if caps.Routes[i].OperationID == "listCardDAVRuns" {
			caps.Routes[i].QueryParameters = []string{"limit", "before_id"}
		}
		if caps.Routes[i].OperationID == "updateCardDAVBookRoles" {
			caps.Routes[i].RequestProperties = []string{"write_target", "subscribed", "lookup_source"}
		}
		if caps.Routes[i].OperationID == "resolveCardDAVConflict" {
			caps.Routes[i].RequestProperties = []string{"choice"}
		}
		if caps.Routes[i].OperationID == "unpublishCardDAVPerson" {
			caps.Routes[i].QueryParameters = nil
		}
	}
	limited := newDaemonMCPOperations(backend.client, caps)
	assert.NotContains(limited.capabilities(), "list_carddav_runs")
	assert.NotContains(limited.capabilities(), "update_carddav_book_roles")
	assert.NotContains(limited.capabilities(), "resolve_carddav_conflict")
	assert.NotContains(limited.capabilities(), "unpublish_carddav_person")
	assert.Contains(limited.capabilities(), "list_carddav_books")
	// Each missing dependency starts from the daemon's full capabilities.
	full, err := backend.client.MCPCapabilities(t.Context())
	require.NoError(err)
	for _, name := range []string{"update_carddav_book_roles", "resolve_carddav_conflict", "unpublish_carddav_person"} {
		require.Contains(newDaemonMCPOperations(backend.client, full).capabilities(), name)
	}
	for _, tc := range []struct {
		missing string
		dropped []string
	}{
		{"listCardDAVBooks", []string{"list_carddav_books", "update_carddav_book_roles", "resolve_carddav_conflict", "unpublish_carddav_person"}},
		{"getCardDAVConflict", []string{"get_carddav_conflict", "resolve_carddav_conflict"}},
		{"getCardDAVPublication", []string{"unpublish_carddav_person"}},
	} {
		copyCaps := *full
		copyCaps.Routes = slices.DeleteFunc(slices.Clone(full.Routes), func(r apiprotocol.MCPRouteDescriptor) bool { return r.OperationID == tc.missing })
		pruned := newDaemonMCPOperations(backend.client, &copyCaps).capabilities()
		for _, name := range tc.dropped {
			assert.NotContains(pruned, name, tc.missing)
		}
		assert.Contains(pruned, "list_carddav_connections")
	}

	// A fixed daemon error is an external contract: exercise the adapter's
	// classification without needing a race after a native commit.
	var daemonCode string
	fake := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		status := http.StatusConflict
		if daemonCode == string(operations.PublicErrorMicrosoftContactTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, `{"error":%q,"message":"private-provider-diagnostic"}`, daemonCode)
	})
	adapter := &daemonMCPOperations{client: fake, supported: []string{"update_carddav_book_roles", "resolve_carddav_conflict", "unpublish_carddav_person"}}
	for _, tc := range []struct {
		name, code, want string
		args             map[string]any
		uncertain        bool
	}{
		{"update_carddav_book_roles", "not_found", "not_found", map[string]any{"book_id": 1, "write_target": true, "subscribed": true, "lookup_source": true}, true},
		{"update_carddav_book_roles", "conflict", "conflict", map[string]any{"book_id": 1, "write_target": true, "subscribed": true, "lookup_source": true}, false},
		{"update_carddav_book_roles", "carddav_paused_for_upgrade", "carddav_paused_for_upgrade", map[string]any{"book_id": 1, "write_target": true, "subscribed": true, "lookup_source": true}, false},
		{"resolve_carddav_conflict", "not_found", "not_found", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "not_found", "not_found", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "carddav_conflict_stale", "carddav_conflict_stale", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "carddav_conflict_stale", "carddav_conflict_stale", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "carddav_conflict_pending", "carddav_conflict_pending", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "carddav_review_stale", "carddav_review_stale", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "carddav_review_stale", "carddav_review_stale", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "carddav_inference_review_required", "carddav_inference_review_required", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "microsoft_contact_too_large", "microsoft_contact_too_large", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "microsoft_contact_too_large", "operation_refused", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, true},
		{"resolve_carddav_conflict", "carddav_upstream_failed", "operation_refused", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "carddav_remote_protected", "carddav_remote_protected", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "carddav_publication_pending", "carddav_publication_pending", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "carddav_paused_for_upgrade", "carddav_paused_for_upgrade", map[string]any{"conflict_id": 1, "choice": "keep_local"}, false},
		{"resolve_carddav_conflict", "google_authorization_required", "google_authorization_required", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "microsoft_authorization_required", "microsoft_authorization_required", map[string]any{"conflict_id": 1, "choice": "keep_remote"}, false},
		{"resolve_carddav_conflict", "google_authorization_required", "google_authorization_required", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"resolve_carddav_conflict", "microsoft_authorization_required", "microsoft_authorization_required", map[string]any{"conflict_id": 1, "choice": "keep_local"}, true},
		{"unpublish_carddav_person", "not_found", "not_found", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "carddav_publication_changed", "carddav_publication_changed", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "carddav_conflict_pending", "carddav_conflict_pending", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "carddav_publication_pending", "operation_refused", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "conflict", "operation_refused", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "carddav_upstream_failed", "operation_refused", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "server_busy", "server_busy", map[string]any{"person_id": 1}, false},
		{"unpublish_carddav_person", "carddav_paused_for_upgrade", "carddav_paused_for_upgrade", map[string]any{"person_id": 1}, false},
		{"unpublish_carddav_person", "carddav_unsaved_card_details", "carddav_unsaved_card_details", map[string]any{"person_id": 1}, false},
		{"unpublish_carddav_person", "google_authorization_required", "google_authorization_required", map[string]any{"person_id": 1}, true},
		{"unpublish_carddav_person", "microsoft_authorization_required", "microsoft_authorization_required", map[string]any{"person_id": 1}, true},
		{"resolve_carddav_conflict", "server_busy", "server_busy", map[string]any{"conflict_id": 1, "choice": "keep_local"}, false},
	} {
		daemonCode = tc.code
		got, callErr := adapter.ExecuteOperation(t.Context(), tc.name, tc.args)
		require.NoError(callErr)
		assertLoopRefusal(t, got, tc.want, tc.uncertain)
		assert.NotContains(got.Text, "private-provider-diagnostic")
		wantText := map[string]string{
			string(operations.PublicErrorMicrosoftContactTooLarge): string(operations.PublicErrorMicrosoftContactTooLarge) + ": " + operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message,
			"carddav_conflict_pending":                             "carddav_conflict_pending: Resolve the existing CardDAV conflict before trying again.",
			"carddav_review_stale":                                 "carddav_review_stale: CardDAV publication review is stale; preview the publication and approve it again before retrying.",
			"carddav_inference_review_required":                    "carddav_inference_review_required: Inferred profile changes need review; preview the publication and approve it with the returned token before retrying.",
			"carddav_unsaved_card_details":                         "carddav_unsaved_card_details: Unpublishing deletes card details msgvault does not keep in this profile; confirm discarding those details and retry with discard_unsaved_details=true.",
		}[tc.want]
		if tc.want == "carddav_review_stale" && tc.args["choice"] == "keep_remote" {
			wantText = "carddav_review_stale: CardDAV conflict ownership changed; reread the conflict before retrying."
		}
		assert.Equal(wantText, got.Text)
	}
}

func TestCardDAVConflictReadsKeepDurableIdentity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend, bookID, st := cardDAVOperationFixture(t)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), bookID, store.CardDAVBookRoles{IsSubscribed: true, IsLookupSource: true}, nil))
	account, err := carddavrepo.New(st.Core()).GetAccountByName(t.Context(), "work")
	require.NoError(err)
	require.NotNil(account)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), account.ID)
	require.NoError(err)
	require.Len(books, 1)
	base := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:synthetic\r\nFN:Base Example\r\nEND:VCARD\r\n")
	href := "https://contacts.example/books/one/synthetic.vcf"
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: bookID, ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision, NextSyncToken: "synthetic-token", Upserts: []carddavrecord.RemoteResource{{Href: href, RemoteUID: "synthetic", RemoteETag: `"one"`, RemoteBody: base, SemanticHash: "synthetic-hash", DisplayName: "Base Example"}}})
	require.NoError(err)
	mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), bookID, href)
	require.NoError(err)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{AddressBookID: bookID, Href: href, ExpectedMappingRevision: mapping.MappingRevision, BaseLocalHash: mapping.LocalHash, LocalHash: mapping.LocalHash, BaseRemoteHash: mapping.RemoteSemanticHash, BaseRemoteETag: mapping.RemoteETag, RemoteETag: `"two"`, LocalBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:synthetic\r\nFN:Local Example\r\nEND:VCARD\r\n"), RemoteBody: []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:synthetic\r\nFN:Remote Example\r\nEND:VCARD\r\n")})
	require.NoError(err)
	listed, err := backend.ExecuteOperation(t.Context(), "list_carddav_conflicts", nil)
	require.NoError(err)
	conflicts := operationOutput[generated.CardDAVConflictsResponse](t, listed)
	require.Len(conflicts.Conflicts, 1)
	assert.Equal(conflict.ID, conflicts.Conflicts[0].ID)
	detail, err := backend.ExecuteOperation(t.Context(), "get_carddav_conflict", map[string]any{"conflict_id": conflict.ID})
	require.NoError(err)
	view := operationOutput[generated.CardDAVConflictDetailResponse](t, detail)
	assert.Equal(conflict.ID, view.ID)
	assert.Equal(bookID, view.AddressBook.ID)
	require.NotNil(view.Local.DisplayName)
	assert.Equal("Local Example", *view.Local.DisplayName)
	disclosure, err := backend.OperationDisclosure(t.Context(), "resolve_carddav_conflict", map[string]any{"conflict_id": conflict.ID, "choice": "keep_remote"})
	require.NoError(err)
	assert.Contains(disclosure, `"choice":"keep_remote"`)
	assert.Contains(disclosure, "keeping the remote version; this can change the local person")
	assert.NotContains(disclosure, "remove a remote contact")
	localDisclosure, err := backend.OperationDisclosure(t.Context(), "resolve_carddav_conflict", map[string]any{"conflict_id": conflict.ID, "choice": "keep_local"})
	require.NoError(err)
	assert.Contains(localDisclosure, "keeping the local version; this can create, update or remove a remote contact")
	result, err := backend.ExecuteOperation(t.Context(), "resolve_carddav_conflict", map[string]any{"conflict_id": conflict.ID, "choice": "keep_remote"})
	require.NoError(err)
	assertLoopRefusal(t, result, "carddav_unavailable", false)
}

func TestCardDAVUnpublishDisclosesOwnerAndKeepsPersonOnUnavailableConnection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend, bookID, st := cardDAVOperationFixture(t)
	require.NoError(st.SetCardDAVBookRolesContext(t.Context(), bookID, store.CardDAVBookRoles{IsWriteTarget: true, IsSubscribed: true}, nil))
	participant, err := st.EnsureParticipant("person@example.com", "Synthetic Person", "example.com")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	args := map[string]any{"person_id": person.ID}
	approved := false
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approved = true
		assert.Contains(request.Params.Message, `"connection":"work"`)
		assert.Contains(request.Params.Message, "unpublish the person; this can remove a remote contact while retaining the local person")
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "unpublish_carddav_person", Arguments: args})
	require.NoError(err)
	assert.True(approved)
	failure := loopToolFailure(t, result)
	assert.Equal("carddav_unavailable", failure["error"])
	assert.Equal(false, failure["operation_may_have_completed"])
}

func TestCardDAVUnpublishMCPDisclosesUnsavedDetailsAndForwardsDiscardFlag(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var seenDiscard, seenETag string
	fake := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/mcp/capabilities":
			caps := apiprotocol.MCPCapabilities{Version: 1, Routes: []apiprotocol.MCPRouteDescriptor{
				{OperationID: "listCardDAVBooks", Method: "GET", Path: "/api/v1/carddav/books", QueryParameters: []string{"connection"}},
				{OperationID: "getCardDAVPublication", Method: "GET", Path: "/api/v1/carddav/publications/{person_id}"},
				{OperationID: "unpublishCardDAVPerson", Method: "DELETE", Path: "/api/v1/carddav/publications/{person_id}", QueryParameters: []string{"expected_address_book_id", "discard_unsaved_details", "expected_card_etag"}},
			}}
			data, err := json.Marshal(caps)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = w.Write(data)
		case "GET /api/v1/carddav/books":
			_, _ = w.Write([]byte(`{"books":[{"id":9,"account_id":1,"connection":"work","name":"Personal","url":"https://contacts.example/books/personal/","write_target":true,"subscribed":true,"lookup_source":true,"needs_full_reconcile":false,"publish_policy":"manual"}]}`))
		case "GET /api/v1/carddav/publications/11":
			_, _ = w.Write([]byte(`{"person_id":11,"state":"published","desired":true,"address_book":{"id":9,"name":"Personal"},"unsaved_card_details":["birthday","photo"],"unsaved_card_details_etag":"\"etag-mcp-1\""}`))
		case "DELETE /api/v1/carddav/publications/11":
			seenDiscard = r.URL.Query().Get("discard_unsaved_details")
			seenETag = r.URL.Query().Get("expected_card_etag")
			if seenDiscard != "true" || seenETag != `"etag-mcp-1"` {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Unpublishing deletes card details that msgvault does not keep in this profile: birthday, photo. Export or copy them from your address book first, or read unsaved_card_details_etag and retry with discard_unsaved_details=true and expected_card_etag."}`))
				return
			}
			_, _ = w.Write([]byte(`{"person_id":11,"state":"unpublished","desired":false,"address_book":{"id":9,"name":"Personal"}}`))
		default:
			http.NotFound(w, r)
		}
	})
	backend := &daemonMCPOperations{client: fake, supported: []string{"list_carddav_books", "unpublish_carddav_person"}}
	var disclosure string
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
			disclosure = request.Params.Message
			return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	refused, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "unpublish_carddav_person",
		Arguments: map[string]any{"person_id": 11},
	})
	requirements.NoError(err)
	requirements.True(refused.IsError)
	structuredBytes, err := json.Marshal(refused.StructuredContent)
	requirements.NoError(err)
	var failure map[string]any
	requirements.NoError(json.Unmarshal(structuredBytes, &failure))
	assertions.Equal("carddav_unsaved_card_details", failure["error"])
	assertions.Equal(false, failure["operation_may_have_completed"])
	requirements.Len(refused.Content, 1)
	refusedText, ok := refused.Content[0].(*sdkmcp.TextContent)
	requirements.True(ok)
	assertions.Contains(refusedText.Text, "carddav_unsaved_card_details")
	assertions.Contains(refusedText.Text, "discard_unsaved_details=true")
	assertions.Contains(disclosure, `"unsaved_card_details":["birthday","photo"]`)
	assertions.Contains(disclosure, "permanently deletes card details msgvault does not keep in the profile (birthday, photo)")

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "unpublish_carddav_person",
		Arguments: map[string]any{"person_id": 11, "discard_unsaved_details": true},
	})
	requirements.NoError(err)
	requirements.False(result.IsError)
	assertions.Equal("true", seenDiscard)
	assertions.Equal(`"etag-mcp-1"`, seenETag)
}

func TestCardDAVResolveKeepLocalMCPDisclosesUnsavedDetailsAndForwardsDiscardFlag(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var seenDiscard bool
	var seenRevision int64
	fake := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/mcp/capabilities":
			caps := apiprotocol.MCPCapabilities{Version: 1, Routes: []apiprotocol.MCPRouteDescriptor{
				{OperationID: "listCardDAVBooks", Method: "GET", Path: "/api/v1/carddav/books", QueryParameters: []string{"connection"}},
				{OperationID: "getCardDAVConflict", Method: "GET", Path: "/api/v1/carddav/conflicts/{id}"},
				{OperationID: "resolveCardDAVConflict", Method: "POST", Path: "/api/v1/carddav/conflicts/{id}/resolve", RequestProperties: []string{"choice", "expected_review_revision", "discard_unsaved_details"}},
			}}
			data, err := json.Marshal(caps)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = w.Write(data)
		case "GET /api/v1/carddav/books":
			_, _ = w.Write([]byte(`{"books":[{"id":9,"account_id":1,"connection":"work","name":"Personal","url":"https://contacts.example/books/personal/","write_target":true,"subscribed":true,"lookup_source":true,"needs_full_reconcile":false,"publish_policy":"manual"}]}`))
		case "GET /api/v1/carddav/conflicts/7":
			_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Personal"},"review_revision":4,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"deleted","emails":[],"phones":[]},"remote":{"state":"present","display_name":"Remote Example","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"unsaved_card_details":["birthday","note"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
		case "POST /api/v1/carddav/conflicts/7/resolve":
			var body struct {
				Choice                 string `json:"choice"`
				ExpectedReviewRevision int64  `json:"expected_review_revision"`
				DiscardUnsavedDetails  bool   `json:"discard_unsaved_details"`
			}
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
				return
			}
			seenDiscard = body.DiscardUnsavedDetails
			seenRevision = body.ExpectedReviewRevision
			if !body.DiscardUnsavedDetails {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"carddav_unsaved_card_details","message":"Keeping the local version deletes card details that msgvault does not keep in this profile: birthday, note."}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":7,"status":"resolved","resolution":"keep_local"}`))
		default:
			http.NotFound(w, r)
		}
	})
	backend := &daemonMCPOperations{client: fake, supported: []string{"list_carddav_books", "get_carddav_conflict", "resolve_carddav_conflict"}}
	var disclosure string
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
			disclosure = request.Params.Message
			return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	})
	refused, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "resolve_carddav_conflict",
		Arguments: map[string]any{"conflict_id": 7, "choice": "keep_local"},
	})
	requirements.NoError(err)
	requirements.True(refused.IsError)
	structuredBytes, err := json.Marshal(refused.StructuredContent)
	requirements.NoError(err)
	var failure map[string]any
	requirements.NoError(json.Unmarshal(structuredBytes, &failure))
	assertions.Equal("carddav_unsaved_card_details", failure["error"])
	assertions.Equal(false, failure["operation_may_have_completed"])
	requirements.Len(refused.Content, 1)
	refusedText, ok := refused.Content[0].(*sdkmcp.TextContent)
	requirements.True(ok)
	assertions.Contains(refusedText.Text, "Keeping the local version deletes card details")
	assertions.Contains(disclosure, `"unsaved_card_details":["birthday","note"]`)
	assertions.Contains(disclosure, "permanently deletes card details msgvault does not keep in the profile (birthday, note)")

	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{
		Name:      "resolve_carddav_conflict",
		Arguments: map[string]any{"conflict_id": 7, "choice": "keep_local", "discard_unsaved_details": true},
	})
	requirements.NoError(err)
	requirements.False(result.IsError)
	assertions.True(seenDiscard)
	assertions.Equal(int64(4), seenRevision)
}

func TestCardDAVResolveKeepLocalContactTooLargeReturnsPublicGuidance(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	fake := newMCPDaemonClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/mcp/capabilities":
			caps := apiprotocol.MCPCapabilities{Version: 1, Routes: []apiprotocol.MCPRouteDescriptor{
				{OperationID: "listCardDAVBooks", Method: "GET", Path: "/api/v1/carddav/books", QueryParameters: []string{"connection"}},
				{OperationID: "getCardDAVConflict", Method: "GET", Path: "/api/v1/carddav/conflicts/{id}"},
				{OperationID: "resolveCardDAVConflict", Method: "POST", Path: "/api/v1/carddav/conflicts/{id}/resolve", RequestProperties: []string{"choice", "expected_review_revision", "discard_unsaved_details"}},
			}}
			data, err := json.Marshal(caps)
			if !assert.NoError(t, err) {
				return
			}
			_, _ = w.Write(data)
		case "GET /api/v1/carddav/connections":
			_, _ = w.Write([]byte(`{"connections":[{"connection":"outlook","orphaned":false,"status":{}}]}`))
		case "GET /api/v1/carddav/books":
			_, _ = w.Write([]byte(`{"books":[{"id":9,"name":"Contacts","connection":"outlook","url":"https://graph.example/contacts","write_target":true,"subscribed":true,"lookup_source":false,"needs_full_reconcile":false}]}`))
		case "GET /api/v1/carddav/conflicts/7":
			_, _ = w.Write([]byte(`{"id":7,"address_book":{"id":9,"name":"Contacts"},"review_revision":4,"status":"unresolved","base":{"state":"unavailable","emails":[],"phones":[]},"local":{"state":"present","display_name":"Local Example","emails":[],"phones":[]},"remote":{"state":"present","display_name":"Remote Example","emails":[],"phones":[]},"allowed_resolutions":["keep_local","keep_remote"],"created_at":"2026-08-28T09:10:11Z","updated_at":"2026-08-28T10:11:12Z"}`))
		case "POST /api/v1/carddav/conflicts/7/resolve":
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"microsoft_contact_too_large","message":"private outlook diagnostic payload"}`))
		default:
			http.NotFound(w, r)
		}
	})
	backend := &daemonMCPOperations{client: fake, supported: []string{"list_carddav_books", "get_carddav_conflict", "resolve_carddav_conflict"}}
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyCardDAV}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, _ *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "resolve_carddav_conflict", Arguments: map[string]any{"conflict_id": 7, "choice": "keep_local"}})
	requirements.NoError(err)
	requirements.True(result.IsError)
	structuredBytes, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	var failure map[string]any
	requirements.NoError(json.Unmarshal(structuredBytes, &failure))
	assertions.Equal("microsoft_contact_too_large", failure["error"])
	assertions.Equal(true, failure["operation_may_have_completed"])
	requirements.Len(result.Content, 1)
	text, ok := result.Content[0].(*sdkmcp.TextContent)
	requirements.True(ok)
	assertions.Equal(
		string(operations.PublicErrorMicrosoftContactTooLarge)+": "+operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message,
		text.Text,
	)
	assertions.NotContains(text.Text, "private outlook diagnostic payload")
}
