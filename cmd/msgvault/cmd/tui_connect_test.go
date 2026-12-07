package cmd

import (
	"errors"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingBrowser stands in for the browser the connection opens.
type recordingBrowser struct {
	started bool
	got     []tea.Msg
}

func (b *recordingBrowser) Init() tea.Cmd { b.started = true; return nil }
func (b *recordingBrowser) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	b.got = append(b.got, msg)
	return b, nil
}
func (b *recordingBrowser) View() tea.View { return tea.NewView("the browser") }

func TestTUIDrawsWhatItIsConnectingToBeforeTheConnectionIsMade(t *testing.T) {
	m := &tuiConnecting{target: "the local msgvault daemon"}

	_, _ = m.Update(tuiNoticeMsg("Starting local msgvault daemon (pid 42)."))

	view := m.View()
	assert.True(t, view.AltScreen)
	assert.Equal(t, "msgvault\n\nConnecting to the local msgvault daemon...\n"+
		"  Starting local msgvault daemon (pid 42).\n\nPress q to quit.\n", view.Content)
}

func TestTUIEndsWithTheErrorOfAConnectionThatFailed(t *testing.T) {
	refused := errors.New("connect to daemon: connection refused")
	m := &tuiConnecting{target: "the local msgvault daemon"}

	_, cmd := m.Update(tuiConnectFailedMsg{err: refused})

	require.NotNil(t, cmd, "the UI stayed open with no daemon to browse")
	assert.IsType(t, tea.QuitMsg{}, cmd())
	assert.Equal(t, refused, m.err)
}

func TestTUIBecomesTheBrowserOnceConnected(t *testing.T) {
	browser := &recordingBrowser{}
	m := &tuiConnecting{target: "the local msgvault daemon"}
	size := tea.WindowSizeMsg{Width: 120, Height: 40}
	_, _ = m.Update(size)

	_, _ = m.Update(tuiConnectedMsg{browser: browser})
	key := tea.KeyPressMsg{Code: 'q'}
	_, _ = m.Update(key)

	assert.True(t, browser.started)
	assert.Equal(t, []tea.Msg{size, key}, browser.got,
		"the browser gets the terminal size reported earlier, then every later message")
	assert.Equal(t, "the browser", m.View().Content)
}

func TestTUIQuitsOnAQuitKeyWhileConnecting(t *testing.T) {
	m := &tuiConnecting{target: "the local msgvault daemon"}

	_, cmd := m.Update(tea.KeyPressMsg{Code: 'q', Text: "q"})

	require.NotNil(t, cmd)
	assert.IsType(t, tea.QuitMsg{}, cmd())
	assert.NoError(t, m.err)
}
