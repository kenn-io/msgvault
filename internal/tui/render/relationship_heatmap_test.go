package render

import (
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestRelationshipHeatmapCellsHaveFixedWidthAcrossAllLevelsAndFuture(t *testing.T) {
	styles := NewStyles(true)
	levels := []identityindex.HeatLevel{
		identityindex.HeatNone,
		identityindex.HeatFirstQuartile,
		identityindex.HeatSecondQuartile,
		identityindex.HeatThirdQuartile,
		identityindex.HeatFourthQuartile,
	}
	for _, noColor := range []bool{false, true} {
		for _, level := range levels {
			cell := relationshipHeatCell(styles, level, false, noColor)
			assert.Equal(t, relationshipHeatCellWidth, lipgloss.Width(cell),
				"level %s noColor=%v", level, noColor)
		}
		assert.Equal(t, relationshipHeatCellWidth,
			lipgloss.Width(relationshipHeatCell(styles, identityindex.HeatNone, true, noColor)))
	}
}

func TestRelationshipHeatmapWideUsesSundayRowsMonthsAndAlignedSummary(t *testing.T) {
	assert := assert.New(t)
	calendar := tuitest.RelationshipCalendar()
	calendar.Days = relationshipElapsedDays(calendar.Year, time.Date(2026, 8, 22, 0, 0, 0, 0, time.UTC))
	calendar.Days[1].Level = identityindex.HeatFirstQuartile
	calendar.Days[2].Level = identityindex.HeatSecondQuartile
	calendar.Days[3].Level = identityindex.HeatThirdQuartile
	calendar.Days[4].Level = identityindex.HeatFourthQuartile

	lines := RelationshipHeatmapLines(calendar, 120, NewStyles(true), true)
	view := strings.Join(lines, "\n")
	require.NotEmpty(t, lines)
	assert.Contains(lines[0], "● Relationship")
	for _, month := range []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"} {
		assert.Contains(view, month)
	}
	for _, weekday := range []string{"Sun", "Tue", "Thu", "Sat"} {
		assert.Contains(view, weekday)
	}
	assert.Contains(view, "Less")
	assert.Contains(view, "More")
	summary := findLineContaining(lines, "Current 62/100")
	assert.Contains(summary, "Peak 87/100 - 2018")
	assert.True(strings.HasSuffix(summary, "Peak 87/100 - 2018"))
	navigation := findLineContaining(lines, "[ previous year")
	assert.True(strings.HasPrefix(navigation, "[ previous year"))
	assert.True(strings.HasSuffix(navigation, "next year ]"))
}

func TestRelationshipHeatmapNarrowStacksEqualSizedHalfYearsAndLeavesFutureBlank(t *testing.T) {
	assert := assert.New(t)
	calendar := tuitest.RelationshipCalendar()
	lines := RelationshipHeatmapLines(calendar, 70, NewStyles(true), true)
	view := strings.Join(lines, "\n")
	assert.Contains(view, "Jan")
	assert.Contains(view, "Jun")
	assert.Contains(view, "Jul")
	assert.Contains(view, "Dec")
	assert.GreaterOrEqual(strings.Count(view, "Sun"), 2, "each half has Sunday-first labels")
	firstHalfDays := strings.Join(lines[2:9], "")
	assert.Equal(5, strings.Count(firstHalfDays, "·")+strings.Count(firstHalfDays, "░")+
		strings.Count(firstHalfDays, "▒")+strings.Count(firstHalfDays, "▓")+
		strings.Count(firstHalfDays, "█"), "future dates remain blank")
	for _, line := range lines {
		assert.LessOrEqual(lipgloss.Width(line), 70)
	}
	assert.NotContains(view, "No interactions in 2026.")

	empty := tuitest.RelationshipCalendar()
	empty.Days = relationshipElapsedDays(2026, time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC))
	assert.Contains(strings.Join(
		RelationshipHeatmapLines(empty, 70, NewStyles(true), true), "\n",
	), "No interactions in 2026.")
}

func TestRelationshipHeatmapYearLabel(t *testing.T) {
	for _, tt := range []struct {
		timezone string
		want     string
	}{
		{timezone: "UTC", want: "2026 · UTC"},
		{timezone: "America/New_York", want: "2026"},
	} {
		t.Run(tt.timezone, func(t *testing.T) {
			calendar := tuitest.RelationshipCalendar()
			calendar.Timezone = tt.timezone
			lines := RelationshipHeatmapLines(calendar, 120, NewStyles(true), true)
			require.NotEmpty(t, lines)
			assert.True(t, strings.HasSuffix(lines[0], tt.want), "year is unbracketed and right aligned with UTC labeled")
		})
	}
}

func TestRelationshipHeatmapSupportsFiftyThreeAndFiftyFourWeekYears(t *testing.T) {
	assert.Equal(t, 4+53*relationshipHeatCellWidth, relationshipHeatPanelWidth(relationshipHeatPanel{
		start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		end:   time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC),
	}))
	assert.Equal(t, 4+54*relationshipHeatCellWidth, relationshipHeatPanelWidth(relationshipHeatPanel{
		start: time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC),
		end:   time.Date(2028, 12, 31, 0, 0, 0, 0, time.UTC),
	}))
}

func relationshipElapsedDays(year int, end time.Time) []query.RelationshipCalendarDay {
	days := make([]query.RelationshipCalendarDay, 0, end.YearDay())
	for day := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC); !day.After(end); day = day.AddDate(0, 0, 1) {
		days = append(days, query.RelationshipCalendarDay{Date: day.Format(time.DateOnly)})
	}
	return days
}

func findLineContaining(lines []string, value string) string {
	for _, line := range lines {
		if strings.Contains(line, value) {
			return line
		}
	}
	return ""
}
