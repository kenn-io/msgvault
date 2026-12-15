package tui

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/timeline"
)

type timelineModeBackend struct {
	requests []timeline.Request
	contexts []context.Context
	result   *timeline.Timeline
}

func (b *timelineModeBackend) Timeline(ctx context.Context, req timeline.Request) (*timeline.Timeline, string, error) {
	b.requests = append(b.requests, req)
	b.contexts = append(b.contexts, ctx)
	return b.result, "", nil
}

func timelineModeFixture() *timeline.Timeline {
	at := time.Date(2027, 3, 14, 8, 30, 0, 0, time.UTC)
	return &timeline.Timeline{
		Mode:     timeline.ModeDay,
		Timezone: "America/Vancouver",
		Now:      at,
		Window:   timeline.Window{From: "2027-03-14", To: "2027-03-14"},
		Days: []timeline.Day{{
			Date: "2027-03-14",
			Bursts: []timeline.Entry{{
				Kind:      "burst",
				Ref:       "conv:7",
				AnchorRef: "msg:7",
				Time:      at,
				Open:      []timeline.Open{{Tool: "get_message", Args: map[string]any{"id": jsontext.Value("7")}}},
				Burst: &timeline.BurstEntry{
					Channel: "email",
					Inbound: 1,
					People:  []timeline.Person{{PersonID: 42, Name: "Example Contact"}},
					Snippet: timeline.UntrustedText{Text: "Project update"},
				},
			}},
		}},
	}
}

func timelineModeModel() Model {
	m := NewBuilder().WithSize(120, 30).Build()
	m.mode = modeTimeline
	m.timelineBackend = &timelineModeBackend{result: timelineModeFixture()}
	m.timelineState.result = timelineModeFixture()
	m.timelineState.request = timeline.Request{Mode: timeline.ModeDay, Date: "2027-03-14", Format: "json"}
	m.rebuildTimelineRows()
	m.loading = false
	return m
}

func TestNextModeIncludesTimelineWhenAvailable(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := NewBuilder().Build()
	m.mode = modeMeetings
	m.timelineBackend = &timelineModeBackend{}
	updated, _, handled := m.handleGlobalKeys(key('m'))
	require.True(handled)
	assert.Equal(modeTimeline, updated.mode)
}

func TestTimelineViewRendersSharedMarkdownAndSanitizesControlSequences(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	m.timelineState.result.Days[0].Bursts[0].Burst.Snippet = timeline.UntrustedText{Text: "Project update\x1b]52;c;unsafe\x07"}
	m.rebuildTimelineRows()
	view := m.renderView()
	plain := stripANSI(view)
	assert.Contains(plain, "[Timeline]")
	assert.Contains(plain, "Project update")
	assert.NotContains(view, "\x1b]52;")
	require.Len(m.timelineState.entries, 1)
	assert.Equal("msg:7", m.timelineState.entries[0].Entry.AnchorRef)
}

// timelineRelationshipFixture has a wrapped brief, an agenda, two sections of
// entries, and trailing notes, so display rows differ from Markdown lines.
func timelineRelationshipFixture(history int) *timeline.Timeline {
	at := time.Date(2027, 3, 14, 18, 30, 0, 0, time.UTC)
	tl := &timeline.Timeline{
		Mode:     timeline.ModeRelationship,
		Timezone: "UTC",
		Now:      at,
		Window:   timeline.Window{From: "2027-02-01", To: "2027-03-14"},
		Person: &timeline.PersonHeader{
			PersonID: 42, Name: "Example Contact", Address: "contact@example.com", InteractionCount: 12,
			Brief:  &timeline.UntrustedText{Text: strings.Repeat("Works on the harbor survey with the planning group. ", 6)},
			Agenda: []string{"Confirm the survey dates", "Share the draft report"},
		},
		OpenLoops: []timeline.Entry{{
			Kind: "loop", Ref: "conv:5", AnchorRef: "msg:50", Time: at,
			Loop: &timeline.LoopEntry{
				Kind: "reply_owed", Channel: "email", OwedSince: at,
				Person:  timeline.Person{PersonID: 42, Name: "Example Contact"},
				Summary: timeline.UntrustedText{Text: "Survey dates"},
			},
		}},
		Truncated: true,
	}
	for i := range history {
		tl.History = append(tl.History, timeline.Entry{
			Kind: "burst", Ref: fmt.Sprintf("conv:%d", i+100), AnchorRef: fmt.Sprintf("msg:%d", i+100),
			Time: at.Add(-time.Duration(i) * time.Hour),
			Burst: &timeline.BurstEntry{
				Channel: "email", Inbound: 1,
				People:  []timeline.Person{{PersonID: 42, Name: "Example Contact"}},
				Snippet: timeline.UntrustedText{Text: fmt.Sprintf("History item %d", i+1)},
			},
		})
	}
	return tl
}

func timelineBodyLines(m Model) []string {
	lines := strings.Split(stripANSI(m.renderView()), "\n")
	return lines[2 : len(lines)-1]
}

func timelineSelectedLine(t *testing.T, m Model) string {
	t.Helper()
	for _, line := range timelineBodyLines(m) {
		if strings.HasPrefix(line, "▶") {
			return line
		}
	}
	require.Fail(t, "no selected timeline row on screen")
	return ""
}

func TestTimelineViewStylesMarkdownAndKeepsEntrySelectionExact(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := NewBuilder().WithSize(72, 40).Build()
	m.mode = modeTimeline
	m.timelineState.result = timelineRelationshipFixture(3)
	m.rebuildTimelineRows()
	m.loading = false

	lines := strings.Split(stripANSI(m.renderView()), "\n")
	require.Len(lines, m.height)
	assert.Contains(lines[1], "Timeline — Example Contact (UTC)")
	assert.Contains(lines[1], "1/4")
	body := lines[2 : len(lines)-1]
	briefRows := 0
	for _, line := range body {
		trimmed := strings.TrimSpace(line)
		assert.LessOrEqual(lipgloss.Width(line), m.width)
		for _, marker := range []string{"# ", "## ", "### ", "- ", "> "} {
			assert.False(strings.HasPrefix(trimmed, marker), "raw Markdown marker in %q", line)
		}
		if strings.Contains(line, "│ ") {
			briefRows++
		}
	}
	assert.Greater(briefRows, 1, "the brief wraps instead of truncating")
	joined := strings.Join(body, "\n")
	assert.Contains(joined, " Agenda")
	assert.Contains(joined, "• Confirm the survey dates")
	assert.Contains(joined, " Open loops")

	// Wrapping the brief shifts every entry down; selection still tracks it.
	assert.Contains(timelineSelectedLine(t, m), "Survey dates")
	m, _ = sendKey(t, m, key('j'))
	assert.Contains(timelineSelectedLine(t, m), "History item 1")
	m, _ = sendKey(t, m, key('j'))
	assert.Contains(timelineSelectedLine(t, m), "History item 2")
	entry := m.highlightedTimelineEntry()
	require.NotNil(entry)
	assert.Equal("msg:101", entry.AnchorRef)

	narrow, _ := m.handleWindowSize(tea.WindowSizeMsg{Width: 44, Height: 40})
	resized, ok := narrow.(Model)
	require.True(ok)
	assert.Contains(timelineSelectedLine(t, resized), "17:30 [email]", "the second history item stays selected")
	for line := range strings.SplitSeq(stripANSI(resized.renderView()), "\n") {
		assert.LessOrEqual(lipgloss.Width(line), resized.width)
	}
	assert.Equal("↑/↓ │ [/] │ a │ w │ Enter │ Esc │ ?", strings.TrimSpace(stripANSI(resized.timelineFooterView())))

	// Between the narrow and full layouts, optional keys drop out whole.
	medium, _ := m.handleWindowSize(tea.WindowSizeMsg{Width: 72, Height: 40})
	mediumModel, ok := medium.(Model)
	require.True(ok)
	footer := strings.TrimSpace(stripANSI(mediumModel.timelineFooterView()))
	assert.Equal("↑/k │ ↓/j │ [/] day │ a around │ w person │ Enter │ Esc back │ ? help", footer)
}

func TestTimelinePagingMovesSelectionAndEndReachesTrailingNotes(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := NewBuilder().WithSize(100, 20).Build()
	m.mode = modeTimeline
	m.timelineState.result = timelineRelationshipFixture(40)
	m.rebuildTimelineRows()
	m.loading = false
	visible := m.timelineVisibleRows()

	paged, _ := sendKey(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown})
	require.Equal(visible, paged.timelineState.scroll)
	first := paged.timelineState.cursor
	require.Positive(first, "PgDn moves the selection into the new page")
	stepped, _ := sendKey(t, paged, key('j'))
	assert.Equal(first+1, stepped.timelineState.cursor)
	assert.Equal(paged.timelineState.scroll, stepped.timelineState.scroll, "the next move continues from the new page")

	back, _ := sendKey(t, stepped, tea.KeyPressMsg{Code: tea.KeyPgUp})
	assert.Equal(0, back.timelineState.scroll)
	assert.Less(back.timelineState.cursor, stepped.timelineState.cursor)
	stepped, _ = sendKey(t, back, key('k'))
	assert.Equal(0, stepped.timelineState.scroll)

	end, _ := sendKey(t, m, key('G'))
	assert.Equal(len(end.timelineState.entries)-1, end.timelineState.cursor)
	assert.Contains(strings.Join(timelineBodyLines(end), "\n"), "Results capped to per-section limits")
	assert.Contains(timelineSelectedLine(t, end), "History item 40")

	home, _ := sendKey(t, end, keyHome())
	assert.Equal(0, home.timelineState.cursor)
	assert.Equal(0, home.timelineState.scroll)
}

func TestTimelineViewFitsTerminalHeightWithPopulatedLinesAndStatus(t *testing.T) {
	at := time.Date(2027, 3, 14, 8, 30, 0, 0, time.UTC)
	bursts := make([]timeline.Entry, 35)
	for i := range bursts {
		bursts[i] = timeline.Entry{
			Kind: "burst", Ref: fmt.Sprintf("conv:%d", i+1), AnchorRef: fmt.Sprintf("msg:%d", i+1),
			Time: at.Add(time.Duration(i) * time.Minute),
			Burst: &timeline.BurstEntry{
				Channel: "email", Inbound: 1,
				People:  []timeline.Person{{Name: fmt.Sprintf("Person %d", i+1)}},
				Snippet: timeline.UntrustedText{Text: fmt.Sprintf("Timeline item %d", i+1)},
			},
		}
	}
	for _, tc := range []struct {
		name    string
		loading bool
		err     error
		reader  timelineReader
		want    string
	}{
		{"populated list", false, nil, timelineReaderNone, "Timeline item 1"},
		{"populated list loading", true, nil, timelineReaderNone, "Loading timeline..."},
		{"populated list loading and error", true, errors.New("daemon unavailable"), timelineReaderNone, "daemon unavailable"},
		{"reader error", false, errors.New("reader unavailable"), timelineReaderMessage, "reader unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			m := timelineModeModel()
			m.timelineState.result.Days[0].Bursts = bursts
			m.rebuildTimelineRows()
			m.timelineState.loading = tc.loading
			m.timelineState.err = tc.err
			m.timelineState.reader = tc.reader
			if tc.reader == timelineReaderMessage {
				m.messageDetail = nil
			}
			plain := stripANSI(m.renderView())
			renderedLines := strings.Split(plain, "\n")
			assert.Len(renderedLines, m.height, "the view fills the terminal exactly")
			assert.Contains(renderedLines[0], "[Timeline]")
			assert.Contains(renderedLines[1], "Timeline 2027-03-14")
			assert.Contains(renderedLines[len(renderedLines)-1], "Esc back")
			assert.Contains(plain, tc.want)
			if tc.reader == timelineReaderNone {
				assert.Contains(renderedLines[1], "1/35")
			}
		})
	}
}

func TestTimelineReentryRefreshesDefaultDayAndKeepsPinnedViews(t *testing.T) {
	for _, tc := range []struct {
		name   string
		req    timeline.Request
		reload bool
	}{
		{"default", timeline.Request{Mode: timeline.ModeDay}, true},
		{"date", timeline.Request{Mode: timeline.ModeDay, Date: "2026-10-22"}, false},
		{"relationship", timeline.Request{Mode: timeline.ModeRelationship, With: "person:42"}, false},
		{"anchor", timeline.Request{Mode: timeline.ModeAnchor, Around: "msg:7"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			m := timelineModeModel()
			defer m.cancelTimelineRequest()
			m.timelineState.request = tc.req
			m.timelineState.history = []timelineNavigation{{result: timelineModeFixture()}}
			cmd := m.activateTimeline()
			assert.Equal(tc.reload, cmd != nil)
			if tc.reload {
				assert.Empty(m.timelineState.history)
			} else {
				assert.Len(m.timelineState.history, 1)
			}
		})
	}
}

func TestTimelineKeysSwitchToAroundAndRelationship(t *testing.T) {
	for _, tc := range []struct {
		key          rune
		mode         timeline.Mode
		around, with string
	}{
		{key: 'a', mode: timeline.ModeAnchor, around: "msg:7"},
		{key: 'w', mode: timeline.ModeRelationship, with: "person:42"},
	} {
		t.Run(string(tc.key), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			m := timelineModeModel()
			updated, cmd := sendKey(t, m, key(tc.key))
			defer updated.cancelTimelineRequest()
			require.NotNil(cmd)
			assert.Equal(tc.mode, updated.timelineState.pending.Mode)
			assert.Empty(updated.timelineState.pending.Date)
			assert.Equal(tc.around, updated.timelineState.pending.Around)
			assert.Equal(tc.with, updated.timelineState.pending.With)
			assert.Equal("json", updated.timelineState.pending.Format)
			returned, _ := sendKey(t, updated, keyEsc())
			assert.Same(m.timelineState.result, returned.timelineState.result)
			assert.Equal(m.timelineState.request, returned.timelineState.request)
		})
	}
}

func TestTimelineRelationshipKeyUsesFirstUsablePersonReference(t *testing.T) {
	for _, tc := range []struct {
		name   string
		people []timeline.Person
		want   string
	}{
		{"person id", []timeline.Person{{Name: "Unresolved"}, {PersonID: 9, ParticipantID: 10, Address: "nine@example.com"}}, "person:9"},
		{"participant id", []timeline.Person{{Name: "Unresolved"}, {ParticipantID: 10, Address: "ten@example.com"}}, "participant:10"},
		{"attendee address", []timeline.Person{{Name: "Unresolved"}, {Name: "Attendee", Address: " attendee@example.com "}}, "attendee@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := timelineModeModel()
			m.timelineState.result.Days[0].Bursts[0].Burst.People = tc.people
			m.rebuildTimelineRows()
			updated, cmd := sendKey(t, m, key('w'))
			defer updated.cancelTimelineRequest()
			require.NotNil(t, cmd)
			assert.Equal(t, timeline.ModeRelationship, updated.timelineState.pending.Mode)
			assert.Equal(t, tc.want, updated.timelineState.pending.With)
		})
	}
}

func TestTimelineMeetingAttendeeOpensPersonTimelineByAddress(t *testing.T) {
	m := timelineModeModel()
	m.timelineState.result.Days[0].Bursts = nil
	m.timelineState.result.Days[0].Meetings = []timeline.Entry{{
		Kind: "meeting", Ref: "evt:42@20270314T083000Z", AnchorRef: "evt:42@20270314T083000Z",
		Time: m.timelineState.result.Now,
		Meeting: &timeline.MeetingEntry{
			Title:     timeline.UntrustedText{Text: "Planning"},
			Attendees: []timeline.Person{{Name: "Attendee", Address: "attendee@example.com"}},
		},
	}}
	m.rebuildTimelineRows()
	updated, cmd := sendKey(t, m, key('w'))
	defer updated.cancelTimelineRequest()
	require.NotNil(t, cmd)
	assert.Equal(t, "attendee@example.com", updated.timelineState.pending.With)
}

func TestTimelineKeysReportWhenTheyCannotAct(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    rune
		mutate func(*timeline.Entry)
		notice string
	}{
		{"w without a usable person", 'w', func(e *timeline.Entry) { e.Burst.People = []timeline.Person{{Name: "Unresolved"}} }, "No person on this entry"},
		{"w without people", 'w', func(e *timeline.Entry) { e.Burst.People = nil }, "No person on this entry"},
		{"a without an anchor", 'a', func(e *timeline.Entry) { e.AnchorRef = "" }, "No entry to center on"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			m := timelineModeModel()
			tc.mutate(&m.timelineState.result.Days[0].Bursts[0])
			m.rebuildTimelineRows()
			backend, ok := m.timelineBackend.(*timelineModeBackend)
			require.True(t, ok)
			updated, _ := sendKey(t, m, key(tc.key))
			assert.False(updated.timelineState.loading)
			assert.Empty(backend.requests)
			assert.Equal(m.timelineState.request, updated.timelineState.request)
			lines := strings.Split(stripANSI(updated.renderView()), "\n")
			assert.Contains(lines[len(lines)-2], tc.notice)
		})
	}
}

func TestTimelineTodayKeyRequestsTheDefaultDay(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	m.timelineState.result.Mode = timeline.ModeRelationship
	m.timelineState.request = timeline.Request{Mode: timeline.ModeRelationship, With: "person:42", Format: "json"}
	updated, cmd := sendKey(t, m, key('t'))
	defer updated.cancelTimelineRequest()
	require.NotNil(cmd)
	assert.Equal(timeline.Request{Mode: timeline.ModeDay, Format: "json"}, updated.timelineState.pending)
}

func TestTimelineAroundViewOpensOnItsAnchorEntry(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	around := timelineRelationshipFixture(30)
	around.Mode = timeline.ModeAnchor
	around.Person, around.OpenLoops = nil, nil
	around.History[24].Anchor = true
	backend, ok := m.timelineBackend.(*timelineModeBackend)
	require.True(ok)
	backend.result = around
	loading, cmd := sendKey(t, m, key('a'))
	require.NotNil(cmd)
	loaded := sendMsg(t, loading, cmd())
	assert.Equal(24, loaded.timelineState.cursor)
	assert.Contains(timelineSelectedLine(t, loaded), "[anchor]")
}

func TestTimelineDaySteppingUsesAllDayMeetingCalendarDate(t *testing.T) {
	// Midnight UTC on the 14th is still the 13th in Vancouver; the all-day
	// meeting belongs to the 14th regardless.
	allDay := timeline.Entry{
		Kind: "meeting", Ref: "evt:42@20270314", AnchorRef: "evt:42@20270314",
		Time: time.Date(2027, 3, 14, 0, 0, 0, 0, time.UTC),
		Meeting: &timeline.MeetingEntry{
			Title: timeline.UntrustedText{Text: "Offsite"}, AllDay: true,
			StartDate: "2027-03-14", EndDate: "2027-03-15",
		},
	}
	timed := allDay
	timed.Meeting = &timeline.MeetingEntry{Title: timeline.UntrustedText{Text: "Late call"}}
	for _, tc := range []struct {
		name           string
		mode           timeline.Mode
		entry          timeline.Entry
		previous, next string
	}{
		{"relationship all-day", timeline.ModeRelationship, allDay, "2027-03-13", "2027-03-15"},
		{"relationship timed", timeline.ModeRelationship, timed, "2027-03-12", "2027-03-14"},
		{"anchor all-day", timeline.ModeAnchor, allDay, "2027-03-13", "2027-03-15"},
		{"anchor timed", timeline.ModeAnchor, timed, "2027-03-12", "2027-03-14"},
	} {
		for _, step := range []struct {
			key  rune
			date string
		}{{'[', tc.previous}, {']', tc.next}} {
			t.Run(tc.name+string(step.key), func(t *testing.T) {
				require := require.New(t)
				m := timelineModeModel()
				result := m.timelineState.result
				result.Mode, result.Days = tc.mode, nil
				result.Window = timeline.Window{From: "2027-02-11", To: "2027-04-14"}
				entry := tc.entry
				if tc.mode == timeline.ModeAnchor {
					entry.Anchor = true
					result.Anchor = &timeline.Anchor{Ref: entry.Ref, Kind: "meeting", Time: entry.Time}
				}
				result.History = []timeline.Entry{entry}
				m.rebuildTimelineRows()
				updated, cmd := sendKey(t, m, key(step.key))
				require.NotNil(cmd)
				defer updated.cancelTimelineRequest()
				assert.Equal(t, timeline.Request{Mode: timeline.ModeDay, Date: step.date, Format: "json"}, updated.timelineState.pending)
			})
		}
	}
}

func TestTimelineDaySteppingUsesViewSubject(t *testing.T) {
	for _, tc := range []struct {
		name           string
		mode           timeline.Mode
		from, to       string
		empty          bool
		previous, next string
		zone           string
	}{
		{"day", timeline.ModeDay, "2027-03-14", "2027-03-14", false, "2027-03-13", "2027-03-15", "UTC"},
		{"multi-day", timeline.ModeDay, "2027-03-13", "2027-03-14", false, "2027-03-12", "2027-03-15", "UTC"},
		{"anchor", timeline.ModeAnchor, "2027-02-11", "2027-04-14", false, "2027-03-15", "2027-03-17", "UTC"},
		{"relationship", timeline.ModeRelationship, "2027-02-11", "2027-04-14", false, "2027-03-13", "2027-03-15", "UTC"},
		{"empty relationship", timeline.ModeRelationship, "2027-03-12", "2027-03-14", true, "2027-03-11", "2027-03-15", "UTC"},
		{"skipped midnight", timeline.ModeDay, "2026-09-06", "2026-09-06", false, "2026-09-05", "2026-09-07", "America/Santiago"},
	} {
		for _, step := range []struct {
			key  rune
			date string
		}{{'[', tc.previous}, {']', tc.next}} {
			t.Run(tc.name+string(step.key), func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				m := timelineModeModel()
				m.timelineState.result.Timezone = tc.zone
				m.timelineState.result.Mode = tc.mode
				m.timelineState.result.Window = timeline.Window{From: tc.from, To: tc.to}
				if tc.mode != timeline.ModeDay && !tc.empty {
					m.timelineState.result.History = m.timelineState.result.Days[0].Bursts
					m.timelineState.result.Days = nil
					if tc.mode == timeline.ModeAnchor {
						m.timelineState.result.Anchor = &timeline.Anchor{Time: time.Date(2027, 3, 16, 8, 30, 0, 0, time.UTC)}
					}
				}
				if tc.empty {
					m.timelineState.result.Days = nil
				}
				m.rebuildTimelineRows()
				updated, cmd := sendKey(t, m, key(step.key))
				require.NotNil(cmd)
				defer updated.cancelTimelineRequest()
				assert.Equal(timeline.ModeDay, updated.timelineState.pending.Mode)
				assert.Equal(step.date, updated.timelineState.pending.Date)
				assert.Empty(updated.timelineState.pending.Around)
				assert.Empty(updated.timelineState.pending.With)
			})
		}
	}
}

func TestTimelineCancelsAndDiscardsStaleResults(t *testing.T) {
	for _, action := range []string{"supersede", "mode exit", "Esc"} {
		t.Run(action, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			m := timelineModeModel()
			originalRequest, originalResult := m.timelineState.request, m.timelineState.result
			backend, ok := m.timelineBackend.(*timelineModeBackend)
			require.True(ok)
			first := m.startTimelineRequest(timeline.Request{Mode: timeline.ModeDay, Date: "2027-03-13"}, true)
			require.NotNil(first)
			late, ok := first().(timelineLoadedMsg)
			require.True(ok)
			switch action {
			case "supersede":
				second := m.startTimelineRequest(timeline.Request{Mode: timeline.ModeDay, Date: "2027-03-15"}, true)
				require.NotNil(second)
				defer m.cancelTimelineRequest()
				require.ErrorIs(backend.contexts[0].Err(), context.Canceled)
				m = sendMsg(t, m, late)
				assert.True(m.timelineState.loading)
				assert.Equal("2027-03-15", m.timelineState.pending.Date)
				m = sendMsg(t, m, second())
				assert.False(m.timelineState.loading)
				assert.Equal(backend.result, m.timelineState.result)
			case "mode exit":
				m.engine = &querytest.MockEngine{}
				away, _ := sendKey(t, m, key('m'))
				require.Equal(modeEmail, away.mode)
				require.ErrorIs(backend.contexts[0].Err(), context.Canceled)
				assert.False(away.timelineState.loading)
				before := away.timelineState.result
				away = sendMsg(t, away, late)
				assert.Same(before, away.timelineState.result)
			case "Esc":
				m, _ = sendKey(t, m, keyEsc())
				require.ErrorIs(backend.contexts[0].Err(), context.Canceled)
				assert.Same(originalResult, m.timelineState.result)
				assert.Equal(originalRequest, m.timelineState.request)
				assert.False(m.timelineState.loading)
				m = sendMsg(t, m, late)
				assert.Same(originalResult, m.timelineState.result)
			}
		})
	}
}

func TestTimelineReadersPreserveOtherModesAndOpenExactTargets(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	emailDetail := &query.MessageDetail{ID: 100, Subject: "Email reader"}
	m.parkedMessageReaders[modeEmail] = messageReaderState{messageDetail: emailDetail, detailScroll: 4, detailSearchQuery: "saved"}
	m.timelineState.result.Days[0].Bursts[0].Open = []timeline.Open{
		{Tool: "list_messages", Args: map[string]any{"conversation_id": jsontext.Value("7")}},
		{Tool: "get_message", Args: map[string]any{"id": jsontext.Value("9007199254740993")}},
	}
	m.rebuildTimelineRows()
	opened, cmd := sendKey(t, m, keyEnter())
	require.NotNil(cmd)
	assert.Equal(timelineReaderMessage, opened.timelineState.reader)
	assert.Equal(int64(9007199254740993), opened.timelineState.readerID)

	loaded := sendMsg(t, opened, timelineReaderLoadedMsg{
		requestID:  opened.timelineState.requestID,
		generation: opened.presentationGeneration,
		detail:     &query.MessageDetail{ID: 9007199254740993, Subject: "Timeline reader"},
	})
	require.NotNil(loaded.messageDetail)
	assert.Contains(stripANSI(loaded.renderView()), "Timeline reader")

	back, _ := sendKey(t, loaded, keyEsc())
	assert.Equal(timelineReaderNone, back.timelineState.reader)
	email, _, handled := back.handleGlobalKeys(key('m'))
	require.True(handled)
	assert.Same(emailDetail, email.messageDetail)
	assert.Equal(4, email.detailScroll)
	assert.Equal("saved", email.detailSearchQuery)
}

func TestTimelineMeetingReaderOpensTranscriptAndFallsBackToEventMessage(t *testing.T) {
	t.Run("linked transcript", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		detail := &query.MessageDetail{ID: 55, Subject: "Planning", BodyText: "First line\n\nneedle in transcript"}
		m := NewBuilder().WithDetail(detail).WithSize(100, 24).Build()
		m.mode = modeTimeline
		m.timelineBackend = &timelineModeBackend{}
		m.timelineState.result = timelineModeFixture()
		m.timelineState.result.Days[0].Bursts = nil
		m.timelineState.result.Days[0].Meetings = []timeline.Entry{{
			Kind: "meeting", Ref: "evt:42@20270314T083000Z", AnchorRef: "evt:42@20270314T083000Z",
			Time: m.timelineState.result.Now,
			Meeting: &timeline.MeetingEntry{
				Title:               timeline.UntrustedText{Text: "Planning"},
				LinkedTranscriptIDs: []int64{55},
			},
			Open: []timeline.Open{
				{Tool: "get_meeting_record", Args: map[string]any{"ref": "evt:42@20270314T083000Z"}},
				{Tool: "get_message", Args: map[string]any{"id": jsontext.Value("55")}},
			},
		}}
		m.rebuildTimelineRows()

		parked := &query.MessageDetail{ID: 200, Subject: "Parked Meetings reader"}
		m.meetingState.level = meetingLevelDetail
		m.meetingState.detail = parked
		m.meetingState.detailScroll = 3
		before := m.meetingState

		opened, cmd := sendKey(t, m, keyEnter())
		require.NotNil(cmd)
		assert.Equal(timelineReaderMeeting, opened.timelineState.reader)
		loaded := sendMsg(t, opened, cmd())
		require.NotNil(loaded.timelineState.meeting.detail)
		assert.Contains(stripANSI(loaded.renderView()), "needle in transcript")

		searching, _ := sendKey(t, loaded, key('/'))
		assert.True(searching.timelineState.meeting.detailSearchActive)
		for _, r := range "needle" {
			searching, _ = sendKey(t, searching, key(r))
		}
		matched, _ := sendKey(t, searching, keyEnter())
		assert.Equal("needle", matched.timelineState.meeting.detailSearchQuery)
		assert.NotEmpty(matched.timelineState.meeting.detailSearchMatches)

		back, _ := sendKey(t, matched, keyEsc())
		assert.Equal(timelineReaderNone, back.timelineState.reader)
		assert.Equal(before, back.meetingState)
		assert.Same(parked, back.meetingState.detail)
	})

	t.Run("unlinked calendar event message", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		detail := &query.MessageDetail{ID: 42, Subject: "Archived calendar invite"}
		m := NewBuilder().WithDetail(detail).WithSize(100, 24).Build()
		m.mode = modeTimeline
		m.timelineBackend = &timelineModeBackend{}
		m.timelineState.result = timelineModeFixture()
		m.timelineState.result.Days[0].Bursts = nil
		m.timelineState.result.Days[0].Meetings = []timeline.Entry{{
			Kind: "meeting", Ref: "evt:42@20270314T083000Z", AnchorRef: "evt:42@20270314T083000Z",
			Time:    m.timelineState.result.Now,
			Meeting: &timeline.MeetingEntry{Title: timeline.UntrustedText{Text: "Archived calendar invite"}},
			Open:    []timeline.Open{{Tool: "get_meeting_record", Args: map[string]any{"ref": "evt:42@20270314T083000Z"}}},
		}}
		m.rebuildTimelineRows()

		opened, cmd := sendKey(t, m, keyEnter())
		require.NotNil(cmd)
		assert.Equal(timelineReaderMessage, opened.timelineState.reader)
		assert.Equal(int64(42), opened.timelineState.readerID)
		loaded := sendMsg(t, opened, cmd())
		require.NotNil(loaded.messageDetail)
		assert.Contains(stripANSI(loaded.renderView()), "Archived calendar invite")
	})
}

func TestTimelineRefreshFailureRestoresResultAndHistoryCapsAtTwenty(t *testing.T) {
	t.Run("refresh failure escape restores result", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		m := timelineModeModel()
		original := m.timelineState.result
		m.timelineState.scroll = 1
		refreshed, cmd := sendKey(t, m, key('r'))
		defer refreshed.cancelTimelineRequest()
		require.NotNil(cmd)
		msg, ok := cmd().(timelineLoadedMsg)
		require.True(ok)
		msg.result, msg.err = nil, errors.New("daemon temporarily unavailable")
		refreshed = sendMsg(t, refreshed, msg)
		assert.Contains(stripANSI(refreshed.renderView()), "daemon temporarily unavailable")
		restored, _ := sendKey(t, refreshed, keyEsc())
		require.NoError(restored.timelineState.err)
		assert.Same(original, restored.timelineState.result)
		assert.Equal(1, restored.timelineState.scroll)
	})

	t.Run("initial load cancellation is visible", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		m := timelineModeModel()
		defer m.cancelTimelineRequest()
		m.timelineState.result = nil
		cmd := m.startTimelineRequest(timeline.Request{Mode: timeline.ModeDay}, false)
		require.NotNil(cmd)
		m, _ = sendKey(t, m, keyEsc())
		assert.Contains(strings.ToLower(stripANSI(m.renderView())), "cancelled")
		retry, cmd := sendKey(t, m, key('r'))
		defer retry.cancelTimelineRequest()
		require.NotNil(cmd)
		assert.True(retry.timelineState.loading)
	})

	t.Run("history caps at twenty", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		m := timelineModeModel()
		for i := range 25 {
			req := timeline.Request{Mode: timeline.ModeDay, Date: fmt.Sprintf("2027-03-%02d", (i%28)+1)}
			cmd := m.startTimelineRequest(req, true)
			require.NotNil(cmd)
			m = sendMsg(t, m, cmd())
		}
		assert.Len(m.timelineState.history, timelineHistoryLimit)
	})
}

func TestTimelineResumedLoadAfterModeSwitchPreservesHistoryForEsc(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	m.engine = &querytest.MockEngine{}
	original := m.timelineState.result
	originalRequest := m.timelineState.request
	nextResult := timelineModeFixture()
	nextResult.Window = timeline.Window{From: "2027-03-15", To: "2027-03-15"}
	nextResult.Days[0].Date = "2027-03-15"
	backend, ok := m.timelineBackend.(*timelineModeBackend)
	require.True(ok)
	backend.result = nextResult

	// Step to the next day, then leave Timeline before the load completes.
	m, cmd := sendKey(t, m, key(']'))
	require.NotNil(cmd)
	assert.True(m.timelineState.remember)
	away, _ := sendKey(t, m, key('m'))
	require.Equal(modeEmail, away.mode)

	// Return to Timeline (Email -> Meetings -> Timeline) to resume the interrupted load.
	meetings, _ := sendKey(t, away, key('m'))
	require.Equal(modeMeetings, meetings.mode)
	resumed, resumeCmd := sendKey(t, meetings, key('m'))
	require.Equal(modeTimeline, resumed.mode)
	require.NotNil(resumeCmd)
	defer resumed.cancelTimelineRequest()
	loaded := sendMsg(t, resumed, resumeCmd())
	assert.Same(nextResult, loaded.timelineState.result)
	assert.Equal("2027-03-15", loaded.timelineState.request.Date)
	require.Len(loaded.timelineState.history, 1)

	// Esc must restore the view that was on screen before stepping days.
	restored, _ := sendKey(t, loaded, keyEsc())
	assert.Same(original, restored.timelineState.result)
	assert.Equal(originalRequest, restored.timelineState.request)
	assert.Empty(restored.timelineState.history)
}

func TestTimelineReaderKeepsLocalNavigationKeys(t *testing.T) {
	for _, reader := range []timelineReader{timelineReaderMessage, timelineReaderMeeting} {
		for _, k := range []rune{'a', 'w', '[', ']'} {
			t.Run(fmt.Sprintf("%d/%c", reader, k), func(t *testing.T) {
				m := timelineModeModel()
				m.timelineState.reader = reader
				updated, cmd := sendKey(t, m, key(k))
				defer updated.cancelTimelineRequest()
				assert.Nil(t, cmd)
				assert.Equal(t, reader, updated.timelineState.reader)
				assert.Equal(t, m.timelineState.request, updated.timelineState.request)
			})
		}
	}
}

func TestTimelineDayStepsContinueFromTheDayStillLoading(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	m := timelineModeModel()
	m.timelineState.result.Window = timeline.Window{From: "2027-03-13", To: "2027-03-14"}
	shown := m.timelineState.result

	// Neither load completes between presses.
	m, cmd := sendKey(t, m, key(']'))
	require.NotNil(cmd)
	require.Equal("2027-03-15", m.timelineState.pending.Date)
	m, cmd = sendKey(t, m, key(']'))
	require.NotNil(cmd)
	assert.Equal("2027-03-16", m.timelineState.pending.Date, "a second press moves one more day")
	m, cmd = sendKey(t, m, key('['))
	require.NotNil(cmd)
	defer m.cancelTimelineRequest()
	assert.Equal("2027-03-15", m.timelineState.pending.Date, "reversing steps back from the day being loaded")
	assert.Same(shown, m.timelineState.result)

	// Once the day arrives, steps use it; a view of several days steps past its edge.
	loaded := sendMsg(t, m, cmd())
	require.False(loaded.timelineState.needsLoad)
	loaded.timelineState.result = timelineModeFixture()
	loaded.timelineState.result.Window = timeline.Window{From: "2027-03-13", To: "2027-03-14"}
	next, cmd := sendKey(t, loaded, key('['))
	require.NotNil(cmd)
	defer next.cancelTimelineRequest()
	assert.Equal("2027-03-12", next.timelineState.pending.Date)
}

func TestTimelineRetriesAReadRefusedByARebuild(t *testing.T) {
	for _, background := range []bool{false, true} {
		name := "initial load"
		if background {
			name = "background refresh"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := timelineModeModel()
				var msg timelineLoadedMsg
				if background {
					m.timelineState.request = timeline.Request{Date: "2027-03-14"}
					cmd := m.startTimelineRequest(timeline.Request{Date: "2027-03-13"}, true)
					require.NotNil(t, cmd)
					next, _ := m.Update(timelineLoadedMsg{requestID: m.timelineState.requestID, generation: m.presentationGeneration, err: errors.New("date unavailable")})
					var ok bool
					m, ok = next.(Model)
					require.True(t, ok)
					next, _ = m.pollTimeline()
					m, ok = next.(Model)
					require.True(t, ok)
					msg = timelineLoadedMsg{poll: m.timelineState.poll, fetched: true, requestID: m.timelineState.requestID, err: timeline.ErrActivityRebuildRequired}
				} else {
					m.timelineState.result = nil
					m.timelineState.request = timeline.Request{}
					m.activateTimeline()
					msg = timelineLoadedMsg{err: fmt.Errorf("API error (503): %w", timeline.ErrActivityRebuildRequired), requestID: m.timelineState.requestID, generation: m.presentationGeneration}
				}
				next, poll := m.Update(msg)
				require.NotNil(t, poll)
				updated, ok := next.(Model)
				require.True(t, ok)
				next, load := updated.Update(poll())
				require.NotNil(t, load)
				updated, ok = next.(Model)
				require.True(t, ok)
				defer updated.cancelTimelineRequest()
				if background {
					assert.Equal(t, "2027-03-14", updated.timelineState.pending.Date)
					assert.False(t, updated.timelineState.remember)
					next, poll = updated.Update(timelineLoadedMsg{requestID: updated.timelineState.requestID, generation: updated.presentationGeneration, err: errors.New("daemon unavailable")})
					updated, ok = next.(Model)
					require.True(t, ok)
					require.NotNil(t, poll)
					next, refresh := updated.Update(poll())
					require.NotNil(t, refresh)
					updated, ok = next.(Model)
					require.True(t, ok)
					next, _ = updated.Update(refresh())
					updated, ok = next.(Model)
					require.True(t, ok)
					assert.NoError(t, updated.timelineState.err)
				} else {
					assert.True(t, updated.timelineState.loading)
					assert.NoError(t, updated.timelineState.err)
				}
			})
		})
	}
}

func TestTimelineRefreshesAfterImport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &timelineModeBackend{result: timelineModeFixture()}
		m := timelineModeModel()
		m.timelineBackend, m.timelineState.result = backend, nil
		m.timelineState.request = timeline.Request{}
		defer m.cancelTimelineRequest()
		step := func(cmd tea.Cmd) tea.Cmd {
			t.Helper()
			require.NotNil(t, cmd)
			next, following := m.Update(cmd())
			updated, ok := next.(Model)
			require.True(t, ok)
			m = updated
			return following
		}
		poll := step(m.activateTimeline())
		imported := timelineModeFixture()
		newer := imported.Days[0].Bursts[0]
		newer.Ref = "conv:8"
		imported.Days[0].Bursts = []timeline.Entry{newer, imported.Days[0].Bursts[0]}
		backend.result = imported
		step(step(poll))
		assert.Len(t, m.timelineState.entries, 2)
		assert.False(t, m.loading)
	})
}

func TestTimelineBackgroundRefreshFailureKeepsResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := timelineModeModel()
		m.timelineState.result.ActivityPending = true
		shown := m.timelineState.result
		m.timelineState.poll = 1
		err := errors.New("daemon unavailable")
		next, poll := m.Update(timelineLoadedMsg{poll: 1, fetched: true, requestID: m.timelineState.requestID, err: err})
		updated, ok := next.(Model)
		require.True(t, ok)
		assert.Same(t, shown, updated.timelineState.result)
		assert.Contains(t, updated.renderTimelineView(), "daemon unavailable")
		require.NotNil(t, poll)
		next, retry := updated.Update(poll())
		require.NotNil(t, retry)
		updated, ok = next.(Model)
		require.True(t, ok)
		assert.Equal(t, err, updated.timelineState.err)
		next, _ = updated.Update(retry())
		updated, ok = next.(Model)
		require.True(t, ok)
		backend, ok := updated.timelineBackend.(*timelineModeBackend)
		require.True(t, ok)
		assert.Len(t, backend.requests, 1)
		assert.NoError(t, updated.timelineState.err)
	})
}

func TestTimelineFailedDateNavigationKeepsErrorAndStepsFromShownDate(t *testing.T) {
	m := timelineModeModel()
	m.timelineState.poll = 1
	cmd := m.startTimelineRequest(timeline.Request{Mode: timeline.ModeDay, Date: "2027-03-13"}, true)
	require.NotNil(t, cmd)
	next, poll := m.Update(timelineLoadedMsg{requestID: m.timelineState.requestID, generation: m.presentationGeneration, err: errors.New("date unavailable")})
	updated, ok := next.(Model)
	require.True(t, ok)
	assert.Nil(t, poll)
	assert.Contains(t, updated.renderTimelineView(), "date unavailable")
	date, ok := updated.timelineStepBase(true)
	assert.True(t, ok)
	assert.Equal(t, "2027-03-14", date)
	next, _ = updated.Update(timelineLoadedMsg{poll: 1, fetched: true, requestID: updated.timelineState.requestID, result: timelineModeFixture()})
	updated, ok = next.(Model)
	require.True(t, ok)
	assert.Contains(t, updated.renderTimelineView(), "date unavailable")
}

func TestTimelineRestoredViewRestartsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := timelineModeModel()
		m.timelineState.history = []timelineNavigation{{result: timelineModeFixture()}}
		m.timelineState.result = timelineModeFixture()
		_, cmd := m.handleTimelineKeyPress(tea.KeyPressMsg{Code: tea.KeyEscape})
		require.NotNil(t, cmd)
		msg, ok := cmd().(timelineLoadedMsg)
		require.True(t, ok)
		assert.NotZero(t, msg.poll)
	})
}

func TestTimelineCanceledRebuildRetryRestartsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := timelineModeModel()
		shown := m.timelineState.result
		m.timelineState.poll = 1
		next, poll := m.Update(timelineLoadedMsg{poll: 1, fetched: true, requestID: m.timelineState.requestID, err: timeline.ErrActivityRebuildRequired})
		m, ok := next.(Model)
		require.True(t, ok)
		require.NotNil(t, poll)
		next, retry := m.Update(poll())
		m, ok = next.(Model)
		require.True(t, ok)
		require.NotNil(t, retry)
		require.True(t, m.timelineState.loading)
		late := retry()
		m, poll = sendKey(t, m, keyEsc())
		assert.Same(t, shown, m.timelineState.result)
		require.NotNil(t, poll)
		next, _ = m.Update(late)
		m, ok = next.(Model)
		require.True(t, ok)
		assert.Same(t, shown, m.timelineState.result)
		next, refresh := m.Update(poll())
		m, ok = next.(Model)
		require.True(t, ok)
		require.NotNil(t, refresh)
		next, _ = m.Update(refresh())
		m, ok = next.(Model)
		require.True(t, ok)
		backend, ok := m.timelineBackend.(*timelineModeBackend)
		require.True(t, ok)
		assert.Same(t, backend.result, m.timelineState.result)
	})
}

func TestTimelineRefreshKeepsTheHighlightedRowWhenARefRepeats(t *testing.T) {
	message := timeline.Entry{
		Kind: "message", Ref: "msg:7",
		Message: &timeline.MessageEntry{Channel: "email", Subject: "Project update"},
	}
	loop := timeline.Entry{Kind: "loop", Ref: "msg:7", Loop: &timeline.LoopEntry{Kind: "reply_owed", Channel: "email"}}
	result := &timeline.Timeline{
		Mode: timeline.ModeRelationship, Timezone: "UTC",
		OpenLoops: []timeline.Entry{loop}, History: []timeline.Entry{message},
	}
	m := timelineModeModel()
	m.timelineState.result = result
	m.rebuildTimelineRows()
	require.Len(t, m.timelineState.entries, 2)
	m.timelineState.cursor = 1

	newer := timeline.Entry{Kind: "loop", Ref: "msg:8", Loop: &timeline.LoopEntry{Kind: "reply_owed", Channel: "email"}}
	refreshed := *result
	refreshed.OpenLoops = []timeline.Entry{newer, loop}
	m.applyTimelineRefresh(&refreshed)

	assert.Equal(t, "message", m.highlightedTimelineEntry().Kind)
	assert.Equal(t, "msg:7", m.highlightedTimelineEntry().Ref)
}
