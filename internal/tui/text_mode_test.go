package tui

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
