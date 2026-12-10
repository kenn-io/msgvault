package tui

import (
	"encoding/json/jsontext"
	"errors"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/timeline"
)

func (m Model) handleTimelineKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.modal != modalNone {
		return m.handleModalKeys(msg)
	}
	if m.timelineState.reader == timelineReaderMessage && m.detailSearchActive {
		return m.handleMessageDetailKeys(msg)
	}
	if m.timelineState.reader == timelineReaderMeeting && m.timelineState.meeting.detailSearchActive {
		return m.handleTimelineMeetingKey(msg)
	}
	// These keys navigate the timeline list. Readers keep their own keys.
	if m.timelineState.reader == timelineReaderNone {
		switch msg.String() {
		case "a":
			if entry := m.highlightedTimelineEntry(); entry != nil && entry.AnchorRef != "" {
				return m.requestTimeline(timeline.Request{
					Mode:   timeline.ModeAnchor,
					Around: entry.AnchorRef,
				})
			}
			return m, nil
		case "w":
			if entry := m.highlightedTimelineEntry(); entry != nil {
				if ref := timelineFirstPerson(*entry); ref != "" {
					return m.requestTimeline(timeline.Request{
						Mode: timeline.ModeRelationship,
						With: ref,
					})
				}
			}
			return m, nil
		case "[", "]":
			return m.stepTimelineDay(msg.String() == "[")
		}
	}
	if msg.String() == keyNameCtrlC {
		m.cancelTimelineRequest()
	}
	if updated, cmd, handled := m.handleGlobalKeys(msg); handled {
		return updated, cmd
	}
	if msg.String() == keyNameEsc || msg.String() == keyNameBackspace {
		if m.timelineState.reader == timelineReaderMessage && m.detailSearchQuery != "" {
			return m.handleMessageDetailKeys(msg)
		}
		wasLoading := m.timelineState.loading
		m.cancelTimelineRequest()
		m.loading = false
		if m.timelineState.reader != timelineReaderNone {
			m.timelineState.err = nil
			m.timelineState.reader = timelineReaderNone
			return m, nil
		}
		if (wasLoading || m.timelineState.needsLoad) && m.timelineState.result != nil {
			m.timelineState.needsLoad = false
			m.timelineState.err = nil
			return m, nil
		}
		m.popTimelineHistory()
		return m, nil
	}
	if msg.String() == "r" && m.timelineState.reader != timelineReaderNone && m.timelineState.err != nil {
		return m.openTimelineReader(m.timelineState.reader, m.timelineState.readerID)
	}
	switch m.timelineState.reader {
	case timelineReaderNone:
		// List navigation continues below.
	case timelineReaderMessage:
		// Horizontal navigation belongs to the parked Email/Text reader state.
		if msg.String() == "h" || msg.String() == keyNameLeft || msg.String() == "l" || msg.String() == keyNameRight || msg.String() == "T" {
			return m, nil
		}
		return m.handleMessageDetailKeys(msg)
	case timelineReaderMeeting:
		return m.handleTimelineMeetingKey(msg)
	}
	switch msg.String() {
	case "r":
		req := m.timelineState.request
		if m.timelineState.needsLoad {
			req = m.timelineState.pending
		}
		return m.requestTimeline(req)
	case keyNameEnter:
		if entry := m.highlightedTimelineEntry(); entry != nil {
			return m.openTimelineEntry(*entry)
		}
	case "up", "k", keyNameCtrlP:
		m.timelineState.cursor = max(m.timelineState.cursor-1, 0)
	case keyNameDown, "j", keyNameCtrlN:
		m.timelineState.cursor = min(m.timelineState.cursor+1, max(len(m.timelineState.entries)-1, 0))
	case keyNamePageUp, keyNameCtrlU:
		m.timelineState.scroll = max(m.timelineState.scroll-m.visibleRows(), 0)
		return m, nil
	case keyNamePageDown, keyNameCtrlD:
		m.timelineState.scroll = min(m.timelineState.scroll+m.visibleRows(), max(len(m.timelineState.lines)-m.visibleRows(), 0))
		return m, nil
	case keyNameHome:
		m.timelineState.cursor, m.timelineState.scroll = 0, 0
	case keyNameEnd, "G":
		m.timelineState.cursor = max(len(m.timelineState.entries)-1, 0)
	default:
		return m, nil
	}
	if len(m.timelineState.entries) > 0 {
		m.timelineState.scroll = calculateScrollOffset(m.timelineState.entries[m.timelineState.cursor].Line, m.timelineState.scroll, m.visibleRows())
	}
	return m, nil
}

// stepTimelineDay requests the previous or next local archive day. Day views
// step from the window edge in the direction of travel so multi-day windows are
// not revisited.
func (m Model) stepTimelineDay(back bool) (tea.Model, tea.Cmd) {
	result := m.timelineState.result
	if result == nil {
		return m, nil
	}
	loc, err := time.LoadLocation(result.Timezone)
	if err != nil {
		loc = time.UTC
	}
	delta, edge := 1, result.Window.To
	if back {
		delta, edge = -1, result.Window.From
	}
	date := result.Now.In(loc).Format(time.DateOnly)
	switch result.Mode {
	case timeline.ModeAnchor:
		if result.Anchor != nil {
			date = result.Anchor.Time.In(loc).Format(time.DateOnly)
		}
	case timeline.ModeRelationship:
		date = edge
		if entry := m.highlightedTimelineEntry(); entry != nil {
			date = entry.Time.In(loc).Format(time.DateOnly)
		}
	default:
		date = edge
	}
	parsed, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return m, nil
	}
	nextDate := parsed.AddDate(0, 0, delta).Format(time.DateOnly)
	return m.requestTimeline(timeline.Request{
		Mode: timeline.ModeDay,
		Date: nextDate,
	})
}

func (m Model) handleTimelineMeetingKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if !m.timelineState.meeting.detailSearchActive && (msg.String() == "h" || msg.String() == keyNameLeft || msg.String() == "l" || msg.String() == keyNameRight) {
		return m, nil
	}
	parked := m.meetingState
	m.meetingState = m.timelineState.meeting
	var updated tea.Model
	var cmd tea.Cmd
	if m.meetingState.detailSearchActive {
		updated, cmd = m.handleMeetingDetailSearchInput(msg)
	} else {
		updated, cmd = m.handleMeetingDetailKeys(msg)
	}
	next, ok := updated.(Model)
	if !ok {
		return m, cmd
	}
	next.timelineState.meeting = next.meetingState
	next.meetingState = parked
	return next, cmd
}

func (m Model) openTimelineEntry(entry timeline.Entry) (tea.Model, tea.Cmd) {
	// Meetings with linked transcripts open in the transcript reader; otherwise
	// fall back to the archived event message when evt:<id> is available.
	if entry.Kind == "meeting" {
		if entry.Meeting != nil && len(entry.Meeting.LinkedTranscriptIDs) > 0 && entry.Meeting.LinkedTranscriptIDs[0] > 0 {
			m.timelineState.meeting.resetDetail()
			return m.openTimelineReader(timelineReaderMeeting, entry.Meeting.LinkedTranscriptIDs[0])
		}
		for _, open := range entry.Open {
			if open.Tool == "get_message" {
				if id := timelineOpenID(open.Args["id"]); id > 0 {
					m.timelineState.meeting.resetDetail()
					return m.openTimelineReader(timelineReaderMeeting, id)
				}
			}
		}
		for _, open := range entry.Open {
			if open.Tool == "get_meeting_record" {
				if ref, ok := open.Args["ref"].(string); ok {
					if id := timelineEventMessageID(ref); id > 0 {
						m.messageDetail = nil
						return m.openTimelineReader(timelineReaderMessage, id)
					}
				}
			}
		}
		if id := timelineEventMessageID(entry.Ref); id > 0 {
			m.messageDetail = nil
			return m.openTimelineReader(timelineReaderMessage, id)
		}
		return m, nil
	}
	for _, open := range entry.Open {
		if open.Tool == "get_message" {
			if id := timelineOpenID(open.Args["id"]); id > 0 {
				m.messageDetail = nil
				return m.openTimelineReader(timelineReaderMessage, id)
			}
		}
	}
	return m, nil
}

// timelineOpenID extracts an exact int64 ID from preserved JSON numbers or int64 args.
func timelineOpenID(value any) int64 {
	switch id := value.(type) {
	case jsontext.Value:
		n, err := strconv.ParseInt(string(id), 10, 64)
		if err == nil {
			return n
		}
	case int64:
		return id
	case int:
		return int64(id)
	}
	return 0
}

func timelineEventMessageID(ref string) int64 {
	rest, ok := strings.CutPrefix(ref, "evt:")
	if !ok || rest == "" {
		return 0
	}
	if head, _, hasAt := strings.Cut(rest, "@"); hasAt {
		rest = head
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func timelineFirstPerson(entry timeline.Entry) string {
	for _, p := range timeline.EntryPeople(entry) {
		if p.PersonID > 0 {
			return "person:" + strconv.FormatInt(p.PersonID, 10)
		}
		if p.ParticipantID > 0 {
			return "participant:" + strconv.FormatInt(p.ParticipantID, 10)
		}
	}
	return ""
}

func (m Model) requestTimeline(req timeline.Request) (tea.Model, tea.Cmd) {
	cmd := m.startTimelineRequest(req, true)
	return m, cmd
}

func (m Model) openTimelineReader(reader timelineReader, id int64) (tea.Model, tea.Cmd) {
	cmd := m.loadTimelineReader(reader, id)
	return m, cmd
}

var errTimelineLoadCancelled = errors.New("timeline load cancelled")

// popTimelineHistory restores the previous request. Without one, a cancelled
// load says so instead of leaving an empty list.
func (m *Model) popTimelineHistory() {
	n := len(m.timelineState.history)
	if n == 0 {
		if m.timelineState.result != nil {
			m.timelineState.needsLoad = false
			m.timelineState.err = nil
		} else if m.timelineState.err == nil {
			m.timelineState.err = errTimelineLoadCancelled
		}
		return
	}
	prev := m.timelineState.history[n-1]
	m.timelineState.history = m.timelineState.history[:n-1]
	m.timelineState.request, m.timelineState.result = prev.request, prev.result
	m.timelineState.cursor, m.timelineState.scroll = prev.cursor, prev.scroll
	m.timelineState.needsLoad = false
	m.timelineState.err = nil
	m.rebuildTimelineRows()
}
