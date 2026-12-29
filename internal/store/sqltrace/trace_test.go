package sqltrace

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

// TestFormatArgsShape_RedactsValues ensures the shape formatter
// emits type and length only, never raw values, even for long
// strings that could carry sensitive content.
func TestFormatArgsShape_RedactsValues(t *testing.T) {
	assert := assert.New(t)
	long := strings.Repeat("x", 200)
	got := formatArgsShape([]any{long, "secret-token", []byte("hello world"), nil, int64(42)})
	assert.NotContains(got, "x", "shape leaked raw string")
	assert.NotContains(got, "secret-token", "shape leaked raw string")
	assert.NotContains(got, "hello world", "shape leaked raw bytes")
	assert.NotContains(got, "42", "shape leaked raw numeric")
	for _, want := range []string{
		"string(len=200)",
		"string(len=12)",
		"bytes(len=11)",
		"nil",
		"int64",
	} {
		assert.Contains(got, want, "shape missing %q", want)
	}
}

func TestNormalizeStmt_CollapsesWhitespace(t *testing.T) {
	in := "SELECT\n  *\nFROM\n\tt WHERE id = ?"
	got := normalizeStmt(in, 0)
	want := "SELECT * FROM t WHERE id = ?"
	assert.Equal(t, want, got)
}

func TestNormalizeStmt_TruncatesLong(t *testing.T) {
	// Long uniform input gets a head + " ... " + tail split.
	// The truncation budget includes the separator, so the
	// final string is exactly maxChars long.
	in := strings.Repeat("a", 500)
	got := normalizeStmt(in, 100)
	const sep = " ... "
	assert.Contains(t, got, sep, "missing separator")
	assert.Len(t, got, 100, "bad length")
}

// TestNormalizeStmt_KeepsWhereClause is the guard for the bug
// that motivated head+tail truncation: a long SELECT whose only
// distinguishing feature is the WHERE clause must remain
// distinguishable in the logs.
func TestNormalizeStmt_KeepsWhereClause(t *testing.T) {
	in := "SELECT m.id, m.source_id, s.source_type, s.identifier, " +
		"m.source_message_id, COALESCE(m.subject, ''), m.sent_at, " +
		"m.archived_at, (CASE WHEN mr.message_id IS NOT NULL THEN 1 " +
		"ELSE 0 END) AS has_raw, (SELECT COUNT(*) FROM message_labels " +
		"ml WHERE ml.message_id = m.id) AS label_count, " +
		"COALESCE(m.is_from_me, 0) AS is_from_me " +
		"FROM messages m JOIN sources s ON s.id = m.source_id " +
		"WHERE m.rfc822_message_id = ? AND m.deleted_at IS NULL"
	got := normalizeStmt(in, 300)
	assert.Contains(t, got, "WHERE m.rfc822_message_id",
		"WHERE clause missing from truncated stmt")
}

// TestNormalizeStmt_TinyBudgetFallsBackToHead protects the
// edge case where the budget is too small for a meaningful
// head+tail split.
func TestNormalizeStmt_TinyBudgetFallsBackToHead(t *testing.T) {
	in := strings.Repeat("a", 50)
	got := normalizeStmt(in, 8)
	assert.True(t, strings.HasSuffix(got, "..."),
		"expected trailing ellipsis on tiny budget; got %q", got)
	assert.NotContains(t, got, " ... ",
		"did not expect head+tail split on tiny budget")
}

// TestNormalizeStmt_UTF8Safe ensures truncation respects rune
// boundaries — multi-byte characters in SQL literals or comments
// must not be split, which would emit invalid UTF-8 to logs.
func TestNormalizeStmt_UTF8Safe(t *testing.T) {
	// Each "café — 漢" is 13 bytes / 7 runes; repeat to exceed
	// any reasonable budget.
	in := strings.Repeat("café — 漢 ", 30)
	got := normalizeStmt(in, 50)
	assert.True(t, utf8.ValidString(got), "normalizeStmt returned invalid UTF-8: %q", got)
	// Tiny-budget head-only path.
	got2 := normalizeStmt(in, 8)
	assert.True(t, utf8.ValidString(got2),
		"tiny-budget normalizeStmt returned invalid UTF-8: %q", got2)
}
