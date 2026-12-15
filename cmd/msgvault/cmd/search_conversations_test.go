package cmd

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func conversationTestHits() []query.ConversationHit {
	return []query.ConversationHit{
		{
			MessageSummary: query.MessageSummary{
				ID:           9001,
				SentAt:       time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC),
				Subject:      "Budget " + strings.Repeat("review ", 20),
				Snippet:      "stored snippet",
				MatchSnippet: "Revised estimate " + strings.Repeat("details ", 30),
			},
			MatchedCount: 4242,
			Participants: []string{"Alice " + strings.Repeat("Longname", 6), "Sam", "bob@example.com"},
		},
		{
			MessageSummary: query.MessageSummary{
				ID:      5,
				Subject: "Lunch",
				Snippet: "Tomorrow at noon",
			},
			MatchedCount: 31337,
			Participants: []string{"Carol"},
		},
	}
}

func TestConversationSearchTableFixedColumnsAtEveryWidth(t *testing.T) {
	hits := conversationTestHits()
	for _, width := range []int{0, 80, 40, 20} {
		t.Run(strconv.Itoa(width), func(t *testing.T) {
			assert := assert.New(t)
			var out bytes.Buffer
			require.NotPanics(t, func() {
				require.NoError(t, writeConversationSearchTableWidth(&out, hits, width))
			})
			lines := strings.Split(out.String(), "\n")
			require.GreaterOrEqual(t, len(lines), 6)
			assert.Equal([]string{"ID", "DATE", "WITH", "SUBJECT", "MATCHES", "SNIPPET"}, strings.Fields(lines[0]))
			for _, line := range lines[:4] {
				assert.True(utf8.ValidString(line))
			}
			// ID, DATE and MATCHES are never clipped, however narrow the terminal.
			assertTableColumn(t, lines[0], "ID", lines[2], "9001")
			assertTableColumn(t, lines[0], "DATE", lines[2], "2026-11-12")
			assertTableColumn(t, lines[0], "MATCHES", lines[2], "4242")
			assertTableColumn(t, lines[0], "ID", lines[3], "5")
			assertTableColumn(t, lines[0], "DATE", lines[3], "undated")
			assertTableColumn(t, lines[0], "MATCHES", lines[3], "31337")
			assert.NotContains(out.String(), "0001-01-01")
			assert.True(strings.HasSuffix(out.String(), "\nShowing 2 conversations\n"), "%q", out.String())
			if width == 80 {
				for _, line := range lines[:4] {
					assert.LessOrEqual(uniseg.StringWidth(line), width, "%q", line)
				}
			}
		})
	}
}

func TestConversationSearchTableWidthZeroKeepsCellsComplete(t *testing.T) {
	hits := conversationTestHits()
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, hits, 0))
	text := out.String()
	assert.Contains(t, text, hits[0].Participants[0]+", Sam, bob@example.com")
	assert.Contains(t, text, strings.TrimSpace(hits[0].Subject))
	// The excerpt is shown without --snippet and wins over the stored snippet.
	assert.Contains(t, text, "Revised estimate")
	assert.NotContains(t, text, "stored snippet")
	// With no excerpt the stored snippet is the fallback.
	assert.Contains(t, text, "Tomorrow at noon")
}

func TestConversationSearchTableNeverPanicsWhenNarrow(t *testing.T) {
	hits := conversationTestHits()
	hits[0].Participants = []string{"界👩‍💻" + strings.Repeat("界", 30), "1️⃣1️⃣1️⃣1️⃣"}
	for width := 1; width <= 12; width++ {
		var out bytes.Buffer
		require.NotPanics(t, func() {
			require.NoError(t, writeConversationSearchTableWidth(&out, hits, width))
		}, "width %d", width)
		assert.True(t, utf8.ValidString(out.String()), "width %d", width)
	}
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, hits, 80))
	for _, line := range strings.Split(out.String(), "\n")[:4] {
		assert.LessOrEqual(t, uniseg.StringWidth(line), 80, "%q", line)
	}
}

func TestConversationSearchTableStripsTerminalControls(t *testing.T) {
	hits := []query.ConversationHit{{
		MessageSummary: query.MessageSummary{
			ID:           1,
			Subject:      "\x1b[31mRed\x1b[0m\nsubject",
			MatchSnippet: "line one\n\x1b]0;title\x07line two",
		},
		MatchedCount: 1,
		Participants: []string{"\x1b[1mAlice\x1b[0m", " ", "Bob\tSmith"},
	}}
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, hits, 0))
	assert.NotContains(t, out.String(), "\x1b")
	assert.NotContains(t, out.String(), "\x07")
	assert.Contains(t, out.String(), "Alice, Bob Smith")
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Contains(t, lines[2], "Red subject")
}

func TestConversationSearchTableEmptyParticipants(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, []query.ConversationHit{
		{MessageSummary: query.MessageSummary{ID: 7, Subject: "Hello"}, MatchedCount: 1},
	}, 0))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Equal(t, []string{"7", "undated", "-", "Hello", "1"}, strings.Fields(lines[2]))
}

func TestConversationSearchTableNoHits(t *testing.T) {
	for _, hits := range [][]query.ConversationHit{nil, {}} {
		var out bytes.Buffer
		require.NoError(t, writeConversationSearchTableWidth(&out, hits, 80))
		assert.Equal(t, "No conversations found.\n", out.String())
	}
}

func TestConversationSearchTableFooterAgreesWithCount(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, conversationTestHits()[:1], 0))
	assert.True(t, strings.HasSuffix(out.String(), "\n\nShowing 1 conversation\n"), "%q", out.String())
}

func TestConversationSubjectTextFallsBackToTitleThenSnippet(t *testing.T) {
	for _, tt := range []struct {
		name string
		hit  query.MessageSummary
		want string
	}{
		{"subject wins", query.MessageSummary{Subject: " Plan\n A ", ConversationTitle: "Group", Snippet: "Body"}, "Plan A"},
		{"title when no subject", query.MessageSummary{Subject: "  ", ConversationTitle: "Group chat", Snippet: "Body"}, "Group chat"},
		{"snippet when neither", query.MessageSummary{Snippet: "Body\ttext"}, "Body text"},
		{"all empty", query.MessageSummary{}, ""},
		{"controls stripped", query.MessageSummary{Subject: "\x1b[31mHi\x1b[0m"}, "Hi"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, conversationSubjectText(query.ConversationHit{MessageSummary: tt.hit}))
		})
	}
}

func TestConversationSearchTablePropagatesEveryWriteError(t *testing.T) {
	// Header, rule, one row and the footer are four writes; none may be swallowed.
	for writes := range 4 {
		err := writeConversationSearchTableWidth(&searchTableFailAfterWriter{remaining: writes}, conversationTestHits()[:1], 80)
		require.ErrorIs(t, err, io.ErrClosedPipe, "writes %d", writes)
	}
	err := writeConversationSearchTableWidth(&searchTableFailAfterWriter{remaining: 0}, nil, 80)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}
