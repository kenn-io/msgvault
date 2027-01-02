package tui

import (
	"context"
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/query"
)

// textConversationsLoadedMsg is sent when text conversations are loaded.
type textConversationsLoadedMsg struct {
	conversations          []query.ConversationRow
	stats                  *query.TotalStats
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
	complete               bool // True when no conversations follow these
}

// textAggregateLoadedMsg is sent when text aggregate data is loaded.
type textAggregateLoadedMsg struct {
	rows                   []query.AggregateRow
	stats                  *query.TotalStats
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
}

// textMessagesLoadedMsg is sent when text conversation messages are loaded.
type textMessagesLoadedMsg struct {
	messages               []query.MessageSummary
	query                  string
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
	complete               bool // True when no messages follow these
}

type textMessageLoadedMsg struct {
	detail                 *query.MessageDetail
	err                    error
	requestID              uint64
	conversationID         int64
	messageID              int64
	presentationGeneration uint64
	retry                  tea.Cmd
}

// textSearchResultMsg is sent when text search results are loaded.
type textSearchResultMsg struct {
	messages               []query.MessageSummary
	query                  string
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
}

// textStatsLoadedMsg is sent when text stats are loaded.
type textStatsLoadedMsg struct {
	stats *query.TotalStats
	err   error
}

// loadTextConversations fetches text conversations matching the current filter.
func (m *Model) nextTextRequestID() uint64 {
	// A newer request drops the response of a load-more in flight.
	m.textState.conversationsLoadingMore = false
	m.textState.messagesLoadingMore = false
	m.textRequestID++
	return m.textRequestID
}

func (m *Model) loadTextConversations() tea.Cmd {
	return m.loadTextConversationPages(m.textState.cursor + 1)
}

func (m *Model) conversationPageSize() int {
	if limit := m.textState.filter.Pagination.Limit; limit > 0 {
		return limit
	}
	return messageListPageSize
}

// maybeLoadMoreTextConversations loads the next page when the cursor nears the
// end of the loaded conversations.
func (m *Model) maybeLoadMoreTextConversations() tea.Cmd {
	level := m.textState.level
	if level != textLevelConversations && level != textLevelDrillConversations {
		return nil
	}
	loaded := len(m.textState.conversations)
	if loaded == 0 || m.loading || m.textState.conversationsLoadingMore ||
		m.textState.conversationsComplete || m.textState.cursor < loaded-20 {
		return nil
	}
	// Chats reorder as messages arrive, so reread the list from the top
	// instead of appending a page to it.
	cmd := m.loadTextConversationPages(loaded + m.conversationPageSize())
	m.textState.conversationsLoadingMore = true
	return cmd
}

// loadTextConversationPages reads pages from the top until the list holds
// through conversations or runs out.
func (m *Model) loadTextConversationPages(through int) tea.Cmd {
	te := m.textEngine
	filter := m.textState.filter
	filter.SourceID = m.textState.sourceID
	filter.Pagination.Limit = m.conversationPageSize()
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			var convs []query.ConversationRow
			fetched := 0
			complete := false
			for !complete && len(convs) < through {
				pageFilter := filter
				pageFilter.Pagination.Offset = fetched
				page, err := te.ListConversations(ctx, pageFilter)
				if err != nil {
					return textConversationsLoadedMsg{
						retry: load,
						err:   err, requestID: requestID, presentationGeneration: presentationGeneration,
					}
				}
				fetched += len(page)
				convs = appendUniqueConversations(convs, page)
				complete = len(page) < filter.Pagination.Limit
			}
			// A repeat means chats moved between pages and one was missed,
			// so leave the list open for the next load-more to reread.
			complete = complete && len(convs) == fetched
			stats, _ := te.GetTextStats(ctx, query.TextStatsOptions{
				SourceID: filter.SourceID,
				Drill:    filter.Drill(),
			})
			return textConversationsLoadedMsg{
				conversations: convs, stats: stats, complete: complete,
				requestID: requestID, presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textConversationsLoadedMsg{
				retry:                  load,
				err:                    fmt.Errorf("text conversations panic: %v", r),
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// loadTextAggregate fetches text aggregate data for the current view type.
func (m *Model) loadTextAggregate() tea.Cmd {
	te := m.textEngine
	vt := m.textState.viewType
	filter := m.textState.filter
	filter.SourceID = m.textState.sourceID
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			opts := query.TextAggregateOptions{
				SourceID:      filter.SourceID,
				After:         filter.After,
				Before:        filter.Before,
				SortField:     filter.SortField,
				SortDirection: filter.SortDirection,
				Limit:         defaultAggregateLimit,
				Drill:         filter.Drill(),
			}
			rows, err := te.TextAggregate(ctx, vt, opts)
			if err != nil {
				return textAggregateLoadedMsg{
					retry: load,
					err:   err, requestID: requestID, presentationGeneration: presentationGeneration,
				}
			}
			stats, _ := te.GetTextStats(ctx, query.TextStatsOptions{
				SourceID: filter.SourceID,
				Drill:    filter.Drill(),
			})
			return textAggregateLoadedMsg{
				rows: rows, stats: stats, requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textAggregateLoadedMsg{
				retry:                  load,
				err:                    fmt.Errorf("text aggregate panic: %v", r),
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

const textTimelineDefaultPageSize = 500

func (m *Model) textTimelinePageSize() int {
	if limit := m.textState.filter.Pagination.Limit; limit > 0 {
		return limit
	}
	return textTimelineDefaultPageSize
}

// maybeLoadMoreTextMessages loads the next page when the cursor nears the
// end of the loaded conversation timeline.
func (m *Model) maybeLoadMoreTextMessages() tea.Cmd {
	if m.textState.level != textLevelTimeline || m.textState.globalSearchTimeline {
		return nil
	}
	loaded := len(m.textState.messages)
	if loaded == 0 || m.loading || m.textState.messagesLoadingMore ||
		m.textState.messagesComplete {
		return nil
	}
	prefetch := min(20, max(m.textTimelinePageSize()/5, 1))
	if m.textState.cursor < loaded-prefetch {
		return nil
	}
	cmd := m.loadTextMessagePages(loaded + m.textTimelinePageSize())
	m.textState.messagesLoadingMore = true
	return cmd
}

// loadTextMessages fetches messages for the selected conversation.
func (m *Model) loadTextMessages() tea.Cmd {
	return m.loadTextMessagePages(max(m.textState.cursor+1, m.textTimelinePageSize()))
}

// loadTextMessagePages reads timeline pages from the start of the active sort
// order until the list holds through messages or runs out.
func (m *Model) loadTextMessagePages(through int) tea.Cmd {
	te := m.textEngine
	convID := m.textState.selectedConvID
	filter := m.textState.filter
	filter.SourceID = m.textState.sourceID
	// A contact filter picks which conversations to list. Applied to their
	// messages it would match only the contact's own.
	filter.ContactPhone = ""
	filter.ContactName = ""
	pageSize := m.textTimelinePageSize()
	filter.Pagination.Limit = pageSize
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			var msgs []query.MessageSummary
			fetched := 0
			complete := false
			for !complete && len(msgs) < through {
				pageFilter := filter
				pageFilter.Pagination.Offset = fetched
				page, err := te.ListConversationMessages(ctx, convID, pageFilter)
				if err != nil {
					return textMessagesLoadedMsg{
						retry: load, query: filter.SearchQuery, err: err,
						requestID: requestID, presentationGeneration: presentationGeneration,
					}
				}
				prevLen := len(msgs)
				fetched += len(page)
				msgs = appendUniqueMessages(msgs, page)
				complete = len(page) < pageSize
				if len(msgs) == prevLen {
					break
				}
			}
			complete = complete && len(msgs) == fetched
			return textMessagesLoadedMsg{
				messages: msgs, query: filter.SearchQuery, complete: complete,
				requestID: requestID, presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textMessagesLoadedMsg{
				retry:                  load,
				err:                    fmt.Errorf("text messages panic: %v", r),
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

func (m *Model) loadTextMessage(messageID int64) tea.Cmd {
	engine := m.engine
	requestID := m.nextTextRequestID()
	conversationID := m.textState.selectedConvID
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			detail, err := engine.GetMessage(context.Background(), messageID)
			if err == nil && detail == nil {
				err = errors.New("message detail is empty")
			}
			return textMessageLoadedMsg{
				retry:  retryIfFailed(err, load),
				detail: detail, err: err, requestID: requestID,
				conversationID: conversationID, messageID: messageID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textMessageLoadedMsg{
				retry: load,
				err:   fmt.Errorf("text message detail panic: %v", r), requestID: requestID,
				conversationID: conversationID, messageID: messageID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

func (m Model) handleTextMessageLoaded(msg textMessageLoadedMsg) (tea.Model, tea.Cmd) {
	if m.mode != modeTexts || m.presentationGeneration != msg.presentationGeneration ||
		m.textRequestID != msg.requestID || m.textState.level != textLevelDetail ||
		m.textState.selectedConvID != msg.conversationID ||
		m.textState.selectedMessageID != msg.messageID {
		return m, nil
	}
	m.finishModePresentation(modeTexts, msg.presentationGeneration)
	if msg.err != nil {
		m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, nil)
		return m, nil
	}
	m.err = nil
	if m.modal == modalError {
		m.modal = modalNone
	}
	m.messageDetail = msg.detail
	m.detailScroll = 0
	m.updateDetailLineCount()
	return m, nil
}

// loadTextSearch executes a text message search.
func (m *Model) loadTextSearch(searchQuery string) tea.Cmd {
	te := m.textEngine
	sourceID := m.textState.sourceID
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			msgs, err := te.TextSearch(
				context.Background(), searchQuery, sourceID, 100, 0,
			)
			return textSearchResultMsg{
				retry:    retryIfFailed(err, load),
				messages: msgs, query: searchQuery, err: err, requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textSearchResultMsg{
				retry:                  load,
				err:                    fmt.Errorf("text search panic: %v", r),
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// loadTextData dispatches the appropriate load command based on the current
// navigation level. Checking level (not just viewType) is necessary because
// drill-down from an aggregate keeps the aggregate viewType but should load
// conversations.
func (m *Model) loadTextData() tea.Cmd {
	switch m.textState.level {
	case textLevelDrillConversations, textLevelConversations:
		return m.loadTextConversations()
	case textLevelTimeline:
		return m.loadTextMessages()
	case textLevelDetail:
		return nil
	default:
		return m.loadTextAggregate()
	}
}

func (m *Model) textPresentationLoadCmd() tea.Cmd {
	switch {
	case m.textState.level == textLevelDetail:
		if m.messageDetail == nil && m.textState.selectedMessageID > 0 {
			return m.loadTextMessage(m.textState.selectedMessageID)
		}
		return nil
	case m.textState.level == textLevelTimeline && m.textState.globalSearchTimeline:
		return nil
	default:
		return m.loadTextData()
	}
}
