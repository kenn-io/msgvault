package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/timeline"
)

const (
	timelineRefreshInterval     = 10 * time.Second
	timelineIdleRefreshInterval = time.Minute
)

// timelineRefused reports a read the daemon rejected until a rebuild finishes.
func (m Model) timelineRefused() bool {
	err := m.timelineState.err
	return err != nil && strings.Contains(err.Error(), timeline.ErrActivityRebuildRequired.Error())
}

// timelineRefreshWait is short while the index is behind.
func (m Model) timelineRefreshWait() time.Duration {
	result := m.timelineState.result
	if m.timelineRefused() || result != nil && (result.ActivityPending || result.ActivityUninitialized) {
		return timelineRefreshInterval
	}
	return timelineIdleRefreshInterval
}

// pollTimeline schedules the next refresh step. A newer step replaces any
// earlier one.
func (m Model) pollTimeline() (tea.Model, tea.Cmd) {
	m.timelineState.poll++
	msg := timelineLoadedMsg{poll: m.timelineState.poll}
	return m, tea.Tick(m.timelineRefreshWait(), func(time.Time) tea.Msg { return msg })
}

func (m Model) handleTimelineMsg(msg timelineLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.poll == 0 {
		return m.handleTimelineLoaded(msg)
	}
	if msg.poll != m.timelineState.poll {
		return m, nil
	}
	busy := m.mode != modeTimeline || m.timelineState.loading || m.timelineState.reader != timelineReaderNone
	if !msg.fetched {
		if busy || m.timelineState.err != nil && !m.timelineRefused() {
			return m.pollTimeline()
		}
		if m.timelineRefused() {
			cmd := m.startTimelineRequest(m.timelineState.pending, m.timelineState.remember)
			return m, cmd
		}
		return m, m.fetchTimelineRefresh(msg.poll)
	}
	if !busy && msg.requestID == m.timelineState.requestID {
		if msg.err != nil {
			m.timelineState.err = msg.err
			if m.timelineRefused() {
				m.timelineState.pending = m.timelineState.request
				m.timelineState.remember = false
			}
		} else if msg.result != nil {
			m.applyTimelineRefresh(msg.result)
		} else {
			m.timelineState.err = errors.New("timeline: empty response")
		}
	}
	return m.pollTimeline()
}

// fetchTimelineRefresh reads the view on screen again without a spinner.
func (m Model) fetchTimelineRefresh(poll uint64) tea.Cmd {
	backend, req, requestID := m.timelineBackend, m.timelineState.request, m.timelineState.requestID
	req.Format = "json"
	failed := func(err error) tea.Msg {
		return timelineLoadedMsg{err: err, requestID: requestID, poll: poll, fetched: true}
	}
	return safeCmdWithPanic(func() tea.Msg {
		result, _, err := backend.Timeline(context.Background(), req)
		return timelineLoadedMsg{result: result, err: err, requestID: requestID, poll: poll, fetched: true}
	}, func(any) tea.Msg { return failed(context.Canceled) })
}

// applyTimelineRefresh keeps the highlighted entry across new content.
func (m *Model) applyTimelineRefresh(result *timeline.Timeline) {
	selected := m.highlightedTimelineEntry()
	m.timelineState.result, m.timelineState.err = result, nil
	m.rebuildTimelineRows()
	index := slices.IndexFunc(m.timelineState.entries, func(e timeline.RenderedEntry) bool {
		return selected != nil && e.Entry.Ref == selected.Ref && e.Entry.Kind == selected.Kind
	})
	if index >= 0 {
		m.timelineState.cursor = index
	}
	m.timelineState.cursor = max(0, min(m.timelineState.cursor, len(m.timelineState.entries)-1))
	m.revealTimelineCursor()
}
