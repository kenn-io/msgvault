package textutil

import "time"

// FormatMessageDate displays missing message timestamps as unknown.
func FormatMessageDate(value time.Time, layout string) string {
	if value.IsZero() {
		return "unknown"
	}
	return value.Format(layout)
}
