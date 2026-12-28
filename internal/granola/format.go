package granola

import (
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetingarchive"
)

// buildBody renders the single body_text shared by FTS and embeddings:
// title, time range, attendee DISPLAY NAMES, the AI summary, and the
// transcript. Raw attendee email addresses are deliberately excluded — they
// reach FTS via the toAddrs column only (calsync precedent).
func buildBody(n *Note, loc *time.Location) string {
	var b strings.Builder
	writeLine := func(s string) {
		if s != "" {
			b.WriteString(s)
			b.WriteString("\n")
		}
	}
	writeLine(noteTitle(n, loc))
	writeLine(whenLine(n))

	var names []string
	for _, a := range n.Attendees {
		if a.Name != "" {
			names = append(names, a.Name)
		}
	}
	if len(names) > 0 {
		writeLine("Attendees: " + strings.Join(names, ", "))
	}

	summary := n.SummaryMarkdown
	if summary == "" {
		summary = n.SummaryText
	}
	if summary != "" {
		b.WriteString("\n")
		writeLine(strings.TrimSpace(summary))
	}

	if len(n.Transcript) > 0 {
		b.WriteString("\nTranscript:\n")
		base := transcriptStartTime(n)
		for _, seg := range n.Transcript {
			offset, speaker := seg.StartTime.Sub(base), speakerLabel(seg.Speaker)
			writeLine(meetingarchive.FormatTranscriptLine(offset, speaker, seg.Text))
		}
	}
	return strings.TrimSpace(b.String())
}

// noteTitle picks the display/subject title: the note's own title, then the
// calendar event's, then a date-derived fallback so the row is never blank.
func noteTitle(n *Note, loc *time.Location) string {
	if n.Title != "" {
		return n.Title
	}
	if n.CalendarEvent != nil && n.CalendarEvent.EventTitle != "" {
		return n.CalendarEvent.EventTitle
	}
	if t := noteStartIn(n, loc); !t.IsZero() {
		return "Meeting on " + t.In(loc).Format("2006-01-02")
	}
	return "Meeting"
}

// noteStartTime is the universal time axis: scheduled start, then the first
// transcript utterance, then note creation.
func noteStartTime(n *Note) time.Time {
	if n.CalendarEvent != nil && !n.CalendarEvent.ScheduledStartTime.IsZero() {
		return n.CalendarEvent.ScheduledStartTime
	}
	return transcriptStartTime(n)
}

// transcriptStartTime returns the first usable transcript timestamp. Granola
// can omit timestamps on leading or all segments, so note creation is the
// stable fallback for both message dating and transcript-relative offsets.
func transcriptStartTime(n *Note) time.Time {
	for _, segment := range n.Transcript {
		if !segment.StartTime.IsZero() {
			return segment.StartTime
		}
	}
	return n.CreatedAt
}

func whenLine(n *Note) string {
	if n.CalendarEvent == nil || n.CalendarEvent.ScheduledStartTime.IsZero() {
		return ""
	}
	format := func(t time.Time, layout string) string {
		if t.Location() == bareDate {
			return t.Format(time.DateOnly)
		}
		return t.Format(layout)
	}
	line := "When: " + format(n.CalendarEvent.ScheduledStartTime, "2006-01-02 15:04 MST")
	if end := n.CalendarEvent.ScheduledEndTime; !end.IsZero() {
		line += " - " + format(end, "15:04 MST")
	}
	return line
}

// noteStartIn is noteStartTime, except that a start with no time of day is the
// start of that day in loc, so the meeting keeps its date there.
func noteStartIn(n *Note, loc *time.Location) time.Time {
	t := noteStartTime(n)
	if t.Location() == bareDate {
		t, _, _ = calrecur.CivilDateBoundary(t.Format(time.DateOnly), loc)
	}
	return t
}

// speakerLabel resolves a display label for a transcript segment: the
// identified name, then the anonymous diarization bucket, then a Me/Them
// fallback derived from the audio source.
func speakerLabel(sp Speaker) string {
	if sp.Name != "" {
		return sp.Name
	}
	if sp.DiarizationLabel != "" {
		return sp.DiarizationLabel
	}
	if sp.Source == "microphone" {
		return "Me"
	}
	return "Them"
}
