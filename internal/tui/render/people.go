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

// ContactDisplayTime preserves midnight UTC because contact summaries don't say
// whether the first or latest interaction came from an all-day event.
func ContactDisplayTime(value time.Time, zone *time.Location) time.Time {
	if value.Equal(value.Truncate(24 * time.Hour)) {
		return value
	}
	return textutil.InDisplayZone(value, "", zone)
}

func ContactTime(value time.Time, zone *time.Location) string {
	return formatPeopleTime(ContactDisplayTime(value, zone))
}

func PeopleTime(value time.Time, zone *time.Location) string {
	return formatPeopleTime(textutil.InDisplayZone(value, "", zone))
}

func formatPeopleTime(value time.Time) string {
	if value.IsZero() {
		return "—"
	}
	return value.Format("2006-01-02 15:04")
}
