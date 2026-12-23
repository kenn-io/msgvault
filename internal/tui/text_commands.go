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
	append                 bool // True when conversations extend the loaded list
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
	m.textRequestID++
	return m.textRequestID
}

// The list is read from the top through the cursor's page, so returning to a
// row past the first page finds it loaded.
func (m *Model) loadTextConversations() tea.Cmd {
	through := (m.textState.cursor/messageListPageSize + 1) * messageListPageSize
	return m.loadTextConversationPages(0, through)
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
	cmd := m.loadTextConversationPages(loaded, loaded+messageListPageSize)
	m.textState.conversationsLoadingMore = true
	return cmd
}

// loadTextConversationPages reads pages from offset until the list holds
// through conversations or runs out. A non-zero offset extends the list.
func (m *Model) loadTextConversationPages(offset, through int) tea.Cmd {
	te := m.textEngine
	filter := m.textState.filter
	filter.SourceID = m.textState.sourceID
	filter.Pagination.Limit = messageListPageSize
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	appendPage := offset > 0
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			var convs []query.ConversationRow
			complete := false
			for !complete && offset+len(convs) < through {
				pageFilter := filter
				pageFilter.Pagination.Offset = offset + len(convs)
				page, err := te.ListConversations(ctx, pageFilter)
				if err != nil {
					return textConversationsLoadedMsg{
						retry: load, append: appendPage,
						err: err, requestID: requestID, presentationGeneration: presentationGeneration,
					}
				}
				convs = append(convs, page...)
				complete = len(page) < messageListPageSize
			}
			var stats *query.TotalStats
			if !appendPage {
				stats, _ = te.GetTextStats(ctx, query.TextStatsOptions{
					SourceID: filter.SourceID,
				})
			}
			return textConversationsLoadedMsg{
				conversations: convs, stats: stats, append: appendPage, complete: complete,
				requestID: requestID, presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return textConversationsLoadedMsg{
				retry:                  load,
				append:                 appendPage,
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

// loadTextMessages fetches messages for the selected conversation.
func (m *Model) loadTextMessages() tea.Cmd {
	te := m.textEngine
	convID := m.textState.selectedConvID
	filter := m.textState.filter
	filter.SourceID = m.textState.sourceID
	// A contact filter picks which conversations to list. Applied to their
	// messages it would match only the contact's own.
	filter.ContactPhone = ""
	filter.ContactName = ""
	requestID := m.nextTextRequestID()
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			msgs, err := te.ListConversationMessages(
				context.Background(), convID, filter,
			)
			return textMessagesLoadedMsg{
				retry:    retryIfFailed(err, load),
				messages: msgs, query: filter.SearchQuery, err: err, requestID: requestID,
				presentationGeneration: presentationGeneration,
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
