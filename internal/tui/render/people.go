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

func PeopleTime(value time.Time) string {
	if value.IsZero() {
		return "—"
	}
	return value.Format("2006-01-02 15:04")
}
