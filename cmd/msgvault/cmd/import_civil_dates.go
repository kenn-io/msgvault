package cmd

import (
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
)

// parseChatImportDate resolves both inclusive after and exclusive before to the start of the named day.
func parseChatImportDate(value string) (time.Time, error) {
	start, exists, err := calrecur.CivilDateBoundary(value, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w (use YYYY-MM-DD format)", err)
	}
	if !exists {
		return time.Time{}, fmt.Errorf("date %s does not exist in the local time zone", value)
	}
	return start, nil
}
