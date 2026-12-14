package cmd

import (
	"fmt"
	"time"

	"cloud.google.com/go/civil"
	"go.kenn.io/kit/civiltime"
)

// Both --after (inclusive) and --before (exclusive) use the start of the named day.
func parseChatImportDate(value string) (time.Time, error) {
	date, err := civil.ParseDate(value)
	if err != nil {
		return time.Time{}, err
	}

	start, _, ok := civiltime.DayBounds(date, time.Local)
	if !ok {
		return time.Time{}, fmt.Errorf("date %s does not exist in %s", date, time.Local)
	}
	return start, nil
}
