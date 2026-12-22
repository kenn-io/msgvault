package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
)

type directoryPeopleBackend struct {
	peoplebrowser.Backend

	page  *store.DirectoryPeoplePage
	err   error
	query store.DirectoryPeopleQuery
}

func (b *directoryPeopleBackend) ListDirectoryPeople(
	_ context.Context,
	query store.DirectoryPeopleQuery,
) (*store.DirectoryPeoplePage, error) {
	b.query = query
	return b.page, b.err
}

func directoryToolOptions(backend peoplebrowser.Backend) ServeOptions {
	opts := ServeOptions{Engine: &querytest.MockEngine{}, PeopleBackend: backend}
	if lister, ok := backend.(peoplebrowser.DirectoryLister); ok {
		opts.DirectoryBackend = lister
	}
	return opts
}

func TestMCPListDirectoryPeopleForwardsQueryAndReturnsRows(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	after := time.Date(2026, 8, 20, 12, 30, 0, 123456789, time.UTC)
	before := after.Add(24 * time.Hour)
	backend := &directoryPeopleBackend{page: &store.DirectoryPeoplePage{
		People: []store.DirectoryPersonSummary{{
			ID: 7, DisplayName: new("Alice Example"), Revision: 4,
			VCardUID: "person-7", CardDAVBindings: []store.CardDAVBinding{{
				Connection: "personal", Book: "Personal", Href: "https://contacts.example.test/book/person.vcf",
				RemoteUID: "urn:uuid:remote-7", MappingStatus: store.CardDAVMappingMapped,
			}},
			PrimaryChannel: "chat", ContactState: "active", LastContactAt: &after,
			Categories: []string{"friend"}, Organizations: []string{"Example Org"},
		}},
		NextCursor: "opaque/cursor+bytes",
	}}
	result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{
		"query": "Alice", "cursor": "opaque/cursor+bytes", "limit": 7,
		"address": `ÉCOLE+%_\@example.test`,
		"sort":    "last_contact_asc", "last_contact_after": after.Format(time.RFC3339Nano),
		"last_contact_before": before.Format(time.RFC3339Nano), "contact_state": "active",
		"category": "friend", "organization": "Example Org", "organization_id": 13, "primary_channel": "chat",
	})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(store.DirectoryPeopleQuery{
		Query: "Alice", Cursor: "opaque/cursor+bytes", Limit: 7,
		Address: `ÉCOLE+%_\@example.test`,
		Sort:    store.DirectoryPeopleSortLastContactAsc, LastContactAfter: &after,
		LastContactBefore: &before, ContactState: "active", Category: "friend",
		Organization: "Example Org", OrganizationID: 13, PrimaryChannel: "chat",
	}, backend.query)
	structured := toolStructuredContent(t, result)
	assert.Equal("opaque/cursor+bytes", structured["next_cursor"])
	people, ok := structured["people"].([]any)
	require.True(ok)
	require.Len(people, 1)
	row, ok := people[0].(map[string]any)
	require.True(ok)
	assert.InDelta(7, row["id"], 0)
	assert.Equal("Alice Example", row["display_name"])
	assert.Equal("person-7", row["vcard_uid"])
	bindings, ok := row["carddav_bindings"].([]any)
	require.True(ok)
	require.Len(bindings, 1)
	binding, ok := bindings[0].(map[string]any)
	require.True(ok)
	assert.Equal("urn:uuid:remote-7", binding["remote_uid"])
	assert.InDelta(4, row["revision"], 0)
	assert.Equal("2026-08-20T12:30:00.123456789Z", row["last_contact_at"])
	assert.Equal([]any{"friend"}, row["categories"])
	assert.Equal([]any{"Example Org"}, row["organizations"])
}

func TestMCPListDirectoryPeopleUsesStoreDefaultsAndAcceptsEmptyPage(t *testing.T) {
	assert := assert.New(t)
	backend := &directoryPeopleBackend{page: &store.DirectoryPeoplePage{People: []store.DirectoryPersonSummary{}}}
	result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(store.DefaultDirectoryPeopleLimit, backend.query.Limit)
	assert.Equal(store.DirectoryPeopleSortLastContactDesc, backend.query.Sort)
	structured := toolStructuredContent(t, result)
	assert.Equal([]any{}, structured["people"])
	assert.NotContains(structured, "next_cursor")

	result = rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{"limit": 0})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Zero(backend.query.Limit)
}

func TestMCPListDirectoryPeopleParsesDatesBeforeBackend(t *testing.T) {
	backend := &directoryPeopleBackend{page: &store.DirectoryPeoplePage{People: []store.DirectoryPersonSummary{}}}
	result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{
		"last_contact_after": "not-a-timestamp",
	})
	assert.Equal(t, true, result["isError"])
	assert.Contains(t, toolErrorTextFromResult(t, result), "last_contact_after must be RFC3339")
	assert.Zero(t, backend.query)
}

func TestMCPListDirectoryPeopleMapsKnownErrors(t *testing.T) {
	for _, test := range []struct {
		code string
		want string
	}{
		{code: "invalid_cursor", want: "invalid_cursor: directory cursor is invalid"},
		{code: "invalid_query", want: "invalid_query: directory query is invalid"},
		{code: "ambiguous_locality", want: "Specify region or country"},
		{code: "directory_projection_stale", want: "directory_projection_stale: directory data is refreshing"},
	} {
		t.Run(test.code, func(t *testing.T) {
			backend := &directoryPeopleBackend{err: directoryPeopleError{code: test.code}}
			result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{})
			assert.Equal(t, true, result["isError"])
			assert.Contains(t, toolErrorTextFromResult(t, result), test.want)
		})
	}
}

func TestMCPListDirectoryPeopleSanitizesUnavailableAndNilPages(t *testing.T) {
	for _, test := range []struct {
		name string
		page *store.DirectoryPeoplePage
		err  error
	}{
		{name: "unavailable", err: directoryPeopleError{code: "directory_unavailable"}},
		{name: "cancellation", err: context.Canceled},
		{name: "nil page", page: nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &directoryPeopleBackend{page: test.page, err: test.err}
			h := &handlers{engine: &querytest.MockEngine{}, directoryBackend: backend}
			result, err := h.listDirectoryPeople(t.Context(), toolRequest{arguments: map[string]any{}})
			require.Error(t, err)
			assert.Nil(t, result)
			var internal *internalError
			assert.ErrorAs(t, err, &internal)
		})
	}
}

func TestMCPListDirectoryPeopleRequiresDirectoryLister(t *testing.T) {
	require := require.New(t)
	result, err := (&handlers{
		engine: &querytest.MockEngine{},
	}).listDirectoryPeople(t.Context(), toolRequest{arguments: map[string]any{}})
	require.Error(err)
	assert.Nil(t, result)
	var internal *internalError
	require.ErrorAs(err, &internal)
}

type directoryPeopleError struct{ code string }

func (e directoryPeopleError) Error() string        { return e.code }
func (e directoryPeopleError) APIErrorCode() string { return e.code }

type directoryCapabilityOnlyBackend struct{ peoplebrowser.Backend }

type profileOnlyPeopleBackend struct {
	peoplebrowser.Backend

	profiles []store.Person
	profile  *peoplebrowser.PersonProfile
}

func (b *profileOnlyPeopleBackend) Search(context.Context, peoplebrowser.SearchRequest) (*peoplebrowser.SearchPage, error) {
	return &peoplebrowser.SearchPage{}, nil
}

func (b *profileOnlyPeopleBackend) ListProfiles(context.Context) ([]store.Person, error) {
	return b.profiles, nil
}

func (b *profileOnlyPeopleBackend) GetPersonProfile(context.Context, int64) (*peoplebrowser.PersonProfile, error) {
	return b.profile, nil
}

func TestMCPExistingPeopleToolsWorkWithoutDirectoryBackend(t *testing.T) {
	displayName := "Profile Person"
	backend := &profileOnlyPeopleBackend{
		profiles: []store.Person{{ID: 7, DisplayName: &displayName}},
		profile:  &peoplebrowser.PersonProfile{Person: store.Person{ID: 7, DisplayName: &displayName}},
	}
	options := peopleToolOptions(backend)
	assert := assert.New(t)

	tools := toolsByName(t, rawListTools(t, options, false))
	assert.Contains(tools, ToolSearchPeople)
	assert.Contains(tools, ToolGetPersonProfile)
	assert.NotContains(tools, ToolListDirectoryPeople)

	search := rawCallTool(t, options, ToolSearchPeople, map[string]any{})
	assert.NotEqual(true, search["isError"], "search_people result: %#v", search)
	profile := rawCallTool(t, options, ToolGetPersonProfile, map[string]any{"person_id": 7})
	assert.NotEqual(true, profile["isError"], "get_person_profile result: %#v", profile)
}

var _ peoplebrowser.Backend = (*directoryPeopleBackend)(nil)
var _ peoplebrowser.DirectoryLister = (*directoryPeopleBackend)(nil)
var _ peoplebrowser.Backend = (*directoryCapabilityOnlyBackend)(nil)
var _ peoplebrowser.Backend = (*profileOnlyPeopleBackend)(nil)
var _ peoplebrowser.ProfileLister = (*profileOnlyPeopleBackend)(nil)
var _ peoplebrowser.ProfileReader = (*profileOnlyPeopleBackend)(nil)

func TestMCPDirectoryCadence(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &directoryPeopleBackend{page: &store.DirectoryPeoplePage{People: []store.DirectoryPersonSummary{}}}
	result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{"cadence": "due", "due_within_days": 7, "sort": "most_overdue"})
	require.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal("due", backend.query.Cadence)
	require.NotNil(backend.query.DueWithinDays)
	assert.Equal(7, *backend.query.DueWithinDays)
}

func TestMCPListDirectoryPeopleLocation(t *testing.T) {
	backend := &directoryPeopleBackend{page: &store.DirectoryPeoplePage{
		People:           []store.DirectoryPersonSummary{{ID: 7, LocationMatches: []store.DirectoryLocationMatch{{Locality: "King City", DistanceKM: new(33.0)}}}},
		LocationCoverage: &store.DirectoryLocationCoverage{Total: 2, Matched: 1, NoCoordinates: 1},
	}}
	opts := directoryToolOptions(backend)
	result := rawCallTool(t, opts, ToolListDirectoryPeople, map[string]any{
		"near_latitude": 43.65, "near_longitude": -79.38, "radius_km": 40, "present_from": "2020-03-01", "present_until": "2020-03-31",
	})
	require.NotEqual(t, true, result["isError"], "%#v", result)
	assert.Equal(t, &store.DirectoryLocationFilter{NearLatitude: new(43.65), NearLongitude: new(-79.38), RadiusKM: new(40.0),
		PresentFrom: new(time.Date(2020, 3, 1, 0, 0, 0, 0, time.UTC)), PresentUntil: new(time.Date(2020, 4, 1, 0, 0, 0, -1, time.UTC))}, backend.query.Location)
	page := decodeDirectoryToolPage(t, result)
	assert.Equal(t, backend.page.LocationCoverage, page.LocationCoverage)
	assert.Equal(t, backend.page.People[0].LocationMatches, page.People[0].LocationMatches)
	result = rawCallTool(t, opts, ToolListDirectoryPeople, map[string]any{"locality": "Toronto", "region": "Ontario", "country": "CA"})
	require.NotEqual(t, true, result["isError"])
	assert.Equal(t, &store.DirectoryLocationFilter{Locality: "Toronto", Region: "Ontario", Country: "CA"}, backend.query.Location)
	bad := rawCallTool(t, opts, ToolListDirectoryPeople, map[string]any{"locality": "Toronto", "present_from": "2020-03-01"})
	assert.Equal(t, true, bad["isError"])
	tools := toolsByName(t, rawListTools(t, opts, true))
	schema, ok := tools[ToolListDirectoryPeople]["outputSchema"].(map[string]any)
	require.True(t, ok)
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok)
	assert.Contains(t, props, "location_coverage")
	assert.Contains(t, props, "location")
}

func TestMCPListDirectoryPeopleLocationUnsupported(t *testing.T) {
	backend := &directoryPeopleBackend{err: daemonclient.ErrDirectoryLocationUnsupported}
	result := rawCallTool(t, directoryToolOptions(backend), ToolListDirectoryPeople, map[string]any{"locality": "Toronto"})
	assert.Equal(t, true, result["isError"])
	assert.Contains(t, toolErrorTextFromResult(t, result), "5.125.0")
}

func TestMCPListDirectoryPeopleLocationTypes(t *testing.T) {
	backend := &directoryPeopleBackend{}
	h := &handlers{directoryBackend: backend}
	for _, args := range []map[string]any{
		{"locality": nil}, {"locality": true}, {"locality": 42.0},
		{"locality": "Toronto", "region": []string{"Ontario"}},
		{"near_latitude": 0.0, "near_longitude": 0.0, "radius_km": "40"},
	} {
		result, err := h.listDirectoryPeople(t.Context(), toolRequest{arguments: args})
		require.NoError(t, err)
		assert.True(t, result.isError, args)
		assert.Zero(t, backend.query)
	}
}
