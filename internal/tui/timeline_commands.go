package tui

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/timeline"
)

type timelineLoadedMsg struct {
	result                *timeline.Timeline
	err                   error
	requestID, generation uint64
	poll                  uint64 // non-zero for a background refresh step
	fetched               bool
}

type timelineReaderLoadedMsg struct {
	detail                *query.MessageDetail
	err                   error
	requestID, generation uint64
}

func (m *Model) startTimelineRequest(req timeline.Request, remember bool) tea.Cmd {
	if m.timelineBackend == nil {
		return nil
	}
	req.Format = "json"
	m.cancelTimelineRequest()
	m.timelineState.pending = req
	m.timelineState.remember = remember
	m.timelineState.needsLoad = true
	m.timelineState.reader = timelineReaderNone
	m.timelineState.loading = true
	m.timelineState.err = nil
	m.loading = true
	ctx, cancel := context.WithCancel(context.Background())
	m.timelineState.cancel = cancel
	backend := m.timelineBackend
	requestID, generation := m.timelineState.requestID, m.presentationGeneration
	return safeCmdWithPanic(func() tea.Msg {
		result, _, err := backend.Timeline(ctx, req)
		return timelineLoadedMsg{result: result, err: err, requestID: requestID, generation: generation}
	}, func(r any) tea.Msg {
		return timelineLoadedMsg{err: fmt.Errorf("timeline panic: %v", r), requestID: requestID, generation: generation}
	})
}

func (m Model) handleTimelineLoaded(msg timelineLoadedMsg) (tea.Model, tea.Cmd) {
	if m.mode != modeTimeline || msg.generation != m.presentationGeneration || msg.requestID != m.timelineState.requestID {
		return m, nil
	}
	m.cancelTimelineRequest()
	m.loading = false
	m.timelineState.err = msg.err
	if msg.err == nil {
		if msg.result == nil {
			m.timelineState.err = errors.New("timeline: empty response")
		} else {
			current := m.timelineState.request
			current.Format = "json"
			if m.timelineState.remember && m.timelineState.result != nil && !reflect.DeepEqual(m.timelineState.pending, current) {
				m.timelineState.history = append(m.timelineState.history, timelineNavigation{
					request: m.timelineState.request,
					result:  m.timelineState.result,
					cursor:  m.timelineState.cursor,
					scroll:  m.timelineState.scroll,
				})
				if len(m.timelineState.history) > timelineHistoryLimit {
					m.timelineState.history = m.timelineState.history[len(m.timelineState.history)-timelineHistoryLimit:]
				}
			}
			m.timelineState.request = m.timelineState.pending
			m.timelineState.needsLoad = false
			m.timelineState.result = msg.result
			m.timelineState.cursor, m.timelineState.scroll = 0, 0
			m.rebuildTimelineRows()
			// An Around view opens on the entry it is centered on.
			for i, entry := range m.timelineState.entries {
				if entry.Entry.Anchor {
					m.timelineState.cursor = i
					m.revealTimelineCursor()
					break
				}
			}
		}
	}
	current := m.timelineState.request
	current.Format = "json"
	if m.timelineState.err != nil && m.timelineState.result != nil && !m.timelineRefused() && !reflect.DeepEqual(m.timelineState.pending, current) {
		m.timelineState.pending = m.timelineState.request
		m.timelineState.needsLoad = false
		m.timelineState.poll++
		return m, nil
	}
	return m.pollTimeline()
}

func (m *Model) loadTimelineReader(reader timelineReader, id int64) tea.Cmd {
	m.cancelTimelineRequest()
	m.timelineState.reader = reader
	m.timelineState.readerID = id
	m.timelineState.loading = true
	m.timelineState.err = nil
	m.loading = true
	ctx, cancel := context.WithCancel(context.Background())
	m.timelineState.cancel = cancel
	requestID, generation := m.timelineState.requestID, m.presentationGeneration
	engine := m.engine
	return safeCmdWithPanic(func() tea.Msg {
		detail, err := engine.GetMessage(ctx, id)
		if err == nil && (detail == nil || detail.ID != id) {
			err = errors.New("timeline reader: empty or mismatched response")
		}
		return timelineReaderLoadedMsg{detail: detail, err: err, requestID: requestID, generation: generation}
	}, func(r any) tea.Msg {
		return timelineReaderLoadedMsg{err: fmt.Errorf("timeline reader panic: %v", r), requestID: requestID, generation: generation}
	})
}

func (m Model) handleTimelineReaderLoaded(msg timelineReaderLoadedMsg) (tea.Model, tea.Cmd) {
	if m.mode != modeTimeline || msg.generation != m.presentationGeneration || msg.requestID != m.timelineState.requestID || m.timelineState.reader == timelineReaderNone {
		return m, nil
	}
	m.cancelTimelineRequest()
	m.loading = false
	m.timelineState.err = msg.err
	if msg.err != nil {
		return m, nil
	}
	switch m.timelineState.reader { //nolint:exhaustive // timelineReaderNone is handled above.
	case timelineReaderMeeting:
		m.timelineState.meeting.detail = msg.detail
		m.timelineState.meeting.detailScroll = 0
	case timelineReaderMessage:
		m.messageReaderState = messageReaderState{messageDetail: msg.detail}
		m.updateDetailLineCount()
	}
	return m, nil
}

func (m *Model) activateTimeline() tea.Cmd {
	// Re-entering resumes a cancelled load, including a parked reader load.
	if m.timelineState.reader != timelineReaderNone {
		switch m.timelineState.reader { //nolint:exhaustive // timelineReaderNone is excluded above.
		case timelineReaderMessage:
			if m.messageDetail != nil {
				m.loading = false
				return nil
			}
		case timelineReaderMeeting:
			if m.timelineState.meeting.detail != nil {
				m.loading = false
				return nil
			}
		}
		return m.loadTimelineReader(m.timelineState.reader, m.timelineState.readerID)
	}
	req := m.timelineState.request
	if m.timelineState.result != nil && !m.timelineState.needsLoad {
		if req.Mode != "" && req.Mode != timeline.ModeDay || req.Date != "" {
			m.loading = false
			return nil
		}
		m.timelineState.history = nil
	}
	remember := false
	if m.timelineState.needsLoad {
		req = m.timelineState.pending
		remember = m.timelineState.remember
	}
	if req.Mode == "" {
		req.Mode = timeline.ModeDay
	}
	return m.startTimelineRequest(req, remember)
}
