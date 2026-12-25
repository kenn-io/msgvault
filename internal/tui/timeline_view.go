package tui

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/timeline"
	"go.kenn.io/msgvault/internal/tui/render"
)

type timelineRowKind uint8

const (
	timelineRowText timelineRowKind = iota
	timelineRowHeading
	timelineRowEntry
	timelineRowQuote
)

// timelineRow is one display line of the timeline body.
type timelineRow struct {
	kind timelineRowKind
	text string
}

const (
	timelineIndent     = "   "
	timelineQuoteBar   = "│ "
	timelineBullet     = "• "
	timelineBulletHang = "  "
)

// rebuildTimelineRows turns the shared Markdown projection into display rows.
// The `#` title moves to the breadcrumb, Markdown markers become styling, and
// long header text wraps, so each entry's line is remapped to its display row.
func (m *Model) rebuildTimelineRows() {
	state := &m.timelineState
	text, entries := timeline.MarkdownWithEntries(state.result)
	state.title, state.rows, state.entries = "", nil, nil
	if text == "" {
		state.cursor, state.scroll = 0, 0
		return
	}
	entryAt := make(map[int]int, len(entries))
	for i, entry := range entries {
		entryAt[entry.Line] = i
	}
	wrapWidth := max(m.width-lipgloss.Width(timelineIndent)-2, 20)
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	rows := make([]timelineRow, 0, len(lines))
	rendered := make([]timeline.RenderedEntry, 0, len(entries))
	appendWrapped := func(kind timelineRowKind, text, first, rest string, width int) {
		for i, part := range render.WrapText(text, width) {
			prefix := rest
			if i == 0 {
				prefix = first
			}
			rows = append(rows, timelineRow{kind: kind, text: prefix + part})
		}
	}
	for i, raw := range lines {
		line := strings.ReplaceAll(textutil.SanitizeTerminal(raw), "\t", " ")
		if idx, ok := entryAt[i]; ok {
			rendered = append(rendered, timeline.RenderedEntry{Line: len(rows), Entry: entries[idx].Entry})
			rows = append(rows, timelineRow{kind: timelineRowEntry, text: strings.TrimPrefix(line, "- ")})
			continue
		}
		switch {
		case i == 0 && strings.HasPrefix(line, "# "):
			state.title = strings.TrimPrefix(line, "# ")
		case strings.HasPrefix(line, "### "):
			rows = append(rows, timelineRow{kind: timelineRowHeading, text: strings.TrimPrefix(line, "### ")})
		case strings.HasPrefix(line, "## "):
			rows = append(rows, timelineRow{kind: timelineRowHeading, text: strings.TrimPrefix(line, "## ")})
		case strings.HasPrefix(line, "> "):
			appendWrapped(timelineRowQuote, strings.TrimPrefix(line, "> "), "", "", wrapWidth-lipgloss.Width(timelineQuoteBar))
		case strings.HasPrefix(line, "- "):
			item := strings.TrimPrefix(line, "- ")
			if strings.HasPrefix(item, "(") && strings.HasSuffix(item, ")") {
				// A parenthesized placeholder stands in for an empty day.
				appendWrapped(timelineRowText, item[1:len(item)-1], "", "", wrapWidth)
				continue
			}
			appendWrapped(timelineRowText, item, timelineBullet, timelineBulletHang, wrapWidth-lipgloss.Width(timelineBullet))
		case line == "":
			if len(rows) > 0 {
				rows = append(rows, timelineRow{})
			}
		default:
			appendWrapped(timelineRowText, line, "", "", wrapWidth)
		}
	}
	state.rows, state.entries = rows, rendered
	state.cursor = min(max(state.cursor, 0), max(len(state.entries)-1, 0))
	state.scroll = min(max(state.scroll, 0), m.timelineMaxScroll())
}

// timelineVisibleRows is the number of body rows between the two header lines
// and the info line above the footer.
func (m Model) timelineVisibleRows() int {
	return max(m.pageSize+1, 1)
}

func (m Model) timelineMaxScroll() int {
	return max(len(m.timelineState.rows)-m.timelineVisibleRows(), 0)
}

func (m Model) renderTimelineView() string {
	modal := m.modal
	m.modal = modalNone
	var body string
	switch m.timelineState.reader {
	case timelineReaderMessage:
		if m.timelineState.err != nil && m.messageDetail == nil {
			body = m.fillScreenDetail(m.timelineErrorLine())
		} else {
			body = m.messageDetailView()
		}
	case timelineReaderMeeting:
		if m.timelineState.err != nil && m.timelineState.meeting.detail == nil {
			body = m.fillScreenDetail(m.timelineErrorLine())
		} else {
			m.meetingState = m.timelineState.meeting
			body = m.meetingDetailView()
		}
	default:
		body = m.timelineListView()
	}
	if modal != modalNone {
		m.modal = modal
		body = m.overlayModal(body)
	}
	return fmt.Sprintf("%s\n%s\n%s", m.timelineHeaderView(), body, m.timelineFooterView())
}

func (m Model) timelineErrorLine() string {
	text := render.TruncateToWidth(" "+textutil.SanitizeTerminal(m.timelineState.err.Error()), max(m.width, 1))
	return m.styles.Err.Render(render.PadRight(text, m.width))
}

func (m Model) timelineHeaderView() string {
	titleText := "msgvault"
	if m.version != "" && m.version != "dev" && m.version != "unknown" {
		titleText = fmt.Sprintf("msgvault [%s]", m.version)
	}
	line1 := m.styles.TitleBar.Render(render.PadRight(titleText+" [Timeline]", max(m.width-2, 0)))

	state := m.timelineState
	breadcrumb := "Timeline"
	if state.title != "" {
		breadcrumb = state.title
	}
	position := ""
	switch state.reader {
	case timelineReaderNone:
		if len(state.entries) > 0 {
			position = fmt.Sprintf("%d/%d ", state.cursor+1, len(state.entries))
		}
	case timelineReaderMessage:
		breadcrumb += " / " + timelineReaderSubject(m.messageDetail != nil, func() string { return m.messageDetail.Subject })
	case timelineReaderMeeting:
		breadcrumb += " / " + timelineReaderSubject(state.meeting.detail != nil, func() string { return state.meeting.detail.Subject })
	}
	right := m.styles.Stats.Render(position)
	room := max(m.width-lipgloss.Width(right)-4, 1)
	left := m.styles.Stats.Render(" " + render.TruncateRunes(breadcrumb, room) + " ")
	gap := max(m.width-lipgloss.Width(left)-lipgloss.Width(right), 0)
	return line1 + "\n" + left + strings.Repeat(" ", gap) + right
}

func timelineReaderSubject(loaded bool, subject func() string) string {
	if !loaded {
		return "Loading…"
	}
	return render.TruncateRunes(textutil.SanitizeTerminal(subject()), 50)
}

func (m Model) timelineListView() string {
	state := m.timelineState
	visible := m.timelineVisibleRows()
	blank := m.styles.NormalRow.Render(strings.Repeat(" ", max(m.width, 0)))
	lines := make([]string, 0, visible+1)
	switch {
	case len(state.rows) > 0:
		selected := -1
		if len(state.entries) > 0 {
			selected = state.entries[state.cursor].Line
		}
		start := min(max(state.scroll, 0), m.timelineMaxScroll())
		for i := start; i < len(state.rows) && len(lines) < visible; i++ {
			lines = append(lines, m.renderTimelineRow(state.rows[i], i == selected))
		}
	case state.loading:
		lines = append(lines, m.styles.Loading.Render(render.PadRight(m.spinnerIndicator()+" Loading timeline...", m.width)))
	case state.err != nil:
		lines = append(lines, m.timelineErrorLine())
	}
	for len(lines) < visible {
		lines = append(lines, blank)
	}

	// The info line reports a failed refresh, a notice, or a refresh in flight
	// while the previous result stays on screen.
	switch {
	case len(state.rows) > 0 && state.err != nil:
		lines = append(lines, m.timelineErrorLine())
	case m.flashMessage != "":
		lines = append(lines, m.styles.Flash.Render(render.PadRight(" "+m.flashMessage, m.width)))
	case len(state.rows) > 0 && state.loading:
		lines = append(lines, m.renderInfoLine(m.spinnerIndicator()+" Loading timeline...", true))
	default:
		lines = append(lines, blank)
	}
	return strings.Join(lines, "\n")
}

func (m Model) renderTimelineRow(row timelineRow, selected bool) string {
	width := max(m.width, 1)
	switch row.kind {
	case timelineRowHeading:
		return m.styles.TableHeader.Render(render.PadRight(render.TruncateToWidth(" "+row.text, width), width))
	case timelineRowEntry:
		indicator, style := listIndicatorBlank, m.styles.NormalRow
		if selected {
			indicator, style = "▶  ", m.styles.CursorRow
		}
		line := indicator + row.text
		if lipgloss.Width(line) > width {
			line = render.TruncateToWidth(line, max(width-1, 1)) + "…"
		}
		return style.Render(render.PadRight(line, width))
	case timelineRowQuote:
		bar := m.styles.Separator.Render(timelineQuoteBar)
		return m.styles.NormalRow.Render(render.PadRight(timelineIndent+bar+row.text, width))
	case timelineRowText:
		return m.styles.NormalRow.Render(render.PadRight(render.TruncateToWidth(timelineIndent+row.text, width), width))
	}
	return ""
}

func (m Model) timelineFooterView() string {
	state := m.timelineState
	if state.reader == timelineReaderMeeting && state.meeting.detailSearchActive {
		m.meetingState = state.meeting
		return m.meetingFooterView()
	}
	narrow := m.width < 60
	var keys []string
	switch {
	case state.reader != timelineReaderNone && narrow:
		keys = []string{helpLabelVertical, "/", helpLabelEsc, "?"}
	case state.reader != timelineReaderNone:
		keys = []string{helpLabelUp, helpLabelDown, "/ find", helpLabelBack, helpLabelMode, helpLabelHelp}
	case narrow:
		keys = []string{helpLabelVertical, "[/]", "a", "w", helpLabelEnter, helpLabelEsc, "?"}
	default:
		keys = []string{helpLabelUp, helpLabelDown, "[/] day", "t today", "a around", "w person", helpLabelEnter, "r refresh", helpLabelBack, helpLabelMode, helpLabelHelp}
	}
	if state.reader != timelineReaderNone && state.err != nil {
		keys = append([]string{"r retry"}, keys...)
	}
	contentWidth := max(m.width-2, 1)
	// Keys that the help modal also lists give way before the line truncates.
	for _, optional := range []string{"r refresh", "t today", helpLabelMode} {
		if lipgloss.Width(" "+strings.Join(keys, " │ ")) <= contentWidth {
			break
		}
		keys = slices.DeleteFunc(keys, func(key string) bool { return key == optional })
	}
	footer := render.TruncateToWidth(" "+strings.Join(keys, " │ "), contentWidth)
	return m.styles.Footer.Render(render.PadRight(footer, contentWidth))
}

var timelineHelpLines = []string{
	"Timeline Shortcuts",
	"",
	"Navigation",
	"  ↑/k, ↓/j    Select an entry or scroll a reader",
	"  Ctrl+p/n    Select an entry or scroll a reader",
	"  PgUp/PgDn   Page up/down",
	"  Home        Go to the first entry",
	"  End/G       Go to the last entry and trailing notes",
	"  Enter       Open the message or meeting",
	"  Esc         Back to the timeline or the previous view",
	"",
	"Views",
	"  [ / ]       Previous/next day",
	"  t           Today",
	"  a           Activity around the selected entry",
	"  w           Person timeline for the entry's first person",
	"  r           Refresh, or retry a failed load",
	"",
	"Readers",
	"  /           Find in the open message or transcript",
	"",
	"Other",
	"  m           Switch content mode",
	"  ,           Open Settings",
	"  ?           Show this help",
	"  q           Quit",
	"",
	"[↑/↓] Scroll  [Any other key] Close",
}
