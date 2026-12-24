package cmd

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func conversationTestHits() []query.ConversationHit {
	return []query.ConversationHit{
		{
			ID:           9001,
			SentAt:       time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
			Subject:      "Budget " + strings.Repeat("review ", 20),
			Snippet:      "stored snippet",
			MatchSnippet: "Revised estimate " + strings.Repeat("details ", 30),
			NewestAt:     time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC),
			MessageCount: 4242,
			Participants: []string{"Alice " + strings.Repeat("Longname", 6), "Sam", "bob@example.com"},
		},
		{
			ID:           5,
			Snippet:      "Tomorrow at noon",
			MessageCount: 31337,
			Participants: []string{"Carol"},
		},
	}
}

func TestConversationSearchTable(t *testing.T) {
	hits := conversationTestHits()
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, hits[:1], 80))
	assert.NotContains(t, out.String(), "STATE")
	assert.True(t, strings.HasSuffix(out.String(), "\n\nShowing 1 conversation\n"), "%q", out.String())

	hits[0].Labels = []string{"SENT"}
	hits[1].Labels = []string{"TRASH", "DRAFT"}
	hits[1].ConversationTitle = "Lunch"
	out.Reset()
	require.NoError(t, writeConversationSearchTableWidth(&out, hits, 80))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 6)
	assert.Equal(t, []string{"ID", "DATE", "WITH", "SUBJECT", "MESSAGES", "STATE", "SNIPPET"}, strings.Fields(lines[0]))
	assertTableColumn(t, lines[0], "ID", lines[2], "9001")
	assertTableColumn(t, lines[0], "DATE", lines[2], "2026-11-12")
	assertTableColumn(t, lines[0], "MESSAGES", lines[2], "4242")
	assertTableColumn(t, lines[0], "STATE", lines[2], "SENT")
	assertTableColumn(t, lines[0], "DATE", lines[3], "unknown")
	assertTableColumn(t, lines[0], "SUBJECT", lines[3], "Lunch")
	assertTableColumn(t, lines[0], "MESSAGES", lines[3], "31337")
	assertTableColumn(t, lines[0], "STATE", lines[3], "DRAFT,TRASH")
	assert.True(t, strings.HasSuffix(out.String(), "\n\nShowing 2 conversations\n"), "%q", out.String())
}

func TestConversationSearchTableShowsATypicalAddress(t *testing.T) {
	hit := conversationTestHits()[0]
	hit.Participants = []string{"alexandra@example.io"}
	var out bytes.Buffer
	require.NoError(t, writeConversationSearchTableWidth(&out, []query.ConversationHit{hit}, 80))
	lines := strings.Split(out.String(), "\n")
	require.GreaterOrEqual(t, len(lines), 3)
	assert.Contains(t, lines[2], "alexandra@example.io")
	assert.LessOrEqual(t, ansi.StringWidth(lines[2]), 80, "%q", lines[2])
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
	// Without a title or excerpt, both cells fall back to the stored snippet.
	assert.Equal(t, 2, strings.Count(text, "Tomorrow at noon"))
}

func TestConversationSearchTableStripsTerminalControls(t *testing.T) {
	hits := []query.ConversationHit{{
		ID:           1,
		Subject:      "\x1b[31mRed\x1b[0m\nsubject",
		MatchSnippet: "line one\n\x1b]0;title\x07line two",
		MessageCount: 1,
		Participants: []string{"\x1b[1mAlice\x1b[0m", "Bob\tSmith"},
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

func TestConversationSearchTableNoHits(t *testing.T) {
	for _, hits := range [][]query.ConversationHit{nil, {}} {
		var out bytes.Buffer
		require.NoError(t, writeConversationSearchTableWidth(&out, hits, 80))
		assert.Equal(t, "No conversations found.\n", out.String())
		require.ErrorIs(t, writeConversationSearchTableWidth(&searchTableFailAfterWriter{}, hits, 80), io.ErrClosedPipe)
	}
}
