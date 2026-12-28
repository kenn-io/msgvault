package textutil

import "time"

// InDisplayZone moves a message time into zone for display. A nil zone leaves it
// unchanged, and so does a calendar event: an all-day event sits at midnight UTC
// on its own date.
func InDisplayZone(value time.Time, messageType string, zone *time.Location) time.Time {
	if zone == nil || messageType == "calendar_event" {
		return value
	}
	return value.In(zone)
}

// FormatMessageDate displays missing message timestamps as unknown.
func FormatMessageDate(value time.Time, layout string) string {
	if value.IsZero() {
		return "unknown"
	}
	return value.Format(layout)
}
