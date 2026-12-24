package tui

import (
	"fmt"
	"image/color"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/update"
	"go.kenn.io/msgvault/internal/vector/embed"
)

type tuiStyles struct {
	titleBar          lipgloss.Style
	stats             lipgloss.Style
	spinner           lipgloss.Style
	tableHeader       lipgloss.Style
	separator         lipgloss.Style
	cursorRow         lipgloss.Style
	selectedRow       lipgloss.Style
	normalRow         lipgloss.Style
	altRow            lipgloss.Style
	footer            lipgloss.Style
	err               lipgloss.Style
	loading           lipgloss.Style
	selectedIndicator lipgloss.Style
	modal             lipgloss.Style
	modalTitle        lipgloss.Style
	flash             lipgloss.Style
	relationshipHeat  [5]lipgloss.Style
}

func newStyles(hasDarkBackground bool) tuiStyles {
	lightDark := lipgloss.LightDark(hasDarkBackground)
	adaptiveColor := func(light, dark string) color.Color {
		return lightDark(lipgloss.Color(light), lipgloss.Color(dark))
	}

	// Explicit backgrounds only for elements that need contrast.
	bgAlt := adaptiveColor("#f0f0f0", "#181818")
	bgCursor := adaptiveColor("#e0e0e0", "#282828")

	result := tuiStyles{
		// Title bar style - bold with visible background.
		titleBar: lipgloss.NewStyle().
			Bold(true).
			Background(adaptiveColor("#e0e0e0", "#333333")).
			Foreground(adaptiveColor("#000000", "#ffffff")).
			Padding(0, 1),

		stats: lipgloss.NewStyle().
			Foreground(adaptiveColor("#555555", "#999999")).
			Padding(0, 1),

		// Spinner style - NOT faint so it's visible.
		spinner: lipgloss.NewStyle().
			Bold(true),

		tableHeader: lipgloss.NewStyle().
			Bold(true),

		// Separator line style for under headers.
		separator: lipgloss.NewStyle().
			Faint(true),

		// Cursor row: subtle background for visibility.
		cursorRow: lipgloss.NewStyle().
			Background(bgCursor),

		// Selected (checked) rows: bold, inherits terminal background.
		selectedRow: lipgloss.NewStyle().
			Bold(true),

		// Normal rows inherit terminal background.
		normalRow: lipgloss.NewStyle(),

		// Alternating rows: very subtle shift from terminal default.
		altRow: lipgloss.NewStyle().
			Background(bgAlt),

		footer: lipgloss.NewStyle().
			Foreground(adaptiveColor("#555555", "#999999")).
			Padding(0, 1),

		err: lipgloss.NewStyle().
			Bold(true),

		loading: lipgloss.NewStyle().
			Italic(true),

		selectedIndicator: lipgloss.NewStyle().
			Bold(true),

		modal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			Padding(1, 2).
			Background(adaptiveColor("#ffffff", "#000000")),

		modalTitle: lipgloss.NewStyle().
			Bold(true),

		flash: lipgloss.NewStyle().
			Italic(true).
			Foreground(adaptiveColor("#996600", "#ffcc00")), // Amber for visibility
	}
	for i, hex := range [...]string{"#3d3d3d", "#6b4b16", "#9a6818", "#d18a18", "#ffb000"} {
		result.relationshipHeat[i] = lipgloss.NewStyle().Foreground(lipgloss.Color(hex))
	}
	return result
}

var (
	highlightStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#000000")).
		Background(lipgloss.Color("#e8d44d")).
		Bold(true)
)

// currentMatchStyle tells the find match that n/N is on from the others.
var currentMatchStyle = highlightStyle.Background(lipgloss.Color("#ff8c1a"))

// viewTypeAbbrev returns view type name for column headers and top-level breadcrumb.
func viewTypeAbbrev(vt query.ViewType) string {
	switch vt {
	case query.ViewSenders:
		return "Sender"
	case query.ViewSenderNames:
		return "Sender Name"
	case query.ViewRecipients:
		return "Recipient"
	case query.ViewRecipientNames:
		return "Recipient Name"
	case query.ViewDomains:
		return "Domain"
	case query.ViewLabels:
		return "Label"
	case query.ViewLists:
		return "List ID"
	case query.ViewTime:
		return "Time"
	default:
		return vt.String()
	}
}

// viewTypePrefix returns a short prefix for drill-down breadcrumbs (e.g., "S:" for Sender).
func viewTypePrefix(vt query.ViewType) string {
	switch vt {
	case query.ViewSenders:
		return "S"
	case query.ViewSenderNames:
		return "N"
	case query.ViewRecipients:
		return "R"
	case query.ViewRecipientNames:
		return "RN"
	case query.ViewDomains:
		return "D"
	case query.ViewLabels:
		return "L"
	case query.ViewLists:
		return "LI"
	case query.ViewTime:
		return "T"
	default:
		s := vt.String()
		if len(s) > 0 {
			return s[:1]
		}
		return "?"
	}
}

// visibleEnd returns the index after the last of count rows that is drawn. At
// most pageSize-1 rows are drawn, to leave room for the info line.
func (m Model) visibleEnd(count int) int {
	return min(m.scrollOffset+m.pageSize-1, count)
}

// buildTitleBar builds the title bar line (line 1 of the header).
// Format: "msgvault [version] - Account          update: vX.Y.Z".
func (m Model) buildTitleBar() string {
	// Build title with version
	titleText := "msgvault"
	if m.version != "" && m.version != "dev" && m.version != "unknown" {
		titleText = fmt.Sprintf("msgvault [%s]", m.version)
	}

	// Account indicator
	accountStr := m.scopeTitle()

	// Filter indicators
	if m.filters.attachmentsOnly {
		accountStr += " [Attachments]"
	}
	if m.filters.hideDeletedFromSource {
		accountStr += " [Hide Deleted]"
	}

	// Update notification (right-aligned on title bar)
	var updateNotice string
	if m.updateAvailable != "" {
		if upgrade := update.UpgradeCommand(m.distribution); upgrade != "" {
			updateNotice = fmt.Sprintf("update: %s — %s", m.updateAvailable, upgrade)
		} else if m.updateIsDevBuild {
			updateNotice = fmt.Sprintf("latest: %s — msgvault update --force", m.updateAvailable)
		} else {
			updateNotice = fmt.Sprintf("update: %s — msgvault update", m.updateAvailable)
		}
	}

	// Mode indicator when text engine is available
	modeStr := ""
	if m.textEngine != nil {
		modeStr = " [Email]"
	}

	// Build line content: "msgvault [hash] [Email] - Account          update: vX.Y.Z"
	line1Content := fmt.Sprintf("%s%s - %s", titleText, modeStr, accountStr)
	if updateNotice != "" {
		gap := m.width - 2 - lipgloss.Width(line1Content) - lipgloss.Width(updateNotice)
		if gap > 1 {
			line1Content += strings.Repeat(" ", gap) + updateNotice
		}
	}
	return m.styles.titleBar.Render(padRight(line1Content, m.width-2)) // -2 for padding
}

// drillPath names each filter that is on: the first drill-down's grouping, then
// the others in ViewType order. A lone value gets loneWidth columns, cut to
// width. Several wider than width lose the middle to "…", then all but the
// first, so they never read like a lone value.
func (m Model) drillPath(loneWidth, width int) string {
	views := []query.ViewType{m.drillViewType}
	for view := range query.ViewTypeCount {
		if view != m.drillViewType && m.drillFilterKey(view) != "" {
			views = append(views, view)
		}
	}
	valueWidth := loneWidth
	if len(views) > 1 {
		valueWidth = 20
	}
	parts := make([]string, len(views))
	for i, view := range views {
		value := textutil.SanitizeTerminal(m.drillFilterKey(view))
		parts[i] = viewTypePrefix(view) + ": " + truncateRunes(value, valueWidth)
	}
	path := strings.Join(parts, " > ")
	if lipgloss.Width(path) <= width {
		return path
	}
	if len(parts) == 1 {
		return truncateRunes(path, max(width, 0))
	}
	if len(parts) >= 3 {
		path = parts[0] + " > … > " + parts[len(parts)-1]
		if lipgloss.Width(path) <= width {
			return path
		}
	}
	const rest = " > …"
	return truncateRunes(parts[0], max(width-lipgloss.Width(rest), 0)) + rest
}

// breadcrumbWidth is the room header line 2 leaves beside the stats.
func (m Model) breadcrumbWidth() int {
	return m.width -
		lipgloss.Width(m.styles.stats.Render("  ")) -
		lipgloss.Width(m.styles.stats.Render(m.buildStatsString()+" "))
}

// buildBreadcrumb builds the breadcrumb text based on the current navigation level.
func (m Model) buildBreadcrumb() string {
	switch m.level {
	case levelAggregates:
		breadcrumb := viewTypeAbbrev(m.viewType)
		if m.viewType == query.ViewTime {
			breadcrumb += " (" + m.timeGranularity.String() + ")"
		}
		return breadcrumb
	case levelDrillDown:
		// Show drill context: "S: foo@example.com (by To)"
		suffix := " (by " + viewTypeAbbrev(m.viewType) + ")"
		if m.viewType == query.ViewTime {
			suffix += " " + m.timeGranularity.String()
		}
		return m.drillPath(30, m.breadcrumbWidth()-lipgloss.Width(suffix)) + suffix
	case levelMessageList:
		if m.searchQuery != "" {
			const results = "Search Results"
			if !m.hasDrillFilter() {
				return results
			}
			suffix := " > " + results
			return m.drillPath(40, m.breadcrumbWidth()-lipgloss.Width(suffix)) + suffix
		}
		if m.allMessages {
			return "All Messages"
		}
		if m.hasDrillFilter() {
			return m.drillPath(40, m.breadcrumbWidth())
		}
		return fmt.Sprintf("%s: %s", viewTypePrefix(m.viewType), truncateRunes(textutil.SanitizeTerminal(m.filterKey), 40))
	case levelMessageDetail:
		subject := m.pendingDetailSubject
		if m.messageDetail != nil {
			subject = m.messageDetail.Subject
		}
		return "Message: " + truncateRunes(textutil.SanitizeTerminal(subject), 50)
	case levelThreadView:
		if m.threadTruncated {
			return fmt.Sprintf("Thread (showing %d of %d+ messages)", len(m.threadMessages), len(m.threadMessages))
		}
		return fmt.Sprintf("Thread (%d messages)", len(m.threadMessages))
	default:
		return ""
	}
}

// buildStatsString builds the stats summary string for the header.
func (m Model) buildStatsString() string {
	if m.searchQuery != "" && m.searchMode == actions.SearchModeSemantic {
		return ""
	}
	drilled := m.level == levelDrillDown || (m.level == levelMessageList && m.hasDrillFilter())
	if drilled && m.contextStats == nil {
		return "" // Still counting, or the count failed.
	}
	if m.contextStats != nil && (m.level == levelMessageList || m.level == levelDrillDown || m.searchQuery != "") {
		// Show "+" suffix when search has more results than loaded
		msgsSuffix := ""
		if m.searchTotalCount == -1 {
			msgsSuffix = "+"
		}
		return fmt.Sprintf("%d%s msgs | %s | %d attchs",
			m.contextStats.MessageCount,
			msgsSuffix,
			formatBytes(m.contextStats.TotalSize),
			m.contextStats.AttachmentCount,
		)
	}
	if m.stats != nil {
		return fmt.Sprintf("%d msgs | %s | %d attchs",
			m.stats.MessageCount,
			formatBytes(m.stats.TotalSize),
			m.stats.AttachmentCount,
		)
	}
	return ""
}

// headerView renders a two-level header:
// Line 1: msgvault [version] - account
// Line 2: breadcrumb | stats.
func (m Model) headerView() string {
	line1 := m.buildTitleBar()

	// Build line 2: breadcrumb and stats
	breadcrumb := m.buildBreadcrumb()
	statsStr := m.buildStatsString()

	breadcrumbStyled := m.styles.stats.Render(" " + breadcrumb + " ")
	statsStyled := m.styles.stats.Render(statsStr + " ")
	gap := max(m.width-lipgloss.Width(breadcrumbStyled)-lipgloss.Width(statsStyled), 0)
	line2 := breadcrumbStyled + strings.Repeat(" ", gap) + statsStyled

	return line1 + "\n" + line2
}

// aggregateTableView renders the aggregate data table.
func (m Model) aggregateTableView() string {
	if len(m.rows) == 0 && !m.loading && !m.inlineSearchActive && m.searchQuery == "" && m.err == nil {
		var sb strings.Builder
		sb.WriteString(m.styles.tableHeader.Render(padRight(listIndicatorBlank+viewTypeAbbrev(m.viewType), m.width)))
		sb.WriteString("\n")
		sb.WriteString(m.styles.separator.Render(strings.Repeat("\u2500", m.width)))
		sb.WriteString("\n")
		emptyText := "No data"
		if m.accountsLoaded && len(m.accounts) == 0 {
			emptyText = "Gmail: msgvault add-account <email>; others: web UI"
		}
		// Wrap under the three-column indent and keep the footer on short terminals.
		emptyLines := strings.Split(ansi.Wrap(emptyText, max(m.width-3, 1), ""), "\n")
		emptyLines = emptyLines[:min(len(emptyLines), max(m.pageSize, 1))]
		for _, line := range emptyLines {
			sb.WriteString(m.styles.normalRow.Render(padRight("   "+line, m.width)))
			sb.WriteString("\n")
		}
		// Text rows + blanks = pageSize-1 data rows,
		// then +1 info line = pageSize body rows total.
		// Text that needs every body row takes the blank info line's place.
		if len(emptyLines) < m.pageSize {
			for i := len(emptyLines); i < m.pageSize-1; i++ {
				sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
				sb.WriteString("\n")
			}
			sb.WriteString(m.renderInfoLine("", m.loading))
		}
		s := strings.TrimSuffix(sb.String(), "\n")
		if m.modal != modalNone {
			return m.overlayModal(s)
		}
		return s
	}

	var sb strings.Builder

	// Calculate column widths (reserve 3 for selection indicator)
	keyWidth := min(max(m.width-43, 20), 57)

	// Header row with sort indicators
	sortIndicator := func(field query.SortField) string {
		if m.sortField == field {
			if m.sortDirection == query.SortDesc {
				return "↓"
			}
			return "↑"
		}
		return ""
	}

	// Use abbreviated view type for column header
	viewLabel := viewTypeAbbrev(m.viewType)
	if si := sortIndicator(query.SortByName); si != "" {
		viewLabel += si
	}

	countLabel := "Count"
	if si := sortIndicator(query.SortByCount); si != "" {
		countLabel += si
	}

	sizeLabel := "Size"
	if si := sortIndicator(query.SortBySize); si != "" {
		sizeLabel += si
	}

	attachLabel := "Attchs"
	if si := sortIndicator(query.SortByAttachmentSize); si != "" {
		attachLabel += si
	}

	headerRow := fmt.Sprintf("   %-*s %10s %12s %12s",
		keyWidth, viewLabel,
		countLabel,
		sizeLabel,
		attachLabel,
	)
	sb.WriteString(m.styles.tableHeader.Render(padRight(headerRow, m.width)))
	sb.WriteString("\n")
	sb.WriteString(m.styles.separator.Render(strings.Repeat("─", m.width)))
	sb.WriteString("\n")

	// Data rows
	endRow := m.visibleEnd(len(m.rows))

	for i := m.scrollOffset; i < endRow; i++ {
		row := m.rows[i]
		isCursor := i == m.cursor
		isChecked := m.selection.aggregateKeys[row.Key]

		// Selection indicator with cursor pointer
		var selIndicator string
		if isCursor {
			if isChecked {
				selIndicator = m.styles.selectedIndicator.Render("▶✓ ")
			} else {
				selIndicator = m.styles.cursorRow.Render("▶  ")
			}
		} else if isChecked {
			selIndicator = m.styles.selectedIndicator.Render(" ✓ ")
		} else {
			selIndicator = listIndicatorBlank
		}

		// Pad key to fixed width first, then highlight — so ANSI codes
		// don't affect column alignment.
		key := truncateRunes(textutil.SanitizeTerminal(row.Key), keyWidth)
		key = fmt.Sprintf("%-*s", keyWidth, key)
		key = highlightTerms(key, m.searchQuery)

		line := fmt.Sprintf("%s %10s %12s %12s",
			key,
			formatCount(row.Count),
			formatBytes(row.TotalSize),
			formatBytes(row.AttachmentSize),
		)

		var style lipgloss.Style
		if isCursor {
			style = m.styles.cursorRow
		} else if isChecked {
			style = m.styles.selectedRow
		} else if i%2 == 0 {
			style = m.styles.normalRow
		} else {
			style = m.styles.altRow
		}

		sb.WriteString(selIndicator)
		sb.WriteString(style.Render(padRight(line, m.width-3)))
		sb.WriteString("\n")
	}

	// Show "No results" indicator when search returned zero matches
	if len(m.rows) == 0 && !m.loading {
		sb.WriteString(m.styles.normalRow.Render(padRight("   No results found", m.width)))
		sb.WriteString("\n")
	}

	// Fill remaining space (minus 1 for notification line).
	// Account for the "No results found" line when rows is empty.
	dataRows := endRow - m.scrollOffset
	if len(m.rows) == 0 && !m.loading {
		dataRows = 1 // the "No results found" row
	}
	for i := dataRows; i < m.pageSize-1; i++ {
		sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		sb.WriteString("\n")
	}

	// Info line - show inline search bar when active, search filter when searching, otherwise blank
	var infoContent string
	if m.inlineSearchActive {
		infoContent = m.inlineSearchLine("", "")
	} else if m.searchQuery != "" {
		infoContent = fmt.Sprintf(" Search: %q", m.searchQuery)
	} else if m.loading && m.analyticsNotice != "" {
		infoContent = " " + m.analyticsNotice
	}
	if !m.inlineSearchActive && m.searchMode != actions.SearchModeSemantic {
		if warnings := search.LiteralORWarnings(m.searchQuery); len(warnings) > 0 {
			infoContent = " " + warnings[0]
		}
	}
	sb.WriteString(m.renderInfoLine(infoContent, m.isLoading()))

	// Overlay modal if active
	if m.modal != modalNone {
		return m.overlayModal(sb.String())
	}

	return sb.String()
}

// messageListView renders the message list.
func (m Model) messageListView() string {
	// Non-search empty state: show simple "No messages" without header/info line.
	// When a search is active (or search bar is open), fall through to full
	// rendering so the search bar stays visible and the user can edit their query.
	if len(m.messages) == 0 && !m.loading && !m.inlineSearchActive && m.searchQuery == "" && m.err == nil {
		return m.fillScreen(m.styles.normalRow.Render(padRight("No messages", m.width)))
	}

	var sb strings.Builder

	// Calculate column widths (reserve 3 for selection indicator)
	dateWidth := 16
	fromWidth := 25
	sizeWidth := 8
	subjectWidth := max(m.width-dateWidth-fromWidth-sizeWidth-9, 20)

	// Header row with sort indicators
	msgSortIndicator := func(field query.MessageSortField) string {
		if m.hasActiveSemanticSearch() {
			return ""
		}
		if m.msgSortField == field {
			if m.msgSortDirection == query.SortDesc {
				return "↓"
			}
			return "↑"
		}
		return ""
	}

	dateLabel := "Date"
	if si := msgSortIndicator(query.MessageSortByDate); si != "" {
		dateLabel += si
	}

	sizeLabel := "Size"
	if si := msgSortIndicator(query.MessageSortBySize); si != "" {
		sizeLabel += si
	}

	subjectLabel := "Subject"
	if si := msgSortIndicator(query.MessageSortBySubject); si != "" {
		subjectLabel += si
	}

	headerRow := fmt.Sprintf("   %-*s  %-*s  %-*s  %*s",
		dateWidth, dateLabel,
		fromWidth, "From",
		subjectWidth, subjectLabel,
		sizeWidth, sizeLabel,
	)
	sb.WriteString(m.styles.tableHeader.Render(padRight(headerRow, m.width)))
	sb.WriteString("\n")
	sb.WriteString(m.styles.separator.Render(strings.Repeat("─", m.width)))
	sb.WriteString("\n")

	// Data rows
	endRow := m.visibleEnd(len(m.messages))

	// Show "No results" indicator when search returned zero matches
	if len(m.messages) == 0 && !m.loading && !m.searchFailed {
		sb.WriteString(m.styles.normalRow.Render(padRight("   No results found", m.width)))
		sb.WriteString("\n")
	}

	for i := m.scrollOffset; i < endRow; i++ {
		msg := m.messages[i]
		isCursor := i == m.cursor
		isChecked := m.selection.messageIDs[msg.ID]

		// Selection indicator with cursor pointer
		var selIndicator string
		if isCursor {
			if isChecked {
				selIndicator = m.styles.selectedIndicator.Render("▶✓ ")
			} else {
				selIndicator = m.styles.cursorRow.Render("▶  ")
			}
		} else if isChecked {
			selIndicator = m.styles.selectedIndicator.Render(" ✓ ")
		} else {
			selIndicator = listIndicatorBlank
		}

		// Format date
		date := textutil.FormatMessageDate(msg.SentAt, "2006-01-02 15:04")

		// Format from (rune-aware for international names)
		// Sanitize untrusted metadata to prevent terminal control-sequence injection.
		from := textutil.SanitizeTerminal(msg.FromEmail)
		if msg.FromName != "" {
			from = textutil.SanitizeTerminal(msg.FromName)
		}
		// For chat messages: fall back to phone number, then group title
		if from == "" && msg.FromPhone != "" {
			from = textutil.SanitizeTerminal(msg.FromPhone)
		}
		if from == "" && msg.ConversationTitle != "" {
			from = textutil.SanitizeTerminal(msg.ConversationTitle)
		}
		from = truncateRunes(from, fromWidth)
		from = fmt.Sprintf("%-*s", fromWidth, from)
		from = highlightTerms(from, m.searchQuery)

		// Format subject with indicators (rune-aware)
		// For chat messages without a subject, show snippet or group title
		subject := textutil.SanitizeTerminal(msg.Subject)
		if subject == "" && query.IsTextMessageType(msg.MessageType) {
			title := textutil.SanitizeTerminal(msg.ConversationTitle)
			snippet := textutil.SanitizeTerminal(msg.Snippet)
			if title != "" {
				subject = title + ": " + snippet
			} else {
				subject = snippet
			}
		}
		if msg.DeletedAt != nil {
			subject = "🗑 " + subject // Deleted from server indicator
		}
		if msg.HasAttachments {
			subject = "📎 " + subject
		}
		subject = truncateRunes(subject, subjectWidth)
		subject = fmt.Sprintf("%-*s", subjectWidth, subject)
		subject = highlightTerms(subject, m.searchQuery)

		// Format size
		size := formatBytes(msg.SizeEstimate)

		line := fmt.Sprintf("%-*s  %s  %s  %*s",
			dateWidth, date,
			from,
			subject,
			sizeWidth, size,
		)

		var style lipgloss.Style
		if isCursor {
			style = m.styles.cursorRow
		} else if isChecked {
			style = m.styles.selectedRow
		} else if i%2 == 0 {
			style = m.styles.normalRow
		} else {
			style = m.styles.altRow
		}

		sb.WriteString(selIndicator)
		sb.WriteString(style.Render(padRight(line, m.width-3)))
		sb.WriteString("\n")
	}

	// Fill remaining space (minus 1 for info line).
	// Account for the "No results found" line when messages is empty.
	dataRows := endRow - m.scrollOffset
	if len(m.messages) == 0 && !m.loading && !m.searchFailed {
		dataRows = 1 // the "No results found" row
	}
	for i := dataRows; i < m.pageSize-1; i++ {
		sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		sb.WriteString("\n")
	}

	// Info line - show inline search bar when active, search info when searching, otherwise blank
	var infoContent string
	if m.inlineSearchActive {
		modeTag, shortTag := "[Fast]", "[Fast]"
		switch m.searchMode {
		case actions.SearchModeFast:
		case actions.SearchModeDeep:
			modeTag, shortTag = "[Deep]", "[Deep]"
		case actions.SearchModeSemantic:
			modeTag, shortTag = "[Semantic: active messages only]", "[Semantic]"
		}
		infoContent = m.inlineSearchLine(modeTag, shortTag)
	} else if m.deletionLoading {
		infoContent = " Resolving all deletion matches…"
	} else if m.searchQuery != "" {
		infoContent = fmt.Sprintf(" Search: %q", m.searchQuery)
		if m.searchTotalCount > 0 {
			infoContent += fmt.Sprintf(" (%d results)", m.searchTotalCount)
		} else if m.searchTotalCount == 0 && !m.searchFailed {
			infoContent += " (0 results)"
		} else if m.searchTotalCount == -1 {
			infoContent += fmt.Sprintf(" (%d+ results, PgDn for more)", len(m.messages))
		}
		switch m.searchMode {
		case actions.SearchModeFast:
		case actions.SearchModeDeep:
			infoContent += " [Deep]"
		case actions.SearchModeSemantic:
			infoContent += " [Semantic: active messages only]"
		}
	}
	if !m.inlineSearchActive && m.searchMode != actions.SearchModeSemantic {
		if warnings := search.LiteralORWarnings(m.searchQuery); len(warnings) > 0 {
			infoContent = " " + warnings[0]
			if m.searchTotalCount >= 0 {
				infoContent += fmt.Sprintf(" (%d results)", m.searchTotalCount)
			}
		}
	}
	sb.WriteString(m.renderInfoLine(infoContent, m.isLoading()))

	// Overlay modal if active
	if m.modal != modalNone {
		return m.overlayModal(sb.String())
	}

	return sb.String()
}

func (m Model) isLoading() bool {
	return m.loading || m.inlineSearchLoading || m.searchLoadingMore || m.deletionLoading
}

// buildDetailLines constructs the lines for message detail view.
func (m Model) buildDetailLines() []string {
	if m.messageDetail == nil {
		return nil
	}
	header, body := m.detailText()
	return append(header, wrapText(body, m.width-2)...)
}

// detailText returns the message view's text before wrapping: the header, one
// screen line per entry, and the body. It needs a loaded message.
func (m Model) detailText() ([]string, string) {
	msg := m.messageDetail
	var lines []string

	// Subject
	lines = append(lines,
		"Subject: "+textutil.SanitizeTerminal(msg.Subject),
		"",
		// Date
		"Date: "+textutil.FormatMessageDate(msg.SentAt, "Mon, 02 Jan 2006 15:04:05 MST"),
	)

	if msg.RelatedMessageID != nil {
		lines = append(lines, fmt.Sprintf("Related message: %d", *msg.RelatedMessageID))
	}
	for _, id := range msg.LinkedMessageIDs {
		lines = append(lines, fmt.Sprintf("Linked message: %d", id))
	}
	// From
	if len(msg.From) > 0 {
		from := FormatAddresses(msg.From)
		lines = append(lines, "From: "+from)
	}

	// To
	if len(msg.To) > 0 {
		to := FormatAddresses(msg.To)
		lines = append(lines, "To: "+to)
	}

	// Cc
	if len(msg.Cc) > 0 {
		cc := FormatAddresses(msg.Cc)
		lines = append(lines, "Cc: "+cc)
	}

	// Bcc
	if len(msg.Bcc) > 0 {
		bcc := FormatAddresses(msg.Bcc)
		lines = append(lines, "Bcc: "+bcc)
	}

	// Labels
	if len(msg.Labels) > 0 {
		lines = append(lines, "Labels: "+textutil.SanitizeTerminal(strings.Join(msg.Labels, ", ")))
	}

	// Attachments
	if len(msg.Attachments) > 0 {
		lines = append(lines,
			"",
			fmt.Sprintf("Attachments (%d):", len(msg.Attachments)),
		)
		for _, att := range msg.Attachments {
			filename := textutil.SanitizeTerminal(att.Filename)
			lines = append(lines, fmt.Sprintf("  📎 %s (%s)", filename, formatBytes(att.Size)))
		}
	}

	// Separator
	sepWidth := min(m.width-2, 80)
	if sepWidth < 1 {
		sepWidth = 40 // Reasonable default
	}
	lines = append(lines, "", strings.Repeat("─", sepWidth), "")

	body := embed.BodyTextForEmbedding(msg.BodyText, msg.BodyHTML)
	if body == "" {
		body = "(No text content)"
	}
	return lines, textutil.SanitizeTerminalMultiline(body)
}

// detailSpan is the part of a find match shown on one screen line.
type detailSpan struct {
	highlightInterval

	line int
}

// detailFindMatches returns each occurrence of query in the message view as the
// spans it covers, one per screen line. It searches header lines and the email's
// body lines one by one, before wrapping, so the window width does not split a
// phrase.
func (m Model) detailFindMatches(query string) [][]detailSpan {
	header, body := m.detailText()
	needle := []rune(strings.ToLower(query))
	var matches [][]detailSpan
	for line, source := range header {
		for _, found := range termIntervals([]rune(strings.ToLower(ansi.Strip(source))), needle) {
			matches = append(matches, []detailSpan{{found, line}})
		}
	}

	line := len(header) // screen line where the body line starts
	for source := range strings.SplitSeq(body, "\n") {
		text := []rune(strings.ToLower(ansi.Strip(source)))
		// Locate each screen line in the body line. wrapText drops only the
		// spaces at a break; each segment keeps them so they stay countable.
		var segments []highlightInterval
		start := 0
		parts := wrapText(source, m.width-2)
		for j, part := range parts {
			end := len(text)
			if j < len(parts)-1 {
				end = start + utf8.RuneCountInString(ansi.Strip(part))
				for end < len(text) && text[end] == ' ' {
					end++
				}
			}
			segments = append(segments, highlightInterval{start, end})
			start = end
		}

		first := 0
		for _, found := range termIntervals(text, needle) {
			for first < len(segments) && segments[first].end <= found.start {
				first++
			}
			// A match belongs on the line of its first visible character, not on
			// an earlier line that holds only its leading spaces.
			visible := found.start // a match of only spaces keeps every line
			if rest := strings.TrimLeft(string(text[found.start:found.end]), " "); rest != "" {
				visible = found.end - utf8.RuneCountInString(rest)
			}
			var spans []detailSpan
			for j := first; j < len(segments) && segments[j].start < found.end; j++ {
				segment := segments[j]
				start, end := max(found.start, segment.start), min(found.end, segment.end)
				if start < end && segment.end > visible {
					spans = append(spans, detailSpan{highlightInterval{start - segment.start, end - segment.start}, line + j})
				}
			}
			if len(spans) > 0 {
				matches = append(matches, spans)
			}
		}
		line += len(parts)
	}
	return matches
}

// fillScreenWithPageSize fills the remaining screen space with blank lines up to the given page size.
// Used for loading/error/empty states in all views.
func (m Model) fillScreenWithPageSize(content string, usedLines, pageSize int) string {
	// Guard against zero/negative width (can happen before first resize)
	if m.width <= 0 {
		return content + "\n"
	}

	var sb strings.Builder
	sb.WriteString(content)
	sb.WriteString("\n")
	// Fill remaining space (minus 1 for notification line)
	for i := usedLines; i < pageSize-1; i++ {
		sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		sb.WriteString("\n")
	}
	// Notification line (blank for now)
	sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
	return sb.String()
}

// fillScreen fills the remaining screen space with blank lines for table views.
func (m Model) fillScreen(content string) string {
	return m.fillScreenWithPageSize(content, 1, m.pageSize)
}

// fillScreenDetail fills remaining space for detail view (uses detailPageSize).
func (m Model) fillScreenDetail(content string) string {
	return m.fillScreenWithPageSize(content, 1, m.detailPageSize())
}

// messageDetailView renders the full message.
func (m Model) messageDetailView() string {
	if m.messageDetail == nil {
		if m.loading {
			return m.fillScreenDetail(m.styles.loading.Render(padRight(m.spinnerIndicator()+" Loading message...", m.width)))
		}
		content := m.fillScreenDetail(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		if m.modal != modalNone {
			return m.overlayModal(content)
		}
		return m.fillScreenDetail(m.styles.err.Render(padRight("Message not found (nil detail)", m.width)))
	}

	lines := m.buildDetailLines()

	// Apply scrolling with bounds check
	// Detail view has 2 extra lines vs table views (no table header or separator)
	detailPageSize := m.detailPageSize()
	startLine := m.detailScroll
	if startLine >= len(lines) {
		startLine = len(lines) - 1
	}
	if startLine < 0 {
		startLine = 0
	}

	endLine := min(startLine+detailPageSize, len(lines))

	visibleLines := lines[startLine:endLine]

	// Detail search highlighting overrides global search highlighting.
	found := make(map[int][]highlightInterval)
	current := make(map[int]int) // screen line to its index in found
	if m.detailSearchQuery != "" {
		for index, spans := range m.detailFindMatches(m.detailSearchQuery) {
			for _, span := range spans {
				if index == m.detailSearchMatchIndex {
					current[span.line] = len(found[span.line])
				}
				found[span.line] = append(found[span.line], span.highlightInterval)
			}
		}
	}

	var sb strings.Builder
	for lineIdx, line := range visibleLines {
		absLine := startLine + lineIdx
		at, isCurrent := current[absLine]
		if !isCurrent {
			at = -1
		}
		if m.detailSearchQuery != "" {
			line = applyIntervals(line, found[absLine], at)
		} else if m.searchQuery != "" {
			line = highlightTerms(line, m.searchQuery)
		}
		if isCurrent {
			// Current match lines get a subtle indicator
			line = "▶ " + line
		}
		sb.WriteString(m.styles.normalRow.Render(padRight(line, m.width)))
		sb.WriteString("\n")
	}

	// Fill remaining space (minus 1 for notification line)
	for i := len(visibleLines); i < detailPageSize-1; i++ {
		sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		sb.WriteString("\n")
	}

	// Notification line - show detail search bar, flash, loading, or blank
	if m.detailSearchActive {
		infoContent := "/" + m.detailSearchInput.View()
		sb.WriteString(m.renderInfoLine(infoContent, false))
	} else if m.detailSearchQuery != "" {
		status := " [no matches]"
		if len(m.detailSearchMatches) > 0 {
			status = fmt.Sprintf(" [%d/%d]", m.detailSearchMatchIndex+1, len(m.detailSearchMatches))
		}
		// Shorten a long query so the match count stays on the line.
		matchInfo := " /" + truncateRunes(m.detailSearchQuery, max(m.width-4-len(status), 1)) + status
		sb.WriteString(m.renderInfoLine(matchInfo, false))
	} else {
		sb.WriteString(m.renderNotificationLine())
	}

	// Overlay modal if active
	if m.modal != modalNone {
		return m.overlayModal(sb.String())
	}

	return sb.String()
}

// threadView renders the thread/conversation view.
func (m Model) threadView() string {
	if m.loading && len(m.threadMessages) == 0 {
		return m.fillScreen(m.styles.loading.Render(padRight(m.spinnerIndicator()+" Loading thread...", m.width)))
	}

	if !m.loading && len(m.threadMessages) == 0 {
		content := m.fillScreen(m.styles.normalRow.Render(padRight("No messages in thread", m.width)))
		if m.modal != modalNone {
			return m.overlayModal(content)
		}
		return content
	}

	var sb strings.Builder

	// Calculate column widths (reserve 3 for selection indicator + 6 for spacing)
	dateWidth := 16
	sizeWidth := 8
	fromSubjectWidth := max(m.width-dateWidth-sizeWidth-9, 1)

	// Header row
	headerRow := fmt.Sprintf("   %-*s  %-*s  %*s",
		dateWidth, "Date",
		fromSubjectWidth, "From / Subject",
		sizeWidth, "Size",
	)
	sb.WriteString(m.styles.tableHeader.Render(padRight(headerRow, m.width)))
	sb.WriteString("\n")

	// Separator
	sb.WriteString(m.styles.separator.Render(strings.Repeat("─", m.width)))
	sb.WriteString("\n")

	// Same row count the scroll keys use, so the cursor row stays on screen
	visibleRows := m.visibleRows()

	// Determine visible range. The stored offset can be stale after a resize.
	offset := calculateScrollOffset(m.threadCursor, m.threadScrollOffset, visibleRows)
	endRow := min(offset+visibleRows, len(m.threadMessages))

	// Render visible messages
	for i := offset; i < endRow; i++ {
		msg := m.threadMessages[i]
		isCursor := i == m.threadCursor

		// Selection indicator (styled to match row background)
		var selIndicator string
		if isCursor {
			selIndicator = m.styles.cursorRow.Render("▶  ")
		} else if i%2 == 0 {
			selIndicator = m.styles.normalRow.Render(listIndicatorBlank)
		} else {
			selIndicator = m.styles.altRow.Render(listIndicatorBlank)
		}

		// Format date
		dateStr := textutil.FormatMessageDate(msg.SentAt, "2006-01-02 15:04")

		// Format from/subject with deleted indicator
		// Sanitize untrusted metadata to prevent terminal control-sequence injection.
		fromSubject := textutil.SanitizeTerminal(msg.FromEmail)
		if msg.FromName != "" {
			fromSubject = textutil.SanitizeTerminal(msg.FromName)
		}
		// For chat messages: fall back to phone number
		if fromSubject == "" && msg.FromPhone != "" {
			fromSubject = textutil.SanitizeTerminal(msg.FromPhone)
		}
		if msg.Subject != "" {
			fromSubject = truncateRunes(fromSubject, 18) + ": " + textutil.SanitizeTerminal(msg.Subject)
		} else if query.IsTextMessageType(msg.MessageType) && msg.Snippet != "" {
			fromSubject = truncateRunes(fromSubject, 18) + ": " + textutil.SanitizeTerminal(msg.Snippet)
		}
		if msg.DeletedAt != nil {
			fromSubject = "🗑 " + fromSubject // Deleted from server indicator
		}
		fromSubject = truncateRunes(fromSubject, fromSubjectWidth)
		fromSubject = fmt.Sprintf("%-*s", fromSubjectWidth, fromSubject)
		fromSubject = highlightTerms(fromSubject, m.searchQuery)

		// Format size
		sizeStr := formatBytes(msg.SizeEstimate)

		// Build row
		line := fmt.Sprintf("%-*s  %s  %*s",
			dateWidth, dateStr,
			fromSubject,
			sizeWidth, sizeStr,
		)

		// Apply style
		var style lipgloss.Style
		if isCursor {
			style = m.styles.cursorRow
		} else if i%2 == 0 {
			style = m.styles.normalRow
		} else {
			style = m.styles.altRow
		}

		sb.WriteString(selIndicator)
		sb.WriteString(style.Render(padRight(line, m.width-3)))
		sb.WriteString("\n")
	}

	// Fill remaining space
	for i := endRow - offset; i < visibleRows; i++ {
		sb.WriteString(m.styles.normalRow.Render(strings.Repeat(" ", m.width)))
		sb.WriteString("\n")
	}

	// Notification line - show flash, loading indicator, or blank
	sb.WriteString(m.renderNotificationLine())

	// Overlay modal if active
	if m.modal != modalNone {
		return m.overlayModal(sb.String())
	}

	return sb.String()
}

// footerView renders the footer with keybindings.
func (m Model) footerView() string {
	var keys []string
	var posStr string
	var selStr string

	// Selection count
	selCount := m.selectionCount()
	if selCount > 0 {
		selStr = fmt.Sprintf(" [%d selected] ", selCount)
	}

	switch m.level {
	case levelAggregates:
		keys = []string{
			helpLabelUp,
			helpLabelDown,
			helpLabelEnter,
			"g group",
			"s sort",
			"A acct",
			"a msgs",
			"d del",
		}
		keys = append(keys, helpLabelHelp)
		if len(m.rows) > 0 {
			// Use TotalUnique from aggregate rows for true total count
			totalUnique := m.rows[0].TotalUnique
			if totalUnique > 0 && totalUnique > int64(len(m.rows)) {
				// More rows exist than loaded - show "N of M"
				posStr = fmt.Sprintf(" %d of %d ", m.cursor+1, totalUnique)
			} else {
				posStr = fmt.Sprintf(" %d/%d ", m.cursor+1, len(m.rows))
			}
		}

	case levelDrillDown:
		keys = []string{
			helpLabelUp,
			helpLabelDown,
			helpLabelEnter,
			helpLabelEsc,
			"g group",
			"s sort",
			"A acct",
			"a msgs",
			"d del",
		}
		keys = append(keys, helpLabelHelp)
		if len(m.rows) > 0 {
			// Use TotalUnique from aggregate rows for true total count
			totalUnique := m.rows[0].TotalUnique
			if totalUnique > 0 && totalUnique > int64(len(m.rows)) {
				// More rows exist than loaded - show "N of M"
				posStr = fmt.Sprintf(" %d of %d ", m.cursor+1, totalUnique)
			} else {
				posStr = fmt.Sprintf(" %d/%d ", m.cursor+1, len(m.rows))
			}
		}

	case levelMessageList:
		keys = []string{
			helpLabelUp,
			helpLabelDown,
			helpLabelEnter,
			helpLabelEsc,
			"Space",
			"d del",
		}
		if !m.hasActiveSemanticSearch() {
			keys = append(keys, "s sort")
		}
		keys = append(keys, "/ search", helpLabelHelp)
		if len(m.messages) > 0 {
			// Show position / total - use contextStats for actual total when drilled down,
			// or global stats for All Messages view
			total := int64(len(m.messages))
			if m.contextStats != nil && m.contextStats.MessageCount > total {
				total = m.contextStats.MessageCount
			} else if m.allMessages && m.stats != nil && m.stats.MessageCount > total {
				// All Messages view - use global stats for total count
				total = m.stats.MessageCount
			}
			if total > int64(len(m.messages)) {
				// More messages exist than loaded - show "N of M"
				posStr = fmt.Sprintf(" %d of %d ", m.cursor+1, total)
			} else {
				posStr = fmt.Sprintf(" %d/%d ", m.cursor+1, len(m.messages))
			}
		}

	case levelMessageDetail:
		keys = []string{
			"←/→ prev/next",
			"↑/↓ scroll",
			"/ find",
		}
		if m.savingMessage {
			keys = append(keys, "saving .eml")
		} else {
			keys = append(keys, "s save .eml")
		}
		if m.detailSearchQuery != "" {
			keys = append(keys, "n/N next/prev")
		}
		// Show export option if message has attachments
		if m.messageDetail != nil && len(m.messageDetail.Attachments) > 0 {
			keys = append(keys, "e attachments")
		}
		keys = append(keys, helpLabelBack, "q quit")
		// Show message position (N/M) in the list - reuse total from parent view
		if len(m.messages) > 0 {
			total := int64(len(m.messages))
			if m.contextStats != nil && m.contextStats.MessageCount > total {
				total = m.contextStats.MessageCount
			} else if m.allMessages && m.stats != nil && m.stats.MessageCount > total {
				total = m.stats.MessageCount
			}
			posStr = fmt.Sprintf(" msg %d/%d ", m.detailMessageIndex+1, total)
		} else {
			posStr = ""
		}

	case levelThreadView:
		keys = []string{
			"↑/↓ navigate",
			"Enter view",
			helpLabelBack,
			"q quit",
		}
		if len(m.threadMessages) > 0 {
			posStr = fmt.Sprintf(" %d/%d ", m.threadCursor+1, len(m.threadMessages))
		}
	}

	keysStr := strings.Join(keys, " │ ")

	// Use lipgloss.Width for ANSI-aware width calculation (handles Unicode arrows ↑↓ correctly)
	gap := max(m.width-lipgloss.Width(keysStr)-lipgloss.Width(posStr)-lipgloss.Width(selStr)-2, 0)

	return m.styles.footer.Render(keysStr + strings.Repeat(" ", gap) + selStr + posStr)
}

// spinnerIndicator returns the current spinner frame string.
func (m Model) spinnerIndicator() string {
	if m.spinnerFrame < len(spinnerFrames) {
		return spinnerFrames[m.spinnerFrame]
	}
	return spinnerFrames[0]
}

// inlineSearchLine renders the open search bar after modeTag, with any live
// search error beside it in the error style. The mode tag and the typed query
// stay on screen: beside an error the tag is always shortTag, so it reads the
// same at every width, and on a short line the error drops its leading
// clauses so the fix it names at its end stays visible.
func (m Model) inlineSearchLine(modeTag, shortTag string) string {
	input := m.searchInput
	if m.inlineSearchError == "" {
		return modeTag + "/" + input.View()
	}
	line := max(m.width-2, 1)
	// The input draws one cell past its width for the cursor.
	query := max(min(lipgloss.Width(input.Value()), input.Width()), 1)
	prefix := shortTag + "/" + input.Prompt + "  "
	// A long query gives up input cells before the error loses its fix.
	fix := lipgloss.Width(searchErrorTail(m.inlineSearchError, 0))
	errText := searchErrorTail(m.inlineSearchError, max(line-lipgloss.Width(prefix)-query-1, min(fix, line/2)))
	width := min(line-lipgloss.Width(prefix+errText)-1, query) // keep the error beside the query
	input.SetWidth(max(width, 1))
	input.SetCursor(input.Position()) // scroll the narrower input to the cursor
	return shortTag + "/" + input.View() + "  " + m.styles.err.Render(errText)
}

// searchErrorTail fits err into room cells by dropping its leading clauses,
// those ending in ": " or "; ", and then any leading cells, marking the cut
// with an ellipsis. With room 0 it returns the shortest clause form.
// For example, "vector search not enabled; on the daemon host: msgvault setup
// providers" first loses "vector search not enabled; ", then "on the daemon
// host: ".
func searchErrorTail(err string, room int) string {
	if lipgloss.Width(err) <= room {
		return err
	}
	rest := err
	for {
		i := strings.IndexAny(rest, ":;")
		if i < 0 || i+2 > len(rest) || rest[i+1] != ' ' {
			break
		}
		rest = strings.TrimPrefix(rest[i+2:], "— ")
		if lipgloss.Width("…"+rest) <= room {
			return "…" + rest
		}
	}
	if room == 0 {
		return "…" + rest
	}
	return ansi.TruncateLeft(rest, lipgloss.Width(rest)-room+1, "…")
}

// renderInfoLine renders the info/notification line with optional right-aligned loading spinner.
// Used on the second-to-last line of table views (before footer).
func (m Model) renderInfoLine(content string, loading bool) string {
	// m.styles.stats has Padding(0, 1) which adds 2 characters, so content should be m.width-2
	contentWidth := max(m.width-2, 1)

	if content == "" && !loading {
		return m.styles.stats.Render(strings.Repeat(" ", contentWidth))
	}
	if loading {
		indicator := m.spinnerIndicator()
		currentWidth := lipgloss.Width(content)
		indicatorWidth := lipgloss.Width(indicator)
		gap := max(contentWidth-currentWidth-indicatorWidth, 1)
		// Render spinner with bold style so it's visible (m.styles.stats is faint)
		styledIndicator := m.styles.spinner.Render(indicator)
		content += strings.Repeat(" ", gap) + styledIndicator
	}
	return m.styles.stats.Render(padRight(content, contentWidth))
}

// renderNotificationLine renders the notification line for detail/thread views.
// Shows flash message, right-aligned loading spinner, or blank.
func (m Model) renderNotificationLine() string {
	if m.flashMessage != "" {
		if m.loading {
			// Flash + loading spinner
			indicator := m.spinnerIndicator()
			flash := " " + m.flashMessage
			flashWidth := lipgloss.Width(flash)
			indicatorWidth := lipgloss.Width(indicator)
			gap := max(m.width-flashWidth-indicatorWidth, 1)
			return m.styles.flash.Render(padRight(flash+strings.Repeat(" ", gap)+indicator, m.width))
		}
		return m.styles.flash.Render(padRight(" "+m.flashMessage, m.width))
	}
	if m.loading {
		return m.renderInfoLine("", true)
	}
	return m.styles.normalRow.Render(strings.Repeat(" ", m.width))
}

// overlayModal renders a modal dialog over the content.
// rawHelpLines contains the help modal content. The first line is the title
// (rendered with m.styles.modalTitle at display time). This is a package-level
// variable so len() can be used without rebuilding the slice on every call.
var rawHelpLines = []string{
	"Keyboard Shortcuts", // rendered with m.styles.modalTitle in overlayModal
	"",
	"Navigation",
	"  ↑/k, ↓/j    Move cursor up/down",
	"  Ctrl+p/n    Move cursor up/down",
	"  ←/h, →/l    Prev/next message (in detail view)",
	"  PgUp/PgDn   Page up/down",
	"  Home/End    Go to first/last",
	"  Enter       Drill down",
	"  Esc         Go back",
	"",
	"Views & Sorting",
	"  g/Tab       Cycle view types",
	"  l           Jump to Lists view",
	"  t           Jump to Time view (cycle granularity when in Time)",
	"  s           Cycle sort field",
	"  v/r         Reverse sort order",
	"",
	"Selection & Actions",
	"  Space       Toggle selection",
	"  S           Select all visible",
	"  x           Clear selection",
	"  d           Stage selected/current for deletion",
	"  D           Stage all current row/filter matches",
	"  a           View all messages",
	"",
	"Other",
	"  /           Search (Tab cycles modes in message lists)",
	"  A           Select account",
	"  f           Filter (attachments, deleted)",
	"  e           Browse attachments (in message view)",
	"  s           Save email to current directory (in message view)",
	"  m           Cycle Email/Texts/Meetings/People",
	"  ,           Open Settings",
	"  q           Quit",
	"",
	"[↑/↓] Scroll  [Any other key] Close",
}

var meetingHelpLines = []string{
	"Meeting Shortcuts",
	"",
	"Navigation",
	"  ↑/k, ↓/j    Move cursor or scroll transcript",
	"  Ctrl+p/n    Move cursor or scroll transcript",
	"  ←/h, →/l    Previous/next meeting in detail",
	"  PgUp/PgDn   Page up/down",
	"  Home/End    Go to first/last meeting",
	"  Enter       Open transcript",
	"  Esc         Clear search or go back",
	"",
	"Browse & Search",
	"  /           Search titles, people, transcripts, and notes",
	"  A           Select meeting source",
	"  s           Cycle date/title sort",
	"  r           Reverse sort order",
	"",
	"Other",
	"  m           Cycle Email/Texts/Meetings/People",
	"  ,           Open Settings",
	"  ?           Show this help",
	"  q           Quit",
	"",
	"Meetings are read-only in the TUI.",
	"",
	"[↑/↓] Scroll  [Any other key] Close",
}

var peopleHelpLines = []string{
	"People Shortcuts",
	"",
	"Navigation",
	"  ↑/k, ↓/j    Move selection",
	"  PgUp/PgDn   Page up/down",
	"  Home/End    Go to first/last contact",
	"  Enter       Open selected contact",
	"  Esc         Clear search or go back",
	"  Tab         Cycle contact tabs",
	"  Shift-Tab   Cycle contact tabs backward",
	"",
	"Browse & Search",
	"  /           Search names and identifiers",
	"  r           Retry a failed directory load",
	"",
	"Other",
	"  m           Cycle Email/Texts/Meetings/People",
	"  ,           Open Settings",
	"  ?           Show this help",
	"  q           Quit",
	"",
	"[↑/↓] Scroll  [Any other key] Close",
}

var textHelpLines = []string{
	"Texts Shortcuts",
	"",
	"Navigation",
	"  ↑/k, ↓/j    Move cursor or scroll message",
	"  Ctrl+p/n    Move cursor or scroll message",
	"  PgUp/PgDn   Page up/down",
	"  Ctrl+u/d    Page up/down",
	"  Home/End/G  Go to first/last",
	"  Enter       Open the selected item",
	"  Esc         Clear find or go back",
	"  Backspace   Go back",
	"",
	"Lists",
	"  Tab         Next view",
	"  Shift-Tab   Previous view",
	"  t           Show texts by month",
	"  s           Sort by another column",
	"  r/v         Reverse the order",
	"  a           Show all conversations (keeps account)",
	"  A           Choose an account",
	"  /           Search texts (ignores filters except account)",
	"",
	"Conversation",
	"  r           Switch oldest/newest first",
	"  /           Search this conversation",
	"",
	"Message",
	"  /           Find in this message",
	"  n/N         Next/previous match",
	"  g           Go to top",
	"  e           Choose attachments to save",
	"  s           Save message to the current folder",
	"",
	"Other",
	"  m           Switch mode",
	"  ,           Open Settings",
	"  ?           Show this help",
	"  q           Quit",
	"  Ctrl+C      Quit without asking",
	"",
	"You can't change or delete texts here.",
	"",
	"[↑/↓] Scroll  [Any other key] Close",
}

func (m Model) activeHelpLines() []string {
	if m.mode == modeTexts {
		return textHelpLines
	}
	if m.mode == modeTimeline {
		return timelineHelpLines
	}
	if m.mode == modePeople {
		if m.peopleState.level == peopleLevelContact && m.peopleState.tab == peopleTabOverview {
			lines := append([]string(nil), peopleHelpLines...)
			for i, line := range lines {
				if line == "Browse & Search" {
					addition := []string{
						"  [           Previous relationship year",
						"  ]           Next relationship year",
						"  b           Brief structured view (Esc returns)",
						"  :           Brief commands: enroll, generate, reject",
					}
					lines = append(lines[:i], append(addition, lines[i:]...)...)
					break
				}
			}
			return lines
		}
		return peopleHelpLines
	}
	if m.mode == modeMeetings {
		return meetingHelpLines
	}
	return rawHelpLines
}

// helpMaxVisible returns the max visible lines for the help modal given terminal height.
func (m Model) helpMaxVisible() int {
	v := min(max(m.height-6, 1), len(m.activeHelpLines()))
	return v
}

// renderDeleteConfirmModal renders the deletion confirmation modal content.
func (m Model) renderDeleteConfirmModal() string {
	if m.pendingManifest == nil {
		return ""
	}
	var sb strings.Builder
	sb.WriteString(m.styles.modalTitle.Render("Confirm Deletion"))
	sb.WriteString("\n\n")
	_, _ = fmt.Fprintf(&sb, "Stage %d messages for deletion?\n\n", len(m.pendingManifest.GmailIDs))
	sb.WriteString("This creates a deletion batch. Messages will NOT be\n")
	sb.WriteString("deleted until you run 'msgvault delete-staged'.\n")
	sb.WriteString("Enable execution durably in the invoking CLI config:\n")
	sb.WriteString("[deletion] remote_enabled = true\n")
	sb.WriteString("Or for one command: MSGVAULT_ENABLE_REMOTE_DELETE=1\n\n")
	if m.pendingManifest.Filters.Account == "" {
		sb.WriteString("! Account not set. Use --account when executing.\n\n")
	}
	sb.WriteString("[Y] Yes, stage for deletion    [N] Cancel")
	return sb.String()
}

// renderDeleteResultModal renders the deletion result modal content.
func (m Model) renderDeleteResultModal() string {
	return m.styles.modalTitle.Render("Result") + "\n\n" +
		m.modalResult + "\n\n" +
		m.modalHint("Dismiss", "Press any key to continue")
}

// modalHint is the key line of a result or error box.
func (m Model) modalHint(otherKeys, noRetry string) string {
	if m.modalRetry == nil {
		return noRetry
	}
	return "[r] Retry  [Any other key] " + otherKeys
}

// renderQuitConfirmModal renders the quit confirmation modal content.
func (m Model) renderQuitConfirmModal() string {
	return m.styles.modalTitle.Render("Quit?") + "\n\n" +
		"Are you sure you want to quit?\n\n" +
		"[Y] Yes    [N] No"
}

// renderAccountSelectorModal renders the account selector modal content.
func (m Model) renderAccountSelectorModal() string {
	var sb strings.Builder
	title := "Select Account"
	allLabel := "All Accounts"
	if m.mode == modeMeetings {
		title = "Select Source"
		allLabel = "All Sources"
	}
	sb.WriteString(m.styles.modalTitle.Render(title))
	sb.WriteString("\n\n")
	for i, option := range m.selectorOptions() {
		label := option.label
		if i == 0 {
			label = allLabel
		}
		indicator := "○"
		if m.modalCursor == i {
			indicator = "●"
		}
		_, _ = fmt.Fprintf(&sb, " %s %s\n", indicator, label)
	}
	sb.WriteString("\n[↑/↓] Navigate  [Enter] Select  [Esc] Cancel")
	return sb.String()
}

// renderFilterModal renders the filter toggle modal content with checkboxes.
func (m Model) renderFilterModal() string {
	var sb strings.Builder
	sb.WriteString(m.styles.modalTitle.Render("Filter Messages"))
	sb.WriteString("\n\n")

	type filterOption struct {
		label   string
		checked bool
	}
	options := []filterOption{
		{"Only with attachments", m.filters.attachmentsOnly},
		{"Hide deleted from source", m.filters.hideDeletedFromSource},
	}

	for i, opt := range options {
		cursor := "  "
		if m.modalCursor == i {
			cursor = "▶ "
		}
		checkbox := "[ ]"
		if opt.checked {
			checkbox = "[x]"
		}
		_, _ = fmt.Fprintf(&sb, "%s%s %s\n", cursor, checkbox, opt.label)
	}

	sb.WriteString("\n[↑/↓] Navigate  [Space/x] Toggle  [Enter/Esc] Apply")
	return sb.String()
}

// renderHelpModal renders the help modal content with scrolling support.
func (m Model) renderHelpModal() string {
	helpLines := m.activeHelpLines()
	maxVisible := m.helpMaxVisible()

	// Clamp scroll offset
	maxScroll := max(len(helpLines)-maxVisible, 0)
	if m.helpScroll > maxScroll {
		m.helpScroll = maxScroll
	}

	// Build visible slice, rendering the title line with style
	visible := helpLines[m.helpScroll : m.helpScroll+maxVisible]
	rendered := make([]string, len(visible))
	for i, line := range visible {
		if m.helpScroll+i == 0 {
			rendered[i] = m.styles.modalTitle.Render(line)
		} else {
			rendered[i] = line
		}
	}
	return strings.Join(rendered, "\n")
}

// renderExportAttachmentsModal renders the export attachments modal content.
func (m Model) renderExportAttachmentsModal() string {
	if m.messageDetail == nil || len(m.messageDetail.Attachments) == 0 {
		return m.styles.modalTitle.Render("Attachments") + "\n\n" +
			"No attachments available.\n\n" +
			"[Esc] Close"
	}
	var sb strings.Builder
	sb.WriteString(m.styles.modalTitle.Render("Attachments"))
	sb.WriteString("\n\n")
	sb.WriteString("Choose a file to download or open:\n\n")
	for i, att := range m.messageDetail.Attachments {
		cursor := " "
		if i == m.exportCursor {
			cursor = "▶"
		}
		checkbox := "☐"
		if m.exportSelection[i] {
			checkbox = "☑"
		}
		filename := truncateRunes(textutil.SanitizeTerminal(actions.AttachmentDisplayName(att)), 60)
		_, _ = fmt.Fprintf(&sb, "%s %s %s (%s)\n", cursor, checkbox, filename, formatBytes(att.Size))
	}
	// Count selected
	selectedCount := 0
	for _, selected := range m.exportSelection {
		if selected {
			selectedCount++
		}
	}
	_, _ = fmt.Fprintf(&sb, "\n%d of %d selected\n", selectedCount, len(m.messageDetail.Attachments))
	sb.WriteString("\n[↑/↓] Navigate  [d] Download  [o] Open\n")
	sb.WriteString("[Space] Toggle  [a] All  [n] None  [Enter] Export zip  [Esc] Cancel")
	return sb.String()
}

// renderErrorModal renders the error modal content.
func (m Model) renderErrorModal() string {
	title := "Error (any key dismisses)"
	if m.modalRetry != nil {
		title = "[r] Retry  Other: dismiss"
	}
	return m.styles.modalTitle.Render(title) + "\n" +
		ansi.Wrap(m.modalResult, max(m.width-4, 20), "")
}

// renderExportResultModal renders the export result modal content.
func (m Model) renderExportResultModal() string {
	title := m.modalResultTitle
	if title == "" {
		title = "Attachment Action"
	}
	return m.styles.modalTitle.Render(title) + "\n\n" +
		textutil.SanitizeTerminalMultiline(m.modalResult) + "\n\n" +
		m.modalHint("Close", "Press any key to close")
}

func (m Model) overlayModal(background string) string {
	var modalContent string

	switch m.modal {
	case modalDeleteConfirm:
		modalContent = m.renderDeleteConfirmModal()
	case modalDeleteResult:
		modalContent = m.renderDeleteResultModal()
	case modalQuitConfirm:
		modalContent = m.renderQuitConfirmModal()
	case modalAccountSelector:
		modalContent = m.renderAccountSelectorModal()
	case modalFilterToggle:
		modalContent = m.renderFilterModal()
	case modalHelp:
		modalContent = m.renderHelpModal()
	case modalExportAttachments:
		modalContent = m.renderExportAttachmentsModal()
	case modalExportResult:
		modalContent = m.renderExportResultModal()
	case modalError:
		modalContent = m.renderErrorModal()
	case modalNone:
		// no modal; modalContent stays empty
	}

	if modalContent == "" {
		return background
	}

	// Render modal box
	modalStyle := m.styles.modal
	if m.modal == modalError {
		modalStyle = modalStyle.Padding(0, 1)
	}
	modal := modalStyle.Render(modalContent)

	// Split background and modal into lines
	bgLines := strings.Split(background, "\n")
	modalLines := strings.Split(modal, "\n")

	// Calculate vertical centering
	modalHeight := len(modalLines)
	startLine := max((len(bgLines)-modalHeight)/2, 0)

	// Calculate horizontal centering
	modalWidth := lipgloss.Width(modal)
	leftPadding := max((m.width-modalWidth)/2, 0)

	// Overlay modal onto background, preserving background where modal doesn't cover
	for i, modalLine := range modalLines {
		lineIdx := startLine + i
		if lineIdx >= len(bgLines) {
			break
		}
		// Get background line and its visual width
		bgLine := bgLines[lineIdx]
		bgWidth := lipgloss.Width(bgLine)

		// Build composite line: left background + modal + right background
		var composite strings.Builder

		// Left portion of background (before modal)
		if leftPadding > 0 {
			leftBg := truncateToWidth(bgLine, leftPadding)
			composite.WriteString(leftBg)
			// Pad if background is shorter than left padding
			if lipgloss.Width(leftBg) < leftPadding {
				composite.WriteString(strings.Repeat(" ", leftPadding-lipgloss.Width(leftBg)))
			}
		}

		// Modal content
		composite.WriteString(modalLine)

		// Right portion of background (after modal)
		rightStart := leftPadding + modalWidth
		if rightStart < bgWidth {
			rightBg := skipToWidth(bgLine, rightStart)
			composite.WriteString(rightBg)
		}

		bgLines[lineIdx] = composite.String()
	}

	return strings.Join(bgLines, "\n")
}
