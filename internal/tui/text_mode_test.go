package tui

import (
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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
	} {
		assert.Contains(help, want)
	}
	for _, email := range []string{"deletion", "selection", "Lists view", "Filter (", "View all messages"} {
		assert.NotContains(help, email)
	}
}

// textDrillModel holds three conversations: two with Ann, one in January and
// one in February, and one with Ben in February.
func textDrillModel(t *testing.T) Model {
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
