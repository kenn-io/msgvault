package cmd

import (
	"context"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/calendarwindow"
)

func (a *storeAPIAdapter) ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error) {
	return a.store.ListCalendarOccurrencesContext(ctx, from, to)
}

var _ api.CalendarEventStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) AllDayDates(ctx context.Context, ids []int64) (map[int64]string, error) {
	return a.store.AllDayDates(ctx, ids)
}
