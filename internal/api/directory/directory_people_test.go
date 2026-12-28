package directory_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDirectoryPeopleHTTPReturnsNoStorePage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, st := newOrganizationTestServerWithStore(t)
	participant := apitest.MustParticipant(t, st, "alice@example.test", "Alice Example", "example.test")
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(err)
	name := "Alice Example"
	person, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, &name)
	require.NoError(err)
	_, err = st.AddPersonCategoryContext(t.Context(), person.ID, store.PersonCategoryInput{
		OriginalValue: "friend", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	response := organizationRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/directory?q=alcie&category=friend&limit=1", nil, "")
	require.Equal(http.StatusOK, response.Code)
	assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
}

func TestDirectoryPeopleHTTPMapsEveryQueryParameter(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, st := newOrganizationTestServerWithStore(t)
	alice := apitest.MustDirectoryPerson(t, st, "Alice Example", "alice@example.test", "friend", "Acme", true)
	bob := apitest.MustDirectoryPerson(t, st, "Bob Example", "bob@example.test", "colleague", "Other", false)

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "query", path: directory.PeoplePath + "/directory?q=alcie"},
		{name: "address", path: directory.PeoplePath + "/directory?address=ALICE%40example.test"},
		{name: "combined query and address", path: directory.PeoplePath + "/directory?q=alcie&address=alice%40example.test"},
		{name: "contact state", path: directory.PeoplePath + "/directory?contact_state=active"},
		{name: "category", path: directory.PeoplePath + "/directory?category=friend"},
		{name: "organization", path: directory.PeoplePath + "/directory?organization=Acme"},
		{name: "primary channel", path: directory.PeoplePath + "/directory?primary_channel=email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := organizationRequest(t, srv, http.MethodGet, tc.path, nil, "")
			require.Equal(http.StatusOK, response.Code)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assertDirectoryPeopleResponseIDs(t, response, alice.ID)
		})
	}

	first := organizationRequest(t, srv, http.MethodGet, directory.PeoplePath+"/directory?limit=1", nil, "")
	require.Equal(http.StatusOK, first.Code)
	var page directory.DirectoryPeopleResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	require.NotEmpty(page.NextCursor)
	second := organizationRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/directory?limit=1&cursor="+page.NextCursor, nil, "")
	require.Equal(http.StatusOK, second.Code)
	assertDirectoryPeopleResponseIDs(t, second, bob.ID)
}

func TestDirectoryPeopleHTTPFiltersSortsAndReturnsLastContact(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv, st := newOrganizationTestServerWithStore(t)
	recent := apitest.MustDirectoryPerson(t, st, "Alpha Recent", "recent@example.test", "friend", "Acme", true)
	older := apitest.MustDirectoryPerson(t, st, "Zulu Older", "older@example.test", "friend", "Acme", true)
	never := apitest.MustDirectoryPerson(t, st, "Bravo Never", "never@example.test", "friend", "Acme", false)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_contact_state SET last_contact_at = ? WHERE person_id = ?`), "2026-08-20T10:00:00Z", recent.ID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_contact_state SET last_contact_at = ? WHERE person_id = ?`), "2026-01-10T09:00:00Z", older.ID)
	require.NoError(err)

	after := url.QueryEscape("2026-06-01T00:00:00Z")
	filtered := organizationRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/directory?sort=last_contact_desc&last_contact_after="+after, nil, "")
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

	first := organizationRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/directory?contact_state=active&sort=last_contact_asc&limit=1", nil, "")
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage directory.DirectoryPeopleResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	assert.Equal([]int64{older.ID}, directoryHTTPPersonIDs(firstPage.People))
	require.NotEmpty(firstPage.NextCursor)

	second := organizationRequest(t, srv, http.MethodGet,
		directory.PeoplePath+"/directory?contact_state=active&sort=last_contact_asc&limit=1&cursor="+url.QueryEscape(firstPage.NextCursor), nil, "")
	require.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage directory.DirectoryPeopleResponse
	require.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	assert.Equal([]int64{recent.ID}, directoryHTTPPersonIDs(secondPage.People))
	assert.Empty(secondPage.NextCursor)
	assert.NotEqual(never.ID, secondPage.People[0].ID)
}

func TestDirectoryPeopleHTTPRejectsInvalidLastContactQuery(t *testing.T) {
	t.Parallel()
	srv, _ := newOrganizationTestServerWithStore(t)
	for _, test := range []struct {
		path string
		code string
	}{
		{path: directory.PeoplePath + "/directory?sort=oldestish", code: "invalid_query"},
		{path: directory.PeoplePath + "/directory?last_contact_after=yesterday", code: "invalid_parameter"},
		{path: directory.PeoplePath + "/directory?last_contact_before=tomorrow", code: "invalid_parameter"},
	} {
		response := organizationRequest(t, srv, http.MethodGet, test.path, nil, "")
		assert.Equal(t, http.StatusBadRequest, response.Code, test.path)
		assertDirectoryPeopleError(t, response, test.code)
	}
}

func TestDirectoryPeopleHTTPRejectsInvalidParametersAndStaleProjection(t *testing.T) {
	t.Parallel()
	srv, _ := newOrganizationTestServerWithStore(t)
	for _, tc := range []struct {
		name string
		path string
		code string
	}{
		{name: "cursor", path: directory.PeoplePath + "/directory?cursor=not-a-cursor", code: "invalid_cursor"},
		{name: "query", path: directory.PeoplePath + "/directory?contact_state=unknown", code: "invalid_query"},
		{name: "limit", path: directory.PeoplePath + "/directory?limit=many", code: "invalid_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := organizationRequest(t, srv, http.MethodGet, tc.path, nil, "")
			require.Equal(t, http.StatusBadRequest, response.Code)
			assert.Equal(t, "no-store", response.Header().Get("Cache-Control"))
			assertDirectoryPeopleError(t, response, tc.code)
		})
	}

	staleServer := api.NewServer(&config.Config{Server: config.ServerConfig{APIPort: 8080}},
		&staleDirectoryPeopleStore{Store: testutil.NewTestStore(t)}, nil, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { require.NoError(t, staleServer.Shutdown(context.WithoutCancel(t.Context()))) })
	stale := organizationRequest(t, staleServer, http.MethodGet, directory.PeoplePath+"/directory", nil, "")
	require.Equal(t, http.StatusServiceUnavailable, stale.Code)
	assert.Equal(t, "no-store", stale.Header().Get("Cache-Control"))
	assertDirectoryPeopleError(t, stale, "directory_projection_stale")
}

func TestDirectoryPeopleHTTPAcceptsEveryPublishedContactState(t *testing.T) {
	t.Parallel()
	srv, _ := newOrganizationTestServerWithStore(t)
	for _, state := range []string{"", "active", "inactive"} {
		path := directory.PeoplePath + "/directory"
		if state != "" {
			path += "?contact_state=" + state
		}
		response := organizationRequest(t, srv, http.MethodGet, path, nil, "")
		require.Equal(t, http.StatusOK, response.Code, state)
	}
}

type staleDirectoryPeopleStore struct {
	*store.Store
}

func (s *staleDirectoryPeopleStore) DirectoryPeoplePageContext(
	context.Context, store.DirectoryPeopleQuery,
) (*store.DirectoryPeoplePage, error) {
	return nil, store.ErrDirectoryProjectionStale
}

func assertDirectoryPeopleResponseIDs(t *testing.T, response *httptest.ResponseRecorder, want ...int64) {
	t.Helper()
	var page directory.DirectoryPeopleResponse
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
	srv, st := newOrganizationTestServerWithStore(t)
	participantID, err := st.EnsureParticipantByIdentifier("email", "arrays@example.test", "Array Person")
	require.NoError(err)
	_, _, err = st.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	response := organizationRequest(t, srv, http.MethodGet, directory.PeoplePath+"/directory", nil, "")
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
	srv, _ := newOrganizationTestServerWithStore(t)
	response := organizationRequest(t, srv, http.MethodGet, directory.PeoplePath, nil, "")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.JSONEq(t, `{"people":[]}`, response.Body.String())
}

func assertDirectoryPeopleError(t *testing.T, response *httptest.ResponseRecorder, want string) {
	t.Helper()
	var body apiwire.ErrorResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	assert.Equal(t, want, body.Error)
}
