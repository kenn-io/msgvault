package tui

import (
	"context"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/tui/actions"
)

type meetingMessagesLoadedMsg struct {
	messages               []query.MessageSummary
	err                    error
	requestID              uint64
	append                 bool
	presentationGeneration uint64
	retry                  tea.Cmd
}

type meetingSearchLoadedMsg struct {
	messages               []query.MessageSummary
	query                  string
	err                    error
	requestID              uint64
	offset                 int
	presentationGeneration uint64
	retry                  tea.Cmd
}

type meetingDetailLoadedMsg struct {
	detail                 *query.MessageDetail
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
}

func (m Model) loadMeetingMessages() tea.Cmd {
	return m.loadMeetingMessagesWithOffset(0, false)
}

func (m Model) loadMeetingMessagesWithOffset(offset int, appendResults bool) tea.Cmd {
	engine := m.engine
	filter := m.meetingMessageFilter()
	filter.Pagination.Offset = offset
	requestID := m.meetingState.requestID
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			messages, err := engine.ListMessages(context.Background(), filter)
			return meetingMessagesLoadedMsg{
				retry:    retryIfFailed(err, load),
				messages: messages, err: err, requestID: requestID, append: appendResults,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return meetingMessagesLoadedMsg{
				retry:                  load,
				err:                    fmt.Errorf("meeting messages panic: %v", r),
				requestID:              requestID,
				append:                 appendResults,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

func (m Model) handleMeetingMessagesLoaded(msg meetingMessagesLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.meetingState.requestID {
		return m, nil
	}
	active := m.finishMeetingPresentation(msg.presentationGeneration, &m.meetingState.listLoading)
	m.meetingState.listLoadingMore = false
	if msg.err != nil {
		if active {
			m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, func(m *Model) {
				m.meetingState.listLoading = true
				m.meetingState.listLoadingMore = msg.append
			})
		}
		return m, nil
	}
	if active {
		m.err = nil
	}
	m.meetingState.initialized = true
	if msg.append {
		m.meetingState.messages = append(m.meetingState.messages, msg.messages...)
	} else {
		m.meetingState.messages = msg.messages
		m.meetingState.cursor = 0
		m.meetingState.scrollOffset = 0
	}
	m.meetingState.listOffset = len(m.meetingState.messages)
	m.meetingState.listComplete = len(msg.messages) < messageListPageSize
	m.meetingState.searchSnapshotInvalid = false
	return m, nil
}

func (m Model) loadMeetingSearch(queryString string, offset int, _ bool) tea.Cmd {
	engine := m.engine
	filter := m.meetingMessageFilter()
	requestID := m.meetingState.searchRequestID
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			parsed := search.ParseOR(queryString)
			if err := parsed.Err(); err != nil {
				// The query must be edited, so offer no retry.
				return meetingSearchLoadedMsg{
					err: err, requestID: requestID, offset: offset,
					presentationGeneration: presentationGeneration,
				}
			}
			merged := query.MergeFilterIntoQuery(parsed, filter)
			messages, err := engine.Search(context.Background(), merged, searchPageSize, offset)
			return meetingSearchLoadedMsg{
				retry:    retryIfFailed(err, load),
				messages: messages, query: queryString,
				err: err, requestID: requestID, offset: offset,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return meetingSearchLoadedMsg{
				retry: load,
				err:   fmt.Errorf("meeting search panic: %v", r), requestID: requestID, offset: offset,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

func (m Model) handleMeetingSearchLoaded(msg meetingSearchLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.meetingState.searchRequestID {
		return m, nil
	}
	active := m.finishMeetingPresentation(msg.presentationGeneration, &m.meetingState.searchLoading)
	m.meetingState.listLoadingMore = false
	if msg.err != nil {
		if active {
			m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, func(m *Model) {
				m.meetingState.searchLoading = true
				m.meetingState.listLoadingMore = msg.offset > 0
			})
		}
		return m, nil
	}
	if active {
		m.err = nil
	}
	m.meetingState.initialized = true
	if msg.offset > 0 {
		m.meetingState.messages = append(m.meetingState.messages, msg.messages...)
	} else {
		m.meetingState.messages = msg.messages
		m.meetingState.cursor = 0
		m.meetingState.scrollOffset = 0
	}
	m.meetingState.searchOffset = len(m.meetingState.messages)
	m.meetingState.searchComplete = len(msg.messages) < searchPageSize
	if active && msg.offset == 0 {
		cmd := m.acceptedSearchAction(msg.query, actions.SearchModeFast, len(msg.messages))
		return m, cmd
	}
	return m, nil
}

func (m Model) loadMeetingDetail(id int64) tea.Cmd {
	engine := m.engine
	requestID := m.meetingState.detailRequestID
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			detail, err := engine.GetMessage(context.Background(), id)
			return meetingDetailLoadedMsg{
				retry:  retryIfFailed(err, load),
				detail: detail, err: err, requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return meetingDetailLoadedMsg{
				retry: load,
				err:   fmt.Errorf("meeting detail panic: %v", r), requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

func (m Model) handleMeetingDetailLoaded(msg meetingDetailLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.meetingState.detailRequestID {
		return m, nil
	}
	active := m.finishMeetingPresentation(msg.presentationGeneration, &m.meetingState.detailLoading)
	if msg.err != nil {
		if active {
			m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, func(m *Model) { m.meetingState.detailLoading = true })
		}
		return m, nil
	}
	if active {
		m.err = nil
	}
	m.meetingState.detail = msg.detail
	if m.meetingState.detailSearchQuery != "" {
		m.findMeetingDetailMatches()
		if len(m.meetingState.detailSearchMatches) > 0 {
			m.scrollToMeetingDetailMatch()
		}
	}
	return m, nil
}

func (m *Model) finishMeetingPresentation(generation uint64, owner *bool) bool {
	if m.mode != modeMeetings || m.presentationGeneration != generation {
		return false
	}
	*owner = false
	m.updateMeetingLoading()
	return true
}

func (m *Model) updateMeetingLoading() {
	if m.mode != modeMeetings {
		return
	}
	m.loading = m.meetingState.listLoading ||
		m.meetingState.searchLoading || m.meetingState.detailLoading
	if !m.loading {
		m.transitionBuffer = ""
	}
}
