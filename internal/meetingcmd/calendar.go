package meetingcmd

import (
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/calendarwindow"
)

func WriteExpansionWarnings(out io.Writer, events []calendarwindow.CalendarUnexpandable) error {
	if len(events) == 0 {
		return nil
	}
	noun := "events"
	if len(events) == 1 {
		noun = "event"
	}
	if _, err := fmt.Fprintf(out, "%d %s could not be expanded: ", len(events), noun); err != nil {
		return fmt.Errorf("write calendar events: %w", err)
	}
	for i, event := range events {
		if i > 0 {
			if _, err := fmt.Fprint(out, ", "); err != nil {
				return fmt.Errorf("write calendar events: %w", err)
			}
		}
		if _, err := fmt.Fprintf(out, "message %d (%s)", event.MessageID, event.Reason); err != nil {
			return fmt.Errorf("write calendar events: %w", err)
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return fmt.Errorf("write calendar events: %w", err)
	}
	return nil
}

func OccurrenceStatus(o calendarwindow.CalendarOccurrence) string {
	if o.DeletedFromSource {
		return "deleted"
	}
	return o.Status
}
