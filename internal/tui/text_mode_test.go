package tui

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		"Texts Shortcuts", "Show all conversations and clear filters",
		"Jump to Time view", "Search all texts", "Search this conversation",
		"Find in message", "Shift-Tab", "Open Settings",
	} {
		assert.Contains(help, want)
	}
	for _, email := range []string{"deletion", "selection", "Lists view", "Filter (", "View all messages"} {
		assert.NotContains(help, email)
	}
}
