package search

import "time"

// DateConditions selects the calendar date or exact time before ranking and limiting matches.
func DateConditions(after, before, timedAfter, timedBefore *time.Time, timestamp string, postgres bool, bind func(time.Time) string) []string {
	var conditions []string
	add := func(date, timed *time.Time, op string) {
		if date == nil && timed == nil {
			return
		}
		condition := "TRUE"
		if date != nil {
			condition = timestamp + op + bind(*date)
		}
		if timed != nil && (date == nil || !date.Equal(*timed)) {
			condition = "(CASE WHEN " + allDayEvent(postgres) + " THEN " + condition + " ELSE " + timestamp + op + bind(*timed) + " END)"
		}
		conditions = append(conditions, condition)
	}
	add(after, timedAfter, " >= ")
	add(before, timedBefore, " < ")
	return conditions
}

func allDayEvent(postgres bool) string {
	flag := "CASE WHEN json_valid(m.metadata) THEN m.metadata ->> 'all_day' = 1 END"
	if postgres {
		flag = "m.metadata ->> 'all_day' = 'true'"
	}
	// A cancellation can have only an original start date in the calendar projection.
	return "m.message_type = 'calendar_event' AND (" + flag + " OR EXISTS (SELECT 1 FROM calendar_events e WHERE e.message_id = m.id AND e.all_day))"
}
