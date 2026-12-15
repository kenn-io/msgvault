package tui

import (
	"context"

	"go.kenn.io/msgvault/internal/timeline"
)

// TimelineBackend reads bounded day, relationship, and anchor timelines from the daemon.
type TimelineBackend interface {
	Timeline(ctx context.Context, req timeline.Request) (*timeline.Timeline, string, error)
}

type timelineReader uint8

const (
	timelineReaderNone timelineReader = iota
	timelineReaderMessage
	timelineReaderMeeting
)

type timelineNavigation struct {
	request        timeline.Request
	result         *timeline.Timeline
	cursor, scroll int
}

const timelineHistoryLimit = 20

type timelineState struct {
	pending        timeline.Request
	remember       bool
	request        timeline.Request
	result         *timeline.Timeline
	title          string
	rows           []timelineRow
	entries        []timeline.RenderedEntry
	cursor, scroll int
	history        []timelineNavigation
	requestID      uint64
	poll           uint64
	cancel         context.CancelFunc
	loading        bool
	needsLoad      bool
	err            error
	reader         timelineReader
	readerID       int64
	meeting        meetingState
}

func (m *Model) cancelTimelineRequest() {
	if m.timelineState.cancel != nil {
		m.timelineState.cancel()
		m.timelineState.cancel = nil
	}
	m.timelineState.requestID++
	m.timelineState.loading = false
}

func (m Model) highlightedTimelineEntry() *timeline.Entry {
	if m.timelineState.cursor < 0 || m.timelineState.cursor >= len(m.timelineState.entries) {
		return nil
	}
	entry := m.timelineState.entries[m.timelineState.cursor].Entry
	return &entry
}
