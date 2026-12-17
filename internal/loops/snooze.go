package loops

import (
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	"go.kenn.io/kit/civiltime"
)

var errSnoozeDateSkipped = errors.New("snooze date does not exist in this time zone")

// ParseSnoozeDate returns the first instant of a date in the given location.
func ParseSnoozeDate(value string, loc *time.Location) (time.Time, error) {
	date, err := civil.ParseDate(value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse snooze date: %w", err)
	}
	start, _, ok := civiltime.DayBounds(date, loc)
	if !ok {
		return time.Time{}, errSnoozeDateSkipped
	}
	return start, nil
}

// ParseSnoozeUntil accepts an absolute instant, the start of a date in now's
// location, or a duration from now.
func ParseSnoozeUntil(value string, now time.Time) (time.Time, error) {
	until, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		until, err = ParseSnoozeDate(value, now.Location())
	}
	if errors.Is(err, errSnoozeDateSkipped) {
		return time.Time{}, err
	}
	if err != nil {
		var duration time.Duration
		duration, err = time.ParseDuration(value)
		if err == nil {
			until = now.Add(duration)
		}
	}
	if err != nil || !until.After(now) {
		return time.Time{}, errors.New("snooze until must be a future date, RFC3339 instant, or duration")
	}
	return until, nil
}
