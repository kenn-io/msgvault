package calevent

import "time"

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
		return "When: " + start.Format("2006-01-02 15:04") + " - " + end.Format("2006-01-02 15:04")
	}
	return "When: " + start.Format("2006-01-02 15:04")
}
