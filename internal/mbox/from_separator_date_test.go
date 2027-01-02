package mbox

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFromSeparatorDateStrict_ParsesKnownTZAbbrev(t *testing.T) {
	line := "From a@b Mon Jan 1 00:00:00 PST 2024"
	ts, ok := ParseFromSeparatorDateStrict(line)
	require.True(t, ok, "expected ok")
	require.Equal(t, "2024-01-01T08:00:00Z", ts.UTC().Format(time.RFC3339))
}

func TestParseFromSeparatorDateStrict_ParsesKnownTZAbbrevAfterYear(t *testing.T) {
	line := "From a@b Mon Jan 1 00:00:00 2024 PST"
	ts, ok := ParseFromSeparatorDateStrict(line)
	require.True(t, ok, "expected ok")
	require.Equal(t, "2024-01-01T08:00:00Z", ts.UTC().Format(time.RFC3339))
}

func TestParseFromSeparatorDateStrict_ParsesNumericOffset(t *testing.T) {
	line := "From a@b Mon Jan 1 00:00:00 -0700 2024"
	ts, ok := ParseFromSeparatorDateStrict(line)
	require.True(t, ok, "expected ok")
	require.Equal(t, "2024-01-01T07:00:00Z", ts.UTC().Format(time.RFC3339))
}

func TestParseFromSeparatorDateStrict_RejectsUnknownTZAbbrev(t *testing.T) {
	line := "From a@b Mon Jan 1 00:00:00 FOO 2024"
	_, ok := ParseFromSeparatorDateStrict(line)
	require.False(t, ok, "expected not ok")
	lineAfterYear := "From a@b Mon Jan 1 00:00:00 2024 FOO"
	_, ok = ParseFromSeparatorDateStrict(lineAfterYear)
	require.False(t, ok, "expected not ok")
	_, ok = ParseFromSeparatorDate(line)
	require.True(t, ok, "expected permissive ParseFromSeparatorDate to accept line for separator detection")
}

func TestParseFromSeparatorDate_QuotedLocalPartSender(t *testing.T) {
	for _, line := range []string{
		`From "rail desk"@example.org Mon Dec 21 09:00:00 2026`,
		`From "rail \"desk\" \\ team"@example.org Mon Dec 21 09:00:00 2026`,
		`From "rail desk"@example.org Mon Dec 21 09:00:00 2026 remote from mail.example.org`,
	} {
		ts, ok := ParseFromSeparatorDate(line)
		require.True(t, ok, line)
		assert.Equal(t, "2026-12-21T09:00:00Z", ts.UTC().Format(time.RFC3339), line)

		ts, ok = ParseFromSeparatorDateStrict(line)
		require.True(t, ok, line)
		assert.Equal(t, "2026-12-21T09:00:00Z", ts.UTC().Format(time.RFC3339), line)
	}
}

func TestParseFromSeparatorDate_RejectsQuotedProse(t *testing.T) {
	for _, line := range []string{
		`From "quoted text" Mon Dec 21 09:00:00 2026`,
		`From "rail desk@example.org Mon Dec 21 09:00:00 2026`,
		`From "rail desk"@ Mon Dec 21 09:00:00 2026`,
		`From "rail desk"example.org Mon Dec 21 09:00:00 2026`,
		`From "rail desk"@example.org on Monday we leave`,
		`From "Alice" on Monday, Dec 21 09:00:00 2026`,
	} {
		_, ok := ParseFromSeparatorDate(line)
		assert.False(t, ok, line)
	}
}
