package tui

import (
	"context"
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

// =============================================================================
// Quit Confirmation Modal Tests
// =============================================================================

func TestQuitConfirmationModal(t *testing.T) {
	model := NewBuilder().Build()

	// Press 'q' should open quit confirmation, not quit immediately
	var cmd tea.Cmd
	model, cmd = sendKey(t, model, key('q'))

	assertModal(t, model, modalQuitConfirm)

	assert.False(t, model.quitting, "should not be quitting yet")
	assert.Nil(t, cmd, "should not have quit command yet")

	// Press 'n' to cancel
	model, _ = sendKey(t, model, key('n'))

	assertModal(t, model, modalNone)
}

func TestQuitConfirmationConfirm(t *testing.T) {
	model := NewBuilder().WithModal(modalQuitConfirm).WithPageSize(10).WithSize(100, 20).Build()

	// Press 'y' to confirm quit
	m, cmd := applyModalKey(t, model, key('y'))

	assert.True(t, m.quitting)
	assert.NotNil(t, cmd, "expected quit command")
}

// =============================================================================
// Account Selector Modal Tests
// =============================================================================

func TestAccountSelectorModal(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithAccounts(
			query.AccountInfo{ID: 1, Identifier: "alice@example.com"},
			query.AccountInfo{ID: 2, Identifier: "bob@example.com"},
		).
		WithPageSize(10).WithSize(100, 20).
		Build()

	// Press 'A' to open account selector
	m := applyAggregateKey(t, model, key('A'))

	assert.Equal(modalAccountSelector, m.modal)
	assert.Equal(0, m.modalCursor, "expected All Accounts")

	// Navigate down
	m, _ = applyModalKey(t, m, key('j'))
	assert.Equal(1, m.modalCursor)

	// Select account
	var cmd tea.Cmd
	m, cmd = applyModalKey(t, m, keyEnter())

	assert.Equal(modalNone, m.modal, "after selection")
	require.NotNil(t, m.sourceScope.accountID)
	assert.Equal(int64(1), *m.sourceScope.accountID)
	assert.NotNil(cmd, "expected command to reload data")
}

func TestOpenAccountSelector(t *testing.T) {
	t.Run("no accounts", func(t *testing.T) {
		m := NewBuilder().Build()
		m.openAccountSelector()
		assertModal(t, m, modalAccountSelector)
		assert.Equal(t, 0, m.modalCursor)
	})

	t.Run("with matching filter", func(t *testing.T) {
		acctID := int64(42)
		m := NewBuilder().WithAccounts(
			query.AccountInfo{ID: 10, Identifier: "a@example.com"},
			query.AccountInfo{ID: 42, Identifier: "b@example.com"},
		).Build()
		m.sourceScope = accountSourceScope(&acctID)
		m.openAccountSelector()
		assertModal(t, m, modalAccountSelector)
		assert.Equal(t, 2, m.modalCursor, "index 1 + 1 for All Accounts")
	})
}

// =============================================================================
// Filter Toggle Modal Tests
// =============================================================================

func TestFilterToggleModal(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithPageSize(10).WithSize(100, 20).Build()

	// Press 'f' to open filter modal
	m := applyAggregateKey(t, model, key('f'))

	assert.Equal(modalFilterToggle, m.modal)
	assert.Equal(0, m.modalCursor)

	// Space toggles checkbox at cursor 0 (attachments only) — modal stays open
	m, _ = applyModalKey(t, m, key(' '))

	assert.Equal(modalFilterToggle, m.modal, "expected modal to stay open after Space")
	assert.True(m.filters.attachmentsOnly, "after toggling")

	// Toggle again with 'x' to uncheck
	m, _ = applyModalKey(t, m, key('x'))
	assert.False(m.filters.attachmentsOnly, "after second toggle")

	// Navigate down to "Hide deleted from source"
	m, _ = applyModalKey(t, m, key('j'))
	assert.Equal(1, m.modalCursor)

	// Space toggles
	m, _ = applyModalKey(t, m, key(' '))
	assert.True(m.filters.hideDeletedFromSource, "after Space toggle")

	// Enter applies and closes modal
	var cmd tea.Cmd
	m, cmd = applyModalKey(t, m, keyEnter())

	assert.Equal(modalNone, m.modal, "after Enter")
	assert.NotNil(cmd, "expected command to reload data after Enter")

	// Esc also applies and closes
	m2 := applyAggregateKey(t, model, key('f'))
	m2, cmd = applyModalKey(t, m2, keyEsc())
	assert.Equal(modalNone, m2.modal, "after Esc")
	assert.NotNil(cmd, "expected command to reload data after Esc")
}

func TestFilterToggleInMessageList(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithLevel(levelMessageList).WithPageSize(10).WithSize(100, 20).Build()

	// Press 'f' to open filter modal in message list
	m := applyMessageListKey(t, model, key('f'))

	assert.Equal(modalFilterToggle, m.modal)

	// Space toggles "Only with attachments"
	m, _ = applyModalKey(t, m, key(' '))
	assert.True(m.filters.attachmentsOnly)

	// Enter applies and closes
	var cmd tea.Cmd
	m, cmd = applyModalKey(t, m, keyEnter())
	assert.Equal(modalNone, m.modal)
	assert.NotNil(cmd, "expected command to reload messages")
}

func TestFilterToggleRerunsActiveSemanticSearch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	accountID := int64(7)
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model := NewBuilder().WithLevel(levelMessageList).WithAccountFilter(&accountID).Build()
	model.semanticSearch = searcher
	model.searchMode = actions.SearchModeSemantic
	model.searchQuery = "find the invoice"
	model.searchFilter = query.MessageFilter{Sender: "stale@example.test"}
	model.drillFilter = query.MessageFilter{Sender: "sender@example.test"}
	model.preSearchMessages = []query.MessageSummary{{ID: 1, Subject: "before filter change"}}
	model.preSearchContextStats = &query.TotalStats{MessageCount: 1}
	initialSearchRequestID := model.searchRequestID
	initialLoadRequestID := model.loadRequestID

	model.openFilterModal()
	model, _ = applyModalKey(t, model, key(' '))
	model, cmd := applyModalKey(t, model, keyEnter())

	require.NotNil(cmd)
	assert.Equal(initialSearchRequestID+1, model.searchRequestID)
	assert.Equal(initialLoadRequestID+1, model.loadRequestID)
	assert.Equal("sender@example.test", model.searchFilter.Sender)
	assert.True(model.searchFilter.WithAttachmentsOnly)
	assert.Nil(model.preSearchMessages)
	assert.Nil(model.preSearchContextStats)
	assert.True(model.preSearchSnapshotInvalid)
	require.NotNil(model.searchFilter.SourceID)
	assert.Equal(accountID, *model.searchFilter.SourceID)

	batch, ok := cmd().(tea.BatchMsg)
	require.True(ok, "expected batched semantic search and stats reload")
	for _, batchCmd := range batch {
		batchCmd()
	}
	assert.Equal("find the invoice", searcher.request.Query)
	assert.Equal("sender@example.test", searcher.request.Filter.Sender)
	assert.True(searcher.request.Filter.WithAttachmentsOnly)

	model, clearCmd := applyMessageListKeyWithCmd(t, model, keyEsc())
	assert.Empty(model.searchQuery)
	assert.Nil(model.preSearchMessages)
	assert.False(model.preSearchSnapshotInvalid)
	assert.NotNil(clearCmd, "clearing search must reload the current filtered list")
}

func TestFilterCloseKeepsSearchSnapshotWhenScopeIsUnchanged(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).Build()
	model.searchQuery = "find the invoice"
	model.searchFilter = query.MessageFilter{}
	model.preSearchMessages = []query.MessageSummary{{ID: 1}}

	model.openFilterModal()
	model, _ = applyModalKey(t, model, keyEnter())

	assert.Len(t, model.preSearchMessages, 1)
	assert.False(t, model.preSearchSnapshotInvalid)
}

func TestOpenFilterModal(t *testing.T) {
	m := NewBuilder().Build()

	m.openFilterModal()
	assertModal(t, m, modalFilterToggle)
	assert.Equal(t, 0, m.modalCursor)
}

func TestFilterToggleInDrillDown(t *testing.T) {
	assert := assert.New(t)
	// Simulate being in a sub-aggregate drill-down with filters initially on.
	model := NewBuilder().WithLevel(levelDrillDown).WithPageSize(10).WithSize(100, 20).Build()
	model.filters.attachmentsOnly = true
	model.filters.hideDeletedFromSource = true
	model.drillFilter = query.MessageFilter{
		Sender:                "alice@example.com",
		WithAttachmentsOnly:   true,
		HideDeletedFromSource: true,
	}

	// Open filter modal
	m := applyAggregateKey(t, model, key('f'))
	require.Equal(t, modalFilterToggle, m.modal)

	// Toggle both filters off using space/x
	m, _ = applyModalKey(t, m, key(' ')) // cursor 0: toggle attachmentsOnly off
	m, _ = applyModalKey(t, m, key('j')) // move to cursor 1
	m, _ = applyModalKey(t, m, key('x')) // toggle hideDeletedFromSource off

	assert.False(m.filters.attachmentsOnly, "after toggle")
	assert.False(m.filters.hideDeletedFromSource, "after toggle")

	// Close modal — drillFilter must be resynced
	m, cmd := applyModalKey(t, m, keyEsc())

	assert.Equal(modalNone, m.modal)
	assert.NotNil(cmd, "expected command to reload data after Esc")

	// Verify drillFilter was resynced with the updated global toggles
	assert.False(m.drillFilter.WithAttachmentsOnly, "after resync")
	assert.False(m.drillFilter.HideDeletedFromSource, "after resync")

	// Non-toggle fields should be preserved
	assert.Equal("alice@example.com", m.drillFilter.Sender)
}

// attachmentFilterModel drills into a sender with four messages, one of which
// has an attachment, and loads its list.
func attachmentFilterModel(t *testing.T) (Model, *querytest.MockEngine) {
	t.Helper()
	model := NewBuilder().
		WithRows(query.AggregateRow{Key: "alice@example.com", Count: 4}).
		WithGmailIDs("g1").
		WithViewType(query.ViewSenders).Build()
	engine := newMockEngine(MockConfig{
		Rows:     model.rows,
		Messages: []query.MessageSummary{{ID: 1, Subject: "Invoice"}},
	})
	engine.GetTotalStatsFunc = func(_ context.Context, opts query.StatsOptions) (*query.TotalStats, error) {
		if opts.Filter != nil && opts.Filter.WithAttachmentsOnly {
			return &query.TotalStats{MessageCount: 1}, nil
		}
		return &query.TotalStats{MessageCount: 4}, nil
	}
	model.engine = engine

	m, cmd := sendKey(t, model, keyEnter())
	return deliver(t, m, cmd), engine
}

func deliver(t *testing.T, m Model, cmd tea.Cmd) Model {
	t.Helper()
	for _, msg := range tuitest.RunBatch(t, cmd) {
		m = sendMsg(t, m, msg)
	}
	return m
}

// failingSubAggregate fails the reload of a grouped view inside a drill-down.
type failingSubAggregate struct{ *querytest.MockEngine }

func (failingSubAggregate) SubAggregate(context.Context, query.MessageFilter, query.ViewType, query.AggregateOptions) ([]query.AggregateRow, error) {
	return nil, errors.New("aggregate failed")
}

// toggleAttachmentsOnly flips the attachments checkbox and returns the reload.
func toggleAttachmentsOnly(t *testing.T, m Model) (Model, tea.Cmd) {
	t.Helper()
	m.openFilterModal()
	m, _ = applyModalKey(t, m, key(' '))
	return applyModalKey(t, m, keyEnter())
}

// TestFilterChangeInsideGroupUpdatesCounts verifies that toggling a filter
// inside a group updates the header and the rows Esc returns to (#3839).
func TestFilterChangeInsideGroupUpdatesCounts(t *testing.T) {
	t.Run("header and parent rows", func(t *testing.T) {
		assert := assert.New(t)
		m, engine := attachmentFilterModel(t)

		m.breadcrumbs[0].state.rows = []query.AggregateRow{{Key: "a"}, {Key: "b"}, {Key: "c"}}
		m.breadcrumbs[0].state.cursor = 2
		m.breadcrumbs[0].state.selection.aggregateKeys = map[string]bool{"a": true}
		m, cmd := toggleAttachmentsOnly(t, m)
		m = deliver(t, m, cmd)
		assert.Contains(m.buildStatsString(), "1 msgs")

		engine.AggregateRows = []query.AggregateRow{{Key: "a", Count: 1}, {Key: "b"}}
		m, cmd = sendKey(t, m, keyEsc())
		assert.Empty(m.selection.aggregateKeys)
		assert.Empty(m.rows)
		m = deliver(t, m, cmd)
		assertLevel(t, m, levelAggregates)
		assert.Equal(1, m.cursor)
		assert.Equal(int64(1), m.rows[0].Count)
	})

	t.Run("failed count", func(t *testing.T) {
		m, engine := attachmentFilterModel(t)
		engine.GetTotalStatsFunc = func(context.Context, query.StatsOptions) (*query.TotalStats, error) {
			return nil, errors.New("count failed")
		}
		m.stats = &query.TotalStats{MessageCount: 500}

		m, cmd := toggleAttachmentsOnly(t, m)
		m = deliver(t, m, cmd)
		assert.Empty(t, m.buildStatsString())
	})

	t.Run("enter and T during sort reload", func(t *testing.T) {
		m, _ := attachmentFilterModel(t)
		m.messages[0].ConversationID = 7
		list, _ := sendKey(t, m, key('s'))
		require.NotEmpty(t, list.messages)
		for _, k := range []tea.KeyPressMsg{keyEnter(), key('T')} {
			next, cmd := sendKey(t, list, k)
			assertLevel(t, next, levelMessageList)
			assert.Nil(t, cmd, "after %s", k)
		}

		m, cmd := sendKey(t, m, key('g'))
		m = deliver(t, m, cmd)
		m, _ = sendKey(t, m, key('s'))
		require.NotEmpty(t, m.rows)
		m, cmd = sendKey(t, m, keyEnter())
		assertLevel(t, m, levelDrillDown)
		assert.Nil(t, cmd)
	})

	t.Run("searched list", func(t *testing.T) {
		assert := assert.New(t)
		model, _ := attachmentFilterModel(t)
		model.searchQuery = "invoice"
		model.searchTotalCount = 4
		model.selection.messageIDs[1] = true

		m := applyMessageListKey(t, model, key('g'))
		m.loading = false
		m, _ = toggleAttachmentsOnly(t, m)

		updated, cmd := m.goBack()
		m = asModel(t, updated)
		assertLevel(t, m, levelMessageList)
		assert.True(m.searchFilter.WithAttachmentsOnly)
		assert.Empty(m.selection.messageIDs)
		assert.Empty(m.messages)
		require.NotNil(t, cmd)
		assert.Zero(m.searchTotalCount)
		result := cmd()
		require.IsType(t, searchResultsMsg{}, result)
		m = sendMsg(t, m, result)
		m, _ = sendKey(t, m, keyEsc())
		assertLevel(t, m, levelAggregates)
	})

	t.Run("pending and failed list reload", func(t *testing.T) {
		m, engine := attachmentFilterModel(t)
		m.messages[0].ConversationID = 7
		m.selection.messageIDs[1] = true
		m, cmd := sendKey(t, m, key('g'))
		m = deliver(t, m, cmd)
		m, _ = toggleAttachmentsOnly(t, m)
		engine.ListMessagesFunc = func(context.Context, query.MessageFilter) ([]query.MessageSummary, error) {
			return nil, errors.New("list failed")
		}

		m, cmd = sendKey(t, m, keyEsc())
		checkEmpty := func(m Model) {
			t.Helper()
			assert.Empty(t, m.messages)
			assert.Empty(t, m.selection.messageIDs)
			assert.Nil(t, m.contextStats)
			for _, k := range []tea.KeyPressMsg{keyEnter(), key('T'), key('d')} {
				next, action := sendKey(t, m, k)
				assertLevel(t, next, levelMessageList)
				assertModal(t, next, modalNone)
				assert.Nil(t, action, "after %s", k)
			}
		}
		checkEmpty(m)
		m = deliver(t, m, cmd)
		assert.False(t, m.loading)
		checkEmpty(m)
	})

	t.Run("failed reload inside the group", func(t *testing.T) {
		for name, group := range map[string]bool{"list": false, "grouped": true} {
			t.Run(name, func(t *testing.T) {
				assert := assert.New(t)
				m, engine := attachmentFilterModel(t)
				if group {
					var cmd tea.Cmd
					m, cmd = sendKey(t, m, key('g'))
					m = deliver(t, m, cmd)
				}
				m.accounts = []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "me@example.com"}}
				if !group {
					m.messages[0].SourceID, m.messages[0].SourceMessageID = 1, "g1"
				}
				m, _ = sendKey(t, m, key(' '))
				engine.ListMessagesFunc = func(context.Context, query.MessageFilter) ([]query.MessageSummary, error) {
					return nil, errors.New("list failed")
				}
				m.engine = failingSubAggregate{engine}

				m, cmd := toggleAttachmentsOnly(t, m)
				m = deliver(t, m, cmd)
				assertModal(t, m, modalError)
				m, _ = applyModalKey(t, m, keyEnter())

				assert.False(m.hasSelection())
				m, _ = sendKey(t, m, key('d'))
				assert.Nil(m.pendingManifest)
			})
		}
	})

	t.Run("late list reply inside a sub-group", func(t *testing.T) {
		m, _ := attachmentFilterModel(t)
		m, listCmd := toggleAttachmentsOnly(t, m)
		m, cmd := sendKey(t, m, key('g'))
		m = deliver(t, m, cmd)
		m, cmd = toggleAttachmentsOnly(t, m)
		m = deliver(t, m, cmd)
		m = deliver(t, m, listCmd)

		assert.Contains(t, m.buildStatsString(), "4 msgs")
	})

	t.Run("late reply from the child", func(t *testing.T) {
		assert := assert.New(t)
		m, engine := attachmentFilterModel(t)
		m, cmd := sendKey(t, m, key('g'))
		m = deliver(t, m, cmd)
		m, childCmd := toggleAttachmentsOnly(t, m)
		engine.AggregateRows = []query.AggregateRow{{Key: "late@example.com", Count: 9}}

		m, cmd = sendKey(t, m, keyEsc())
		assertLevel(t, m, levelMessageList)
		parentRows := m.rows
		m = deliver(t, m, childCmd)
		assert.Equal(parentRows, m.rows)
		assert.Nil(m.contextStats, "expected the child's count to be dropped")

		m = deliver(t, m, cmd)
		assert.Contains(m.buildStatsString(), "1 msgs")
	})
}

func TestRecipientEscReturnsToFilteredGroupsDuringSenderSearch(t *testing.T) {
	m := NewBuilder().WithLevel(levelMessageList).WithViewType(query.ViewSenders).WithSize(100, 20).WithPageSize(10).Build()
	m.drillFilter.Sender = "alice@example.test"
	m.drillViewType = query.ViewSenders
	m.searchQuery = "invoice"
	m.preSearchMessages = []query.MessageSummary{{ID: 1}}
	m.preSearchContextStats = &query.TotalStats{MessageCount: 10}

	m = applyMessageListKey(t, m, key('g'))
	m.openFilterModal()
	m, _ = applyModalKey(t, m, key(' '))
	m, _ = applyModalKey(t, m, keyEnter())
	m.loading = false
	m.rows = []query.AggregateRow{{Key: "bob@example.test", Count: 1}}
	next, _ := m.enterDrillDown(m.rows[0])
	m = asModel(t, next)
	m.loading = false
	m = applyMessageListKey(t, m, keyEsc())

	assertLevel(t, m, levelDrillDown)
	assert.Equal(t, "invoice", m.searchQuery)
	assert.True(t, m.drillFilter.WithAttachmentsOnly)
	assert.Empty(t, m.messages)
}

func TestFilterCloseKeepsDrillCountWhenUnchanged(t *testing.T) {
	m := NewBuilder().WithLevel(levelMessageList).Build()
	m.drillFilter.Sender = "alice@example.test"
	stats := &query.TotalStats{MessageCount: 12}
	m.contextStats = stats
	m.openFilterModal()
	m, _ = applyModalKey(t, m, keyEnter())
	assert.Same(t, stats, m.contextStats)
}
