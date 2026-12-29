package clioutput

import "go.kenn.io/kit/textcut"

// StringValue renders an absent string as an empty cell.
func StringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// StringOrDash displays a dash for a missing or empty value.
func StringOrDash(value *string) string {
	if value == nil || *value == "" {
		return "-"
	}
	return *value
}

// Truncate shortens a table cell to a byte limit without splitting a UTF-8 character.
func Truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return textcut.PrefixBytes(s, maxLen-3) + "..."
}

// Plural selects the singular form for one and the plural form otherwise.
func Plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
