package tui

import (
	"context"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestSemanticSearchPipeLiteralValidation(t *testing.T) {
	model := Model{searchMode: actions.SearchModeSemantic}
	require.NoError(t, model.searchInputValidationError("alpha | gamma"))
	require.Error(t, model.searchInputValidationError("after:02/05/2026 budget"))
	assert.ErrorContains(t, model.searchInputValidationError("from:alice trip is:unread"), "see label:")
}

func TestInlineSearchUnsupportedOperators(t *testing.T) {
	for _, tc := range []struct {
		width       int
		query, want string
	}{
		{400, "is:unread in:inbox", `see label:; to search for that text, quote "in:inbox"`},
		{80, "older:1y from:alice@example.com subject:planning project notes", "not supported, see before:/older_than:"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			m := NewBuilder().WithSize(tc.width, 30).Build()
			m.searchInput.SetValue(tc.query)
			err := search.Parse(tc.query).Err()
			require.Error(t, err)
			m.inlineSearchError = err.Error()
			line := tuitest.StripANSI(m.inlineSearchLine("[Fast]", "[Fast]"))
			assert.NotContains(t, line, "\n")
			assert.Contains(t, line, tc.want)
			assert.LessOrEqual(t, lipgloss.Width(line), tc.width)
		})
	}
}

func TestMeetingSearchPipeOR(t *testing.T) {
	require := require.New(t)
	var captured *search.Query
	engine := &querytest.MockEngine{
		SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
			captured = q
			return nil, nil
		},
	}
	model := New(engine, Options{})
	loaded, ok := model.loadMeetingSearch("alpha | gamma", 0, false)().(meetingSearchLoadedMsg)
	require.True(ok)
	require.NoError(loaded.err)
	require.NotNil(captured)
	assert.True(t, captured.HasOR())
}
