package store

import (
	"context"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
)

// ListCalendarOccurrencesContext expands archived series in a half-open window.
func (s *Store) ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error) {
	return s.listCalendarOccurrences(ctx, from, to, true)
}

func (s *Store) listCalendarOccurrences(ctx context.Context, from, to time.Time, filterOverlap bool) (calendarwindow.CalendarOccurrencePage, error) {
	page := calendarwindow.CalendarOccurrencePage{Occurrences: []calendarwindow.CalendarOccurrence{}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return page, err
	}
	defer release()
	rows, omitted, err := calendarEventRowsInWindow(ctx, s.meetingSQLReader(ctx), s.dialect, from, to)
	if err != nil {
		return page, err
	}
	remaining := calrecur.RequestReadBudget - len(rows)
	page, err = s.calendarExpander().Expand(ctx, rows, from, to, filterOverlap, &remaining)
	if omitted != 0 {
		page.Unexpandable = append(page.Unexpandable, calendarwindow.CalendarUnexpandable{MessageID: omitted, Reason: fmt.Sprintf("this and older emailed series are not shown; more than %d recurring series overlap the window", maxCalendarSeries)})
	}
	return page, err
}

// maxCalendarPageDetailBytes bounds the titles and attendees that one listing
// repeats for each occurrence.
var maxCalendarPageDetailBytes = 64 << 20

func (s *Store) calendarExpander() calendarwindow.Expander {
	return calendarwindow.Expander{MaxDetailBytes: maxCalendarPageDetailBytes, CancellationFields: s.calendarCancellationFields}
}
