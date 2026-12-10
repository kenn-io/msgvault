package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/timeline"
)

// rebuildTimelineRows renders shared Markdown alongside entry line offsets so
// the TUI reuses the exact CLI projection for display and selection.
func (m *Model) rebuildTimelineRows() {
	state := &m.timelineState
	text, entries := timeline.MarkdownWithEntries(state.result)
	if text == "" {
		state.lines = nil
	} else {
		state.lines = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	state.entries = entries
	state.cursor = min(max(state.cursor, 0), max(len(state.entries)-1, 0))
}

func (m Model) renderTimelineView() string {
	modal := m.modal
	m.modal = modalNone
	title := m.styles.titleBar.Render(padRight("msgvault [Timeline]", max(m.width-2, 0)))
	var body string
	switch m.timelineState.reader {
	case timelineReaderMessage:
		if m.timelineState.err != nil && m.messageDetail == nil {
			errLine := ansi.Truncate(textutil.SanitizeTerminal(m.timelineState.err.Error()), max(m.width-2, 1), "…")
			body = m.fillScreenWithPageSize(errLine, 1, m.detailPageSize())
		} else {
			body = m.messageDetailView()
		}
	case timelineReaderMeeting:
		if m.timelineState.err != nil && m.timelineState.meeting.detail == nil {
			errLine := ansi.Truncate(textutil.SanitizeTerminal(m.timelineState.err.Error()), max(m.width-2, 1), "…")
			body = m.fillScreenWithPageSize(errLine, 1, m.detailPageSize())
		} else {
			m.meetingState = m.timelineState.meeting
			body = m.meetingDetailView()
		}
	default:
		maxLines := m.visibleRows()
		var statusLines []string
		if m.timelineState.loading {
			statusLines = append(statusLines, m.styles.stats.Render("Loading…"))
		}
		if m.timelineState.err != nil {
			errLine := ansi.Truncate(textutil.SanitizeTerminal(m.timelineState.err.Error()), max(m.width-2, 1), "…")
			statusLines = append(statusLines, errLine)
		}
		if len(statusLines) > maxLines {
			statusLines = statusLines[len(statusLines)-maxLines:]
		}
		contentBudget := max(maxLines-len(statusLines), 0)
		lines := make([]string, 0, maxLines)
		selectedLine := -1
		if len(m.timelineState.entries) > 0 {
			selectedLine = m.timelineState.entries[m.timelineState.cursor].Line
		}
		start := min(m.timelineState.scroll, max(len(m.timelineState.lines)-1, 0))
		for i := start; i < len(m.timelineState.lines) && len(lines) < contentBudget; i++ {
			line := ansi.Truncate(textutil.SanitizeTerminal(m.timelineState.lines[i]), max(m.width-2, 1), "…")
			if i == selectedLine {
				line = m.styles.cursorRow.Render(padRight(line, max(m.width-2, 1)))
			} else {
				line = m.styles.normalRow.Render(line)
			}
			lines = append(lines, line)
		}
		lines = append(lines, statusLines...)
		body = m.fillScreenWithPageSize(strings.Join(lines, "\n"), max(len(lines), 1), m.pageSize)
	}
	if modal != modalNone {
		m.modal = modal
		body = m.overlayModal(body)
	}
	footer := "r refresh · j/k move · [/] day · a around · w person · Enter open · Esc back · m mode · ? help"
	if m.timelineState.reader != timelineReaderNone {
		footer = "j/k scroll · PgUp/PgDn · Home/End · Esc back · m mode · ? help"
		if m.timelineState.err != nil {
			footer = "r retry · " + footer
		}
	}
	footerView := m.styles.stats.Render(footer)
	if m.timelineState.reader == timelineReaderMeeting && m.timelineState.meeting.detailSearchActive {
		footerView = m.meetingFooterView()
	}
	return fmt.Sprintf("%s\n%s\n%s", title, body, footerView)
}

var timelineHelpLines = []string{
	"Timeline",
	"",
	"j/k, arrows       Select an entry",
	"PgUp/PgDn         Scroll",
	"[ / ]             Previous / next archive day",
	"a                 Around the highlighted entry",
	"w                 Relationship with its first person",
	"Enter             Open details",
	"Esc               Back to timeline / previous request",
	"r                 Refresh / retry detail",
	"m                 Switch content mode",
	"?                 Help",
	"q / ctrl+c        Quit",
}
