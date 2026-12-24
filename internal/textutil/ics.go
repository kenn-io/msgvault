package textutil

import "strings"

var icsFolds = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "")

// UnfoldICS rejoins folded iCalendar lines before charset detection (RFC 5545 §3.1).
func UnfoldICS(s string) string {
	return icsFolds.Replace(s)
}
