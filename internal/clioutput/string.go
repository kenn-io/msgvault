package clioutput

// StringValue renders an absent string as an empty cell.
func StringValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
