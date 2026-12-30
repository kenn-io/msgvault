package store

import (
	"context"
	"encoding/json/v2"
	"time"

	"go.kenn.io/msgvault/internal/store/sqltrace"
)

const messageTypeCalendarEvent = "calendar_event"

// CalendarProjection is the calendar state that calendar sync stores in a
// calendar event's metadata. A field is nil when the stored event does not
// carry it, such as a cancellation recorded before any details were seen.
type CalendarProjection struct {
	Status   *string `json:"status"`
	Sequence *int64  `json:"sequence"`
	Start    *string `json:"start"`
	End      *string `json:"end"`
	AllDay   *bool   `json:"all_day"`
	TimeZone *string `json:"time_zone"`
	ICalUID  *string `json:"ical_uid"`
}

// AllDayLastDate converts an exclusive end to the last included date.
// Without a usable end, it returns the start date and false.
func AllDayLastDate(start, end string) (string, bool) {
	if end <= start {
		return start, false
	}
	day, err := time.Parse(time.DateOnly, end)
	if err != nil {
		return start, false
	}
	return day.AddDate(0, 0, -1).Format(time.DateOnly), true
}

// ParseCalendarProjection reads the calendar state from calendar event
// metadata. Unreadable metadata yields an empty projection. Without a start
// time, all_day is unknown too, so it is cleared, unless the event is a
// cancellation with an originalDate (calendar_events.original_start_date).
func ParseCalendarProjection(metadata, originalDate string) *CalendarProjection {
	projection := &CalendarProjection{}
	if err := json.Unmarshal([]byte(metadata), projection); err != nil {
		return &CalendarProjection{}
	}
	if projection.Start == nil || *projection.Start == "" {
		projection.Start = nil
		projection.AllDay = nil
		if originalDate != "" && projection.Status != nil && *projection.Status == SyncStatusCancelled {
			projection.Start = &originalDate
			projection.AllDay = new(true)
		}
	}
	return projection
}

// AllDayDates returns the civil start dates for all-day events on a result page.
func (s *Store) AllDayDates(ctx context.Context, ids []int64) (map[int64]string, error) {
	dates := make(map[int64]string)
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT m.id, m.metadata, COALESCE(e.original_start_date, '') FROM messages m LEFT JOIN calendar_events e ON e.message_id = m.id WHERE m.message_type = 'calendar_event' AND m.metadata IS NOT NULL AND m.id IN (%s)`, func(rows *sqltrace.Rows) error {
		var id int64
		var metadata, originalDate string
		if err := rows.Scan(&id, &metadata, &originalDate); err != nil {
			return err
		}
		event := ParseCalendarProjection(metadata, originalDate)
		if event.AllDay != nil && *event.AllDay {
			dates[id] = *event.Start
		}
		return nil
	})
	return dates, err
}
