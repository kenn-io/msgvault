package logtest

import (
	"bytes"
	"testing"
)

// PlannerRecords selects diagnostics from SQLite planner maintenance.
func PlannerRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, record := range Decode(t, buf) {
		message, _ := record["msg"].(string)
		if message == "SQLite planner statistics maintenance interrupted" ||
			message == "SQLite planner statistics maintenance failed" {
			records = append(records, record)
		}
	}
	return records
}
