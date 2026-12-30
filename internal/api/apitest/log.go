package apitest

import (
	"encoding/json/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// FindJSONLogLine returns the first JSON slog record whose msg matches.
func FindJSONLogLine(t *testing.T, out, msg string) map[string]any {
	t.Helper()
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		if rec["msg"] == msg {
			return rec
		}
	}
	require.FailNowf(t, "log line not found", "msg=%q out=%s", msg, out)
	return nil
}
