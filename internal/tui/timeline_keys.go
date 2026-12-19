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
			entry := m.highlightedTimelineEntry()
			if entry == nil || entry.AnchorRef == "" {
				return m.showFlash("No entry to center on")
			}
			return m.requestTimeline(timeline.Request{Mode: timeline.ModeAnchor, Around: entry.AnchorRef})
		case "w":
			ref := ""
			if entry := m.highlightedTimelineEntry(); entry != nil {
				ref = timelineFirstPerson(*entry)
			}
			if ref == "" {
				return m.showFlash("No person on this entry")
			}
			return m.requestTimeline(timeline.Request{Mode: timeline.ModeRelationship, With: ref})
		case "t":
			return m.requestTimeline(timeline.Request{Mode: timeline.ModeDay})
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
			return m.pollTimeline()
		}
		m.popTimelineHistory()
		return m.pollTimeline()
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
		m.moveTimelineCursor(-1)
	case keyNameDown, "j", keyNameCtrlN:
		m.moveTimelineCursor(1)
	case keyNamePageUp, keyNameCtrlU:
		m.pageTimeline(-1)
	case keyNamePageDown, keyNameCtrlD:
		m.pageTimeline(1)
	case keyNameHome:
		m.timelineState.cursor, m.timelineState.scroll = 0, 0
	case keyNameEnd, "G":
		// The bottom of the view holds trailing notes that no entry selects.
		m.timelineState.cursor = max(len(m.timelineState.entries)-1, 0)
		m.timelineState.scroll = m.timelineMaxScroll()
	}
	return m, nil
}

// moveTimelineCursor selects the neighboring entry. At either end it scrolls
// one row instead, so text above the first entry and below the last stays
// reachable.
func (m *Model) moveTimelineCursor(delta int) {
	state := &m.timelineState
	if len(state.entries) == 0 {
		state.scroll = min(max(state.scroll+delta, 0), m.timelineMaxScroll())
		return
	}
	next := state.cursor + delta
	if next < 0 || next >= len(state.entries) {
		state.scroll = min(max(state.scroll+delta, 0), m.timelineMaxScroll())
		return
	}
	state.cursor = next
	m.revealTimelineCursor()
}

// revealTimelineCursor scrolls the selected entry into view, along with the
// heading directly above it when the entry starts a section.
func (m *Model) revealTimelineCursor() {
	state := &m.timelineState
	if len(state.entries) == 0 {
		return
	}
	visible := m.timelineVisibleRows()
	row := state.entries[state.cursor].Line
	top := row
	if state.cursor == 0 {
		top = 0
	} else if row > 0 && state.rows[row-1].kind == timelineRowHeading {
		top = row - 1
	}
	if top < state.scroll {
		state.scroll = top
	}
	if row >= state.scroll+visible {
		state.scroll = row - visible + 1
	}
	state.scroll = min(max(state.scroll, 0), m.timelineMaxScroll())
}

// pageTimeline scrolls one page and moves the selection into the new page, so
// the next cursor move continues from there instead of scrolling back.
func (m *Model) pageTimeline(direction int) {
	state := &m.timelineState
	visible := m.timelineVisibleRows()
	state.scroll = min(max(state.scroll+direction*visible, 0), m.timelineMaxScroll())
	if len(state.entries) == 0 {
		return
	}
	if row := state.entries[state.cursor].Line; row >= state.scroll && row < state.scroll+visible {
		return
	}
	for i, entry := range state.entries {
		if entry.Line >= state.scroll && entry.Line < state.scroll+visible {
			state.cursor = i
			return
		}
	}
}

// stepTimelineDay requests the previous or next local archive day. Day views
// step from the window edge in the direction of travel so multi-day windows are
// not revisited.
func (m Model) stepTimelineDay(back bool) (tea.Model, tea.Cmd) {
	date, ok := m.timelineStepBase(back)
	if !ok {
		return m, nil
	}
	parsed, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return m, nil
	}
	delta := 1
	if back {
		delta = -1
	}
	return m.requestTimeline(timeline.Request{
		Mode: timeline.ModeDay,
		Date: parsed.AddDate(0, 0, delta).Format(time.DateOnly),
	})
}

// timelineStepBase returns the local date a day step starts from.
func (m Model) timelineStepBase(back bool) (string, bool) {
	// A day that is still loading is where the reader already is, so a second
	// press, or a press the other way, continues from it and not from the
	// result still on screen.
	if pending := m.timelineState.pending; m.timelineState.needsLoad && pending.Mode == timeline.ModeDay && pending.Date != "" {
		return pending.Date, true
	}
	result := m.timelineState.result
	if result == nil {
		return "", false
	}
	loc, err := time.LoadLocation(result.Timezone)
	if err != nil {
		loc = time.UTC
	}
	edge := result.Window.To
	if back {
		edge = result.Window.From
	}
	switch result.Mode {
	case timeline.ModeAnchor:
		// The anchor's timestamp is an instant; an all-day meeting belongs to
		// its calendar date in every zone.
		for _, entry := range result.History {
			if entry.Anchor {
				return timeline.EntryLocalDate(entry, loc), true
			}
		}
		if result.Anchor != nil {
			return result.Anchor.Time.In(loc).Format(time.DateOnly), true
		}
		return result.Now.In(loc).Format(time.DateOnly), true
	case timeline.ModeRelationship:
		if entry := m.highlightedTimelineEntry(); entry != nil {
			return timeline.EntryLocalDate(*entry, loc), true
		}
		return edge, true
	case timeline.ModeDay, timeline.ModeReply:
		return edge, true
	}
	return edge, true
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

// timelineFirstPerson returns a relationship reference for the entry's first
// person who has one. Stable IDs come first; calendar attendees carry only an
// email address, which the daemon resolves like a typed --with value.
func timelineFirstPerson(entry timeline.Entry) string {
	for _, p := range timeline.EntryPeople(entry) {
		if p.PersonID > 0 {
			return "person:" + strconv.FormatInt(p.PersonID, 10)
		}
		if p.ParticipantID > 0 {
			return "participant:" + strconv.FormatInt(p.ParticipantID, 10)
		}
		if address := strings.TrimSpace(p.Address); strings.Contains(address, "@") {
			return address
		}
	}
	return ""
}

func (m Model) requestTimeline(req timeline.Request) (tea.Model, tea.Cmd) {
	cmd := m.startTimelineRequest(req, true)
	return m, tea.Batch(m.startSpinner(), cmd)
}

func (m Model) openTimelineReader(reader timelineReader, id int64) (tea.Model, tea.Cmd) {
	cmd := m.loadTimelineReader(reader, id)
	return m, tea.Batch(m.startSpinner(), cmd)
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
