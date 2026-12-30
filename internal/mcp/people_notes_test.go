package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
)

type recordingPeopleBackend struct {
	peoplebrowser.Backend

	searchRequest        peoplebrowser.SearchRequest
	searchPage           *peoplebrowser.SearchPage
	searchErr            error
	profiles             []store.Person
	profilesErr          error
	attributesPersonID   int64
	attributes           *peoplebrowser.Attributes
	attributesErr        error
	promoteParticipantID int64
	promotedPerson       *store.Person
	promoteErr           error
	setRequest           peoplebrowser.SetAttributeRequest
	setWrite             *store.PersonAttributeWrite
	setErr               error
	appendRequest        peoplebrowser.AppendNoteRequest
	appendWrite          *store.PersonAttributeWrite
	appendErr            error
	contactParticipantID int64
	contact              *query.PersonSummary
	contactErr           error
	calendarRequest      peoplebrowser.CalendarRequest
	calendar             *query.RelationshipCalendarResponse
	calendarErr          error
}

type namedPromotionTestBackend struct {
	*recordingPeopleBackend

	namedParticipantID int64
	displayName        *string
}

type perIDPeopleBackend struct {
	*recordingPeopleBackend

	contacts map[int64]*query.PersonSummary
}

func (b *perIDPeopleBackend) GetContact(_ context.Context, participantID int64) (*query.PersonSummary, error) {
	return b.contacts[participantID], nil
}

func (b *namedPromotionTestBackend) PromoteWithDisplayName(_ context.Context, participantID int64, displayName *string) (*OperationResult, error) {
	b.namedParticipantID = participantID
	b.displayName = displayName
	return &OperationResult{Output: b.promotedPerson}, b.promoteErr
}

func TestNamedPromotionSchemaIsLimitedToSupportingBackends(t *testing.T) {
	legacy := &recordingPeopleBackend{}
	legacyTools := toolsByName(t, rawListTools(t, peopleToolOptions(legacy), true))
	assert.Equal(t, []string{"participant_id"}, toolPropertyNames(t, legacyTools[ToolPromotePerson]))
	named := &namedPromotionTestBackend{recordingPeopleBackend: legacy}
	namedTools := toolsByName(t, rawListTools(t, peopleToolOptions(named), true))
	assert.Equal(t, []string{"display_name", "participant_id"}, toolPropertyNames(t, namedTools[ToolPromotePerson]))
}

func TestNamedPromotionWithoutDisplayNameNeedsNoConfirmation(t *testing.T) {
	for _, test := range []struct {
		name string
		args map[string]any
	}{
		{name: "omitted", args: map[string]any{"participant_id": 11}},
		{name: "null", args: map[string]any{"participant_id": 11, "display_name": nil}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
			backend := &namedPromotionTestBackend{recordingPeopleBackend: &recordingPeopleBackend{
				promotedPerson: &store.Person{ID: 7, VCardUID: "person-7", DisplayName: new("Observed Example"), Revision: 1, ParticipantIDs: []int64{11}, CreatedAt: now, UpdatedAt: now},
			}}
			result := rawCallTool(t, peopleToolOptions(backend), ToolPromotePerson, test.args)
			require.NotEqual(t, true, result["isError"], "result: %#v", result)
			assertions.Empty(result["inputRequests"])
			assertions.Equal(int64(11), backend.promoteParticipantID)
			assertions.Zero(backend.namedParticipantID)
			structured := toolStructuredContent(t, result)
			assertions.InDelta(7, structured["id"], 0)
			assertions.Equal("Observed Example", structured["display_name"])
		})
	}
}

func TestNamedPromotionStringRequiresConfirmation(t *testing.T) {
	for _, displayName := range []string{"Chosen Example", ""} {
		t.Run(displayName, func(t *testing.T) {
			assertions := assert.New(t)
			now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
			backend := &namedPromotionTestBackend{recordingPeopleBackend: &recordingPeopleBackend{
				promotedPerson: &store.Person{ID: 7, VCardUID: "person-7", Revision: 1, ParticipantIDs: []int64{11}, CreatedAt: now, UpdatedAt: now},
			}}
			args := map[string]any{"participant_id": 11, "display_name": displayName}
			rejected := confirmedCallTool(t, peopleToolOptions(backend), ToolPromotePerson, args, false)
			assertions.Equal(true, rejected["isError"])
			assertions.Zero(backend.namedParticipantID)
			assertions.Zero(backend.promoteParticipantID)

			prompted := false
			result := confirmedCallTool(t, peopleToolOptions(backend), ToolPromotePerson, args, true, func(message string) {
				prompted = true
				assertions.Contains(message, `"participant_id":11`)
			})
			assertions.True(prompted)
			assertions.Equal(false, result["isError"])
			assertions.Equal(int64(11), backend.namedParticipantID)
			require.NotNil(t, backend.displayName)
			assertions.Equal(displayName, *backend.displayName)
			assertions.Zero(backend.promoteParticipantID)
		})
	}
}

func (b *recordingPeopleBackend) GetContact(_ context.Context, participantID int64) (*query.PersonSummary, error) {
	b.contactParticipantID = participantID
	return b.contact, b.contactErr
}

func (b *recordingPeopleBackend) RelationshipCalendar(
	_ context.Context, request peoplebrowser.CalendarRequest,
) (*query.RelationshipCalendarResponse, error) {
	b.calendarRequest = request
	return b.calendar, b.calendarErr
}

func (b *recordingPeopleBackend) Search(_ context.Context, request peoplebrowser.SearchRequest) (*peoplebrowser.SearchPage, error) {
	b.searchRequest = request
	return b.searchPage, b.searchErr
}

func (b *recordingPeopleBackend) ListProfiles(_ context.Context) ([]store.Person, error) {
	return b.profiles, b.profilesErr
}

func (b *recordingPeopleBackend) ListAttributes(_ context.Context, personID int64) (*peoplebrowser.Attributes, error) {
	b.attributesPersonID = personID
	return b.attributes, b.attributesErr
}

func (b *recordingPeopleBackend) Promote(_ context.Context, participantID int64) (*store.Person, error) {
	b.promoteParticipantID = participantID
	return b.promotedPerson, b.promoteErr
}

func (b *recordingPeopleBackend) SetAttribute(_ context.Context, request peoplebrowser.SetAttributeRequest) (*store.PersonAttributeWrite, error) {
	b.setRequest = request
	return b.setWrite, b.setErr
}

func (b *recordingPeopleBackend) AppendNote(_ context.Context, request peoplebrowser.AppendNoteRequest) (*store.PersonAttributeWrite, error) {
	b.appendRequest = request
	return b.appendWrite, b.appendErr
}

func (b *recordingPeopleBackend) ListDirectoryPeople(_ context.Context, _ store.DirectoryPeopleQuery) (*store.DirectoryPeoplePage, error) {
	return nil, codedPeopleError{code: "directory_people_not_implemented"}
}

type codedPeopleError struct{ code string }

func (e codedPeopleError) Error() string        { return e.code }
func (e codedPeopleError) APIErrorCode() string { return e.code }

func peopleToolOptions(backend peoplebrowser.Backend) ServeOptions {
	opts := ServeOptions{
		Engine: &querytest.MockEngine{}, PeopleBackend: backend,
		AllowProfileWrites: true,
	}
	if lister, ok := backend.(peoplebrowser.DirectoryLister); ok {
		opts.DirectoryBackend = lister
	}
	return opts
}

func toolStructuredContent(t *testing.T, result map[string]any) map[string]any {
	t.Helper()
	structured, ok := result["structuredContent"].(map[string]any)
	require.True(t, ok, "result: %#v", result)
	return structured
}

func toolErrorTextFromResult(t *testing.T, result map[string]any) string {
	t.Helper()
	return task3ToolErrorText(t, task3RPCResponse{Result: result})
}

func TestMCPPeopleCapabilityAndWritePolicy(t *testing.T) {
	assert := assert.New(t)
	withoutPeople := toolsByName(t, rawListTools(t, ServeOptions{Engine: &querytest.MockEngine{}}, true))
	for _, name := range []string{ToolSearchPeople, ToolListDirectoryPeople, ToolGetPersonNotes, ToolGetPersonProfile, ToolGetPersonRelationship, ToolPromotePerson, ToolUpdatePersonNotes} {
		assert.NotContains(withoutPeople, name)
	}

	backend := &recordingPeopleBackend{}
	readOnly := toolsByName(t, rawListTools(t, peopleToolOptions(backend), false))
	assert.Contains(readOnly, ToolSearchPeople)
	assert.Contains(readOnly, ToolListDirectoryPeople)
	assert.Contains(readOnly, ToolGetPersonNotes)
	assert.Contains(readOnly, ToolGetPersonProfile)
	assert.Contains(readOnly, ToolGetPersonRelationship)
	assert.NotContains(readOnly, ToolPromotePerson)
	assert.NotContains(readOnly, ToolUpdatePersonNotes)

	withoutDirectory := toolsByName(t, rawListTools(t, peopleToolOptions(&directoryCapabilityOnlyBackend{}), false))
	assert.Contains(withoutDirectory, ToolSearchPeople)
	assert.NotContains(withoutDirectory, ToolListDirectoryPeople)

	defaultWrites := toolsByName(t, rawListTools(t, ServeOptions{
		Engine: &querytest.MockEngine{}, PeopleBackend: backend,
	}, true))
	assert.Contains(defaultWrites, ToolSearchPeople)
	assert.NotContains(defaultWrites, ToolPromotePerson)
	assert.NotContains(defaultWrites, ToolUpdatePersonNotes)

	writable := toolsByName(t, rawListTools(t, peopleToolOptions(backend), true))
	for _, name := range []string{ToolSearchPeople, ToolListDirectoryPeople, ToolGetPersonNotes, ToolGetPersonProfile, ToolGetPersonRelationship, ToolPromotePerson, ToolUpdatePersonNotes} {
		assert.Contains(writable, name)
	}
	assert.Equal([]string{"cursor", "limit", "query"}, toolPropertyNames(t, writable[ToolSearchPeople]))
	assert.Equal([]string{"address", "cadence", "category", "contact_state", "cursor", "due_within_days", "last_contact_after", "last_contact_before", "limit", "organization", "organization_id", "primary_channel", "query", "sort"}, toolPropertyNames(t, writable[ToolListDirectoryPeople]))
	assert.Equal([]any{"name", "last_contact_desc", "last_contact_asc", "most_overdue", "next_due"}, toolInputProperty(t, writable[ToolListDirectoryPeople], "sort")["enum"])
	assert.Equal([]any{"active", "inactive"}, toolInputProperty(t, writable[ToolListDirectoryPeople], "contact_state")["enum"])
	assert.InDelta(float64(store.DefaultDirectoryPeopleLimit), toolInputProperty(t, writable[ToolListDirectoryPeople], "limit")["default"], 0)
	assert.Equal([]string{"person_id"}, toolPropertyNames(t, writable[ToolGetPersonNotes]))
	assert.Equal([]string{"participant_id", "timezone", "year"}, toolPropertyNames(t, writable[ToolGetPersonRelationship]))
	assert.Equal([]string{"participant_id"}, toolPropertyNames(t, writable[ToolPromotePerson]))
	assert.Equal([]string{"expected_value_id", "mode", "person_id", messages.BodyFormatText}, toolPropertyNames(t, writable[ToolUpdatePersonNotes]))
	assert.Equal(true, toolReadOnlyHint(t, writable[ToolSearchPeople]))
	assert.Equal(true, toolReadOnlyHint(t, writable[ToolListDirectoryPeople]))
	assert.Equal(true, toolReadOnlyHint(t, writable[ToolGetPersonNotes]))
	assert.Equal(true, toolReadOnlyHint(t, writable[ToolGetPersonRelationship]))
	for _, phrase := range []string{"emotional truth", "consent", "authorization"} {
		assert.Contains(writable[ToolGetPersonRelationship]["description"], phrase)
	}
	assert.Equal(false, toolReadOnlyHint(t, writable[ToolPromotePerson]))
	assert.Equal(false, toolReadOnlyHint(t, writable[ToolUpdatePersonNotes]))
}

func toolReadOnlyHint(t *testing.T, tool map[string]any) any {
	t.Helper()
	annotations, ok := tool["annotations"].(map[string]any)
	require.True(t, ok)
	return annotations["readOnlyHint"]
}

func TestMCPGetPersonRelationshipReturnsSummaryAndOptionalCalendar(t *testing.T) {
	assert := assert.New(t)
	contact := query.PersonSummary{
		ID: 7, DisplayLabel: "Test Person", ActivityCount: 4, CurrentRelationshipTemperature: 62,
		PeakRelationshipTemperature: 87, PeakRelationshipYear: 2018,
	}
	calendar := &query.RelationshipCalendarResponse{
		CanonicalID: 7, Year: 2025, Timezone: "America/New_York",
		Days:            []query.RelationshipCalendarDay{{Date: "2025-01-02", Meetings: 1, Total: 4}},
		PeakTemperature: 87, PeakYear: 2018, ScoringTimezone: "UTC",
		ScoreVersion: 1, EffectiveDate: "2026-08-22", CacheRevision: "cache-8", IdentityRevision: 12,
	}
	calendar.Current.Temperature = 62
	backend := &recordingPeopleBackend{contact: &contact, calendar: calendar}

	result := rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{
		"participant_id": 7, "year": 2025, "timezone": "America/New_York",
	})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(int64(7), backend.contactParticipantID)
	assert.Equal(peoplebrowser.CalendarRequest{
		ParticipantID: 7, Year: 2025, Timezone: "America/New_York",
	}, backend.calendarRequest)
	structured := toolStructuredContent(t, result)
	assert.Equal("Test Person", structured["display_label"])
	current, ok := structured["current"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(float64(62), current["temperature"], 0)
	assert.InDelta(float64(87), structured["peak_temperature"], 0)
	assert.Equal("UTC", structured["scoring_timezone"])
	assert.InDelta(float64(12), structured["identity_revision"], 0)
	assert.InDelta(float64(2025), structured["year"], 0)
	assert.Len(structured["days"], 1)
	days, ok := structured["days"].([]any)
	require.True(t, ok)
	day, ok := days[0].(map[string]any)
	require.True(t, ok)
	assert.InDelta(float64(1), day["meetings"], 0)

	backend.calendarRequest = peoplebrowser.CalendarRequest{}
	result = rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{
		"participant_id": 7,
	})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal("UTC", backend.calendarRequest.Timezone)
	assert.NotZero(backend.calendarRequest.Year)
	assert.NotContains(toolStructuredContent(t, result), "days")
}

func TestMCPGetPersonRelationshipDraftOnlyOmitsCalendar(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &recordingPeopleBackend{
		contact: &query.PersonSummary{
			ID: 9, DisplayLabel: "Draft recipient", CacheRevision: "cache-8",
			Cluster: &query.PersonCluster{CanonicalID: 7, MemberIDs: []int64{7, 9}},
		},
		calendarErr: query.ErrRelationshipPersonNotFound,
	}
	result := rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{
		"participant_id": 9,
	})
	require.NotEqual(true, result["isError"], "result: %#v", result)
	structured := toolStructuredContent(t, result)
	assert.Equal("Draft recipient", structured["display_label"])
	assert.InDelta(9, structured["participant_id"], 0)
	assert.InDelta(7, structured["canonical_id"], 0)
	assert.Equal("cache-8", structured["cache_revision"])
	assert.Equal([]any{}, structured["annual"])
	current, ok := structured["current"].(map[string]any)
	require.True(ok)
	assert.InDelta(0, current["temperature"], 0)
	for _, field := range []string{"scoring_timezone", "score_version", "effective_date", "identity_revision"} {
		assert.NotContains(structured, field)
	}
	assert.NotContains(structured, "year")
	assert.NotContains(structured, "timezone")
	assert.NotContains(structured, "days")
	assert.Equal(peoplebrowser.CalendarRequest{}, backend.calendarRequest)

	result = rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{
		"participant_id": 9, "year": 2025, "timezone": "America/New_York",
	})
	require.NotEqual(true, result["isError"], "result: %#v", result)
	structured = toolStructuredContent(t, result)
	assert.InDelta(2025, structured["year"], 0)
	assert.Equal("America/New_York", structured["timezone"])
	assert.NotContains(structured, "days")
	assert.Equal(peoplebrowser.CalendarRequest{}, backend.calendarRequest)
}

func TestMCPGetPersonRelationshipValidationDoesNotCallBackend(t *testing.T) {
	backend := &recordingPeopleBackend{}
	result := rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{
		"participant_id": 0, "year": 2025,
	})
	assert.Equal(t, true, result["isError"])
	assert.Zero(t, backend.contactParticipantID)
	assert.Equal(t, peoplebrowser.CalendarRequest{}, backend.calendarRequest)
}

func TestMCPSearchPeopleForwardsArgumentsAndReturnsStructuredPage(t *testing.T) {
	assert := assert.New(t)
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	backend := &recordingPeopleBackend{searchPage: &peoplebrowser.SearchPage{
		Rows:       []query.PersonSummary{{ID: 11, DisplayLabel: "Test Person", Identifiers: []query.PersonIdentifier{}, SourceCounts: []query.SourceCount{}, FirstAt: now, LastAt: now, CacheRevision: "cache-7"}},
		TotalCount: 31, NextCursor: "people-next", CacheRevision: "cache-7",
	}}
	result := rawCallTool(t, peopleToolOptions(backend), ToolSearchPeople, map[string]any{"query": "test", "limit": 25, "cursor": "people-cursor"})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(peoplebrowser.SearchRequest{Query: "test", Limit: 25, Cursor: "people-cursor"}, backend.searchRequest)
	structured := toolStructuredContent(t, result)
	assert.InDelta(float64(31), structured["total_count"], 0)
	assert.Equal("people-next", structured["next_cursor"])
	assert.Equal("cache-7", structured["cache_revision"])
	rows, ok := structured["rows"].([]any)
	require.True(t, ok)
	require.NotEmpty(t, rows)
	row, ok := rows[0].(map[string]any)
	require.True(t, ok)
	assert.Equal("Test Person", row["display_label"])
	assert.InDelta(float64(0), row["current_relationship_temperature"], 0)
}

func TestMCPSearchPeopleIncludesCuratedOnlyDisplayNameAndProfileID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	displayName := "Curated Alias"
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	backend := &recordingPeopleBackend{
		searchPage: &peoplebrowser.SearchPage{Rows: []query.PersonSummary{}, CacheRevision: "cache-7"},
		profiles: []store.Person{{
			ID: 7, VCardUID: "person-7", DisplayName: &displayName, Revision: 3,
			ParticipantIDs: []int64{11}, CreatedAt: now, UpdatedAt: now,
			CardDAVBindings: []store.CardDAVBinding{{
				Connection: "personal", Book: "Personal", Href: "https://contacts.example.test/book/person.vcf",
				RemoteUID: "urn:uuid:remote-7", MappingStatus: carddavrecord.MappingMapped,
			}},
		}},
		contact: &query.PersonSummary{
			ID: 11, DisplayLabel: "Observed Name", Identifiers: []query.PersonIdentifier{},
			SourceCounts: []query.SourceCount{}, FirstAt: now, LastAt: now,
			CacheRevision: "cache-7",
		},
	}

	result := rawCallTool(t, peopleToolOptions(backend), ToolSearchPeople, map[string]any{
		"query": "curated alias", "limit": 20,
	})

	assert.NotEqual(true, result["isError"], "result: %#v", result)
	structured := toolStructuredContent(t, result)
	rows, ok := structured["rows"].([]any)
	require.True(ok)
	require.Len(rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(ok)
	assert.Equal("Curated Alias", row["display_label"])
	assert.InDelta(float64(11), row["id"], 0)
	assert.InDelta(float64(7), row["person_id"], 0)
	assert.Equal("person-7", row["vcard_uid"])
	bindings, ok := row["carddav_bindings"].([]any)
	require.True(ok)
	require.Len(bindings, 1)
	binding, ok := bindings[0].(map[string]any)
	require.True(ok)
	assert.Equal("urn:uuid:remote-7", binding["remote_uid"])
	profile, ok := row["profile"].(map[string]any)
	require.True(ok)
	assert.InDelta(float64(7), profile["id"], 0)
}

func TestMCPSearchPeoplePrefersActiveParticipantSummary(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	backend := &perIDPeopleBackend{
		recordingPeopleBackend: &recordingPeopleBackend{
			searchPage: &peoplebrowser.SearchPage{Rows: []query.PersonSummary{}},
			profiles: []store.Person{{
				ID: 7, VCardUID: "person-7", DisplayName: new("Zoë Contact"),
				ParticipantIDs: []int64{11, 12},
			}},
		},
		contacts: map[int64]*query.PersonSummary{
			11: {ID: 11, ActivityCount: 0},
			12: {ID: 12, ActivityCount: 3, FirstAt: now, LastAt: now},
		},
	}

	result := rawCallTool(t, peopleToolOptions(backend), ToolSearchPeople, map[string]any{"query": "zoe", "limit": 20})
	require.NotEqual(true, result["isError"], "result: %#v", result)
	rows, ok := toolStructuredContent(t, result)["rows"].([]any)
	require.True(ok)
	require.Len(rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(ok)
	assert.InDelta(12, row["id"], 0)
	assert.InDelta(3, row["activity_count"], 0)
	assert.Equal("2026-08-20T12:30:00Z", row["first_at"])
	assert.Equal("2026-08-20T12:30:00Z", row["last_at"])
}

func TestMCPSearchPeopleKeepsObservedPageWhenProfileQuerySpansContactFields(t *testing.T) {
	assert := assert.New(t)
	displayName := "Alice Example"
	backend := &recordingPeopleBackend{
		searchPage: &peoplebrowser.SearchPage{
			Rows: []query.PersonSummary{{
				ID: 22, DisplayLabel: "Alice Example Team",
				Identifiers: []query.PersonIdentifier{}, SourceCounts: []query.SourceCount{},
			}},
			TotalCount: 1, CacheRevision: "cache-7",
		},
		profiles: []store.Person{{
			ID: 7, VCardUID: "person-7", DisplayName: &displayName, Revision: 3,
			ParticipantIDs: []int64{11},
		}},
		contact: &query.PersonSummary{
			ID: 11, DisplayLabel: "Alice",
			Identifiers:  []query.PersonIdentifier{{DisplayValue: "Example"}},
			SourceCounts: []query.SourceCount{},
		},
	}

	result := rawCallTool(t, peopleToolOptions(backend), ToolSearchPeople, map[string]any{
		"query": "Alice Example", "limit": 20,
	})

	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.NotEmpty(toolStructuredContent(t, result)["next_cursor"])
}

func TestMCPSearchPeopleDraftOnlyProfilePreservesObservedContinuation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &recordingPeopleBackend{
		searchPage: &peoplebrowser.SearchPage{
			Rows: []query.PersonSummary{{
				ID: 22, DisplayLabel: "Active Contact", ActivityCount: 1,
				Identifiers: []query.PersonIdentifier{}, SourceCounts: []query.SourceCount{},
			}},
			TotalCount: 1, CacheRevision: "cache-7",
		},
		profiles: []store.Person{{
			ID: 7, VCardUID: "person-7", DisplayName: new("Draft Contact"), Revision: 1,
			ParticipantIDs: []int64{11},
		}},
		contact: &query.PersonSummary{
			ID: 11, DisplayLabel: "Draft Contact", ActivityCount: 0,
			Identifiers: []query.PersonIdentifier{}, SourceCounts: []query.SourceCount{},
		},
	}
	opts := peopleToolOptions(backend)
	first := rawCallTool(t, opts, ToolSearchPeople, map[string]any{"query": "", "limit": 1})
	require.NotEqual(true, first["isError"], "result: %#v", first)
	firstPage := toolStructuredContent(t, first)
	assert.InDelta(2, firstPage["total_count"], 0)
	rows, ok := firstPage["rows"].([]any)
	require.True(ok)
	require.Len(rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(ok)
	assert.InDelta(11, row["id"], 0)
	cursor, ok := firstPage["next_cursor"].(string)
	require.True(ok)
	require.NotEmpty(cursor)

	second := rawCallTool(t, opts, ToolSearchPeople, map[string]any{"query": "", "limit": 1, "cursor": cursor})
	require.NotEqual(true, second["isError"], "result: %#v", second)
	secondPage := toolStructuredContent(t, second)
	assert.InDelta(2, secondPage["total_count"], 0)
	rows, ok = secondPage["rows"].([]any)
	require.True(ok)
	require.Len(rows, 1)
	row, ok = rows[0].(map[string]any)
	require.True(ok)
	assert.InDelta(22, row["id"], 0)
	assert.Empty(secondPage["next_cursor"])
}

func TestMCPGetPersonNotesReturnsOnlyNotesFields(t *testing.T) {
	assert := assert.New(t)
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	notes, unrelated := "Private context", "must not escape"
	backend := &recordingPeopleBackend{attributes: &peoplebrowser.Attributes{PersonID: 7, Groups: []peoplebrowser.AttributeGroup{
		{Definition: store.AttributeDefinition{UniversalID: store.AttributeUniversalIDNotes, Slug: store.AttributeSlugNotes}, Current: []store.PersonAttributeValue{{ID: 71, PersonID: 7, DefinitionSlug: store.AttributeSlugNotes, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &notes}, Source: store.ProvenanceEnrichment, CreatedAt: now}}},
		{Definition: store.AttributeDefinition{Slug: "private_token"}, Current: []store.PersonAttributeValue{{ID: 99, PersonID: 7, DefinitionSlug: "private_token", Value: store.AttributeValue{Type: store.AttributeValueText, Text: &unrelated}}}},
	}}}
	result := rawCallTool(t, peopleToolOptions(backend), ToolGetPersonNotes, map[string]any{"person_id": 7})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(int64(7), backend.attributesPersonID)
	structured := toolStructuredContent(t, result)
	assert.Equal(map[string]any{"exists": true, "person_id": float64(7), "source": "enrichment", messages.BodyFormatText: notes, "updated_at": "2026-08-20T12:30:00Z", "value_id": float64(71)}, structured)
	assert.NotContains(result, unrelated)
}

func TestMCPPromotePersonReturnsDurableProfile(t *testing.T) {
	assert := assert.New(t)
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	backend := &recordingPeopleBackend{promotedPerson: &store.Person{ID: 7, VCardUID: "person-7", Revision: 1, ParticipantIDs: []int64{11}, CreatedAt: now, UpdatedAt: now}}
	result := rawCallTool(t, peopleToolOptions(backend), ToolPromotePerson, map[string]any{"participant_id": 11})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(int64(11), backend.promoteParticipantID)
	structured := toolStructuredContent(t, result)
	assert.InDelta(float64(7), structured["id"], 0)
	assert.Equal([]any{float64(11)}, structured["participant_ids"])
}

func TestMCPUpdatePersonNotesAppendIsAtomicAndRejectsCAS(t *testing.T) {
	assert := assert.New(t)
	text := "Existing\nFragment"
	backend := &recordingPeopleBackend{
		attributes:  &peoplebrowser.Attributes{PersonID: 7},
		appendWrite: &store.PersonAttributeWrite{Value: &store.PersonAttributeValue{ID: 72, PersonID: 7, DefinitionSlug: store.AttributeSlugNotes, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &text}}},
	}
	result := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: "Fragment"})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(int64(7), backend.attributesPersonID)
	assert.Equal(peoplebrowser.AppendNoteRequest{
		PersonID: 7, Text: "Fragment", Source: store.ProvenanceEnrichment, Actor: "mcp",
	}, backend.appendRequest)
	structured := toolStructuredContent(t, result)
	current, ok := structured["current"].(map[string]any)
	require.True(t, ok)
	assert.InDelta(float64(72), current["id"], 0)
	assert.Nil(structured["superseded"])

	backend.appendRequest = peoplebrowser.AppendNoteRequest{}
	rejected := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: "Fragment", "mode": "append", "expected_value_id": 71})
	assert.Equal(true, rejected["isError"])
	assert.Contains(toolErrorTextFromResult(t, rejected), "expected_value_id is not allowed with append")
	assert.Equal(peoplebrowser.AppendNoteRequest{}, backend.appendRequest)
}

func TestMCPUpdatePersonNotesReplaceRequiresAndForwardsCAS(t *testing.T) {
	assert := assert.New(t)
	oldText, newText := "Old", "New"
	current := store.PersonAttributeValue{ID: 71, PersonID: 7, DefinitionSlug: store.AttributeSlugNotes, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &oldText}}
	backend := &recordingPeopleBackend{
		attributes: &peoplebrowser.Attributes{PersonID: 7, Groups: []peoplebrowser.AttributeGroup{{Definition: store.AttributeDefinition{UniversalID: store.AttributeUniversalIDNotes, Slug: "notes_system"}, Current: []store.PersonAttributeValue{current}}}},
		setWrite:   &store.PersonAttributeWrite{Value: &store.PersonAttributeValue{ID: 72, PersonID: 7, DefinitionSlug: store.AttributeSlugNotes, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &newText}}, Superseded: &current},
	}
	missingCAS := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: newText, "mode": "replace"})
	assert.Equal(true, missingCAS["isError"])
	assert.Contains(toolErrorTextFromResult(t, missingCAS), "expected_value_id is required")

	result := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: newText, "mode": "replace", "expected_value_id": 71})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	require.NotNil(t, backend.setRequest.ExpectedValueID)
	assert.Equal(int64(71), *backend.setRequest.ExpectedValueID)
	assert.Equal(int64(7), backend.setRequest.PersonID)
	assert.Equal("notes_system", backend.setRequest.Slug)
	assert.Equal(store.AttributeValueText, backend.setRequest.Value.Type)
	assert.Equal(newText, *backend.setRequest.Value.Text)
	assert.Equal(store.ProvenanceEnrichment, backend.setRequest.Source)
	assert.Equal("mcp", backend.setRequest.Actor)
}

func TestMCPUpdatePersonNotesReplaceCreationRejectsCAS(t *testing.T) {
	assert := assert.New(t)
	newText := "First note"
	backend := &recordingPeopleBackend{attributes: &peoplebrowser.Attributes{PersonID: 7, Groups: []peoplebrowser.AttributeGroup{{Definition: store.AttributeDefinition{UniversalID: store.AttributeUniversalIDNotes, Slug: "notes_system"}}}}, setWrite: &store.PersonAttributeWrite{Value: &store.PersonAttributeValue{ID: 72, PersonID: 7, DefinitionSlug: "notes_system", Value: store.AttributeValue{Type: store.AttributeValueText, Text: &newText}}}}
	rejected := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: newText, "mode": "replace", "expected_value_id": 71})
	assert.Equal(true, rejected["isError"])
	assert.Contains(toolErrorTextFromResult(t, rejected), "expected_value_id must be omitted")

	result := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, map[string]any{"person_id": 7, messages.BodyFormatText: newText, "mode": "replace"})
	assert.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Nil(backend.setRequest.ExpectedValueID)
}

func TestMCPUpdatePersonNotesRequiresExplicitPromotion(t *testing.T) {
	for _, test := range []struct {
		name, mode string
		backend    *recordingPeopleBackend
	}{
		{name: "append", mode: "append", backend: &recordingPeopleBackend{attributesErr: codedPeopleError{code: "person_profile_not_found"}}},
		{name: "replace", mode: "replace", backend: &recordingPeopleBackend{attributesErr: codedPeopleError{code: "person_profile_not_found"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			result := rawCallTool(t, peopleToolOptions(test.backend), ToolUpdatePersonNotes, map[string]any{"person_id": 11, messages.BodyFormatText: "Note", "mode": test.mode})
			assert.Equal(true, result["isError"])
			message := toolErrorTextFromResult(t, result)
			assert.Contains(message, "promote_person")
			assert.Contains(message, "participant_id")
			assert.Zero(test.backend.promoteParticipantID)
			assert.Equal(peoplebrowser.AppendNoteRequest{}, test.backend.appendRequest)
		})
	}
}

func TestMCPPersonNotesValidationDoesNotCallBackend(t *testing.T) {
	backend := &recordingPeopleBackend{}
	for _, args := range []map[string]any{{"person_id": 7, messages.BodyFormatText: "   "}, {"person_id": 7, messages.BodyFormatText: "Note", "mode": "overwrite"}, {"person_id": 0, messages.BodyFormatText: "Note"}} {
		result := rawCallTool(t, peopleToolOptions(backend), ToolUpdatePersonNotes, args)
		assert.Equal(t, true, result["isError"])
	}
	assert.Equal(t, peoplebrowser.AppendNoteRequest{}, backend.appendRequest)
	assert.Equal(t, peoplebrowser.SetAttributeRequest{}, backend.setRequest)
}

func TestMCPPersonNotesStdioRetainsTrustedWrites(t *testing.T) {
	backend := &recordingPeopleBackend{promotedPerson: &store.Person{ID: 7, VCardUID: "person-7", ParticipantIDs: []int64{11}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}}
	peer := newTask5RawStdioPeer(t, peopleToolOptions(backend))
	response := peer.call(t, task3ToolCallBody(1, ToolPromotePerson, `{"participant_id":11}`))
	require.Nil(t, response.Error)
	assert.NotEqual(t, true, response.Result["isError"], "result: %#v", response.Result)
	assert.Equal(t, int64(11), backend.promoteParticipantID)
}

type summaryReaderPeopleBackend struct {
	*perIDPeopleBackend

	summaryCalls int
	contactCalls int
}

func (b *summaryReaderPeopleBackend) GetContact(ctx context.Context, participantID int64) (*query.PersonSummary, error) {
	b.contactCalls++
	return b.perIDPeopleBackend.GetContact(ctx, participantID)
}

func (b *summaryReaderPeopleBackend) GetContactSummary(_ context.Context, participantID int64) (*query.PersonSummary, error) {
	b.summaryCalls++
	return b.contacts[participantID], nil
}

func TestMCPSearchPeopleUsesSummaryWithoutSenderCeilings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	now := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	contact := &query.PersonSummary{
		SenderCeilingReadout: store.SenderCeiling("contact"),
		ID:                   11,
		DisplayLabel:         "Alice Example",
		Identifiers:          []query.PersonIdentifier{{Type: "email", Value: "alice@example.test"}},
		ActivityCount:        3,
		SourceCounts:         []query.SourceCount{},
		CacheRevision:        "cache-1",
	}
	base := &perIDPeopleBackend{
		recordingPeopleBackend: &recordingPeopleBackend{
			profiles: []store.Person{{
				ID: 7, VCardUID: "person-7", DisplayName: new("Alice Example"), Revision: 1,
				ParticipantIDs: []int64{11}, CreatedAt: now, UpdatedAt: now,
			}},
			searchPage: &peoplebrowser.SearchPage{Rows: []query.PersonSummary{}, TotalCount: 0, CacheRevision: "cache-1"},
		},
		contacts: map[int64]*query.PersonSummary{11: contact},
	}
	backend := &summaryReaderPeopleBackend{perIDPeopleBackend: base}

	tools := toolsByName(t, rawListTools(t, peopleToolOptions(backend), false))
	outputSchema, ok := tools[ToolSearchPeople]["outputSchema"].(map[string]any)
	require.True(ok)
	props, ok := outputSchema["properties"].(map[string]any)
	require.True(ok)
	rowsSchema, ok := props["rows"].(map[string]any)
	require.True(ok)
	rowItems, ok := rowsSchema["items"].(map[string]any)
	require.True(ok)
	rowProps, ok := rowItems["properties"].(map[string]any)
	require.True(ok)
	assert.NotContains(rowProps, "sender_class_ceiling")
	assert.NotContains(rowProps, "sender_class_ceiling_basis")

	result := rawCallTool(t, peopleToolOptions(backend), ToolSearchPeople, map[string]any{"query": "Alice"})
	require.NotEqual(true, result["isError"], "result: %#v", result)
	assert.Equal(1, backend.summaryCalls)
	assert.Zero(backend.contactCalls)
	structured := toolStructuredContent(t, result)
	rows, ok := structured["rows"].([]any)
	require.True(ok)
	require.Len(rows, 1)
	row, ok := rows[0].(map[string]any)
	require.True(ok)
	assert.NotContains(row, "sender_class_ceiling")
	assert.NotContains(row, "sender_class_ceiling_basis")

	// Even when a backend does not implement ContactSummaryReader and returns
	// ceilings on GetContact, search_people omits them from rows.
	legacyResult := rawCallTool(t, peopleToolOptions(base), ToolSearchPeople, map[string]any{"query": "Alice"})
	require.NotEqual(true, legacyResult["isError"], "result: %#v", legacyResult)
	legacyRows, ok := toolStructuredContent(t, legacyResult)["rows"].([]any)
	require.True(ok)
	require.Len(legacyRows, 1)
	legacyRow, ok := legacyRows[0].(map[string]any)
	require.True(ok)
	assert.NotContains(legacyRow, "sender_class_ceiling")
	assert.NotContains(legacyRow, "sender_class_ceiling_basis")

	// Explicit relationship reads continue to call GetContact and preserve ceilings.
	base.contact = contact
	base.calendar = &query.RelationshipCalendarResponse{CanonicalID: 11}
	relResult := rawCallTool(t, peopleToolOptions(backend), ToolGetPersonRelationship, map[string]any{"participant_id": 11})
	require.NotEqual(true, relResult["isError"], "result: %#v", relResult)
	assert.Equal(1, backend.contactCalls)
	rel := toolStructuredContent(t, relResult)
	assert.Equal("contact", rel["sender_class_ceiling"])
	assert.Equal("curated_person", rel["sender_class_ceiling_basis"])
}
