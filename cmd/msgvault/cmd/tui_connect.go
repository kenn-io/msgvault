package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// daemonNoticesKey carries where the progress of connecting to the daemon is
// written.
type daemonNoticesKey struct{}

// withDaemonNotices sends the progress lines of a daemon connection made
// under the returned context to w.
func withDaemonNotices(ctx context.Context, w io.Writer) context.Context {
	return context.WithValue(ctx, daemonNoticesKey{}, w)
}

// daemonNotices is where a daemon connection reports its progress: the
// terminal's standard error, unless the caller owns the terminal.
func daemonNotices(ctx context.Context) io.Writer {
	if w, ok := ctx.Value(daemonNoticesKey{}).(io.Writer); ok {
		return w
	}
	return os.Stderr
}

// tuiConnecting is the terminal UI before it has a daemon to browse. It
// draws at once, shows what the connection is doing, and becomes the browser
// when the connection is made.
//
// A connection that fails ends the UI. The failure is the result of the
// command, so it is printed on the terminal the UI gives back, with the same
// text and exit code as a command that never opened a UI.
type tuiConnecting struct {
	// target names what is being connected to.
	target  string
	notices []string
	size    *tea.WindowSizeMsg
	// browser is the UI once connected.
	browser tea.Model
	// err is why the connection failed.
	err error
}

type (
	// tuiConnectedMsg carries the browser built on the new connection.
	tuiConnectedMsg struct{ browser tea.Model }
	// tuiConnectFailedMsg carries why no connection was made.
	tuiConnectFailedMsg struct{ err error }
	// tuiNoticeMsg is one line of connection progress.
	tuiNoticeMsg string
)

func (m *tuiConnecting) Init() tea.Cmd { return nil }

func (m *tuiConnecting) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.browser != nil {
		var cmd tea.Cmd
		m.browser, cmd = m.browser.Update(msg)
		return m, cmd
	}
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.size = &msg
	case tuiNoticeMsg:
		m.notices = append(m.notices, string(msg))
	case tuiConnectFailedMsg:
		m.err = msg.err
		return m, tea.Quit
	case tuiConnectedMsg:
		m.browser = msg.browser
		cmd := m.browser.Init()
		if m.size != nil {
			// The browser lays itself out from the size the terminal
			// reported while the connection was being made.
			var sized tea.Cmd
			m.browser, sized = m.browser.Update(*m.size)
			cmd = tea.Batch(cmd, sized)
		}
		return m, cmd
	case tea.KeyPressMsg:
		if key := msg.String(); key == "q" || key == "ctrl+c" || key == "esc" {
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *tuiConnecting) View() tea.View {
	if m.browser != nil {
		return m.browser.View()
	}
	var b strings.Builder
	b.WriteString("msgvault\n\nConnecting to " + m.target + "...\n")
	for _, notice := range m.notices {
		b.WriteString("  " + notice + "\n")
	}
	b.WriteString("\nPress q to quit.\n")
	view := tea.NewView(b.String())
	view.AltScreen = true
	return view
}

// tuiNoticeWriter turns connection progress into lines for the connecting
// screen. The UI owns the terminal, so the lines must not be written to it.
type tuiNoticeWriter struct{ send func(tea.Msg) }

func (w tuiNoticeWriter) Write(p []byte) (int, error) {
	for line := range bytes.Lines(p) {
		if text := strings.TrimSpace(string(line)); text != "" {
			w.send(tuiNoticeMsg(text))
		}
	}
	return len(p), nil
}
