package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestTextFooterCallsModeKeyNeutral(t *testing.T) {
	model := textAccountScopeModel(t)
	model.width = 120
	for _, level := range []textViewLevel{
		textLevelConversations, textLevelAggregate, textLevelDrillConversations, textLevelTimeline,
	} {
		model.textState.level = level
		footer := model.textFooterView()
		assert.Contains(t, footer, "m mode", "level %d", level)
		assert.NotContains(t, footer, "m email", "level %d", level)
	}
}

func TestTextHelpListsTextKeys(t *testing.T) {
	assert := assert.New(t)
	model := textAccountScopeModel(t)
	model.width, model.height = 100, 80
	model, _ = sendKey(t, model, key('?'))
	require.Equal(t, modalHelp, model.modal)

	help := strings.Join(model.activeHelpLines(), "\n")
	for _, want := range []string{
		"Texts Shortcuts", "Show all conversations (keeps account)",
		"Show texts by month", "Search texts", "Search this conversation",
		"Find in this message", "Shift-Tab", "Open Settings",
		"Ctrl+C      Quit without asking",
	} {
		assert.Contains(help, want)
	}
	for _, email := range []string{"deletion", "selection", "Lists view", "Filter (", "View all messages"} {
		assert.NotContains(help, email)
	}
}

// textDrillModel holds three conversations: two with Ann, one in January and
// one in February, and one with Ben in February.
func textDrillModel(t *testing.T, extraSQL ...string) Model {
	t.Helper()
	tdb := dbtest.NewTestDB(t, "../store/schema.sql")
	_, err := tdb.DB.ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (7, 'imessage', 'me@example.com');
		INSERT INTO participants (id, phone_number, display_name) VALUES
			(1, '+15550000001', 'Ann'), (2, '+15550000002', 'Ben');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title) VALUES
			(701, 7, 'chat-701', 'direct_chat', 'January with Ann'),
			(702, 7, 'chat-702', 'direct_chat', 'February with Ann'),
			(703, 7, 'chat-703', 'direct_chat', 'February with Ben');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sender_id, message_type, sent_at, size_estimate) VALUES
			(801, 701, 7, 'm-801', 1, 'imessage', '2026-01-05 10:00:00', 10),
			(802, 702, 7, 'm-802', 1, 'imessage', '2026-02-05 10:00:00', 10),
			(803, 703, 7, 'm-803', 2, 'imessage', '2026-02-06 10:00:00', 10),
			(804, 703, 7, 'm-804', 2, 'imessage', '2026-02-07 10:00:00', 10);
	`)
	require.NoError(t, err)
	for _, stmt := range extraSQL {
		_, err = tdb.DB.ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	model := New(query.NewSQLiteEngine(tdb.DB), Options{DataDir: t.TempDir(), Version: "test"})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model.loading = false
	return model
}

// textPress sends a key and applies the load it starts.
func textPress(t *testing.T, model Model, k tea.KeyPressMsg) Model {
	t.Helper()
	model, cmd := sendKey(t, model, k)
	require.NotNil(t, cmd)
	model = sendMsg(t, model, cmd())
	require.NoError(t, model.err)
	return model
}

func textConversationTitles(model Model) []string {
	var titles []string
	for _, c := range model.textState.conversations {
		titles = append(titles, c.Title)
	}
	return titles
}

func TestTextTimeDrillListsOnlyThatPeriod(t *testing.T) {
	assert := assert.New(t)
	model := textDrillModel(t)
	model = textPress(t, model, key('t'))
	require.Equal(t, []string{"2026-02", "2026-01"}, textAggregateKeys(model))

	model, _ = sendKey(t, model, keyDown())
	model = textPress(t, model, keyEnter())

	assert.Equal([]string{"January with Ann"}, textConversationTitles(model))
	assert.Equal("Time: 2026-01", model.textBreadcrumb())
}

func TestTextEnterBeforeRowsLoadStaysPut(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{key('t'), keyTab(), keyShiftTab()} {
		model := textPress(t, textDrillModel(t), keyTab())
		model = textPress(t, model, keyTab())
		require.NotEmpty(t, textAggregateKeys(model))

		model, _ = sendKey(t, model, k)
		model, cmd := sendKey(t, model, keyEnter())

		assert.Nil(t, cmd, "%s", k)
		assert.Empty(t, model.textState.breadcrumbs, "%s", k)
	}
}

func textAggregateKeys(model Model) []string {
	var keys []string
	for _, row := range model.textState.aggregateRows {
		keys = append(keys, row.Key)
	}
	return keys
}

func TestTextTabAfterDrillKeepsFilterOnCounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	model := textDrillModel(t)
	model = textPress(t, model, keyTab())
	model = textPress(t, model, keyTab())
	require.Equal(query.TextViewContactNames, model.textState.viewType)
	require.Equal([]string{"Ann", "Ben"}, slices.Sorted(slices.Values(textAggregateKeys(model))))
	if model.textState.aggregateRows[model.textState.cursor].Key != "Ann" {
		model, _ = sendKey(t, model, keyDown())
	}
	model = textPress(t, model, keyEnter())
	require.Len(model.textState.conversations, 2)

	model = textPress(t, model, keyTab())
	require.Len(model.textState.aggregateRows, 1)
	assert.Equal("imessage", model.textState.aggregateRows[0].Key)
	assert.Equal(int64(2), model.textState.aggregateRows[0].Count)
	assert.Equal("Name: Ann (by Sources)", model.textBreadcrumb())
	assert.Equal("2 msgs | 20 B", model.textStatsString())

	// Opening a second row adds to the filter and names both.
	model = textPress(t, model, keyEnter())
	require.Len(model.textState.conversations, 2)
	assert.Equal("Name: Ann > Source: imessage", model.textBreadcrumb())

	model = textPress(t, model, keyEsc())
	model = textPress(t, model, keyTab()) // Labels
	model = textPress(t, model, keyTab()) // Time
	require.Equal(query.TextViewTime, model.textState.viewType)
	model = textPress(t, model, keyTab())
	assert.Equal("Name: Ann (by Conversations)", model.textBreadcrumb())
	assert.Len(model.textState.conversations, 2)
}

// A second label would replace the first, while the row's count had both.
func TestTextTabSkipsLabelsWhileALabelIsOpen(t *testing.T) {
	assert := assert.New(t)
	model := textDrillModel(t, `
		INSERT INTO labels (id, source_id, source_label_id, name) VALUES
			(1, 7, 'work', 'Work'), (2, 7, 'trip', 'Trip');
		INSERT INTO message_labels (message_id, label_id) VALUES (801, 1), (802, 1), (802, 2), (803, 2);
	`)
	for model.textState.viewType != query.TextViewLabels {
		model = textPress(t, model, keyTab())
	}
	if model.textState.aggregateRows[model.textState.cursor].Key != "Work" {
		model, _ = sendKey(t, model, keyDown())
	}
	model = textPress(t, model, keyEnter())

	for _, k := range []tea.KeyPressMsg{keyTab(), keyShiftTab()} {
		walk := model
		for range query.TextViewTypeCount {
			walk = textPress(t, walk, k)
			assert.NotEqual(query.TextViewLabels, walk.textState.viewType, "%s", k)
		}
	}
}

func TestTextHeaderFitsTerminal(t *testing.T) {
	model := textDrillModel(t)
	model.width = 80
	model.textState.level = textLevelAggregate
	model.textState.viewType = query.TextViewSources
	model.textState.filter.ContactPhone = "+15550000001"
	model.textState.filter.ContactName = "Alexandra Featherstonehaug"
	model.textState.stats = &query.TotalStats{MessageCount: 123456, TotalSize: 5 << 30}

	lines := strings.Split(model.textHeaderView(), "\n")
	require.Len(t, lines, 2)
	assert.Equal(t, 80, lipgloss.Width(lines[1]))
	assert.Contains(t, lines[1], "123456 msgs")
}

// The conversation list is narrowed to the month; the conversation is not.
func TestTextConversationOpenedFromMonthShowsAllTexts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	model := textDrillModel(t, `
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, sender_id, message_type, sent_at, size_estimate) VALUES
			(805, 701, 7, 'm-805', 1, 'imessage', '2025-12-30 10:00:00', 10);
	`)
	model = textPress(t, model, key('t'))
	require.Contains(textAggregateKeys(model), "2026-01")
	for model.textState.aggregateRows[model.textState.cursor].Key != "2026-01" {
		model, _ = sendKey(t, model, keyDown())
	}
	model = textPress(t, model, keyEnter())
	require.Equal([]string{"January with Ann"}, textConversationTitles(model))

	model = textPress(t, model, keyEnter())
	assert.Len(model.textState.messages, 2)

	model = textPress(t, model, keyEsc())
	assert.Equal("Time: 2026-01", model.textBreadcrumb())
}

func TestTextHeaderKeepsMonthAndGrouping(t *testing.T) {
	model := textDrillModel(t)
	model.textState.filter.ContactPhone = "+15550000001"
	model.textState.filter.ContactName = "Alexandra Featherstonehaug"
	model.textState.filter.SourceType = "imessage"
	model.textState.filter.TimeRange.Period = "2026-01"
	model.textState.stats = &query.TotalStats{MessageCount: 123456, TotalSize: 5 << 30}

	model.width = 80
	model.textState.level = textLevelDrillConversations
	assert.Contains(t, strings.Split(model.textHeaderView(), "\n")[1], "2026-01")

	model.width = 60
	model.textState.level = textLevelAggregate
	model.textState.viewType = query.TextViewSources
	line := strings.Split(model.textHeaderView(), "\n")[1]
	assert.Contains(t, line, "2026-01")
	assert.Contains(t, line, "(by Sources)")
	assert.Equal(t, 60, lipgloss.Width(line))
}

// A conversation and search results are not what the list totals count.
func TestTextHeaderHasNoTotalOverMessages(t *testing.T) {
	model := textDrillModel(t)
	model = textPress(t, model, key('t'))
	model = textPress(t, model, keyEnter())
	require.Contains(t, model.textHeaderView(), "msgs")

	conversation := textPress(t, model, keyEnter())
	assert.NotContains(t, conversation.textHeaderView(), "msgs")

	search, _ := sendKey(t, model, key('/'))
	search, _ = sendKey(t, search, key('h'))
	search = textPress(t, search, keyEnter())
	require.True(t, search.textState.globalSearchTimeline)
	assert.NotContains(t, search.textHeaderView(), "msgs")
}

func TestTextListFooterOffersKeysThatWork(t *testing.T) {
	assertFooter := func(model Model, back bool) {
		t.Helper()
		footer := model.textFooterView()
		assert.Contains(t, footer, "A acct")
		assert.LessOrEqual(t, lipgloss.Width(footer), model.width)
		if back {
			assert.Contains(t, footer, "Esc back")
		} else {
			assert.NotContains(t, footer, "Esc back")
		}
	}

	model := textDrillModel(t)
	model.width = 80
	assertFooter(model, false) // first conversation list

	model = textPress(t, model, keyTab())
	assertFooter(model, false) // grouped list reached with Tab

	model = textPress(t, model, keyEnter())
	require.Equal(t, textLevelDrillConversations, model.textState.level)
	assertFooter(model, true) // opened row of a grouped list

	model = textPress(t, model, keyTab())
	assertFooter(model, true) // grouped list inside the opened row

	for model.textState.viewType != query.TextViewConversations {
		model = textPress(t, model, keyTab())
	}
	assertFooter(model, true) // conversation list reached with Tab

	model = textPress(t, model, keyEsc())
	assertFooter(model, false)
}

func TestTextListFooterFitsNarrowTerminalWithManyRows(t *testing.T) {
	model := textDrillModel(t)
	model.width = 80
	model = textPress(t, model, keyTab())
	model = textPress(t, model, keyEnter())
	model.textState.conversations = make([]query.ConversationRow, 2000)
	model.textState.cursor = 1999

	footer := model.textFooterView()
	assert.LessOrEqual(t, lipgloss.Width(footer), model.width)
	assert.Contains(t, footer, "2000/2000")
}

// failingTextSearchEngine fails its searches while fail is set.
type failingTextSearchEngine struct {
	query.TextEngine

	fail *bool
}

func (e failingTextSearchEngine) TextSearch(
	ctx context.Context, text string, sourceID *int64, limit, offset int,
) ([]query.MessageSummary, error) {
	if *e.fail {
		return nil, errors.New("synthetic")
	}
	return e.TextEngine.TextSearch(ctx, text, sourceID, limit, offset)
}

// retryTextSearch presses r on the error box and applies the search it repeats.
func retryTextSearch(t *testing.T, model Model) Model {
	t.Helper()
	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(t, cmd)
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		msg = batch[len(batch)-1]() // the spinner runs first
	}
	return sendMsg(t, model, msg)
}

func TestFailedTextSearchLeavesNoBackStep(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model := textDrillModel(t)
	fail := true
	model.textEngine = failingTextSearchEngine{TextEngine: model.textEngine, fail: &fail}

	failed := runTextSearch(t, model, "hello")
	require.Error(failed.err)
	assert.Empty(failed.textState.breadcrumbs)
	assert.NotContains(failed.textFooterView(), "Esc back")

	again := retryTextSearch(t, failed)
	assert.Empty(again.textState.breadcrumbs, "a retry that fails")

	fail = false
	found := retryTextSearch(t, again)
	require.True(found.textState.globalSearchTimeline)
	assert.Len(found.textState.breadcrumbs, 1)

	// Searching again from the results saves no step, so a failure keeps the
	// one that returns to the list.
	fail = true
	refined := runTextSearch(t, found, "hello")
	require.Error(refined.err)
	assert.Len(refined.textState.breadcrumbs, 1)
}

// submitTextSearch submits a search and returns its load still pending.
func submitTextSearch(t *testing.T, model Model, text string) (Model, tea.Cmd) {
	t.Helper()
	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue(text)
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(t, cmd)
	return model, cmd
}

func TestTextSearchResubmittedWhileLoadingSavesOneBackStep(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	list := textDrillModel(t)
	list = sendMsg(t, list, list.loadTextData()())
	require.Len(list.textState.conversations, 3)

	model, first := submitTextSearch(t, list, "hello")
	model, _ = sendKey(t, model, key('j')) // the list still takes keys
	model, second := submitTextSearch(t, model, "hello")
	model = sendMsg(t, sendMsg(t, model, first()), second())
	require.True(model.textState.globalSearchTimeline)
	assert.Len(model.textState.breadcrumbs, 1)

	back := textPress(t, model, keyEsc())
	assert.Equal(textLevelConversations, back.textState.level)
	assert.Equal(1, back.textState.cursor, "the row of the latest search")
	assert.NotContains(back.textFooterView(), "Esc back")

	fail := true
	list.textEngine = failingTextSearchEngine{TextEngine: list.textEngine, fail: &fail}
	model, first = submitTextSearch(t, list, "hello")
	model, second = submitTextSearch(t, model, "hello")
	model = sendMsg(t, sendMsg(t, model, first()), second())
	require.Error(model.err)
	assert.Empty(model.textState.breadcrumbs, "both searches fail")
}
