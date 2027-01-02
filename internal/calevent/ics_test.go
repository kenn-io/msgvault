package calevent

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/unicode"
)

func TestICSCancelRejectsDateOnlyDTSTAMP(t *testing.T) {
	raw := strings.Replace(icsExample, "METHOD:REQUEST", "METHOD:CANCEL", 1)
	raw = strings.Replace(raw, "DTSTAMP:20270301T120000Z", "DTSTAMP:20270302", 1)
	_, err := ParseICS([]byte(raw), "", "")
	require.ErrorContains(t, err, "DTSTAMP")
}

func TestICSUTF16BOM(t *testing.T) {
	for _, order := range []unicode.Endianness{unicode.LittleEndian, unicode.BigEndian} {
		text := strings.Replace(icsExample, "Example\\, meeting", "ऊर्जा", 1)
		raw, err := unicode.UTF16(order, unicode.UseBOM).NewEncoder().Bytes([]byte(text))
		require.NoError(t, err)
		components, err := ParseICS(raw, "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		assert.Equal(t, "ऊर्जा", components[0].Summary)
		assert.Equal(t, raw, components[0].Raw)
	}
}

func TestICSUTF8BOM(t *testing.T) {
	raw := append([]byte{0xef, 0xbb, 0xbf}, []byte(icsExample)...)
	components, err := ParseICS(raw, "", "")
	require.NoError(t, err)
	require.Len(t, components, 1)
	assert.Equal(t, raw, components[0].Raw)
}

func TestICSFloatingRecurrenceUsesSourceZone(t *testing.T) {
	for _, tc := range []struct{ zone, rdate, exdate, original string }{
		{"", "RDATE:20270315T090000Z", "EXDATE:20270314T090000Z", "2027-03-15T09:00:00Z"},
		{"America/Chicago", "RDATE:20270315T140000Z", "EXDATE:20270314T140000Z", "2027-03-15T14:00:00Z"},
	} {
		t.Run(tc.zone, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			raw := strings.Replace(icsExample, "SUMMARY:", "RDATE:20270315T090000\r\nEXDATE:20270314T090000\r\nSUMMARY:", 1)
			components, err := ParseICS([]byte(raw), "", tc.zone)
			requirements.NoError(err)
			assertions.Equal([]string{tc.rdate, tc.exdate}, components[0].Event.Recurrence)
			raw = strings.Replace(raw, "SUMMARY:", "RECURRENCE-ID:20270315T090000\r\nSUMMARY:", 1)
			components, err = ParseICS([]byte(raw), "", tc.zone)
			requirements.NoError(err)
			assertions.Equal(tc.original, components[0].Event.Original.Instant.Format(time.RFC3339))
		})
	}
}

func TestICSRejectsHostLocalZone(t *testing.T) {
	for _, tc := range []struct{ name, raw, sourceZone string }{
		{"event zone", strings.ReplaceAll(icsExample, "America/New_York", "Local"), ""},
		{"source zone", icsExample, "Local"},
		{"declared zone", strings.Replace(icsExample, "BEGIN:VEVENT", "X-WR-TIMEZONE:Local\r\nBEGIN:VEVENT", 1), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseICS([]byte(tc.raw), "", tc.sourceZone)
			require.ErrorContains(t, err, "host-dependent")
		})
	}
}

func TestICSPeriodRecurrence(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	const period = "RDATE;VALUE=PERIOD:20270315T090000Z/20270315T100000Z"
	raw := strings.Replace(icsExample, "SUMMARY:", period+"\r\nSUMMARY:", 1)
	components, err := ParseICS([]byte(raw), "", "")
	requirements.NoError(err)
	requirements.Len(components, 1)
	assertions.Equal([]string{period}, components[0].Event.Recurrence)
}

func TestICSLibicalTZID(t *testing.T) {
	for _, prefix := range []string{"/freeassociation.sourceforge.net/", "/freeassociation.sourceforge.net/Tzfile/"} {
		t.Run(prefix, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			raw := strings.ReplaceAll(icsExample, "TZID=America/New_York", "TZID="+prefix+"America/New_York")
			components, err := ParseICS([]byte(raw), "", "")
			requirements.NoError(err)
			requirements.Len(components, 1)
			assertions.Equal("2027-03-14T13:00:00Z", components[0].Event.Start.Format(time.RFC3339))
			assertions.Equal("2027-03-14T14:00:00Z", components[0].Event.End.Format(time.RFC3339))
			assertions.Equal("America/New_York", components[0].Event.EventTimeZone)
		})
	}
}

func TestICSWindowsZoneRecurrence(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	raw, err := os.ReadFile("testdata/outlook.ics")
	requirements.NoError(err)
	components, err := ParseICS(raw, "", "")
	requirements.NoError(err)
	requirements.Len(components, 1)
	e := components[0].Event
	assertions.Equal("2027-07-06T13:00:00Z", e.Start.Format(time.RFC3339))
	assertions.Equal("America/New_York", e.EventTimeZone)
	assertions.Equal([]string{"RDATE;TZID=America/New_York:20270707T090000"}, e.Recurrence)
}

const icsExample = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:invite@example.com\r\nSEQUENCE:2\r\nDTSTAMP:20270301T120000Z\r\nDTSTART;TZID=America/New_York:20270314T090000\r\nDTEND;TZID=America/New_York:20270314T100000\r\nSUMMARY:Example\\, meeting\r\nDESCRIPTION:First line\\nSecond\r\n line\r\nORGANIZER:mailto:ORGANIZER@EXAMPLE.COM\r\nATTENDEE;CN=Guest;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:guest@example.org\r\nATTENDEE;CUTYPE=ROOM:mailto:room@example.com\r\nLOCATION:https://meet.google.com/abc-defg-hij\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"

func TestICSCalendarTimeZone(t *testing.T) {
	for _, tc := range []struct{ name, declared, context, start, want string }{
		{"declared", "America/New_York", "", "DTSTART:20270115T090000", "2027-01-15T14:00:00Z"},
		{"context wins", "America/New_York", "America/Chicago", "DTSTART:20270115T090000", "2027-01-15T15:00:00Z"},
		{"event wins", "America/New_York", "America/Chicago", "DTSTART;TZID=Asia/Tokyo:20270115T090000", "2027-01-15T00:00:00Z"},
		{"UTC wins", "America/New_York", "", "DTSTART:20270115T090000Z", "2027-01-15T09:00:00Z"},
		{"fallback", "", "", "DTSTART:20270115T090000", "2027-01-15T09:00:00Z"},
		{"invalid", "Unknown/Zone", "", "DTSTART:20270115T090000", ""},
		{"context ignores invalid declaration", "Unknown/Zone", "America/New_York", "DTSTART:20270115T090000", "2027-01-15T14:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nX-WR-TIMEZONE:" + tc.declared + "\r\nBEGIN:VEVENT\r\nUID:test@example.com\r\n" + tc.start + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			components, err := ParseICS([]byte(raw), "", tc.context)
			if tc.want == "" {
				requirements.ErrorContains(err, "time zone")
				return
			}
			requirements.NoError(err)
			requirements.Len(components, 1)
			requirements.Equal(tc.want, components[0].Event.Start.Format(time.RFC3339))
		})
	}
}

func TestICSCalendarTimeZoneRetained(t *testing.T) {
	for _, tc := range []struct{ name, declared, context, want string }{
		{"declared custom", "Customized Time Zone", "", "2026-07-15T04:30:00Z"},
		{"explicit context", "America/New_York", "Asia/Tokyo", "2026-07-15T01:00:00Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			raw, err := os.ReadFile("testdata/customized-no-dst.ics")
			requirements.NoError(err)
			text := strings.ReplaceAll(string(raw), "\r\n", "\n")
			text = strings.Replace(text, "BEGIN:VTIMEZONE", "PRODID:-//Example//EN\nX-WR-TIMEZONE:"+tc.declared+"\nBEGIN:VTIMEZONE", 1)
			text = strings.Replace(text, "BEGIN:VEVENT\n", "BEGIN:VEVENT\nDTSTAMP:20260101T000000Z\n", 1)
			text = strings.Replace(text, "DTSTART;TZID=Customized Time Zone:20260715T100000", "DTSTART:20260715T100000", 1)
			text = strings.Replace(text, "END:VCALENDAR", "BEGIN:VEVENT\nUID:second@example.com\nDTSTAMP:20260101T000000Z\nDTSTART:20260715T100000\nEND:VEVENT\nEND:VCALENDAR", 1)
			components, err := ParseICS([]byte(text), "", tc.context)
			requirements.NoError(err)
			requirements.Len(components, 2)
			for _, component := range components {
				requirements.Equal(tc.want, component.Event.Start.Format(time.RFC3339))
				replayed, err := ParseICS(component.Raw, "", "")
				requirements.NoError(err)
				requirements.Len(replayed, 1)
				requirements.Equal(tc.want, replayed[0].Event.Start.Format(time.RFC3339))
			}
		})
	}
}

func TestICSDecode(t *testing.T) {
	t.Run("fold inside a UTF-8 character", func(t *testing.T) {
		const title = "Встреча с Анной"
		raw := strings.Replace(icsExample, "SUMMARY:Example\\, meeting", "SUMMARY:"+title[:1]+"\r\n "+title[1:], 1)
		raw = strings.Replace(raw, "CN=Guest", "CN=André", 1)
		components, err := ParseICS([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		assert.Equal(t, title, components[0].Summary)
		require.NotEmpty(t, components[0].Event.Attendees)
		assert.Equal(t, "André", components[0].Event.Attendees[0].DisplayName)
		assert.Equal(t, []byte(raw), components[0].Raw)
	})
	t.Run("non UTF-8 text", func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		raw := strings.Replace(icsExample, "SUMMARY:Example\\, meeting", "SUMMARY:Caf\xe9 planning", 1)
		raw = strings.Replace(raw, "CN=Guest", "CN=Andr\xe9 Example", 1)
		components, err := ParseICS([]byte(raw), "", "")
		requirements.NoError(err)
		requirements.Len(components, 1)
		assertions.Equal("Café planning", components[0].Summary)
		requirements.NotEmpty(components[0].Event.Attendees)
		assertions.Equal("André Example", components[0].Event.Attendees[0].DisplayName)
	})
	assertions, requirements := assert.New(t), require.New(t)
	e, ok, err := Decode("ics", []byte(icsExample), []byte(`{}`), "")
	requirements.NoError(err)
	requirements.True(ok)
	requirements.NotNil(e.Start)
	assertions.Equal("2027-03-14T13:00:00Z", e.Start.Format(time.RFC3339))
	requirements.Len(e.Attendees, 3)
	assertions.Equal("organizer", e.Attendees[2].Role)
	assertions.Equal("organizer@example.com", e.Attendees[2].Email)
	assertions.Equal("room@example.com", e.Attendees[1].Email)
	assertions.Equal("accepted", e.Attendees[0].RSVP)
	assertions.Equal("optional", e.Attendees[0].Role)
	assertions.Equal("room", e.Attendees[1].Role)
	assertions.Equal("needs_action", e.Attendees[1].RSVP)
	t.Run("chair", func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		raw := strings.Replace(icsExample, "ROLE=OPT-PARTICIPANT", "ROLE=CHAIR", 1)
		e, ok, err := Decode("ics", []byte(raw), []byte(`{}`), "")
		requirements.NoError(err)
		requirements.True(ok)
		requirements.NotEmpty(e.Attendees)
		assertions.Equal("required", e.Attendees[0].Role)
	})
}

func TestICSAttendeeEmailParameter(t *testing.T) {
	t.Run("case sensitive URI path", func(t *testing.T) {
		raw := strings.Replace(icsExample, "ORGANIZER:mailto:ORGANIZER@EXAMPLE.COM", "ORGANIZER;EMAIL=host@example.org:https://example.org/users/A", 1)
		raw = strings.Replace(raw, "ATTENDEE;CN=Guest;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:guest@example.org", "ATTENDEE;EMAIL=guest@example.org:https://example.org/users/a", 1)
		components, err := ParseICS([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		require.NotEmpty(t, components[0].Event.Attendees)
		assert.Equal(t, "required", components[0].Event.Attendees[0].Role)
	})
	const attendee = "ATTENDEE;CN=Guest;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED"
	const opaqueAddress = ":urn:uuid:04000000-0000-4000-8000-000000000001"
	template := strings.Replace(icsExample, "ORGANIZER:mailto:ORGANIZER@EXAMPLE.COM",
		"ORGANIZER;EMAIL=host@example.org:urn:uuid:04000000-0000-4000-8000-000000000002", 1)
	for _, tc := range []struct{ name, paramsAndValue, wantEmail string }{
		{"valid", `;EMAIL=" Guest@Example.ORG "` + opaqueAddress, "guest@example.org"},
		{"quoted local", `;EMAIL="^'robin guest^'@example.org"` + opaqueAddress, "robin guest@example.org"},
		{"quoted local without space", `;EMAIL=^'robin^'@example.org` + opaqueAddress, "robin@example.org"},
		{"absent", opaqueAddress, ""},
		{"invalid", ";EMAIL=invalid" + opaqueAddress, ""},
		{"display name", `;EMAIL="Guest <guest@example.org>"` + opaqueAddress, ""},
		{"escaped caret", ";EMAIL=robin^^guest@example.org" + opaqueAddress, "robin^guest@example.org"},
		{"escaped newline", ";EMAIL=robin^nguest@example.org" + opaqueAddress, ""},
		{"leading escaped newline", ";EMAIL=^nguest@example.org" + opaqueAddress, ""},
		{"NUL", ";EMAIL=guest\x00@example.org" + opaqueAddress, ""},
		{"multiple values", ";EMAIL=one@example.org,two@example.org" + opaqueAddress, ""},
		{"multiple parameters", ";EMAIL=one@example.org;EMAIL=two@example.org" + opaqueAddress, ""},
		{"mailto takes precedence", ";EMAIL=other@example.org:MAILTO:Guest@Example.ORG", "guest@example.org"},
		{"empty mailto", ";EMAIL=other@example.org:mailto:", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(template, attendee+":mailto:guest@example.org", attendee+tc.paramsAndValue, 1)
			components, err := ParseICS([]byte(raw), "", "")

			require.NoError(t, err)
			require.Len(t, components, 1)
			assert.Empty(t, components[0].OrganizerEmail)
			require.Len(t, components[0].Event.Attendees, 2)
			assert.Equal(t, Attendee{Email: tc.wantEmail, DisplayName: "Guest", Role: "optional", RSVP: "accepted"},
				components[0].Event.Attendees[0])
		})
	}
}

func TestICSDirectoryOrganizerAttendee(t *testing.T) {
	for _, tc := range []struct{ name, organizer, attendee, wantOrganizer string }{
		{"directory email", "ORGANIZER;EMAIL=host@example.org:urn:uuid:1234", "ATTENDEE;EMAIL=host@example.org:urn:uuid:5678", ""},
		{"directory value", "ORGANIZER;EMAIL=host@example.org:urn:uuid:1234", "ATTENDEE:urn:uuid:1234", ""},
		{"mailto", "ORGANIZER:mailto:host@example.org", "ATTENDEE:mailto:host@example.org", "host@example.org"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := strings.Replace(icsExample, "ORGANIZER:mailto:ORGANIZER@EXAMPLE.COM", tc.organizer, 1)
			raw = strings.Replace(raw, "ATTENDEE;CN=Guest;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:guest@example.org", tc.attendee, 1)
			components, err := ParseICS([]byte(raw), "", "")
			require.NoError(t, err)
			require.Len(t, components, 1)
			assert.Equal(t, tc.wantOrganizer, components[0].OrganizerEmail)
			require.NotEmpty(t, components[0].Event.Attendees)
			assert.Equal(t, "organizer", components[0].Event.Attendees[0].Role)
		})
	}
}

func TestICSDirectoryRoom(t *testing.T) {
	raw := strings.Replace(icsExample, "ATTENDEE;CN=Guest;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:guest@example.org", "ATTENDEE;EMAIL=room@resource.calendar.google.com:urn:uuid:1234", 1)
	components, err := ParseICS([]byte(raw), "", "")
	require.NoError(t, err)
	require.Len(t, components, 1)
	require.NotEmpty(t, components[0].Event.Attendees)
	assert.Equal(t, "room", components[0].Event.Attendees[0].Role)
}

func TestICSNULFields(t *testing.T) {
	for _, tc := range []struct{ name, property, wantName, wantEmail, wantSummary string }{
		{"summary", "SUMMARY:Before\x00after", "", "", "Before\uFFFDafter"},
		{"attendee name", "ATTENDEE;CN=Before\x00after:mailto:guest@example.org", "Before\uFFFDafter", "guest@example.org", ""},
		{"organizer name", "ORGANIZER;CN=Before\x00after:mailto:organizer@example.com", "Before\uFFFDafter", "organizer@example.com", ""},
		{"address", "ATTENDEE:mailto:before\x00after@example.org", "", "before\uFFFDafter@example.org", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:nul@example.com\r\nDTSTART:20270302T120000Z\r\n" + tc.property + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			components, err := ParseICS([]byte(raw), "", "")
			requirements.NoError(err)
			requirements.Len(components, 1)
			if tc.wantSummary != "" {
				assertions.Equal(tc.wantSummary, components[0].Summary)
				return
			}
			requirements.Len(components[0].Event.Attendees, 1)
			assertions.Equal(tc.wantName, components[0].Event.Attendees[0].DisplayName)
			assertions.Equal(tc.wantEmail, components[0].Event.Attendees[0].Email)
		})
	}
}

func TestICSOrganizerPercentEncodedPlus(t *testing.T) {
	parse := func(method, organizer string) ICSComponent {
		t.Helper()
		raw := strings.Replace(icsExample, "METHOD:REQUEST", "METHOD:"+method, 1)
		raw = strings.Replace(raw, "ORGANIZER:mailto:ORGANIZER@EXAMPLE.COM", "ORGANIZER:"+organizer, 1)
		components, err := ParseICS([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		return components[0]
	}
	request := parse("REQUEST", "mailto:team+calendar@example.org")
	cancel := parse("CANCEL", "mailto:team%2Bcalendar@example.org")
	other := parse("CANCEL", "mailto:team%2Bother@example.org")
	invalid := parse("CANCEL", "mailto:team%zzcalendar@example.org")
	nonUTF8 := parse("CANCEL", "mailto:team%FFcalendar@example.org")

	assert.Equal(t, "team+calendar@example.org", request.OrganizerEmail)
	assert.Equal(t, request.OrganizerEmail, cancel.OrganizerEmail)
	assert.Equal(t, request.Event.ProviderEventID, cancel.Event.ProviderEventID)
	assert.Equal(t, "team+other@example.org", other.OrganizerEmail)
	assert.NotEqual(t, request.Event.ProviderEventID, other.Event.ProviderEventID)
	assert.Equal(t, "team%zzcalendar@example.org", invalid.OrganizerEmail)
	assert.Equal(t, "team%ffcalendar@example.org", nonUTF8.OrganizerEmail)
}

func TestICSStatus(t *testing.T) {
	for _, tc := range []struct{ status, want string }{
		{"TENTATIVE", "tentative"},
		{"CANCELLED", "cancelled"},
	} {
		t.Run(tc.status, func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			raw := strings.Replace(icsExample, "SUMMARY:", "STATUS:"+tc.status+"\r\nSUMMARY:", 1)
			components, err := ParseICS([]byte(raw), "", "")
			requirements.NoError(err)
			requirements.Len(components, 1)
			assertions.Equal(tc.want, components[0].Event.Status)
		})
	}

	t.Run("method", func(t *testing.T) {
		assertions := assert.New(t)
		requirements := require.New(t)
		raw := strings.Replace(icsExample, "METHOD:REQUEST\r\n", "", 1)
		components, err := ParseICS([]byte(raw), "REPLY", "")
		requirements.NoError(err)
		assertions.Empty(components)
		_, err = ParseICS([]byte(raw), "ADD", "")
		requirements.ErrorContains(err, `unsupported calendar method "ADD"`)
		components, err = ParseICS([]byte(raw), "CANCEL", "")
		requirements.NoError(err)
		requirements.Len(components, 1)
		assertions.Equal("cancelled", components[0].Event.Status)
		_, err = ParseICS([]byte(icsExample), "CANCEL", "")
		requirements.Error(err)
		components, err = ParseICS([]byte(icsExample), "request", "")
		requirements.NoError(err)
		requirements.Len(components, 1)
		sparse := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:example@example.com\r\nRECURRENCE-ID:20270303T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		for _, retained := range []string{raw, icsExample, sparse} {
			event, ok, err := DecodeICS([]byte(retained), []byte(`{"status":"cancelled"}`), "")
			requirements.NoError(err)
			requirements.True(ok)
			assertions.Equal("cancelled", event.Status)
		}
	})
}

func TestICSRetainsEachEventWithItsTimeZones(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	components, err := ParseICS([]byte(icsExample), "", "")
	requirements.NoError(err)
	assertions.Equal([]byte(icsExample), components[0].Raw)

	raw := []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nMETHOD:REQUEST\r\n" +
		"BEGIN:VTIMEZONE\r\nTZID:America/New_York\r\nBEGIN:STANDARD\r\nDTSTART:19700101T000000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\n" +
		"BEGIN:VEVENT\r\nUID:first@example.test\r\nDTSTAMP:20270301T120000Z\r\nDTSTART;TZID=America/New_York:20270302T120000\r\nEND:VEVENT\r\n" +
		"BEGIN:VTODO\r\nUID:private-task@example.test\r\nSUMMARY:Private task\r\nEND:VTODO\r\n" +
		"BEGIN:VEVENT\r\nUID:second@example.test\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270303T120000Z\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:third@example.test\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270304T120000Z\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n")
	components, err = ParseICS(raw, "", "UTC")
	requirements.NoError(err)
	requirements.Len(components, 3)
	for i, uid := range []string{"first@example.test", "second@example.test", "third@example.test"} {
		retained := string(components[i].Raw)
		if i == 0 {
			assertions.Contains(retained, "BEGIN:VTIMEZONE")
		} else {
			assertions.NotContains(retained, "BEGIN:VTIMEZONE")
		}
		assertions.NotContains(retained, "private-task@example.test")
		event, err := ParseICS(components[i].Raw, "", "UTC")
		requirements.NoError(err)
		requirements.Len(event, 1)
		assertions.Equal(uid, event[0].UID)
	}
}

func TestICSRecurrenceAndBounds(t *testing.T) {
	for _, tt := range []struct{ name, props, kind, end, original string }{
		{"bare dates", "DTSTART:20270314\r\nDTEND:20270315", "single", "2027-03-15T04:00:00Z", ""},
		{"bare exception", "RECURRENCE-ID:20270314\r\nSTATUS:CANCELLED", "exception", "", "20270314"},
		{"all day default", "DTSTART;VALUE=DATE:20270314", "single", "2027-03-15T04:00:00Z", ""},
		{"all day duration", "DTSTART;VALUE=DATE:20270314\r\nDURATION:P2D", "single", "2027-03-16T04:00:00Z", ""},
		{"civil duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:P1D", "single", "2027-03-14T13:00:00Z", ""},
		{"lowercase duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:p1dt1h", "single", "2027-03-14T14:00:00Z", ""},
		{"elapsed duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:PT24H\r\nRRULE:FREQ=DAILY;COUNT=2", "series", "2027-03-14T14:00:00Z", ""},
		{"sparse exception cancel", "RECURRENCE-ID;VALUE=DATE:20270314\r\nSTATUS:CANCELLED", "exception", "", "20270314"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:bounds@example.com\r\n" + tt.props + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			e, ok, err := Decode("ics", []byte(raw), []byte(`{}`), "America/New_York")
			requirements.NoError(err)
			requirements.True(ok)
			assertions.Equal(tt.kind, e.Kind)
			if tt.name == "bare dates" {
				assertions.True(e.AllDay)
			}
			if tt.end != "" {
				requirements.NotNil(e.End)
				assertions.Equal(tt.end, e.End.Format(time.RFC3339))
			}
			if tt.original != "" {
				requirements.NotNil(e.Original)
				assertions.Equal(tt.original, e.Original.Key())
			}
		})
	}

	for _, tc := range []struct{ name, props, line string }{
		{"bare inclusions", "DTSTART:20270314\r\nRDATE:20270316,20270317", "RDATE;VALUE=DATE:20270316,20270317"},
		{"bare exclusion", "DTSTART:20270314\r\nEXDATE:20270315", "EXDATE;VALUE=DATE:20270315"},
		{"nominal duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:P1D", "DURATION:P1D"},
		{"zero nominal duration", "DTSTART;TZID=America/New_York:20270313T090000\r\nDURATION:P0D", "DURATION:P0D"},
		{"spring gap", "DTSTART;TZID=America/New_York:20270314T023000", "DTSTART;TZID=America/New_York:20270314T023000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:bounds@example.com\r\n" + tc.props + "\r\nRRULE:FREQ=DAILY;COUNT=2\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			components, err := ParseICS([]byte(raw), "", "")
			require.NoError(t, err)
			require.Len(t, components, 1)
			assert.Contains(t, components[0].Event.Recurrence, tc.line)
		})
	}

	t.Run("large elapsed duration", func(t *testing.T) {
		raw := strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:PT3000000000S", 1)
		assertions, requirements := assert.New(t), require.New(t)
		components, err := ParseICS([]byte(raw), "", "")
		requirements.NoError(err)
		requirements.Len(components, 1)
		assertions.Equal(3000000000*time.Second, components[0].Event.End.Sub(*components[0].Event.Start))
	})
}

func TestICSRejectMalformed(t *testing.T) {
	const unsupportedZone = "BEGIN:VCALENDAR\r\nBEGIN:VTIMEZONE\r\nTZID:Custom/RDate\r\nBEGIN:STANDARD\r\nDTSTART:20270101T000000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0500\r\nRDATE:20270301T020000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:test@example.com\r\nDTSTART;TZID=Custom/RDate:20270302T120000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for _, tc := range []struct{ name, raw, want string }{
		{"unsupported custom VTIMEZONE rejects", unsupportedZone, `load time zone "Custom/RDate"`},
		{"unknown excluded date zone", strings.Replace(icsExample, "SUMMARY:", "EXDATE;TZID=Unknown/Zone:20270315T090000\r\nSUMMARY:", 1), `load time zone "Unknown/Zone"`},
		{"unknown zone", strings.ReplaceAll(icsExample, "America/New_York", "Unknown/Zone"), `load time zone "Unknown/Zone"`},
		{"negative sequence", strings.Replace(icsExample, "SEQUENCE:2", "SEQUENCE:-1", 1), "invalid SEQUENCE"},
		{"missing UID", strings.Replace(icsExample, "UID:invite@example.com\r\n", "", 1), "event has no UID"},
		{"ends after year 9999", strings.NewReplacer("DTSTART;TZID=America/New_York:20270314T090000", "DTSTART:99991231T230000Z", "DTEND;TZID=America/New_York:20270314T100000", "DURATION:PT2H").Replace(icsExample), "outside years 1 to 9999"},
		{"empty DURATION", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:P", 1), "invalid calendar DURATION"},
		{"empty time DURATION", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:PT", 1), "invalid calendar DURATION"},
		{"all-day DURATION with time", strings.NewReplacer("DTSTART;TZID=America/New_York:20270314T090000", "DTSTART;VALUE=DATE:20270314", "DTEND;TZID=America/New_York:20270314T100000", "DURATION:P1DT12H").Replace(icsExample), "all-day DURATION must be whole days"},
		{"week DURATION overflow", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:P1317624576693539403W", 1), "calendar DURATION exceeds limit"},
		{"hour DURATION overflow", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:PT5124096H", 1), "calendar DURATION exceeds limit"},
		{"combined DURATION overflow", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DURATION:PT2562047H47M17S", 1), "calendar DURATION exceeds limit"},
		{"end and duration", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DTEND;TZID=America/New_York:20270314T100000\r\nDURATION:PT1H", 1), "event has both DTEND and DURATION"},
		{"date start and timed end", strings.Replace(icsExample, "DTSTART;TZID=America/New_York:20270314T090000", "DTSTART;VALUE=DATE:20270314", 1), "DTEND value type differs from DTSTART"},
		{"timed start and zero date end", strings.Replace(icsExample, "DTEND;TZID=America/New_York:20270314T100000", "DTEND;VALUE=DATE:00010101", 1), "DTEND value type differs from DTSTART"},
		{"malformed property", "BEGIN:VCALENDAR\r\nSUMMARY;CN=x\r\nEND:VCALENDAR\r\n", "malformed iCalendar parameters"},
		{"second calendar", icsExample + icsExample, "calendar has trailing content"},
		{"invalid range", strings.Replace(icsExample, "SUMMARY:", "RECURRENCE-ID;RANGE=INVALID:20270314T140000Z\r\nSUMMARY:", 1), "RECURRENCE-ID: invalid RANGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := Decode("ics", []byte(tc.raw), []byte(`{}`), "")
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestParseICSCustomizedZone(t *testing.T) {
	t.Run("fixed-offset Customized Time Zone", func(t *testing.T) {
		raw, err := os.ReadFile("testdata/customized-no-dst.ics")
		require.NoError(t, err)
		components, err := ParseICS(raw, "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		e := components[0].Event
		require.NotNil(t, e.Start)
		require.NotNil(t, e.End)
		assert.Equal(t, "2026-07-15T04:30:00Z", e.Start.Format(time.RFC3339))
		assert.Equal(t, "2026-07-15T05:30:00Z", e.End.Format(time.RFC3339))
		assert.Equal(t, "POSIX:<+0530>-5:30", e.EventTimeZone)
		loc, err := LoadZone(e.EventTimeZone)
		require.NoError(t, err)
		assert.Equal(t, "2026-07-15 10:00 +0530", e.Start.In(loc).Format("2006-01-02 15:04 MST"))
	})
	t.Run("DST Customized Time Zone northern and southern hemisphere", func(t *testing.T) {
		// Outlook-style Customized Time Zone with yearly DST rules (including
		// both Outlook's 5SU and RFC 5545's -1SU for "last Sunday").
		northern := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
			"BEGIN:VTIMEZONE\r\nTZID:Customized Time Zone\r\n" +
			"BEGIN:STANDARD\r\nDTSTART:16011101T020000\r\nRRULE:FREQ=YEARLY;BYDAY=1SU;BYMONTH=11\r\nTZOFFSETFROM:-0400\r\nTZOFFSETTO:-0500\r\nEND:STANDARD\r\n" +
			"BEGIN:DAYLIGHT\r\nDTSTART:16010301T020000\r\nRRULE:FREQ=YEARLY;BYDAY=2SU;BYMONTH=3\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0400\r\nEND:DAYLIGHT\r\n" +
			"END:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:winter@example.com\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Customized Time Zone:20270115T090000\r\nDURATION:PT1H\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:summer@example.com\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Customized Time Zone:20270715T090000\r\nRDATE;TZID=Customized Time Zone:20271115T090000\r\nDURATION:PT1H\r\nEND:VEVENT\r\n" +
			"END:VCALENDAR\r\n"
		components, err := ParseICS([]byte(northern), "", "")
		require.NoError(t, err)
		require.Len(t, components, 2)
		assert.Equal(t, "2027-01-15T14:00:00Z", components[0].Event.Start.Format(time.RFC3339))
		assert.Equal(t, "2027-07-15T13:00:00Z", components[1].Event.Start.Format(time.RFC3339))
		// Custom-VTIMEZONE RDATE is resolved to UTC so calrecur can expand it.
		assert.Equal(t, []string{"RDATE:20271115T140000Z"}, components[1].Event.Recurrence)

		southern := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
			"BEGIN:VTIMEZONE\r\nTZID:Customized Time Zone\r\n" +
			"BEGIN:STANDARD\r\nDTSTART:16010401T030000\r\nRRULE:FREQ=YEARLY;BYDAY=1SU;BYMONTH=4\r\nTZOFFSETFROM:+1300\r\nTZOFFSETTO:+1200\r\nEND:STANDARD\r\n" +
			"BEGIN:DAYLIGHT\r\nDTSTART:16010901T020000\r\nRRULE:FREQ=YEARLY;BYDAY=5SU;BYMONTH=9\r\nTZOFFSETFROM:+1200\r\nTZOFFSETTO:+1300\r\nEND:DAYLIGHT\r\n" +
			"END:VTIMEZONE\r\n" +
			"BEGIN:VEVENT\r\nUID:nz-winter@example.com\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Customized Time Zone:20270715T100000\r\nDURATION:PT1H\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:nz-summer@example.com\r\nDTSTAMP:20260101T000000Z\r\nDTSTART;TZID=Customized Time Zone:20270115T100000\r\nDURATION:PT1H\r\nEND:VEVENT\r\n" +
			"END:VCALENDAR\r\n"
		components, err = ParseICS([]byte(southern), "", "")
		require.NoError(t, err)
		require.Len(t, components, 2)
		assert.Equal(t, "2027-07-14T22:00:00Z", components[0].Event.Start.Format(time.RFC3339))
		assert.Equal(t, "2027-01-14T21:00:00Z", components[1].Event.Start.Format(time.RFC3339))
	})
	t.Run("unused unsupported zone", func(t *testing.T) {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTIMEZONE\r\nTZID:Custom/Test\r\nBEGIN:STANDARD\r\nDTSTART:20270101T000000\r\nTZOFFSETFROM:-0500\r\nTZOFFSETTO:-0500\r\nRDATE:20270301T020000\r\nEND:STANDARD\r\nEND:VTIMEZONE\r\nBEGIN:VEVENT\r\nUID:valid@example.com\r\nDTSTART:20270302T120000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		components, err := ParseICS([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		assert.Equal(t, "valid@example.com", components[0].UID)
	})
	t.Run("LoadZone rejects invalid POSIX rules", func(t *testing.T) {
		for _, bad := range []string{"POSIX:", "POSIX:bad", "POSIX:EST5EDT,M13.1.0,M11.1.0", "POSIX:UTC0\ninjected"} {
			_, err := LoadZone(bad)
			require.Error(t, err, bad)
		}
	})
}

func TestICSTolerantFormattingAndLenientSkipping(t *testing.T) {
	t.Run("escaped colon in text properties", func(t *testing.T) {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:colon@example.com\r\nDTSTART:20270302T120000Z\r\n" +
			"SUMMARY:Meeting\\: Q1 review\r\nLOCATION:Room\\: 4B, Floor 2\r\nDESCRIPTION:Link\\: https\\://example.org\\nPath\\: C:\\temp\r\n" +
			"END:VEVENT\r\nEND:VCALENDAR\r\n"
		components, err := ParseICS([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 1)
		assert.Equal(t, "Meeting: Q1 review", components[0].Summary)
		assert.Equal(t, "Room: 4B, Floor 2", components[0].Location)
		assert.Equal(t, "Link: https://example.org\nPath: C:\\temp", components[0].Description)
	})

	t.Run("all-day same-day DTEND and PT86400S duration", func(t *testing.T) {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\n" +
			"BEGIN:VEVENT\r\nUID:same-day@example.com\r\nDTSTART;VALUE=DATE:20270314\r\nDTEND;VALUE=DATE:20270314\r\nSUMMARY:Holiday\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:seconds-day@example.com\r\nDTSTART;VALUE=DATE:20270315\r\nDURATION:PT86400S\r\nSUMMARY:Conference\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:two-days@example.com\r\nDTSTART;VALUE=DATE:20270316\r\nDURATION:PT48H\r\nSUMMARY:Offsite\r\nEND:VEVENT\r\n" +
			"END:VCALENDAR\r\n"
		components, err := ParseICS([]byte(raw), "", "UTC")
		require.NoError(t, err)
		require.Len(t, components, 3)
		assert.Equal(t, "2027-03-14", components[0].Event.StartDate)
		assert.Equal(t, "2027-03-15", components[0].Event.EndDate)
		assert.Equal(t, "2027-03-15", components[1].Event.StartDate)
		assert.Equal(t, "2027-03-16", components[1].Event.EndDate)
		assert.Equal(t, "2027-03-16", components[2].Event.StartDate)
		assert.Equal(t, "2027-03-18", components[2].Event.EndDate)
	})

	t.Run("multiple VCALENDAR blocks in one file", func(t *testing.T) {
		first := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal1@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:First cal\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		second := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:cal2@example.com\r\nDTSTART:20270303T120000Z\r\nSUMMARY:Second cal\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		components, err := ParseICS([]byte(first+second), "", "")
		require.NoError(t, err)
		require.Len(t, components, 2)
		assert.Equal(t, "cal1@example.com", components[0].UID)
		assert.Equal(t, "cal2@example.com", components[1].UID)
		// Each retained raw must decode independently as one single-VEVENT VCALENDAR.
		for _, c := range components {
			e, ok, err := DecodeICS(c.Raw, []byte(`{}`), "")
			require.NoError(t, err)
			require.True(t, ok)
			assert.Equal(t, c.UID, e.ICalUID)
		}
	})

	t.Run("ParseICSLenient skips unreadable events and keeps valid siblings", func(t *testing.T) {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" +
			"BEGIN:VEVENT\r\nUID:good-1@example.com\r\nDTSTART:20270302T120000Z\r\nSUMMARY:Valid one\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nDTSTART:20270303T120000Z\r\nSUMMARY:Missing UID event\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:bad-zone@example.com\r\nDTSTART;TZID=No/SuchZone:20270304T120000\r\nSUMMARY:Bad zone event\r\nEND:VEVENT\r\n" +
			"BEGIN:VEVENT\r\nUID:good-2@example.com\r\nDTSTART:20270305T120000Z\r\nSUMMARY:Valid two\r\nEND:VEVENT\r\n" +
			"END:VCALENDAR\r\n"
		components, skipped, err := ParseICSLenient([]byte(raw), "", "")
		require.NoError(t, err)
		require.Len(t, components, 2)
		assert.Equal(t, "good-1@example.com", components[0].UID)
		assert.Equal(t, "good-2@example.com", components[1].UID)
		require.Len(t, skipped, 2)
		assert.Equal(t, 2, skipped[0].Index)
		assert.Equal(t, "Missing UID event", skipped[0].Summary)
		assert.Contains(t, skipped[0].Reason, "no UID")
		assert.Equal(t, 3, skipped[1].Index)
		assert.Equal(t, "bad-zone@example.com", skipped[1].UID)
		assert.Contains(t, skipped[1].Reason, "No/SuchZone")
	})

	t.Run("ParseICSLenient errors when every event is skipped", func(t *testing.T) {
		raw := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nDTSTART:20270303T120000Z\r\nSUMMARY:No UID\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		_, skipped, err := ParseICSLenient([]byte(raw), "", "")
		require.ErrorContains(t, err, "no valid VEVENT")
		require.Len(t, skipped, 1)
	})
}

func TestICSEventTextCommas(t *testing.T) {
	raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:dinner@example.com\r\nDTSTART:20270301T180000Z\r\n" +
		"SUMMARY:Dinner with Ann, Bob and Carol\r\nLOCATION:Room 1, West Wing\r\nDESCRIPTION:First\\, second, third\\nFourth\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"
	components, err := ParseICS([]byte(raw), "", "")
	require.NoError(t, err)
	require.Len(t, components, 1)
	assert.Equal(t, "Dinner with Ann, Bob and Carol", components[0].Summary)
	assert.Equal(t, "Room 1, West Wing", components[0].Location)
	assert.Equal(t, "First, second, third\nFourth", components[0].Description)
}

func TestParseICSLimitsRepeatedCalendarLines(t *testing.T) {
	previous := maxRetainedICSBytes
	maxRetainedICSBytes = 4096
	t.Cleanup(func() { maxRetainedICSBytes = previous })
	event := "BEGIN:VEVENT\r\nUID:%d@example.com\r\nDTSTAMP:20270301T120000Z\r\nDTSTART:20270302T120000Z\r\nEND:VEVENT\r\n"
	calendar := func(shared string, events int) []byte {
		var b strings.Builder
		b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nX-NOTE:" + shared + "\r\n")
		for i := range events {
			fmt.Fprintf(&b, event, i)
		}
		b.WriteString("END:VCALENDAR\r\n")
		return []byte(b.String())
	}

	components, err := ParseICS(calendar("short", 3), "", "")
	require.NoError(t, err)
	assert.Len(t, components, 3)

	_, err = ParseICS(calendar(strings.Repeat("x", 1500), 3), "", "")
	require.ErrorContains(t, err, "calendar is too large")
}

func TestParseICSRejectsYearZero(t *testing.T) {
	raw := strings.Replace(icsExample, "SUMMARY:", "RECURRENCE-ID;VALUE=DATE:00000101\r\nSUMMARY:", 1)
	_, err := ParseICS([]byte(raw), "", "")
	require.ErrorContains(t, err, "outside years 1 to 9999")
}
