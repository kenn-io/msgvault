package directory

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/render"
)

const blankIndicator = "   "

// Viewport supplies the shell's current position, theme and animation frame.
type Viewport struct {
	Location             *time.Location
	Width, VisibleRows   int
	Cursor, ScrollOffset int
	Title, Spinner       string
	Styles               *render.Styles
	Err                  error
}

func (m *Model) View(v Viewport) string {
	line1 := v.Styles.TitleBar.Render(render.PadRight(
		v.Title+" [People]", max(v.Width-2, 0),
	))
	position := fmt.Sprintf("%d loaded", len(m.Rows))
	if m.totalCount > 0 {
		position = fmt.Sprintf("%d of %d", len(m.Rows), m.totalCount)
	}
	line2 := v.Styles.Stats.Render(render.PadRight(
		render.TruncateToWidth(" People Directory | "+position+" ", max(v.Width-2, 0)),
		max(v.Width-2, 0),
	))
	return strings.Join([]string{line1, line2, m.body(v), m.footer(v)}, "\n")
}

type tableColumns struct {
	labelWidth      int
	identifierWidth int
	lastWidth       int
	showIdentifiers bool
	showLast        bool
	showCounts      bool
}

func layout(width int) tableColumns {
	columns := tableColumns{labelWidth: max(width-3, 1)}
	switch {
	case width >= 80:
		columns.showIdentifiers = true
		columns.showLast = true
		columns.showCounts = true
		remaining := max(width-40, 2)
		columns.labelWidth = min(30, max(16, remaining/2))
		columns.identifierWidth = max(remaining-columns.labelWidth, 1)
		columns.lastWidth = 16
	case width >= 60:
		columns.showIdentifiers = true
		columns.showLast = true
		remaining := max(width-23, 2)
		columns.labelWidth = min(24, max(12, remaining/2))
		columns.identifierWidth = max(remaining-columns.labelWidth, 1)
		columns.lastWidth = 16
	case width >= 45:
		columns.showIdentifiers = true
		remaining := max(width-5, 2)
		columns.labelWidth = min(22, max(12, remaining/2))
		columns.identifierWidth = max(remaining-columns.labelWidth, 1)
	}
	return columns
}

func tableHeader(columns tableColumns) string {
	row := blankIndicator + render.Cell("Label", columns.labelWidth)
	if columns.showIdentifiers {
		row += "  " + render.Cell("Identifiers", columns.identifierWidth)
	}
	if columns.showLast {
		row += "  " + render.Cell("Last interaction", columns.lastWidth)
	}
	if columns.showCounts {
		row += "  " + render.Cell("Activity", 8) + "  " + render.Cell("Files", 5)
	}
	return row
}

func tableRow(person query.PersonSummary, selected bool, columns tableColumns, location *time.Location) string {
	indicator := blankIndicator
	if selected {
		indicator = "▶  "
	}
	row := indicator + render.Cell(person.DisplayLabel, columns.labelWidth)
	if columns.showIdentifiers {
		row += "  " + render.Cell(render.CompactIdentifiers(person.Identifiers), columns.identifierWidth)
	}
	if columns.showLast {
		row += "  " + render.Cell(render.ContactTime(person.LastAt, location), columns.lastWidth)
	}
	if columns.showCounts {
		row += "  " + render.Cell(strconv.FormatInt(person.ActivityCount, 10), 8)
		row += "  " + render.Cell(strconv.FormatInt(person.FileCount, 10), 5)
	}
	return row
}

func (m *Model) body(v Viewport) string {
	columns := layout(v.Width)
	var sb strings.Builder
	sb.WriteString(v.Styles.TableHeader.Render(render.PadRight(
		tableHeader(columns), max(v.Width, 0),
	)))
	sb.WriteString("\n")
	sb.WriteString(v.Styles.Separator.Render(strings.Repeat("─", max(v.Width, 0))))
	sb.WriteString("\n")

	visible := v.VisibleRows
	completionLines := m.suggestionLines(min(6, max(visible-1, 0)))
	directoryVisible := visible - len(completionLines)
	end := min(v.ScrollOffset+directoryVisible, len(m.Rows))
	used := 0
	if len(m.Rows) == 0 {
		var message string
		style := v.Styles.NormalRow
		switch {
		case v.Err != nil:
			message = v.Err.Error() + " [r retry]"
			style = v.Styles.Err
		case m.Loading:
			message = v.Spinner + " Loading people..."
		case m.Initialized:
			message = "No people found"
		}
		if message != "" {
			sb.WriteString(style.Render(render.PadRight(blankIndicator+message, max(v.Width, 0))))
			sb.WriteString("\n")
			used = 1
		}
	}
	for i := v.ScrollOffset; i < end; i++ {
		style := v.Styles.NormalRow
		if i == v.Cursor {
			style = v.Styles.CursorRow
		}
		row := tableRow(m.Rows[i], i == v.Cursor, columns, v.Location)
		sb.WriteString(style.Render(render.PadRight(row, max(v.Width, 0))))
		sb.WriteString("\n")
		used++
	}
	for ; used < directoryVisible; used++ {
		sb.WriteString(v.Styles.NormalRow.Render(strings.Repeat(" ", max(v.Width, 0))))
		sb.WriteString("\n")
	}
	for _, line := range completionLines {
		style := v.Styles.NormalRow
		if line.selected {
			style = v.Styles.CursorRow
		} else if line.isError {
			style = v.Styles.Err
		}
		sb.WriteString(style.Render(render.PadRight(
			render.TruncateToWidth(line.text, max(v.Width, 0)), max(v.Width, 0),
		)))
		sb.WriteString("\n")
	}

	info := ""
	if m.SearchActive {
		info = "Search people: " + m.SearchInput.View()
	} else if m.Notice != "" {
		info = m.Notice
	} else if v.Err != nil && len(m.Rows) > 0 {
		info = v.Err.Error() + " [r retry]"
	} else if m.SearchQuery != "" {
		info = fmt.Sprintf("Search: %q", m.SearchQuery)
	} else if m.LoadingMore {
		info = "Loading more people..."
	}
	var indicator string
	if m.Loading {
		indicator = v.Spinner
	}
	sb.WriteString(v.Styles.InfoLine(v.Width, info, indicator))
	return sb.String()
}

type suggestionLine struct {
	text     string
	selected bool
	isError  bool
}

func (m *Model) suggestionLines(limit int) []suggestionLine {
	if !m.SearchActive || limit <= 0 {
		return nil
	}
	lines := make([]suggestionLine, 0, limit)
	if len(m.Completions) > 0 {
		lines = append(lines, suggestionLine{text: " Suggestions"})
		rowCapacity := max(limit-1, 0)
		start := min(
			max(m.CompletionCursor-rowCapacity+1, 0),
			max(len(m.Completions)-rowCapacity, 0),
		)
		end := min(start+rowCapacity, len(m.Completions))
		for i := start; i < end; i++ {
			row := m.Completions[i]
			indicator := blankIndicator
			if i == m.CompletionCursor {
				indicator = "▶  "
			}
			lines = append(lines, suggestionLine{
				selected: i == m.CompletionCursor,
				text: fmt.Sprintf("%s%s · %s · %s · %s", indicator,
					textutil.SanitizeTerminal(row.DisplayLabel), row.Kind,
					textutil.SanitizeTerminal(row.Value), textutil.SanitizeTerminal(row.Source)),
			})
		}
	}
	if len(lines) < limit && m.completionErr != nil {
		lines = append(lines, suggestionLine{
			text: blankIndicator + textutil.SanitizeTerminal(m.completionErr.Error()), isError: true,
		})
	} else if len(lines) == 0 && m.CompletionLoading {
		lines = append(lines, suggestionLine{text: "   Completing people search..."})
	}
	return lines
}

func (m *Model) footer(v Viewport) string {
	keys := []string{"↑/k", "↓/j", "Enter", "/ search", "m mode", "? help"}
	if m.SearchActive {
		keys = []string{"↑/↓ suggest", "Tab accept", "Enter open", "Esc cancel", "? help"}
	}
	if v.Width < 60 {
		keys = []string{"↑/↓", "Enter", "/", "m", "?"}
		if m.SearchActive {
			keys = []string{"↑/↓", "Tab", "Enter", "Esc", "?"}
		}
	}
	footer := " " + strings.Join(keys, " │ ")
	contentWidth := max(v.Width-2, 1)
	if len(m.Rows) > 0 {
		position := fmt.Sprintf(" %d/%d ", v.Cursor+1, len(m.Rows))
		gap := contentWidth - lipgloss.Width(footer) - lipgloss.Width(position)
		if gap >= 1 {
			footer += strings.Repeat(" ", gap) + position
		}
	}
	return v.Styles.Footer.Render(render.PadRight(render.TruncateToWidth(footer, contentWidth), contentWidth))
}
