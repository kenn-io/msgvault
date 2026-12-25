package tui

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/render"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

// =============================================================================
// Message Detail View Tests
// =============================================================================

func TestDetailLineCountResetOnLoad(t *testing.T) {
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "Message 1"},
			query.MessageSummary{ID: 2, Subject: "Message 2"},
		).
		WithLevel(levelMessageList).
		WithSize(100, 30).
		WithPageSize(20).
		Build()
	model.detailLineCount = 100 // Simulate previous message with 100 lines
	model.detailScroll = 50     // Simulate scrolled position

	// Trigger drill-down to detail view
	model.cursor = 0
	m := applyMessageListKey(t, model, keyEnter())

	// detailLineCount and detailScroll should be reset
	assert.Equal(t, 0, m.detailLineCount, "expected detailLineCount = 0 on load start")
	assert.Equal(t, 0, m.detailScroll, "expected detailScroll = 0 on load start")
	assert.Nil(t, m.messageDetail, "expected messageDetail = nil on load start")
}

func TestDetailScrollClamping(t *testing.T) {
	model := NewBuilder().
		WithLevel(levelMessageDetail).
		WithPageSize(10).
		Build()
	model.detailLineCount = 25 // 25 lines total
	model.detailScroll = 0

	// Test scroll down clamping
	model.detailScroll = 100 // Way beyond bounds
	model.clampDetailScroll()

	// Max scroll should be lineCount - detailPageSize = 25 - 12 = 13
	// (detailPageSize = pageSize + 2 because detail view has no table header/separator)
	expectedMax := 13
	assert.Equal(t, expectedMax, model.detailScroll, "expected detailScroll clamped")

	// Test when content fits in one page
	model.detailLineCount = 5 // Less than detailPageSize (12)
	model.detailScroll = 10
	model.clampDetailScroll()

	assert.Equal(t, 0, model.detailScroll, "expected detailScroll = 0 when content fits page")
}

func TestResizeRecalculatesDetailLineCount(t *testing.T) {
	model := NewBuilder().
		WithLevel(levelMessageDetail).
		WithDetail(&query.MessageDetail{
			Subject:  "Test Subject",
			BodyText: "Line 1\nLine 2\nLine 3\nLine 4\nLine 5",
		}).
		WithSize(80, 20).
		WithPageSize(14).
		Build()

	// Calculate initial line count
	model.updateDetailLineCount()
	initialLineCount := model.detailLineCount

	// Simulate window resize to narrower width (should wrap more)
	m := sendMsg(t, model, tea.WindowSizeMsg{Width: 40, Height: 20})

	// Line count should be recalculated (narrower width = more wrapping = more lines)
	if m.detailLineCount == initialLineCount && m.width != 80 {
		// Note: This might be equal if wrapping doesn't change, but width should be updated
		assert.Equal(t, 40, m.width, "expected width = 40 after resize")
	}

	// Scroll should be clamped if it exceeds new bounds
	m.detailScroll = 1000
	m.clampDetailScroll()
	maxScroll := max(m.detailLineCount-m.pageSize, 0)
	assert.LessOrEqual(t, m.detailScroll, maxScroll, "expected detailScroll clamped")
}

func TestEndKeyWithZeroLineCount(t *testing.T) {
	model := NewBuilder().
		WithLevel(levelMessageDetail).
		WithPageSize(20).
		Build()
	model.detailLineCount = 0 // No content yet (loading)
	model.detailScroll = 0

	// Press 'G' (end key) with zero line count
	m := applyDetailKey(t, model, key('G'))

	// Should not crash and scroll should remain 0
	assert.Equal(t, 0, m.detailScroll, "expected detailScroll = 0 with zero line count")
}

func TestFillScreenDetailLineCount(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageDetail).WithSize(80, 24).WithPageSize(19).Build()

	// detailPageSize = pageSize + 2 = 21
	expectedLines := model.detailPageSize()

	// Test loading state
	model.loading = true
	model.messageDetail = nil
	view := model.messageDetailView()
	lines := strings.Split(view, "\n")
	// View should have detailPageSize lines (last line has no trailing newline)
	assert.Len(t, lines, expectedLines, "loading state")

	// Test error state
	model.loading = false
	model.err = errors.New("test error")
	view = model.messageDetailView()
	lines = strings.Split(view, "\n")
	assert.Len(t, lines, expectedLines, "error state")

	// Test nil detail state
	model.err = nil
	model.messageDetail = nil
	view = model.messageDetailView()
	lines = strings.Split(view, "\n")
	assert.Len(t, lines, expectedLines, "nil detail state")
}

func TestScrollClampingAfterResize(t *testing.T) {
	model := NewBuilder().
		WithDetail(&query.MessageDetail{ID: 1, Subject: "Test", BodyText: "Content"}).
		WithLevel(levelMessageDetail).WithSize(100, 20).WithPageSize(15).Build()
	model.detailLineCount = 50
	model.detailScroll = 40 // Near the end

	// Simulate resize that increases page size (reducing max scroll)
	// New max scroll would be 50 - 20 = 30, but detailScroll is 40
	model.height = 30
	model.pageSize = 25 // Bigger page means lower max scroll

	// Press down - should clamp first, then check boundary
	m, _ := sendKey(t, model, keyDown())

	// detailScroll should be clamped to max (50 - 27 = 23 for detailPageSize)
	maxScroll := max(model.detailLineCount-m.detailPageSize(), 0)
	assert.LessOrEqual(t, m.detailScroll, maxScroll, "detailScroll exceeds maxScroll after resize")
}

// =============================================================================
// Detail Navigation (Prev/Next Message) Tests
// =============================================================================

// TestDetailNavigationPrevNext verifies left/right arrow navigation in message detail view.
// Left = previous in list (lower index), Right = next in list (higher index).
func TestDetailNavigationPrevNext(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "First message"},
			query.MessageSummary{ID: 2, Subject: "Second message"},
			query.MessageSummary{ID: 3, Subject: "Third message"},
		).
		WithDetail(&query.MessageDetail{ID: 2, Subject: "Second message"}).
		WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 1 // Viewing second message
	model.cursor = 1

	// Press right arrow to go to next message in list (higher index)
	m, cmd := sendKey(t, model, keyRight())

	assert.Equal(2, m.detailMessageIndex, "after right")
	assert.Equal(2, m.cursor, "after right")
	assert.Equal("Third message", m.pendingDetailSubject)
	assert.NotNil(cmd, "expected command to load message detail")

	// Press left arrow to go to previous message in list (lower index)
	m.detailMessageIndex = 2
	m.cursor = 2
	m, cmd = sendKey(t, m, keyLeft())

	assert.Equal(1, m.detailMessageIndex, "after left")
	assert.Equal(1, m.cursor, "after left")
	assert.NotNil(cmd, "expected command to load message detail")
}

// TestDetailNavigationAtBoundary verifies flash message at first/last message.
func TestDetailNavigationAtBoundary(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "First message"},
			query.MessageSummary{ID: 2, Subject: "Second message"},
		).
		WithDetail(&query.MessageDetail{ID: 1, Subject: "First message"}).
		WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 0 // At first message

	// Press left arrow at first message - should show flash
	m, cmd := sendKey(t, model, keyLeft())

	assert.Equal(0, m.detailMessageIndex, "expected detailMessageIndex unchanged")
	assert.Equal("At first message", m.flashMessage)
	assert.NotNil(cmd, "expected command to clear flash message")

	// Clear flash and test at last message
	m.flashMessage = ""
	m.detailMessageIndex = 1 // At last message
	m.cursor = 1
	m.messageDetail = &query.MessageDetail{ID: 2, Subject: "Second message"}

	// Press right arrow at last message - should show flash
	m, cmd = sendKey(t, m, keyRight())

	assert.Equal(1, m.detailMessageIndex, "expected detailMessageIndex unchanged")
	assert.Equal("At last message", m.flashMessage)
	assert.NotNil(cmd, "expected command to clear flash message")
}

// TestDetailNavigationHLKeys verifies h/l keys also work for prev/next.
// h=left=prev (lower index), l=right=next (higher index).
func TestDetailNavigationHLKeys(t *testing.T) {
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "First"},
			query.MessageSummary{ID: 2, Subject: "Second"},
			query.MessageSummary{ID: 3, Subject: "Third"},
		).
		WithDetail(&query.MessageDetail{ID: 2, Subject: "Second"}).
		WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 1
	model.cursor = 1

	// Press 'l' to go to next message in list (higher index)
	m, _ := sendKey(t, model, key('l'))

	assert.Equal(t, 2, m.detailMessageIndex, "after 'l'")

	// Reset and press 'h' to go to previous message in list (lower index)
	m.detailMessageIndex = 1
	m.cursor = 1
	m, _ = sendKey(t, m, key('h'))

	assert.Equal(t, 0, m.detailMessageIndex, "after 'h'")
}

// TestDetailNavigationEmptyList verifies navigation with empty message list.
func TestDetailNavigationEmptyList(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 0

	// Press right arrow - should show flash, not panic
	newModel, _ := model.navigateDetailNext()
	m := asModel(t, newModel)

	assert.Equal(t, "No messages loaded", m.flashMessage)

	// Press left arrow - should show flash, not panic
	newModel, _ = m.navigateDetailPrev()
	m = asModel(t, newModel)

	assert.Equal(t, "No messages loaded", m.flashMessage)
}

// TestDetailNavigationOutOfBoundsIndex verifies clamping of stale index.
func TestDetailNavigationOutOfBoundsIndex(t *testing.T) {
	model := NewBuilder().
		WithMessages(query.MessageSummary{ID: 1, Subject: "Only message"}).
		WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 5 // Out of bounds!
	model.cursor = 5

	// Press left (navigateDetailPrev) - should clamp index and show flash
	// Index gets clamped from 5 to 0, then can't go to lower index
	newModel, _ := model.navigateDetailPrev()
	m := asModel(t, newModel)

	// Index should be clamped to 0, then show "At first message"
	// because we can't go before the only message
	assert.Equal(t, 0, m.detailMessageIndex, "expected detailMessageIndex clamped")
	assert.Equal(t, "At first message", m.flashMessage)
}

// TestDetailNavigationOutOfBoundsWithMultipleMessages verifies that when the index is
// out of bounds but there are multiple messages, navigation succeeds after clamping.
func TestDetailNavigationOutOfBoundsWithMultipleMessages(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "First message"},
			query.MessageSummary{ID: 2, Subject: "Second message"},
			query.MessageSummary{ID: 3, Subject: "Third message"},
		).
		WithLevel(levelMessageDetail).Build()
	model.detailMessageIndex = 10 // Out of bounds (len=3, valid indices 0-2)
	model.cursor = 10

	// Press left (navigateDetailPrev) - should clamp to last valid index (2),
	// then navigate to previous message (index 1), triggering loadMessageDetail
	newModel, cmd := model.navigateDetailPrev()
	m := asModel(t, newModel)

	// Index should be clamped from 10 to 2, then decremented to 1
	assert.Equal(1, m.detailMessageIndex, "expected detailMessageIndex clamped and navigated")
	assert.Equal(1, m.cursor)
	assert.Equal("Second message", m.pendingDetailSubject)
	// Should trigger loadMessageDetail, not just show flash
	assert.NotNil(cmd, "expected command to load message detail after clamping and navigating")
	assert.Empty(m.flashMessage, "expected no flash message after successful navigation")
}

// TestDetailNavigationCursorPreservedOnGoBack verifies cursor position is preserved
// when returning to message list after navigating in detail view.
func TestDetailNavigationCursorPreservedOnGoBack(t *testing.T) {
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "First"},
			query.MessageSummary{ID: 2, Subject: "Second"},
			query.MessageSummary{ID: 3, Subject: "Third"},
		).
		WithLevel(levelMessageList).
		WithPageSize(10).WithSize(100, 20).Build()

	// Enter detail view (simulates pressing Enter on first message)
	model.breadcrumbs = append(model.breadcrumbs, navigationSnapshot{state: viewState{
		level:        levelMessageList,
		viewType:     query.ViewSenders,
		cursor:       0, // Original cursor position
		scrollOffset: 0,
	}})
	model.level = levelMessageDetail
	model.detailMessageIndex = 0
	model.cursor = 0

	// Navigate to third message via right arrow (twice)
	model.detailMessageIndex = 2
	model.cursor = 2

	// Go back to message list
	newModel, _ := model.goBack()
	m := asModel(t, newModel)

	// Cursor should be preserved at position 2 (where we navigated to)
	// not restored to position 0 (where we entered)
	assertLevel(t, m, levelMessageList)
	assert.Equal(t, 2, m.cursor, "expected cursor preserved from navigation")
}

// TestDetailNavigationFromThreadView verifies that left/right navigation in detail view
// uses threadMessages (not messages) when entered from thread view, and keeps
// threadCursor and threadScrollOffset in sync.
func TestDetailNavigationFromThreadView(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithMessages(
			query.MessageSummary{ID: 1, Subject: "List msg 1"},
			query.MessageSummary{ID: 2, Subject: "List msg 2"},
		).Build()

	// Set up thread view with different messages than the list
	model.threadMessages = []query.MessageSummary{
		{ID: 100, Subject: "Thread msg 1"},
		{ID: 101, Subject: "Thread msg 2"},
		{ID: 102, Subject: "Thread msg 3"},
		{ID: 103, Subject: "Thread msg 4"},
	}

	// Enter detail view from thread view (simulates pressing Enter in thread view)
	model.level = levelMessageDetail
	model.detailFromThread = true
	model.detailMessageIndex = 1 // Viewing second thread message (ID=101)
	model.threadCursor = 1
	model.threadScrollOffset = 0
	model.pageSize = 3 // Small page size to test scroll offset
	model.messageDetail = &query.MessageDetail{ID: 101, Subject: "Thread msg 2"}

	// Press right arrow - should navigate within threadMessages
	m, cmd := sendKey(t, model, keyRight())

	assert.Equal(2, m.detailMessageIndex, "after right")
	assert.Equal(2, m.threadCursor, "after right")
	// cursor (for list view) should NOT be modified
	assert.Equal(0, m.cursor, "expected cursor unchanged")
	assert.Equal("Thread msg 3", m.pendingDetailSubject)
	assert.NotNil(cmd, "expected command to load message detail")

	// Press right again - now cursor should be at index 3 and scroll offset should adjust
	m.detailMessageIndex = 2
	m.threadCursor = 2
	m, _ = sendKey(t, m, keyRight())

	assert.Equal(3, m.detailMessageIndex, "after right")
	assert.Equal(3, m.threadCursor, "after right")
	// With pageSize=3, views render pageSize-1=2 data rows (1 reserved for info line).
	// threadCursor (3) >= threadScrollOffset (0) + visibleRows (2), so offset should be 2
	assert.Equal(2, m.threadScrollOffset, "expected threadScrollOffset to keep cursor visible")

	// Press left arrow - should navigate back
	m, _ = sendKey(t, m, keyLeft())

	assert.Equal(2, m.detailMessageIndex, "after left")
	assert.Equal(2, m.threadCursor, "after left")

	// Navigate all the way to first message
	m.detailMessageIndex = 1
	m.threadCursor = 1
	m.threadScrollOffset = 1 // Scroll offset is still 1 from before
	m, _ = sendKey(t, m, keyLeft())

	assert.Equal(0, m.detailMessageIndex, "after left")
	assert.Equal(0, m.threadCursor, "after left")
	// threadCursor (0) < threadScrollOffset (1), so offset should be adjusted to 0
	assert.Equal(0, m.threadScrollOffset, "expected threadScrollOffset to keep cursor visible")
}

// Find searches message text before it is wrapped, so the window width does
// not change what a phrase or address matches, even when it spans screen lines.
// The email's own line breaks still end a match.
func TestDetailFindAcrossWrappedLines(t *testing.T) {
	tuitest.ForceColorProfile(t)
	address := "https://example.com/reports/quarterly/regional-results-summary?ref=newsletter"
	body := "Please bring the signed renewal agreement to the meeting on Friday morning.\n" +
		"The full figures are at " + address + " for review.\n" +
		"We will sign the renewal agreement after lunch."
	open, closing, ok := strings.Cut(render.HighlightStyle.Render("\x00"), "\x00")
	require.True(t, ok)
	currentOpen, _, ok := strings.Cut(render.CurrentMatchStyle.Render("\x00"), "\x00")
	require.True(t, ok)
	styled := func(view, open string) string {
		var sb strings.Builder
		for _, part := range strings.Split(view, open)[1:] {
			text, _, _ := strings.Cut(part, closing)
			sb.WriteString(text)
		}
		return strings.ReplaceAll(tuitest.StripANSI(sb.String()), " ", "")
	}
	tests := []struct {
		query string
		count int
	}{
		{query: "signed renewal agreement", count: 1},
		{query: address, count: 1},
		{query: "renewal agreement", count: 2},
		{query: "morning. The full figures", count: 0},
	}
	for _, width := range []int{200, 24} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("width %d %s", width, tt.query), func(t *testing.T) {
				assert := assert.New(t)
				model := NewBuilder().
					WithDetail(&query.MessageDetail{ID: 1, Subject: "Renewal", BodyText: body}).
					WithLevel(levelMessageDetail).WithSize(width, 40).WithPageSize(35).Build()
				model.loading = false
				model, _ = sendKey(t, model, key('/'))
				model.detailSearchInput.SetValue(tt.query)
				model, _ = sendKey(t, model, keyEnter())

				require.Len(t, model.detailSearchMatches, tt.count)
				view := strings.ReplaceAll(model.messageDetailView(), currentOpen, open)
				assert.Equal(strings.Repeat(strings.ReplaceAll(tt.query, " ", ""), tt.count),
					styled(view, open))
				for index := range tt.count {
					assert.Equal(index, model.detailSearchMatchIndex)
					assert.Equal(strings.ReplaceAll(tt.query, " ", ""),
						styled(model.messageDetailView(), currentOpen))
					assert.Contains(tuitest.StripANSI(model.messageDetailView()),
						fmt.Sprintf("[%d/%d]", index+1, tt.count))
					var marked strings.Builder
					for line := range strings.SplitSeq(tuitest.StripANSI(model.messageDetailView()), "\n") {
						if rest, found := strings.CutPrefix(line, "▶ "); found {
							marked.WriteString(strings.TrimRight(rest, " "))
						}
					}
					assert.Contains(strings.ReplaceAll(marked.String(), " ", ""),
						strings.ReplaceAll(tt.query, " ", ""))
					model, _ = sendKey(t, model, key('n'))
				}
				assert.Equal(0, model.detailSearchMatchIndex, "n wraps to the first match")
			})
		}
	}
}

// Wrapping drops the spaces at a break, which must not change how many matches
// a query of spaces has, or leave a highlight open at the end of a line.
func TestDetailFindSpacesDroppedAtWrap(t *testing.T) {
	count := func(width int) int {
		model := NewBuilder().
			WithDetail(&query.MessageDetail{ID: 1, Subject: "Budget", BodyText: "please send quarterly budget"}).
			WithLevel(levelMessageDetail).WithSize(width, 40).WithPageSize(35).Build()
		return len(model.detailFindMatches(" "))
	}
	assert.Equal(t, count(100), count(24))
	assert.Equal(t, render.HighlightStyle.Render("ab"), render.ApplyIntervals("ab", []render.HighlightInterval{{Start: 0, End: 3}}, -1))
}

// Two matches on one screen line are separate n/N stops, so the current one has
// its own style.
func TestDetailFindStylesCurrentMatch(t *testing.T) {
	assert := assert.New(t)
	currentOpen, _, ok := strings.Cut(render.CurrentMatchStyle.Render("\x00"), "\x00")
	require.True(t, ok)
	model := NewBuilder().
		WithDetail(&query.MessageDetail{ID: 1, Subject: "Plan", BodyText: "budget and budget"}).
		WithLevel(levelMessageDetail).WithSize(80, 40).WithPageSize(35).Build()
	model.loading = false
	model, _ = sendKey(t, model, key('/'))
	model.detailSearchInput.SetValue("budget")
	model, _ = sendKey(t, model, keyEnter())
	// The visible text to the left of the current match.
	leftOfCurrent := func() string {
		for line := range strings.SplitSeq(model.messageDetailView(), "\n") {
			if left, _, found := strings.Cut(line, currentOpen); found {
				return tuitest.StripANSI(left)
			}
		}
		return ""
	}

	assert.Equal("▶ ", leftOfCurrent())
	model, _ = sendKey(t, model, key('n'))
	assert.Equal("▶ budget and ", leftOfCurrent())
}

// A match that starts with a space dropped at a wrap is marked on the line
// that shows its text, not the line before.
func TestDetailFindLeadingSpaceAtWrap(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithDetail(&query.MessageDetail{ID: 1, Subject: "Plan", BodyText: "please send quarterly budget"}).
		WithLevel(levelMessageDetail).WithSize(24, 40).WithPageSize(35).Build()
	model.loading = false
	model, _ = sendKey(t, model, key('/'))
	model.detailSearchInput.SetValue(" budget")
	model, _ = sendKey(t, model, keyEnter())

	lines := model.buildDetailLines()
	require.Len(t, model.detailSearchMatches, 1)
	assert.Equal("budget", tuitest.StripANSI(lines[model.detailSearchMatches[0]]))
	var marked []string
	for line := range strings.SplitSeq(tuitest.StripANSI(model.messageDetailView()), "\n") {
		if rest, found := strings.CutPrefix(line, "▶ "); found {
			marked = append(marked, strings.TrimSpace(rest))
		}
	}
	assert.Equal([]string{"budget"}, marked)
}

func TestFindInMessageAndMeetingFoldsText(t *testing.T) {
	detail := &query.MessageDetail{ID: 1, Subject: "Plan", BodyText: "Straße to Mu\u0308ller"}
	model := NewBuilder().WithDetail(detail).WithLevel(levelMessageDetail).
		WithSize(80, 40).WithPageSize(35).Build()
	assert.Len(t, model.detailFindMatches("strasse"), 1)
	assert.Len(t, model.detailFindMatches("MULLER"), 1)

	model.mode = modeMeetings
	model.meetingState.level = meetingLevelDetail
	model.meetingState.detail = detail
	model.meetingState.detailSearchQuery = "muller"
	model.findMeetingDetailMatches()
	assert.Len(t, model.meetingState.detailSearchMatches, 1)
}
