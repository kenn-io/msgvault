package clioutput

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
