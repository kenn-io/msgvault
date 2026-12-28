// Package settings implements the terminal settings editor and daemon controls.
package settings

import (
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/tui/render"
)

// Model keeps the request generation across opens, including while an old
// daemon response is still in flight.
//
//nolint:recvcheck // Update returns a copy. Editing and layout helpers mutate that copy.
type Model struct {
	settings          settingsState
	settingsBackend   Backend
	settingsRequestID uint64
	width, height     int
	Styles            *render.Styles
	Quitting          bool
}

func New(backend Backend, styles *render.Styles) Model {
	return Model{settingsBackend: backend, settings: newSettingsState(), Styles: styles}
}

func (m Model) Active() bool { return m.settings.active }

func (m *Model) Resize(width, height int) {
	visible := m.settingsFocusVisible()
	m.width, m.height = width, height
	if visible && !m.settingsFocusVisible() {
		m.revealSettingsFocus()
	}
}

// Update handles keys routed by the shell and asynchronous settings results.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if m.settings.active {
			return m.handleSettingsKeyPress(msg)
		}
		if msg.String() == "," {
			return m.openSettings()
		}
	case settingsLoadedMsg:
		return m.handleSettingsLoaded(msg)
	case settingsSavedMsg:
		return m.handleSettingsSaved(msg)
	case settingsRestartedMsg:
		return m.handleSettingsRestarted(msg)
	case peopleControlsLoadedMsg, peopleControlsActionMsg:
		return m.handlePeopleInferenceControlMsg(msg)
	case codexLoginStartedMsg, codexLoginPolledMsg, codexModelsLoadedMsg,
		codexProfileSavedMsg, codexCheckedMsg, codexConsentedMsg,
		codexSelectedMsg, codexStatusLoadedMsg, codexPollTickMsg:
		return m.handleCodexSettingsMsg(msg)
	}
	return m, nil
}
