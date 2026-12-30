package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestSelectionToggle(t *testing.T) {
	model := NewBuilder().WithRows(
		makeRow("alice@example.com", 10),
		makeRow("bob@example.com", 5),
		makeRow("carol@example.com", 3),
	).Build()

	// Toggle selection with space
	model.cursor = 0
	model, _ = sendKey(t, model, key(' '))

	assertSelected(t, model, "alice@example.com")

	// Toggle off
	model, _ = sendKey(t, model, key(' '))

	assertNotSelected(t, model, "alice@example.com")
}

func TestSelectAllVisible(t *testing.T) {
	model := NewBuilder().
		WithRows(
			makeRow("row1", 10), makeRow("row2", 9), makeRow("row3", 8),
			makeRow("row4", 7), makeRow("row5", 6), makeRow("row6", 5),
		).
		WithPageSize(4).
		Build()

	model = applyAggregateKey(t, model, key('S'))

	assertSelectionCount(t, model, 3)
	assertSelected(t, model, "row1")
	assertSelected(t, model, "row2")
	assertSelected(t, model, "row3")
	assertNotSelected(t, model, "row4")
	assertNotSelected(t, model, "row5")
	assertNotSelected(t, model, "row6")
}

func TestSelectAllVisibleWithScroll(t *testing.T) {
	model := NewBuilder().
		WithRows(
			makeRow("row1", 10), makeRow("row2", 9), makeRow("row3", 8),
			makeRow("row4", 7), makeRow("row5", 6), makeRow("row6", 5),
		).
		WithPageSize(4).
		Build()
	model.scrollOffset = 2 // Scrolled down, showing row3-row5

	model = applyAggregateKey(t, model, key('S'))

	assertSelectionCount(t, model, 3)
	assertNotSelected(t, model, "row1")
	assertNotSelected(t, model, "row2")
	assertSelected(t, model, "row3")
	assertSelected(t, model, "row4")
	assertSelected(t, model, "row5")
	assertNotSelected(t, model, "row6")
}

// TestSelectAllVisibleStopsAtTheLastDrawnRow checks "S" against the rendered
// screen, so that "d" cannot stage a row drawn below it.
func TestSelectAllVisibleStopsAtTheLastDrawnRow(t *testing.T) {
	t.Run("message list", func(t *testing.T) {
		assert := assert.New(t)
		messages := deletionScopeMessages(30)
		for i := range messages {
			messages[i].Subject = fmt.Sprintf("subject-%03d", i+1)
		}
		model := deletionScopeModel(t, &querytest.MockEngine{}, messages)
		screen := tuitest.StripANSI(model.renderView())
		drawn := strings.Count(screen, "subject-")
		require.Positive(t, drawn)

		model = applyMessageListKey(t, model, key('S'))
		model = applyMessageListKey(t, model, key('d'))

		assertPendingManifestGmailIDs(t, model, drawn)
		assert.NotContains(screen, fmt.Sprintf("subject-%03d", drawn+1))
	})
	t.Run("groups", func(t *testing.T) {
		rows := make([]query.AggregateRow, 30)
		for i := range rows {
			rows[i] = makeRow(fmt.Sprintf("group-%03d", i+1), 1)
		}
		model := NewBuilder().WithRows(rows...).Build()
		drawn := strings.Count(tuitest.StripANSI(model.renderView()), "group-")
		require.Positive(t, drawn)

		model = applyAggregateKey(t, model, key('S'))

		assertSelectionCount(t, model, drawn)
	})
	t.Run("message list without room for rows", func(t *testing.T) {
		model := deletionScopeModel(t, &querytest.MockEngine{}, makeMessages(3))
		model = resizeModel(t, model, 100, 6)
		require.NotContains(t, tuitest.StripANSI(model.renderView()), "Subject 1")

		model = applyMessageListKey(t, model, key('S'))
		assert.Empty(t, model.selection.messageIDs)

		model = applyMessageListKey(t, model, key('d'))

		assert.Empty(t, model.selection.messageIDs)
		assertPendingManifestCleared(t, model)
	})
	t.Run("groups without room for rows", func(t *testing.T) {
		model := NewBuilder().WithRows(makeRow("group-001", 1)).WithGmailIDs("msg1").Build()
		model = resizeModel(t, model, 100, 6)
		require.NotContains(t, tuitest.StripANSI(model.renderView()), "group-")

		model = applyAggregateKey(t, model, key('S'))
		assertSelectionCount(t, model, 0)

		model = applyAggregateKey(t, model, key('d'))

		assertSelectionCount(t, model, 0)
		assertPendingManifestCleared(t, model)
	})
}

// TestSpaceIgnoresACursorRowThatIsNotDrawn shrinks the terminal under the
// cursor, so that "space" then "d" cannot stage a row drawn below the screen.
func TestSpaceIgnoresACursorRowThatIsNotDrawn(t *testing.T) {
	t.Run("message list", func(t *testing.T) {
		messages := deletionScopeMessages(30)
		for i := range messages {
			messages[i].Subject = fmt.Sprintf("subject-%03d", i+1)
		}
		model := deletionScopeModel(t, &querytest.MockEngine{}, messages)
		for range 10 {
			model = applyMessageListKey(t, model, key('j'))
		}
		model = resizeModel(t, model, 100, 12)
		require.Equal(t, 10, model.cursor)
		require.NotContains(t, tuitest.StripANSI(model.renderView()), "subject-011")

		model = applyMessageListKey(t, model, key(' '))
		assert.Empty(t, model.selection.messageIDs)

		model = applyMessageListKey(t, model, key('d'))

		assert.Empty(t, model.selection.messageIDs)
		assertPendingManifestCleared(t, model)
	})
	t.Run("groups", func(t *testing.T) {
		rows := make([]query.AggregateRow, 30)
		for i := range rows {
			rows[i] = makeRow(fmt.Sprintf("group-%03d", i+1), 1)
		}
		model := NewBuilder().WithRows(rows...).WithGmailIDs("msg1").Build()
		for range 10 {
			model = applyAggregateKey(t, model, key('j'))
		}
		model = resizeModel(t, model, 100, 12)
		require.Equal(t, 10, model.cursor)
		require.NotContains(t, tuitest.StripANSI(model.renderView()), "group-011")

		model = applyAggregateKey(t, model, key(' '))
		assertSelectionCount(t, model, 0)

		model = applyAggregateKey(t, model, key('d'))

		assertSelectionCount(t, model, 0)
		assertPendingManifestCleared(t, model)
	})
}

func TestSelectionClearedOnViewSwitch(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 10)).
		Build()

	model = selectRow(t, model)
	assertSelectionCount(t, model, 1)

	// Switch view with Tab
	model = applyAggregateKey(t, model, keyTab())

	assertSelectionCount(t, model, 0)
	assertSelectionViewTypeMatches(t, model)
}

func TestSelectionClearedOnShiftTab(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 10)).
		Build()

	model = selectRow(t, model)

	// Switch view with Shift+Tab
	model = applyAggregateKey(t, model, keyShiftTab())

	assertSelectionCount(t, model, 0)
}

func TestClearSelection(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 10)).
		Build()

	model = selectRow(t, model)
	assertSelectionCount(t, model, 1)

	// Clear with 'x'
	model = applyAggregateKey(t, model, key('x'))

	assertSelectionCount(t, model, 0)
}

func TestStageForDeletionWithAggregateSelection(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 2)).
		WithGmailIDs("msg1", "msg2").
		Build()

	model = selectRow(t, model)
	var cmd tea.Cmd
	model, cmd = applyAggregateKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertModal(t, model, modalDeleteConfirm)
	assertPendingManifestGmailIDs(t, model, 2)
}

func deletionScopeMessages(count int) []query.MessageSummary {
	messages := make([]query.MessageSummary, count)
	for i := range count {
		messages[i] = query.MessageSummary{
			ID: int64(i + 1), SourceID: 1, SourceMessageID: fmt.Sprintf("message-%03d", i+1),
		}
	}
	return messages
}

func deletionScopeTargets(messages []query.MessageSummary) []query.DeletionTarget {
	targets := make([]query.DeletionTarget, len(messages))
	for i, msg := range messages {
		targets[i] = query.DeletionTarget{
			MessageID: msg.ID, SourceID: 1, SourceType: "gmail",
			SourceIdentifier: "user@example.com", SourceMessageID: msg.SourceMessageID,
		}
	}
	return targets
}

type engineWithoutDeletionSearchResolver struct {
	query.Engine
}

func deletionScopeModel(t *testing.T, engine *querytest.MockEngine, messages []query.MessageSummary) Model {
	t.Helper()
	model := NewBuilder().
		WithLevel(levelMessageList).
		WithMessages(messages...).
		WithAccounts(query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "user@example.com"}).
		Build()
	model.engine = engine
	model.actions = actions.NewController(engine, t.TempDir(), nil)
	return model
}

func finishDeletionResolution(t *testing.T, model Model, cmd tea.Cmd) Model {
	t.Helper()
	require.NotNil(t, cmd)
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, batchedCmd := range batch {
			if batchedMsg := batchedCmd(); batchedMsg != nil {
				if _, ok := batchedMsg.(deletionPreparedMsg); ok {
					msg = batchedMsg
					break
				}
			}
		}
	}
	_, ok := msg.(deletionPreparedMsg)
	require.True(t, ok, "expected deletion resolution message")
	updated, _ := model.Update(msg)
	return asModel(t, updated)
}

func TestDeletionKeyScope(t *testing.T) {
	allTargets := []query.DeletionTarget{
		{MessageID: 1, SourceID: 1, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "message-001"},
		{MessageID: 2, SourceID: 1, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "message-002"},
	}
	engine := &querytest.MockEngine{
		ListResults:     deletionScopeMessages(2),
		DeletionTargets: allTargets,
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			assert.Equal(t, actions.EmailMessageType, filter.MessageType)
			return allTargets, nil
		},
	}

	t.Run("lowercase stages current message", func(t *testing.T) {
		model := deletionScopeModel(t, engine, deletionScopeMessages(1))
		model = applyMessageListKey(t, model, key('d'))
		assertPendingManifestGmailIDs(t, model, 1)
	})

	t.Run("uppercase stages every filter match", func(t *testing.T) {
		model := deletionScopeModel(t, engine, deletionScopeMessages(1))
		model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
		assert.True(t, model.deletionLoading)
		assertModal(t, model, modalNone)
		assert.Contains(t, model.View().Content, "Resolving all deletion matches")
		model = finishDeletionResolution(t, model, cmd)
		assert.False(t, model.deletionLoading)
		assertPendingManifestGmailIDs(t, model, 2)
	})
}

func TestDeletionResolutionCannotCrossScopeChanges(t *testing.T) {
	model := NewBuilder().Build()
	model.deletionLoading = true
	model.deletionRequestID = 7
	oldRequestID := model.deletionRequestID
	canceled := false
	model.deletionCancel = func() { canceled = true }

	model.invalidateSourceScope()

	assert.True(t, canceled)
	assert.False(t, model.deletionLoading)
	assert.Greater(t, model.deletionRequestID, oldRequestID)
	model = sendMsg(t, model, deletionPreparedMsg{
		manifest:  &deletion.Manifest{},
		requestID: oldRequestID,
	})
	assertModal(t, model, modalNone)
}

func TestDeletionResolutionBlocksTextScopeInput(t *testing.T) {
	assertions := assert.New(t)
	model := NewBuilder().Build()
	model.mode = modeTexts
	model.deletionLoading = true

	model, cmd := sendKey(t, model, key('A'))
	assertions.Nil(cmd)
	assertions.Equal(modeTexts, model.mode)
	assertModal(t, model, modalNone)

	model, cmd = sendKey(t, model, key('m'))
	assertions.Nil(cmd)
	assertions.Equal(modeTexts, model.mode)
}

func TestUppercaseDResolvesEveryFilteredMessageInOneBackendCall(t *testing.T) {
	allMessages := deletionScopeMessages(searchPageSize + 1)
	var calls int
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			calls++
			assert.Equal(t, query.Pagination{}, filter.Pagination)
			assert.True(t, filter.WithAttachmentsOnly)
			assert.True(t, filter.MatchesEmpty(query.ViewSenders))
			return deletionScopeTargets(allMessages), nil
		},
	}
	model := deletionScopeModel(t, engine, allMessages[:1])
	model.filters.attachmentsOnly = true
	model.drillFilter.SetEmptyTarget(query.ViewSenders)

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertPendingManifestGmailIDs(t, model, len(allMessages))
	assert.Equal(t, 1, calls)
}

func TestUppercaseDSearchStagesOnlySourceDeletableMessages(t *testing.T) {
	messages := []query.MessageSummary{
		{ID: 1, SourceID: 1, SourceMessageID: "gmail-message"},
		{ID: 2, SourceID: 2, SourceMessageID: "mbox-message"},
	}
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchFunc: func(_ context.Context, parsed *search.Query, filter query.MessageFilter, mode query.DeletionSearchMode) ([]query.DeletionTarget, error) {
			assert.Equal(t, []string{"invoice"}, parsed.TextTerms)
			assert.Equal(t, actions.EmailMessageType, filter.MessageType)
			assert.Equal(t, query.DeletionSearchFast, mode)
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 1, SourceType: "gmail",
				SourceIdentifier: "user@example.com", SourceMessageID: "gmail-message",
			}}, nil
		},
	}
	model := deletionScopeModel(t, engine, messages)
	model.accounts = []query.AccountInfo{
		{ID: 1, SourceType: "gmail", Identifier: "user@example.com"},
		{ID: 2, SourceType: "mbox", Identifier: "archive.mbox"},
	}
	model.searchQuery = "invoice"
	model.searchMode = actions.SearchModeFast

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertPendingManifestGmailIDs(t, model, 1)
	assert.Equal(t, []string{"gmail-message"}, model.pendingManifest.GmailIDs)
}

func TestUppercaseDStagesEveryFastSearchMatch(t *testing.T) {
	allMessages := deletionScopeMessages(3)
	var calls int
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchFunc: func(_ context.Context, parsed *search.Query, filter query.MessageFilter, mode query.DeletionSearchMode) ([]query.DeletionTarget, error) {
			calls++
			assert.Equal(t, []string{"invoice"}, parsed.TextTerms)
			assert.Equal(t, actions.EmailMessageType, filter.MessageType)
			assert.Equal(t, query.Pagination{}, filter.Pagination)
			assert.Equal(t, query.DeletionSearchFast, mode)
			return deletionScopeTargets(allMessages), nil
		},
	}
	model := deletionScopeModel(t, engine, allMessages[:1])
	model.searchQuery = "invoice"
	model.searchMode = actions.SearchModeFast

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	assert.Equal(t, 0, calls, "search must not run on the update loop")
	model = finishDeletionResolution(t, model, cmd)

	require.NotNil(t, model.pendingManifest)
	assert.ElementsMatch(t, []string{"message-001", "message-002", "message-003"}, model.pendingManifest.GmailIDs)
	assert.Equal(t, 1, calls)
}

func TestUppercaseDStagesEveryDeepSearchMatchWithinFilter(t *testing.T) {
	allMessages := deletionScopeMessages(3)
	var calls int
	engine := &querytest.MockEngine{
		GetDeletionTargetsBySearchFunc: func(_ context.Context, parsed *search.Query, filter query.MessageFilter, mode query.DeletionSearchMode) ([]query.DeletionTarget, error) {
			calls++
			assert.Equal(t, []string{"invoice"}, parsed.TextTerms)
			assert.Equal(t, "alice@example.com", filter.Sender)
			assert.True(t, filter.MatchesEmpty(query.ViewSenderNames))
			assert.Equal(t, query.Pagination{}, filter.Pagination)
			assert.Equal(t, query.DeletionSearchDeep, mode)
			return deletionScopeTargets(allMessages), nil
		},
	}
	model := deletionScopeModel(t, engine, allMessages[:1])
	model.searchQuery = "invoice"
	model.searchMode = actions.SearchModeDeep
	model.drillFilter.Sender = "alice@example.com"
	model.drillFilter.SetEmptyTarget(query.ViewSenderNames)

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	assert.Equal(t, 0, calls, "search must not run on the update loop")
	model = finishDeletionResolution(t, model, cmd)

	require.NotNil(t, model.pendingManifest)
	assert.ElementsMatch(t, []string{"message-001", "message-002", "message-003"}, model.pendingManifest.GmailIDs)
	assert.Equal(t, 1, calls)
}

func TestUppercaseDSearchRequiresStableResolver(t *testing.T) {
	messages := deletionScopeMessages(1)
	baseEngine := &querytest.MockEngine{}
	engine := engineWithoutDeletionSearchResolver{Engine: baseEngine}
	model := deletionScopeModel(t, baseEngine, messages)
	model.engine = engine
	model.actions = actions.NewController(engine, t.TempDir(), nil)
	model.searchQuery = "invoice"
	model.searchMode = actions.SearchModeFast

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertModal(t, model, modalDeleteResult)
	assert.Contains(t, model.modalResult, "cannot resolve every search match safely")
}

func TestUppercaseDRejectsSemanticSearch(t *testing.T) {
	engine := &querytest.MockEngine{}
	model := deletionScopeModel(t, engine, deletionScopeMessages(1))
	model.searchQuery = "find the invoice"
	model.searchMode = actions.SearchModeSemantic

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertModal(t, model, modalDeleteResult)
	assert.Contains(t, model.modalResult, "semantic")
}

func TestUppercaseDRejectsMalformedSearchQuery(t *testing.T) {
	engine := &querytest.MockEngine{
		SearchFastFunc: func(_ context.Context, _ *search.Query, _ query.MessageFilter, _, _ int) ([]query.MessageSummary, error) {
			require.FailNow(t, "malformed bulk-deletion query reached the search engine")
			return nil, nil
		},
	}
	model := deletionScopeModel(t, engine, deletionScopeMessages(1))
	model.searchQuery = "before:not-a-date"
	model.searchMode = actions.SearchModeFast

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertModal(t, model, modalDeleteResult)
	assert.Contains(t, model.modalResult, "invalid value")
}

func TestUppercaseDReportsNoMatchingDeletableMessages(t *testing.T) {
	model := deletionScopeModel(t, &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
			return nil, nil
		},
	}, deletionScopeMessages(1))

	model, cmd := applyMessageListKeyWithCmd(t, model, key('D'))
	model = finishDeletionResolution(t, model, cmd)

	assertModal(t, model, modalDeleteResult)
	assert.Contains(t, model.modalResult, "no deletable messages match the current filter or search")
	assert.NotContains(t, tuitest.StripANSI(model.renderDeleteResultModal()), "[r] Retry")
}

func TestAllMatchesManifestRecordsMatchScopeInsteadOfStaleSelection(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	controller := actions.NewController(&querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			assertions.Equal("current@example.com", filter.Sender)
			return deletionScopeTargets(deletionScopeMessages(2)), nil
		},
	}, t.TempDir(), nil)

	manifest, err := controller.StageForDeletion(actions.DeletionContext{
		AllMatches:         true,
		AggregateSelection: map[string]bool{"stale@example.com": true},
		MessageSelection:   map[int64]bool{99: true},
		AggregateViewType:  query.ViewSenders,
		Accounts:           []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "user@example.com"}},
		MatchFilter:        query.MessageFilter{Sender: "current@example.com"},
	})
	requirements.NoError(err)
	assertions.Equal("all-matches", manifest.Description)
	assertions.Equal([]string{"current@example.com"}, manifest.Filters.Senders)
	assertions.NotContains(manifest.Filters.Senders, "stale@example.com")

	var provenance struct {
		Scope       string `json:"scope"`
		MatchFilter struct {
			Sender string `json:"sender"`
		} `json:"match_filter"`
	}
	requirements.NoError(json.Unmarshal(manifest.RawFilter, &provenance))
	assertions.Equal("all_matches", provenance.Scope)
	assertions.Equal("current@example.com", provenance.MatchFilter.Sender)
}

func TestAllMatchesCanonicalEmptySearchUsesFilterScope(t *testing.T) {
	tests := []struct {
		name        string
		searchQuery string
	}{
		{name: "empty subject", searchQuery: "subject:"},
		{name: "whitespace", searchQuery: "   "},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			var filterCalls, searchCalls int
			engine := &querytest.MockEngine{
				GetDeletionTargetsByFilterFunc: func(context.Context, query.MessageFilter) ([]query.DeletionTarget, error) {
					filterCalls++
					return deletionScopeTargets(deletionScopeMessages(1)), nil
				},
				GetDeletionTargetsBySearchFunc: func(context.Context, *search.Query, query.MessageFilter, query.DeletionSearchMode) ([]query.DeletionTarget, error) {
					searchCalls++
					return deletionScopeTargets(deletionScopeMessages(1)), nil
				},
			}
			controller := actions.NewController(engine, t.TempDir(), nil)

			manifest, err := controller.StageForDeletion(actions.DeletionContext{
				AllMatches: true, SearchQuery: tt.searchQuery, SearchMode: actions.SearchModeFast,
			})

			requirements.NoError(err)
			assertions.Equal(1, filterCalls)
			assertions.Zero(searchCalls)
			assertions.Equal("all-matches", manifest.Description)
			var provenance actions.AllMatchesManifestProvenance
			requirements.NoError(json.Unmarshal(manifest.RawFilter, &provenance))
			assertions.Empty(provenance.SearchQuery)
			assertions.Empty(provenance.SearchMode)
		})
	}
}

func TestBulkDeletionResolutionBlocksMessageListActions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := deletionScopeModel(t, &querytest.MockEngine{}, deletionScopeMessages(1))
	model, resolveCmd := sendKey(t, model, key('D'))
	require.NotNil(resolveCmd)
	require.True(model.deletionLoading)

	for _, blockedKey := range []tea.KeyPressMsg{key('d'), key('f'), key('?')} {
		updated, cmd := sendKey(t, model, blockedKey)
		assert.True(updated.deletionLoading)
		assertModal(t, updated, modalNone)
		assert.Nil(updated.pendingManifest)
		assert.Nil(cmd)
	}

	canceled := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	model.deletionCancel = func() {
		cancel()
		close(canceled)
	}
	updated, cmd := sendKey(t, model, keyEsc())
	assert.False(updated.deletionLoading)
	assert.NotNil(cmd)
	select {
	case <-canceled:
	default:
		require.FailNow("Esc did not cancel deletion resolution")
	}
	require.ErrorIs(ctx.Err(), context.Canceled)

	model.deletionLoading = true
	model.deletionCancel = cancel
	updated, cmd = sendKey(t, model, key('q'))
	assertModal(t, updated, modalQuitConfirm)
	assert.False(updated.deletionLoading)
	assert.Nil(cmd)
}

func TestBulkDeletionResolutionBlocksAndCancelsAggregateActions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := deletionScopeModel(t, &querytest.MockEngine{}, deletionScopeMessages(1))
	model.level = levelAggregates
	model.viewType = query.ViewSenders
	model.rows = []query.AggregateRow{
		makeRow("alice@example.com", 1),
		makeRow("bob@example.com", 1),
	}

	model, resolveCmd := sendKey(t, model, key('D'))
	require.NotNil(resolveCmd)
	require.True(model.deletionLoading)

	updated, cmd := sendKey(t, model, key('j'))
	assert.Zero(updated.cursor)
	assert.True(updated.deletionLoading)
	assert.Nil(cmd)

	canceled := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	model.deletionCancel = func() {
		cancel()
		close(canceled)
	}
	updated, cmd = sendKey(t, model, keyEsc())
	assert.False(updated.deletionLoading)
	assert.NotNil(cmd)
	select {
	case <-canceled:
	default:
		require.FailNow("Esc did not cancel aggregate deletion resolution")
	}
	require.ErrorIs(ctx.Err(), context.Canceled)
}

func TestStageForDeletion(t *testing.T) {
	accountID1 := int64(1)
	nonExistentID := int64(999)

	tests := []struct {
		name             string
		accountFilter    *int64
		accounts         []query.AccountInfo
		expectedAccount  string
		checkViewWarning bool // whether to check for "Account not set" warning
	}{
		{
			name:            "with account filter",
			accountFilter:   &accountID1,
			accounts:        testAccounts,
			expectedAccount: "user1@gmail.com",
		},
		{
			name:            "single account auto-selects",
			accounts:        []query.AccountInfo{{ID: 1, Identifier: "only@gmail.com"}},
			expectedAccount: "only@gmail.com",
		},
		{
			name:            "multiple accounts no filter",
			accounts:        testAccounts,
			expectedAccount: "",
		},
		{
			name:             "account filter not found",
			accountFilter:    &nonExistentID,
			accounts:         testAccounts,
			expectedAccount:  "",
			checkViewWarning: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBuilder().
				WithRows(makeRow("alice@example.com", 2)).
				WithGmailIDs("msg1", "msg2")

			if len(tc.accounts) > 0 {
				b = b.WithAccounts(tc.accounts...)
			}
			if tc.accountFilter != nil {
				b = b.WithAccountFilter(tc.accountFilter)
			}

			model := b.Build()
			model = selectRow(t, model)

			newModel, _ := model.stageForDeletion()
			model = asModel(t, newModel)

			assertPendingManifest(t, model, tc.expectedAccount)
			assertModal(t, model, modalDeleteConfirm)

			if tc.checkViewWarning {
				view := model.View().Content
				assert.Contains(t, view, "Account not set", "expected warning in delete confirm modal")
			}
		})
	}
}

func TestAKeyShowsAllMessages(t *testing.T) {
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 2)).
		Build()

	var cmd tea.Cmd
	model, cmd = sendKey(t, model, key('a'))

	assertLevel(t, model, levelMessageList)
	assertFilterKey(t, model, "")
	assertCmd(t, cmd, true)
	assertBreadcrumbCount(t, model, 1)
}

func TestStageForDeletionPreservesConversationOnlyDrillScope(t *testing.T) {
	var captured query.MessageFilter
	engine := newMockEngine(MockConfig{})
	engine.GetDeletionTargetsByFilterFunc = func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
		captured = filter
		return []query.DeletionTarget{{
			MessageID: 1, SourceID: 1, SourceType: "gmail",
			SourceIdentifier: "test@example.com", SourceMessageID: "message-1",
		}}, nil
	}
	conversationID := int64(42)
	model := New(engine, Options{DataDir: t.TempDir(), Version: "test"})
	model.drillFilter = query.MessageFilter{ConversationID: &conversationID}
	model.selection.aggregateKeys["2026"] = true
	model.selection.aggregateViewType = query.ViewTime
	model.timeGranularity = query.TimeYear

	newModel, _ := model.stageForDeletion()
	model = asModel(t, newModel)

	require.NotNil(t, captured.ConversationID)
	assert.Equal(t, conversationID, *captured.ConversationID)
	assertModal(t, model, modalDeleteConfirm)
}

func TestModalDismiss(t *testing.T) {
	model := NewBuilder().
		WithModal(modalDeleteResult).
		Build()
	model.modalResult = "Test result"

	model, _ = applyModalKey(t, model, key('x'))

	assertModalCleared(t, model)
}

func TestConfirmModalCancel(t *testing.T) {
	model := NewBuilder().
		WithModal(modalDeleteConfirm).
		Build()
	model.pendingManifest = &deletion.Manifest{}

	model, _ = applyModalKey(t, model, key('n'))

	assertModal(t, model, modalNone)
	assertPendingManifestCleared(t, model)
}

func TestDKeyAutoSelectsCurrentRow(t *testing.T) {
	model := NewBuilder().
		WithRows(
			makeRow("alice@example.com", 10),
			makeRow("bob@example.com", 5),
		).
		WithGmailIDs("msg1", "msg2").
		WithViewType(query.ViewSenders).
		WithAccounts(query.AccountInfo{ID: 1, Identifier: "test@gmail.com"}).
		Build()
	model.cursor = 1

	assertHasSelection(t, model, false)

	m := applyAggregateKey(t, model, key('d'))

	assertSelected(t, m, "bob@example.com")
	assertModal(t, m, modalDeleteConfirm)
}

func TestDKeySelectedSenderWithoutDeletionTargets(t *testing.T) {
	model := NewBuilder().
		WithSize(48, 24).
		WithViewType(query.ViewSenders).
		WithRows(makeRow("alice@example.com", 2)).
		Build()
	model = selectRow(t, model)
	model = applyAggregateKey(t, model, key('d'))

	assertModal(t, model, modalDeleteResult)
	view := model.overlayModal(strings.Repeat("\n", model.height-1))
	assert.Contains(t, view, "can only stage mail still in")
	assert.Contains(t, view, "a Gmail or Microsoft Graph source")
	assert.LessOrEqual(t, lipgloss.Width(view), 48)
}

func TestDKeyWithExistingSelection(t *testing.T) {
	model := NewBuilder().
		WithRows(
			makeRow("alice@example.com", 10),
			makeRow("bob@example.com", 5),
		).
		WithGmailIDs("msg1", "msg2").
		WithViewType(query.ViewSenders).
		WithAccounts(query.AccountInfo{ID: 1, Identifier: "test@gmail.com"}).
		WithSelectedAggregates("alice@example.com").
		Build()
	model.cursor = 1

	m := applyAggregateKey(t, model, key('d'))

	assertSelected(t, m, "alice@example.com")
	assertNotSelected(t, m, "bob@example.com")
	assertModal(t, m, modalDeleteConfirm)
}

func TestUppercaseDStagesCurrentAggregateRowDespiteExistingSelection(t *testing.T) {
	var gotSender string
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, filter query.MessageFilter) ([]query.DeletionTarget, error) {
			gotSender = filter.Sender
			return deletionScopeTargets(deletionScopeMessages(1)), nil
		},
	}
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 10), makeRow("bob@example.com", 5)).
		WithViewType(query.ViewSenders).
		WithAccounts(query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "test@gmail.com"}).
		WithSelectedAggregates("alice@example.com").
		Build()
	model.engine = engine
	model.actions = actions.NewController(engine, t.TempDir(), nil)
	model.cursor = 1

	updated, cmd := applyAggregateKeyWithCmd(t, model, key('D'))
	updated = finishDeletionResolution(t, updated, cmd)

	assert.Equal(t, "bob@example.com", gotSender)
	assert.Equal(t, "Senders-bob@example.com", updated.pendingManifest.Description)
	assert.Equal(t, []string{"bob@example.com"}, updated.pendingManifest.Filters.Senders)
}

func TestUppercaseDWaitsForAggregateReloadAfterViewChange(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 1)).
		WithViewType(query.ViewSenders).
		Build()

	model, loadCmd := applyAggregateKeyWithCmd(t, model, key('g'))
	requirements.NotNil(loadCmd)
	requirements.True(model.loading)

	model, deletionCmd := applyAggregateKeyWithCmd(t, model, key('D'))
	assertions.Nil(deletionCmd)
	assertions.False(model.deletionLoading)
	assertions.Nil(model.pendingManifest)
	assertModal(t, model, modalNone)
}

func TestUppercaseDAggregateStagesOnlyDisplayedSearchAndAttachmentMatches(t *testing.T) {
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	tdb.SeedStandardDataSet()
	engine := query.NewSQLiteEngine(tdb.DB)
	model := NewBuilder().
		WithRows(makeRow("alice@example.com", 1)).
		WithViewType(query.ViewSenders).
		WithAccounts(query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "test@gmail.com"}).
		Build()
	model.engine = engine
	model.actions = actions.NewController(engine, t.TempDir(), nil)
	model.searchQuery = "Hello"
	model.searchMode = actions.SearchModeFast
	model.filters.attachmentsOnly = true

	model, cmd := applyAggregateKeyWithCmd(t, model, key('D'))
	if cmd != nil {
		model = finishDeletionResolution(t, model, cmd)
	}

	require.NotNil(t, model.pendingManifest)
	assert.Equal(t, []string{"msg2"}, model.pendingManifest.GmailIDs)
}

func TestMessageListDKeyAutoSelectsCurrentMessage(t *testing.T) {
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, SourceID: 1, SourceMessageID: "msg1", Subject: "Hello"},
			query.MessageSummary{ID: 2, SourceID: 1, SourceMessageID: "msg2", Subject: "World"},
		).
		WithLevel(levelMessageList).
		WithAccounts(query.AccountInfo{ID: 1, SourceType: "gmail", Identifier: "test@gmail.com"}).
		Build()

	assertHasSelection(t, model, false)

	m := applyMessageListKey(t, model, key('d'))

	assertMessageSelected(t, m, 1)
	assertModal(t, m, modalDeleteConfirm)
}

func TestSelectVisibleAggregates_OffsetBeyondRows(t *testing.T) {
	m := NewBuilder().WithRows(makeRow("a", 0)).Build()
	m.scrollOffset = 100
	m.pageSize = 5

	m.selectVisibleAggregates()

	assert.Empty(t, m.selection.aggregateKeys, "expected no selections when scrollOffset > len(rows)")
}

// searchFor presses "/", types query, and presses Enter.
func searchFor(t *testing.T, m Model, query string) Model {
	t.Helper()
	m, _ = sendKey(t, m, key('/'))
	for _, r := range query {
		m, _ = sendKey(t, m, key(r))
	}
	m, _ = sendKey(t, m, keyEnter())
	return m
}

// TestSearchDropsHiddenMessageSelection covers selections made on a message
// list that a search, or leaving one, then replaces.
func TestSearchDropsHiddenMessageSelection(t *testing.T) {
	messages := deletionScopeMessages(3)
	setup := func(t *testing.T) Model {
		t.Helper()
		model := deletionScopeModel(t, &querytest.MockEngine{}, messages)
		model, _ = sendKey(t, model, keyDown())
		model, _ = sendKey(t, model, key(' ')) // select message-002
		return model
	}
	// The selected message is further down the results than the current row.
	results := []query.MessageSummary{messages[2], messages[1]}

	stagesCurrentRow := func(t *testing.T, model Model, want string) {
		t.Helper()
		model, _ = sendKey(t, model, key('d'))
		require.NotNil(t, model.pendingManifest, model.modalResult)
		assert.Equal(t, []string{want}, model.pendingManifest.GmailIDs)
	}

	t.Run("search results", func(t *testing.T) {
		model := searchFor(t, setup(t), "invoice")
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		stagesCurrentRow(t, model, "message-003")
	})

	t.Run("live results", func(t *testing.T) {
		model, _ := sendKey(t, setup(t), key('/'))
		model, _ = sendKey(t, model, key('i'))
		model = sendMsg(t, model, searchDebounceMsg{query: "i", debounceID: model.inlineSearchDebounce})
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		model, _ = sendKey(t, model, keyEnter())
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		stagesCurrentRow(t, model, "message-003")
	})

	t.Run("sorting results drops selection", func(t *testing.T) {
		model := searchFor(t, setup(t), "invoice")
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		model, _ = sendKey(t, model, key(' ')) // select message-003
		model, _ = sendKey(t, model, key('s'))
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		assert.Empty(t, model.selection.messageIDs)
	})

	t.Run("Esc back to the full list", func(t *testing.T) {
		model := searchFor(t, setup(t), "invoice")
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		model, _ = sendKey(t, model, key(' ')) // select message-003
		model, _ = sendKey(t, model, keyEsc())
		stagesCurrentRow(t, model, "message-002")
	})

	t.Run("Esc from a second search", func(t *testing.T) {
		model := searchFor(t, setup(t), "invoice")
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		model, _ = sendKey(t, model, key(' ')) // select message-003
		model, _ = sendKey(t, model, key('/'))
		model, _ = sendKey(t, model, keyEsc())
		stagesCurrentRow(t, model, "message-002")
	})

	t.Run("g from search results to groups", func(t *testing.T) {
		model := searchFor(t, setup(t), "invoice")
		model = applySearchResults(t, model, model.searchRequestID, results, 2)
		model, _ = sendKey(t, model, key(' ')) // select message-003
		model, _ = sendKey(t, model, key('g'))
		assert.Empty(t, model.selection.messageIDs)
	})

	t.Run("search cancelled before any results keeps selection", func(t *testing.T) {
		model, _ := sendKey(t, setup(t), key('/'))
		model, _ = sendKey(t, model, keyEsc())
		assert.Equal(t, map[int64]bool{2: true}, model.selection.messageIDs)
	})
}

// TestSearchDropsHiddenGroupSelection covers the same for grouped views.
func TestSearchDropsHiddenGroupSelection(t *testing.T) {
	alice, bob := makeRow("alice@example.com", 1), makeRow("bob@example.com", 1)
	engine := &querytest.MockEngine{}
	target := func(sender string) []query.DeletionTarget {
		return deletionScopeTargets([]query.MessageSummary{{ID: 1, SourceMessageID: sender}})
	}
	engine.GetDeletionTargetsByFilterFunc = func(_ context.Context, f query.MessageFilter) ([]query.DeletionTarget, error) {
		return target(f.Sender), nil
	}
	engine.GetDeletionTargetsByAggregateSearchFunc = func(_ context.Context, _ string, _ query.MessageFilter, _ query.ViewType, sender string) ([]query.DeletionTarget, error) {
		return target(sender), nil
	}
	setup := func(t *testing.T) Model {
		t.Helper()
		model := NewBuilder().WithRows(alice, bob).Build()
		model.actions = actions.NewController(engine, t.TempDir(), nil)
		model, _ = sendKey(t, model, keyDown())
		model, _ = sendKey(t, model, key(' ')) // select bob
		return model
	}
	load := func(t *testing.T, m Model, rows ...query.AggregateRow) Model {
		t.Helper()
		return sendMsg(t, m, dataLoadedMsg{rows: rows, requestID: m.aggregateRequestID})
	}
	stagesCurrentRow := func(t *testing.T, model Model) {
		t.Helper()
		model, _ = sendKey(t, model, key('d'))
		require.NotNil(t, model.pendingManifest, model.modalResult)
		assert.Equal(t, []string{"alice@example.com"}, model.pendingManifest.GmailIDs)
	}

	t.Run("search results", func(t *testing.T) {
		model := load(t, searchFor(t, setup(t), "invoice"), alice)
		stagesCurrentRow(t, model)
	})

	t.Run("live results", func(t *testing.T) {
		model, _ := sendKey(t, setup(t), key('/'))
		model, _ = sendKey(t, model, key('i'))
		model = sendMsg(t, model, searchDebounceMsg{query: "i", debounceID: model.inlineSearchDebounce})
		model = load(t, model, alice)
		model, _ = sendKey(t, model, keyEnter())
		stagesCurrentRow(t, model)
	})

	t.Run("Esc back to all groups", func(t *testing.T) {
		model := setup(t)
		model, _ = sendKey(t, model, key('x')) // nothing selected before the search
		model = load(t, searchFor(t, model, "invoice"), bob)
		model, _ = sendKey(t, model, key(' ')) // select bob among the results
		assertSelected(t, model, "bob@example.com")
		model, _ = sendKey(t, model, keyEsc())
		model = load(t, model, alice, bob)
		stagesCurrentRow(t, model)
	})

	for name, k := range map[string]rune{"Space": ' ', "S": 'S'} {
		t.Run(name+" waits for search results", func(t *testing.T) {
			model := setup(t)
			model, _ = sendKey(t, model, key('x'))
			model = searchFor(t, model, "invoice")
			model, _ = sendKey(t, model, key(k)) // the old rows are still on screen
			assert.Empty(t, model.selection.aggregateKeys)
		})
	}

	t.Run("a to the message list", func(t *testing.T) {
		model, _ := sendKey(t, setup(t), key('a'))
		assert.Empty(t, model.selection.aggregateKeys)
		model, _ = sendKey(t, model, keyEsc())
		assertSelected(t, model, "bob@example.com")
	})

	t.Run("Esc from searched sub-groups", func(t *testing.T) {
		model, _ := sendKey(t, setup(t), keyEnter()) // drill into bob
		model = sendMsg(t, model, messagesLoadedMsg{messages: deletionScopeMessages(1), requestID: model.loadRequestID})
		model, _ = sendKey(t, model, key('g'))
		model = load(t, model, makeRow("carol@example.com", 1))
		model = load(t, searchFor(t, model, "invoice"), makeRow("dave@example.com", 1))
		model, _ = sendKey(t, model, key(' ')) // select dave among the results
		assertSelected(t, model, "dave@example.com")
		model, _ = sendKey(t, model, keyEsc())
		assert.NotContains(t, model.selection.aggregateKeys, "dave@example.com")
	})
}

// TestSelectionKeysWaitForReload covers "d", Space, and "S" while the rows on
// screen are about to be replaced by a reload that leaving a search started.
func TestSelectionKeysWaitForReload(t *testing.T) {
	grouped := func(t *testing.T) Model {
		t.Helper()
		model := NewBuilder().WithRows(makeRow("alice@example.com", 1)).Build()
		model.actions = actions.NewController(&querytest.MockEngine{}, t.TempDir(), nil)
		model.searchQuery = "invoice"
		return model
	}
	list := func(t *testing.T) Model {
		t.Helper()
		model := deletionScopeModel(t, &querytest.MockEngine{}, deletionScopeMessages(2))
		model.searchQuery = "invoice"
		model.preSearchSnapshotInvalid = true
		return model
	}
	reloads := map[string]func(t *testing.T) Model{
		"Enter on a search in groups": func(t *testing.T) Model {
			t.Helper()
			return searchFor(t, grouped(t), "receipt")
		},
		"Esc clears the group search": func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, grouped(t), keyEsc())
			return model
		},
		"Esc clears the sub-group search": func(t *testing.T) Model {
			t.Helper()
			model := grouped(t)
			model.level = levelDrillDown
			model, _ = sendKey(t, model, keyEsc())
			return model
		},
		"cancelled search in groups": func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, grouped(t), key('/'))
			model, _ = sendKey(t, model, keyEsc())
			return model
		},
		"Esc clears the message search": func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, list(t), keyEsc())
			return model
		},
		"cancelled search in messages": func(t *testing.T) Model {
			t.Helper()
			model, _ := sendKey(t, list(t), key('/'))
			model, _ = sendKey(t, model, keyEsc())
			return model
		},
	}
	for name, reload := range reloads {
		for _, k := range []rune{'d', ' ', 'S'} {
			t.Run(name+" "+string(k), func(t *testing.T) {
				model, _ := sendKey(t, reload(t), key(k))
				assert.Empty(t, model.selection.aggregateKeys)
				assert.Empty(t, model.selection.messageIDs)
				assert.Nil(t, model.pendingManifest)
				assert.Equal(t, modalNone, model.modal)
			})
		}
	}
}

// drilledIntoSender opens the message list of the only sender group.
func drilledIntoSender(t *testing.T) Model {
	t.Helper()
	model := NewBuilder().WithRows(makeRow("alice@example.com", 2)).Build()
	model, _ = sendKey(t, model, keyEnter())
	return sendMsg(t, model, messagesLoadedMsg{messages: deletionScopeMessages(2), requestID: model.loadRequestID})
}

func TestPickedMessagesStayOutOfSubGroups(t *testing.T) {
	for name, k := range map[string]tea.KeyPressMsg{"g": key('g'), "Tab": keyTab(), "l": key('l'), "t": key('t')} {
		t.Run(name, func(t *testing.T) {
			model, _ := sendKey(t, drilledIntoSender(t), key(' '))
			model, _ = sendKey(t, model, k)
			require.Equal(t, levelDrillDown, model.level)
			assert.Empty(t, model.selection.messageIDs)
			model, _ = sendKey(t, model, keyEsc())
			assert.Equal(t, map[int64]bool{1: true}, model.selection.messageIDs)
		})
	}
}

func TestPickedSubGroupsStayOutOfMessageList(t *testing.T) {
	model, _ := sendKey(t, drilledIntoSender(t), key('g'))
	model = sendMsg(t, model, dataLoadedMsg{rows: []query.AggregateRow{makeRow("carol@example.com", 1)}, requestID: model.aggregateRequestID})
	model, _ = sendKey(t, model, key(' '))
	model, _ = sendKey(t, model, keyEnter())
	require.Equal(t, levelMessageList, model.level)
	assert.Empty(t, model.selection.aggregateKeys)
	model, _ = sendKey(t, model, keyEsc())
	assertSelected(t, model, "carol@example.com")
}

func TestUnchangedFilterDialogKeepsSearchPicks(t *testing.T) {
	messages := deletionScopeMessages(2)
	for name, closeKey := range map[string]tea.KeyPressMsg{"Enter": keyEnter(), "Esc": keyEsc()} {
		t.Run(name, func(t *testing.T) {
			model := searchFor(t, deletionScopeModel(t, &querytest.MockEngine{}, messages), "invoice")
			model = applySearchResults(t, model, model.searchRequestID, messages, 2)
			model, _ = sendKey(t, model, key(' '))
			model, _ = sendKey(t, model, key('f'))
			model, _ = sendKey(t, model, closeKey)
			assert.Equal(t, modalNone, model.modal)
			assert.Equal(t, map[int64]bool{1: true}, model.selection.messageIDs)
		})
	}
}

// TestBackToViewLeftWhileLoadingReloadsIt covers a view saved while its rows
// were about to be replaced: going back must reload it before "d" can act.
func TestBackToViewLeftWhileLoadingReloadsIt(t *testing.T) {
	model := NewBuilder().WithRows(makeRow("alice@example.com", 1)).Build()
	model.actions = actions.NewController(&querytest.MockEngine{}, t.TempDir(), nil)
	model.searchQuery = "invoice"
	model, _ = sendKey(t, model, keyEsc())
	model, _ = sendKey(t, model, key('a'))
	require.Equal(t, levelMessageList, model.level)
	model, cmd := sendKey(t, model, keyEsc())
	require.Equal(t, levelAggregates, model.level)
	assert.True(t, model.loading)
	assert.NotNil(t, cmd)

	staged, _ := sendKey(t, model, key('d'))
	assert.Empty(t, staged.selection.aggregateKeys)
	assert.Equal(t, modalNone, staged.modal)

	model = sendMsg(t, model, dataLoadedMsg{rows: []query.AggregateRow{makeRow("bob@example.com", 3)}, requestID: model.aggregateRequestID})
	assert.False(t, model.loading)
	model, _ = sendKey(t, model, key(' '))
	assertSelected(t, model, "bob@example.com")
}

// TestBackToSearchLeftWhileLoadingRerunsIt covers a message search left for a
// sub-grouping before its results arrived.
func TestBackToSearchLeftWhileLoadingRerunsIt(t *testing.T) {
	found := []query.MessageSummary{{ID: 42, SourceID: 1, SourceMessageID: "search-hit"}}
	model := searchFor(t, drilledIntoSender(t), "invoice")
	model.engine = &querytest.MockEngine{SearchFastResults: found, ListResults: deletionScopeMessages(2)}
	model, _ = sendKey(t, model, keyTab())
	require.Equal(t, levelDrillDown, model.level)
	model, cmd := sendKey(t, model, keyEsc())
	require.Equal(t, levelMessageList, model.level)
	assert.True(t, model.loading)
	require.NotNil(t, cmd)

	model = sendMsg(t, model, cmd())
	assert.False(t, model.loading)
	assert.Equal(t, found, model.messages)
}
