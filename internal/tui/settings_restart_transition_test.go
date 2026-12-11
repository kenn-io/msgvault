package tui

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
)

// A restart that drops the semantic search the a key started must unfreeze
// the screen that key froze, since the dropped answer never arrives to do it.
func TestRestartDroppingSearchFromAllMessagesUnfreezesTheScreen(t *testing.T) {
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model := NewBuilder().WithSize(160, 20).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.semanticSearch = searcher
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, search := sendKey(t, model, key('a'))
	require.NotNil(t, search)
	require.NotEmpty(t, model.transitionBuffer)

	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	assert.Empty(t, model.transitionBuffer)
	assertSearchUnavailableShown(t, model)
}
