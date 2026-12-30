package tui

import (
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/render"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestMeetingListViewShowsMeetingColumns(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
	).WithSize(120, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{
		{
			ID:          10,
			SourceID:    2,
			Subject:     "Product review",
			FromName:    "Test Organizer",
			SentAt:      time.Date(2026, 7, 13, 16, 0, 0, 0, time.UTC),
			MessageType: meetingMessageType,
		},
	}

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(view, "[Meetings]")
	assert.Contains(view, "Date")
	assert.Contains(view, "Title")
	assert.Contains(view, "Organizer")
	assert.Contains(view, "Source")
	assert.Contains(view, "Product review")
	assert.Contains(view, "Test Organizer")
	assert.Contains(view, "Granola")
	assert.NotContains(view, "del")
}

func TestMeetingListViewUsesPlaceholderForUnknownSource(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{{
		ID: 10, Subject: "Unknown source result", SentAt: time.Now(),
	}}

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "—")
}

func TestMeetingViewLabelsNotionSource(t *testing.T) {
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 8, SourceType: meetingSourceNotion, Identifier: "notion-notes"},
	).WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{{
		ID: 11, SourceID: 8, Subject: "Notion meeting", SentAt: time.Now(),
	}}

	view := tuitest.StripANSI(model.renderView())
	assert.Contains(t, view, "Notion")
	assert.Equal(t, "Notion", model.meetingSourceLabel(8))
}

func TestMeetingEmptyStateGuidesSourceSetup(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "No meeting sources configured")
	assert.Contains(t, view, "provider")
	assert.Contains(t, view, "import")
}

func TestMeetingListViewShowsImportedSourceDisplayName(t *testing.T) {
	model := NewBuilder().WithAccounts(
		query.AccountInfo{
			ID:          5,
			SourceType:  meetingSourceImported,
			Identifier:  "local-meetings",
			DisplayName: "Imported Interviews",
		},
	).WithSize(120, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{{
		ID:          10,
		SourceID:    5,
		Subject:     "Synthetic interview",
		SentAt:      time.Date(2026, 7, 23, 18, 0, 0, 0, time.UTC),
		MessageType: meetingMessageType,
	}}

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "Imported ...")
}

func TestMeetingListViewShowsSearchInput(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.meetingState.messages = []query.MessageSummary{{ID: 1, Subject: "Planning"}}
	model.meetingState.searchActive = true
	model.meetingState.searchInput.SetValue("roadmap")

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "[Transcript]")
	assert.Contains(t, view, "roadmap")
}

func TestMeetingSearchInputRemainsVisibleWithNoResults(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.searchActive = true
	model.meetingState.searchInput.SetValue("missing phrase")

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "[Transcript]")
	assert.Contains(t, view, "missing phrase")
}

func TestMeetingDetailViewShowsTranscript(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 2, SourceType: meetingSourceGranola, Identifier: "work-notes"},
	).WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = &query.MessageDetail{
		ID:       10,
		SourceID: 2,
		Subject:  "Product review",
		SentAt:   time.Date(2026, 7, 13, 16, 0, 0, 0, time.UTC),
		From:     []query.Address{{Name: "Test Organizer", Email: "organizer@example.com"}},
		To:       []query.Address{{Name: "Test Attendee", Email: "attendee@example.com"}},
		BodyText: "A searchable transcript sentence.",
	}

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(view, "Title: Product review")
	assert.Contains(view, "When:")
	assert.Contains(view, "Organizer: Test Organizer")
	assert.Contains(view, "Attendees: Test Attendee")
	assert.Contains(view, "Source: Granola")
	assert.Contains(view, "Transcript / Notes")
	assert.Contains(view, "A searchable transcript sentence.")
}

func TestMeetingDetailViewRendersSummaryMarkdown(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = &query.MessageDetail{
		ID:       10,
		Subject:  "Planning",
		BodyText: "### Decisions\r\n\r\n- Keep **one archive**\r\n- Preserve line breaks",
	}
	model.markdownCache = render.NewMarkdownCache(true, true)

	lines := tuitest.PlainMarkdownLines(model.meetingDetailLines())
	joined := strings.Join(lines, "\n")

	assert.Contains(lines, "### Decisions")
	assert.Contains(lines, "• Keep one archive")
	assert.Contains(lines, "• Preserve line breaks")
	assert.NotContains(joined, "**")
}

func TestMeetingHelpOnlyShowsReadOnlyActions(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithSize(100, 60).Build()
	model.mode = modeMeetings

	help := tuitest.StripANSI(model.renderHelpModal())

	assert.Contains(help, "Search titles, people, transcripts, and notes")
	assert.Contains(help, "Select meeting source")
	assert.Contains(help, "Cycle Email/Texts/Meetings/People")
	assert.NotContains(help, "Stage for deletion")
	assert.NotContains(help, "Toggle selection")
}

func TestMeetingListFitsNarrowTerminal(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithSize(32, 16).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{{
		ID: 1, Subject: "A very long planning meeting title 日本語", FromName: "Long Organizer Name", SentAt: time.Now(),
	}}

	view := model.renderView()

	for line := range strings.SplitSeq(view, "\n") {
		assert.LessOrEqual(lipgloss.Width(line), 32, "line exceeds terminal width: %q", tuitest.StripANSI(line))
	}
}

func TestMeetingViewLabelsMuesliSource(t *testing.T) {
	model := NewBuilder().WithAccounts(
		query.AccountInfo{ID: 9, SourceType: "muesli", Identifier: "mac"},
	).WithSize(100, 24).Build()
	model.mode = modeMeetings
	model.loading = false
	model.meetingState.messages = []query.MessageSummary{{
		ID: 12, SourceID: 9, Subject: "Muesli meeting", SentAt: time.Now(),
	}}

	view := tuitest.StripANSI(model.renderView())
	assert.Contains(t, view, "Muesli")
	assert.Equal(t, "Muesli", model.meetingSourceLabel(9))
}
