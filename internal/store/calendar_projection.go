package store

import (
	"context"
	"encoding/json/v2"
	"time"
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
	var event struct {
		CalendarProjection
		OriginalStartTime string `json:"original_start_time"`
	}
	if err := json.Unmarshal([]byte(metadata), &event); err != nil {
		return &CalendarProjection{}
	}
	projection := &event.CalendarProjection
	if projection.Start == nil || *projection.Start == "" {
		projection.Start = nil
		projection.AllDay = nil
		// Google can send only the original date for a cancelled occurrence.
		if projection.Status != nil && *projection.Status == SyncStatusCancelled {
			if _, err := time.Parse(time.DateOnly, event.OriginalStartTime); err == nil {
				projection.Start = &event.OriginalStartTime
				projection.AllDay = new(true)
			}
		}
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
		if event.AllDay != nil && *event.AllDay {
			dates[id] = *event.Start
		}
		return nil
	})
	return dates, err
}
