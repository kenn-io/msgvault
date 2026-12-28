package calevent

import (
	"strings"
	"time"
)

// WhenLine formats an event range, including the last occupied day.
func WhenLine(start, end time.Time, allDay bool) string {
	if start.IsZero() {
		return ""
	}
	if allDay {
		// All-day end dates are exclusive; show the last included day.
		if !end.IsZero() {
			if last := end.AddDate(0, 0, -1); last.After(start) {
				return "When: " + start.Format("2006-01-02") + " to " + last.Format("2006-01-02") + " (all day)"
			}
		}
		return "When: " + start.Format("2006-01-02") + " (all day)"
	}
	if !end.IsZero() {
		return "When: " + start.Format("2006-01-02 15:04 MST") + " - " + end.Format("2006-01-02 15:04 MST")
	}
	return "When: " + start.Format("2006-01-02 15:04 MST")
}

// BodyText keeps display names searchable without adding address fields.
func BodyText(title, when, location, description string, names []string) string {
	var lines []string
	if location != "" {
		location = "Location: " + location
	}
	for _, line := range []string{title, when, location, description} {
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(names) > 0 {
		lines = append(lines, "Attendees: "+strings.Join(names, ", "))
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
