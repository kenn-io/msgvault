package granola

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calrecur"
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
		micIsLocal := transcriptMicrophoneIsLocal(n.Transcript)
		for _, seg := range n.Transcript {
			speaker := speakerLabel(seg.Speaker, micIsLocal)
			writeLine(formatTranscriptLine(seg, base, speaker))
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

func formatTranscriptLine(seg TranscriptSegment, base time.Time, speaker string) string {
	text := seg.Text
	if speaker != "" {
		text = speaker + ": " + text
	}
	if seg.StartTime.IsZero() {
		return text
	}
	offset := max(seg.StartTime.Sub(base), 0)
	total := int(offset.Seconds())
	h, m, s := total/3600, (total%3600)/60, total%60
	stamp := fmt.Sprintf("[%02d:%02d]", m, s)
	if h > 0 {
		stamp = fmt.Sprintf("[%d:%02d:%02d]", h, m, s)
	}
	return stamp + " " + text
}

// transcriptMicrophoneIsLocal reports whether source="microphone" unambiguously
// identifies the local user. Dual-channel desktop recordings separate local
// microphone audio from remote "speaker" audio and omit per-segment
// attribution; single-microphone phone/watch/in-person recordings capture all
// voices on "microphone", so unattributed segments stay unlabeled.
func transcriptMicrophoneIsLocal(segments []TranscriptSegment) bool {
	hasSpeakerSource := false
	for _, seg := range segments {
		if strings.TrimSpace(seg.Speaker.Attribution) != "" || seg.Speaker.hasAttributionKey {
			return false
		}
		if seg.Speaker.Source == "speaker" {
			hasSpeakerSource = true
		}
	}
	return hasSpeakerSource
}

// speakerLabel resolves a display label for a transcript segment: the
// identified name, then the anonymous diarization bucket, then Granola's
// speaker attribution ("me"/"them"), then the dual-channel desktop audio-source
// fallback.
func speakerLabel(sp Speaker, micIsLocal bool) string {
	if name := strings.TrimSpace(sp.Name); name != "" {
		return name
	}
	if label := strings.TrimSpace(sp.DiarizationLabel); label != "" {
		return label
	}
	switch strings.ToLower(strings.TrimSpace(sp.Attribution)) {
	case "me":
		return "Me"
	case "them":
		return "Them"
	}
	if sp.Source == "speaker" {
		return "Them"
	}
	if sp.Source == "microphone" && micIsLocal {
		return "Me"
	}
	return ""
}
