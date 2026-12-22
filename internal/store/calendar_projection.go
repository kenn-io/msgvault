package store

import (
	"context"
	"encoding/json/v2"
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

// ParseCalendarProjection reads the calendar state from calendar event
// metadata. Unreadable metadata yields an empty projection. Without a start
// time, all_day is unknown too, so it is cleared.
func ParseCalendarProjection(metadata string) *CalendarProjection {
	projection := &CalendarProjection{}
	if err := json.Unmarshal([]byte(metadata), projection); err != nil {
		return &CalendarProjection{}
	}
	if projection.Start == nil || *projection.Start == "" {
		projection.Start = nil
		projection.AllDay = nil
	}
	return projection
}

// AllDayDates returns the civil start dates for all-day events on a result page.
func (s *Store) AllDayDates(ctx context.Context, ids []int64) (map[int64]string, error) {
	dates := make(map[int64]string)
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT id, metadata FROM messages WHERE message_type = 'calendar_event' AND metadata IS NOT NULL AND id IN (%s)`, func(rows *loggedRows) error {
		var id int64
		var metadata string
		if err := rows.Scan(&id, &metadata); err != nil {
			return err
		}
		event := ParseCalendarProjection(metadata)
		if event.AllDay != nil && *event.AllDay && event.Start != nil {
			dates[id] = *event.Start
		}
		return nil
	})
	return dates, err
}
