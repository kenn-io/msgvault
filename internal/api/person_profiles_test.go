package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/personsearch"
)

type fakePersonSearchEngine struct {
	results         []personsearch.Result
	err             error
	queries         []string
	limits          []int
	organizationIDs []int64
}

func TestPatchPersonRejectsInvalidDisplayName(t *testing.T) {
	srv, st := newIdentityLinkTestServer(t)
	person := apitest.MustDirectoryPerson(t, st.Store, "Alex Example", "alex@example.test", "friend", "Example", false)
	path := fmt.Sprintf("%s/%d", directory.PeoplePath, person.ID)
	response := personRequest(t, srv, http.MethodGet, path, nil, "")
	require.Equal(t, http.StatusOK, response.Code)

	response = personRequest(t, srv, http.MethodPatch, path, []byte(`{"display_name":"Alex\rExample"}`), response.Header().Get("ETag"))
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
}

func TestCreatePersonRejectsInvalidDisplayName(t *testing.T) {
	for _, tc := range []struct {
		name, displayName string
	}{
		{"carriage return", `"\r"`},
		{"NUL", `"Alex\u0000Example"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, st := newIdentityLinkTestServer(t)
			participant := st.mustParticipant(t, "alex@example.com", "Alex", "example.com")
			response := personRequest(t, srv, http.MethodPost, directory.PeoplePath,
				fmt.Appendf(nil, `{"participant_id":%d,"display_name":%s}`, participant, tc.displayName), "")
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			response = personRequest(t, srv, http.MethodGet, directory.PeoplePath, nil, "")
			require.Equal(t, http.StatusOK, response.Code)
			var listed directory.PeopleResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &listed))
			assert.Empty(t, listed.People)
		})
	}
}

func (e *fakePersonSearchEngine) Search(
	_ context.Context, query string, limit int, organizationID int64,
) ([]personsearch.Result, error) {
	e.queries = append(e.queries, query)
	e.limits = append(e.limits, limit)
	e.organizationIDs = append(e.organizationIDs, organizationID)
	return e.results, e.err
}

func TestPersonProfileHTTPPromoteListGetUpdateAndConflictingLink(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	alice := st.mustParticipant(t, "alice@example.com", "alice", "example.com")
	bob := st.mustParticipant(t, "bob@example.com", "bob", "example.com")

	createdResponse := personRequest(t, srv, http.MethodPost, directory.PeoplePath,
		fmt.Appendf(nil, `{"participant_id":%d}`, alice), "")
	require.Equal(http.StatusCreated, createdResponse.Code)
	var created store.Person
	require.NoError(json.Unmarshal(createdResponse.Body.Bytes(), &created))
	assert.Equal([]int64{alice}, created.ParticipantIDs)
	assert.NotEmpty(created.VCardUID)
	etag := createdResponse.Header().Get("ETag")
	assert.NotEmpty(etag)

	repromotedResponse := personRequest(t, srv, http.MethodPost, directory.PeoplePath,
		fmt.Appendf(nil, `{"participant_id":%d}`, alice), "")
	require.Equal(http.StatusOK, repromotedResponse.Code)
	var repromoted store.Person
	require.NoError(json.Unmarshal(repromotedResponse.Body.Bytes(), &repromoted))
	assert.Equal(created.ID, repromoted.ID)

	listResponse := personRequest(t, srv, http.MethodGet, directory.PeoplePath, nil, "")
	require.Equal(http.StatusOK, listResponse.Code)
	var listed directory.PeopleResponse
	require.NoError(json.Unmarshal(listResponse.Body.Bytes(), &listed))
	require.Len(listed.People, 1)
	assert.Equal(created.ID, listed.People[0].ID)

	getResponse := personRequest(t, srv, http.MethodGet,
		fmt.Sprintf("%s/%d", directory.PeoplePath, created.ID), nil, "")
	require.Equal(http.StatusOK, getResponse.Code)
	assert.Equal(etag, getResponse.Header().Get("ETag"))

	updatedResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", directory.PeoplePath, created.ID),
		[]byte(`{"display_name":"alice"}`), etag)
	require.Equal(http.StatusOK, updatedResponse.Code)
	var updated store.Person
	require.NoError(json.Unmarshal(updatedResponse.Body.Bytes(), &updated))
	require.NotNil(updated.DisplayName)
	assert.Equal("alice", *updated.DisplayName)

	clearedResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", directory.PeoplePath, created.ID),
		[]byte(`{"display_name":null}`), updatedResponse.Header().Get("ETag"))
	require.Equal(http.StatusOK, clearedResponse.Code)
	var cleared store.Person
	require.NoError(json.Unmarshal(clearedResponse.Body.Bytes(), &cleared))
	assert.Nil(cleared.DisplayName)

	staleResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", directory.PeoplePath, created.ID),
		[]byte(`{"display_name":"alice stale"}`), etag)
	assert.Equal(http.StatusConflict, staleResponse.Code)

	_, _, err := st.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)
	linkResponse := postIdentityLink(t, srv, "/api/v1/identity/links",
		IdentityLinkRequest{ParticipantA: alice, ParticipantB: bob})
	assert.Equal(http.StatusConflict, linkResponse.Code)
}

func TestPersonProfileHTTPExposesCardDAVBindingAndLooksUpEitherUID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	const (
		remoteUID = "urn:uuid:77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
		email     = "person@example.test"
	)
	person := apitest.MustDirectoryPerson(t, st.Store, "Example Person", email, "friend", "Example", false)
	personUID := person.VCardUID
	personID := person.ID
	account, books, err := st.Store.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		ConnectionName: "personal", BaseURL: "https://contacts.example.test/dav", Username: "example",
		PrincipalURL: "https://contacts.example.test/principal/",
		HomeURL:      "https://contacts.example.test/books/",
		Books: []store.CardDAVDiscoveredBook{{
			CanonicalURL: "https://contacts.example.test/books/personal/", DisplayName: "Personal",
		}},
	})
	require.NoError(err)
	require.Len(books, 1)
	body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + remoteUID +
		"\r\nFN:Example Person\r\nEMAIL:" + email + "\r\nEND:VCARD\r\n")
	_, err = st.Store.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision,
		Upserts: []carddavrecord.RemoteResource{{
			Href: books[0].CanonicalURL + "person.vcf", RemoteUID: remoteUID,
			RemoteETag: `"one"`, RemoteBody: body, SemanticHash: "person-card",
			DisplayName: "Example Person", Emails: []string{email},
		}},
	})
	require.NoError(err)

	response := personRequest(t, srv, http.MethodGet,
		fmt.Sprintf("%s/%d", directory.PeoplePath, personID), nil, "")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var responsePerson struct {
		VCardUID        string `json:"vcard_uid"`
		CardDAVBindings []struct {
			Connection    string `json:"connection"`
			Book          string `json:"book"`
			Href          string `json:"href"`
			RemoteUID     string `json:"remote_uid"`
			MappingStatus string `json:"mapping_status"`
		} `json:"carddav_bindings"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &responsePerson))
	assert.Equal(personUID, responsePerson.VCardUID)
	require.Len(responsePerson.CardDAVBindings, 1)
	assert.Equal("personal", responsePerson.CardDAVBindings[0].Connection)
	assert.Equal("Personal", responsePerson.CardDAVBindings[0].Book)
	assert.Equal(books[0].CanonicalURL+"person.vcf", responsePerson.CardDAVBindings[0].Href)
	assert.Equal(remoteUID, responsePerson.CardDAVBindings[0].RemoteUID)
	assert.Equal(string(carddavrecord.MappingMapped), responsePerson.CardDAVBindings[0].MappingStatus)

	for _, uid := range []string{personUID, remoteUID} {
		lookup := personRequest(t, srv, http.MethodGet, directory.PeoplePath+"/by-uid?uid="+url.QueryEscape(uid), nil, "")
		require.Equal(http.StatusOK, lookup.Code, lookup.Body.String())
		var resolved struct {
			ID       int64  `json:"id"`
			VCardUID string `json:"vcard_uid"`
		}
		require.NoError(json.Unmarshal(lookup.Body.Bytes(), &resolved))
		assert.Equal(personID, resolved.ID)
		assert.Equal(personUID, resolved.VCardUID)
	}

	pageResponse := personRequest(t, srv, http.MethodGet, directory.PeoplePath+"/directory", nil, "")
	require.Equal(http.StatusOK, pageResponse.Code, pageResponse.Body.String())
	var directoryPage struct {
		People []struct {
			ID              int64  `json:"id"`
			VCardUID        string `json:"vcard_uid"`
			CardDAVBindings []struct {
				RemoteUID string `json:"remote_uid"`
			} `json:"carddav_bindings"`
		} `json:"people"`
	}
	require.NoError(json.Unmarshal(pageResponse.Body.Bytes(), &directoryPage))
	require.Len(directoryPage.People, 1)
	assert.Equal(personID, directoryPage.People[0].ID)
	assert.Equal(personUID, directoryPage.People[0].VCardUID)
	require.Len(directoryPage.People[0].CardDAVBindings, 1)
	assert.Equal(remoteUID, directoryPage.People[0].CardDAVBindings[0].RemoteUID)
}

func TestPersonUIDLookupReturnsConflictForAmbiguousCardDAVUID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	_, books, err := st.Store.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		ConnectionName: "personal", BaseURL: "https://contacts.example.test/dav", Username: "example",
		PrincipalURL: "https://contacts.example.test/principal/",
		HomeURL:      "https://contacts.example.test/books/",
		Books: []store.CardDAVDiscoveredBook{
			{CanonicalURL: "https://contacts.example.test/books/one/", DisplayName: "One"},
			{CanonicalURL: "https://contacts.example.test/books/two/", DisplayName: "Two"},
		},
	})
	require.NoError(err)
	require.Len(books, 2)
	const remoteUID = "urn:uuid:77822e26-3cd5-40d0-a0fd-6f0ff63b204b"
	for i, book := range books {
		name := fmt.Sprintf("Example Person %d", i+1)
		var personID int64
		require.NoError(st.Store.DB().QueryRowContext(t.Context(), st.Store.Rebind(`INSERT INTO persons (vcard_uid, display_name)
			VALUES (?, ?) RETURNING id`), fmt.Sprintf("person-uid-%d", i+1), name).Scan(&personID))
		body := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + remoteUID +
			"\r\nFN:" + name + "\r\nEND:VCARD\r\n")
		_, err := st.Store.DB().ExecContext(t.Context(), st.Store.Rebind(`INSERT INTO carddav_resources (
			address_book_id, href, remote_uid, remote_etag, remote_body,
			remote_semantic_hash, local_hash, mapping_status, governance, person_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'mapped', 'remote', ?)`),
			book.ID, book.CanonicalURL+"person.vcf", remoteUID, `"one"`, body,
			fmt.Sprintf("remote-hash-%d", i+1), fmt.Sprintf("local-hash-%d", i+1), personID)
		require.NoError(err)
	}

	response := personRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/by-uid?uid="+url.QueryEscape(remoteUID), nil, "")
	require.Equal(http.StatusConflict, response.Code, response.Body.String())
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal("person_uid_ambiguous", body.Error)
}

type failingPersonCeilingStore struct {
	*store.Store

	personID int64
}

func (s failingPersonCeilingStore) SenderClassCeilingsContext(ctx context.Context, participants, persons, sources []int64) (store.SenderClassCeilings, error) {
	if slices.Contains(persons, s.personID) {
		return store.SenderClassCeilings{}, store.ErrSenderRelationshipLimit
	}
	return s.Store.SenderClassCeilingsContext(ctx, participants, persons, sources)
}

func TestPersonProfileHTTPCeilingOmittedOnLookupLimit(t *testing.T) {
	_, st := newIdentityLinkTestServer(t)
	oversized := apitest.MustDirectoryPerson(t, st.Store, "Large Example", "large@example.test", "friend", "Example", false)
	ordinary := apitest.MustDirectoryPerson(t, st.Store, "Ordinary Example", "ordinary@example.test", "friend", "Example", false)
	wrapped := struct {
		*stubIdentityCacheStore
		senderCeilingStore
	}{st, failingPersonCeilingStore{st.Store, oversized.ID}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, wrapped, nil, testLogger())

	oversizedResp := personRequest(t, srv, http.MethodGet, fmt.Sprintf("%s/%d", directory.PeoplePath, oversized.ID), nil, "")
	require.Equal(t, http.StatusOK, oversizedResp.Code, oversizedResp.Body.String())
	var oversizedBody map[string]any
	require.NoError(t, json.Unmarshal(oversizedResp.Body.Bytes(), &oversizedBody))
	assert.NotContains(t, oversizedBody, "sender_class_ceiling")
	assert.NotContains(t, oversizedBody, "sender_class_ceiling_basis")

	for _, path := range []string{
		fmt.Sprintf("%s/%d", directory.PeoplePath, ordinary.ID),
		directory.PeoplePath + "/by-uid?uid=" + url.QueryEscape(ordinary.VCardUID),
	} {
		ordinaryResp := personRequest(t, srv, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, ordinaryResp.Code, ordinaryResp.Body.String())
		var ordinaryBody map[string]any
		require.NoError(t, json.Unmarshal(ordinaryResp.Body.Bytes(), &ordinaryBody))
		assert.Equal(t, "contact", ordinaryBody["sender_class_ceiling"])
		assert.Equal(t, "curated_person", ordinaryBody["sender_class_ceiling_basis"])
	}
}

func TestPersonProfileHTTPDelete(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	alice := st.mustParticipant(t, "alice@example.com", "alice", "example.com")
	person, _, err := st.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	path := fmt.Sprintf("%s/%d", directory.PeoplePath, person.ID)
	etag := fmt.Sprintf(`"person-%d-r%d"`, person.ID, person.Revision)

	missingIfMatch := personRequest(t, srv, http.MethodDelete, path, nil, "")
	assert.Equal(http.StatusPreconditionRequired, missingIfMatch.Code)

	stale := personRequest(t, srv, http.MethodDelete, path, nil,
		fmt.Sprintf(`"person-%d-r%d"`, person.ID, person.Revision+7))
	assert.Equal(http.StatusConflict, stale.Code)

	deleted := personRequest(t, srv, http.MethodDelete, path, nil, etag)
	require.Equal(http.StatusNoContent, deleted.Code)
	assert.Empty(deleted.Body.Bytes())

	gone := personRequest(t, srv, http.MethodGet, path, nil, "")
	assert.Equal(http.StatusNotFound, gone.Code)
	deletedAgain := personRequest(t, srv, http.MethodDelete, path, nil, etag)
	assert.Equal(http.StatusNotFound, deletedAgain.Code)
}

func TestPersonPatchSchemaRequiresNullableDisplayName(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	for _, document := range []*huma.OpenAPI{OpenAPIDocument(), OpenAPIClientDocument()} {
		schema := document.Components.Schemas.Map()["PatchPersonRequest"]
		require.NotNil(schema)
		assert.Contains(schema.Required, "display_name")
		require.Contains(schema.Properties, "display_name")
		assert.True(schema.Properties["display_name"].Nullable)
	}
}

func TestSemanticPersonSearchReturnsRankedDurableRootsWithScores(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	firstName := "Synthetic Architect"
	secondName := "Test Researcher"
	engine := &fakePersonSearchEngine{results: []personsearch.Result{
		{Person: store.Person{
			ID: 22, VCardUID: "00000000-0000-4000-8000-000000000022",
			DisplayName: &firstName, Revision: 4, ParticipantIDs: []int64{220},
			CardDAVBindings: []store.CardDAVBinding{{
				Connection: "personal", Book: "Personal",
				Href:      "https://contacts.example.test/book/person.vcf",
				RemoteUID: "urn:uuid:remote-22", MappingStatus: carddavrecord.MappingMapped,
			}},
		}, Score: 0.91},
		{Person: store.Person{
			ID: 11, VCardUID: "00000000-0000-4000-8000-000000000011",
			DisplayName: &secondName, Revision: 7, ParticipantIDs: []int64{110},
		}, Score: 0.82},
	}}
	srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, "")

	response := semanticPersonSearchRequest(t, srv,
		[]byte(`{"query":"  synthetic product architect  "}`), "")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	assert.Equal("no-store", response.Header().Get("Cache-Control"))
	assert.Equal([]string{"synthetic product architect"}, engine.queries)
	assert.Equal([]int{defaultPersonSearchLimit}, engine.limits)
	var body PersonSearchResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(body.Results, 2)
	assert.Equal(int64(22), body.Results[0].Person.ID)
	require.Len(body.Results[0].Person.CardDAVBindings, 1)
	assert.Equal("urn:uuid:remote-22", body.Results[0].Person.CardDAVBindings[0].RemoteUID)
	assert.InDelta(0.91, body.Results[0].Score, 0.00001)
	assert.Equal(int64(11), body.Results[1].Person.ID)
	assert.InDelta(0.82, body.Results[1].Score, 0.00001)
	assert.NotContains(response.Body.String(), "renderer_policy")
	assert.NotContains(response.Body.String(), `"text"`)
}

func TestSemanticPersonSearchReturnsEmptyArrayAndPassesExplicitLimit(t *testing.T) {
	t.Parallel()
	engine := &fakePersonSearchEngine{results: []personsearch.Result{}}
	srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, "")

	response := semanticPersonSearchRequest(t, srv,
		[]byte(`{"query":"no matching person","limit":3,"organization_id":13}`), "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, []int{3}, engine.limits)
	assert.Equal(t, []int64{13}, engine.organizationIDs)
	assert.JSONEq(t, `{"results":[]}`, response.Body.String())
}

func TestSemanticPersonSearchValidatesQueryAndLimit(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body string
	}{
		{name: "blank query", body: `{"query":"  "}`},
		{name: "negative limit", body: `{"query":"synthetic","limit":-1}`},
		{name: "limit above bound", body: `{"query":"synthetic","limit":101}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			engine := &fakePersonSearchEngine{}
			srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, "")
			response := semanticPersonSearchRequest(t, srv, []byte(test.body), "")
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			assert.Empty(t, engine.queries)
		})
	}
}

func TestSemanticPersonSearchRequiresAuthenticationAndNeverCaches(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	const apiKey = "person-search-test-key"
	engine := &fakePersonSearchEngine{results: []personsearch.Result{}}
	srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, apiKey)

	unauthorized := semanticPersonSearchRequest(t, srv,
		[]byte(`{"query":"synthetic"}`), "")
	assert.Equal(http.StatusUnauthorized, unauthorized.Code, unauthorized.Body.String())
	assert.Equal("no-store", unauthorized.Header().Get("Cache-Control"))
	assert.Empty(engine.queries)

	authorized := semanticPersonSearchRequest(t, srv,
		[]byte(`{"query":"synthetic"}`), apiKey)
	assert.Equal(http.StatusOK, authorized.Code, authorized.Body.String())
	assert.Equal("no-store", authorized.Header().Get("Cache-Control"))
}

func TestSemanticPersonSearchReportsEveryVectorStatusState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		status    VectorStatus
		statusErr string
		wantCode  string
	}{
		{name: "disabled", status: VectorStatusDisabled, wantCode: "vector_not_enabled"},
		{name: "initializing", status: VectorStatusInitializing, wantCode: "vector_initializing"},
		{name: "failed", status: VectorStatusError, statusErr: "synthetic migration failure", wantCode: "vector_init_failed"},
		{name: "stale", status: VectorStatusStale, statusErr: "synthetic stale index", wantCode: "index_stale"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			engine := &fakePersonSearchEngine{}
			srv := newSemanticPersonSearchServer(t, engine, test.status, "")
			if test.status == VectorStatusError {
				srv.SetVectorInitError(errors.New(test.statusErr))
			}
			if test.status == VectorStatusStale {
				srv.SetVectorStale(test.statusErr)
			}
			response := semanticPersonSearchRequest(t, srv,
				[]byte(`{"query":"synthetic"}`), "")
			require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			var body apiwire.ErrorResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(test.wantCode, body.Error)
			assert.Empty(engine.queries)
		})
	}
}

func TestSemanticPersonSearchClearsCachedStaleStatusBeforeServing(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg := vector.Config{}
	backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
	engine := &fakePersonSearchEngine{results: []personsearch.Result{}}
	srv := NewServerWithOptions(ServerOptions{
		Config:             &config.Config{},
		Logger:             testLogger(),
		Backend:            backend,
		VectorCfg:          cfg,
		VectorStatus:       VectorStatusStale,
		PersonSearchEngine: engine,
	})
	srv.SetVectorStale("synthetic cached stale status")
	status, _ := srv.VectorStatus()
	require.Equal(VectorStatusStale, status, "precondition: stale is cached")

	response := semanticPersonSearchRequest(t, srv,
		[]byte(`{"query":"synthetic"}`), "")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	assert.Equal([]string{"synthetic"}, engine.queries)
	status, detail := srv.VectorStatus()
	assert.Equal(VectorStatusReady, status)
	assert.Empty(detail)
}

func TestSemanticPersonSearchMapsGenerationAndEmbeddingErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		err         error
		wantCode    string
		wantMessage string
		wantDetail  string
	}{
		{name: "not enabled", err: vector.ErrNotEnabled, wantCode: "vector_not_enabled"},
		{
			name: "semantic people disabled", err: vector.ErrSemanticPersonEmbeddingsDisabled,
			wantCode: "person_embeddings_disabled", wantMessage: "[vector.people] enabled = true",
		},
		{
			name: "semantic people unconsented", err: vector.ErrSemanticPersonEmbeddingConsentRequired,
			wantCode: "person_embedding_consent_required", wantMessage: "person provider consent --semantic-embeddings",
		},
		{
			name: "semantic person policy unavailable",
			err: fmt.Errorf("%w: read current policy: synthetic config source unavailable",
				vector.ErrSemanticPersonEmbeddingPolicyUnavailable),
			wantCode:    "person_embedding_policy_unavailable",
			wantMessage: "cannot verify the current semantic person embedding policy",
		},
		{name: "building", err: vector.ErrIndexBuilding, wantCode: "index_building"},
		{
			name: "person coverage incomplete", err: personsearch.ErrPersonCoverageIncomplete,
			wantCode: "index_building", wantMessage: "msgvault embeddings resume --backstop",
		},
		{
			name: "person coverage terminal rejection",
			err: &personsearch.CoverageIncompleteError{
				Generation: 7, Rejected: 2,
			},
			wantCode:    "index_building",
			wantMessage: "run `msgvault embeddings resume --backstop` first",
			wantDetail:  "if terminal rejections remain",
		},
		{name: "embedding timeout", err: vector.ErrEmbeddingTimeout, wantCode: "embedding_timeout"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			engine := &fakePersonSearchEngine{err: test.err}
			srv := newSemanticPersonSearchServer(t, engine, VectorStatusReady, "")
			response := semanticPersonSearchRequest(t, srv,
				[]byte(`{"query":"synthetic"}`), "")
			requirements.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			var body apiwire.ErrorResponse
			requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			assertions.Equal(test.wantCode, body.Error)
			if test.wantMessage != "" {
				assertions.Contains(body.Message, test.wantMessage)
			}
			if test.wantDetail != "" {
				assertions.Contains(body.Message, test.wantDetail)
			}
		})
	}
}

func TestSemanticPersonSearchDistinguishesIndexStaleFromProviderRuntimeStale(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		err        error
		wantStatus VectorStatus
	}{
		{name: "index stale", err: vector.ErrIndexStale, wantStatus: VectorStatusStale},
		{name: "provider runtime stale", err: vector.ErrSemanticPersonEmbeddingRuntimeStale, wantStatus: VectorStatusReady},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			cfg := vector.Config{Enabled: true}
			backend := &resolvingVectorBackend{fingerprint: cfg.GenerationFingerprint()}
			engine := &fakePersonSearchEngine{err: test.err}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{}, Logger: testLogger(),
				Backend: backend, VectorCfg: cfg, VectorStatus: VectorStatusReady,
				PersonSearchEngine: engine,
			})
			srv.refreshVectorStatus(t.Context())
			backend.fingerprint = "rebuilt"
			srv.SetVectorRestartFingerprint(func(context.Context) (string, error) { return "rebuilt", nil })

			response := semanticPersonSearchRequest(t, srv, []byte(`{"query":"synthetic"}`), "")
			require.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			var body apiwire.ErrorResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal("index_stale", body.Error)
			assert.Equal([]string{"synthetic"}, engine.queries)
			status, detail := srv.VectorStatus()
			assert.Equal(test.wantStatus, status)
			if test.wantStatus == VectorStatusReady {
				assert.Equal("The vector index does not match configured embedding settings", body.Message)
				assert.Empty(detail)
			}
		})
	}
}

func newSemanticPersonSearchServer(
	t *testing.T, engine PersonSearchEngine, status VectorStatus, apiKey string,
) *Server {
	t.Helper()
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: apiKey}},
		Logger: testLogger(), VectorStatus: status, PersonSearchEngine: engine,
	})
}

func semanticPersonSearchRequest(
	t *testing.T, srv *Server, body []byte, apiKey string,
) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, directory.PeoplePath+"/search", bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		request.Header.Set("X-Api-Key", apiKey)
	}
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	return response
}

func personRequest(
	t *testing.T, srv *Server, method, path string, body []byte, ifMatch string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	return response
}
