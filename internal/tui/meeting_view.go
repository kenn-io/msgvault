package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/render"
)

func (m Model) renderMeetingView() string {
	body := m.meetingListView()
	if m.meetingState.level == meetingLevelDetail {
		body = m.meetingDetailView()
	}
	return fmt.Sprintf("%s\n%s\n%s",
		m.meetingHeaderView(),
		body,
		m.meetingFooterView(),
	)
}

func (m Model) meetingHeaderView() string {
	titleText := "msgvault"
	if m.version != "" && m.version != "dev" && m.version != "unknown" {
		titleText = fmt.Sprintf("msgvault [%s]", m.version)
	}
	scope := "All Sources"
	if m.meetingState.sourceID != nil {
		scope = m.meetingSourceLabel(*m.meetingState.sourceID)
	}
	line1 := m.styles.TitleBar.Render(render.PadRight(
		fmt.Sprintf("%s [Meetings] - %s", titleText, scope),
		max(m.width-2, 0),
	))
	breadcrumb := "Meetings"
	if m.meetingState.level == meetingLevelDetail {
		breadcrumb += " / "
		if m.meetingState.detail != nil {
			breadcrumb += render.TruncateRunes(textutil.SanitizeTerminal(m.meetingState.detail.Subject), 50)
		} else {
			breadcrumb += "Loading…"
		}
	}
	line2 := m.styles.Stats.Render(fmt.Sprintf(" %s | %d meetings ", breadcrumb, len(m.meetingState.messages)))
	return line1 + "\n" + render.PadRight(line2, m.width)
}

func (m Model) meetingSourceLabel(sourceID int64) string {
	if sourceID == 0 {
		return "—"
	}
	for _, account := range m.accounts {
		if account.ID != sourceID {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(account.SourceType)) {
		case meetingSourceOmi:
			return "Omi"
		case meetingSourceGranola:
			return "Granola"
		case meetingSourceCircleback:
			return "Circleback"
		case meetingSourcePlaud:
			return "Plaud"
		case meetingSourcePocket:
			return "Pocket"
		case meetingSourceNotion:
			return "Notion"
		case meetingSourceHex:
			return "Hex"
		case meetingSourceMuesli:
			return "Muesli"
		case meetingSourceTwilio:
			return "Twilio"
		case meetingSourceBland:
			return "Bland"
		case meetingSourceTwenty:
			return "Twenty"
		case meetingSourceImported:
			if account.DisplayName != "" {
				return textutil.SanitizeTerminal(account.DisplayName)
			}
			if account.Identifier != "" {
				return textutil.SanitizeTerminal(account.Identifier)
			}
			return "Imported"
		}
		if account.DisplayName != "" {
			return textutil.SanitizeTerminal(account.DisplayName)
		}
		if account.Identifier != "" {
			return textutil.SanitizeTerminal(account.Identifier)
		}
		return "—"
	}
	return "—"
}

func meetingColumnWidths(width int) (date, title, organizer, source int) {
	available := max(width-9, 31)
	date = min(16, max(8, available/6))
	source = min(12, max(6, available/8))
	organizer = min(24, max(8, available/5))
	title = max(available-date-organizer-source, 9)
	return date, title, organizer, source
}

func (m Model) meetingListView() string {
	if len(m.meetingState.messages) == 0 && !m.loading && m.err == nil &&
		!m.meetingState.searchActive && m.meetingState.searchQuery == "" {
		message := "No meetings found. Sync a provider or import meetings."
		if len(m.meetingAccounts()) == 0 {
			message = "No meeting sources configured. Add a provider or import meetings to begin."
		}
		content := m.fillScreen(m.styles.NormalRow.Render(render.PadRight(message, m.width)))
		if m.modal != modalNone {
			return m.overlayModal(content)
		}
		return content
	}

	dateWidth, titleWidth, organizerWidth, sourceWidth := meetingColumnWidths(m.width)
	rowFormat := "   %-*s  %-*s  %-*s  %-*s"
	var sb strings.Builder
	header := fmt.Sprintf(rowFormat,
		dateWidth, "Date",
		titleWidth, "Title",
		organizerWidth, "Organizer",
		sourceWidth, "Source",
	)
	sb.WriteString(m.styles.TableHeader.Render(render.PadRight(header, m.width)))
	sb.WriteString("\n")
	sb.WriteString(m.styles.Separator.Render(strings.Repeat("─", max(m.width, 0))))
	sb.WriteString("\n")

	end := min(m.meetingState.scrollOffset+m.pageSize-1, len(m.meetingState.messages))
	if len(m.meetingState.messages) == 0 && !m.loading {
		sb.WriteString(m.styles.NormalRow.Render(render.PadRight("   No results found", m.width)))
		sb.WriteString("\n")
	}
	for i := m.meetingState.scrollOffset; i < end; i++ {
		meeting := m.meetingState.messages[i]
		indicator := listIndicatorBlank
		style := m.styles.NormalRow
		if i == m.meetingState.cursor {
			indicator = "▶  "
			style = m.styles.CursorRow
		}
		organizer := meeting.FromName
		if organizer == "" {
			organizer = meeting.FromEmail
		}
		row := indicator + fmt.Sprintf("%-*s  %-*s  %-*s  %-*s",
			dateWidth, render.TruncateRunes(textutil.FormatMessageDate(meeting.SentAt, "2006-01-02 15:04"), dateWidth),
			titleWidth, render.TruncateRunes(textutil.SanitizeTerminal(meeting.Subject), titleWidth),
			organizerWidth, render.TruncateRunes(textutil.SanitizeTerminal(organizer), organizerWidth),
			sourceWidth, render.TruncateRunes(m.meetingSourceLabel(meeting.SourceID), sourceWidth),
		)
		sb.WriteString(style.Render(render.PadRight(row, m.width)))
		sb.WriteString("\n")
	}

	usedRows := end - m.meetingState.scrollOffset
	if len(m.meetingState.messages) == 0 && !m.loading {
		usedRows = 1
	}
	for i := usedRows; i < m.pageSize-1; i++ {
		sb.WriteString(m.styles.NormalRow.Render(strings.Repeat(" ", max(m.width, 0))))
		sb.WriteString("\n")
	}
	info := ""
	if m.meetingState.searchActive {
		info = "[Transcript]/" + m.meetingState.searchInput.View()
	} else if m.meetingState.searchQuery != "" {
		info = fmt.Sprintf(" Search: %q [Transcript]", m.meetingState.searchQuery)
	} else if m.loading {
		info = m.spinnerIndicator() + " Loading meetings..."
	}
	sb.WriteString(m.renderInfoLine(info, m.loading))

	content := sb.String()
	if m.modal != modalNone {
		return m.overlayModal(content)
	}
	return content
}

func (m Model) meetingFooterView() string {
	keys := []string{helpLabelUp, helpLabelDown, helpLabelEnter, "A source", "/ search", helpLabelMode, helpLabelHelp}
	if m.width < 60 {
		keys = []string{helpLabelVertical, helpLabelEnter, "/", "m", "?"}
	}
	if m.meetingState.level == meetingLevelDetail {
		keys = []string{helpLabelUp, helpLabelDown, "←/h prev", "→/l next", "/ find", helpLabelBack, helpLabelMode, helpLabelHelp}
		if m.width < 60 {
			keys = []string{helpLabelVertical, "←/→", "/", helpLabelEsc, "?"}
		}
		if m.meetingState.detailSearchActive {
			keys = []string{"[Find]/" + m.meetingState.detailSearchInput.View(), "Enter find", "Esc cancel"}
		}
	}
	footer := " " + strings.Join(keys, " │ ")
	contentWidth := max(m.width-2, 1)
	if len(m.meetingState.messages) > 0 {
		position := fmt.Sprintf(" %d/%d ", m.meetingState.cursor+1, len(m.meetingState.messages))
		gap := contentWidth - lipgloss.Width(footer) - lipgloss.Width(position)
		if gap >= 1 {
			footer += strings.Repeat(" ", gap) + position
		}
	}
	footer = render.TruncateToWidth(footer, contentWidth)
	return m.styles.Footer.Render(render.PadRight(footer, contentWidth))
}

func (m Model) meetingDetailLines() []string {
	detail := m.meetingState.detail
	if detail == nil {
		return nil
	}
	lines := []string{
		"Title: " + textutil.SanitizeTerminal(detail.Subject),
		"When: " + textutil.FormatMessageDate(detail.SentAt, "Mon, 02 Jan 2006 15:04:05 MST"),
	}
	if detail.RelatedMessageID != nil {
		lines = append(lines, fmt.Sprintf("Related message: %d", *detail.RelatedMessageID))
	}
	for _, id := range detail.LinkedMessageIDs {
		lines = append(lines, fmt.Sprintf("Linked message: %d", id))
	}
	if len(detail.From) > 0 {
		lines = append(lines, "Organizer: "+textutil.SanitizeTerminal(render.FormatAddresses(detail.From)))
	}
	attendees := append([]query.Address(nil), detail.To...)
	attendees = append(attendees, detail.Cc...)
	if len(attendees) > 0 {
		lines = append(lines, "Attendees: "+textutil.SanitizeTerminal(render.FormatAddresses(attendees)))
	}
	lines = append(lines,
		"Source: "+m.meetingSourceLabel(detail.SourceID),
		"",
		strings.Repeat("─", max(min(m.width-2, 80), 1)),
		"Transcript / Notes",
		"",
	)
	body := detail.BodyText
	if body == "" {
		body = "(No transcript or notes available)"
	}
	bodyWidth := max(m.width-2, 1)
	lines = append(lines, m.markdownCache.MeetingLinesFor(detail.ID, body, bodyWidth)...)
	return lines
}

func (m Model) meetingDetailView() string {
	if m.meetingState.detail == nil {
		if m.loading {
			return m.fillScreenDetail(m.styles.Loading.Render(render.PadRight(m.spinnerIndicator()+" Loading meeting...", m.width)))
		}
		return m.fillScreenDetail(m.styles.Err.Render(render.PadRight("Meeting not found", m.width)))
	}
	lines := m.meetingDetailLines()
	pageSize := m.detailPageSize()
	maxScroll := max(len(lines)-pageSize, 0)
	start := min(m.meetingState.detailScroll, maxScroll)
	end := min(start+pageSize, len(lines))
	var sb strings.Builder
	for _, line := range lines[start:end] {
		if m.meetingState.detailSearchQuery != "" {
			line = render.HighlightTerms(line, m.meetingState.detailSearchQuery)
		}
		sb.WriteString(m.styles.NormalRow.Render(render.PadRight(line, m.width)))
		sb.WriteString("\n")
	}
	for i := end - start; i < pageSize; i++ {
		sb.WriteString(m.styles.NormalRow.Render(strings.Repeat(" ", max(m.width, 0))))
		sb.WriteString("\n")
	}
	content := strings.TrimSuffix(sb.String(), "\n")
	if m.modal != modalNone {
		return m.overlayModal(content)
	}
	return content
}
