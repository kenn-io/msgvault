package render

import (
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
)

func Cell(value string, width int) string {
	return PadRight(TruncateRunes(textutil.SanitizeTerminal(value), width), width)
}

func CompactIdentifiers(identifiers []query.PersonIdentifier) string {
	values := make([]string, 0, len(identifiers))
	seen := make(map[string]struct{}, len(identifiers))
	for _, identifier := range identifiers {
		value := strings.TrimSpace(identifier.DisplayValue)
		if value == "" {
			value = strings.TrimSpace(identifier.Value)
		}
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	if len(values) == 0 {
		return "—"
	}
	return strings.Join(values, ", ")
}

// FormatContactTime labels midnight UTC because contact summaries and briefs
// don't distinguish all-day events from timed interactions at that instant.
func FormatContactTime(value time.Time, zone *time.Location, layout string) string {
	if !value.IsZero() && value.Equal(value.Truncate(24*time.Hour)) {
		return value.UTC().Format("2006-01-02 MST")
	}
	return FormatPeopleTime(value, zone, layout)
}

func ContactTime(value time.Time, zone *time.Location) string {
	return FormatContactTime(value, zone, "2006-01-02 15:04")
}

func PeopleTime(value time.Time, zone *time.Location) string {
	return FormatPeopleTime(value, zone, "2006-01-02 15:04")
}

func FormatPeopleTime(value time.Time, zone *time.Location, layout string) string {
	if value.IsZero() {
		return "—"
	}
	return textutil.InDisplayZone(value, "", zone).Format(layout)
}
