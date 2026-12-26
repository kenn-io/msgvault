package tui

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func (b *fakePeopleBackend) Complete(
	_ context.Context, request peoplebrowser.CompletionRequest,
) (*peoplebrowser.CompletionPage, error) {
	b.completionRequests = append(b.completionRequests, request)
	if len(b.completionErrs) > 0 {
		err := b.completionErrs[0]
		b.completionErrs = b.completionErrs[1:]
		if err != nil {
			return nil, err
		}
	}
	if len(b.completionPages) == 0 {
		return &peoplebrowser.CompletionPage{}, nil
	}
	page := b.completionPages[0]
	b.completionPages = b.completionPages[1:]
	return page, nil
}

func completionRow(id int64, label string, kind query.PeopleCompletionKind, value, source string) peoplebrowser.CompletionRow {
	return peoplebrowser.CompletionRow{
		ParticipantID: id, DisplayLabel: label, Kind: kind, Value: value, Source: source,
	}
}

func TestPeopleSearchDebounceLoadsBoundedTypedCompletions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	backend := &fakePeopleBackend{
		searchPages: []*peoplebrowser.SearchPage{{Rows: []query.PersonSummary{tuitest.Person(7, "Alice")}}},
		completionPages: []*peoplebrowser.CompletionPage{{
			Rows: []peoplebrowser.CompletionRow{
				completionRow(7, "Alice", query.PeopleCompletionEmail, "alice@example.test", "profile"),
			},
			CacheRevision: "cache-7",
		}},
	}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 4
	model.peopleState.directory.SearchActive = true
	model.peopleState.directory.SearchInput.Focus()
	model.peopleState.requestID = 9
	model.peopleState.directory.SearchDebounceID = 3

	updated, cmd := model.Update(peopleSearchDebounceMsg{
		query: "alice@example", debounceID: 3, requestID: 9, presentationGeneration: 4,
	})
	model = asModel(t, updated)
	loaded := tuitest.CommandMessage[peopleCompletionLoadedMsg](t, cmd)
	require.Len(backend.completionRequests, 1)
	assert.Equal(peoplebrowser.CompletionRequest{Query: "alice@example", Limit: peopleCompletionLimit}, backend.completionRequests[0])
	assert.Equal(uint64(9), loaded.requestID)
	assert.Equal("alice@example", loaded.query)

	model = sendMsg(t, model, loaded)
	require.Len(model.peopleState.directory.Completions, 1)
	assert.Equal("alice@example.test", model.peopleState.directory.Completions[0].Value)
	assert.Equal("cache-7", model.peopleState.directory.CompletionCacheRevision)
	assert.False(model.peopleState.directory.CompletionLoading)
}

func TestPeopleCompletionRejectsStaleAndBlankQueriesDoNotLoad(t *testing.T) {
	assert := assert.New(t)
	backend := &fakePeopleBackend{}
	model := peopleModel(backend)
	model.mode = modePeople
	model.presentationGeneration = 8
	model.peopleState.directory.SearchActive = true
	model.peopleState.requestID = 12
	model.peopleState.directory.SearchDebounceID = 5
	model.peopleState.directory.Completions = []peoplebrowser.CompletionRow{
		completionRow(2, "Old", query.PeopleCompletionName, "Old", "archive"),
	}

	model = sendMsg(t, model, peopleCompletionLoadedMsg{
		page: &peoplebrowser.CompletionPage{Rows: []peoplebrowser.CompletionRow{
			completionRow(3, "Stale", query.PeopleCompletionName, "Stale", "archive"),
		}},
		query: "stale", requestID: 11, presentationGeneration: 8,
	})
	assert.Equal("Old", model.peopleState.directory.Completions[0].DisplayLabel)

	updated, cmd := model.Update(peopleSearchDebounceMsg{
		query: "", debounceID: 5, requestID: 12, presentationGeneration: 8,
	})
	model = asModel(t, updated)
	assert.NotNil(cmd, "directory search still refreshes for a blank query")
	assert.Empty(backend.completionRequests)
	assert.Empty(model.peopleState.directory.Completions)
	assert.False(model.peopleState.directory.CompletionLoading)
}

func TestPeopleSearchCompletionNavigationAcceptsAndOpensPerson(t *testing.T) {
	assert := assert.New(t)
	contact := tuitest.Person(9, "Alice Example")
	backend := &fakePeopleBackend{contacts: map[int64]*query.PersonSummary{9: &contact}}
	model := peopleModel(backend)
	model.mode = modePeople
	model.peopleState.directory.Initialized = true
	model.peopleState.directory.SearchActive = true
	model.peopleState.directory.SearchInput.Focus()
	model.peopleState.directory.SearchInput.SetValue("ali")
	model.peopleState.directory.Completions = []peoplebrowser.CompletionRow{
		completionRow(9, "Alice Example", query.PeopleCompletionName, "Alice Example", "profile"),
		completionRow(9, "Alice Example", query.PeopleCompletionPhone, "+1 415 555 0100", sourceTypeWhatsApp),
	}

	model, _ = sendKey(t, model, keyDown())
	assert.Equal(1, model.peopleState.directory.CompletionCursor)
	model, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyTab})
	assert.Equal("+1 415 555 0100", model.peopleState.directory.SearchInput.Value())
	assert.NotNil(cmd)

	model.peopleState.directory.Completions = []peoplebrowser.CompletionRow{
		completionRow(9, "Alice Example", query.PeopleCompletionPhone, "+1 415 555 0100", sourceTypeWhatsApp),
	}
	model.peopleState.directory.CompletionCursor = 0
	model, open := sendKey(t, model, keyEnter())
	assert.False(model.peopleState.directory.SearchActive)
	assert.Equal(peopleLevelContact, model.peopleState.level)
	assert.Equal(int64(9), model.peopleState.participantID)
	require.NotNil(t, open)
	loaded := tuitest.CommandMessage[peopleContactLoadedMsg](t, open)
	assert.Equal(int64(9), loaded.participantID)
}

func TestPeopleCompletionPanelKeepsLastSelectionVisibleAndJKRemainText(t *testing.T) {
	model := peopleModel(&fakePeopleBackend{})
	model.mode = modePeople
	model.width = 70
	model.height = 18
	model.pageSize = 13
	model.peopleState.directory.SearchActive = true
	model.peopleState.directory.SearchInput.Focus()
	for id := int64(1); id <= 8; id++ {
		model.peopleState.directory.Completions = append(model.peopleState.directory.Completions,
			completionRow(id, "Person", query.PeopleCompletionUsername,
				"handle-"+string(rune('0'+id)), "signal"))
	}
	model.peopleState.directory.CompletionCursor = 7

	view := tuitest.StripANSI(model.renderPeopleView())
	assert.Contains(t, view, "handle-8")
	assert.NotContains(t, view, "handle-1")

	model.peopleState.directory.ClearCompletions()
	model, _ = sendKey(t, model, key('j'))
	model, _ = sendKey(t, model, key('k'))
	assert.Equal(t, "jk", model.peopleState.directory.SearchInput.Value())
}
