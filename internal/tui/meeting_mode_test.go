package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
)

type meetingModeTextEngine struct{}

func (meetingModeTextEngine) ListConversations(
	context.Context, query.TextFilter,
) ([]query.ConversationRow, error) {
	return []query.ConversationRow{
		{ConversationID: 77},
		{ConversationID: 78},
		{ConversationID: 79},
	}, nil
}

func (meetingModeTextEngine) TextAggregate(
	context.Context, query.TextViewType, query.TextAggregateOptions,
) ([]query.AggregateRow, error) {
	return nil, nil
}

func (meetingModeTextEngine) ListConversationMessages(
	context.Context, int64, query.TextFilter,
) ([]query.MessageSummary, error) {
	return nil, nil
}

func (meetingModeTextEngine) TextSearch(
	context.Context, string, *int64, int, int,
) ([]query.MessageSummary, error) {
	return []query.MessageSummary{{ID: 99, Subject: "Old search result"}}, nil
}

func (meetingModeTextEngine) GetTextStats(
	context.Context, query.TextStatsOptions,
) (*query.TotalStats, error) {
	return &query.TotalStats{MessageCount: 1}, nil
}

type restoredTimelineTextEngine struct {
	meetingModeTextEngine

	loads int
}

func (e *restoredTimelineTextEngine) ListConversationMessages(
	context.Context, int64, query.TextFilter,
) ([]query.MessageSummary, error) {
	e.loads++
	return []query.MessageSummary{{ID: 42, ConversationID: 701}}, nil
}

func TestNextModeCyclesThroughMeetings(t *testing.T) {
	t.Run("with texts available", func(t *testing.T) {
		assert.Equal(t, modeTexts, nextMode(modeEmail, true, false, false))
		assert.Equal(t, modeMeetings, nextMode(modeTexts, true, false, false))
		assert.Equal(t, modeEmail, nextMode(modeMeetings, true, false, false))
	})

	t.Run("without texts available", func(t *testing.T) {
		assert.Equal(t, modeMeetings, nextMode(modeEmail, false, false, false))
		assert.Equal(t, modeEmail, nextMode(modeMeetings, false, false, false))
	})
}

func TestMeetingMessageFilter(t *testing.T) {
	assert := assert.New(t)
	sourceID := int64(42)
	model := NewBuilder().Build()
	model.meetingState.sourceID = &sourceID

	filter := model.meetingMessageFilter()

	assert.Equal("meeting_transcript", filter.MessageType)
	require.NotNil(t, filter.SourceID)
	assert.Equal(sourceID, *filter.SourceID)
	assert.Equal(query.MessageSortByDate, filter.Sorting.Field)
	assert.Equal(query.SortDesc, filter.Sorting.Direction)
}

func TestMeetingAccountsExcludeUnrelatedSources(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "user@example.com"},
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
		query.AccountInfo{ID: 3, SourceType: meetingSourceCircleback, Identifier: "team-meetings"},
		query.AccountInfo{ID: 4, SourceType: "teams", Identifier: "team-chat"},
		query.AccountInfo{ID: 5, SourceType: meetingSourceImported, Identifier: "local-meetings"},
		query.AccountInfo{ID: 6, SourceType: meetingSourceNotion, Identifier: "notion-notes"},
		query.AccountInfo{ID: 7, SourceType: "muesli", Identifier: "mac"},
		query.AccountInfo{ID: 8, SourceType: "twilio", Identifier: "twilio-calls"},
		query.AccountInfo{ID: 9, SourceType: "chatwoot", Identifier: "https://chatwoot.example.com/accounts/3/inboxes/7", DisplayName: "Support inbox"},
		query.AccountInfo{ID: 10, SourceType: "bland", Identifier: "bland-calls"},
	).Build()

	accounts := model.meetingAccounts()

	identifiers := make([]string, 0, len(accounts))
	for _, account := range accounts {
		identifiers = append(identifiers, account.Identifier)
	}
	assert.Equal([]string{"work-notes", "team-meetings", "local-meetings", "notion-notes", "mac", "twilio-calls", "https://chatwoot.example.com/accounts/3/inboxes/7", "bland-calls"}, identifiers)
	assert.Equal("Twilio", model.meetingSourceLabel(8))
	assert.Equal("Support inbox", model.meetingSourceLabel(9))
	assert.Equal("Bland", model.meetingSourceLabel(10))
}

func TestMeetingImportedSourceLabelUsesDisplayNameAndFallbacks(t *testing.T) {
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 5, SourceType: meetingSourceImported, Identifier: "local-meetings", DisplayName: "Imported Interviews"},
		query.AccountInfo{ID: 6, SourceType: meetingSourceImported, Identifier: "second-stream"},
		query.AccountInfo{ID: 7, SourceType: meetingSourceImported},
	).Build()

	assert.Equal(t, "Imported Interviews", model.meetingSourceLabel(5))
	assert.Equal(t, "second-stream", model.meetingSourceLabel(6))
	assert.Equal(t, "Imported", model.meetingSourceLabel(7))
}

func TestPlaudMeetingSourceIsSelectableAndLabeled(t *testing.T) {
	assert := assert.New(t)
	account := query.AccountInfo{ID: 8, SourceType: "plaud", Identifier: "personal"}
	model := NewBuilder().WithAccounts(account).WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false

	assert.Equal([]query.AccountInfo{account}, model.selectableAccounts())
	assert.Equal("Plaud", model.meetingSourceLabel(account.ID))
	assert.NotContains(stripANSI(model.renderView()), "No meeting sources configured")
	model.openAccountSelector()
	assert.Contains(stripANSI(model.renderAccountSelectorModal()), "personal")
}

func TestMeetingAccountSelectorUsesMeetingSources(t *testing.T) {
	assert := assert.New(t)
	selectedID := int64(3)
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "user@example.com"},
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
		query.AccountInfo{ID: 3, SourceType: meetingSourceCircleback, Identifier: "team-meetings"},
	).Build()
	model.mode = modeMeetings
	model.meetingState.sourceID = &selectedID

	model.openAccountSelector()

	assert.Equal(2, model.modalCursor, "selected meeting source follows All Sources")
	view := stripANSI(model.renderAccountSelectorModal())
	assert.Contains(view, "Select Source")
	assert.Contains(view, "All Sources")
	assert.Contains(view, "work-notes")
	assert.Contains(view, "team-meetings")
	assert.NotContains(view, "user@example.com")
}

func TestMeetingAccountSelectionDoesNotReplaceEmailFilter(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	emailID := int64(1)
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: emailID, SourceType: "gmail", Identifier: "user@example.com"},
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
	).Build()
	model.mode = modeMeetings
	model.sourceScope = accountSourceScope(&emailID)
	model.modal = modalAccountSelector
	model.modalCursor = 1

	updatedModel, _ := applyModalKey(t, model, keyEnter())

	require.NotNil(updatedModel.meetingState.sourceID)
	assert.Equal(int64(2), *updatedModel.meetingState.sourceID)
	require.NotNil(updatedModel.sourceScope.accountID)
	assert.Equal(emailID, *updatedModel.sourceScope.accountID)
}

func TestMeetingAccountSelectionRerunsActiveSearchForNewSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	oldSourceID := int64(7)
	newSourceID := int64(8)
	var captured *search.Query
	engine := &querytest.MockEngine{}
	engine.SearchFunc = func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
		captured = q
		return []query.MessageSummary{{ID: 80, Subject: "New source result"}}, nil
	}
	model := New(engine, Options{})
	model.mode = modeMeetings
	model.accounts = []query.AccountInfo{
		{ID: oldSourceID, SourceType: meetingSourceGranola, Identifier: "old-source"},
		{ID: newSourceID, SourceType: meetingSourceCircleback, Identifier: "new-source"},
	}
	model.meetingState.sourceID = &oldSourceID
	model.meetingState.searchQuery = "roadmap"
	model.meetingState.preSearch = []query.MessageSummary{{ID: 7, Subject: "Old source list"}}
	model.meetingState.messages = []query.MessageSummary{{ID: 70, Subject: "Old source result"}}
	model.meetingState.requestID = 4
	model.meetingState.searchRequestID = 9
	model.meetingState.searchOffset = 25
	model.meetingState.searchComplete = true
	model.meetingState.listLoadingMore = true
	model.modal = modalAccountSelector
	model.modalCursor = 2

	updated, cmd := applyModalKey(t, model, keyEnter())

	require.NotNil(updated.meetingState.sourceID)
	assert.Equal(newSourceID, *updated.meetingState.sourceID)
	assert.Equal(uint64(5), updated.meetingState.requestID, "invalidate in-flight list")
	assert.Equal(uint64(10), updated.meetingState.searchRequestID, "invalidate in-flight search")
	assert.Equal("roadmap", updated.meetingState.searchQuery)
	assert.Nil(updated.meetingState.preSearch, "old source list cannot be restored")
	assert.Zero(updated.meetingState.searchOffset)
	assert.False(updated.meetingState.searchComplete)
	assert.False(updated.meetingState.listLoadingMore)

	msgs := runBatchCommand(t, cmd)
	var loaded meetingSearchLoadedMsg
	foundSearch := false
	for _, msg := range msgs {
		if candidate, ok := msg.(meetingSearchLoadedMsg); ok {
			loaded = candidate
			foundSearch = true
		}
	}
	require.True(foundSearch, "source change should rerun the active meeting search")
	assert.Equal(uint64(10), loaded.requestID)
	assert.Zero(loaded.offset)
	require.NotNil(captured)
	assert.Equal([]int64{newSourceID}, captured.AccountIDs)
	assert.Equal([]string{meetingMessageType}, captured.MessageTypes)

	updated = sendMsg(t, updated, meetingMessagesLoadedMsg{
		messages:  []query.MessageSummary{{ID: 71, Subject: "Stale list"}},
		requestID: 4,
	})
	updated = sendMsg(t, updated, meetingSearchLoadedMsg{
		messages:  []query.MessageSummary{{ID: 72, Subject: "Stale search"}},
		requestID: 9,
	})
	require.Len(updated.meetingState.messages, 1)
	assert.Equal(int64(70), updated.meetingState.messages[0].ID, "stale responses must be ignored")

	updated = sendMsg(t, updated, loaded)
	require.Len(updated.meetingState.messages, 1)
	assert.Equal(int64(80), updated.meetingState.messages[0].ID)
}

func TestMeetingEscapeReloadsListWhenSearchSourceChanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	sourceID := int64(8)
	var captured query.MessageFilter
	engine := &querytest.MockEngine{}
	engine.ListMessagesFunc = func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
		captured = filter
		return []query.MessageSummary{{ID: 81, Subject: "New source list"}}, nil
	}
	model := New(engine, Options{})
	model.mode = modeMeetings
	model.meetingState.sourceID = &sourceID
	model.meetingState.searchQuery = "roadmap"
	model.meetingState.searchInput.SetValue("roadmap")
	model.meetingState.messages = []query.MessageSummary{{ID: 80, Subject: "Search result"}}
	model.meetingState.preSearch = nil

	updated, cmd := sendKey(t, model, keyEsc())

	assert.Empty(updated.meetingState.searchQuery)
	require.NotNil(cmd, "clearing search should load the selected source's normal list")
	msgs := runBatchCommand(t, cmd)
	foundList := false
	for _, msg := range msgs {
		if _, ok := msg.(meetingMessagesLoadedMsg); ok {
			foundList = true
		}
	}
	require.True(foundList)
	require.NotNil(captured.SourceID)
	assert.Equal(sourceID, *captured.SourceID)
}

func TestMeetingEmptySearchAfterSourceChangeReloadsSelectedSourceList(t *testing.T) {
	for _, tc := range []struct {
		name          string
		completeRerun bool
	}{
		{name: "before rerun completes"},
		{name: "after rerun completes", completeRerun: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			oldSourceID := int64(7)
			newSourceID := int64(8)
			var listedFilter query.MessageFilter
			engine := &querytest.MockEngine{}
			engine.SearchFunc = func(_ context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
				return []query.MessageSummary{{ID: 80, Subject: "New source result"}}, nil
			}
			engine.ListMessagesFunc = func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
				listedFilter = filter
				return []query.MessageSummary{{ID: 81, Subject: "New source list"}}, nil
			}
			model := New(engine, Options{})
			model.mode = modeMeetings
			model.accounts = []query.AccountInfo{
				{ID: oldSourceID, SourceType: meetingSourceGranola, Identifier: "old-source"},
				{ID: newSourceID, SourceType: meetingSourceCircleback, Identifier: "new-source"},
			}
			model.meetingState.sourceID = &oldSourceID
			model.meetingState.searchQuery = "roadmap"
			model.meetingState.preSearch = []query.MessageSummary{{ID: 7, Subject: "Old source list"}}
			model.meetingState.messages = []query.MessageSummary{{ID: 70, Subject: "Old source result"}}
			model.meetingState.requestID = 4
			model.meetingState.searchRequestID = 9
			model.modal = modalAccountSelector
			model.modalCursor = 2

			updated, rerunCmd := applyModalKey(t, model, keyEnter())
			if tc.completeRerun {
				for _, msg := range runBatchCommand(t, rerunCmd) {
					if loaded, ok := msg.(meetingSearchLoadedMsg); ok {
						updated = sendMsg(t, updated, loaded)
					}
				}
			}
			requestIDBeforeClear := updated.meetingState.searchRequestID

			updated, _ = sendKey(t, updated, key('/'))
			require.True(updated.meetingState.searchActive)
			updated.meetingState.searchInput.SetValue("")
			updated, cmd := sendKey(t, updated, keyEnter())

			assert.Empty(updated.meetingState.searchQuery)
			assert.Greater(updated.meetingState.searchRequestID, requestIDBeforeClear,
				"empty query must invalidate the source-scoped search")
			require.NotNil(cmd, "empty query must reload the selected source list")
			foundList := false
			for _, msg := range runBatchCommand(t, cmd) {
				if _, ok := msg.(meetingMessagesLoadedMsg); ok {
					foundList = true
				}
			}
			require.True(foundList)
			require.NotNil(listedFilter.SourceID)
			assert.Equal(newSourceID, *listedFilter.SourceID)
			assert.Nil(updated.meetingState.preSearch)
		})
	}
}

func TestMeetingSearchClearInvalidatesInFlightResultsAndSettlesLoading(t *testing.T) {
	for _, tt := range []struct {
		name       string
		searchOpen bool
		key        tea.KeyPressMsg
	}{
		{name: "empty submit", searchOpen: true, key: keyEnter()},
		{name: "list escape", key: keyEsc()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			model := NewBuilder().Build()
			model.mode = modeMeetings
			model.loading = true
			model.meetingState.searchActive = tt.searchOpen
			model.meetingState.searchQuery = "roadmap"
			model.meetingState.searchInput.SetValue("")
			model.meetingState.searchRequestID = 7
			model.meetingState.preSearch = []query.MessageSummary{{ID: 10, Subject: "Full list"}}
			model.meetingState.messages = []query.MessageSummary{{ID: 20, Subject: "Search result"}}
			model.meetingState.searchOffset = 25
			model.meetingState.searchComplete = true
			model.meetingState.listLoadingMore = true

			updated, cmd := sendKey(t, model, tt.key)

			assert.Nil(cmd)
			assert.Greater(updated.meetingState.searchRequestID, uint64(7))
			assert.False(updated.loading)
			assert.False(updated.meetingState.listLoadingMore)
			assert.Zero(updated.meetingState.searchOffset)
			assert.False(updated.meetingState.searchComplete)
			require.Len(updated.meetingState.messages, 1)
			assert.Equal(int64(10), updated.meetingState.messages[0].ID)

			updated = sendMsg(t, updated, meetingSearchLoadedMsg{
				messages:  []query.MessageSummary{{ID: 30, Subject: "Stale result"}},
				requestID: 7,
			})
			require.Len(updated.meetingState.messages, 1)
			assert.Equal(int64(10), updated.meetingState.messages[0].ID)
		})
	}
}

func TestMeetingSearchStartInvalidatesInFlightList(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.searchActive = true
	model.meetingState.searchInput.SetValue("roadmap")
	model.meetingState.messages = []query.MessageSummary{{ID: 20, Subject: "Current list"}}
	model.meetingState.requestID = 4
	model.meetingState.searchRequestID = 9
	model.meetingState.listOffset = 40
	model.meetingState.listComplete = true
	model.meetingState.listLoadingMore = true
	model.meetingState.searchOffset = 25
	model.meetingState.searchComplete = true

	updated, cmd := sendKey(t, model, keyEnter())

	require.NotNil(cmd)
	assert.Greater(updated.meetingState.requestID, uint64(4))
	assert.Greater(updated.meetingState.searchRequestID, uint64(9))
	assert.Zero(updated.meetingState.listOffset)
	assert.False(updated.meetingState.listComplete)
	assert.False(updated.meetingState.listLoadingMore)
	assert.Zero(updated.meetingState.searchOffset)
	assert.False(updated.meetingState.searchComplete)

	updated = sendMsg(t, updated, meetingMessagesLoadedMsg{
		messages:  []query.MessageSummary{{ID: 30, Subject: "Stale unfiltered list"}},
		requestID: 4,
	})
	require.Len(updated.meetingState.messages, 1)
	assert.Equal(int64(20), updated.meetingState.messages[0].ID)
}

func TestMeetingSearchDuringSortReloadClearsWithFreshList(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	engine := &querytest.MockEngine{}
	engine.SearchFunc = func(_ context.Context, _ *search.Query, _, _ int) ([]query.MessageSummary, error) {
		return []query.MessageSummary{{ID: 20, Subject: "Search result"}}, nil
	}
	engine.ListMessagesFunc = func(_ context.Context, _ query.MessageFilter) ([]query.MessageSummary, error) {
		return []query.MessageSummary{{ID: 30, Subject: "Fresh sorted list"}}, nil
	}
	model := New(engine, Options{})
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 10, Subject: "Old sort order"}}

	updated, sortCmd := sendKey(t, model, key('s'))
	require.NotNil(sortCmd)
	updated, _ = sendKey(t, updated, key('/'))
	assert.Nil(updated.meetingState.preSearch,
		"rows visible during a pending reload are not a valid search snapshot")
	updated.meetingState.searchInput.SetValue("roadmap")
	updated, searchCmd := sendKey(t, updated, keyEnter())
	for _, msg := range runBatchCommand(t, searchCmd) {
		if loaded, ok := msg.(meetingSearchLoadedMsg); ok {
			updated = sendMsg(t, updated, loaded)
		}
	}
	require.Len(updated.meetingState.messages, 1)
	assert.Equal(int64(20), updated.meetingState.messages[0].ID)

	updated, _ = sendKey(t, updated, key('/'))
	updated.meetingState.searchInput.SetValue("")
	updated, clearCmd := sendKey(t, updated, keyEnter())
	require.NotNil(clearCmd, "clearing must reload instead of restoring the stale sort snapshot")
	assert.True(updated.loading)
	for _, msg := range runBatchCommand(t, clearCmd) {
		if loaded, ok := msg.(meetingMessagesLoadedMsg); ok {
			updated = sendMsg(t, updated, loaded)
		}
	}
	require.Len(updated.meetingState.messages, 1)
	assert.Equal(int64(30), updated.meetingState.messages[0].ID)
}

func TestMeetingEmptySearchKeepsPendingListReloadLoading(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 10, Subject: "Old list"}}

	updatedModel, _ := model.reloadMeetingList()
	updated, ok := updatedModel.(Model)
	require.True(ok)
	updated, _ = sendKey(t, updated, key('/'))
	updated.meetingState.searchInput.SetValue("")
	updated, cmd := sendKey(t, updated, keyEnter())

	assert.True(updated.loading, "a pending normal-list load still owns the spinner")
	assert.NotNil(cmd, "the invalid snapshot requires a fresh normal-list request")
}

func TestTextKeyTransitionKeepsRequestOwnerOnReturnedModel(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := NewBuilder().Build()
	model.mode = modeTexts
	model.textEngine = meetingModeTextEngine{}
	model.textState.level = textLevelConversations

	updated, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyTab})

	require.NotNil(cmd)
	msg := cmd()
	loaded, ok := msg.(textAggregateLoadedMsg)
	require.True(ok)
	assert.Equal(updated.textRequestID, loaded.requestID)

	updated = sendMsg(t, updated, loaded)
	assert.False(updated.loading, "the real key transition completion must settle loading")
}

func TestReturningToTextsReloadsPreservedTimeline(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	textEngine := &restoredTimelineTextEngine{}
	model := NewBuilder().Build()
	model.mode = modeTexts
	model.textEngine = textEngine
	model.textState.level = textLevelTimeline
	model.textState.selectedConvID = 701

	pending := model.loadTextMessages()
	model, _, _ = model.handleGlobalKeys(key('m'))
	model = sendMsg(t, model, pending())
	assert.Empty(model.textState.messages, "the completion from the parked generation is discarded")

	var restore tea.Cmd
	for range 2 {
		var handled bool
		model, restore, handled = model.handleGlobalKeys(key('m'))
		require.True(handled)
	}
	require.Equal(modeTexts, model.mode)
	for _, msg := range runBatchCommand(t, restore) {
		model = sendMsg(t, model, msg)
	}

	require.Len(model.textState.messages, 1)
	assert.Equal(int64(42), model.textState.messages[0].ID)
	assert.Equal(2, textEngine.loads)
}

func TestReturningToTextsPreservesGlobalSearchTimeline(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	textEngine := &restoredTimelineTextEngine{}
	model := NewBuilder().Build()
	model.mode = modeTexts
	model.textEngine = textEngine
	model.textState.level = textLevelTimeline
	model.textState.selectedConvID = 701
	model.textState.globalSearchTimeline = true
	model.textState.messages = []query.MessageSummary{{ID: 99, Subject: "Global result"}}

	var restore tea.Cmd
	for range 3 {
		var handled bool
		model, restore, handled = model.handleGlobalKeys(key('m'))
		require.True(handled)
	}
	require.Equal(modeTexts, model.mode)
	if restore != nil {
		for _, msg := range runBatchCommand(t, restore) {
			model = sendMsg(t, model, msg)
		}
	}

	require.Len(model.textState.messages, 1)
	assert.Equal(int64(99), model.textState.messages[0].ID)
	assert.True(model.textState.globalSearchTimeline)
	assert.Zero(textEngine.loads)
}

func TestReturningToTextsReloadsIncompleteDetail(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	requested := make([]int64, 0, 2)
	engine := &querytest.MockEngine{}
	engine.GetMessageFunc = func(_ context.Context, id int64) (*query.MessageDetail, error) {
		requested = append(requested, id)
		return &query.MessageDetail{ID: id, ConversationID: 701}, nil
	}
	model := New(engine, Options{TextEngine: meetingModeTextEngine{}})
	model.mode = modeTexts
	model.textState.level = textLevelDetail
	model.textState.selectedConvID = 701
	model.textState.selectedMessageID = 42

	pending := model.loadTextMessage(42)
	model, _, _ = model.handleGlobalKeys(key('m'))
	model = sendMsg(t, model, pending())
	assert.Nil(model.messageDetail, "the completion from the parked generation is discarded")

	var restore tea.Cmd
	for range 2 {
		var handled bool
		model, restore, handled = model.handleGlobalKeys(key('m'))
		require.True(handled)
	}
	require.Equal(modeTexts, model.mode)
	for _, msg := range runBatchCommand(t, restore) {
		model = sendMsg(t, model, msg)
	}

	require.NotNil(model.messageDetail)
	assert.Equal(int64(42), model.messageDetail.ID)
	assert.Equal([]int64{42, 42}, requested)
}

func runBatchCommand(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	require.NotNil(t, cmd)
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	msgs := make([]tea.Msg, 0, len(batch))
	for _, child := range batch {
		msgs = append(msgs, child())
	}
	return msgs
}

func TestLoadMeetingMessagesUsesMeetingScope(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	sourceID := int64(7)
	var captured query.MessageFilter
	engine := &querytest.MockEngine{}
	engine.ListMessagesFunc = func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
		captured = filter
		return []query.MessageSummary{{ID: 10, Subject: "Planning"}}, nil
	}
	model := New(engine, Options{})
	model.meetingState.sourceID = &sourceID

	msg := model.loadMeetingMessages()()

	loaded, ok := msg.(meetingMessagesLoadedMsg)
	require.True(ok)
	require.NoError(loaded.err)
	require.Len(loaded.messages, 1)
	assert.Equal(meetingMessageType, captured.MessageType)
	require.NotNil(captured.SourceID)
	assert.Equal(sourceID, *captured.SourceID)
}

func TestLoadMeetingMessagesUsesRequestedPage(t *testing.T) {
	assert := assert.New(t)
	var captured query.MessageFilter
	engine := &querytest.MockEngine{}
	engine.ListMessagesFunc = func(_ context.Context, filter query.MessageFilter) ([]query.MessageSummary, error) {
		captured = filter
		return []query.MessageSummary{{ID: 11}}, nil
	}
	model := New(engine, Options{})

	msg := model.loadMeetingMessagesWithOffset(messageListPageSize, true)()

	loaded, ok := msg.(meetingMessagesLoadedMsg)
	require.True(t, ok)
	assert.True(loaded.append)
	assert.Equal(messageListPageSize, captured.Pagination.Offset)
	assert.Equal(messageListPageSize, captured.Pagination.Limit)
}

func TestMeetingMessagePagesAppend(t *testing.T) {
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.requestID = 3
	model.meetingState.messages = []query.MessageSummary{{ID: 1}}

	updatedModel, _ := model.Update(meetingMessagesLoadedMsg{
		messages:  []query.MessageSummary{{ID: 2}},
		requestID: 3,
		append:    true,
	})
	updated, ok := updatedModel.(Model)
	require.True(t, ok)

	assert.Equal(t, []int64{1, 2}, []int64{
		updated.meetingState.messages[0].ID,
		updated.meetingState.messages[1].ID,
	})
}

func TestMeetingNavigationLoadsNextPage(t *testing.T) {
	t.Run("meeting list", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modeMeetings
		model.meetingState.messages = []query.MessageSummary{{ID: 1}}
		model.meetingState.cursor = 0
		model.meetingState.listComplete = false

		updated, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyPgDown})

		assert.True(t, updated.meetingState.listLoadingMore)
		assert.NotNil(t, cmd)
	})

	t.Run("search results", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modeMeetings
		model.meetingState.messages = []query.MessageSummary{{ID: 1}}
		model.meetingState.cursor = 0
		model.meetingState.searchQuery = "roadmap"
		model.meetingState.searchComplete = false

		updated, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyPgDown})

		assert.True(t, updated.meetingState.listLoadingMore)
		assert.NotNil(t, cmd)
	})
}

func TestMeetingSortKeysReloadList(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.mode = modeMeetings

	sorted, sortCmd := sendKey(t, model, key('s'))

	assert.Equal(query.MessageSortBySubject, sorted.meetingState.sortField)
	assert.NotNil(sortCmd)

	reversed, reverseCmd := sendKey(t, sorted, key('r'))

	assert.Equal(query.SortAsc, reversed.meetingState.sortDirection)
	assert.NotNil(reverseCmd)
}

func TestMeetingLoadDoesNotReplaceEmailState(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	model := NewBuilder().WithMessages(query.MessageSummary{ID: 1, Subject: "Email"}).Build()
	model.mode = modeMeetings
	model.meetingState.requestID = 4

	updatedModel, _ := model.Update(meetingMessagesLoadedMsg{
		messages:  []query.MessageSummary{{ID: 2, Subject: "Planning"}},
		requestID: 4,
	})
	updated, ok := updatedModel.(Model)
	require.True(ok)

	require.Len(updated.meetingState.messages, 1)
	assert.Equal("Planning", updated.meetingState.messages[0].Subject)
	require.Len(updated.messages, 1)
	assert.Equal("Email", updated.messages[0].Subject)
}

func TestMeetingListResponseOutsideMeetingModePreservesGlobalUIState(t *testing.T) {
	t.Run("successful response is cached", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		existingErr := errors.New("email request still loading")
		model := NewBuilder().Build()
		model.mode = modeEmail
		model.loading = true
		model.err = existingErr
		model.modal = modalHelp
		model.modalResult = "email help"
		model.meetingState.requestID = 4
		model.meetingState.listLoadingMore = true

		updatedModel, _ := model.Update(meetingMessagesLoadedMsg{
			messages:  []query.MessageSummary{{ID: 2, Subject: "Planning"}},
			requestID: 4,
		})
		updated, ok := updatedModel.(Model)
		require.True(ok)

		assert.True(updated.loading)
		require.ErrorIs(updated.err, existingErr)
		assert.Equal(modalHelp, updated.modal)
		assert.Equal("email help", updated.modalResult)
		assert.False(updated.meetingState.listLoadingMore)
		assert.True(updated.meetingState.initialized)
		require.Len(updated.meetingState.messages, 1)
		assert.Equal("Planning", updated.meetingState.messages[0].Subject)
	})

	t.Run("failed response stays scoped to meetings", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		existingErr := errors.New("email request still loading")
		model := NewBuilder().Build()
		model.mode = modeEmail
		model.loading = true
		model.err = existingErr
		model.modal = modalHelp
		model.modalResult = "email help"
		model.meetingState.requestID = 4
		model.meetingState.listLoadingMore = true

		updatedModel, _ := model.Update(meetingMessagesLoadedMsg{
			err:       errors.New("meeting load failed"),
			requestID: 4,
		})
		updated, ok := updatedModel.(Model)
		require.True(ok)

		assert.True(updated.loading)
		require.ErrorIs(updated.err, existingErr)
		assert.Equal(modalHelp, updated.modal)
		assert.Equal("email help", updated.modalResult)
		assert.False(updated.meetingState.listLoadingMore)
	})
}

func TestModeKeyStartsMeetingLoad(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.textEngine = nil

	updated, cmd, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})

	assert.True(handled)
	assert.Equal(modeMeetings, updated.mode)
	assert.True(updated.loading)
	assert.NotNil(cmd)
}

func TestModeKeyRestoresInitializedMeetingState(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.textEngine = nil
	model.mode = modeEmail
	model.meetingState.initialized = true
	model.meetingState.searchQuery = "roadmap"
	model.meetingState.messages = []query.MessageSummary{{ID: 2, Subject: "Planning"}}

	updated, cmd, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})

	assert.True(handled)
	assert.Equal(modeMeetings, updated.mode)
	assert.Nil(cmd, "restoring Meetings should not overwrite its independent state")
	assert.Equal("roadmap", updated.meetingState.searchQuery)
	require.Len(t, updated.meetingState.messages, 1)
}

func TestModeKeyClearsPreviousModePresentationState(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.textEngine = nil
	model.transitionBuffer = "frozen email view"
	model.inlineSearchLoading = true
	model.searchLoadingMore = true

	updated, _, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})

	assert.True(handled)
	assert.Equal(modeMeetings, updated.mode)
	assert.Empty(updated.transitionBuffer)
	assert.False(updated.inlineSearchLoading)
	assert.False(updated.searchLoadingMore)
	assert.True(updated.loading, "Meetings load owns the shared loading indicator")
}

func TestModeSwitchScopesPreviousModeCompletions(t *testing.T) {
	previousErr := errors.New("previous mode failed")

	for _, origin := range []struct {
		name    string
		mode    tuiMode
		message func(Model) tea.Msg
	}{
		{
			name: emailMessageType,
			mode: modeEmail,
			message: func(model Model) tea.Msg {
				return dataLoadedMsg{
					err:       previousErr,
					requestID: model.aggregateRequestID,
				}
			},
		},
		{
			name: "texts",
			mode: modeTexts,
			message: func(Model) tea.Msg {
				return textConversationsLoadedMsg{err: previousErr}
			},
		},
	} {
		for _, previousCompletesFirst := range []bool{true, false} {
			orderName := "meetings completes first"
			if previousCompletesFirst {
				orderName = "previous mode completes first"
			}
			t.Run(origin.name+"/"+orderName, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				model := NewBuilder().Build()
				model.mode = origin.mode
				if origin.mode == modeEmail {
					model.textEngine = nil
				}
				model.loading = true

				switched, _, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})
				require.True(handled)
				require.Equal(modeMeetings, switched.mode)

				completePrevious := func(current Model) Model {
					updatedModel, _ := current.Update(origin.message(current))
					updated, ok := updatedModel.(Model)
					require.True(ok)
					return updated
				}

				completeMeeting := func(current Model) Model {
					updatedModel, _ := current.Update(meetingMessagesLoadedMsg{
						messages:               []query.MessageSummary{{ID: 42, Subject: "Planning"}},
						requestID:              current.meetingState.requestID,
						presentationGeneration: current.presentationGeneration,
					})
					updated, ok := updatedModel.(Model)
					require.True(ok)
					return updated
				}

				if previousCompletesFirst {
					switched = completePrevious(switched)
					assert.True(switched.loading, "previous mode must not stop Meetings loading")
					require.NoError(switched.err)
					assert.Equal(modalNone, switched.modal)
					switched = completeMeeting(switched)
				} else {
					switched = completeMeeting(switched)
					require.False(switched.loading)
					switched = completePrevious(switched)
				}

				assert.False(switched.loading)
				require.NoError(switched.err)
				assert.Equal(modalNone, switched.modal)
				require.Len(switched.meetingState.messages, 1)
				assert.Equal(int64(42), switched.meetingState.messages[0].ID)
			})
		}
	}
}

func TestModeCycleRejectsStalePresentationCompletions(t *testing.T) {
	detail := &query.MessageDetail{ID: 42, Subject: "Planning"}
	meeting := query.MessageSummary{ID: 84, Subject: "Weekly sync"}
	staleErr := errors.New("stale activation failed")

	for _, scenario := range []struct {
		name         string
		mode         tuiMode
		capture      func(*Model) tea.Cmd
		cacheStale   bool
		assertCached func(*assert.Assertions, *require.Assertions, Model)
	}{
		{
			name:       "email detail",
			mode:       modeEmail,
			cacheStale: true,
			capture: func(model *Model) tea.Cmd {
				return model.loadMessageDetail(detail.ID)
			},
			assertCached: func(assert *assert.Assertions, require *require.Assertions, model Model) {
				require.NotNil(model.messageDetail)
				assert.Equal(detail.ID, model.messageDetail.ID)
			},
		},
		{
			name: "text conversations",
			mode: modeTexts,
			capture: func(model *Model) tea.Cmd {
				return model.loadTextConversations()
			},
			assertCached: func(assert *assert.Assertions, require *require.Assertions, model Model) {
				require.Len(model.textState.conversations, 3)
				assert.Equal(int64(77), model.textState.conversations[0].ConversationID)
			},
		},
		{
			name:       "meeting search",
			mode:       modeMeetings,
			cacheStale: true,
			capture: func(model *Model) tea.Cmd {
				model.meetingState.listLoading = false
				model.meetingState.searchLoading = true
				return model.loadMeetingSearch("weekly", 0, false)
			},
			assertCached: func(assert *assert.Assertions, require *require.Assertions, model Model) {
				require.Len(model.meetingState.messages, 1)
				assert.Equal(meeting.ID, model.meetingState.messages[0].ID)
			},
		},
	} {
		for _, staleFailure := range []bool{false, true} {
			completion := "success"
			if staleFailure {
				completion = "error"
			}
			t.Run(scenario.name+"/"+completion, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				model := NewBuilder().WithDetail(detail).WithMessages(meeting).Build()
				model.messageDetail = nil
				model.textEngine = meetingModeTextEngine{}
				model.mode = scenario.mode

				staleMsg := scenario.capture(&model)()
				if staleFailure {
					staleMsg = modeCompletionWithError(t, staleMsg, staleErr)
				}

				for range 3 {
					var handled bool
					model, _, handled = model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})
					require.True(handled)
				}
				require.Equal(scenario.mode, model.mode)
				require.True(model.loading)

				currentMsg := scenario.capture(&model)()
				model.transitionBuffer = "current activation"
				model = sendMsg(t, model, staleMsg)

				assert.True(model.loading, "stale completion must not stop the current load")
				assert.Equal("current activation", model.transitionBuffer)
				require.NoError(model.err)
				assert.Equal(modalNone, model.modal)
				if !staleFailure && scenario.cacheStale {
					scenario.assertCached(assert, require, model)
				}

				model = sendMsg(t, model, currentMsg)
				assert.False(model.loading)
				assert.Empty(model.transitionBuffer)
				require.NoError(model.err)
				assert.Equal(modalNone, model.modal)
				scenario.assertCached(assert, require, model)
			})
		}
	}
}

func TestStaleTextSearchDoesNotReplaceReenteredConversationView(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := NewBuilder().Build()
	model.textEngine = meetingModeTextEngine{}
	model.mode = modeTexts
	staleSearch := model.loadTextSearch("old query")()

	for range 3 {
		var handled bool
		model, _, handled = model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})
		require.True(handled)
	}
	require.Equal(modeTexts, model.mode)

	model = sendMsg(t, model, model.loadTextConversations()())
	require.Len(model.textState.conversations, 3)
	model.textState.messages = []query.MessageSummary{{ID: 123, Subject: "Current timeline"}}
	model.textState.cursor = 2
	model.textState.scrollOffset = 1

	model = sendMsg(t, model, staleSearch)

	assert.Equal(textLevelConversations, model.textState.level)
	assert.Equal(2, model.textState.cursor)
	assert.Equal(1, model.textState.scrollOffset)
	require.Len(model.textState.messages, 1, "stale search payload must be discarded")
	assert.Equal(int64(123), model.textState.messages[0].ID)
}

func TestTextStateRejectsOlderCompletions(t *testing.T) {
	t.Run("conversations", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		model := NewBuilder().Build()
		model.textEngine = meetingModeTextEngine{}
		model.mode = modeTexts

		stale, ok := model.loadTextConversations()().(textConversationsLoadedMsg)
		require.True(ok)
		current, ok := model.loadTextConversations()().(textConversationsLoadedMsg)
		require.True(ok)
		stale.conversations = []query.ConversationRow{{ConversationID: 1, Title: "Stale"}}
		current.conversations = []query.ConversationRow{{ConversationID: 2, Title: "Current"}}

		model = sendMsg(t, model, current)
		model = sendMsg(t, model, stale)

		require.Len(model.textState.conversations, 1)
		assert.Equal(int64(2), model.textState.conversations[0].ConversationID)
	})

	t.Run("aggregates", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		model := NewBuilder().Build()
		model.textEngine = meetingModeTextEngine{}
		model.mode = modeTexts
		model.textState.viewType = query.TextViewContacts

		stale, ok := model.loadTextAggregate()().(textAggregateLoadedMsg)
		require.True(ok)
		current, ok := model.loadTextAggregate()().(textAggregateLoadedMsg)
		require.True(ok)
		stale.rows = []query.AggregateRow{{Key: "stale"}}
		current.rows = []query.AggregateRow{{Key: "current"}}

		model = sendMsg(t, model, current)
		model = sendMsg(t, model, stale)

		require.Len(model.textState.aggregateRows, 1)
		assert.Equal("current", model.textState.aggregateRows[0].Key)
	})

	t.Run("messages", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		model := NewBuilder().Build()
		model.textEngine = meetingModeTextEngine{}
		model.mode = modeTexts
		model.textState.selectedConvID = 77

		stale, ok := model.loadTextMessages()().(textMessagesLoadedMsg)
		require.True(ok)
		current, ok := model.loadTextMessages()().(textMessagesLoadedMsg)
		require.True(ok)
		stale.messages = []query.MessageSummary{{ID: 1, Subject: "Stale"}}
		current.messages = []query.MessageSummary{{ID: 2, Subject: "Current"}}

		model = sendMsg(t, model, current)
		model = sendMsg(t, model, stale)

		require.Len(model.textState.messages, 1)
		assert.Equal(int64(2), model.textState.messages[0].ID)
	})
}

func modeCompletionWithError(t *testing.T, msg tea.Msg, err error) tea.Msg {
	t.Helper()
	switch msg := msg.(type) {
	case messageDetailLoadedMsg:
		msg.detail = nil
		msg.err = err
		return msg
	case textConversationsLoadedMsg:
		msg.conversations = nil
		msg.stats = nil
		msg.err = err
		return msg
	case meetingSearchLoadedMsg:
		msg.messages = nil
		msg.err = err
		return msg
	default:
		require.FailNow(t, "unsupported completion type", "%T", msg)
		return nil
	}
}

func TestMeetingKeysUseIndependentCursor(t *testing.T) {
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 1}, {ID: 2}}

	updated, _ := sendKey(t, model, key('j'))

	assert.Equal(t, 1, updated.meetingState.cursor)
	assert.Zero(t, updated.cursor, "email cursor remains unchanged")
}

func TestMeetingModeIgnoresMutationKeys(t *testing.T) {
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 1}}

	for _, keyMsg := range []tea.KeyPressMsg{
		{Code: ' '},
		{Code: 'S', Text: "S"},
		{Code: 'd', Text: "d"},
		{Code: 'D', Text: "D"},
		{Code: 'x', Text: "x"},
	} {
		updated, cmd := sendKey(t, model, keyMsg)
		assert.Nil(t, cmd, "key %q must not start a mutation", keyMsg.String())
		assert.Equal(t, modalNone, updated.modal, "key %q must not open a mutation modal", keyMsg.String())
		assert.Empty(t, updated.selection.messageIDs, "key %q must not select messages", keyMsg.String())
	}
}

func TestMeetingModeOpensSourceSelector(t *testing.T) {
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "user@example.com"},
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
	).Build()
	model.mode = modeMeetings

	updated, cmd := sendKey(t, model, key('A'))

	assert.Nil(t, cmd)
	assert.Equal(t, modalAccountSelector, updated.modal)
	assert.Len(t, updated.selectableAccounts(), 1)
}

func TestMeetingDetailFlowRestoresListPosition(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 1}, {ID: 2, Subject: "Planning"}}
	model.meetingState.cursor = 1

	openedModel, cmd := sendKey(t, model, keyEnter())

	assert.Equal(meetingLevelDetail, openedModel.meetingState.level)
	assert.NotNil(cmd)
	requestID := openedModel.meetingState.detailRequestID

	loadedModel, _ := openedModel.Update(meetingDetailLoadedMsg{
		detail:    &query.MessageDetail{ID: 2, Subject: "Planning", BodyText: "Transcript"},
		requestID: requestID,
	})
	loaded, ok := loadedModel.(Model)
	require.True(ok)
	require.NotNil(loaded.meetingState.detail)

	returned, _ := sendKey(t, loaded, keyEsc())

	assert.Equal(meetingLevelList, returned.meetingState.level)
	assert.Equal(1, returned.meetingState.cursor)
}

func TestMeetingDetailExitInvalidatesPendingLoad(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.loading = true
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detailRequestID = 5
	model.meetingState.detailLoading = true

	returned, _ := sendKey(t, model, keyEsc())

	assert.Equal(meetingLevelList, returned.meetingState.level)
	assert.Greater(returned.meetingState.detailRequestID, uint64(5))
	assert.False(returned.meetingState.detailLoading)
	assert.False(returned.loading)

	returned = sendMsg(t, returned, meetingDetailLoadedMsg{
		detail:    &query.MessageDetail{ID: 2, Subject: "Stale detail"},
		requestID: 5,
	})
	assert.Nil(returned.meetingState.detail)
}

func TestMeetingDetailFindJumpsToTranscriptMatch(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithSize(80, 12).Build()
	model.mode = modeMeetings
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = &query.MessageDetail{
		Subject:  "Planning",
		BodyText: "first line\nsecond line\nneedle in transcript\nlast line",
	}

	searching, focusCmd := sendKey(t, model, key('/'))
	assert.True(searching.meetingState.detailSearchActive)
	assert.NotNil(focusCmd)
	searching.meetingState.detailSearchInput.SetValue("needle")

	matched, _ := sendKey(t, searching, keyEnter())

	assert.Equal("needle", matched.meetingState.detailSearchQuery)
	assert.NotEmpty(matched.meetingState.detailSearchMatches)
	assert.Positive(matched.meetingState.detailScroll)
}

func TestMeetingDetailScrollingClampsAtRenderedMaximum(t *testing.T) {
	newModel := func() Model {
		model := NewBuilder().WithSize(40, 12).Build()
		model.mode = modeMeetings
		model.meetingState.level = meetingLevelDetail
		model.meetingState.detail = &query.MessageDetail{
			Subject:  "Planning",
			BodyText: strings.Repeat("Transcript line with enough text to wrap.\n", 20),
		}
		return model
	}

	for _, test := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{name: "down", key: keyDown()},
		{name: "page down", key: tea.KeyPressMsg{Code: tea.KeyPgDown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := newModel()
			maxScroll := max(len(model.meetingDetailLines())-model.detailPageSize(), 0)
			require.Positive(t, maxScroll)

			for range maxScroll + 20 {
				model, _ = sendKey(t, model, test.key)
			}

			assert.Equal(t, maxScroll, model.meetingState.detailScroll)
		})
	}
}

func TestMeetingDetailResizeClampsScrollAndRecomputesFindMatches(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := NewBuilder().WithSize(80, 12).Build()
	model.mode = modeMeetings
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = &query.MessageDetail{
		Subject: "Planning",
		BodyText: strings.Repeat("context before the search result ", 8) +
			"needle appears after text that wraps differently",
	}
	model.meetingState.detailSearchQuery = "needle"
	model.findMeetingDetailMatches()
	require.NotEmpty(model.meetingState.detailSearchMatches)
	wideMatch := model.meetingState.detailSearchMatches[0]
	model.meetingState.detailScroll = 1000

	resized := resizeModel(t, model, 28, 12)
	lines := plainMarkdownLines(resized.meetingDetailLines())
	expectedMatches := make([]int, 0, 1)
	for index, line := range lines {
		if strings.Contains(strings.ToLower(line), "needle") {
			expectedMatches = append(expectedMatches, index)
		}
	}
	require.NotEmpty(expectedMatches)
	assert.NotEqual(wideMatch, expectedMatches[0], "test fixture must rewrap the match")
	assert.Equal(expectedMatches, resized.meetingState.detailSearchMatches)
	maxScroll := max(len(lines)-resized.detailPageSize(), 0)
	assert.LessOrEqual(resized.meetingState.detailScroll, maxScroll)
}

func TestMeetingDetailFindIgnoresMarkdownANSISequences(t *testing.T) {
	forceColorProfile(t)
	model := NewBuilder().WithSize(80, 12).Build()
	model.mode = modeMeetings
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = &query.MessageDetail{
		Subject:  "Planning",
		BodyText: "alpha\n\nbeta",
	}
	model.markdownCache = newMarkdownCache(true, false)
	model.meetingState.detailSearchQuery = "38"

	model.findMeetingDetailMatches()

	assert.Empty(t, model.meetingState.detailSearchMatches)
}

func TestMeetingDetailNavigationRecomputesFindMatches(t *testing.T) {
	model := NewBuilder().Build()
	model.mode = modeMeetings
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detailRequestID = 5
	model.meetingState.detailSearchQuery = "needle"

	updatedModel, _ := model.Update(meetingDetailLoadedMsg{
		detail:    &query.MessageDetail{Subject: "Next", BodyText: "new needle occurrence"},
		requestID: 5,
	})
	updated, ok := updatedModel.(Model)
	require.True(t, ok)

	assert.NotEmpty(t, updated.meetingState.detailSearchMatches)
}

func TestModeKeyReachesMeetings(t *testing.T) {
	t.Run("skips unavailable texts", func(t *testing.T) {
		model := NewBuilder().Build()
		model.textEngine = nil

		updated, _, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})

		assert.True(t, handled)
		assert.Equal(t, modeMeetings, updated.mode)
	})

	t.Run("cycles after texts", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modeTexts

		updated, _, handled := model.handleGlobalKeys(tea.KeyPressMsg{Code: 'm', Text: "m"})

		assert.True(t, handled)
		assert.Equal(t, modeMeetings, updated.mode)
	})
}

func TestOmiMeetingAccounts(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithAccounts(query.AccountInfo{ID: 11, SourceType: "omi", Identifier: "omi-work"}).WithSize(100, 24).Build()
	accounts := model.meetingAccounts()
	require.Len(t, accounts, 1)
	assert.Equal("omi-work", accounts[0].Identifier)
	assert.Equal("Omi", model.meetingSourceLabel(11))
	sourceID := int64(11)
	model.meetingState.sourceID = &sourceID
	assert.Contains(stripANSI(model.meetingHeaderView()), "[Meetings] - Omi")
}
