package cmd

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func TestFormatShowingResults(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{
		{0, "Showing 0 results"},
		{1, "Showing 1 result"},
		{2, "Showing 2 results"},
		{100, "Showing 100 results"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatShowingResults(tt.n), "formatShowingResults(%d)", tt.n)
	}
}

func TestFormatSize(t *testing.T) {
	assert.Equal(t, "3.2G", formatSize(3435973837))
	assert.Equal(t, "2.0T", formatSize(2<<40))
	assert.Equal(t, "1.0M", formatSize(1<<20-1))
	assert.Equal(t, "1.0G", formatSize(1<<30-1))
	assert.Equal(t, "1.0T", formatSize(1<<40-1))
}

func TestParseCommonFlagsRejectsNonPositiveLimit(t *testing.T) {
	saved := aggLimit
	t.Cleanup(func() { aggLimit = saved })

	for _, n := range []int{0, -1, -100} {
		aggLimit = n
		_, err := parseCommonFlags(nil)
		require.Error(t, err, "limit %d should be rejected", n)
		assert.Contains(t, err.Error(), "limit must be a positive integer", "error text for %d", n)
	}
}

// JSON mode must emit valid empty JSON ([]) for zero results, never
// prose like "No senders found." — agents pipe --json output to jq.
func TestOutputAggregateJSON_EmptyEmitsEmptyArray(t *testing.T) {
	done := captureStdout(t)
	require.NoError(t, outputAggregateJSON(nil))
	out := done()

	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rows),
		"empty aggregate --json output must be valid JSON, got: %q", out)
	assert.Empty(t, rows)
}

func TestOutputAggregateTableSanitizesTerminalControls(t *testing.T) {
	done := captureStdout(t)
	outputAggregateTable([]query.AggregateRow{{
		Key:   "<a\x1b[2J@b.test>\nX\u009b",
		Count: 1,
	}}, "List ID")
	out := done()

	assert.NotContains(t, out, "\x1b[2J")
	assert.NotContains(t, out, "\u009b")
	assert.Contains(t, out, "<a@b.test> X")
}

func TestOutputAccountStats_JSONEmptyEmitsEmptyArray(t *testing.T) {
	savedJSON := listAccountsJSON
	listAccountsJSON = true
	defer func() { listAccountsJSON = savedJSON }()

	done := captureStdout(t)
	require.NoError(t, outputAccountStats(nil))
	out := done()

	var entries []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &entries),
		"empty list-accounts --json output must be valid JSON, got: %q", out)
	assert.Empty(t, entries)
}
