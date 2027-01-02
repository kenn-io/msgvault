package timeline

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/loops"
)

// RenderedEntry maps one entry in MarkdownWithEntries output to its zero-based
// line index so interactive callers can highlight and open individual rows.
type RenderedEntry struct {
	Line  int
	Entry Entry
}

// EntryPeople returns the people associated with e across all entry kinds.
func EntryPeople(e Entry) []Person {
	switch {
	case e.Meeting != nil:
		return e.Meeting.Attendees
	case e.Burst != nil:
		return e.Burst.People
	case e.Message != nil:
		return e.Message.People
	case e.Loop != nil && (e.Loop.Person.PersonID > 0 || e.Loop.Person.ParticipantID > 0 || e.Loop.Person.Name != "" || e.Loop.Person.Address != ""):
		return []Person{e.Loop.Person}
	default:
		return nil
	}
}

// Markdown renders a fitted Timeline into concise, scannable Markdown.
func Markdown(tl *Timeline) string {
	text, _ := MarkdownWithEntries(tl)
	return text
}

// MarkdownWithEntries renders tl as Markdown alongside the zero-based line
// index of each emitted entry.
func MarkdownWithEntries(tl *Timeline) (string, []RenderedEntry) {
	if tl == nil {
		return "", nil
	}
	loc, err := time.LoadLocation(tl.Timezone)
	if err != nil {
		loc = time.UTC
	}
	var b strings.Builder
	var entries []RenderedEntry
	emit := func(e Entry, showDate bool) {
		before := b.Len()
		line := strings.Count(b.String(), "\n")
		writeEntry(&b, e, loc, showDate)
		if b.Len() > before {
			entries = append(entries, RenderedEntry{Line: line, Entry: e})
		}
	}

	zoneLabel := tl.Timezone
	if tl.TimezoneIsDefault {
		zoneLabel += " (set [activity].timezone)"
	}

	switch tl.Mode {
	case ModeRelationship:
		name := "Relationship"
		if tl.Person != nil && tl.Person.Name != "" {
			name = tl.Person.Name
		}
		fmt.Fprintf(&b, "# Timeline — %s (%s)\n", name, zoneLabel)
	case ModeAnchor:
		ref := ""
		if tl.Anchor != nil {
			ref = tl.Anchor.Ref
		}
		fmt.Fprintf(&b, "# Timeline around %s (%s)\n", ref, zoneLabel)
	default:
		if tl.Window.From == tl.Window.To {
			fmt.Fprintf(&b, "# Timeline %s (%s)\n", tl.Window.From, zoneLabel)
		} else {
			fmt.Fprintf(&b, "# Timeline %s .. %s (%s)\n", tl.Window.From, tl.Window.To, zoneLabel)
		}
	}

	if tl.Person != nil {
		writePersonHeader(&b, tl.Person, loc)
	}
	if len(tl.OpenLoops) > 0 {
		b.WriteString("\n## Open loops\n")
		for _, e := range tl.OpenLoops {
			emit(e, true)
		}
	}
	if len(tl.Upcoming) > 0 {
		b.WriteString("\n## Upcoming\n")
		for _, e := range tl.Upcoming {
			emit(e, true)
		}
	}
	for _, day := range tl.Days {
		fmt.Fprintf(&b, "\n## %s\n", day.Date)
		if len(day.Meetings) == 0 && len(day.Bursts) == 0 && len(day.Notes) == 0 {
			if len(tl.CalendarWarnings) > 0 {
				b.WriteString("- (no projected activity shown; some calendar series could not be expanded)\n")
			} else {
				b.WriteString("- (no projected activity)\n")
			}
			continue
		}
		for _, e := range day.Meetings {
			emit(e, false)
		}
		for _, e := range day.Bursts {
			emit(e, false)
		}
		for _, e := range day.Notes {
			emit(e, false)
		}
	}
	if len(tl.History) > 0 {
		if tl.Mode == ModeDay {
			b.WriteString("\n## Older activity\n")
		} else {
			b.WriteString("\n## Activity\n")
		}
		for _, e := range tl.History {
			emit(e, true)
		}
	}
	if len(tl.CalendarWarnings) > 0 {
		b.WriteString("\n## Calendar warnings\n")
		for _, w := range tl.CalendarWarnings {
			fmt.Fprintf(&b, "- %s: %s\n", w.Ref, w.Reason)
		}
	}
	if len(tl.OmittedSections) > 0 {
		fmt.Fprintf(&b, "\nNot shown: %s\n", strings.Join(tl.OmittedSections, ", "))
	}
	if tl.ActivityUninitialized {
		b.WriteString("\nActivity, history, and contact details may be incomplete until indexing finishes.\n")
	}
	switch {
	case tl.LoopsSkippedUnparseable == 1:
		b.WriteString("\n1 stored message could not be read, so a reply in it may have settled a loop.\n")
	case tl.LoopsSkippedUnparseable > 1:
		fmt.Fprintf(&b, "\n%d stored messages could not be read, so a reply in one may have settled a loop.\n", tl.LoopsSkippedUnparseable)
	}
	if tl.LoopsIncomplete {
		b.WriteString("\nOpen loops coverage is incomplete; retry to finish scanning uncached messages.\n")
	}
	if tl.Truncated {
		b.WriteString("\nResults capped to per-section limits; narrow the date window to inspect more.\n")
	}
	return b.String(), entries
}

func writePersonHeader(b *strings.Builder, p *PersonHeader, loc *time.Location) {
	parts := make([]string, 0, 5)
	if p.Address != "" {
		parts = append(parts, p.Address)
	}
	if p.InteractionCount > 0 {
		parts = append(parts, fmt.Sprintf("%d interactions", p.InteractionCount))
	}
	if p.InferredChannel != "" {
		parts = append(parts, "primary: "+p.InferredChannel)
	}
	if p.LastContactAt != nil {
		parts = append(parts, "last: "+p.LastContactAt.In(loc).Format(time.DateOnly))
	}
	if p.CadenceStatus != "" && p.CadenceStatus != "unknown" {
		parts = append(parts, "cadence: "+p.CadenceStatus)
	}
	if len(parts) > 0 {
		fmt.Fprintf(b, "%s\n", strings.Join(parts, " · "))
	}
	if p.Brief != nil && p.Brief.Text != "" {
		fmt.Fprintf(b, "\n> %s\n", p.Brief.Text)
	}
	if len(p.Agenda) > 0 || p.AgendaTruncated {
		b.WriteString("\n### Agenda\n")
		for _, item := range p.Agenda {
			fmt.Fprintf(b, "- %s\n", item)
		}
		if p.AgendaTruncated {
			b.WriteString("- (more agenda items exist; check the full person agenda)\n")
		}
	}
}

func writeEntry(b *strings.Builder, e Entry, loc *time.Location, showDate bool) {
	marker := "-"
	if e.Anchor {
		marker = "- [anchor]"
	}
	localTime := e.Time.In(loc)
	clock := localTime.Format("15:04")
	if showDate {
		clock = localTime.Format("2006-01-02 15:04")
	}
	switch e.Kind {
	case "meeting":
		m := e.Meeting
		if m == nil {
			return
		}
		span := clock
		if m.AllDay {
			startDate := m.StartDate
			if startDate == "" {
				startDate = m.Start.In(loc).Format(time.DateOnly)
			}
			lastDate := startDate
			if m.EndDate != "" && m.EndDate > startDate {
				if endParsed, parseErr := time.Parse(time.DateOnly, m.EndDate); parseErr == nil {
					lastDate = endParsed.AddDate(0, 0, -1).Format(time.DateOnly)
				}
			}
			switch {
			case lastDate > startDate:
				span = startDate + ".." + lastDate + " all-day"
			case showDate:
				span = startDate + " all-day"
			default:
				span = "all-day"
			}
		} else if !m.End.IsZero() {
			startLocal := m.Start.In(loc)
			endLocal := m.End.In(loc)
			multiDay := startLocal.Format(time.DateOnly) != endLocal.Format(time.DateOnly)
			if showDate || multiDay {
				endFmt := "15:04"
				if multiDay {
					endFmt = "2006-01-02 15:04"
				}
				span = startLocal.Format("2006-01-02 15:04") + "-" + endLocal.Format(endFmt)
			} else {
				span = startLocal.Format("15:04") + "-" + endLocal.Format("15:04")
			}
		}
		extra := ""
		if len(m.LinkedTranscriptIDs) > 0 {
			extra = fmt.Sprintf(" [transcripts:%d]", len(m.LinkedTranscriptIDs))
		}
		label := "[meeting]"
		if m.EventType == calendarwindow.CalendarEventTypeFocusTime {
			label = "[focus time]"
		}
		if strings.EqualFold(m.Status, "cancelled") {
			label = "[meeting cancelled]"
		}
		fmt.Fprintf(b, "%s %s %s %s%s (%s)\n", marker, span, label, m.Title.Text, extra, e.Ref)
	case "burst":
		br := e.Burst
		if br == nil {
			return
		}
		names := conversationLabel(br.ConversationTitle, br.People)
		counts := fmt.Sprintf("↓%d ↑%d", br.Inbound, br.Outbound)
		snippet := br.Snippet.Text
		if e.HiddenText {
			snippet = "[hidden text]"
		}
		fmt.Fprintf(b, "%s %s [%s] %s (%s) — %s (%s)\n", marker, clock, br.Channel, names, counts, snippet, e.AnchorRef)
	case "message":
		msg := e.Message
		if msg == nil {
			return
		}
		names := conversationLabel(msg.ConversationTitle, msg.People)
		snippet := msg.Snippet.Text
		if e.HiddenText {
			snippet = "[hidden text]"
		}
		fmt.Fprintf(b, "%s %s [%s %s] %s — %s (%s)\n", marker, clock, msg.Channel, msg.Direction, names, snippet, e.Ref)
	case "loop":
		l := e.Loop
		if l == nil {
			return
		}
		ownerLabel := l.Kind
		switch l.Kind {
		case loops.ReplyOwed:
			ownerLabel = "waiting on you"
		case loops.AwaitingReply:
			ownerLabel = "waiting on them"
		}
		fmt.Fprintf(b, "%s %s [%s · %s] %s — %s (%s)\n", marker, l.OwedSince.In(loc).Format(time.DateOnly), ownerLabel, l.Channel, l.Person.Name, l.Summary.Text, e.AnchorRef)
	case "note":
		n := e.Note
		if n == nil {
			return
		}
		if showDate {
			dateLabel := e.AnchorRef
			if dateLabel == "" {
				dateLabel = localTime.Format(time.DateOnly)
			}
			fmt.Fprintf(b, "%s %s [note] %s\n", marker, dateLabel, n.Body.Text)
			return
		}
		fmt.Fprintf(b, "%s [note] %s\n", marker, n.Body.Text)
	}
}

// conversationLabel names who a conversation entry is with.
func conversationLabel(title string, people []Person) string {
	switch {
	case title == "":
		return joinPeople(people)
	case len(people) == 0:
		return title
	default:
		return title + " (" + joinPeople(people) + ")"
	}
}

func joinPeople(people []Person) string {
	if len(people) == 0 {
		return "Unknown"
	}
	names := make([]string, 0, min(len(people), 3))
	for _, p := range people[:min(len(people), 3)] {
		names = append(names, p.Name)
	}
	if len(people) > 3 {
		names = append(names, fmt.Sprintf("+%d", len(people)-3))
	}
	return strings.Join(names, ", ")
}
