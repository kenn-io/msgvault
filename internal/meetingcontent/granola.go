package meetingcontent

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"time"
)

func decodeGranola(fields map[string]jsontext.Value) Content {
	content := baseRecognizedContent()
	var owner personWire
	_ = json.Unmarshal(fields["owner"], &owner)
	content.LinkEvidence.CalendarOwner = strings.TrimSpace(owner.Email)
	var calendar map[string]jsontext.Value
	if json.Unmarshal(fields["calendar_event"], &calendar) == nil {
		id, _ := optionalString(calendar["calendar_event_id"])
		content.LinkEvidence.GoogleEventID = strings.TrimSpace(id)
	}
	content.Summary = decodeStringAliases(fields, "summary_markdown", "summary_text")
	content.Notes = Section{State: StateUnsupported}
	content.ActionCoverage = CoverageUnsupported
	content.ActionReason = "no_structured_actions"

	segments, transcript := decodeGranolaTranscript(fields)
	content.Transcript = transcript
	if transcript.State == StateAvailable {
		content.Transcript.Segments = segments
	}
	content.SourceParticipants = granolaParticipants(fields, owner)

	start, startOK := rawTime(calendar["scheduled_start_time"], false)
	end, endOK := rawTime(calendar["scheduled_end_time"], false)
	if startOK && endOK && end.After(start) {
		setDuration(&content, end.Sub(start).Seconds(), DurationScheduled)
		return content
	}
	var starts, ends []time.Time
	for _, segment := range segments {
		if segment.StartedAt != nil {
			starts = append(starts, *segment.StartedAt)
		}
		if segment.EndedAt != nil {
			ends = append(ends, *segment.EndedAt)
		}
	}
	if start, ok := minTime(starts); ok {
		if end, endOK := maxTime(ends); endOK && end.After(start) {
			setDuration(&content, end.Sub(start).Seconds(), DurationTranscriptSpan)
		}
	}
	return content
}

func decodeGranolaTranscript(fields map[string]jsontext.Value) ([]Segment, Transcript) {
	raw, ok := fields["transcript"]
	if !ok {
		return nil, Transcript{State: StateUnavailable, Reason: reasonMissingField}
	}
	if isNull(raw) {
		return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
	}
	var items []jsontext.Value
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
	}
	type decodedItem struct {
		speaker struct {
			Source           string `json:"source"`
			Attribution      string `json:"attribution"`
			DiarizationLabel string `json:"diarization_label"`
			Name             string `json:"name"`
		}
		text  string
		start *time.Time
		end   *time.Time
	}
	decoded := make([]decodedItem, 0, len(items))
	hasAttribution := false
	hasSpeakerSource := false
	for _, item := range items {
		var wire struct {
			Speaker jsontext.Value `json:"speaker"`
			Text    jsontext.Value `json:"text"`
			Start   jsontext.Value `json:"start_time"`
			End     jsontext.Value `json:"end_time"`
		}
		if json.Unmarshal(item, &wire) != nil {
			return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
		}
		text, valid := optionalString(wire.Text)
		if !valid {
			return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
		}
		var entry decodedItem
		if len(wire.Speaker) > 0 && !isNull(wire.Speaker) {
			var speakerFields map[string]jsontext.Value
			if json.Unmarshal(wire.Speaker, &speakerFields) != nil {
				return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
			}
			if _, ok := speakerFields["attribution"]; ok {
				hasAttribution = true
			}
			if json.Unmarshal(wire.Speaker, &entry.speaker) != nil {
				return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
			}
			if strings.TrimSpace(entry.speaker.Attribution) != "" {
				hasAttribution = true
			}
			if entry.speaker.Source == "speaker" {
				hasSpeakerSource = true
			}
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		entry.text = strings.TrimSpace(text)
		if len(wire.Start) > 0 && !isNull(wire.Start) {
			started, validTime := rawTime(wire.Start, false)
			if !validTime {
				return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
			}
			entry.start = &started
		}
		if len(wire.End) > 0 && !isNull(wire.End) {
			ended, validTime := rawTime(wire.End, false)
			if !validTime {
				return nil, Transcript{State: StateUnavailable, Reason: reasonInvalidSection}
			}
			entry.end = &ended
		}
		decoded = append(decoded, entry)
	}
	micIsLocal := hasSpeakerSource && !hasAttribution
	segments := make([]Segment, 0, len(decoded))
	for _, entry := range decoded {
		segments = append(segments, Segment{
			Speaker:   granolaSpeaker(entry.speaker.Name, entry.speaker.DiarizationLabel, entry.speaker.Attribution, entry.speaker.Source, micIsLocal),
			Text:      entry.text,
			StartedAt: entry.start,
			EndedAt:   entry.end,
		})
	}
	if len(segments) == 0 {
		return []Segment{}, Transcript{State: StateEmpty}
	}
	return segments, Transcript{State: StateAvailable, Segments: segments}
}

func granolaSpeaker(name, diarization, attribution, source string, micIsLocal bool) string {
	if value := strings.TrimSpace(name); value != "" {
		return value
	}
	if value := strings.TrimSpace(diarization); value != "" {
		return value
	}
	switch strings.ToLower(strings.TrimSpace(attribution)) {
	case "me":
		return "Me"
	case "them":
		return "Them"
	}
	if source == "speaker" {
		return "Them"
	}
	if source == "microphone" && micIsLocal {
		return "Me"
	}
	return ""
}

func granolaParticipants(fields map[string]jsontext.Value, owner personWire) []Participant {
	var calendar struct {
		Organiser string `json:"organiser"`
		Invitees  []struct {
			Email string `json:"email"`
		} `json:"invitees"`
	}
	_ = json.Unmarshal(fields["calendar_event"], &calendar)
	organizer := owner
	if email := strings.TrimSpace(calendar.Organiser); email != "" {
		organizer = personWire{Email: email}
		if strings.EqualFold(owner.Email, email) {
			organizer.Name = owner.Name
		}
	}
	var attendees []personWire
	_ = json.Unmarshal(fields["attendees"], &attendees)
	if len(attendees) == 0 {
		for _, invitee := range calendar.Invitees {
			attendees = append(attendees, personWire{Email: invitee.Email})
		}
	}
	for _, attendee := range attendees {
		if organizer.Name == "" && strings.EqualFold(attendee.Email, organizer.Email) {
			organizer.Name = attendee.Name
		}
	}
	return participantsFromPeople(&organizer, attendees)
}
