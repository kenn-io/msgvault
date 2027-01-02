package bodycontext

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqldialect"
)

func TestMarkedFragmentContext(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	startMarker := "__start__"
	endMarker := "__end__"
	ellipsisMarker := "__ellipsis__"
	marked := ellipsisMarker + strings.Repeat("quoted history ", 30) +
		startMarker + "needle" + endMarker + " answer" + ellipsisMarker

	snippets, truncated, err := markedFragmentContext(
		t.Context(), marked, startMarker, endMarker, ellipsisMarker,
	)
	require.NoError(err, "marked fragment context")
	require.Len(snippets, 1)
	assert.Contains(snippets[0], "needle")
	assert.LessOrEqual(len(snippets[0]), SnippetBytes)
	assert.True(utf8.ValidString(snippets[0]))
	assert.True(truncated, "native ellipses advertise omitted body text")
}

func TestMarkedFragmentContextHonorsCancellation(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _, err := markedFragmentContext(ctx, "body", "<s>", "</s>", "...")
	require.ErrorIs(t, err, context.Canceled)
}

func TestBodyContextGuardRejectsArtificialTokenBoundary(t *testing.T) {
	t.Parallel()
	body := strings.Repeat("x", messageBodyContextChunkCoreBytes+100)
	chunks := makeBodyContextChunks(1, body, 1)
	require.GreaterOrEqual(t, len(chunks), 2)

	second := chunks[1]
	state := bodyContextSourceState{chunked: true}
	assert.False(t, bodyContextSpanIsSafe(second, bodyContextSpan{
		start: 0,
		end:   10,
	}, state), "a token cut at the left guard cannot become a context match")
	assert.True(t, bodyContextSpanIsSafe(second, bodyContextSpan{
		start: second.coreStart - second.start,
		end:   second.coreStart - second.start + 10,
	}, state), "an interior match owned by the core is safe")
}

func TestValidBodyContextPrefixIsRuneSafe(t *testing.T) {
	t.Parallel()
	prefix, truncated, err := validBodyContextPrefix([]byte("abcéz"), 4)
	require.NoError(t, err)
	assert.Equal(t, "abc", prefix)
	assert.True(t, truncated)

	prefix, truncated, err = validBodyContextPrefix([]byte("abc👨‍👩‍👧"), 10)
	require.NoError(t, err)
	assert.Equal(t, "abc", prefix, "half an emoji must not be kept")
	assert.True(t, truncated)
}

func TestBodyContextByteSliceStartsOnWholeCharacter(t *testing.T) {
	t.Parallel()
	const family = "👨‍👩‍👧"
	snippet, truncated := bodyContextByteSlice(family+"tail", 4, 4+len(family))
	assert.Equal(t, family, snippet)
	assert.True(t, truncated)
}

func TestBodyContextSnippetsStayInSizeAfterHugeCharacter(t *testing.T) {
	t.Parallel()
	body := "e" + strings.Repeat("\u0301", 1000) + strings.Repeat("a", 100) + "match"
	start := strings.Index(body, "match")
	snippets, _ := bodyContextSnippets(body, []bodyContextSpan{{start: start, end: start + len("match")}})
	require.Len(t, snippets, 1)
	assert.Contains(t, snippets[0], "match")
	assert.LessOrEqual(t, len(snippets[0]), SnippetBytes)
}

func TestBodyContextSnippetsKeepTheWholeMatch(t *testing.T) {
	t.Parallel()
	// The window at the end of the body starts inside 界.
	body := strings.Repeat("a", 299) + "界" + strings.Repeat("b", 293) + " match"
	start := strings.Index(body, "match")
	snippets, truncated := bodyContextSnippets(body, []bodyContextSpan{{start: start, end: start + len("match")}})
	require.Len(t, snippets, 1)
	assert.True(t, strings.HasSuffix(snippets[0], " match"), "got %q", snippets[0])
	assert.True(t, truncated)
}

func TestBodyContextSnippetsCapsDistantMatches(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	var body strings.Builder
	spans := make([]bodyContextSpan, 0, MaxSnippets+1)
	for range MaxSnippets + 1 {
		start := body.Len()
		body.WriteString("needle")
		spans = append(spans, bodyContextSpan{start: start, end: body.Len()})
		body.WriteString(strings.Repeat(" padding", SnippetBytes))
	}

	snippets, truncated := bodyContextSnippets(body.String(), spans)
	require.Len(snippets, MaxSnippets)
	assert.True(truncated)
	for _, snippet := range snippets {
		assert.LessOrEqual(len(snippet), SnippetBytes)
		assert.True(utf8.ValidString(snippet))
	}
}

func TestBodyContextFragmentStartUsesOriginalOffsetsAfterAccentFolding(t *testing.T) {
	t.Parallel()
	// Repeated fragment appears in the left guard (before coreStart) and again
	// inside the chunk core. Because accented text shrinks when folded, folded
	// offsets are smaller than original chunk byte offsets; fragment alignment
	// must check core ownership using the original offsets.
	guard := strings.Repeat("é", 400) + " résumé " + strings.Repeat("é", 400)
	core := " résumé tail"
	body := strings.Repeat("a", messageBodyContextChunkCoreBytes-len(guard)) + guard + core
	chunks := makeBodyContextChunks(1, body, 1)
	require.GreaterOrEqual(t, len(chunks), 2)

	second := chunks[1]
	folded, offsets := sqldialect.FoldFTSText(second.body)
	plain := "resume"
	spans := []bodyContextSpan{{start: 0, end: len(plain)}}

	start := bodyContextFragmentStart(second, folded, offsets, plain, spans, bodyContextSourceState{chunked: true})
	require.GreaterOrEqual(t, start, 0)
	origStart := second.start + offsets[start]
	assert.GreaterOrEqual(t, origStart, second.coreStart, "must pick the occurrence inside the chunk core")
	assert.Less(t, origStart, second.coreEnd)
}
