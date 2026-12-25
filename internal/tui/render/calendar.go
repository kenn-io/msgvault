package render

import (
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// WriteCalendarLines prints a calendar event's state, skipping fields the
// stored event does not carry.
func WriteCalendarLines(w io.Writer, calendar *store.CalendarProjection) {
	if calendar == nil {
		return
	}
	line := func(label string, value *string) {
		if value != nil && *value != "" {
			_, _ = fmt.Fprintf(w, "%-9s%s\n", label, textutil.SanitizeTerminal(*value))
		}
	}
	line("Status:", calendar.Status)
	start, end := calendar.Start, calendar.End
	if calendar.AllDay != nil && *calendar.AllDay {
		if start != nil && end != nil {
			if last, ok := store.AllDayLastDate(*start, *end); ok {
				end = &last
			}
		}
		if start != nil {
			start = new(*start + " (all day)")
		}
		if end != nil {
			end = new(*end + " (all day)")
		}
	}
	line("Start:", start)
	line("End:", end)
	line("Zone:", calendar.TimeZone)
}
