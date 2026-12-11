package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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

// searchFailedWhileSettingsOpen starts a semantic search, opens Settings, and
// delivers the search's error before R is pressed.
func searchFailedWhileSettingsOpen(t *testing.T, backend *fakeSettingsBackend) Model {
	t.Helper()
	model := NewBuilder().WithSize(160, 20).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	model.settingsBackend = backend

	model, search := sendKey(t, model, key('a'))
	require.NotNil(t, search)
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model = sendSettingsMsg(t, model, searchResultsMsg{
		query: model.searchQuery, searchMode: searchModeSemantic,
		err:       errors.New("vector query timed out"),
		requestID: model.searchRequestID, presentationGeneration: model.presentationGeneration,
	})
	require.Equal(t, modalError, model.modal)
	return model
}

// A restart that turns semantic search off supersedes a semantic search that
// failed while Settings was open: its error popup goes and the list says the
// search is unavailable.
func TestRestartTurningSemanticOffClearsTheFailedSearchsError(t *testing.T) {
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model := searchFailedWhileSettingsOpen(t, &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}})

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	assert.Equal(t, modalNone, model.modal)
	assert.NotContains(t, model.View().Content, "vector query timed out")
	assert.False(t, model.loading)
	assert.Empty(t, model.transitionBuffer)
	assertSearchUnavailableShown(t, model)
}

// A refused restart leaves semantic search as it was, so the failed search's
// error stays on screen.
func TestRefusedRestartKeepsTheFailedSearchsError(t *testing.T) {
	model := searchFailedWhileSettingsOpen(t, &fakeSettingsBackend{
		loads:      []SettingsSnapshot{restartPendingSnapshot()},
		restartErr: errors.New("msgvault couldn't restart: Restart is not available"),
	})

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.NotNil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)

	assert.Equal(t, modalError, model.modal)
	assert.Contains(t, model.View().Content, "vector query timed out")
}

// A restart that drops a semantic search still loading leaves an error from
// something else on screen.
func TestRestartDroppingSearchKeepsAnUnrelatedError(t *testing.T) {
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model := NewBuilder().WithSize(160, 20).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, search := sendKey(t, model, key('a'))
	require.NotNil(t, search)
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model.err = errors.New("couldn't load the thread")
	model.modal, model.modalResult = modalError, model.err.Error()

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())

	assert.Equal(t, modalError, model.modal)
	assert.Contains(t, model.View().Content, "couldn't load the thread")
}

// A restart that drops a semantic search still loading leaves the error of a
// message detail closed before it loaded, which failed while Settings was open.
func TestRestartDroppingSearchKeepsAClosedDetailsError(t *testing.T) {
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model := NewBuilder().WithSize(160, 20).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	model.settingsBackend = &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}}

	model, first := sendKey(t, model, key('a'))
	require.NotNil(t, first)
	model = sendSettingsMsg(t, model, searchResultsMsg{
		query: model.searchQuery, searchMode: searchModeSemantic, messages: makeMessages(3), totalCount: 3,
		requestID: model.searchRequestID, presentationGeneration: model.presentationGeneration,
	})
	model, open := sendKey(t, model, keyEnter())
	require.NotNil(t, open)
	require.Equal(t, levelMessageDetail, model.level)
	detail := messageDetailLoadedMsg{
		err:       errors.New("couldn't load the message"),
		requestID: model.detailRequestID, presentationGeneration: model.presentationGeneration,
	}
	model, _ = sendKey(t, model, keyEsc())
	model, _ = sendKey(t, model, keyEsc())
	model, search := sendKey(t, model, key('a'))
	require.NotNil(t, search)
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model = sendSettingsMsg(t, model, detail)
	require.Equal(t, modalError, model.modal)

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.Nil(t, model.semanticSearch)
	model, _ = sendKey(t, model, keyEsc())

	assert.Equal(t, modalError, model.modal)
	assert.Contains(t, model.View().Content, "couldn't load the message")
}

// Once a restart clears a failed search's error popup, clearing the search
// back to an empty folder shows the plain empty list rather than an empty
// results table.
func TestClearingSearchAfterRestartClearedItsErrorShowsNoMessages(t *testing.T) {
	restarted := restartPendingSnapshot()
	restarted.PendingRestart = false
	model := searchFailedWhileSettingsOpen(t, &fakeSettingsBackend{loads: []SettingsSnapshot{restartPendingSnapshot(), restarted}})
	model.preSearchMessages = []query.MessageSummary{}

	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	model, _ = sendKey(t, model, keyEsc())
	require.Equal(t, modalNone, model.modal)
	model, _ = sendKey(t, model, keyEsc())
	require.Empty(t, model.searchQuery)

	view := model.View().Content
	assert.Contains(t, view, "No messages")
	assert.NotContains(t, view, "No results found")
}

// unconfirmedRestartDraftSnapshot is a Settings snapshot with a pending restart
// and fields for an ordinary draft, a config secret draft, and a credential
// draft.
func unconfirmedRestartDraftSnapshot() SettingsSnapshot {
	pending := restartPendingSnapshot()
	pending.Fields = append(pending.Fields,
		SettingField{Key: "vector.api_key", Group: "archive", Label: "Config key", Kind: SettingKindSecret, Secret: &SecretSettingState{}},
		SettingField{
			Key: "vector.embeddings.api_key", Group: "archive", Label: "Embedding API key",
			Kind: SettingKindSecret, CredentialID: "vector.embeddings", Secret: &SecretSettingState{},
		},
	)
	return pending
}

// restartUnconfirmed presses R in Settings, lets the restart go unconfirmed,
// and then adds an ordinary draft and both kinds of secret draft.
func restartUnconfirmed(t *testing.T, model Model) Model {
	t.Helper()
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendSettingsMsg(t, model, load())
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	model = sendSettingsMsg(t, model, restart())
	require.True(t, model.settings.statusIsError)

	model.settings.drafts["analytics.engine"] = SettingUpdate{Key: "analytics.engine", Value: stringSettingValue("duckdb")}
	model.settings.configSecretDrafts["vector.api_key"] = ConfigSecretUpdate{Key: "vector.api_key", Action: "set", Value: "config-secret"}
	model.settings.credentialDrafts["vector.embeddings.api_key"] = CredentialUpdate{
		Key: "vector.embeddings.api_key", CredentialID: "vector.embeddings", Action: "set", Value: "credential-secret",
	}
	return model
}

// pressSettingsR presses R and delivers every message its command and the
// commands that follow from it produce.
func pressSettingsR(t *testing.T, model Model) Model {
	t.Helper()
	model, cmd := sendKey(t, model, key('R'))
	require.NotNil(t, cmd)
	for range 5 {
		if cmd == nil {
			return model
		}
		msg := cmd()
		_, batch := msg.(tea.BatchMsg)
		require.False(t, batch)
		var updated tea.Model
		updated, cmd = model.Update(msg)
		model = asModel(t, updated)
	}
	require.Nil(t, cmd)
	return model
}

func assertUnconfirmedRestartDraftsKept(t *testing.T, model Model) {
	t.Helper()
	assert.Contains(t, model.settings.drafts, "analytics.engine")
	assert.Contains(t, model.settings.configSecretDrafts, "vector.api_key")
	assert.Contains(t, model.settings.credentialDrafts, "vector.embeddings.api_key")
	view := model.renderView()
	assert.NotContains(t, view, "config-secret")
	assert.NotContains(t, view, "credential-secret")
}

func unconfirmedRestartErr() error {
	return fmt.Errorf("%w after 2 minutes. Run msgvault daemon status to check", ErrRestartUnconfirmed)
}

// A restart that finishes after the wait gave up turned semantic search off:
// R's reload picks that up and drops the semantic search still loading.
func TestReloadAfterUnconfirmedRestartTurnsSemanticSearchOff(t *testing.T) {
	restarted := unconfirmedRestartDraftSnapshot()
	restarted.PendingRestart = false
	backend := &fakeSettingsBackend{
		loads:      []SettingsSnapshot{unconfirmedRestartDraftSnapshot(), restarted},
		restartErr: unconfirmedRestartErr(),
	}
	model := NewBuilder().WithSize(160, 20).
		WithActiveSearch("find the invoice", searchModeSemantic).Build()
	model.inlineSearchActive = false
	model.searchQuery = "find the invoice"
	model.semanticSearch = &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		return nil, nil //nolint:nilnil // The restarted daemon has semantic search off.
	}
	model.settingsBackend = backend
	model, search := sendKey(t, model, key('a'))
	require.NotNil(t, search)
	model = restartUnconfirmed(t, model)

	model = pressSettingsR(t, model)

	assert.Equal(t, 1, backend.restarts)
	assert.Nil(t, model.semanticSearch)
	assert.False(t, model.settings.statusIsError)
	assert.NotContains(t, model.renderView(), "[R]")
	assertUnconfirmedRestartDraftsKept(t, model)
	model.settings.drafts = map[string]SettingUpdate{}
	model.settings.configSecretDrafts = map[string]ConfigSecretUpdate{}
	model.settings.credentialDrafts = map[string]CredentialUpdate{}
	model, _ = sendKey(t, model, keyEsc())
	require.False(t, model.settings.active)
	assert.Empty(t, model.transitionBuffer)
	assertSearchUnavailableShown(t, model)
}

// A restart that finishes after the wait gave up turned semantic search on:
// R's reload installs it.
func TestReloadAfterUnconfirmedRestartTurnsSemanticSearchOn(t *testing.T) {
	restarted := unconfirmedRestartDraftSnapshot()
	restarted.PendingRestart = false
	backend := &fakeSettingsBackend{
		loads:      []SettingsSnapshot{unconfirmedRestartDraftSnapshot(), restarted},
		restartErr: unconfirmedRestartErr(),
	}
	model := NewBuilder().WithSize(160, 20).Build()
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) { return searcher, nil }
	model.settingsBackend = backend
	model = restartUnconfirmed(t, model)

	model = pressSettingsR(t, model)

	assert.Equal(t, 1, backend.restarts)
	assert.Same(t, searcher, model.semanticSearch)
	assert.False(t, model.settings.statusIsError)
	assert.NotContains(t, model.renderView(), "[R]")
	assertUnconfirmedRestartDraftsKept(t, model)
}

// When R's reload or semantic search check fails after an unconfirmed
// restart, R tries again until both succeed, and the drafts stay.
func TestReloadAfterUnconfirmedRestartRetriesFailedChecks(t *testing.T) {
	restarted := unconfirmedRestartDraftSnapshot()
	restarted.PendingRestart = false
	backend := &fakeSettingsBackend{
		loads:      []SettingsSnapshot{unconfirmedRestartDraftSnapshot(), restarted},
		restartErr: unconfirmedRestartErr(),
	}
	model := NewBuilder().WithSize(160, 20).Build()
	old := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	model.semanticSearch = old
	searcher := &recordingSemanticSearcher{response: &query.SemanticMessageSearchResult{}}
	checks := 0
	model.refreshSemantic = func(context.Context) (query.SemanticMessageSearcher, error) {
		checks++
		if checks == 1 {
			return nil, errors.New("stats unavailable")
		}
		return searcher, nil
	}
	model.settingsBackend = backend
	model = restartUnconfirmed(t, model)

	backend.loadErr = errors.New("connection refused")
	model = pressSettingsR(t, model)
	assert.True(t, model.settings.statusIsError)
	assert.Contains(t, model.renderView(), "connection refused")
	assert.Same(t, old, model.semanticSearch)

	backend.loadErr = nil
	model = pressSettingsR(t, model)
	assert.True(t, model.settings.statusIsError)
	assert.Contains(t, strings.Join(strings.Fields(model.renderView()), " "), "stats unavailable")
	assert.Contains(t, model.renderView(), "[R]")
	assert.Same(t, old, model.semanticSearch)

	model = pressSettingsR(t, model)
	assert.Equal(t, 1, backend.restarts)
	assert.Equal(t, 2, checks)
	assert.Same(t, searcher, model.semanticSearch)
	assert.False(t, model.settings.statusIsError)
	assert.NotContains(t, model.renderView(), "[R]")
	assertUnconfirmedRestartDraftsKept(t, model)
}
