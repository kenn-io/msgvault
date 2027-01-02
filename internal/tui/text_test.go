package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func newTextTimelineDetailModel(t *testing.T) (Model, *[]int64) {
	t.Helper()
	requested := &[]int64{}
	engine := &querytest.MockEngine{}
	engine.GetMessageFunc = func(_ context.Context, id int64) (*query.MessageDetail, error) {
		*requested = append(*requested, id)
		return &query.MessageDetail{
			ID:             id,
			ConversationID: 701,
			Subject:        "Full detail",
			MessageType:    sourceTypeWhatsApp,
			SentAt:         time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC),
			BodyText:       "distinct full body needle",
		}, nil
	}
	model := New(engine, Options{TextEngine: meetingModeTextEngine{}})
	model.width = 100
	model.height = 24
	model.pageSize = 10
	model.loading = false
	model.mode = modeTexts
	model.presentationGeneration = 9
	model.textRequestID = 3
	model.textState.level = textLevelTimeline
	model.textState.selectedConvID = 701
	model.textState.messages = []query.MessageSummary{
		{ID: 40, ConversationID: 701, Snippet: "older preview", MessageType: sourceTypeWhatsApp},
		{ID: 41, ConversationID: 701, Snippet: "another preview", MessageType: sourceTypeWhatsApp},
		{ID: 42, ConversationID: 701, Snippet: "short preview", MessageType: sourceTypeWhatsApp},
		{ID: 43, ConversationID: 701, Snippet: "newer preview", MessageType: sourceTypeWhatsApp},
	}
	model.textState.cursor = 2
	model.textState.scrollOffset = 1
	return model, requested
}

func TestTextTimelineOpensMessageDetail(t *testing.T) {
	assert := assert.New(t)
	model, requested := newTextTimelineDetailModel(t)

	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(t, cmd)
	model = sendMsg(t, model, cmd())
	assert.Equal([]int64{42}, *requested)
	assert.NotEqual(textLevelTimeline, model.textState.level)
	view := tuitest.StripANSI(model.renderTextView())
	assert.Contains(view, "distinct full body needle")
	assert.NotContains(view, "short preview")

	model, _ = sendKey(t, model, key('/'))
	assert.True(model.detailSearchActive)
	model.detailSearchInput.SetValue("full body")
	model, _ = sendKey(t, model, keyEnter())
	assert.Equal("full body", model.detailSearchQuery)
	assert.NotEmpty(model.detailSearchMatches)

	model, _ = sendKey(t, model, keyEsc())
	assert.Empty(model.detailSearchQuery, "first Esc clears detail search")
	model, cmd = sendKey(t, model, keyEsc())
	assert.Nil(cmd)
	assert.Equal(textLevelTimeline, model.textState.level)
	assert.Equal(2, model.textState.cursor)
	assert.Equal(1, model.textState.scrollOffset)
	assert.Equal(int64(42), model.textState.messages[model.textState.cursor].ID)
}

func TestTextDetailRejectsStaleIdentity(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Model)
	}{
		{name: "mode", mutate: func(model *Model) { model.mode = modeEmail }},
		{name: "conversation", mutate: func(model *Model) { model.textState.selectedConvID = 999 }},
		{name: "request", mutate: func(model *Model) { model.textRequestID++ }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			model, _ := newTextTimelineDetailModel(t)
			model, cmd := sendKey(t, model, keyEnter())
			require.NotNil(t, cmd)
			loaded := cmd()
			tc.mutate(&model)
			model = sendMsg(t, model, loaded)
			assert.Nil(t, model.messageDetail)
		})
	}
}

type timelineSearchTextEngine struct {
	meetingModeTextEngine
}

func (timelineSearchTextEngine) ListConversationMessages(
	_ context.Context, conversationID int64, filter query.TextFilter,
) ([]query.MessageSummary, error) {
	if conversationID != 701 || filter.SearchQuery != "hiddenneedle" {
		return nil, nil
	}
	return []query.MessageSummary{{
		ID:             42,
		ConversationID: 701,
		Snippet:        "short preview",
		MessageType:    sourceTypeWhatsApp,
	}}, nil
}

func TestTextTimelineSearchUsesConversationFullTextResults(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = timelineSearchTextEngine{}

	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("hiddenneedle")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	require.Len(model.textState.messages, 1)
	assert.Equal(int64(42), model.textState.messages[0].ID)
	assert.Equal("short preview", model.textState.messages[0].Snippet)
	assert.Empty(model.textState.messages[0].BodyText)
}

type replySearchTextEngine struct {
	meetingModeTextEngine

	hit query.MessageSummary
}

func (e replySearchTextEngine) ListConversationMessages(
	context.Context, int64, query.TextFilter,
) ([]query.MessageSummary, error) {
	return []query.MessageSummary{e.hit}, nil
}

func TestTextTimelineSearchQuotesTheAnsweredMessageItFilteredOut(t *testing.T) {
	require := require.New(t)
	question := int64(1)
	hit := query.MessageSummary{ID: 2, FromName: "Bo", Snippet: "yes", ReplyToMessageID: &question}
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = replySearchTextEngine{hit: hit}
	model.textState.messages = []query.MessageSummary{{ID: question, FromName: "Ann", Snippet: "Dinner on Friday?"}, hit}

	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("yes")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	require.Len(model.textState.messages, 1)
	assert.Contains(t, tuitest.StripANSI(model.textTimelineView()), "↳ replying to Ann: Dinner on Friday?")
}

func TestTextTimelineClearedSearchRejectsDelayedResponse(t *testing.T) {
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = timelineSearchTextEngine{}
	var events []string
	model.reportAction = func(_ context.Context, event, _, _ string) error { events = append(events, event); return nil }
	original := model.textState.messages
	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("hiddenneedle")
	model, pending := sendKey(t, model, keyEnter())
	model, _ = sendKey(t, model, keyEsc())
	updated, report := model.Update(pending())
	if report != nil {
		_ = tuitest.RunBatch(t, report)
	}
	assert.Empty(t, events)
	assert.Equal(t, original, asModel(t, updated).textState.messages)
}

type globalSearchRefineTextEngine struct {
	meetingModeTextEngine

	searches          []string
	conversationLoads int
}

func (e *globalSearchRefineTextEngine) TextSearch(
	_ context.Context, searchQuery string, _ *int64, _, _ int,
) ([]query.MessageSummary, error) {
	e.searches = append(e.searches, searchQuery)
	return []query.MessageSummary{{ID: 77, Subject: "Refined global result"}}, nil
}

func (e *globalSearchRefineTextEngine) ListConversationMessages(
	context.Context, int64, query.TextFilter,
) ([]query.MessageSummary, error) {
	e.conversationLoads++
	return []query.MessageSummary{{ID: 88, Subject: "Wrong conversation result"}}, nil
}

func TestGlobalTextSearchRefinementStaysGlobal(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	engine := &globalSearchRefineTextEngine{}
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = engine
	model.textState.globalSearchTimeline = true
	model.textState.selectedConvID = 701 // stale conversation identity must not select the backend
	model.textState.breadcrumbs = []textNavSnapshot{{level: textLevelConversations}}

	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("refined")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	assert.Equal([]string{"refined"}, engine.searches)
	assert.Zero(engine.conversationLoads)
	require.Len(model.textState.messages, 1)
	assert.Equal(int64(77), model.textState.messages[0].ID)
	assert.True(model.textState.globalSearchTimeline)
	assert.Len(model.textState.breadcrumbs, 1, "refinement must preserve the original search breadcrumb")
}

// reverseTimelineTextEngine holds two hits in separate conversations and, like
// the real engines, returns nothing for a conversation that does not exist.
type reverseTimelineTextEngine struct {
	meetingModeTextEngine
}

func (reverseTimelineTextEngine) TextSearch(
	context.Context, string, *int64, int, int,
) ([]query.MessageSummary, error) {
	return []query.MessageSummary{
		{ID: 2, ConversationID: 702, FromName: "Ben", Snippet: "Itinerary newer"},
		{ID: 1, ConversationID: 701, FromName: "Ana", Snippet: "Itinerary older"},
	}, nil
}

func (reverseTimelineTextEngine) ListConversationMessages(
	_ context.Context, conversationID int64, filter query.TextFilter,
) ([]query.MessageSummary, error) {
	if conversationID != 701 {
		return nil, nil
	}
	if filter.SortDirection == query.SortAsc {
		return []query.MessageSummary{{ID: 1}, {ID: 3}}, nil
	}
	return []query.MessageSummary{{ID: 3}, {ID: 1}}, nil
}

func textMessageIDs(model Model) []int64 {
	ids := make([]int64, 0, len(model.textState.messages))
	for _, message := range model.textState.messages {
		ids = append(ids, message.ID)
	}
	return ids
}

// runTextSearch submits an inline search and applies its result.
func runTextSearch(t *testing.T, model Model, text string) Model {
	t.Helper()
	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue(text)
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(t, cmd)
	return sendMsg(t, model, cmd())
}

func TestGlobalTextSearchReverseKeepsHits(t *testing.T) {
	assert := assert.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = reverseTimelineTextEngine{}
	model.textState = textState{level: textLevelConversations}

	model = runTextSearch(t, model, "Itinerary")
	assert.Equal([]int64{2, 1}, textMessageIDs(model))
	model.textState.cursor = 1

	model, cmd := sendKey(t, model, key('r'))
	require.Nil(t, cmd, "reversing global hits must not start a reload")
	assert.Equal([]int64{1, 2}, textMessageIDs(model))
	assert.True(model.textState.globalSearchTimeline)
	assert.False(model.loading)
	assert.Zero(model.textState.cursor)
	view := tuitest.StripANSI(model.renderTextView())
	assert.Contains(view, "Itinerary older")
	assert.Contains(view, "Itinerary newer")
	assert.Contains(model.textBreadcrumb(), "oldest first")

	model = runTextSearch(t, model, "Itinerary")
	assert.Equal([]int64{1, 2}, textMessageIDs(model), "a new search keeps the chosen order")

	model, cmd = sendKey(t, model, key('r'))
	require.Nil(t, cmd, "reversing global hits must not start a reload")
	assert.Equal([]int64{2, 1}, textMessageIDs(model))
	assert.True(model.textState.globalSearchTimeline)
}

func TestConversationTimelineReverseReloadsConversation(t *testing.T) {
	assert := assert.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = reverseTimelineTextEngine{}

	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(t, cmd)
	model = sendMsg(t, model, cmd())
	assert.Equal([]int64{1, 3}, textMessageIDs(model))
	assert.False(model.textState.globalSearchTimeline)

	model, cmd = sendKey(t, model, key('r'))
	require.NotNil(t, cmd)
	model = sendMsg(t, model, cmd())
	assert.Equal([]int64{3, 1}, textMessageIDs(model))
}

type globalSearchTitleTextEngine struct {
	meetingModeTextEngine
}

func (globalSearchTitleTextEngine) TextSearch(
	context.Context, string, *int64, int, int,
) ([]query.MessageSummary, error) {
	sentAt := time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC)
	return []query.MessageSummary{
		{ID: 1, FromName: "Ana", ConversationTitle: "Garden club", Snippet: "Budget vote 0", SentAt: sentAt},
		{ID: 2, FromName: "Ben", ConversationTitle: "School council", Snippet: "Budget vote 1", SentAt: sentAt},
		{ID: 3, FromName: "Cy", Snippet: "Budget vote 2", SentAt: sentAt},
		{ID: 4, FromName: "Dee", ConversationTitle: strings.Repeat("Long title ", 20), Snippet: "Budget vote 3", SentAt: sentAt},
		{ID: 5, FromName: strings.Repeat("Eve ", 20), ConversationTitle: "Garden club", Snippet: "Budget vote 4", SentAt: sentAt},
	}, nil
}

func lineContaining(t *testing.T, view, needle string) string {
	t.Helper()
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	require.Failf(t, "line not found", "no line contains %q", needle)
	return ""
}

func TestGlobalTextSearchShowsConversationTitles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.textEngine = globalSearchTitleTextEngine{}
	model.textState.level = textLevelConversations
	model.textState.messages = nil
	model.textState.cursor = 0
	model.textState.scrollOffset = 0
	model.pageSize = 20

	model, _ = sendKey(t, model, key('/'))
	model.searchInput.SetValue("Budget")
	model, cmd := sendKey(t, model, keyEnter())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	require.True(model.textState.globalSearchTimeline)
	require.Len(model.textState.messages, 5)

	view := tuitest.StripANSI(model.renderTextView())
	assert.Contains(lineContaining(t, view, "Ana"), "Ana · Garden club")
	assert.Contains(lineContaining(t, view, "Ben"), "Ben · School council")
	assert.Contains(view, "Budget vote 0")
	assert.Contains(view, "Budget vote 1")

	untitled := lineContaining(t, view, "Cy")
	assert.NotContains(untitled, "·")
	assert.Contains(untitled, "Cy  ")
	assert.Contains(untitled, "2026-08-20 12:30")

	long := lineContaining(t, view, "Dee")
	assert.Contains(long, "Dee · Long title")
	assert.Contains(long, "...")
	assert.Contains(long, "2026-08-20 12:30", "long titles must not hide the timestamp")
	assert.LessOrEqual(lipgloss.Width(long), model.width)

	longSender := lineContaining(t, view, "Eve Eve")
	assert.Contains(longSender, "... · Garden club", "a long sender must not hide the conversation title")
	assert.Contains(longSender, "2026-08-20 12:30")
	assert.LessOrEqual(lipgloss.Width(longSender), model.width)
}

func TestConversationTimelineSenderLineOmitsConversationTitle(t *testing.T) {
	assert := assert.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.textState.conversations = []query.ConversationRow{{ConversationID: 701, Title: "Garden\u202e club"}}
	model.textState.messages = []query.MessageSummary{{
		ID: 42, ConversationID: 701, FromName: "Ana", ConversationTitle: "Garden club",
		Snippet: "Budget vote 0", SentAt: time.Date(2026, 8, 20, 12, 30, 0, 0, time.UTC),
	}}
	model.textState.cursor = 0
	model.textState.scrollOffset = 0

	view := tuitest.StripANSI(model.renderTextView())
	sender := lineContaining(t, view, "Ana")
	assert.NotContains(sender, "Garden club")
	assert.Contains(sender, "2026-08-20 12:30")
	assert.Equal(1, strings.Count(view, "Garden club"), "only the conversation heading names the group")
}

func TestConversationTimelineMarksAttachments(t *testing.T) {
	assert := assert.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.pageSize = 20
	long := strings.Repeat("a", 100) + ".jpg"
	model.textState.messages = []query.MessageSummary{
		{ID: 42, FromName: "Ana", HasAttachments: true, AttachmentCount: 1, AttachmentNames: []string{"voice.amr"}},
		{ID: 43, FromName: "Ben", HasAttachments: true, Snippet: "Look at this", AttachmentCount: 3, AttachmentNames: []string{long, long, long}},
		{ID: 44, FromName: "Cam", Snippet: "See you"},
	}
	model.textState.cursor = 0
	model.textState.scrollOffset = 0

	view := tuitest.StripANSI(model.renderTextView())
	lines := strings.Split(view, "\n")
	i := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "Look at this") })
	require.Positive(t, i, "missing caption in:\n%s", view)
	assert.Contains(lines[i-1], "📎 aaa", "one attachment row above the caption")
	assert.Contains(lines[i-1], "...")
	right := func(line string) int { return lipgloss.Width(strings.TrimRight(line, " ")) }
	assert.Equal(right(lines[i-2]), right(lines[i-1]), "a cut line ends under the timestamp")
	assert.Contains(view, "📎 voice.amr")
	assert.Equal(2, strings.Count(view, "📎"))
	assert.NotContains(view, "(no text)")
}

type pagedConversationTextEngine struct {
	meetingModeTextEngine

	ids      []int64 // Newest first
	err      error
	nextPage func() // Runs once, before the next request past the first page
}

func newPagedConversationTextEngine(total int) *pagedConversationTextEngine {
	e := &pagedConversationTextEngine{ids: make([]int64, total)}
	for i := range e.ids {
		e.ids[i] = int64(i + 1)
	}
	return e
}

func (e *pagedConversationTextEngine) ListConversations(
	_ context.Context, filter query.TextFilter,
) ([]query.ConversationRow, error) {
	if e.err != nil {
		return nil, e.err
	}
	if filter.Pagination.Offset > 0 && e.nextPage != nil {
		e.nextPage()
		e.nextPage = nil
	}
	ids := slices.Clone(e.ids)
	if filter.SortDirection == query.SortAsc {
		slices.Reverse(ids)
	}
	var rows []query.ConversationRow
	end := min(len(ids), filter.Pagination.Offset+filter.Pagination.Limit)
	for i := filter.Pagination.Offset; i < end; i++ {
		rows = append(rows, query.ConversationRow{ConversationID: ids[i]})
	}
	return rows, nil
}

const testConversationPageSize = 24

func newPagedConversationModel(t *testing.T, engine *pagedConversationTextEngine) Model {
	t.Helper()
	model := New(&querytest.MockEngine{}, Options{TextEngine: engine})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model.textState.filter.Pagination.Limit = testConversationPageSize
	model = sendMsg(t, model, model.loadTextConversations()())
	require.Len(t, model.textState.conversations, testConversationPageSize)
	return model
}

func conversationIDs(rows []query.ConversationRow) []int64 {
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ConversationID
	}
	return ids
}

func TestTextConversationsLoadMoreAtEndOfList(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	total := 2*testConversationPageSize + 21
	model := newPagedConversationModel(t, newPagedConversationTextEngine(total))

	end := tea.KeyPressMsg{Code: tea.KeyEnd}
	for _, want := range []int{2 * testConversationPageSize, total} {
		var cmd, again tea.Cmd
		model, cmd = sendKey(t, model, end)
		require.NotNil(cmd)
		model, again = sendKey(t, model, end)
		assert.Nil(again, "one page loads at a time")
		model = sendMsg(t, model, cmd())
		require.Len(model.textState.conversations, want)
		assert.Equal(int64(want), model.textState.conversations[want-1].ConversationID)
	}
	model, cmd := sendKey(t, model, end)
	assert.Nil(cmd, "the last page is short, so nothing follows")

	model, _ = sendKey(t, model, keyEnter())
	model, cmd = sendKey(t, model, keyEsc())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	assert.Len(model.textState.conversations, total)
	assert.Equal(total-1, model.textState.cursor, "back returns to the opened row")
}

func TestTextConversationsLoadMoreAfterReorder(t *testing.T) {
	require := require.New(t)
	engine := newPagedConversationTextEngine(testConversationPageSize + 21)
	model := newPagedConversationModel(t, engine)

	// A chat on the second page gets a new message and moves to the top.
	last := len(engine.ids) - 1
	engine.ids = append([]int64{engine.ids[last]}, engine.ids[:last]...)
	model, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyEnd})
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	assert.Equal(t, engine.ids, conversationIDs(model.textState.conversations))
}

func TestTextConversationsLoadMoreKeepsHighlightedChat(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	engine := newPagedConversationTextEngine(testConversationPageSize + 21)
	model := newPagedConversationModel(t, engine)
	model, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyEnd})
	require.NotNil(cmd)
	row := model.textState.cursor
	highlighted := model.textState.conversations[row].ConversationID
	screenRow := row - model.textState.scrollOffset

	// The highlighted chat receives a message and moves to the top.
	engine.ids = append([]int64{highlighted},
		slices.DeleteFunc(engine.ids, func(id int64) bool { return id == highlighted })...)
	model = sendMsg(t, model, cmd())

	assert.Equal(highlighted, model.textState.conversations[model.textState.cursor].ConversationID)
	assert.Equal(max(model.textState.cursor-screenRow, 0), model.textState.scrollOffset)
}

func TestTextConversationsLoadMoreAfterReorderBetweenPages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	engine := newPagedConversationTextEngine(testConversationPageSize + 21)
	model := newPagedConversationModel(t, engine)

	// A chat on the second page moves to the top after the first page is read.
	engine.nextPage = func() {
		last := len(engine.ids) - 1
		engine.ids = append([]int64{engine.ids[last]}, engine.ids[:last]...)
	}
	end := tea.KeyPressMsg{Code: tea.KeyEnd}
	model, cmd := sendKey(t, model, end)
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	assert.Len(model.textState.conversations, testConversationPageSize+20, "no chat is listed twice")

	model, cmd = sendKey(t, model, end)
	require.NotNil(cmd, "the missed chat can still be loaded")
	model = sendMsg(t, model, cmd())
	assert.Equal(engine.ids, conversationIDs(model.textState.conversations))
}

func TestTextConversationsLoadMoreAfterFailedReload(t *testing.T) {
	require := require.New(t)
	engine := newPagedConversationTextEngine(testConversationPageSize + 21)
	model := newPagedConversationModel(t, engine)

	engine.err = errors.New("synthetic list failure")
	model, cmd := sendKey(t, model, key('r'))
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	require.Equal(modalError, model.modal)
	model, _ = sendKey(t, model, keyEsc())
	require.Equal(modalNone, model.modal)

	engine.err = nil
	model, cmd = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyEnd})
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	want := slices.Clone(engine.ids)
	slices.Reverse(want)
	assert.Equal(t, want, conversationIDs(model.textState.conversations),
		"the list follows the new order with no rows from the old one")
}

func TestTextBackReloadsListLeftWhileReloading(t *testing.T) {
	require := require.New(t)
	engine := newPagedConversationTextEngine(21)
	model := New(&querytest.MockEngine{}, Options{TextEngine: engine})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model = sendMsg(t, model, model.loadTextConversations()())

	// Open a chat before the reversed list arrives, then go back.
	model, _ = sendKey(t, model, key('r'))
	model, _ = sendKey(t, model, keyEnter())
	model, cmd := sendKey(t, model, keyEsc())
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())

	want := slices.Clone(engine.ids)
	slices.Reverse(want)
	assert.Equal(t, want, conversationIDs(model.textState.conversations))
}

func TestTextConversationsReloadKeepsPlacePastFirstPage(t *testing.T) {
	require := require.New(t)
	total := testConversationPageSize + 21
	model := newPagedConversationModel(t, newPagedConversationTextEngine(total))
	end := tea.KeyPressMsg{Code: tea.KeyEnd}
	model, cmd := sendKey(t, model, end)
	require.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	model, _ = sendKey(t, model, end)
	require.Equal(total-1, model.textState.cursor)

	// Returning to Texts mode reloads the list.
	model = sendMsg(t, model, model.textPresentationLoadCmd()())

	assert.Equal(t, total-1, model.textState.cursor)
	assert.Len(t, model.textState.conversations, total)
}

type pagedTimelineTextEngine struct {
	meetingModeTextEngine

	messages []query.MessageSummary
}

func newPagedTimelineTextEngine(total int) *pagedTimelineTextEngine {
	base := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	msgs := make([]query.MessageSummary, total)
	for i := range total {
		msgs[i] = query.MessageSummary{
			ID:             int64(i + 1),
			ConversationID: 701,
			FromName:       "Alice",
			MessageType:    "sms",
			SentAt:         base.Add(time.Duration(i) * time.Minute),
			Snippet:        "msg",
		}
	}
	return &pagedTimelineTextEngine{messages: msgs}
}

func (e *pagedTimelineTextEngine) ListConversationMessages(
	_ context.Context, convID int64, filter query.TextFilter,
) ([]query.MessageSummary, error) {
	if convID != 701 {
		return nil, nil
	}
	ordered := slices.Clone(e.messages)
	if filter.SortDirection == query.SortDesc {
		slices.Reverse(ordered)
	}
	offset := filter.Pagination.Offset
	if offset >= len(ordered) {
		return nil, nil
	}
	limit := filter.Pagination.Limit
	if limit <= 0 {
		limit = textTimelineDefaultPageSize
	}
	end := min(offset+limit, len(ordered))
	return ordered[offset:end], nil
}

func TestTextTimelineLoadsMorePagesInBothDirections(t *testing.T) {
	req := require.New(t)
	assert := assert.New(t)

	// 11 messages with page size 5 mirrors the 1,001-message / 500-page boundary:
	// message 6 sits strictly past page 1 in both ASC and DESC orders.
	engine := newPagedTimelineTextEngine(11)
	model := New(&querytest.MockEngine{}, Options{TextEngine: engine})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model.textState.level = textLevelTimeline
	model.textState.selectedConvID = 701
	model.textState.filter.SortDirection = query.SortAsc
	model.textState.filter.Pagination.Limit = 5

	model = sendMsg(t, model, model.loadTextMessages()())
	req.Len(model.textState.messages, 5)
	assert.False(model.textState.messagesComplete)

	// ASC: End reaches message 5 and triggers page 2 (messages 1..10); Down reaches message 6.
	endKey := tea.KeyPressMsg{Code: tea.KeyEnd}
	model, cmd := sendKey(t, model, endKey)
	req.NotNil(cmd, "End at page boundary must load next timeline page")
	model = sendMsg(t, model, cmd())
	req.Len(model.textState.messages, 10)
	assert.Equal(int64(5), model.textState.messages[model.textState.cursor].ID)

	model, _ = sendKey(t, model, keyDown())
	assert.Equal(int64(6), model.textState.messages[model.textState.cursor].ID, "middle message must be reachable in ASC")

	// End again loads page 3 (message 11) and marks the timeline complete.
	model, cmd = sendKey(t, model, endKey)
	req.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	req.Len(model.textState.messages, 11)
	assert.True(model.textState.messagesComplete)

	model, cmd = sendKey(t, model, keyDown())
	assert.Nil(cmd, "no further load after timeline is complete")
	assert.Equal(int64(11), model.textState.messages[model.textState.cursor].ID)

	// DESC: reverse resets to page 1 (11..7); End loads page 2 (11..2); Down reaches middle message 6.
	model, cmd = sendKey(t, model, key('r'))
	req.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	req.Len(model.textState.messages, 5)
	assert.Equal(int64(11), model.textState.messages[0].ID)

	model, cmd = sendKey(t, model, endKey)
	req.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	req.Len(model.textState.messages, 10)
	assert.Equal(int64(7), model.textState.messages[model.textState.cursor].ID)

	model, _ = sendKey(t, model, keyDown())
	assert.Equal(int64(6), model.textState.messages[model.textState.cursor].ID, "middle message must be reachable in DESC")
}

func TestTextTimelineReloadKeepsPlacePastFirstPage(t *testing.T) {
	req := require.New(t)
	assert := assert.New(t)

	engine := newPagedTimelineTextEngine(11)
	model := New(&querytest.MockEngine{}, Options{TextEngine: engine})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model.textState.level = textLevelTimeline
	model.textState.selectedConvID = 701
	model.textState.filter.Pagination.Limit = 5

	model = sendMsg(t, model, model.loadTextMessages()())
	model, cmd := sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyEnd})
	req.NotNil(cmd)
	model = sendMsg(t, model, cmd())
	model, _ = sendKey(t, model, keyDown())
	req.Equal(5, model.textState.cursor)

	model = sendMsg(t, model, model.textPresentationLoadCmd()())
	assert.Equal(5, model.textState.cursor)
	assert.Len(model.textState.messages, 10)
}

func TestTextTimelineRendersDistinctSubject(t *testing.T) {
	assert := assert.New(t)
	model, _ := newTextTimelineDetailModel(t)
	model.height = 36
	model.pageSize = 30
	model.textState.cursor = 0
	model.textState.scrollOffset = 0
	model.textState.messages = []query.MessageSummary{
		{ID: 1, FromName: "Alice", Subject: "Confirmed", Snippet: "Friday rehearsal", MessageType: "imessage"},
		{ID: 2, FromName: "Alice", Subject: "Cancelled", Snippet: "Friday rehearsal", MessageType: "imessage"},
		{ID: 3, FromName: "Bob", Subject: "Friday rehearsal", Snippet: "Friday rehearsal", MessageType: "imessage"},
		{ID: 4, FromName: "Bob", Subject: "Reminder", Snippet: "Reminder: bring music", MessageType: "imessage"},
	}

	view := tuitest.StripANSI(model.textTimelineView())
	assert.Contains(view, "Subject: Confirmed")
	assert.Contains(view, "Subject: Cancelled")
	assert.Contains(view, "Friday rehearsal")
	assert.NotContains(view, "Subject: Friday rehearsal")
	assert.NotContains(view, "Subject: Reminder")
}

func TestTextConversationsShowsSourceDisplayName(t *testing.T) {
	assert := assert.New(t)
	model := New(&querytest.MockEngine{}, Options{TextEngine: meetingModeTextEngine{}})
	model.mode = modeTexts
	model.width, model.height, model.pageSize = 100, 24, 10
	model.loading = false
	model.textState.level = textLevelConversations
	model.textState.conversations = []query.ConversationRow{
		{ConversationID: 1, Title: "Signal Chat", SourceType: "Beeper Signal", MessageCount: 3},
		{ConversationID: 2, Title: "WhatsApp Chat", SourceType: "Beeper WhatsApp", MessageCount: 5},
	}

	view := tuitest.StripANSI(model.textConversationsView())
	assert.Contains(view, "Beeper Signal")
	assert.Contains(view, "Beeper WhatsApp")
}
