package textutil

import "strings"

var icsFolds = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "")

// UnfoldICS rejoins folded iCalendar lines before charset detection (RFC 5545 §3.1).
func UnfoldICS(s string) string {
	// UTF-16 code units can contain the bytes for a newline and tab.
	if strings.HasPrefix(s, "\xff\xfe") || strings.HasPrefix(s, "\xfe\xff") {
		return s
	}
	return icsFolds.Replace(s)
}
