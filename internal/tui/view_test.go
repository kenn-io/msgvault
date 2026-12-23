package tui

import (
	"context"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
)

// assertHighlight checks that applyHighlight produces the expected plain text
// (after stripping ANSI) and validates ANSI behavior based on wantANSI:
// - wantANSI=true: output must contain ANSI escapes and differ from input
// - wantANSI=false: output must be unchanged from input.
func assertHighlight(t *testing.T, text string, terms []string, wantANSI bool) {
	t.Helper()
	result := applyHighlight(text, terms)
	stripped := stripANSI(result)

	// Content integrity check
	assert.Equal(t, text, stripped, "text content mismatch")

	// ANSI/change check
	if wantANSI {
		assert.NotEqual(t, text, result, "expected highlighting (ANSI) but output was unchanged")
		assert.Contains(t, result, ansiStart, "expected output to contain ANSI start sequence")
	} else {
		assert.Equal(t, text, result, "expected unchanged output")
	}
}

func TestApplyHighlight(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		terms    []string
		wantANSI bool
	}{
		{"no terms", "hello world", nil, false},
		{"single match", "hello world", []string{"world"}, true},
		{"case insensitive", "Hello World", []string{"hello"}, true},
		{"multiple terms", "hello world foo", []string{"hello", "foo"}, true},
		{"overlapping matches", "abcdef", []string{"abcd", "cdef"}, true},
		{"adjacent matches", "aabb", []string{"aa", "bb"}, true},
		{"nested matches", "abcdef", []string{"abcdef", "cd"}, true},
		{"no match", "hello world", []string{"xyz"}, false},
		{"unicode text", "café résumé", []string{"café"}, true},
		{"unicode case folding", "Ünïcödé", []string{"ünïcödé"}, true},
		{"empty text", "", []string{"hello"}, false},
		{"empty term filtered", "hello", []string{""}, false},
		{"CJK characters", "hello 世界 world", []string{"世界"}, true},
		{"repeated matches", "ababab", []string{"ab"}, true},
	}

	forceColorProfile(t)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertHighlight(t, tt.text, tt.terms, tt.wantANSI)
		})
	}
}

func TestApplyHighlightPreservesExistingANSISequences(t *testing.T) {
	assert := assert.New(t)
	forceColorProfile(t)
	text := "\x1b[1mHeading\x1b[0m"

	escapeOnlyResult := applyHighlight(text, []string{"m"})
	assert.Equal(text, escapeOnlyResult)

	result := applyHighlight(text, []string{"heading"})

	assert.Equal("Heading", stripANSI(result))
	assert.Contains(result, "\x1b[1m")
	assert.Contains(result, "\x1b[0m")
	assert.NotEqual(text, result)
}

func TestExtractSearchTermsPipeOR(t *testing.T) {
	assert.Equal(t, []string{"alpha", "gamma"}, extractSearchTerms("alpha | gamma"))
}

func TestSemanticSearchPipeLiteralValidation(t *testing.T) {
	m := Model{searchMode: searchModeSemantic}
	assert.NoError(t, m.searchInputValidationError("alpha | gamma"))
	assert.ErrorContains(t, m.searchInputValidationError("from:alice trip is:unread"), "see label:")
}

func TestInlineSearchJoinedErrors(t *testing.T) {
	for _, tc := range []struct {
		width       int
		query, want string
	}{
		{400, "is:unread in:inbox", `see label:; to search for that text, quote "in:inbox"`},
		{80, "is:unread", "is:unread"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			m := NewBuilder().WithSize(tc.width, 30).Build()
			m.searchInput.SetValue(tc.query)
			err := search.Parse(tc.query).Err()
			require.Error(t, err)
			m.inlineSearchError = err.Error()
			line := stripANSI(m.inlineSearchLine("[Fast]", "[Fast]"))
			assert.NotContains(t, line, "\n")
			assert.Contains(t, line, tc.want)
			assert.Contains(t, line, "not supported, see label:")
		})
	}
}

func TestInlineSearchUnsupportedOperatorsAt80Columns(t *testing.T) {
	for _, operator := range []string{"is:unread", "in:inbox", "category:updates", "older:1y", "newer:1y", "size:10", "deliveredto:alice", "rfc822msgid:abc"} {
		for _, value := range []string{operator, operator + " from:alice@example.com subject:planning project notes"} {
			t.Run(value, func(t *testing.T) {
				m := NewBuilder().WithSize(80, 30).Build()
				m.searchInput.SetValue(value)
				err := search.Parse(value).Err()
				require.Error(t, err)
				m.inlineSearchError = err.Error()
				_, ending, found := strings.Cut(err.Error(), ": not supported")
				require.True(t, found)
				line := stripANSI(m.inlineSearchLine("[Fast]", "[Fast]"))
				assert.Contains(t, line, "not supported"+ending)
				assert.LessOrEqual(t, lipgloss.Width(line), 80)
			})
		}
	}
}

func TestMeetingSearchPipeOR(t *testing.T) {
	require := require.New(t)
	var captured *search.Query
	engine := &querytest.MockEngine{
		SearchFunc: func(_ context.Context, q *search.Query, _, _ int) ([]query.MessageSummary, error) {
			captured = q
			return nil, nil
		},
	}
	model := New(engine, Options{})
	loaded, ok := model.loadMeetingSearch("alpha | gamma", 0, false)().(meetingSearchLoadedMsg)
	require.True(ok)
	require.NoError(loaded.err)
	require.NotNil(captured)
	assert.True(t, captured.HasOR())
}
