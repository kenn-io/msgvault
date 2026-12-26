package relationship

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/render"
)

const heatCellWidth = 2

type heatPanel struct {
	start time.Time
	end   time.Time
}

func heatCell(
	styles render.Styles, level identityindex.HeatLevel, future, noColor bool,
) string {
	if future {
		return strings.Repeat(" ", heatCellWidth)
	}
	index := heatLevelIndex(level)
	if noColor {
		glyphs := [...]string{"· ", "░ ", "▒ ", "▓ ", "█ "}
		return glyphs[index]
	}
	return styles.RelationshipHeat[index].Render("■ ")
}

func heatLevelIndex(level identityindex.HeatLevel) int {
	switch level {
	case identityindex.HeatFirstQuartile:
		return 1
	case identityindex.HeatSecondQuartile:
		return 2
	case identityindex.HeatThirdQuartile:
		return 3
	case identityindex.HeatFourthQuartile:
		return 4
	default:
		return 0
	}
}

func heatmapLines(
	calendar *query.RelationshipCalendarResponse,
	width int,
	styles render.Styles,
	noColor bool,
) []string {
	if calendar == nil {
		return nil
	}
	width = max(width, 1)
	yearStart := time.Date(calendar.Year, time.January, 1, 0, 0, 0, 0, time.UTC)
	yearEnd := time.Date(calendar.Year, time.December, 31, 0, 0, 0, 0, time.UTC)
	fullPanel := heatPanel{start: yearStart, end: yearEnd}
	panels := []heatPanel{fullPanel}
	if heatPanelWidth(fullPanel) > width {
		panels = []heatPanel{
			{start: yearStart, end: time.Date(calendar.Year, time.June, 30, 0, 0, 0, 0, time.UTC)},
			{start: time.Date(calendar.Year, time.July, 1, 0, 0, 0, 0, time.UTC), end: yearEnd},
		}
	}

	yearLabel := strconv.Itoa(calendar.Year)
	if calendar.Timezone == "UTC" {
		yearLabel += " · UTC"
	}
	lines := []string{alignedLine("● Relationship", yearLabel, width)}
	for _, panel := range panels {
		lines = append(lines, heatPanelLines(calendar, panel, styles, noColor)...)
	}
	if hasActivity(calendar) {
		lines = append(lines, "")
	} else {
		lines = append(lines, fmt.Sprintf("No interactions in %d.", calendar.Year))
	}
	legend := "Less "
	levels := [...]identityindex.HeatLevel{
		identityindex.HeatNone,
		identityindex.HeatFirstQuartile,
		identityindex.HeatSecondQuartile,
		identityindex.HeatThirdQuartile,
		identityindex.HeatFourthQuartile,
	}
	var legendBuilder strings.Builder
	for index, level := range levels {
		legendBuilder.WriteString(heatCell(styles, level, false, noColor))
		if index < len(levels)-1 {
			legendBuilder.WriteString(" ")
		}
	}
	legend += legendBuilder.String()
	lines = append(lines, legend+"More", alignedLine(
		fmt.Sprintf("Current %d/100", calendar.Current.Temperature),
		fmt.Sprintf("Peak %d/100 - %d", calendar.PeakTemperature, calendar.PeakYear),
		width,
	))
	previous := "[ previous year"
	next := "next year ]"
	lines = append(lines, alignedLine(previous, next, width))
	return lines
}

func heatPanelWidth(panel heatPanel) int {
	start := previousSunday(panel.start)
	end := nextSaturday(panel.end)
	weeks := int(end.Sub(start).Hours()/24)/7 + 1
	return 4 + weeks*heatCellWidth
}

func heatPanelLines(
	calendar *query.RelationshipCalendarResponse,
	panel heatPanel,
	styles render.Styles,
	noColor bool,
) []string {
	gridStart := previousSunday(panel.start)
	gridEnd := nextSaturday(panel.end)
	weeks := int(gridEnd.Sub(gridStart).Hours()/24)/7 + 1
	lineWidth := 4 + weeks*heatCellWidth
	monthLine := []rune(strings.Repeat(" ", lineWidth))
	for month := panel.start.Month(); month <= panel.end.Month(); month++ {
		first := time.Date(calendar.Year, month, 1, 0, 0, 0, 0, time.UTC)
		if first.Before(panel.start) {
			first = panel.start
		}
		week := int(first.Sub(gridStart).Hours()/24) / 7
		writeRunes(monthLine, 4+week*heatCellWidth, month.String()[:3])
	}

	days := make(map[string]query.RelationshipCalendarDay, len(calendar.Days))
	var elapsedEnd time.Time
	for _, day := range calendar.Days {
		days[day.Date] = day
		parsed, err := time.Parse(time.DateOnly, day.Date)
		if err == nil && parsed.After(elapsedEnd) {
			elapsedEnd = parsed
		}
	}
	lines := []string{strings.TrimRight(string(monthLine), " ")}
	labels := [...]string{"Sun", "", "Tue", "", "Thu", "", "Sat"}
	for weekday := range 7 {
		var row strings.Builder
		_, _ = fmt.Fprintf(&row, "%-4s", labels[weekday])
		for week := range weeks {
			date := gridStart.AddDate(0, 0, week*7+weekday)
			outside := date.Before(panel.start) || date.After(panel.end)
			future := outside || elapsedEnd.IsZero() || date.After(elapsedEnd)
			day := days[date.Format(time.DateOnly)]
			row.WriteString(heatCell(styles, day.Level, future, noColor))
		}
		lines = append(lines, strings.TrimRight(row.String(), " "))
	}
	return lines
}

func alignedLine(left, right string, width int) string {
	leftWidth := lipgloss.Width(left)
	rightWidth := lipgloss.Width(right)
	gap := width - leftWidth - rightWidth
	if gap < 1 {
		if right == "" {
			return render.TruncateToWidth(left, width)
		}
		return render.TruncateToWidth(left+" "+right, width)
	}
	return left + strings.Repeat(" ", gap) + right
}

func previousSunday(date time.Time) time.Time {
	return date.AddDate(0, 0, -int(date.Weekday()))
}

func nextSaturday(date time.Time) time.Time {
	return date.AddDate(0, 0, 6-int(date.Weekday()))
}

func writeRunes(target []rune, offset int, value string) {
	for _, character := range value {
		if offset >= len(target) {
			return
		}
		target[offset] = character
		offset++
	}
}

func hasActivity(calendar *query.RelationshipCalendarResponse) bool {
	for _, day := range calendar.Days {
		if day.Total > 0 {
			return true
		}
	}
	return false
}
