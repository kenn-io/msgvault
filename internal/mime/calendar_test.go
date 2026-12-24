package mime

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calevent"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/unicode"
)

func TestCalendarMIMEParts(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	const calendar = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:example@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	// Malformed forwarded mail with a boundary must not expose embedded invites.
	raw := "From: host@example.com\r\nSubject: Example invite\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain\r\n\r\nExample body\r\n--a\r\nContent-Type: text/calendar; method=CANCEL\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte(calendar)) + "\r\n--a--\r\n--m\r\nContent-Type: application/octet-stream; name=invite.ics\r\n\r\n" + calendar + "\r\n--m\r\nContent-Type: message/rfc822; boundary=f\r\n\r\n--f\r\nContent-Type: text/calendar\r\n\r\n" + calendar + "\r\n--f--\r\n--m--\r\n"
	msg, err := Parse([]byte(raw))
	requirements.NoError(err)
	requirements.Len(msg.CalendarParts, 2)
	assertions.Equal(calendar, string(msg.CalendarParts[0].Content))
	assertions.Equal("CANCEL", msg.CalendarParts[0].Method)
	assertions.Equal(calendar, string(msg.CalendarParts[1].Content))
	assertions.Empty(msg.CalendarParts[1].Method)
	msg, err = Parse([]byte("Content-Type: text/calendar\r\n\r\n" + calendar))
	requirements.NoError(err)
	requirements.Len(msg.CalendarParts, 1)
	assertions.Equal(calendar, string(msg.CalendarParts[0].Content))

	t.Run("percent encoded", func(t *testing.T) {
		raw := "Content-Type: application/octet-stream\r\nContent-Disposition: attachment;\r\n filename*=UTF-8''R%C3%A9union%2Eics\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte(calendar))
		msg, err := Parse([]byte(raw))
		require.NoError(t, err)
		require.Len(t, msg.CalendarParts, 1)
		assert.Equal(t, calendar, string(msg.CalendarParts[0].Content))
	})

	t.Run("non-calendar attachment", func(t *testing.T) {
		msg, err := Parse([]byte("Content-Type: application/octet-stream; name=notes.txt\r\n\r\nnotes"))
		require.NoError(t, err)
		assert.Empty(t, msg.CalendarParts)
	})

	t.Run("application ics", func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		const calendar = "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"
		raw := "Content-Type: application/ics\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString([]byte(calendar))
		msg, err := Parse([]byte(raw))
		requirements.NoError(err)
		requirements.Len(msg.CalendarParts, 1)
		assertions.Equal(calendar, string(msg.CalendarParts[0].Content))
	})
}

func TestCalendarFoldedUTF8(t *testing.T) {
	calendar := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:example\r\nDTSTART:20260101T120000Z\r\nSUMMARY:Caf\xc3\r\n \xa9 review\r\nDESCRIPTION:" +
		strings.Repeat("Please review the agenda before the meeting. ", 30) + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for _, charset := range []string{"; charset=utf-8", ""} {
		body := strings.Repeat("Please meet at the caf\xe9. ", 30)
		raw := "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: text/plain\r\n\r\n" + body +
			"\r\n--m\r\nContent-Type: text/calendar" + charset + "\r\n\r\n" + calendar + "\r\n--m--\r\n"
		msg := mustParse(t, []byte(raw))
		plain := mustParse(t, []byte("Content-Type: text/plain\r\n\r\n"+body))
		assert.Equal(t, plain.BodyText, msg.BodyText)
		require.Len(t, msg.CalendarParts, 1)
		events, err := calevent.ParseICS(msg.CalendarParts[0].Content, "", "")
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "Café review", events[0].Summary, "charset %q", charset)
	}
}

func TestCalendarDeclaredEncoding(t *testing.T) {
	const title = "日本語の会議のお知らせ"
	shiftJIS, err := japanese.ShiftJIS.NewEncoder().String(title)
	require.NoError(t, err)
	russian, err := charmap.ISO8859_5.NewEncoder().String("Встреча")
	require.NoError(t, err)
	windows, err := charmap.Windows1251.NewEncoder().String("Встреча")
	require.NoError(t, err)
	for _, tc := range []struct {
		kind, label, encoded, want string
		attached                   bool
	}{
		{"text/calendar", "windows-1251", windows, "Встреча", true},
		{"text/calendar", "iso-8859-1", shiftJIS, title, false},
		{"text/calendar", "iso8859_5", russian, "Встреча", false},
		{"text/calendar", "iso8859_5", russian, "Встреча", true},
		{"application/ics", "iso8859_5", russian, "Встреча", true},
		{"application/octet-stream", "hz-gb-2312", "~{VPND~}", "中文", true},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			calendar := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:example\r\nDTSTART:20260101T120000Z\r\nSUMMARY:" + tc.encoded + "\r\nATTENDEE;CN=" + tc.encoded + ":mailto:guest@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			raw := "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\nContent-Type: " + tc.kind + "; charset=" + tc.label + "\r\n"
			if tc.attached {
				raw += "Content-Disposition: attachment; filename=invite.ics\r\n"
			}
			msg := mustParse(t, []byte(raw+"Content-Transfer-Encoding: base64\r\n\r\n"+base64.StdEncoding.EncodeToString([]byte(calendar))+"\r\n--m--\r\n"))
			require.Len(t, msg.CalendarParts, 1)
			events, err := calevent.ParseICS(msg.CalendarParts[0].Content, "", "")
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, tc.want, events[0].Summary)
			saved, ok, err := calevent.DecodeICS(events[0].Raw, []byte("{}"), "")
			require.NoError(t, err)
			require.True(t, ok)
			require.Len(t, saved.Attendees, 1)
			assert.Equal(t, tc.want, saved.Attendees[0].DisplayName)
			if tc.attached {
				require.Len(t, msg.Attachments, 1)
				if tc.label == "windows-1251" {
					calendar = strings.ReplaceAll(calendar, tc.encoded, tc.want)
				}
				assert.Equal(t, []byte(calendar), msg.Attachments[0].Content)
			}
		})
	}
}

func TestCalendarUTF16WithoutBOM(t *testing.T) {
	// 胜 encodes as DC 80 in UTF-16LE, also a valid UTF-8 sequence.
	for _, summary := range []string{"ऊर्जा café", "胜"} {
		t.Run(summary, func(t *testing.T) {
			calendar := "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VEVENT\r\nUID:example\r\nDTSTART:20260101T120000Z\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
			data, err := unicode.UTF16(unicode.LittleEndian, unicode.IgnoreBOM).NewEncoder().Bytes([]byte(calendar))
			require.NoError(t, err)
			raw := "Content-Type: text/calendar; charset=utf-16le\r\nContent-Transfer-Encoding: base64\r\n\r\n" + base64.StdEncoding.EncodeToString(data)
			msg := mustParse(t, []byte(raw))
			require.Len(t, msg.CalendarParts, 1)
			events, err := calevent.ParseICS(msg.CalendarParts[0].Content, "", "")
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, summary, events[0].Summary)
		})
	}
}
