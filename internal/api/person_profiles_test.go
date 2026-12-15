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
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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
	person := createDirectoryHTTPPerson(t, st, "Alex Example", "alex@example.test", "friend", "Example", false)
	path := fmt.Sprintf("%s/%d", peoplePath, person.ID)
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
			response := personRequest(t, srv, http.MethodPost, peoplePath,
				fmt.Appendf(nil, `{"participant_id":%d,"display_name":%s}`, participant, tc.displayName), "")
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
			response = personRequest(t, srv, http.MethodGet, peoplePath, nil, "")
			require.Equal(t, http.StatusOK, response.Code)
			var listed PeopleResponse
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

	createdResponse := personRequest(t, srv, http.MethodPost, peoplePath,
		fmt.Appendf(nil, `{"participant_id":%d}`, alice), "")
	require.Equal(http.StatusCreated, createdResponse.Code)
	var created store.Person
	require.NoError(json.Unmarshal(createdResponse.Body.Bytes(), &created))
	assert.Equal([]int64{alice}, created.ParticipantIDs)
	assert.NotEmpty(created.VCardUID)
	etag := createdResponse.Header().Get("ETag")
	assert.NotEmpty(etag)

	repromotedResponse := personRequest(t, srv, http.MethodPost, peoplePath,
		fmt.Appendf(nil, `{"participant_id":%d}`, alice), "")
	require.Equal(http.StatusOK, repromotedResponse.Code)
	var repromoted store.Person
	require.NoError(json.Unmarshal(repromotedResponse.Body.Bytes(), &repromoted))
	assert.Equal(created.ID, repromoted.ID)

	listResponse := personRequest(t, srv, http.MethodGet, peoplePath, nil, "")
	require.Equal(http.StatusOK, listResponse.Code)
	var listed PeopleResponse
	require.NoError(json.Unmarshal(listResponse.Body.Bytes(), &listed))
	require.Len(listed.People, 1)
	assert.Equal(created.ID, listed.People[0].ID)

	getResponse := personRequest(t, srv, http.MethodGet,
		fmt.Sprintf("%s/%d", peoplePath, created.ID), nil, "")
	require.Equal(http.StatusOK, getResponse.Code)
	assert.Equal(etag, getResponse.Header().Get("ETag"))

	updatedResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", peoplePath, created.ID),
		[]byte(`{"display_name":"alice"}`), etag)
	require.Equal(http.StatusOK, updatedResponse.Code)
	var updated store.Person
	require.NoError(json.Unmarshal(updatedResponse.Body.Bytes(), &updated))
	require.NotNil(updated.DisplayName)
	assert.Equal("alice", *updated.DisplayName)

	clearedResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", peoplePath, created.ID),
		[]byte(`{"display_name":null}`), updatedResponse.Header().Get("ETag"))
	require.Equal(http.StatusOK, clearedResponse.Code)
	var cleared store.Person
	require.NoError(json.Unmarshal(clearedResponse.Body.Bytes(), &cleared))
	assert.Nil(cleared.DisplayName)

	staleResponse := personRequest(t, srv, http.MethodPatch,
		fmt.Sprintf("%s/%d", peoplePath, created.ID),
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
	person := createDirectoryHTTPPerson(t, st, "Example Person", email, "friend", "Example", false)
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
	_, err = st.Store.ApplyCardDAVSyncPlanContext(t.Context(), store.CardDAVSyncPlan{
		AddressBookID: books[0].ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision,
		Upserts: []store.CardDAVRemoteResource{{
			Href: books[0].CanonicalURL + "person.vcf", RemoteUID: remoteUID,
			RemoteETag: `"one"`, RemoteBody: body, SemanticHash: "person-card",
			DisplayName: "Example Person", Emails: []string{email},
		}},
	})
	require.NoError(err)

	response := personRequest(t, srv, http.MethodGet,
		fmt.Sprintf("%s/%d", peoplePath, personID), nil, "")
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
	assert.Equal(string(store.CardDAVMappingMapped), responsePerson.CardDAVBindings[0].MappingStatus)

	for _, uid := range []string{personUID, remoteUID} {
		lookup := personRequest(t, srv, http.MethodGet, peoplePath+"/by-uid?uid="+url.QueryEscape(uid), nil, "")
		require.Equal(http.StatusOK, lookup.Code, lookup.Body.String())
		var resolved struct {
			ID       int64  `json:"id"`
			VCardUID string `json:"vcard_uid"`
		}
		require.NoError(json.Unmarshal(lookup.Body.Bytes(), &resolved))
		assert.Equal(personID, resolved.ID)
		assert.Equal(personUID, resolved.VCardUID)
	}

	directory := personRequest(t, srv, http.MethodGet, peoplePath+"/directory", nil, "")
	require.Equal(http.StatusOK, directory.Code, directory.Body.String())
	var directoryPage struct {
		People []struct {
			ID              int64  `json:"id"`
			VCardUID        string `json:"vcard_uid"`
			CardDAVBindings []struct {
				RemoteUID string `json:"remote_uid"`
			} `json:"carddav_bindings"`
		} `json:"people"`
	}
	require.NoError(json.Unmarshal(directory.Body.Bytes(), &directoryPage))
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
		peoplePath+"/by-uid?uid="+url.QueryEscape(remoteUID), nil, "")
	require.Equal(http.StatusConflict, response.Code, response.Body.String())
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal("person_uid_ambiguous", body.Error)
}

func TestDirectoryPeopleHTTPReturnsNoStorePage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	participant := st.mustParticipant(t, "alice@example.test", "Alice Example", "example.test")
	person, _, err := st.Store.CreatePersonFromParticipant(participant)
	require.NoError(err)
	name := "Alice Example"
	person, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, &name)
	require.NoError(err)
	_, err = st.Store.AddPersonCategoryContext(t.Context(), person.ID, store.PersonCategoryInput{
		OriginalValue: "friend", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	response := personRequest(t, srv, http.MethodGet,
		peoplePath+"/directory?q=alcie&category=friend&limit=1", nil, "")
	require.Equal(http.StatusOK, response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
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
	oversized := createDirectoryHTTPPerson(t, st, "Large Example", "large@example.test", "friend", "Example", false)
	ordinary := createDirectoryHTTPPerson(t, st, "Ordinary Example", "ordinary@example.test", "friend", "Example", false)
	wrapped := struct {
		*stubIdentityCacheStore
		senderCeilingStore
	}{st, failingPersonCeilingStore{st.Store, oversized.ID}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}}, wrapped, nil, testLogger())

	oversizedResp := personRequest(t, srv, http.MethodGet, fmt.Sprintf("%s/%d", peoplePath, oversized.ID), nil, "")
	require.Equal(t, http.StatusOK, oversizedResp.Code, oversizedResp.Body.String())
	var oversizedBody map[string]any
	require.NoError(t, json.Unmarshal(oversizedResp.Body.Bytes(), &oversizedBody))
	assert.NotContains(t, oversizedBody, "sender_class_ceiling")
	assert.NotContains(t, oversizedBody, "sender_class_ceiling_basis")

	for _, path := range []string{
		fmt.Sprintf("%s/%d", peoplePath, ordinary.ID),
		peoplePath + "/by-uid?uid=" + url.QueryEscape(ordinary.VCardUID),
	} {
		ordinaryResp := personRequest(t, srv, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, ordinaryResp.Code, ordinaryResp.Body.String())
		var ordinaryBody map[string]any
		require.NoError(t, json.Unmarshal(ordinaryResp.Body.Bytes(), &ordinaryBody))
		assert.Equal(t, "contact", ordinaryBody["sender_class_ceiling"])
		assert.Equal(t, "curated_person", ordinaryBody["sender_class_ceiling_basis"])
	}
}

func TestDirectoryPeopleHTTPMapsEveryQueryParameter(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	alice := createDirectoryHTTPPerson(t, st, "Alice Example", "alice@example.test", "friend", "Acme", true)
	bob := createDirectoryHTTPPerson(t, st, "Bob Example", "bob@example.test", "colleague", "Other", false)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "query", path: peoplePath + "/directory?q=alcie"},
		{name: "address", path: peoplePath + "/directory?address=ALICE%40example.test"},
		{name: "combined query and address", path: peoplePath + "/directory?q=alcie&address=alice%40example.test"},
		{name: "contact state", path: peoplePath + "/directory?contact_state=active"},
		{name: "category", path: peoplePath + "/directory?category=friend"},
		{name: "organization", path: peoplePath + "/directory?organization=Acme"},
		{name: "primary channel", path: peoplePath + "/directory?primary_channel=email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := personRequest(t, srv, http.MethodGet, tc.path, nil, "")
			require.Equal(http.StatusOK, response.Code)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assertDirectoryPeopleResponseIDs(t, response, alice.ID)
		})
	}

	first := personRequest(t, srv, http.MethodGet, peoplePath+"/directory?limit=1", nil, "")
	require.Equal(http.StatusOK, first.Code)
	var page DirectoryPeopleResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(page.NextCursor)
	second := personRequest(t, srv, http.MethodGet,
		peoplePath+"/directory?limit=1&cursor="+page.NextCursor, nil, "")
	require.Equal(http.StatusOK, second.Code)
	assertDirectoryPeopleResponseIDs(t, second, bob.ID)
}

func TestDirectoryPeopleHTTPFiltersSortsAndReturnsLastContact(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newIdentityLinkTestServer(t)
	recent := createDirectoryHTTPPerson(t, st, "Alpha Recent", "recent@example.test", "friend", "Acme", true)
	older := createDirectoryHTTPPerson(t, st, "Zulu Older", "older@example.test", "friend", "Acme", true)
	never := createDirectoryHTTPPerson(t, st, "Bravo Never", "never@example.test", "friend", "Acme", false)
	_, err := st.Store.DB().ExecContext(t.Context(), st.Store.Rebind(`UPDATE person_contact_state SET last_contact_at = ? WHERE person_id = ?`), "2026-08-20T10:00:00Z", recent.ID)
	require.NoError(err)
	_, err = st.Store.DB().ExecContext(t.Context(), st.Store.Rebind(`UPDATE person_contact_state SET last_contact_at = ? WHERE person_id = ?`), "2026-01-10T09:00:00Z", older.ID)
	require.NoError(err)

	after := url.QueryEscape("2026-06-01T00:00:00Z")
	filtered := personRequest(t, srv, http.MethodGet,
		peoplePath+"/directory?sort=last_contact_desc&last_contact_after="+after, nil, "")
	require.Equal(http.StatusOK, filtered.Code, filtered.Body.String())
	var filteredPage struct {
		People []struct {
			ID            int64   `json:"id"`
			LastContactAt *string `json:"last_contact_at"`
		} `json:"people"`
	}
	require.NoError(json.Unmarshal(filtered.Body.Bytes(), &filteredPage))
	require.Len(filteredPage.People, 1)
	assert.Equal(recent.ID, filteredPage.People[0].ID)
	require.NotNil(filteredPage.People[0].LastContactAt)
	assert.Equal("2026-08-20T10:00:00Z", *filteredPage.People[0].LastContactAt)

	first := personRequest(t, srv, http.MethodGet,
		peoplePath+"/directory?contact_state=active&sort=last_contact_asc&limit=1", nil, "")
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage DirectoryPeopleResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	assert.Equal([]int64{older.ID}, directoryHTTPPersonIDs(firstPage.People))
	require.NotEmpty(firstPage.NextCursor)

	second := personRequest(t, srv, http.MethodGet,
		peoplePath+"/directory?contact_state=active&sort=last_contact_asc&limit=1&cursor="+url.QueryEscape(firstPage.NextCursor), nil, "")
	require.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage DirectoryPeopleResponse
	require.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	assert.Equal([]int64{recent.ID}, directoryHTTPPersonIDs(secondPage.People))
	assert.Empty(secondPage.NextCursor)
	assert.NotEqual(never.ID, secondPage.People[0].ID)
}

func TestDirectoryPeopleHTTPRejectsInvalidLastContactQuery(t *testing.T) {
	t.Parallel()
	srv, _ := newIdentityLinkTestServer(t)
	for _, test := range []struct {
		path string
		code string
	}{
		{path: peoplePath + "/directory?sort=oldestish", code: "invalid_query"},
		{path: peoplePath + "/directory?last_contact_after=yesterday", code: "invalid_parameter"},
		{path: peoplePath + "/directory?last_contact_before=tomorrow", code: "invalid_parameter"},
	} {
		response := personRequest(t, srv, http.MethodGet, test.path, nil, "")
		assert.Equal(t, http.StatusBadRequest, response.Code, test.path)
		assertDirectoryPeopleError(t, response, test.code)
	}
}

func TestDirectoryPeopleHTTPRejectsInvalidParametersAndStaleProjection(t *testing.T) {
	t.Parallel()
	srv, _ := newIdentityLinkTestServer(t)
	for _, tc := range []struct {
		name string
		path string
		code string
	}{
		{name: "cursor", path: peoplePath + "/directory?cursor=not-a-cursor", code: "invalid_cursor"},
		{name: "query", path: peoplePath + "/directory?contact_state=unknown", code: "invalid_query"},
		{name: "limit", path: peoplePath + "/directory?limit=many", code: "invalid_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := personRequest(t, srv, http.MethodGet, tc.path, nil, "")
			require.Equal(t, http.StatusBadRequest, response.Code)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assertDirectoryPeopleError(t, response, tc.code)
		})
	}

	staleServer := NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}},
		&staleDirectoryPeopleStore{stubIdentityCacheStore: newDirectoryTestStore(t)}, nil, testLogger())
	stale := personRequest(t, staleServer, http.MethodGet, peoplePath+"/directory", nil, "")
	require.Equal(t, http.StatusServiceUnavailable, stale.Code)
	assert.Equal(t, "no-store", stale.Header().Get("Cache-Control"))
	assertDirectoryPeopleError(t, stale, "directory_projection_stale")
}

func TestDirectoryPeopleHTTPAcceptsEveryPublishedContactState(t *testing.T) {
	t.Parallel()
	srv, _ := newIdentityLinkTestServer(t)
	for _, state := range []string{"", "active", "inactive"} {
		path := peoplePath + "/directory"
		if state != "" {
			path += "?contact_state=" + state
		}
		response := personRequest(t, srv, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, response.Code, state)
	}
}

type staleDirectoryPeopleStore struct {
	*stubIdentityCacheStore
}

func (s *staleDirectoryPeopleStore) DirectoryPeoplePageContext(
	context.Context, store.DirectoryPeopleQuery,
) (*store.DirectoryPeoplePage, error) {
	return nil, store.ErrDirectoryProjectionStale
}

func newDirectoryTestStore(t *testing.T) *stubIdentityCacheStore {
	t.Helper()
	return newStubIdentityCacheStore(testutil.NewTestStore(t))
}

func createDirectoryHTTPPerson(
	t *testing.T,
	st *stubIdentityCacheStore,
	displayName, email, category, organizationName string,
	active bool,
) *store.Person {
	t.Helper()
	participantID, err := st.Store.EnsureParticipantByIdentifier("email", email, displayName)
	require.NoError(t, err)
	person, _, err := st.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(t, err)
	person, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, &displayName)
	require.NoError(t, err)
	_, err = st.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: email,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.Store.AddPersonCategoryContext(t.Context(), person.ID, store.PersonCategoryInput{
		OriginalValue: category, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{
		Name: organizationName, Kind: store.OrganizationKindCompany,
	})
	require.NoError(t, err)
	_, err = st.AddEmploymentContext(t.Context(), store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	if active {
		_, err = st.Store.DB().ExecContext(t.Context(), st.Store.Rebind(`INSERT INTO person_contact_state (
			person_id, last_contact_channel, last_contact_at, interaction_count
		) VALUES (?, 'email', CURRENT_TIMESTAMP, 1)`), person.ID)
		require.NoError(t, err)
	}
	return person
}

func assertDirectoryPeopleResponseIDs(t *testing.T, response *httptest.ResponseRecorder, want ...int64) {
	t.Helper()
	var page DirectoryPeopleResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
	got := make([]int64, len(page.People))
	for i, person := range page.People {
		got[i] = person.ID
	}
	assert.Equal(t, want, got)
}

func directoryHTTPPersonIDs(people []store.DirectoryPersonSummary) []int64 {
	ids := make([]int64, 0, len(people))
	for _, person := range people {
		ids = append(ids, person.ID)
	}
	return ids
}

func TestDirectoryPeopleHTTPAlwaysEmitsArrays(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newIdentityLinkTestServer(t)
	participantID, err := st.Store.EnsureParticipantByIdentifier("email", "arrays@example.test", "Array Person")
	require.NoError(err)
	_, _, err = st.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	response := personRequest(t, srv, http.MethodGet, peoplePath+"/directory", nil, "")
	require.Equal(http.StatusOK, response.Code)
	var body struct {
		People []struct {
			Categories    []string `json:"categories"`
			Organizations []string `json:"organizations"`
		} `json:"people"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(body.People, 1)
	assert.NotNil(body.People)
	assert.NotNil(body.People[0].Categories)
	assert.NotNil(body.People[0].Organizations)
	assert.Empty(body.People[0].Categories)
	assert.Empty(body.People[0].Organizations)
}

func TestListPeopleHTTPEncodesNilSliceAsArray(t *testing.T) {
	t.Parallel()
	srv, _ := newIdentityLinkTestServer(t)
	response := personRequest(t, srv, http.MethodGet, peoplePath, nil, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.JSONEq(t, `{"people":[]}`, response.Body.String())
}

func assertDirectoryPeopleError(t *testing.T, response *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body ErrorResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal(t, want, body.Error)
}

func TestPersonProfileHTTPDelete(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newIdentityLinkTestServer(t)
	alice := st.mustParticipant(t, "alice@example.com", "alice", "example.com")
	person, _, err := st.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	path := fmt.Sprintf("%s/%d", peoplePath, person.ID)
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

func TestPersonProfileHTTPDeleteReportsConflicts(t *testing.T) {
	t.Parallel()
	srv, _ := newIdentityLinkTestServer(t)
	for _, test := range []struct {
		name string
		err  error
		code string
	}{
		{name: "CardDAV publication", err: store.ErrPersonCardDAVPublished, code: "person_carddav_published"},
		{name: "enrichment dispatch", err: store.ErrPersonEnrichmentDispatchInProgress, code: "person_enrichment_dispatch_in_progress"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			srv.writePersonError(response, test.err)
			assert.Equal(t, http.StatusConflict, response.Code)
			assert.Contains(t, response.Body.String(), `"`+test.code+`"`)
		})
	}
}

func TestPersonPatchSchemaRequiresNullableDisplayName(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	for _, document := range []*huma.OpenAPI{OpenAPIDocument(), openAPIClientDocument()} {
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
				RemoteUID: "urn:uuid:remote-22", MappingStatus: store.CardDAVMappingMapped,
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
			var body ErrorResponse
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
			var body ErrorResponse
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
			var body ErrorResponse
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
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, peoplePath+"/search", bytes.NewReader(body))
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

func TestDirectoryPeopleHTTPAmbiguousLocality(t *testing.T) {
	srv, st := newIdentityLinkTestServer(t)
	p := createDirectoryHTTPPerson(t, st, "Alex Example", "alex@example.test", "friend", "Example Co", false)
	for _, region := range []string{"Ontario", "Ohio"} {
		_, err := st.Store.AddPersonAddressContext(t.Context(), p.ID, store.PersonAddressInput{
			AddressKind: store.PersonAddressPostal, Locality: new("Toronto"), Region: &region,
			StreetAddress: new("Private Road"), GeoURI: new("geo:43.65,-79.38"),
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
	}
	response := personRequest(t, srv, http.MethodGet, peoplePath+"/directory?locality=Toronto&limit=1", nil, "")
	require.Equal(t, http.StatusBadRequest, response.Code)
	assert.JSONEq(t, `{"error":"ambiguous_locality","message":"Multiple places match this locality. Specify region or country to narrow the search."}`, response.Body.String())
}

func TestDirectoryPeopleHTTPLocation(t *testing.T) {
	srv, st := newIdentityLinkTestServer(t)
	p := createDirectoryHTTPPerson(t, st, "Alex Example", "alex@example.test", "friend", "Example Co", false)
	start := time.Date(2020, 3, 31, 23, 59, 59, 0, time.UTC)
	_, err := st.Store.AddPersonAddressContext(t.Context(), p.ID, store.PersonAddressInput{
		AddressKind: store.PersonAddressPostal, Locality: new("Toronto"), Region: new("Ontario"), CountryCode: new("CA"),
		StreetAddress: new("Private Road"), PostalCode: new("SECRET"), GeoURI: new("geo:43.65001,-79.39002"),
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser, ActiveFrom: &start, ActiveUntil: new(start.Add(time.Hour))},
	})
	require.NoError(t, err)
	for _, params := range []string{"locality=Toronto&region=Ontario&country=CA", "near_latitude=43.65&near_longitude=-79.39&radius_km=1"} {
		response := personRequest(t, srv, http.MethodGet, peoplePath+"/directory?"+params+"&present_from=2020-03-31&present_until=2020-03-31", nil, "")
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		var page DirectoryPeopleResponse
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &page))
		require.Len(t, page.People, 1)
		assert.Equal(t, p.ID, page.People[0].ID)
		require.Len(t, page.People[0].LocationMatches, 1)
		assert.Equal(t, "dated", page.People[0].LocationMatches[0].Presence)
		assert.Equal(t, &store.DirectoryLocationCoverage{Total: 1, Matched: 1}, page.LocationCoverage)
		assert.Nil(t, page.CadenceCoverage)
		require.NotNil(t, page.Location)
		assert.Equal(t, new(start.Add(time.Second-time.Nanosecond)), page.Location.PresentUntil)
		for _, private := range []string{"Private Road", "SECRET", "43.65001", "79.39002"} {
			assert.NotContains(t, response.Body.String(), private)
		}
	}
	for _, params := range []string{
		"locality=", "country=CA", "region=Ontario", "present_from=2020-03-01&present_until=2020-03-31",
		"locality=Toronto&present_from=2020-03-01", "locality=Toronto&present_until=2020-03-31",
		"locality=Toronto&present_from=2020-03-31&present_until=2020-03-01", "locality=Toronto&present_from=bad&present_until=bad",
		"near_latitude=1&radius_km=2", "near_latitude=1&near_longitude=2", "near_latitude=0&near_longitude=0&radius_km=1&locality=Toronto",
		"near_latitude=91&near_longitude=0&radius_km=1", "near_latitude=0&near_longitude=-181&radius_km=1",
		"near_latitude=0&near_longitude=0&radius_km=0", "near_latitude=0&near_longitude=0&radius_km=20001",
		"near_latitude=0&near_longitude=0&radius_km=NaN", "near_latitude=0&near_longitude=0&radius_km=bad",
	} {
		response := personRequest(t, srv, http.MethodGet, peoplePath+"/directory?"+params, nil, "")
		assert.Equal(t, http.StatusBadRequest, response.Code, params)
	}
}
