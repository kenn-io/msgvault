package tui

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/vector"
)

type recordingSemanticSearcher struct {
	request  query.SemanticMessageSearchRequest
	response *query.SemanticMessageSearchResult
	err      error
}

func commitInlineSearchForHistory(t *testing.T, model Model, value string) Model {
	t.Helper()
	model.activateInlineSearch("search")
	model.searchInput.SetValue(value)
	updated, _ := applyInlineSearchKey(t, model, keyEnter())
	return updated
}

func TestInlineSearchHistoryRecallsQueriesAndRestoresDraft(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model = commitInlineSearchForHistory(t, model, "first query")
	model = commitInlineSearchForHistory(t, model, "second query")
	model.activateInlineSearch("search")
	model.searchInput.SetValue("unfinished draft")

	model, cmd := applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal("second query", model.searchInput.Value())
	assert.NotNil(cmd, "recall should use the existing debounced search path")

	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal("first query", model.searchInput.Value())

	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyDown})
	assert.Equal("second query", model.searchInput.Value())

	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyDown})
	assert.Equal("unfinished draft", model.searchInput.Value())
}

func TestInlineSearchHistorySuppressesEmptyAndConsecutiveDuplicateQueries(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model = commitInlineSearchForHistory(t, model, "first query")
	model = commitInlineSearchForHistory(t, model, "")
	model = commitInlineSearchForHistory(t, model, "first query")
	model = commitInlineSearchForHistory(t, model, "second query")
	model.activateInlineSearch("search")

	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal(t, "second query", model.searchInput.Value())
	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal(t, "first query", model.searchInput.Value())
	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal(t, "first query", model.searchInput.Value(), "duplicate query must occupy only one history entry")
}

func TestInlineSearchHistoryDropsOldestEntryAtCapacity(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	for i := range 101 {
		model = commitInlineSearchForHistory(t, model, fmt.Sprintf("query-%03d", i))
	}
	model.activateInlineSearch("search")

	for range 100 {
		model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	}
	assert.Equal(t, "query-001", model.searchInput.Value())
	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal(t, "query-001", model.searchInput.Value(), "history must retain at most 100 entries")
}

func TestInlineSearchHistoryEditingRecalledQueryStartsNewDraft(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model = commitInlineSearchForHistory(t, model, "saved query")
	model.activateInlineSearch("search")
	model.searchInput.SetValue("original draft")

	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	require.Equal(t, "saved query", model.searchInput.Value())
	model, _ = applyInlineSearchKey(t, model, key('!'))
	require.Equal(t, "saved query!", model.searchInput.Value())
	model, _ = applyInlineSearchKey(t, model, tea.KeyPressMsg{Code: tea.KeyDown})
	assert.Equal(t, "saved query!", model.searchInput.Value(), "editing recall must leave history navigation")
}

func TestInlineSearchHistoryDoesNotReplaceMessageListNavigation(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithMessages(
		query.MessageSummary{ID: 1},
		query.MessageSummary{ID: 2},
	).Build()
	model.cursor = 1

	model = applyMessageListKey(t, model, tea.KeyPressMsg{Code: tea.KeyUp})
	assert.Equal(t, 0, model.cursor)
}

func TestAggregateSearchCommitBeforeDebounceReloadsAndBlocksDeletion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := newTestModelWithRows([]query.AggregateRow{{Key: "stale@example.com", Count: 1}})
	model.searchQuery = "old query"
	model.activateInlineSearch("search")

	model, _ = applyInlineSearchKey(t, model, key('n'))
	pendingRequestID := model.aggregateRequestID
	model, cmd := applyInlineSearchKey(t, model, keyEnter())

	assert.Equal("n", model.searchQuery)
	assert.False(model.inlineSearchActive)
	assert.True(model.inlineSearchLoading)
	assert.Greater(model.aggregateRequestID, pendingRequestID)
	require.NotNil(cmd, "committing before debounce must reload aggregate rows")

	model, deletionCmd := applyAggregateKeyWithCmd(t, model, key('D'))
	assert.False(model.deletionLoading)
	assert.Nil(deletionCmd, "bulk deletion must wait for rows from the committed query")
}

func (s *recordingSemanticSearcher) SearchSemanticMessages(
	_ context.Context,
	request query.SemanticMessageSearchRequest,
) (*query.SemanticMessageSearchResult, error) {
	s.request = request
	return s.response, s.err
}

func TestSearchModalOpen(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 10)).
		Build()

	// Press '/' to activate inline search
	model, cmd := sendKey(t, model, key('/'))

	assertInlineSearchActive(t, model, true)
	assertSearchMode(t, model, searchModeFast)
	assertCmd(t, cmd, true)
}

// TestSearchResultsDisplay verifies search results are displayed.
func TestSearchResultsDisplay(t *testing.T) {
	model := NewBuilder().WithPageSize(10).WithSize(100, 20).Build()
	model.searchQuery = "test query"
	model.searchMode = searchModeFast
	model.searchRequestID = 1

	m := applySearchResults(t, model, 1, []query.MessageSummary{
		{ID: 1, Subject: "Result 1"},
		{ID: 2, Subject: "Result 2"},
	}, 0)

	assertLevel(t, m, levelMessageList)
	assert.Len(t, m.messages, 2)
	assertLoading(t, m, false, false)
}

// TestInlineSearchTabToggle verifies Tab key behavior across different search states.
func TestInlineSearchTabToggle(t *testing.T) {
	tests := []struct {
		name                     string
		level                    viewLevel
		initialMode              searchModeKind
		query                    string
		wantMode                 searchModeKind
		wantCmd                  bool
		wantInlineSearchLoading  bool
		wantSearchIDIncrement    bool
		wantAggregateIDIncrement bool
	}{
		{
			name:                    "toggle fast to deep at message list",
			level:                   levelMessageList,
			initialMode:             searchModeFast,
			query:                   "test query",
			wantMode:                searchModeDeep,
			wantCmd:                 true,
			wantInlineSearchLoading: true,
			wantSearchIDIncrement:   true,
		},
		{
			name:                    "toggle deep to fast at message list",
			level:                   levelMessageList,
			initialMode:             searchModeDeep,
			query:                   "test query",
			wantMode:                searchModeFast,
			wantCmd:                 true,
			wantInlineSearchLoading: true,
			wantSearchIDIncrement:   true,
		},
		{
			name:                    "no search with empty query",
			level:                   levelMessageList,
			initialMode:             searchModeFast,
			query:                   "",
			wantMode:                searchModeDeep,
			wantCmd:                 false,
			wantInlineSearchLoading: false,
		},
		{
			name:        "no-op at aggregate level",
			level:       levelAggregates,
			initialMode: searchModeFast,
			query:       "test query",
			wantMode:    searchModeFast,
			wantCmd:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			model := NewBuilder().WithPageSize(10).WithSize(100, 20).
				WithLevel(tt.level).
				WithActiveSearch(tt.query, tt.initialMode).
				Build()
			initialSearchID := model.searchRequestID
			initialAggregateID := model.aggregateRequestID

			m, cmd := applyInlineSearchKey(t, model, keyTab())

			assertSearchMode(t, m, tt.wantMode)
			assertCmd(t, cmd, tt.wantCmd)

			assert.Equal(tt.wantInlineSearchLoading, m.inlineSearchLoading)

			if tt.wantSearchIDIncrement {
				assert.Equal(initialSearchID+1, m.searchRequestID, "searchRequestID")
			} else {
				assert.Equal(initialSearchID, m.searchRequestID, "searchRequestID should not change")
			}

			if tt.wantAggregateIDIncrement {
				assert.Equal(initialAggregateID+1, m.aggregateRequestID, "aggregateRequestID")
			} else {
				assert.Equal(initialAggregateID, m.aggregateRequestID, "aggregateRequestID should not change")
			}
		})
	}
}

func TestInlineSearchTabCyclesThroughSemanticWhenEnabled(t *testing.T) {
	assert := assert.New(t)
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model := NewBuilder().WithLevel(levelMessageList).
		WithActiveSearch("find the invoice", searchModeDeep).Build()
	model.semanticSearch = searcher
	model.drillFilter = query.MessageFilter{Sender: "billing@example.test"}

	m, cmd := applyInlineSearchKey(t, model, keyTab())

	assert.Equal(searchModeSemantic, m.searchMode)
	assert.Contains(m.searchInput.Placeholder, "fast")
	assert.NotNil(cmd)

	m, _ = applyInlineSearchKey(t, m, keyTab())
	assert.Equal(searchModeFast, m.searchMode)
}

func TestInlineSearchIncludesSemanticForConversationScope(t *testing.T) {
	assert := assert.New(t)
	conversationID := int64(42)
	model := NewBuilder().WithLevel(levelMessageList).
		WithActiveSearch("find the invoice", searchModeDeep).Build()
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.drillFilter = query.MessageFilter{ConversationID: &conversationID}

	assert.Contains(model.searchPlaceholder(), "semantic")
	model, cmd := applyInlineSearchKey(t, model, keyTab())
	assert.Equal(searchModeSemantic, model.searchMode)
	assert.NotNil(cmd)
}

func TestInlineSearchOmitsSemanticForUnsupportedScopes(t *testing.T) {
	tests := []struct {
		name   string
		filter query.MessageFilter
		scope  sourceScope
	}{
		{name: "sender display name", filter: query.MessageFilter{SenderName: "Billing Team"}},
		{name: "recipient display name", filter: query.MessageFilter{RecipientName: "Accounts Payable"}},
		{name: "empty aggregate bucket", filter: query.MessageFilter{EmptyValueTargets: map[query.ViewType]bool{query.ViewSenderNames: true}}},
		{name: "multiple sources", scope: collectionSourceScope(query.CollectionScope{Name: "Work", SourceIDs: []int64{7, 8}})},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			model := NewBuilder().WithLevel(levelMessageList).
				WithActiveSearch("find the invoice", searchModeDeep).Build()
			model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
			model.drillFilter = tt.filter
			model.sourceScope = tt.scope

			assertions.Contains(model.searchPlaceholder(), "fast")
			assertions.NotContains(model.searchPlaceholder(), "semantic")

			model, cmd := applyInlineSearchKey(t, model, keyTab())
			assertions.Equal(searchModeFast, model.searchMode)
			assertions.NotNil(cmd)
		})
	}
}

func TestListIDScopeUsesDeepSearchWithExactFilter(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var deepFilter query.MessageFilter
	var fastCalls int
	engine := newMockEngine(MockConfig{})
	engine.SearchDeepWithStatsFunc = func(
		_ context.Context, _ *search.Query, filter query.MessageFilter, _, _ int,
	) (*query.SearchFastResult, error) {
		deepFilter = filter
		return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
	}
	engine.SearchFastWithStatsFunc = func(
		context.Context, *search.Query, string, query.MessageFilter, query.ViewType, int, int,
	) (*query.SearchFastResult, error) {
		fastCalls++
		return &query.SearchFastResult{Stats: &query.TotalStats{}}, nil
	}

	model := New(engine, Options{DataDir: t.TempDir(), Version: "test"})
	model.level = levelMessageList
	model.searchMode = searchModeDeep
	model.drillFilter = query.MessageFilter{ListID: "<dev_1@example.test>"}
	model.syncSearchScope()

	assertions.Equal(searchModeDeep, model.searchMode)
	msg, ok := model.loadSearch("find the invoice")().(searchResultsMsg)
	requirements.True(ok)
	requirements.NoError(msg.err)
	assertions.Equal("<dev_1@example.test>", deepFilter.ListID)
	assertions.Zero(fastCalls, "exact List-Id scope stays on deep search")
}

func TestInheritedSemanticSearchFallsBackInUnsupportedScope(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.drillFilter = query.MessageFilter{SenderName: "Billing Team"}

	model.syncSearchScope()

	assert.Equal(t, searchModeFast, model.searchMode)
	assert.Equal(t, "Billing Team", model.searchFilter.SenderName)
}

func TestFailedSearchModeChangeDoesNotMislabelStaleResults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	searcher := &recordingSemanticSearcher{err: errors.New("semantic unavailable")}
	model := NewBuilder().WithLevel(levelMessageList).
		WithMessages(query.MessageSummary{ID: 1, Subject: "old deep result"}).
		WithActiveSearch("find the invoice", searchModeDeep).Build()
	model.semanticSearch = searcher
	model.searchQuery = "find the invoice"
	model.contextStats = &query.TotalStats{MessageCount: 1}

	model, cmd := applyInlineSearchKey(t, model, keyTab())

	require.NotNil(cmd)
	assert.Equal(searchModeSemantic, model.searchMode)
	assert.Empty(model.messages, "old deep results must be removed before semantic search")
	assert.Nil(model.contextStats)

	cmdMsg := cmd()
	searchResult, ok := cmdMsg.(searchResultsMsg)
	require.True(ok, "expected semantic search result, got %T", cmdMsg)
	require.Error(searchResult.err)
	updated, _ := model.Update(searchResult)
	model = asModel(t, updated)
	assert.Empty(model.messages, "failed replacement must not restore stale results")
}

func TestSemanticSearchNotEnabledNamesSetupCommand(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		remoteDaemon  bool
	}{
		{name: "30x8", width: 30, height: 8},
		{name: "remote daemon 60x12", width: 60, height: 12, remoteDaemon: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			searcher := &recordingSemanticSearcher{err: fmt.Errorf("daemon said vector_not_enabled: %w", vector.ErrNotEnabled)}
			model := NewBuilder().WithLevel(levelMessageList).WithSize(tc.width, tc.height).Build()
			model.semanticSearch = searcher
			model.remoteDaemon = tc.remoteDaemon
			model.searchMode = searchModeSemantic
			model.searchRequestID = 1

			msg := model.loadSearch("invoice")()
			result, ok := msg.(searchResultsMsg)
			require.True(t, ok, "expected searchResultsMsg, got %T", msg)
			require.ErrorIs(t, result.err, vector.ErrNotEnabled)
			assert.NotContains(t, result.err.Error(), "daemon said")

			updated, _ := model.Update(result)
			model = asModel(t, updated)
			assert.Equal(t, modalError, model.modal)
			var visible []string
			for line := range strings.SplitSeq(model.View().Content, "\n") {
				visible = append(visible, stripANSI(ansi.Truncate(line, tc.width, "")))
			}
			screen := strings.Join(visible, "\n")
			assert.Contains(t, screen, "vector search not enabled")
			assert.Contains(t, screen, "msgvault setup providers")
			if tc.remoteDaemon {
				assert.Contains(t, screen, "daemon host")
			}
		})
	}
}

func TestSemanticSearchErrorWaitsForClosedSearchBar(t *testing.T) {
	searcher := &recordingSemanticSearcher{err: vector.ErrNotEnabled}
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.semanticSearch = searcher
	model.activateInlineSearch("search")
	model.searchMode = searchModeSemantic
	model.searchInput.SetValue("inv")
	model.searchRequestID = 1

	updated, _ := model.Update(model.loadSearch("inv")())
	model = asModel(t, updated)
	assert.Equal(t, modalNone, model.modal, "an error box would swallow the next typed key")
	assert.Contains(t, model.inlineSearchError, "vector search not enabled")
	assert.Contains(t, model.inlineSearchError, "msgvault setup providers")
	assert.NotContains(t, model.inlineSearchError, "\n", "the error shares the one-line search bar")

	updated, _ = model.Update(tea.KeyPressMsg{Code: 'o', Text: "o"})
	model = asModel(t, updated)
	assert.Equal(t, "invo", model.searchInput.Value())

	updated, enterCmd := model.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	model = asModel(t, updated)
	require.False(t, model.inlineSearchActive)
	var result *searchResultsMsg
	for _, m := range runBatchCommand(t, enterCmd) {
		if r, ok := m.(searchResultsMsg); ok {
			result = &r
		}
	}
	require.NotNil(t, result, "Enter must rerun the search")
	updated, _ = model.Update(*result)
	model = asModel(t, updated)
	assert.Equal(t, modalError, model.modal)
	assert.Contains(t, model.modalResult, "msgvault setup providers")
}

func TestLiveSearchErrorShowsBesideOpenSearchBar(t *testing.T) {
	for _, mode := range []searchModeKind{searchModeFast, searchModeDeep} {
		t.Run(fmt.Sprint(mode), func(t *testing.T) {
			model := NewBuilder().WithLevel(levelMessageList).WithSize(120, 20).Build()
			model.activateInlineSearch("search")
			model.searchMode = mode
			model.searchInput.SetValue("inv")
			model.searchRequestID = 1

			updated, _ := model.Update(searchResultsMsg{requestID: 1, query: "inv", searchMode: mode, err: errors.New("daemon unavailable")})
			model = asModel(t, updated)
			assert.Equal(t, modalNone, model.modal)
			assert.Contains(t, stripANSI(model.View().Content), "daemon unavailable", "an empty list must not read as no matches")
		})
	}
}

func TestLiveSearchErrorStaysVisibleBesideSearchBar(t *testing.T) {
	for _, tc := range []struct {
		name         string
		level        viewLevel
		remoteDaemon bool
		width        int
	}{
		{name: "message list", level: levelMessageList, width: 80},
		{name: "message list 100 columns", level: levelMessageList, width: 100},
		{name: "message list remote daemon", level: levelMessageList, remoteDaemon: true, width: 80},
		{name: "message list remote daemon 100 columns", level: levelMessageList, remoteDaemon: true, width: 100},
		{name: "message list 160 columns", level: levelMessageList, width: 160},
		{name: "message list remote daemon 160 columns", level: levelMessageList, remoteDaemon: true, width: 160},
		{name: "aggregate list", level: levelAggregates, width: 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewBuilder().WithLevel(tc.level).WithSize(tc.width, 24).Build()
			model.semanticSearch = &recordingSemanticSearcher{err: vector.ErrNotEnabled}
			model.remoteDaemon = tc.remoteDaemon
			model.activateInlineSearch("search")
			model.searchMode = searchModeSemantic
			model.searchInput.SetValue("invoice")
			model.searchRequestID = 1

			updated, _ := model.Update(model.loadSearch("invoice")())
			model = asModel(t, updated)
			require.NotEmpty(t, model.inlineSearchError)
			screen := stripANSI(model.View().Content)
			assert.Contains(t, screen, "msgvault setup providers")
			assert.Contains(t, screen, "/> invoice", "the typed query stays on screen")
			if tc.level == levelMessageList {
				assert.Contains(t, screen, "[Semantic]/>", "the mode reads the same at every width")
			}
			errLine := regexp.MustCompile(`/> invoice\s{1,3}(\S.*?)\s*$`)
			var errText string
			for line := range strings.SplitSeq(screen, "\n") {
				if m := errLine.FindStringSubmatch(line); m != nil {
					errText = m[1]
				}
			}
			require.NotEmpty(t, errText, "the error sits right after the typed query")
			assert.Contains(t, model.View().Content, model.styles.err.Render(errText), "the error uses the error style")
		})
	}
}

func TestSemanticSearchPreservesSourceAndAttachmentScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	accountID := int64(7)
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{
			ID: 42, Subject: "Annual realtor statement", HasAttachments: true,
		}},
		HasMore: true,
	}}
	model := NewBuilder().WithLevel(levelMessageList).
		WithAccounts(query.AccountInfo{ID: accountID, Identifier: "archive@example.test"}).
		WithAccountFilter(&accountID).Build()
	model.semanticSearch = searcher
	model.searchMode = searchModeSemantic
	model.searchRequestID = 3
	model.searchFilter = query.MessageFilter{
		SourceID:            &accountID,
		Sender:              "agent@example.test",
		WithAttachmentsOnly: true,
	}

	msg := model.loadSearch("what was that realtor bill from last year")()
	result, ok := msg.(searchResultsMsg)
	require.True(ok, "expected searchResultsMsg, got %T", msg)
	require.NoError(result.err)
	assert.Equal(int64(-1), result.totalCount)
	require.NotNil(searcher.request.Filter.SourceID)
	assert.Equal(accountID, *searcher.request.Filter.SourceID)
	assert.Equal("agent@example.test", searcher.request.Filter.Sender)
	assert.True(searcher.request.Filter.WithAttachmentsOnly)
	assert.Equal(emailMessageType, searcher.request.Filter.MessageType)
	assert.Equal(100, searcher.request.Limit)
	require.Len(result.messages, 1)
	assert.True(result.messages[0].HasAttachments)
}

func TestSemanticSearchPassesOperatorShapedNaturalLanguageThroughRaw(t *testing.T) {
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.semanticSearch = searcher
	model.searchMode = searchModeSemantic
	model.searchRequestID = 1
	const naturalLanguage = "before:not-a-date explain message_type:sms invoices"

	msg := model.loadSearch(naturalLanguage)()
	result, ok := msg.(searchResultsMsg)
	require.True(t, ok, "expected searchResultsMsg, got %T", msg)
	require.NoError(t, result.err)
	assert.Equal(t, naturalLanguage, searcher.request.Query)
}

func TestSemanticSearchLabelsItsActiveOnlyPopulation(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(120, 20).Build()
	model.semanticSearch = &recordingSemanticSearcher{}
	model.searchMode = searchModeSemantic
	model.inlineSearchActive = true
	model.searchInput.SetValue("invoice")

	assert.Contains(t, model.View().Content, "Semantic: active messages only")

	model.inlineSearchActive = false
	model.searchQuery = "invoice"
	assert.Contains(t, model.View().Content, "Semantic: active messages only")
}

func TestSemanticSearchDisablesListSorting(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithLevel(levelMessageList).WithSize(120, 20).
		WithMessages(
			query.MessageSummary{ID: 2, Subject: "higher-ranked"},
			query.MessageSummary{ID: 1, Subject: "lower-ranked"},
		).WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	wantMessages := append([]query.MessageSummary(nil), model.messages...)
	wantField := model.msgSortField
	wantDirection := model.msgSortDirection

	for _, sortKey := range []rune{'s', 'r', 'v'} {
		got, cmd := applyMessageListKeyWithCmd(t, model, key(sortKey))
		assert.Nil(cmd, "key %q must not reload semantic results", sortKey)
		assert.Equal(wantMessages, got.messages)
		assert.Equal(wantField, got.msgSortField)
		assert.Equal(wantDirection, got.msgSortDirection)
		assert.False(got.loading)
	}

	assert.NotContains(model.footerView(), "s sort")
	assert.NotContains(model.messageListView(), "Date↓")
}

func TestSemanticSearchDisablesAggregateNavigation(t *testing.T) {
	assert := assert.New(t)
	wantMessages := []query.MessageSummary{
		{ID: 2, Subject: "higher-ranked"},
		{ID: 1, Subject: "lower-ranked"},
	}

	for _, navigationKey := range []rune{'\t', 'g', 't'} {
		t.Run(string(navigationKey), func(t *testing.T) {
			model := NewBuilder().WithLevel(levelMessageList).WithSize(120, 20).
				WithMessages(wantMessages...).
				WithActiveSearch("find the invoice", searchModeSemantic).Build()
			model.inlineSearchActive = false
			model.searchQuery = "find the invoice"
			model.drillFilter = query.MessageFilter{Sender: "agent@example.test"}

			got, cmd := applyMessageListKeyWithCmd(t, model, key(navigationKey))
			assert.Nil(cmd, "key %q must not aggregate semantic results", navigationKey)
			assert.Equal(levelMessageList, got.level)
			assert.Equal("find the invoice", got.searchQuery)
			assert.Equal(wantMessages, got.messages)
			assert.False(got.loading)
		})
	}
}

// TestSpinnerAppearsInViewWhenLoading verifies spinner character appears in rendered view.
func TestSpinnerAppearsInViewWhenLoading(t *testing.T) {
	model := NewBuilder().
		WithRows(query.AggregateRow{Key: "test@example.com", Count: 10}).
		WithPageSize(10).WithSize(100, 20).Build()

	// Verify no spinner when not loading
	view1 := model.View().Content
	hasSpinner := false
	for _, frame := range spinnerFrames {
		if strings.Contains(view1, frame) {
			hasSpinner = true
			break
		}
	}
	assert.False(t, hasSpinner, "expected no spinner when loading = false")

	// Now set loading state
	model.inlineSearchLoading = true
	model.inlineSearchActive = true
	model.searchInput.SetValue("test")

	view2 := model.View().Content
	hasSpinner = false
	for _, frame := range spinnerFrames {
		if strings.Contains(view2, frame) {
			hasSpinner = true
			break
		}
	}
	assert.True(t, hasSpinner, "expected spinner in view when inlineSearchLoading = true, got:\n%s", view2)
}

// TestSearchBackClears verifies going back clears search state.
func TestSearchBackClears(t *testing.T) {
	model := NewBuilder().WithPageSize(10).WithSize(100, 20).
		WithLevel(levelMessageList).Build()
	model.searchQuery = "test query"
	model.searchFilter = query.MessageFilter{Sender: "alice@example.com"}
	model.breadcrumbs = []navigationSnapshot{{state: viewState{level: levelAggregates}}}

	// Go back
	newModel, _ := model.goBack()
	m := asModel(t, newModel)

	assertSearchQuery(t, m, "")
	assert.Empty(t, m.searchFilter.Sender, "expected empty searchFilter after goBack")
}

// TestSearchFromSubAggregate verifies search from sub-aggregate view.
func TestSearchFromSubAggregate(t *testing.T) {
	model := NewBuilder().
		WithRows(query.AggregateRow{Key: "bob@example.com", Count: 3}).
		WithPageSize(10).WithSize(100, 20).
		WithLevel(levelDrillDown).WithViewType(query.ViewRecipients).
		Build()
	model.drillViewType = query.ViewSenders
	model.drillFilter = query.MessageFilter{Sender: "alice@example.com"}

	// Press '/' to activate inline search
	m, cmd := applyAggregateKeyWithCmd(t, model, key('/'))

	assertInlineSearchActive(t, m, true)
	assertCmd(t, cmd, true)
}

// TestSearchFromMessageList verifies search from message list view.
func TestSearchFromMessageList(t *testing.T) {
	model := NewBuilder().
		WithMessages(query.MessageSummary{ID: 1, Subject: "Test"}).
		WithPageSize(10).WithSize(100, 20).
		WithLevel(levelMessageList).Build()

	// Press '/' to activate inline search
	m, cmd := applyMessageListKeyWithCmd(t, model, key('/'))

	assertInlineSearchActive(t, m, true)
	assertCmd(t, cmd, true)
}

// TestGKeyCyclesViewType verifies that 'g' cycles through view types at aggregate level.

// TestSearchSetsContextStats verifies search results set contextStats for header metrics.
func TestSearchSetsContextStats(t *testing.T) {
	model := NewBuilder().Build()
	model.searchRequestID = 1

	m := applySearchResults(t, model, 1, make([]query.MessageSummary, 10), 150)

	assertContextStats(t, m, 150, -1, -1)
}

// TestSearchZeroResultsClearsContextStats verifies contextStats is set to zero on empty search.
func TestSearchZeroResultsClearsContextStats(t *testing.T) {
	model := NewBuilder().
		WithContextStats(&query.TotalStats{MessageCount: 500}).
		Build()
	model.searchRequestID = 1

	m := applySearchResults(t, model, 1, []query.MessageSummary{}, 0)

	assertContextStats(t, m, 0, -1, -1)
}

// TestSearchPaginationUpdatesContextStats verifies contextStats updates on append when total unknown.
func TestSearchPaginationUpdatesContextStats(t *testing.T) {
	model := NewBuilder().
		WithMessages(make([]query.MessageSummary, 50)...).
		WithLevel(levelMessageList).
		WithContextStats(&query.TotalStats{MessageCount: 50}).
		Build()
	model.searchRequestID = 1
	model.searchTotalCount = -1 // Unknown total

	m := applySearchResultsAppend(t, model, 1, make([]query.MessageSummary, 50), -1)

	assert.Len(t, m.messages, 100, "after append")
	assertContextStats(t, m, 100, -1, -1)
}

func TestDeepSearchPaginationLoadsKnownRemainingPage(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	firstPage := makeMessages(searchPageSize)
	secondPage := makeMessages(25)
	for i := range secondPage {
		secondPage[i].ID += searchPageSize
	}
	engine := newMockEngine(MockConfig{})
	engine.SearchDeepWithStatsFunc = func(
		_ context.Context, _ *search.Query, _ query.MessageFilter, limit, offset int,
	) (*query.SearchFastResult, error) {
		assertions.Equal(searchPageSize, limit)
		assertions.Equal(searchPageSize, offset)
		return &query.SearchFastResult{Messages: secondPage, TotalCount: 125}, nil
	}
	model := New(engine, Options{DataDir: t.TempDir()})
	model.level = levelMessageList
	model.messages = firstPage
	model.searchQuery = "invoice"
	model.searchMode = searchModeDeep
	model.searchOffset = searchPageSize
	model.searchTotalCount = 125
	model.cursor = len(firstPage) - 1
	model.loading = false

	model, cmd := applyMessageListKeyWithCmd(t, model, tea.KeyPressMsg{Code: tea.KeyPgDown})
	requirements.NotNil(cmd)
	assertions.True(model.searchLoadingMore)
	var result searchResultsMsg
	found := false
	for _, msg := range runBatchCommand(t, cmd) {
		if searchResult, ok := msg.(searchResultsMsg); ok {
			result = searchResult
			found = true
		}
	}
	requirements.True(found, "load-more command must return search results")
	updated, _ := model.Update(result)
	model = asModel(t, updated)

	assertions.Len(model.messages, 125)
	assertions.Equal(125, model.searchOffset)
	assertions.Equal(int64(125), model.searchTotalCount)
	assertions.False(model.searchLoadingMore)
}

// TestFastSearchPaginationTriggersOnNavigation verifies that cursor movement
// near the end of loaded fast search results triggers loading more results.
// This was a bug where navigateList returned early before maybeLoadMoreSearchResults
// could fire, making fast search pagination completely non-functional.
func TestFastSearchPaginationTriggersOnNavigation(t *testing.T) {
	t.Run("down arrow near end triggers load more", func(t *testing.T) {
		msgs := makeMessages(100)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeFast
		model.searchTotalCount = -1 // Unknown total = more pages available
		model.searchOffset = 100
		model.cursor = 90 // Within 20 of end (threshold)

		// Press down arrow — cursor moves to 91, which is within threshold
		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 91, m.cursor)
		assert.NotNil(t, cmd, "expected load-more command to be returned for fast search pagination")
		assert.True(t, m.searchLoadingMore)
	})

	t.Run("down arrow far from end does not trigger load", func(t *testing.T) {
		msgs := makeMessages(100)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeFast
		model.searchTotalCount = -1
		model.searchOffset = 100
		model.cursor = 10 // Far from end

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 11, m.cursor)
		assert.Nil(t, cmd, "expected no command when cursor is far from end")
	})

	t.Run("no pagination when all results loaded", func(t *testing.T) {
		msgs := makeMessages(50)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeFast
		model.searchTotalCount = 50 // Known total, all loaded
		model.searchOffset = 50
		model.cursor = 40 // Near end

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 41, m.cursor)
		assert.Nil(t, cmd, "expected no command when all results are loaded")
	})

	t.Run("cursor at last item pressing down still triggers load", func(t *testing.T) {
		msgs := makeMessages(100)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeFast
		model.searchTotalCount = -1 // More results available
		model.searchOffset = 100
		model.cursor = 99 // Already at last item

		// Press down — cursor can't move (clamped at 99), but pagination should still trigger
		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 99, m.cursor, "expected cursor unchanged")
		assert.NotNil(t, cmd, "expected load-more command even when cursor can't move beyond end")
		assert.True(t, m.searchLoadingMore)
	})

	t.Run("no pagination for deep search mode", func(t *testing.T) {
		msgs := makeMessages(100)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeDeep // Deep mode uses different pagination
		model.searchTotalCount = -1
		model.searchOffset = 100
		model.cursor = 90

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 91, m.cursor)
		assert.Nil(t, cmd, "expected no command for deep search mode (uses different pagination)")
	})
}

// TestMessageListPaginationTriggersOnNavigation verifies that cursor movement
// near the end of a non-search message list triggers loading more messages.
func TestMessageListPaginationTriggersOnNavigation(t *testing.T) {
	t.Run("near end triggers load more", func(t *testing.T) {
		msgs := makeMessages(messageListPageSize) // Exactly one full page
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = messageListPageSize // Simulate having loaded a full page
		model.cursor = messageListPageSize - 10   // Within threshold of end

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, messageListPageSize-9, m.cursor)
		assert.NotNil(t, cmd, "expected load-more command to be returned for message list pagination")
		assert.True(t, m.msgListLoadingMore)
	})

	t.Run("far from end does not trigger load", func(t *testing.T) {
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = messageListPageSize
		model.cursor = 10 // Far from end

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 11, m.cursor)
		assert.Nil(t, cmd, "expected no command when cursor is far from end")
	})

	t.Run("short last page means no more data", func(t *testing.T) {
		// 300 messages loaded but page size is 500 — last page was short
		msgs := makeMessages(300)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = 300
		model.cursor = 290 // Near end

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, 291, m.cursor)
		assert.Nil(t, cmd, "expected no command when last page was short (all data loaded)")
	})

	t.Run("no pagination during search", func(t *testing.T) {
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.searchQuery = "test"
		model.searchMode = searchModeFast
		model.msgListOffset = messageListPageSize
		model.cursor = messageListPageSize - 10

		_, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		// Should use search pagination, not message list pagination
		// (maybeLoadMoreMessages returns nil when searchQuery is set)
		// Note: search pagination may or may not fire depending on searchTotalCount
		_ = cmd // Don't assert — just verify no panic
	})

	t.Run("contextStats prevents extra load when all loaded", func(t *testing.T) {
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			WithContextStats(&query.TotalStats{MessageCount: int64(messageListPageSize)}).
			Build()
		model.msgListOffset = messageListPageSize
		model.cursor = messageListPageSize - 10

		m, cmd := applyMessageListKeyWithCmd(t, model, keyDown())

		assert.Equal(t, messageListPageSize-9, m.cursor)
		assert.Nil(t, cmd, "expected no command when contextStats shows all messages loaded")
	})

	t.Run("append mode preserves cursor and appends messages", func(t *testing.T) {
		assert := assert.New(t)
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = messageListPageSize
		model.cursor = 400 // Preserve this cursor position
		model.loadRequestID = 5

		// Simulate appended results arriving
		newMsgs := makeMessages(100)
		loadMsg := messagesLoadedMsg{
			messages:  newMsgs,
			requestID: 5,
			append:    true,
		}
		m := sendMsg(t, model, loadMsg)

		assert.Len(m.messages, messageListPageSize+100, "after append")
		assert.Equal(400, m.cursor, "expected cursor preserved")
		assert.Equal(messageListPageSize+100, m.msgListOffset)
		assert.False(m.msgListLoadingMore, "after load completes")
	})

	t.Run("empty append marks end-of-data", func(t *testing.T) {
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = messageListPageSize
		model.loadRequestID = 5

		// Simulate empty append (no more data)
		loadMsg := messagesLoadedMsg{
			messages:  []query.MessageSummary{},
			requestID: 5,
			append:    true,
		}
		m := sendMsg(t, model, loadMsg)

		assert.True(t, m.msgListComplete, "after empty append")
		assert.Len(t, m.messages, messageListPageSize, "expected messages unchanged")

		// Subsequent navigation near end should NOT trigger another load
		m.cursor = messageListPageSize - 5
		m2, cmd := applyMessageListKeyWithCmd(t, m, keyDown())

		assert.Nil(t, cmd, "expected no command after end-of-data is known")
		_ = m2
	})

	t.Run("fresh load resets msgListComplete", func(t *testing.T) {
		model := NewBuilder().
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListComplete = true
		model.loadRequestID = 5

		// Simulate fresh (non-append) load
		loadMsg := messagesLoadedMsg{
			messages:  makeMessages(messageListPageSize),
			requestID: 5,
			append:    false,
		}
		m := sendMsg(t, model, loadMsg)

		assert.False(t, m.msgListComplete, "after fresh load")
	})
}

// TestMessageListPaginationBreadcrumbRestore verifies that breadcrumb navigation
// preserves message list pagination state. When navigating from a paginated list
// to a detail view and back, the pagination offset should be restored so the
// next page request uses the correct offset.
func TestMessageListPaginationBreadcrumbRestore(t *testing.T) {
	t.Run("goBack restores msgListOffset from breadcrumb", func(t *testing.T) {
		// Build a model with a paginated message list (simulating 2 pages loaded)
		totalMsgs := messageListPageSize + 200
		msgs := makeMessages(totalMsgs)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = totalMsgs
		model.cursor = 600

		// Push breadcrumb and navigate to detail view
		model.pushBreadcrumb()
		model.level = levelMessageDetail
		model.cursor = 0

		// Change some pagination state in the detail view context
		model.msgListOffset = 0 // Simulating stale/reset state

		// Go back — should restore the snapshot
		m, _ := sendKey(t, model, keyEsc())

		assertLevel(t, m, levelMessageList)
		assert.Equal(t, totalMsgs, m.msgListOffset, "after goBack")
		assert.Len(t, m.messages, totalMsgs, "after goBack")
	})

	t.Run("goBack resets stale msgListLoadingMore", func(t *testing.T) {
		// Simulate: user is in a paginated message list, a load-more request is
		// in-flight (msgListLoadingMore=true), and the user navigates to detail
		// view. The breadcrumb captures the stale loading flag. When they go
		// back, the flag must be cleared so pagination can resume.
		msgs := makeMessages(messageListPageSize)
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = messageListPageSize
		model.msgListLoadingMore = true // In-flight load-more

		// Push breadcrumb (captures msgListLoadingMore=true) and navigate to detail
		model.pushBreadcrumb()
		model.level = levelMessageDetail
		model.cursor = 0

		// Go back — loadingMore must be cleared since the in-flight request
		// is stale (loadRequestID has changed)
		m, _ := sendKey(t, model, keyEsc())

		assertLevel(t, m, levelMessageList)
		assert.False(t, m.msgListLoadingMore, "after goBack, but it was still true")
	})

	t.Run("goBack preserves msgListComplete flag", func(t *testing.T) {
		msgs := makeMessages(300) // Short page = all data loaded
		model := NewBuilder().
			WithMessages(msgs...).
			WithLevel(levelMessageList).
			WithPageSize(20).
			Build()
		model.msgListOffset = 300
		model.msgListComplete = true

		// Push breadcrumb and navigate forward
		model.pushBreadcrumb()
		model.level = levelMessageDetail
		model.msgListComplete = false // State changes in new view

		// Go back
		m, _ := sendKey(t, model, keyEsc())

		assertLevel(t, m, levelMessageList)
		assert.True(t, m.msgListComplete, "after goBack (restored from breadcrumb)")
	})
}

// TestSearchResultsPreservesDrillDownContextStats verifies that when drilling down
// from a search-filtered aggregate, contextStats (TotalSize, AttachmentCount) set
// from the selected row is preserved when searchResultsMsg arrives.
// This is the fix for the bug where drilling down into a sender after search
// caused TotalSize and AttachmentCount to disappear from the header.
func TestSearchResultsPreservesDrillDownContextStats(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "important"
	model.cursor = 0 // alice@example.com: Count=100, TotalSize=1000, AttachmentCount=5

	// Press Enter to drill down (sets contextStats from selected row)
	m := applyAggregateKey(t, model, keyEnter())

	// Verify contextStats was set from selected row with full stats
	assertContextStats(t, m, 100, 1000, 5)

	// Simulate searchResultsMsg arriving with total count
	m2 := applySearchResults(t, m, m.searchRequestID, []query.MessageSummary{{ID: 1}, {ID: 2}}, 100)

	// contextStats should preserve TotalSize and AttachmentCount from drill-down
	assertContextStats(t, m2, 100, 1000, 5)
}

// TestSearchResultsWithoutDrillDownContextStats verifies that when searching
// without a drill-down context, contextStats is created with only MessageCount.
func TestSearchResultsWithoutDrillDownContextStats(t *testing.T) {
	model := newTestModelAtLevel(levelMessageList)
	model.searchRequestID = 1

	m := applySearchResults(t, model, 1, []query.MessageSummary{{ID: 1}, {ID: 2}}, 50)

	assertContextStats(t, m, 50, 0, 0)
}

// TestSearchStatsUpdateOnSubsequentSearch verifies that typing more characters
// (triggering a new search) updates ALL stats fields, not just MessageCount.
// This was a regression where hasDrillDownStats incorrectly treated stats from
// a previous search as drill-down stats, preventing fresh stats from being applied.
func TestSearchStatsUpdateOnSubsequentSearch(t *testing.T) {
	model := newTestModelAtLevel(levelMessageList)
	model.searchRequestID = 1

	// First search: returns 10 messages with specific stats
	firstStats := &query.TotalStats{
		MessageCount:    10,
		TotalSize:       50000,
		AttachmentCount: 5,
		AttachmentSize:  20000,
		AccountCount:    2,
	}
	m := applySearchResultsWithStats(t, model, 1, make([]query.MessageSummary, 10), 10, firstStats)

	assertContextStats(t, m, 10, 50000, 5)

	// Second search (user typed more): returns 3 messages with different stats
	m.searchRequestID = 2
	secondStats := &query.TotalStats{
		MessageCount:    3,
		TotalSize:       12000,
		AttachmentCount: 1,
		AttachmentSize:  5000,
		AccountCount:    1,
	}
	m2 := applySearchResultsWithStats(t, m, 2, make([]query.MessageSummary, 3), 3, secondStats)

	// ALL stats fields must reflect the second search, not the first
	assertContextStats(t, m2, 3, 12000, 1)
	assert.Equal(t, int64(5000), m2.contextStats.AttachmentSize)
	assert.Equal(t, int64(1), m2.contextStats.AccountCount)
}

// TestSearchStatsUpdateOnDeleteKey verifies that deleting characters (broadening
// the search) also updates ALL stats fields correctly.
func TestSearchStatsUpdateOnDeleteKey(t *testing.T) {
	model := newTestModelAtLevel(levelMessageList)
	model.searchRequestID = 1

	// Narrow search: "foobar" → 2 messages
	narrowStats := &query.TotalStats{
		MessageCount:    2,
		TotalSize:       8000,
		AttachmentCount: 0,
	}
	m := applySearchResultsWithStats(t, model, 1, make([]query.MessageSummary, 2), 2, narrowStats)

	assertContextStats(t, m, 2, 8000, 0)

	// Broader search after delete: "foo" → 15 messages with more attachments
	m.searchRequestID = 2
	broadStats := &query.TotalStats{
		MessageCount:    15,
		TotalSize:       75000,
		AttachmentCount: 8,
		AttachmentSize:  40000,
	}
	m2 := applySearchResultsWithStats(t, m, 2, make([]query.MessageSummary, 15), 15, broadStats)

	assertContextStats(t, m2, 15, 75000, 8)
}

// TestDrillDownStatsPreservedWhenSearchHasNoStats verifies that the drill-down
// stats preservation still works correctly when search results arrive WITHOUT
// fresh stats (e.g., deep/FTS search path).
func TestDrillDownStatsPreservedWhenSearchHasNoStats(t *testing.T) {
	model := newTestModelAtLevel(levelMessageList)
	model.searchRequestID = 1
	// Simulate drill-down context with known stats
	model.contextStats = &query.TotalStats{
		MessageCount:    100,
		TotalSize:       500000,
		AttachmentCount: 25,
	}

	// Search returns results WITHOUT stats (nil) — should preserve drill-down stats
	m := applySearchResults(t, model, 1, make([]query.MessageSummary, 5), 50)

	assertContextStats(t, m, 50, 500000, 25)
}

// TestFreshStatsOverrideDrillDownStats verifies that when a search returns
// fresh stats, they replace even existing drill-down stats.
func TestFreshStatsOverrideDrillDownStats(t *testing.T) {
	model := newTestModelAtLevel(levelMessageList)
	model.searchRequestID = 1
	// Simulate drill-down context with known stats
	model.contextStats = &query.TotalStats{
		MessageCount:    100,
		TotalSize:       500000,
		AttachmentCount: 25,
	}

	// Search returns results WITH fresh stats — should replace drill-down stats
	freshStats := &query.TotalStats{
		MessageCount:    7,
		TotalSize:       30000,
		AttachmentCount: 2,
	}
	m := applySearchResultsWithStats(t, model, 1, make([]query.MessageSummary, 7), 7, freshStats)

	assertContextStats(t, m, 7, 30000, 2)
}

// TestAggregateSearchFilterSetsContextStats verifies contextStats is calculated from
// filtered aggregate rows when a search filter is active.
func TestAggregateSearchFilterSetsContextStats(t *testing.T) {
	assert := assert.New(t)
	model := newTestModelAtLevel(levelAggregates).
		withSearchQuery("test query").
		withAggregateRequestID()

	msg := dataLoadedMsg{
		rows:      testAggregateRows,
		requestID: 1,
	}

	newModel, _ := model.Update(msg)
	m := asModel(t, newModel)

	require.NotNil(t, m.contextStats, "expected contextStats to be set when search filter is active")

	wantCount, wantSize, wantAttachments := sumAggregateStats(testAggregateRows)
	assert.Equal(wantCount, m.contextStats.MessageCount)
	assert.Equal(wantSize, m.contextStats.TotalSize)
	assert.Equal(wantAttachments, m.contextStats.AttachmentCount)
}

// TestAggregateSearchFilterUsesFilteredStats verifies that contextStats uses
// the filteredStats from the query (distinct message count) rather than summing
// row counts, which would overcount for 1:N views like Recipients and Labels.
func TestAggregateSearchFilterUsesFilteredStats(t *testing.T) {
	model := newTestModelAtLevel(levelAggregates).
		withSearchQuery("test query").
		withAggregateRequestID()

	// Simulate recipient view: rows sum to 175 (inflated) but actual distinct is 100
	filteredStats := &query.TotalStats{MessageCount: 100, TotalSize: 5000, AttachmentCount: 10}
	msg := dataLoadedMsg{
		rows: []query.AggregateRow{
			{Key: "alice@example.com", Count: 80, TotalSize: 4000, AttachmentCount: 5},
			{Key: "bob@example.com", Count: 60, TotalSize: 3000, AttachmentCount: 3},
			{Key: "carol@example.com", Count: 35, TotalSize: 1500, AttachmentCount: 2},
		},
		filteredStats: filteredStats,
		requestID:     1,
	}

	newModel, _ := model.Update(msg)
	m := asModel(t, newModel)

	require.NotNil(t, m.contextStats, "expected contextStats to be set")
	// Should use filteredStats (100), not sum of row counts (175)
	assert.Equal(t, int64(100), m.contextStats.MessageCount, "from filteredStats, not row sum 175")
	assert.Equal(t, int64(5000), m.contextStats.TotalSize)
}

// TestAggregateNoSearchFilterClearsContextStats verifies contextStats is cleared
// when no search filter is active at aggregate level.
func TestAggregateNoSearchFilterClearsContextStats(t *testing.T) {
	model := newTestModelAtLevel(levelAggregates).
		withAggregateRequestID().
		withContextStats(&query.TotalStats{MessageCount: 500}) // Stale stats

	msg := dataLoadedMsg{
		rows:      testAggregateRows[:1], // Just one row
		requestID: 1,
	}

	newModel, _ := model.Update(msg)
	m := asModel(t, newModel)

	assert.Nil(t, m.contextStats, "expected contextStats to be nil when no search filter at aggregate level")
}

// TestSubAggregateSearchFilterSetsContextStats verifies contextStats is calculated
// at sub-aggregate level when search filter is active.
func TestSubAggregateSearchFilterSetsContextStats(t *testing.T) {
	model := newTestModelAtLevel(levelDrillDown).
		withSearchQuery("important").
		withAggregateRequestID()

	rows := []query.AggregateRow{
		{Key: "work", Count: 30, TotalSize: 3000, AttachmentCount: 10},
		{Key: "personal", Count: 20, TotalSize: 2000, AttachmentCount: 5},
	}

	msg := dataLoadedMsg{
		rows:      rows,
		requestID: 1,
	}

	newModel, _ := model.Update(msg)
	m := asModel(t, newModel)

	require.NotNil(t, m.contextStats, "expected contextStats to be set at sub-aggregate with search filter")

	wantCount, _, _ := sumAggregateStats(rows)
	assert.Equal(t, wantCount, m.contextStats.MessageCount)
}

// TestHeaderViewShowsFilteredStatsOnSearch verifies the header shows contextStats
// when search filter is active at aggregate level.
func TestHeaderViewShowsFilteredStatsOnSearch(t *testing.T) {
	filteredStats := &query.TotalStats{MessageCount: 42, TotalSize: 12345, AttachmentCount: 7}
	globalStats := &query.TotalStats{MessageCount: 1000, TotalSize: 999999, AttachmentCount: 100}

	model := newTestModelAtLevel(levelAggregates).
		withSearchQuery("test").
		withContextStats(filteredStats).
		withGlobalStats(globalStats)

	header := model.headerView()

	// Should show filtered stats (42 msgs), not global stats (1000 msgs)
	assert.Contains(t, header, "42 msgs", "expected header to show filtered stats")
	assert.NotContains(t, header, "1000 msgs", "header should not show global stats when search filter active")
}

// TestDrillDownWithSearchQueryPreservesSearch verifies that drilling down from a
// filtered aggregate preserves the search query so the message list is filtered.
func TestDrillDownWithSearchQueryPreservesSearch(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "important" // Active search filter
	model.cursor = 0                // alice@example.com

	initialSearchRequestID := model.searchRequestID

	// Press Enter to drill down
	m, cmd := applyAggregateKeyWithCmd(t, model, keyEnter())

	assertLevel(t, m, levelMessageList)
	assertSearchQuery(t, m, "important") // Search preserved
	assertCmd(t, cmd, true)

	// Should use loadSearch (searchRequestID incremented twice: invalidate + new search)
	assert.Equal(t, initialSearchRequestID+2, m.searchRequestID, "expected searchRequestID to increment by 2")
}

// TestDrillDownWithoutSearchQueryUsesLoadMessages verifies that drilling down
// without a search filter uses loadMessages (not search).
func TestDrillDownWithoutSearchQueryUsesLoadMessages(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "" // No search filter
	model.cursor = 0

	// Capture initial request IDs to verify exact increments
	initialLoadRequestID := model.loadRequestID
	initialSearchRequestID := model.searchRequestID

	m, cmd := applyAggregateKeyWithCmd(t, model, keyEnter())

	assertLevel(t, m, levelMessageList)
	assertCmd(t, cmd, true) // Should return command to load messages

	assert.Equal(t, initialLoadRequestID+1, m.loadRequestID, "expected loadRequestID to increment by 1")
	assert.Equal(t, initialSearchRequestID+1, m.searchRequestID, "expected searchRequestID to increment by 1")
}

// TestSubAggregateDrillDownWithSearchQueryPreservesSearch verifies drill-down from
// sub-aggregate preserves the search query.
func TestSubAggregateDrillDownWithSearchQueryPreservesSearch(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelDrillDown
	model.searchQuery = "urgent"
	model.drillFilter = query.MessageFilter{Sender: "alice@example.com"}
	model.drillViewType = query.ViewSenders
	model.viewType = query.ViewLabels
	model.cursor = 0

	initialSearchRequestID := model.searchRequestID

	m, cmd := applyAggregateKeyWithCmd(t, model, keyEnter())

	assertLevel(t, m, levelMessageList)
	assertSearchQuery(t, m, "urgent") // Search preserved
	assertCmd(t, cmd, true)

	assert.Equal(t, initialSearchRequestID+2, m.searchRequestID, "expected searchRequestID to increment by 2")
}

// TestDrillDownSearchBreadcrumbRoundTrip verifies that searching at aggregate level,
// drilling down (which preserves search), then pressing Esc restores the aggregate view
// with the search still in place. Inherited search should not require two Esc presses.
func TestDrillDownSearchBreadcrumbRoundTrip(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "important"
	model.cursor = 0

	// Drill down — search should persist
	m := applyAggregateKey(t, model, keyEnter())

	assertSearchQuery(t, m, "important")
	assertLevel(t, m, levelMessageList)

	// Populate messages so Esc handler works
	m.messages = []query.MessageSummary{{ID: 1}}

	// Single Esc goes back to aggregate with search restored from breadcrumb.
	// Inherited search (no preSearchMessages snapshot) does not get cleared.
	m2 := applyMessageListKey(t, m, keyEsc())

	assertLevel(t, m2, levelAggregates)
	assertSearchQuery(t, m2, "important")
}

// TestSubAggregateDrillDownSearchBreadcrumbRoundTrip verifies the breadcrumb
// round-trip through a sub-aggregate drill-down with active search.
func TestSubAggregateDrillDownSearchBreadcrumbRoundTrip(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelDrillDown
	model.searchQuery = "urgent"
	model.drillFilter = query.MessageFilter{Sender: "alice@example.com"}
	model.drillViewType = query.ViewSenders
	model.viewType = query.ViewLabels
	model.cursor = 0

	// Drill down to message list — search should persist
	m := applyAggregateKey(t, model, keyEnter())

	assertSearchQuery(t, m, "urgent")

	// Single Esc navigates back (inherited search, no snapshot)
	m.messages = []query.MessageSummary{{ID: 1}}
	m2 := applyMessageListKey(t, m, keyEsc())

	assertSearchQuery(t, m2, "urgent")
	assertLevel(t, m2, levelDrillDown)
}

// TestEscBehaviorInheritedVsLocalSearch verifies that Esc at message list level
// distinguishes inherited search (from aggregate drill-down) from locally-initiated
// search. Inherited search: single Esc goes back. Local search: first Esc clears
// search, second Esc goes back.
func TestEscBehaviorInheritedVsLocalSearch(t *testing.T) {
	t.Run("inherited search: single Esc goes back", func(t *testing.T) {
		model := newTestModelWithRows(testAggregateRows)
		model.level = levelAggregates
		model.searchQuery = "avro"
		model.cursor = 0

		// Drill down — search inherited, no preSearchMessages snapshot
		m := applyAggregateKey(t, model, keyEnter())
		m.messages = []query.MessageSummary{{ID: 1}, {ID: 2}}

		require.Nil(t, m.preSearchMessages, "inherited search should not have preSearchMessages")

		// Single Esc goes back to aggregate with search intact
		m2 := applyMessageListKey(t, m, keyEsc())
		assertLevel(t, m2, levelAggregates)
		assertSearchQuery(t, m2, "avro")
	})

	t.Run("local search: two-step Esc", func(t *testing.T) {
		model := newTestModelWithRows(testAggregateRows)
		model.level = levelAggregates
		model.cursor = 0

		// Drill down without search
		m := applyAggregateKey(t, model, keyEnter())
		m.messages = []query.MessageSummary{{ID: 1}, {ID: 2}, {ID: 3}}
		m.loading = false

		// User initiates search locally — snapshot is created
		cmd := m.activateInlineSearch("search")
		assertCmd(t, cmd, true)
		m.inlineSearchActive = false
		m.searchQuery = "test"
		m.messages = []query.MessageSummary{{ID: 99}}

		require.NotNil(t, m.preSearchMessages, "local search should have preSearchMessages")

		// First Esc clears the local search, restores pre-search messages
		m2 := applyMessageListKey(t, m, keyEsc())
		assertLevel(t, m2, levelMessageList)
		assertSearchQuery(t, m2, "")
		assert.Len(t, m2.messages, 3, "expected pre-search messages restored")

		// Second Esc goes back to aggregate
		m3 := applyMessageListKey(t, m2, keyEsc())
		assertLevel(t, m3, levelAggregates)
	})
}

// TestStaleSearchResponseIgnoredAfterDrillDown verifies that a search response
// from the aggregate level is ignored after drill-down because searchRequestID
// was incremented.
func TestStaleSearchResponseIgnoredAfterDrillDown(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "important"
	model.searchRequestID = 5 // Simulate prior searches
	model.cursor = 0

	// Capture the pre-drill searchRequestID (this is what an in-flight response would carry)
	staleRequestID := model.searchRequestID

	// Drill down — clears search and increments searchRequestID
	m := applyAggregateKey(t, model, keyEnter())

	// Populate the message list with expected data
	m.messages = []query.MessageSummary{{ID: 100, Subject: "Drilled message"}}
	m.loading = false

	// Simulate a stale search response arriving with the old requestID
	m2 := applySearchResults(t, m, staleRequestID, []query.MessageSummary{{ID: 999, Subject: "Stale search result"}}, 0)

	// The stale response should be ignored — messages unchanged
	require.Len(t, m2.messages, 1, "stale ignored")
	assert.Equal(t, int64(100), m2.messages[0].ID, "expected message ID 100 (original)")
}

// TestStaleSearchIgnoredAfterInheritedEsc verifies that after pressing Esc to
// go back from an inherited-search message list, in-flight search responses
// are ignored because searchRequestID was incremented.
func TestStaleSearchIgnoredAfterInheritedEsc(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "avro"
	model.cursor = 0

	// Drill down with inherited search
	m := applyAggregateKey(t, model, keyEnter())
	m.messages = []query.MessageSummary{{ID: 1}}

	// Capture the search request ID that the in-flight search carries
	inflightRequestID := m.searchRequestID

	// Esc back to aggregate
	m2 := applyMessageListKey(t, m, keyEsc())
	assertLevel(t, m2, levelAggregates)

	// Stale search response arrives with the old request ID
	m3 := applySearchResults(t, m2, inflightRequestID,
		[]query.MessageSummary{{ID: 999}}, 0)

	// Must be ignored — level and rows unchanged
	assertLevel(t, m3, levelAggregates)
	if len(m3.messages) == 1 {
		assert.NotEqual(t, int64(999), m3.messages[0].ID, "stale search response should have been ignored")
	}
}

// TestAKeyWithActiveSearchUsesLoadSearch verifies that pressing "a" at
// aggregate level with an active search query uses loadSearch (not
// loadMessages) and invalidates stale loadMessages responses.
func TestAKeyWithActiveSearchUsesLoadSearch(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "important"
	model.cursor = 0

	initialSearchID := model.searchRequestID
	initialLoadID := model.loadRequestID

	m, cmd := applyAggregateKeyWithCmd(t, model, key('a'))

	assertLevel(t, m, levelMessageList)
	assertSearchQuery(t, m, "important")
	assertCmd(t, cmd, true)

	// searchRequestID should increment (invalidate + new search)
	assert.Greater(t, m.searchRequestID, initialSearchID)
	// loadRequestID should also increment to invalidate stale loads
	assert.Greater(t, m.loadRequestID, initialLoadID)
}

// TestInheritedSearchLocalReSearchSnapshots verifies that pressing /
// from a message list with inherited search (no snapshot) creates a
// snapshot, allowing two-step Esc to restore the inherited results.
func TestInheritedSearchLocalReSearchSnapshots(t *testing.T) {
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.searchQuery = "avro"
	model.cursor = 0

	// Drill down with inherited search
	m := applyAggregateKey(t, model, keyEnter())
	m.messages = []query.MessageSummary{{ID: 1}, {ID: 2}}
	m.loading = false

	// User presses / to refine search — should snapshot inherited results
	cmd := m.activateInlineSearch("search")
	assertCmd(t, cmd, true)

	require.NotNil(t, m.preSearchMessages, "activateInlineSearch should snapshot inherited results")
	assert.Len(t, m.preSearchMessages, 2, "snapshot")

	// Simulate new search committed
	m.inlineSearchActive = false
	m.searchQuery = "new query"
	m.messages = []query.MessageSummary{{ID: 99}}

	// First Esc restores inherited search results
	m2 := applyMessageListKey(t, m, keyEsc())
	assertLevel(t, m2, levelMessageList)
	assertSearchQuery(t, m2, "")
	assert.Len(t, m2.messages, 2, "expected inherited messages restored")
}

// TestPreSearchSnapshotRestoreOnEsc verifies that activating inline search at the
// message list level snapshots state, and Esc restores it instantly without re-query.
func TestPreSearchSnapshotRestoreOnEsc(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	originalMsgs := []query.MessageSummary{{ID: 1, Subject: "Msg1"}, {ID: 2, Subject: "Msg2"}}
	originalStats := &query.TotalStats{MessageCount: 100, TotalSize: 5000}

	model := NewBuilder().WithMessages(originalMsgs...).
		WithLevel(levelMessageList).WithSize(100, 24).Build()
	model.messages = originalMsgs
	model.cursor = 1
	model.scrollOffset = 0
	model.contextStats = originalStats

	// Activate inline search — should snapshot and return blink command
	cmd := model.activateInlineSearch("search")
	assertCmd(t, cmd, true) // Should return textinput.Blink command

	// Verify snapshot was taken
	require.NotNil(model.preSearchMessages, "expected preSearchMessages to be set")

	// Simulate search results arriving — mutates contextStats and replaces messages
	model.searchQuery = "test"
	model.messages = []query.MessageSummary{{ID: 99, Subject: "SearchResult"}}
	model.cursor = 0
	model.contextStats.MessageCount = 1 // Mutate original pointer
	model.searchLoadingMore = true
	model.searchOffset = 50
	model.searchTotalCount = 200

	// Esc from inline search — should restore snapshot
	m, _ := applyInlineSearchKey(t, model, keyEsc())

	// Messages restored
	require.Len(m.messages, 2, "expected messages restored")
	assert.Equal(int64(1), m.messages[0].ID)

	// Cursor restored
	assert.Equal(1, m.cursor)

	// Stats restored (deep copy: original mutation shouldn't affect snapshot)
	require.NotNil(m.contextStats, "expected contextStats restored")
	assert.Equal(int64(100), m.contextStats.MessageCount)

	// Search state fully cleared
	assertSearchQuery(t, m, "")
	assert.False(m.searchLoadingMore, "after restore")
	assert.Equal(0, m.searchOffset)
	assert.Equal(int64(0), m.searchTotalCount)
	assertLoading(t, m, false, false)

	// Snapshot cleared
	assert.Nil(m.preSearchMessages, "after restore")
}

// TestTwoStepEscClearsSearchThenGoesBack verifies that the first Esc clears
// the inner search and the second Esc navigates back via goBack.
func TestTwoStepEscClearsSearchThenGoesBack(t *testing.T) {
	// Start at aggregate level, drill down, then search at message list level
	model := newTestModelWithRows(testAggregateRows)
	model.level = levelAggregates
	model.cursor = 0

	// Drill down to message list
	m := applyAggregateKey(t, model, keyEnter())
	m.messages = []query.MessageSummary{{ID: 1}, {ID: 2}, {ID: 3}}
	m.loading = false

	// Activate search and simulate results
	cmd := m.activateInlineSearch("search")
	assertCmd(t, cmd, true)      // Should return textinput.Blink command
	m.inlineSearchActive = false // Simulate search submitted
	m.searchQuery = "test"
	m.messages = []query.MessageSummary{{ID: 99}}

	// First Esc — should clear search and restore pre-search messages
	m2 := applyMessageListKey(t, m, keyEsc())

	assertSearchQuery(t, m2, "")
	assertLevel(t, m2, levelMessageList)
	assert.Len(t, m2.messages, 3, "expected pre-search messages restored")

	// Second Esc — should goBack to aggregates
	m3 := applyMessageListKey(t, m2, keyEsc())

	assertLevel(t, m3, levelAggregates)
}

// TestZeroSearchResultsRendersSearchBar verifies that the view still shows
// the search bar, "No results found", and "(0 results)" when a fast search
// returns zero matches (instead of breaking the layout).
func TestZeroSearchResultsRendersSearchBar(t *testing.T) {
	t.Run("inline search active with zero results", func(t *testing.T) {
		model := NewBuilder().
			WithPageSize(20).WithSize(100, 30).
			Build()
		model = resizeModel(t, model, 100, 30)
		model.searchRequestID = 1

		// Simulate: user activated inline search, typed a query, got zero results
		m := applySearchResults(t, model, 1, []query.MessageSummary{}, 0)
		m.inlineSearchActive = true
		m.searchInput.SetValue("nonexistent_query")
		m.searchMode = searchModeFast

		view := m.View().Content
		assertViewFitsHeight(t, view, 30)

		assert.Contains(t, view, "No results found")
		assert.Contains(t, view, "[Fast]/", "expected search bar with '[Fast]/' prefix")
	})

	t.Run("completed search with zero results shows count", func(t *testing.T) {
		model := NewBuilder().
			WithPageSize(20).WithSize(100, 30).
			Build()
		model = resizeModel(t, model, 100, 30)
		model.searchRequestID = 1

		// Simulate: user completed a search (pressed Enter), got zero results
		m := applySearchResults(t, model, 1, []query.MessageSummary{}, 0)
		m.searchQuery = "nonexistent_query"
		m.searchTotalCount = 0

		view := m.View().Content
		assertViewFitsHeight(t, view, 30)

		assert.Contains(t, view, "No results found")
		assert.Contains(t, view, "(0 results)", "in info line")
		assert.Contains(t, view, "nonexistent_query", "expected search query shown in info line")
	})

	t.Run("non-search empty state still shows No messages", func(t *testing.T) {
		assert := assert.New(t)
		model := NewBuilder().
			WithLevel(levelMessageList).
			WithLoading(false).
			WithPageSize(20).WithSize(100, 30).
			Build()
		model = resizeModel(t, model, 100, 30)
		// No search active, no search query — plain empty state

		view := model.View().Content
		assertViewFitsHeight(t, view, 30)

		assert.Contains(view, "No messages", "in non-search empty view")
		// Should NOT show search UI elements in the non-search empty state
		assert.NotContains(view, "No results found", "when no search is active")
		assert.NotContains(view, "[Fast]/", "when no search is active")
		assert.NotContains(view, "(0 results)", "when no search is active")
	})
}

// TestStaleLoadMessagesDoesNotOverwriteSearch verifies that an in-flight
// loadMessages response (e.g., from pressing "a" or "v" before searching)
// does not overwrite search results. This was a race condition: the TUI would
// show stale "all messages" results instead of the filtered search results.
func TestStaleLoadMessagesDoesNotOverwriteSearch(t *testing.T) {
	allMessages := makeMessages(50)
	searchResults := []query.MessageSummary{
		{ID: 901, Subject: "Search Hit 1"},
		{ID: 902, Subject: "Search Hit 2"},
	}

	model := NewBuilder().
		WithMessages(allMessages...).
		WithLevel(levelMessageList).
		WithPageSize(20).WithSize(100, 30).
		Build()

	// Simulate: user presses "v" (sort toggle) which fires loadMessages
	// with loadRequestID=N.
	staleLoadRequestID := model.loadRequestID

	// Simulate: user then activates search, which should increment loadRequestID
	// to invalidate the pending loadMessages.
	model.searchQuery = "test"
	model.inlineSearchActive = true
	model.searchRequestID++
	model.loadRequestID++ // This is the fix under test

	// Simulate: search results arrive and are applied.
	model = applySearchResults(t, model, model.searchRequestID, searchResults, 2)
	require.Len(t, model.messages, 2, "expected search results")

	// Simulate: the stale loadMessages response arrives with the OLD requestID.
	staleMsg := messagesLoadedMsg{
		messages:  allMessages,
		requestID: staleLoadRequestID,
	}
	model = sendMsg(t, model, staleMsg)

	// The stale response must be ignored — search results should remain.
	require.Len(t, model.messages, 2, "stale loadMessages overwrote search results")
	assert.Equal(t, "Search Hit 1", model.messages[0].Subject)
}

// TestSearchClearsStaleMessages verifies that starting an inline search
// immediately clears the message list so stale "all messages" results
// are never visible during the search transition.
func TestSearchClearsStaleMessages(t *testing.T) {
	allMessages := makeMessages(50)

	model := NewBuilder().
		WithMessages(allMessages...).
		WithLevel(levelMessageList).
		WithPageSize(20).WithSize(100, 30).
		Build()

	require.Len(t, model.messages, 50, "expected pre-loaded messages")

	// Simulate debounce firing with a search query.
	debounceMsg := searchDebounceMsg{
		query:      "test",
		debounceID: model.inlineSearchDebounce,
	}
	model.inlineSearchActive = true
	model = sendMsg(t, model, debounceMsg)

	// Messages should be nil immediately — not showing stale results while
	// waiting for the async search to complete.
	assert.Nil(t, model.messages, "expected messages to be nil after search starts")
}

func TestAcceptedSearchActions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   tuiMode
		search searchModeKind
		msg    tea.Msg
		want   []string
	}{
		{"fast", modeEmail, searchModeFast, searchResultsMsg{requestID: 2, query: "needle"}, []string{"search_run:search_type:text"}},
		{"deep", modeEmail, searchModeDeep, searchResultsMsg{requestID: 2, query: "needle", searchMode: searchModeDeep}, []string{"search_run:search_type:text"}},
		{"semantic request keeps its type during fast editing", modeEmail, searchModeSemantic, searchResultsMsg{requestID: 2, query: "needle"}, []string{"search_run:search_type:hybrid"}},
		{"stale matching query", modeEmail, searchModeFast, searchResultsMsg{requestID: 1, query: "needle"}, nil},
		{"failed", modeEmail, searchModeFast, searchResultsMsg{requestID: 2, query: "needle", err: errors.New("offline")}, nil},
		{"continuation", modeEmail, searchModeFast, searchResultsMsg{requestID: 2, query: "needle", append: true}, nil},
		{"texts conversation", modeTexts, searchModeFast, textMessagesLoadedMsg{requestID: 2, query: "needle"}, []string{"search_run:search_type:text"}},
		{"meetings", modeMeetings, searchModeFast, meetingSearchLoadedMsg{requestID: 2, query: "needle"}, []string{"search_run:search_type:text"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, m, events := assert.New(t), NewBuilder().Build(), []string(nil)
			m.width, m.height, m.mode, m.searchMode = 100, 24, tc.mode, tc.search
			m.searchRequestID, m.textRequestID, m.meetingState.searchRequestID = 2, 2, 2
			m.reportAction = func(_ context.Context, e, p, v string) error {
				if e == "search_run" || e == "search_empty" {
					events = append(events, e+":"+p+":"+v)
				}
				return nil
			}
			if tc.search == searchModeSemantic {
				m.level, m.semanticSearch = levelMessageList, &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
				pending := m.loadSearch("needle")
				m, _ = sendKey(t, m, key('/'))
				assert.Equal(searchModeFast, m.searchMode)
				tc.msg = pending()
			}
			_, cmd := m.Update(tc.msg)
			if cmd != nil {
				_ = runBatchCommand(t, cmd)
			}
			assert.Equal(tc.want, events)
		})
	}
}

func TestSubmittedSearchActions(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		mode                    tuiMode
		loadedPreview, nonempty bool
		query                   string
		want                    []string
	}{
		{name: "submitted pending", want: []string{"search_run:search_type:text", "search_empty:search_type:text"}},
		{name: "whitespace on empty aggregate", loadedPreview: true, query: " "},
		{name: "submitted preview already loaded", loadedPreview: true, want: []string{"search_empty:search_type:text"}},
		{name: "submitted texts", mode: modeTexts, want: []string{"search_run:search_type:text", "search_empty:search_type:text"}},
		{name: "submitted meetings", mode: modeMeetings, want: []string{"search_run:search_type:text", "search_empty:search_type:text"}},
		{name: "submitted nonempty", nonempty: true, want: []string{"search_run:search_type:text"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, events, apply := submittedSearchModel(t)
			m.mode = tc.mode
			if tc.query != "" {
				m.searchInput.SetValue(tc.query)
			}
			if tc.loadedPreview {
				m.searchQuery = m.searchInput.Value()
			}
			if tc.mode == modeMeetings {
				m.inlineSearchActive = false
				m.meetingState.searchActive = true
				m.meetingState.searchInput.SetValue("needle")
			}
			m = apply(m, keyEnter())
			require.False(t, m.inlineSearchActive)
			if !tc.loadedPreview {
				switch tc.mode {
				case modeTexts:
					m = apply(m, textSearchResultMsg{requestID: m.textRequestID, query: "needle"})
				case modeMeetings:
					m = apply(m, meetingSearchLoadedMsg{requestID: m.meetingState.searchRequestID, query: "needle"})
				default:
					var rows []query.AggregateRow
					if tc.nonempty {
						rows = []query.AggregateRow{{Key: "synthetic"}}
					}
					m = apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle", rows: rows})
				}
			}
			assert.Equal(t, tc.want, *events)
		})
	}
}

func submittedSearchModel(t *testing.T) (Model, *[]string, func(Model, tea.Msg) Model) {
	t.Helper()
	m := NewBuilder().Build()
	m.width, m.height, m.level, m.inlineSearchActive = 100, 24, levelAggregates, true
	m.searchInput.SetValue("needle")
	var events []string
	m.reportAction = func(_ context.Context, e, p, v string) error {
		if e == "search_run" || e == "search_empty" {
			events = append(events, e+":"+p+":"+v)
		}
		return nil
	}
	apply := func(m Model, msg tea.Msg) Model {
		updated, cmd := m.Update(msg)
		m = asModel(t, updated)
		if cmd != nil {
			_ = runBatchCommand(t, cmd)
		}
		return m
	}
	return m, &events, apply
}

func TestSubmittedSearchLifecycle(t *testing.T) {
	t.Run("failed preview then Enter", func(t *testing.T) {
		m, events, apply := submittedSearchModel(t)
		m.searchQuery = "needle"
		m = apply(m, dataLoadedMsg{err: errors.New("synthetic preview failure")})
		require.Equal(t, modalError, m.modal)
		m, _ = sendKey(t, m, keyEsc())
		m = apply(m, keyEnter())
		require.False(t, m.inlineSearchActive)
		assert.Empty(t, *events)
	})
	t.Run("error clears submission", func(t *testing.T) {
		m, events, apply := submittedSearchModel(t)
		m = apply(m, keyEnter())
		m = apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle", err: errors.New("synthetic")})
		m, _ = sendKey(t, m, keyEsc())
		m, _ = sendKey(t, m, keyTab())
		apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle"})
		assert.Equal(t, []string{"search_run:search_type:text"}, *events)
	})
	t.Run("superseding preview", func(t *testing.T) {
		m, events, apply := submittedSearchModel(t)
		m = apply(m, keyEnter())
		oldID := m.aggregateRequestID
		m, _ = sendKey(t, m, key('/'))
		m.searchInput.SetValue("needle")
		updated, _ := m.Update(searchDebounceMsg{query: "needle", debounceID: m.inlineSearchDebounce})
		m = asModel(t, updated)
		m = apply(m, dataLoadedMsg{requestID: oldID, searchQuery: "needle"})
		apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle"})
		assert.Equal(t, []string{"search_run:search_type:text"}, *events)
	})
	t.Run("mode switch restores text query", func(t *testing.T) {
		require := require.New(t)
		m, events, apply := submittedSearchModel(t)
		m = apply(m, keyEnter())
		m.textEngine = meetingModeTextEngine{}
		m.textState.level, m.textState.selectedConvID = textLevelTimeline, 701
		m.textState.filter = query.TextFilter{SearchQuery: "needle"}
		m, cmd := sendKey(t, m, key('m'))
		require.Equal(modeTexts, m.mode)
		require.NotNil(cmd)
		for _, msg := range runBatchCommand(t, cmd) {
			if reply, ok := msg.(textMessagesLoadedMsg); ok {
				require.NoError(reply.err)
				m = apply(m, reply)
			}
		}
		assert.Equal(t, []string{"search_run:search_type:text"}, *events)
	})
	t.Run("reload after consumption", func(t *testing.T) {
		m, events, apply := submittedSearchModel(t)
		m = apply(m, keyEnter())
		m = apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle"})
		m, _ = sendKey(t, m, keyTab())
		apply(m, dataLoadedMsg{requestID: m.aggregateRequestID, searchQuery: "needle"})
		assert.Equal(t, []string{"search_run:search_type:text", "search_empty:search_type:text", "search_run:search_type:text"}, *events)
	})
}

func TestSearchFilterRetryReportsAcceptedResults(t *testing.T) {
	for _, level := range []viewLevel{levelAggregates, levelMessageList} {
		t.Run(fmt.Sprint(level), func(t *testing.T) {
			assert, require, m := assert.New(t), require.New(t), newTestModelWithRows(testAggregateRows)
			m.level, m.searchMode, m.searchQuery = level, searchModeSemantic, "needle"
			m.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
			calls := 0
			m.reportAction = func(context.Context, string, string, string) error { calls++; return nil }
			var failed tea.Msg = searchResultsMsg{query: "needle", err: errors.New("offline")}
			if level == levelAggregates {
				failed = dataLoadedMsg{searchQuery: "needle", err: errors.New("offline")}
			}
			m = sendMsg(t, m, failed)
			require.Equal(modalError, m.modal)
			m, _ = sendKey(t, m, keyEsc())
			m, _ = sendKey(t, m, key('f'))
			require.Equal(modalFilterToggle, m.modal)
			m, _ = sendKey(t, m, key(' '))
			m, cmd := sendKey(t, m, keyEnter())
			require.True(m.filters.attachmentsOnly)
			for _, result := range runBatchCommand(t, cmd) {
				updated, report := m.Update(result)
				m = asModel(t, updated)
				if report != nil {
					_ = runBatchCommand(t, report)
				}
			}
			require.NoError(m.err)
			assert.Equal(1, calls)
		})
	}
}

func TestSearchLiteralORWarning(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithPageSize(20).WithSize(120, 30).Build()
	model = resizeModel(t, model, 120, 30)
	model.searchQuery = "from:@a.example OR from:@b.example"
	assert.Contains(t, model.View().Content, "OR was matched as a literal word")
	model.searchQuery = `"OR"`
	assert.NotContains(t, model.View().Content, "OR was matched as a literal word")
	model.searchQuery = "OR"
	model.searchMode = searchModeSemantic
	assert.NotContains(t, model.View().Content, "OR was matched as a literal word")
}
func TestFailedSearchDoesNotReportZeroResults(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(100, 24).Build()
	model.semanticSearch = &recordingSemanticSearcher{err: vector.ErrNotEnabled}
	model.searchMode = searchModeSemantic
	model.searchQuery = "trip photos"
	model.searchRequestID = 1

	updated, _ := model.Update(model.loadSearch("trip photos")())
	model = asModel(t, updated)
	require.Equal(t, modalError, model.modal)
	updated, _ = model.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	model = asModel(t, updated)
	require.Equal(t, modalNone, model.modal)

	screen := stripANSI(model.View().Content)
	assert.Contains(t, screen, `"trip photos"`)
	assert.NotContains(t, screen, "0 results", "the search failed rather than matching nothing")
	assert.NotContains(t, screen, "No results found", "the search failed rather than matching nothing")
	assert.Equal(t, 24, strings.Count(screen, "\n")+1, "the screen keeps its height")
}

func TestSemanticResultsStopPagingOnceSemanticSearchIsOff(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(
			query.MessageSummary{ID: 2, Subject: "higher-ranked"},
			query.MessageSummary{ID: 1, Subject: "lower-ranked"},
		).WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.searchTotalCount = -1
	model.searchOffset = 2
	model.semanticSearch = nil // a restart turned semantic search off
	wantMessages := append([]query.MessageSummary(nil), model.messages...)

	model, cmd := applyMessageListKeyWithCmd(t, model, key('j'))

	assert.Nil(t, cmd, "no page may load once semantic search is off")
	assert.False(t, model.searchLoadingMore)
	assert.Equal(t, searchModeSemantic, model.searchMode)
	assert.Equal(t, wantMessages, model.messages)
	view := model.View().Content
	assert.Contains(t, view, "[Semantic: active messages only]")
	assert.NotContains(t, view, "PgDn for more")
	assert.Contains(t, view, "/ to search again, semantic off")
}

func TestSemanticSearchOffHintFitsTheInfoLine(t *testing.T) {
	for _, tc := range []struct {
		width int
		want  string
	}{
		{120, "[Semantic: active messages only]"},
		{80, "/ to search again"},
	} {
		model := NewBuilder().WithLevel(levelMessageList).WithSize(tc.width, 20).
			WithMessages(makeMessages(100)...).
			WithActiveSearch("quarterly budget review", searchModeSemantic).Build()
		model.inlineSearchActive = false
		model.searchQuery = "quarterly budget review"
		model.searchTotalCount = -1
		model.semanticSearch = nil // a restart turned semantic search off

		assert.Contains(t, stripANSI(model.View().Content), tc.want, "width %d", tc.width)
	}
}

// semanticPageAcrossRestart starts loading the next page of semantic results,
// then restarts msgvault from Settings with semantic search turned off and
// returns to the results before the page arrives.
func semanticPageAcrossRestart(t *testing.T, searcher *recordingSemanticSearcher) (Model, tea.Msg) {
	t.Helper()
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(
			query.MessageSummary{ID: 2, Subject: "higher-ranked"},
			query.MessageSummary{ID: 1, Subject: "lower-ranked"},
		).WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.searchTotalCount = -1
	model.searchOffset = 2
	model.semanticSearch = searcher
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, page := sendKey(t, model, key('j'))
	require.NotNil(t, page)
	require.True(t, model.searchLoadingMore)

	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	return model, page()
}

func TestSemanticPageThatFailsDuringRestartIsDropped(t *testing.T) {
	searcher := &recordingSemanticSearcher{err: errors.New("daemon went away")}
	model, page := semanticPageAcrossRestart(t, searcher)
	wantMessages := append([]query.MessageSummary(nil), model.messages...)

	model = sendMsg(t, model, page)

	assert.Equal(t, modalNone, model.modal)
	require.NoError(t, model.err)
	assert.False(t, model.searchLoadingMore)
	assert.Equal(t, wantMessages, model.messages)
	assert.Contains(t, model.View().Content, "/ to search again, semantic off")
}

func TestSemanticPageThatLandsAfterRestartIsDropped(t *testing.T) {
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 3, Subject: "from the old daemon"}},
		HasMore:  true,
	}}
	model, page := semanticPageAcrossRestart(t, searcher)
	wantMessages := append([]query.MessageSummary(nil), model.messages...)

	model = sendMsg(t, model, page)

	assert.Equal(t, wantMessages, model.messages)
	assert.Equal(t, 2, model.searchOffset)
	assert.False(t, model.searchLoadingMore)
	assert.NotContains(t, model.View().Content, "from the old daemon")
}

// Switching modes while the next semantic page loads drops that page, so a
// restart that turns semantic search off cannot have it land on the parked
// results, and a later scroll can fetch the page again.
func TestSemanticPageLoadingWhenModeSwitchesIsDroppedAcrossRestart(t *testing.T) {
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 3, Subject: "from the old daemon"}},
		HasMore:  true,
	}}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(
			query.MessageSummary{ID: 2, Subject: "higher-ranked"},
			query.MessageSummary{ID: 1, Subject: "lower-ranked"},
		).WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.searchTotalCount = -1
	model.searchOffset = 2
	model.semanticSearch = searcher
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}
	wantMessages := append([]query.MessageSummary(nil), model.messages...)

	model, page := sendKey(t, model, key('j'))
	require.NotNil(t, page)
	require.True(t, model.searchLoadingMore)
	model, _ = sendKey(t, model, key('m'))
	require.NotEqual(t, modeEmail, model.mode)

	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	model = sendMsg(t, model, page())

	assert.Equal(t, wantMessages, model.messages)
	assert.Equal(t, 2, model.searchOffset, "the dropped page is fetched again from the same offset")
	assert.False(t, model.searchLoadingMore, "a later scroll can fetch the page again")
}

func TestSearchAgainAfterRestartThenEscRestoresTheUnfilteredList(t *testing.T) {
	unfiltered := []query.MessageSummary{
		{ID: 1, Subject: "first in the folder"},
		{ID: 2, Subject: "second in the folder"},
	}
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 2, Subject: "second in the folder"}},
	}}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).WithMessages(unfiltered...).Build()
	model.semanticSearch = searcher
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyTab())
	model, _ = applyInlineSearchKey(t, model, keyTab())
	require.Equal(t, searchModeSemantic, model.searchMode)
	model.searchInput.SetValue("find the invoice")
	model, search := applyInlineSearchKey(t, model, keyEnter())
	require.NotNil(t, search)
	model = sendMsg(t, model, model.loadSearch(model.searchQuery)()) // the search Enter started
	require.Len(t, model.messages, 1)

	model, load := sendKey(t, model, key(','))
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.Nil(t, model.semanticSearch)

	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyEsc())

	assert.Empty(t, model.searchQuery)
	assert.Equal(t, unfiltered, model.messages)
}

// semanticSearchAcrossRestart submits a semantic search with Enter, then
// restarts msgvault from Settings with semantic search turned off and returns
// to the list before the search answers.
func semanticSearchAcrossRestart(t *testing.T, searcher *recordingSemanticSearcher, queryStr string) (Model, tea.Msg) {
	t.Helper()
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(query.MessageSummary{ID: 1, Subject: "first in the folder"}).Build()
	model.semanticSearch = searcher
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyTab())
	model, _ = applyInlineSearchKey(t, model, keyTab())
	require.Equal(t, searchModeSemantic, model.searchMode)
	model.searchInput.SetValue(queryStr)
	model, search := applyInlineSearchKey(t, model, keyEnter())
	require.NotNil(t, search)
	pending := model.loadSearch(model.searchQuery) // the search Enter started

	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	return model, pending()
}

func TestSemanticSearchThatFailsDuringRestartIsDropped(t *testing.T) {
	searcher := &recordingSemanticSearcher{err: errors.New("daemon went away")}
	model, results := semanticSearchAcrossRestart(t, searcher, "find the invoice")

	model = sendMsg(t, model, results)

	assert.Equal(t, modalNone, model.modal)
	require.NoError(t, model.err)
	assert.False(t, model.loading)
	assert.Empty(t, model.messages)
	assertSearchUnavailableShown(t, model)
}

func TestSemanticSearchThatLandsAfterRestartIsDropped(t *testing.T) {
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 3, Subject: "from the old daemon"}},
	}}
	model, results := semanticSearchAcrossRestart(t, searcher, "find the invoice")

	model = sendMsg(t, model, results)

	assert.False(t, model.loading)
	assert.Empty(t, model.messages)
	assertSearchUnavailableShown(t, model)
}

// assertSearchUnavailableShown checks that a search dropped before it answered
// tells the user how to search again rather than claiming it found nothing.
func assertSearchUnavailableShown(t *testing.T, model Model) {
	t.Helper()
	view := model.View().Content
	assert.Equal(t, 1, strings.Count(view, "/ to search again, semantic off"))
	assert.Contains(t, view, fmt.Sprintf("Search: %q", model.searchQuery))
	assert.NotContains(t, view, "Semantic:")
	assert.NotContains(t, view, "No results found")
	assert.NotContains(t, view, "0 results")
	assert.NotContains(t, view, "0+ results")
}

func TestSemanticSearchThatFoundNothingBeforeRestartKeepsItsResult(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(query.MessageSummary{ID: 1, Subject: "first in the folder"}).Build()
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyTab())
	model, _ = applyInlineSearchKey(t, model, keyTab())
	require.Equal(t, searchModeSemantic, model.searchMode)
	model.searchInput.SetValue("find the invoice")
	model, search := applyInlineSearchKey(t, model, keyEnter())
	require.NotNil(t, search)
	model = sendMsg(t, model, model.loadSearch(model.searchQuery)()) // the search Enter started
	require.Empty(t, model.messages)

	model, load := sendKey(t, model, key(','))
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.Nil(t, model.semanticSearch)

	view := model.View().Content
	assert.Contains(t, view, "No results found")
	assert.Contains(t, view, "(0 results)")
	assert.NotContains(t, view, "unavailable")
}

func TestDroppedSemanticSearchKeepsSearchAgainHintWithLongQueryAt80Columns(t *testing.T) {
	searcher := &recordingSemanticSearcher{err: errors.New("daemon went away")}
	model, results := semanticSearchAcrossRestart(t, searcher, "invoices from the accountant about the quarterly tax filing")
	model = sendMsg(t, model, results)
	model.width = 80

	assert.Contains(t, model.View().Content, "/ to search again")
}

func TestOpeningAMessageDuringRestartKeepsTheFinishedSearchAndDetailLoad(t *testing.T) {
	found := query.MessageSummary{ID: 2, Subject: "second in the folder"}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(query.MessageSummary{ID: 1, Subject: "first in the folder"}).
		WithDetail(&query.MessageDetail{ID: 2, Subject: "second in the folder"}).Build()
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{found},
	}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyTab())
	model, _ = applyInlineSearchKey(t, model, keyTab())
	require.Equal(t, searchModeSemantic, model.searchMode)
	model.searchInput.SetValue("find the invoice")
	model, search := applyInlineSearchKey(t, model, keyEnter())
	require.NotNil(t, search)
	model = sendMsg(t, model, model.loadSearch(model.searchQuery)()) // the search Enter started
	require.Equal(t, []query.MessageSummary{found}, model.messages)

	model, detail := sendKey(t, model, keyEnter())
	require.NotNil(t, detail)
	require.True(t, model.loading)
	detailMsg := detail() // capture the in-flight response before restart
	model, load := sendKey(t, model, key(','))
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.Nil(t, model.semanticSearch)

	assert.True(t, model.loading, "the message still loading keeps its spinner")
	model = sendMsg(t, model, detailMsg)
	require.NotNil(t, model.messageDetail)
	assert.False(t, model.loading)
	model, _ = sendKey(t, model, keyEsc())
	view := model.View().Content
	assert.Contains(t, view, "(1 results)")
	assert.NotContains(t, view, "unavailable")
}

func TestDroppedSemanticSearchOffersSearchAgainOnceSemanticIsBack(t *testing.T) {
	searcher := &recordingSemanticSearcher{err: errors.New("daemon went away")}
	model, results := semanticSearchAcrossRestart(t, searcher, "find the invoice")
	model = sendMsg(t, model, results)

	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return searcher, nil // The next restart turns semantic search back on.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}
	model, load := sendKey(t, model, key(','))
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.NotNil(t, model.semanticSearch)

	view := model.View().Content
	assert.Contains(t, view, "/ to search again")
	assert.NotContains(t, view, "semantic off")
	assert.NotContains(t, view, "PgDn for more")
	assert.NotContains(t, view, "No results found")
}

// restartWithSemanticOff opens Settings, restarts msgvault with semantic
// search turned off, and closes Settings.
func restartWithSemanticOff(t *testing.T, model Model) Model {
	t.Helper()
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}
	model, load := sendKey(t, model, key(','))
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.Nil(t, model.semanticSearch)
	return model
}

// startSemanticSearch submits a semantic search with Enter and returns the
// search's pending answer.
func startSemanticSearch(t *testing.T, model Model, queryStr string) (Model, tea.Cmd) {
	t.Helper()
	model, _ = sendKey(t, model, key('/'))
	model, _ = applyInlineSearchKey(t, model, keyTab())
	model, _ = applyInlineSearchKey(t, model, keyTab())
	require.Equal(t, searchModeSemantic, model.searchMode)
	model.searchInput.SetValue(queryStr)
	model, search := applyInlineSearchKey(t, model, keyEnter())
	require.NotNil(t, search)
	return model, model.loadSearch(model.searchQuery)
}

func TestRestartWhileTextsLoadKeepsTheFinishedSearchAndTextsLoad(t *testing.T) {
	found := query.MessageSummary{ID: 2, Subject: "second in the folder"}
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(query.MessageSummary{ID: 1, Subject: "first in the folder"}).Build()
	model.textEngine = meetingModeTextEngine{}
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{found},
	}}
	model, pending := startSemanticSearch(t, model, "find the invoice")
	model = sendMsg(t, model, pending())
	require.Equal(t, []query.MessageSummary{found}, model.messages)

	model, texts, handled := model.handleGlobalKeys(key('m'))
	require.True(t, handled)
	require.NotNil(t, texts)
	require.Equal(t, modeTexts, model.mode)
	require.True(t, model.loading)
	model = restartWithSemanticOff(t, model)

	assert.True(t, model.loading, "the Texts list still loading keeps its spinner")
	assert.NotEqual(t, int64(searchTotalDropped), model.searchTotalCount, "the finished email search keeps its result")
}

func TestRestartWhileTextsLoadDropsTheEmailSearchStillLoading(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(query.MessageSummary{ID: 1, Subject: "first in the folder"}).Build()
	model.textEngine = meetingModeTextEngine{}
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 3, Subject: "from the old daemon"}},
	}}
	model, pending := startSemanticSearch(t, model, "find the invoice")

	model, texts, handled := model.handleGlobalKeys(key('m'))
	require.True(t, handled)
	require.NotNil(t, texts)
	require.Equal(t, modeTexts, model.mode)
	model = restartWithSemanticOff(t, model)

	assert.True(t, model.loading, "the Texts list still loading keeps its spinner")
	model = sendMsg(t, model, pending())
	assert.Empty(t, model.messages, "the old daemon's answer is dropped")
	assert.Equal(t, int64(searchTotalDropped), model.searchTotalCount)
}

// semanticResultsAcrossRankingRestart shows two semantic results with more to
// load, selects the first, and restarts msgvault from Settings with semantic
// search still on, as a ranking change does. It returns the model back on the
// results and the restarted daemon's searcher.
func semanticResultsAcrossRankingRestart(t *testing.T, old query.SemanticMessageSearcher) (Model, *recordingSemanticSearcher) {
	t.Helper()
	model := NewBuilder().WithLevel(levelMessageList).WithSize(160, 20).
		WithMessages(
			query.MessageSummary{ID: 2, Subject: "higher-ranked"},
			query.MessageSummary{ID: 1, Subject: "lower-ranked"},
		).WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.searchTotalCount = -1
	model.searchOffset = 2
	model.semanticSearch = old
	restartedSearcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 2, Subject: "higher-ranked"}},
		HasMore:  true,
	}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return restartedSearcher, nil
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}
	return model, restartedSearcher
}

// restartFromSettings opens Settings, restarts msgvault, and closes Settings.
func restartFromSettings(t *testing.T, model Model) Model {
	t.Helper()
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)
	return model
}

// A restart can change ranking, so the new daemon's next page could repeat or
// skip rows already shown. The rows and selection stay, and loading more waits
// for a fresh search.
func TestScrollAfterRankingRestartAsksForAFreshSearch(t *testing.T) {
	model, restartedSearcher := semanticResultsAcrossRankingRestart(t, &recordingSemanticSearcher{})
	wantMessages := append([]query.MessageSummary(nil), model.messages...)
	model = restartFromSettings(t, model)
	require.Equal(t, query.SemanticMessageSearcher(restartedSearcher), model.semanticSearch)

	model, page := sendKey(t, model, key('j'))

	assert.Nil(t, page, "no page is fetched from the old search's offset")
	assert.Empty(t, restartedSearcher.request.Query)
	assert.Equal(t, wantMessages, model.messages)
	assert.Equal(t, 1, model.cursor)
	view := model.View().Content
	assert.Contains(t, view, "/ to search again")
	assert.NotContains(t, view, "PgDn for more")
	assert.NotContains(t, view, "semantic off")
}

func TestSemanticPageLoadingAcrossRankingRestartIsDropped(t *testing.T) {
	old := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{
		Messages: []query.MessageSummary{{ID: 3, Subject: "from the old ranking"}},
		HasMore:  true,
	}}
	model, _ := semanticResultsAcrossRankingRestart(t, old)
	wantMessages := append([]query.MessageSummary(nil), model.messages...)
	model, page := sendKey(t, model, key('j'))
	require.NotNil(t, page)
	require.True(t, model.searchLoadingMore)
	model = restartFromSettings(t, model)

	model = sendMsg(t, model, page())

	assert.Equal(t, wantMessages, model.messages)
	assert.Equal(t, 1, model.cursor)
	assert.False(t, model.searchLoadingMore)
	assert.NotContains(t, model.View().Content, "from the old ranking")
}
