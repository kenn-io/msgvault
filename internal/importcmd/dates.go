package importcmd

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
)

// DateRange limits an import to messages from After up to but not including
// Before. Each is empty or a YYYY-MM-DD day in the local time zone.
type DateRange struct{ After, Before string }

// Bounds resolves each day to its start. A zero time means no limit.
func (r DateRange) Bounds() (after, before time.Time, err error) {
	for _, bound := range []struct {
		flag, day string
		at        *time.Time
	}{{"after", r.After, &after}, {"before", r.Before, &before}} {
		if bound.day == "" {
			continue
		}
		start, exists, err := calrecur.CivilDateBoundary(bound.day, time.Local)
		if err != nil {
			return after, before, fmt.Errorf("invalid --%s date: %w (use YYYY-MM-DD format)", bound.flag, err)
		}
		if !exists {
			return after, before, fmt.Errorf("invalid --%s date: date %s does not exist in the local time zone", bound.flag, bound.day)
		}
		*bound.at = start
	}
	return after, before, nil
}

func (a Archive) printDateRange(r DateRange) {
	var parts []string
	if r.After != "" {
		parts = append(parts, "after "+r.After)
	}
	if r.Before != "" {
		parts = append(parts, "before "+r.Before)
	}
	if len(parts) > 0 {
		a.printf("Date filter: %s\n", strings.Join(parts, ", "))
	}
}

func (a Archive) printRate(messages int, elapsed time.Duration) {
	if messages > 0 && elapsed.Seconds() > 0 {
		a.printf("  Rate:             %.1f messages/sec\n", float64(messages)/elapsed.Seconds())
	}
}
