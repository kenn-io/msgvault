package tui

import (
	"context"
	"errors"
	"fmt"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

type fakePeopleBackend struct {
	peoplebrowser.Backend

	searchRequests     []peoplebrowser.SearchRequest
	searchPages        []*peoplebrowser.SearchPage
	searchErrs         []error
	completionRequests []peoplebrowser.CompletionRequest
	completionPages    []*peoplebrowser.CompletionPage
	completionErrs     []error
	contactRequests    []int64
	contactErrs        []error
	contacts           map[int64]*query.PersonSummary
}

func (b *fakePeopleBackend) Search(
	_ context.Context, request peoplebrowser.SearchRequest,
) (*peoplebrowser.SearchPage, error) {
	b.searchRequests = append(b.searchRequests, request)
	if len(b.searchErrs) > 0 {
		err := b.searchErrs[0]
		b.searchErrs = b.searchErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if len(b.searchPages) == 0 {
		return &peoplebrowser.SearchPage{}, nil
	}
	page := b.searchPages[0]
	b.searchPages = b.searchPages[1:]
	return page, nil
}

func (b *fakePeopleBackend) GetContact(
	_ context.Context, participantID int64,
) (*query.PersonSummary, error) {
	b.contactRequests = append(b.contactRequests, participantID)
	if len(b.contactErrs) > 0 {
		err := b.contactErrs[0]
		b.contactErrs = b.contactErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	contact := b.contacts[participantID]
	if contact == nil {
		return nil, fmt.Errorf("contact %d not found", participantID)
	}
	copied := *contact
	return &copied, nil
}

func TestPeopleContactNotFoundReturnsToRefreshedDirectoryAndRejectsStaleResults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	contact := tuitest.Person(2, "Merged Person")
	replacement := tuitest.Person(3, "Replacement Person")
	backend := &fakePeopleBackend{
		contacts:    map[int64]*query.PersonSummary{2: &contact},
		contactErrs: []error{peoplebrowser.ErrContactNotFound},
		searchPages: []*peoplebrowser.SearchPage{{Rows: []query.PersonSummary{replacement}, TotalCount: 1}},
	}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 7
	model.peopleState.requestID = 10
	model.peopleState.level = peopleLevelContact
	model.peopleState.tab = peopleTabOverview
	model.peopleState.participantID = contact.ID
	model.peopleState.contact = &contact
	model.peopleState.err = errors.New("refresh requested after stale contact data")
	model.peopleState.directory.SearchQuery = "merged"
	model.peopleState.breadcrumbs = []peopleNavSnapshot{{level: peopleLevelDirectory}}

	model, refresh := sendKey(t, model, key('r'))
	missing := tuitest.CommandMessage[peopleContactLoadedMsg](t, refresh)
	missingRequestID := missing.requestID
	updated, directory := model.Update(missing)
	model = asModel(t, updated)

	assert.Equal(peopleLevelDirectory, model.peopleState.level)
	assert.Nil(model.peopleState.contact)
	assert.Zero(model.peopleState.participantID)
	assert.Empty(model.peopleState.breadcrumbs)
	assert.Equal("merged", model.peopleState.directory.SearchQuery)
	require.NotNil(directory)
	assert.Contains(model.peopleState.directory.Notice, "no longer available")

	model = sendMsg(t, model, peopleDirectoryLoadedMsg{
		page:      &peoplebrowser.SearchPage{Rows: []query.PersonSummary{contact}},
		requestID: missingRequestID, presentationGeneration: 7,
	})
	assert.Empty(model.peopleState.directory.Rows, "the old request cannot repopulate the recovered directory")

	model = sendMsg(t, model, peopleLoadedMessage(t, directory))
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal(replacement.ID, model.peopleState.directory.Rows[0].ID)
	assert.Contains(tuitest.StripANSI(model.renderPeopleView()), "no longer available")
	assert.Equal([]int64{contact.ID}, backend.contactRequests, "the missing contact is not reloaded in a loop")
}

func TestPeopleContactRetryKeepsCurrentWorkspace(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	contact := tuitest.Person(2, "Retried Person")
	backend := &fakePeopleBackend{contacts: map[int64]*query.PersonSummary{2: &contact}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.level = peopleLevelContact
	model.peopleState.participantID = 2
	model.peopleState.err = errors.New("temporary failure")
	model.peopleState.breadcrumbs = []peopleNavSnapshot{{
		level: peopleLevelDirectory, cursor: 3, scrollOffset: 2,
	}}

	model, cmd := sendKey(t, model, key('r'))

	assert.Equal(peopleLevelContact, model.peopleState.level)
	require.Len(model.peopleState.breadcrumbs, 1)
	require.NotNil(cmd)
	var loaded peopleContactLoadedMsg
	for _, msg := range tuitest.RunBatch(t, cmd) {
		if candidate, ok := msg.(peopleContactLoadedMsg); ok {
			loaded = candidate
		}
	}
	assert.Equal(int64(2), loaded.participantID)
	assert.Equal([]int64{2}, backend.contactRequests)
}

func peopleModel(backend peoplebrowser.Backend) Model {
	model := New(newMockEngine(MockConfig{}), Options{PeopleBackend: backend})
	model.width = 100
	model.height = 24
	model.pageSize = 19
	model.loading = false
	return model
}

func peopleLoadedMessage(t *testing.T, cmd tea.Cmd) peopleDirectoryLoadedMsg {
	t.Helper()
	for _, msg := range tuitest.RunBatch(t, cmd) {
		if loaded, ok := msg.(peopleDirectoryLoadedMsg); ok {
			return loaded
		}
	}
	require.FailNow(t, "People directory command did not return a load message")
	return peopleDirectoryLoadedMsg{}
}

func leaveAndReenterPeople(t *testing.T, model Model) (Model, tea.Cmd) {
	t.Helper()
	updated, _, handled := model.handleGlobalKeys(key('m'))
	require.True(t, handled)
	model = updated
	require.Equal(t, modeEmail, model.mode)

	// Meetings immediately precedes People in the mode cycle. The leave and
	// re-entry paths are the behavior under test; intermediate modes are not.
	model.mode = modeMeetings
	updated, cmd, handled := model.handleGlobalKeys(key('m'))
	require.True(t, handled)
	model = updated
	require.Equal(t, modePeople, model.mode)
	return model, cmd
}

func TestNextModeIncludesPeople(t *testing.T) {
	assert := assert.New(t)
	assert.Equal(modeTimeline, nextMode(modePeople, true, true, true))
	assert.Equal(modeTimeline, nextMode(modeMeetings, false, false, true))
	assert.Equal(modePeople, nextMode(modeMeetings, false, true, true))
	assert.Equal(modeEmail, nextMode(modeTimeline, true, true, true))
	assert.Equal(modeTexts, nextMode(modeEmail, true, true, false))
	assert.Equal(modeMeetings, nextMode(modeTexts, true, true, false))
	assert.Equal(modePeople, nextMode(modeMeetings, true, true, false))
	assert.Equal(modeEmail, nextMode(modePeople, true, true, false))
	assert.Equal(modeMeetings, nextMode(modeEmail, false, true, false))
	assert.Equal(modePeople, nextMode(modeMeetings, false, true, false))
	assert.Equal(modeEmail, nextMode(modeMeetings, false, false, false))
}

func TestEnteringPeopleLoadsFirstDirectoryPage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows:       []query.PersonSummary{tuitest.Person(1, "Test Person")},
		TotalCount: 1, CacheRevision: "cache-1",
	}}}
	model := peopleModel(backend)
	model.mode = modeMeetings

	updated, cmd, handled := model.handleGlobalKeys(key('m'))

	require.True(handled)
	assert.Equal(modePeople, updated.mode)
	loaded := peopleLoadedMessage(t, cmd)
	require.Len(backend.searchRequests, 1)
	assert.Equal(peoplebrowser.SearchRequest{Limit: peoplePageSize}, backend.searchRequests[0])
	assert.Equal(updated.presentationGeneration, loaded.presentationGeneration)
	assert.Equal(updated.peopleState.requestID, loaded.requestID)

	updated = sendMsg(t, updated, loaded)
	require.Len(updated.peopleState.directory.Rows, 1)
	assert.Equal("Test Person", updated.peopleState.directory.Rows[0].DisplayLabel)
	assert.True(updated.peopleState.directory.Initialized)
	assert.False(updated.loading)
}

func TestPeopleSearchDebounceRejectsStaleResponses(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows:       []query.PersonSummary{tuitest.Person(2, "Matching Person")},
		TotalCount: 1, CacheRevision: "cache-2",
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Original Person")}
	model.peopleState.requestID = 4
	model.presentationGeneration = 9

	model, _ = sendKey(t, model, key('/'))
	assert.True(model.peopleState.directory.SearchActive)
	assert.True(model.peopleState.directory.SearchInput.Focused())

	model, _ = sendKey(t, model, key('m'))
	requestID := model.peopleState.requestID
	debounceID := model.peopleState.directory.SearchDebounceID
	assert.Greater(requestID, uint64(4))

	model = sendMsg(t, model, peopleDirectoryLoadedMsg{
		page:      &peoplebrowser.SearchPage{Rows: []query.PersonSummary{tuitest.Person(3, "Stale Request")}},
		requestID: requestID - 1, presentationGeneration: model.presentationGeneration,
	})
	model = sendMsg(t, model, peopleDirectoryLoadedMsg{
		page:      &peoplebrowser.SearchPage{Rows: []query.PersonSummary{tuitest.Person(4, "Stale Presentation")}},
		requestID: requestID, presentationGeneration: model.presentationGeneration - 1,
	})
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Original Person", model.peopleState.directory.Rows[0].DisplayLabel)

	updatedModel, cmd := model.Update(peopleSearchDebounceMsg{
		query: "m", debounceID: debounceID, requestID: requestID,
		presentationGeneration: model.presentationGeneration,
	})
	model = asModel(t, updatedModel)
	loaded := peopleLoadedMessage(t, cmd)
	assert.Equal("m", backend.searchRequests[0].Query)
	assert.Equal(requestID, loaded.requestID)

	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Matching Person", model.peopleState.directory.Rows[0].DisplayLabel)
	assert.Equal("m", model.peopleState.directory.SearchQuery)
}

func TestPeopleSearchEscapeRestartsCommittedQueryAfterDebounceLoad(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: []query.PersonSummary{tuitest.Person(2, "Restored Result")},
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.SearchQuery = "committed"
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Committed Result")}

	model, _ = sendKey(t, model, key('/'))
	model, _ = sendKey(t, model, key('x'))
	updated, previewLoad := model.Update(peopleSearchDebounceMsg{
		query:                  "committedx",
		debounceID:             model.peopleState.directory.SearchDebounceID,
		requestID:              model.peopleState.requestID,
		presentationGeneration: model.presentationGeneration,
	})
	model = asModel(t, updated)
	require.NotNil(previewLoad)
	assert.Empty(model.peopleState.directory.Rows)

	model, replacement := sendKey(t, model, keyEsc())
	assert.False(model.peopleState.directory.SearchActive)
	assert.Equal("committed", model.peopleState.directory.SearchQuery)
	assert.Equal("committed", model.peopleState.directory.SearchInput.Value())
	loaded := peopleLoadedMessage(t, replacement)
	require.Len(backend.searchRequests, 1)
	assert.Equal("committed", backend.searchRequests[0].Query)

	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Restored Result", model.peopleState.directory.Rows[0].DisplayLabel)
	assert.True(model.peopleState.directory.Initialized)
}

func TestPeopleSearchEscapeRestartsActiveDebounceLoadForSameQuery(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: []query.PersonSummary{tuitest.Person(2, "Restored Result")},
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.SearchQuery = "committed"
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Committed Result")}

	model, _ = sendKey(t, model, key('/'))
	model, _ = sendKey(t, model, key(' '))
	updated, previewLoad := model.Update(peopleSearchDebounceMsg{
		query:                  "committed",
		debounceID:             model.peopleState.directory.SearchDebounceID,
		requestID:              model.peopleState.requestID,
		presentationGeneration: model.presentationGeneration,
	})
	model = asModel(t, updated)
	require.NotNil(previewLoad)
	assert.Empty(model.peopleState.directory.Rows)

	model, replacement := sendKey(t, model, keyEsc())
	loaded := peopleLoadedMessage(t, replacement)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Restored Result", model.peopleState.directory.Rows[0].DisplayLabel)
}

func TestPeopleSearchEscapeRestartsFreshLoadInvalidatedBeforeDebounce(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: []query.PersonSummary{tuitest.Person(2, "Restored Result")},
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.SearchQuery = "committed"
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Committed Result")}
	model.peopleState.err = errors.New("refresh required")

	model, initialFreshLoad := sendKey(t, model, key('r'))
	require.NotNil(initialFreshLoad)
	assert.False(model.peopleState.directory.Initialized)
	assert.Empty(model.peopleState.directory.Rows)
	model, _ = sendKey(t, model, key('/'))
	model, _ = sendKey(t, model, key('x'))
	assert.False(model.peopleState.directory.Loading)
	assert.Equal("committed", model.peopleState.directory.SearchQuery)

	model, replacement := sendKey(t, model, keyEsc())
	loaded := peopleLoadedMessage(t, replacement)
	require.Len(backend.searchRequests, 1)
	assert.Equal("committed", backend.searchRequests[0].Query)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Restored Result", model.peopleState.directory.Rows[0].DisplayLabel)
	assert.True(model.peopleState.directory.Initialized)
}

func TestPeopleSearchFocusCancelPreservesPaginatedDirectory(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	for id := int64(1); id <= 10; id++ {
		model.peopleState.directory.Rows = append(model.peopleState.directory.Rows, tuitest.Person(id, fmt.Sprintf("Person %d", id)))
	}
	model.peopleState.cursor = 4
	model.peopleState.scrollOffset = 2
	model.peopleState.directory.NextCursor = "next-page"

	model, pagination := sendKey(t, model, keyDown())
	require.NotNil(pagination)
	assert.True(model.peopleState.directory.LoadingMore)
	model, _ = sendKey(t, model, key('/'))
	model, cancel := sendKey(t, model, keyEsc())

	assert.Nil(cancel)
	require.Len(model.peopleState.directory.Rows, 10)
	assert.Equal("Person 1", model.peopleState.directory.Rows[0].DisplayLabel)
	assert.Equal(5, model.peopleState.cursor)
	assert.Equal(2, model.peopleState.scrollOffset)
	assert.Equal("next-page", model.peopleState.directory.NextCursor)
	assert.True(model.peopleState.directory.Initialized)
	assert.False(model.peopleState.directory.Loading)
	assert.False(model.peopleState.directory.LoadingMore)

	model, _ = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	_, resumed := sendKey(t, model, keyDown())
	assert.NotNil(resumed)
}

func TestPeopleContactBackRestoresDirectoryPosition(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	second := tuitest.Person(2, "Second Person")
	backend := &fakePeopleBackend{contacts: map[int64]*query.PersonSummary{2: &second}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{
		tuitest.Person(1, "First Person"), second, tuitest.Person(3, "Third Person"),
	}
	model.peopleState.cursor = 1
	model.peopleState.scrollOffset = 1

	model, cmd := sendKey(t, model, keyEnter())
	assert.Equal(peopleLevelContact, model.peopleState.level)
	assert.Equal(int64(2), model.peopleState.participantID)
	require.Len(model.peopleState.breadcrumbs, 1)

	loaded := cmd()
	contactLoaded, ok := loaded.(peopleContactLoadedMsg)
	require.True(ok)
	assert.Equal(model.peopleState.requestID, contactLoaded.requestID)
	assert.Equal(model.presentationGeneration, contactLoaded.presentationGeneration)
	assert.Equal(int64(2), contactLoaded.participantID)
	model = sendMsg(t, model, contactLoaded)
	require.NotNil(model.peopleState.contact)
	assert.Equal("Second Person", model.peopleState.contact.DisplayLabel)

	model, _ = sendKey(t, model, keyEsc())
	assert.Equal(peopleLevelDirectory, model.peopleState.level)
	assert.Equal(1, model.peopleState.cursor)
	assert.Equal(1, model.peopleState.scrollOffset)
	assert.Empty(model.peopleState.breadcrumbs)
	assert.Nil(model.peopleState.contact)
}

func TestReenteringPeopleReloadsAbandonedContactRequest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	contact := tuitest.Person(2, "Reloaded Person")
	backend := &fakePeopleBackend{contacts: map[int64]*query.PersonSummary{2: &contact}}
	model := peopleModel(backend)
	model.mode = modeMeetings
	model.peopleState.level = peopleLevelContact
	model.peopleState.directory.Initialized = true
	model.peopleState.participantID = 2
	model.peopleState.contact = nil
	model.peopleState.requestID = 5

	updated, cmd, handled := model.handleGlobalKeys(key('m'))

	require.True(handled)
	assert.Equal(modePeople, updated.mode)
	require.NotNil(cmd)
	var loaded peopleContactLoadedMsg
	found := false
	for _, msg := range tuitest.RunBatch(t, cmd) {
		if candidate, ok := msg.(peopleContactLoadedMsg); ok {
			loaded = candidate
			found = true
		}
	}
	require.True(found)
	assert.Equal(uint64(6), loaded.requestID)
	assert.Equal(updated.presentationGeneration, loaded.presentationGeneration)
	assert.Equal(int64(2), loaded.participantID)
}

func TestPeopleDirectoryRefreshReentryRestartsAbandonedLoad(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: []query.PersonSummary{tuitest.Person(2, "Refreshed Person")},
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Cached Person")}
	model.peopleState.err = errors.New("refresh required")

	model, abandoned := sendKey(t, model, key('r'))
	require.NotNil(abandoned)
	assert.Empty(model.peopleState.directory.Rows)

	model, reloaded := leaveAndReenterPeople(t, model)
	loaded := peopleLoadedMessage(t, reloaded)
	require.Len(backend.searchRequests, 1)
	assert.Empty(backend.searchRequests[0].Cursor)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Refreshed Person", model.peopleState.directory.Rows[0].DisplayLabel)
}

func TestPeopleSearchDebounceLoadReentryRestartsAbandonedLoad(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: []query.PersonSummary{tuitest.Person(2, "Search Result")},
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Cached Person")}

	model, _ = sendKey(t, model, key('/'))
	model, _ = sendKey(t, model, key('n'))
	updated, abandoned := model.Update(peopleSearchDebounceMsg{
		query:                  "n",
		debounceID:             model.peopleState.directory.SearchDebounceID,
		requestID:              model.peopleState.requestID,
		presentationGeneration: model.presentationGeneration,
	})
	model = asModel(t, updated)
	require.NotNil(abandoned)
	assert.Empty(model.peopleState.directory.Rows)
	model, _ = sendKey(t, model, keyEsc())

	model, reloaded := leaveAndReenterPeople(t, model)
	loaded := peopleLoadedMessage(t, reloaded)
	require.Len(backend.searchRequests, 1)
	assert.Empty(backend.searchRequests[0].Query)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Search Result", model.peopleState.directory.Rows[0].DisplayLabel)
}

func TestPeopleContactTabsCycleBothDirections(t *testing.T) {
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.peopleState.level = peopleLevelContact
	model.peopleState.contact = new(query.PersonSummary)

	want := []peopleTab{
		peopleTabAttributes,
		peopleTabInboxes,
		peopleTabMeetings,
		peopleTabFiles,
		peopleTabActivity,
		peopleTabOverview,
	}
	for _, tab := range want {
		model, _ = sendKey(t, model, keyTab())
		assert.Equal(t, tab, model.peopleState.tab)
	}

	model, _ = sendKey(t, model, keyShiftTab())
	assert.Equal(t, peopleTabActivity, model.peopleState.tab)
}

func TestPeoplePaginationLoadsWithinLastFiveRows(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	secondPage := []query.PersonSummary{tuitest.Person(11, "Next Page")}
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{{
		Rows: secondPage, TotalCount: 11, CacheRevision: "cache-1",
	}}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	for id := int64(1); id <= 10; id++ {
		model.peopleState.directory.Rows = append(model.peopleState.directory.Rows, tuitest.Person(id, fmt.Sprintf("Person %d", id)))
	}
	model.peopleState.cursor = 4
	model.peopleState.directory.NextCursor = "next-page"
	model.peopleState.directory.CacheRevision = "cache-1"
	model.peopleState.requestID = 6

	model, cmd := sendKey(t, model, keyDown())

	assert.Equal(5, model.peopleState.cursor)
	require.NotNil(cmd)
	loaded := cmd()
	page, ok := loaded.(peopleDirectoryLoadedMsg)
	require.True(ok)
	assert.True(page.append)
	require.Len(backend.searchRequests, 1)
	assert.Equal("next-page", backend.searchRequests[0].Cursor)

	model = sendMsg(t, model, page)
	require.Len(model.peopleState.directory.Rows, 11)
	assert.Equal("Next Page", model.peopleState.directory.Rows[10].DisplayLabel)
}

func TestPeoplePaginationModeReentrySettlesAbandonedLoad(t *testing.T) {
	assert := assert.New(t)
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	for id := int64(1); id <= 10; id++ {
		model.peopleState.directory.Rows = append(model.peopleState.directory.Rows, tuitest.Person(id, fmt.Sprintf("Person %d", id)))
	}
	model.peopleState.cursor = 4
	model.peopleState.directory.NextCursor = "next-page"

	model, abandoned := sendKey(t, model, keyDown())
	require.NotNil(t, abandoned)
	assert.True(model.peopleState.directory.LoadingMore)

	model, reloaded := leaveAndReenterPeople(t, model)
	assert.Nil(reloaded)
	model, _ = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	_, resumed := sendKey(t, model, keyDown())
	assert.NotNil(resumed)
}

func TestPeopleSearchCancellationSettlesAbandonedPagination(t *testing.T) {
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	for id := int64(1); id <= 10; id++ {
		model.peopleState.directory.Rows = append(model.peopleState.directory.Rows, tuitest.Person(id, fmt.Sprintf("Person %d", id)))
	}
	model.peopleState.cursor = 4
	model.peopleState.directory.NextCursor = "next-page"

	model, abandoned := sendKey(t, model, keyDown())
	require.NotNil(t, abandoned)
	model, _ = sendKey(t, model, key('/'))
	model, _ = sendKey(t, model, key('x'))
	model, _ = sendKey(t, model, keyEsc())
	model, _ = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	_, resumed := sendKey(t, model, keyDown())
	assert.NotNil(t, resumed)
}

func TestPeopleOpenContactSettlesAbandonedPagination(t *testing.T) {
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	for id := int64(1); id <= 10; id++ {
		model.peopleState.directory.Rows = append(model.peopleState.directory.Rows, tuitest.Person(id, fmt.Sprintf("Person %d", id)))
	}
	model.peopleState.cursor = 4
	model.peopleState.directory.NextCursor = "next-page"

	model, abandoned := sendKey(t, model, keyDown())
	require.NotNil(t, abandoned)
	model, contactLoad := sendKey(t, model, keyEnter())
	require.NotNil(t, contactLoad)
	model, _ = sendKey(t, model, keyEsc())
	model, _ = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	_, resumed := sendKey(t, model, keyDown())
	assert.NotNil(t, resumed)
}

type peopleRevisionError struct{ code string }

func (e peopleRevisionError) Error() string        { return e.code }
func (e peopleRevisionError) APIErrorCode() string { return e.code }

func TestPeoplePaginationRestartsOnceAfterCacheDrift(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	restartPage := &peoplebrowser.SearchPage{
		Rows:       []query.PersonSummary{tuitest.Person(9, "Restarted Person")},
		TotalCount: 1, CacheRevision: "cache-2",
	}
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{restartPage}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 4
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{tuitest.Person(1, "Old Page")}
	model.peopleState.cursor = 1
	model.peopleState.scrollOffset = 1
	model.peopleState.directory.CacheRevision = "cache-1"
	model.peopleState.requestID = 7

	updated, cmd := model.Update(peopleDirectoryLoadedMsg{
		err: peopleRevisionError{code: "archive_revision_changed"}, append: true,
		requestID: 7, presentationGeneration: 4,
	})
	model = asModel(t, updated)
	assert.Empty(model.peopleState.directory.Rows)
	assert.Zero(model.peopleState.cursor)
	assert.Zero(model.peopleState.scrollOffset)
	assert.True(model.peopleState.directory.PaginationRestarted)
	require.NoError(model.peopleState.err)

	restarted := cmd()
	loaded, ok := restarted.(peopleDirectoryLoadedMsg)
	require.True(ok)
	require.Len(backend.searchRequests, 1)
	assert.Empty(backend.searchRequests[0].Cursor)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Restarted Person", model.peopleState.directory.Rows[0].DisplayLabel)

	updated, cmd = model.Update(peopleDirectoryLoadedMsg{
		err: peopleRevisionError{code: "search_revision_changed"}, append: true,
		requestID:              model.peopleState.requestID,
		presentationGeneration: model.presentationGeneration,
	})
	model = asModel(t, updated)
	assert.Nil(cmd)
	require.Error(model.peopleState.err)
	require.ErrorIs(model.peopleState.err, errPeopleDirectoryChanged)
	assert.Contains(model.peopleState.err.Error(), "retry")
}

func TestPeopleSecondPaginationDriftPausesUntilExplicitRetry(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	reloadPage := &peoplebrowser.SearchPage{
		Rows: []query.PersonSummary{tuitest.Person(3, "Reloaded Person")},
	}
	backend := &fakePeopleBackend{searchPages: []*peoplebrowser.SearchPage{reloadPage}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 5
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.Rows = []query.PersonSummary{
		tuitest.Person(1, "Partial Person"), tuitest.Person(2, "Second Person"),
	}
	model.peopleState.directory.NextCursor = "stale-page"
	model.peopleState.directory.CacheRevision = "cache-2"
	model.peopleState.directory.PaginationRestarted = true
	model.peopleState.directory.Loading = true
	model.peopleState.directory.LoadingMore = true
	model.peopleState.requestID = 9

	model = sendMsg(t, model, peopleDirectoryLoadedMsg{
		err: peopleRevisionError{code: "search_revision_changed"}, append: true,
		requestID: 9, presentationGeneration: 5,
	})
	require.Error(model.peopleState.err)
	view := tuitest.StripANSI(model.renderView())
	assert.Contains(view, "Partial Person")
	assert.Contains(view, "people directory changed")
	assert.Contains(view, "r retry")

	model, automatic := sendKey(t, model, keyDown())
	assert.Nil(automatic)
	assert.Empty(backend.searchRequests)

	model, retry := sendKey(t, model, key('r'))
	loaded := peopleLoadedMessage(t, retry)
	require.Len(backend.searchRequests, 1)
	assert.Empty(backend.searchRequests[0].Cursor)
	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Rows, 1)
	assert.Equal("Reloaded Person", model.peopleState.directory.Rows[0].DisplayLabel)
	require.NoError(model.peopleState.err)
}
