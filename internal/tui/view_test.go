package tui

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/tui/actions"
)

func TestSemanticSearchPipeLiteralValidation(t *testing.T) {
	model := Model{searchMode: actions.SearchModeSemantic}
	require.NoError(t, model.searchInputValidationError("alpha | gamma"))
	assert.Error(t, model.searchInputValidationError("after:02/05/2026 budget"))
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
