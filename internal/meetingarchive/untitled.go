package meetingarchive

import "time"

// UntitledName names a meeting that has no title of its own by the day it
// started in loc.
func UntitledName(started time.Time, loc *time.Location) string {
	if started.IsZero() {
		return "Meeting"
	}
	return "Meeting on " + started.In(loc).Format(time.DateOnly)
}
