package tui

import (
	"context"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/tui/contactform"
	"go.kenn.io/msgvault/internal/tui/settings"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

type shellSettingsBackend struct {
	settings.Backend

	snapshot settings.Snapshot
}

func (b *shellSettingsBackend) LoadSettings(context.Context) (settings.Snapshot, error) {
	return b.snapshot, nil
}

func (b *shellSettingsBackend) RestartDaemon(context.Context) error {
	b.snapshot.PendingRestart = false
	return nil
}

func TestSettingsShortcutPreservesAndRestoresContentNavigation(t *testing.T) {
	assertions := assert.New(t)
	model := resizeModel(t, New(nil, Options{SettingsBackend: &shellSettingsBackend{}}), 100, 24)
	model.mode = modePeople
	model.peopleState.level = peopleLevelDirectory
	model.peopleState.cursor = 4

	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	assertions.True(model.settings.Active())
	assertions.Equal(modePeople, model.mode)
	assertions.Equal(peopleLevelDirectory, model.peopleState.level)
	assertions.Equal(4, model.peopleState.cursor)

	model = sendMsg(t, model, load())
	model, _ = sendKey(t, model, keyEsc())

	assertions.False(model.settings.Active())
	assertions.Equal(modePeople, model.mode)
	assertions.Equal(peopleLevelDirectory, model.peopleState.level)
	assertions.Equal(4, model.peopleState.cursor)
}

func TestSettingsShortcutAppearsInEveryModeHelp(t *testing.T) {
	for _, mode := range []tuiMode{modeEmail, modeTexts, modeMeetings, modePeople} {
		model := NewBuilder().WithSize(100, 80).Build()
		model.mode = mode
		assert.Contains(t, tuitest.StripANSI(model.renderHelpModal()), ",           Open Settings")
	}
}

func TestSettingsShortcutDoesNotStealCommaFromActiveTextInputs(t *testing.T) {
	t.Run("email search", func(t *testing.T) {
		model := NewBuilder().Build()
		model, _ = sendKey(t, model, key('/'))
		require.True(t, model.inlineSearchActive)

		model, _ = sendKey(t, model, key(','))

		assert.False(t, model.settings.Active())
		assert.Equal(t, ",", model.searchInput.Value())
	})

	t.Run("meeting search", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modeMeetings
		model, _ = sendKey(t, model, key('/'))
		require.True(t, model.meetingState.searchActive)

		model, _ = sendKey(t, model, key(','))

		assert.False(t, model.settings.Active())
		assert.Equal(t, ",", model.meetingState.searchInput.Value())
	})

	t.Run("people search", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modePeople
		model, _ = sendKey(t, model, key('/'))
		require.True(t, model.peopleState.directory.SearchActive)

		model, _ = sendKey(t, model, key(','))

		assert.False(t, model.settings.Active())
		assert.Equal(t, ",", model.peopleState.directory.SearchInput.Value())
	})

	t.Run("message detail search", func(t *testing.T) {
		model := NewBuilder().Build()
		model.level = levelMessageDetail
		model, _ = sendKey(t, model, key('/'))
		require.True(t, model.detailSearchActive)

		model, _ = sendKey(t, model, key(','))

		assert.False(t, model.settings.Active())
		assert.Equal(t, ",", model.detailSearchInput.Value())
	})

	t.Run("attribute editor", func(t *testing.T) {
		model := NewBuilder().Build()
		model.mode = modePeople
		model.peopleState.form = contactform.Field()

		model, _ = sendKey(t, model, key(','))

		assert.False(t, model.settings.Active())
		assert.Equal(t, ",", model.peopleState.form.NameInput.Value())
	})
}

func TestSettingsRendersAboveFrozenContentTransitionAndRestoresIt(t *testing.T) {
	model := resizeModel(t, New(nil, Options{SettingsBackend: &shellSettingsBackend{}}), 100, 24)
	model.transitionBuffer = "exact frozen content frame"

	model, load := sendKey(t, model, key(','))
	model = sendMsg(t, model, load())
	settingsView := model.View().Content
	assert.Contains(t, settingsView, "Settings")
	assert.NotContains(t, settingsView, "exact frozen content frame")

	model, _ = sendKey(t, model, keyEsc())
	assert.Equal(t, "exact frozen content frame", model.View().Content)
}

func TestSettingsDiscardPreservesMeetingCursor(t *testing.T) {
	enabled := true
	backend := &shellSettingsBackend{snapshot: settings.Snapshot{
		Groups: []settings.Group{{ID: "archive", Label: "Archive"}},
		Fields: []settings.Field{{Key: "analytics.auto_build_cache", Group: "archive", Label: "Build cache automatically", Kind: settings.KindBoolean, Value: &settings.Value{Boolean: &enabled}}},
	}}
	model := resizeModel(t, New(nil, Options{SettingsBackend: backend}), 120, 30)
	model.mode = modeMeetings
	model.meetingState.cursor = 3
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendMsg(t, model, load())
	model, _ = sendKey(t, model, key(' '))
	model, _ = sendKey(t, model, keyEsc())
	require.Contains(t, model.renderView(), "Discard unsaved changes")
	model, _ = sendKey(t, model, keyEnter())
	require.True(t, model.settings.Active())
	model, _ = sendKey(t, model, key('y'))
	assert.False(t, model.settings.Active())
	assert.Equal(t, modeMeetings, model.mode)
	assert.Equal(t, 3, model.meetingState.cursor)
}

func TestSettingsRestartPreservesMessageSelection(t *testing.T) {
	backend := &shellSettingsBackend{snapshot: settings.Snapshot{PendingRestart: true}}
	model := resizeModel(t, New(nil, Options{SettingsBackend: backend}), 120, 30)
	model, load := sendKey(t, model, key(','))
	require.NotNil(t, load)
	model = sendMsg(t, model, load())
	model.selection.messageIDs[7] = true
	model, restart := sendKey(t, model, key('R'))
	require.NotNil(t, restart)
	for _, k := range []tea.KeyPressMsg{key('p'), key('i'), key('R'), keyEsc()} {
		var cmd tea.Cmd
		model, cmd = sendKey(t, model, k)
		assert.Nil(t, cmd)
	}
	model = sendMsg(t, model, restart())
	assert.Contains(t, model.renderView(), "msgvault restarted.")
	assert.True(t, model.selection.messageIDs[7])
	model, _ = sendKey(t, model, keyEsc())
	assert.False(t, model.settings.Active())
	assert.True(t, model.selection.messageIDs[7])
}
