package mime

import (
	"encoding/base64"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseAutomationSignals(t *testing.T) {
	for _, tt := range []struct {
		name, headers string
		want          AutomationSignals
	}{
		{"ordinary", "", AutomationSignals{}},
		{"autorespond false", "X-Autorespond: FaLsE\n", AutomationSignals{}},
		{"autorespond zero", "X-Autorespond: 0\n", AutomationSignals{}},
		{"autorespond custom", "X-Autorespond: vacation\n", AutomationSignals{AutoSubmitted: true}},
		{"reaction attachment", "Content-Type: text/vnd.google.email-reaction+json\nContent-Disposition: attachment\n", AutomationSignals{}},
		{"list id", "List-Id: Updates <updates.example.test>\n", AutomationSignals{ListID: true}},
		{"bulk", "Precedence: BuLk\n", AutomationSignals{PrecedenceBulk: true}},
		{"list", "Precedence: list\n", AutomationSignals{PrecedenceBulk: true}},
		{"junk", "Precedence: junk\n", AutomationSignals{PrecedenceBulk: true}},
		{"normal priority", "Precedence: normal\n", AutomationSignals{}},
		{"unsubscribe", "List-Unsubscribe: <mailto:leave@example.test>\n", AutomationSignals{ListUnsubscribe: true}},
		{"empty unsubscribe", "List-Unsubscribe:\n", AutomationSignals{ListUnsubscribe: true}},
		{"reply address", "Reply-To: Alex Example <alex@example.test>\n", AutomationSignals{}},
		{"no reply", "Reply-To: Example <NO-REPLY+case@example.test>\n", AutomationSignals{ReplyToNoReply: true}},
		{"multiple reply addresses with explicit no reply", "Reply-To: alex@example.test, noreply@example.test\n", AutomationSignals{ReplyToNoReply: true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := "From: alex@example.test\nSubject: Ordinary message\n" + tt.headers + "\nIs this available?\n"
			msg, err := Parse([]byte(raw))
			require.NoError(t, err)
			assert.Equal(t, tt.want, msg.AutomationSignals())
		})
	}
}

func TestMixedReactionWithQuestion(t *testing.T) {
	raw := "From: alex@example.test\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n" +
		"--x\r\nContent-Type: text/plain\r\n\r\nCan you review this?\r\n" +
		"--x\r\nContent-Type: text/vnd.google.email-reaction+json\r\nContent-Disposition: inline\r\n\r\n" +
		`{"version":1,"emoji":"👍"}` + "\r\n--x--\r\n"
	msg, err := Parse([]byte(raw))
	require.NoError(t, err)
	assert.False(t, msg.AutomationSignals().ReactionPart)
}

// Files beside a reaction are not a reply, wherever they sit among its siblings.
func TestReactionWithSiblingFiles(t *testing.T) {
	multipart := func(kind, boundary string, parts ...string) string {
		return "Content-Type: multipart/" + kind + "; boundary=" + boundary + "\r\n\r\n--" + boundary + "\r\n" +
			strings.Join(parts, "\r\n--"+boundary+"\r\n") + "\r\n--" + boundary + "--\r\n"
	}
	const (
		text     = "Content-Type: text/plain\r\n\r\nAlex reacted to your message"
		html     = "Content-Type: text/html\r\n\r\n<p>Alex reacted to your message</p>"
		reaction = "Content-Type: text/vnd.google.email-reaction+json\r\n\r\n{\"version\":1,\"emoji\":\"👍\"}"
		inline   = "Content-Type: image/gif\r\nContent-Disposition: inline\r\n\r\nGIF89a"
		file     = "Content-Type: image/jpeg\r\nContent-Disposition: attachment; filename=photo.jpg\r\n\r\nphoto"
		reply    = "Content-Type: text/plain\r\n\r\nCan you review this?"
	)
	body := multipart("alternative", "alt", text, reaction, html)
	for _, tt := range []struct {
		name, content string
		want          bool
	}{
		{"related images and two files after the reaction", multipart("mixed", "mixed", multipart("related", "rel", body, inline, inline), file, file), true},
		{"file before a bare reaction", multipart("mixed", "mixed", file, reaction), true},
		{"file before the reaction body", multipart("mixed", "mixed", file, body), true},
		{"reply nested after a file", multipart("mixed", "mixed", body, file, multipart("related", "rel", reply, inline)), false},
		{"reply nested before a file", multipart("mixed", "mixed", multipart("related", "rel", inline, reply), body, file), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := Parse([]byte("From: alex@example.test\r\nMIME-Version: 1.0\r\n" + tt.content))
			require.NoError(t, err)
			assert.Equal(t, AutomationSignals{ReactionPart: tt.want}, msg.AutomationSignals())
		})
	}
}

func TestParseAutomationNestedCalendar(t *testing.T) {
	storedMIME := func(parts string) string {
		return "From: alex@example.test\r\nTo: me@example.test\r\nSubject: Planning\r\nMIME-Version: 1.0\r\n" +
			"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" + parts + "--outer--\r\n"
	}

	payload := make([]byte, 256<<10)
	_, err := rand.NewChaCha8([32]byte{2}).Read(payload)
	require.NoError(t, err)
	const text = "--outer\r\nContent-Type: text/plain\r\n\r\nCan you join?\r\n"
	const calendar = "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"
	attachment := "--outer\r\nContent-Type: application/pdf\r\nContent-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString(payload) + "\r\n"
	for _, tt := range []struct {
		name string
		raw  string
		want bool
	}{
		{"a calendar part after a large attachment, nested in an alternative",
			storedMIME(attachment + "--outer\r\nContent-Type: multipart/alternative; boundary=inner\r\n\r\n" +
				"--inner\r\nContent-Type: text/plain\r\n\r\nCan you join?\r\n--inner\r\nContent-Type: text/calendar; method=REQUEST\r\n\r\n" + calendar + "--inner--\r\n"), true},
		{"a body line that quotes a calendar header",
			storedMIME("--outer\r\nContent-Type: text/plain\r\n\r\nCan you join? The invite source starts with\r\nContent-Type: text/calendar\r\n"), false},
		{"no calendar part", storedMIME(text + attachment), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := Parse([]byte(tt.raw))
			require.NoError(t, err)
			assert.Equal(t, AutomationSignals{CalendarPart: tt.want}, msg.AutomationSignals())
			assert.Equal(t, tt.want, msg.HasCalendarPart)
		})
	}
}

func TestAutoSubmittedKeywordSyntax(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  bool
	}{
		{"no", false},
		{"NO", false},
		{"no (manually submitted)", false},
		{"no; x-origin=manual", false},
		{"(manual (nested)) NO (owner); x-origin=manual", false},
		{`(escaped \) comment) no`, false},
		{`no "owner"`, false},
		{"auto-replied", true},
		{"auto-replied (out of office); x-origin=vacation", true},
		{"(generated) auto-generated; x-origin=cron", true},
	} {
		t.Run(tt.value, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			raw := "From: alex@example.test\nAuto-Submitted: " + tt.value + "\n\nCan you review?"
			msg, err := Parse([]byte(raw))
			requirements.NoError(err)
			requirements.NotNil(msg)
			assertions.Equal(tt.value, msg.AutoSubmitted)
			assertions.Equal(tt.want, msg.AutomationSignals().AutoSubmitted)
		})
	}
}

func TestXAutoreplyCountsOnlyAffirmativeValues(t *testing.T) {
	for _, tt := range []struct {
		value string
		want  bool
	}{
		{"yes", true},
		{"YES", true},
		{"true", true},
		{"1", true},
		{" yes ", true},
		{"no", false},
		{"No", false},
		{"false", false},
		{"0", false},
		{"", false},
		{"   ", false},
	} {
		t.Run(tt.value, func(t *testing.T) {
			raw := "From: alex@example.test\nX-Autoreply: " + tt.value + "\n\nI am out of the office until Monday."
			msg, err := Parse([]byte(raw))
			require.NoError(t, err)
			assert.Equal(t, AutomationSignals{AutoSubmitted: tt.want}, msg.AutomationSignals())
		})
	}
}

func TestReadReceiptRequiresTopLevelReport(t *testing.T) {
	const (
		text        = "Content-Type: text/plain\r\n\r\nThe venue is confirmed.\r\n"
		disposition = "Final-Recipient: rfc822; alex@example.test\r\nDisposition: manual-action/MDN-sent-manually; displayed\r\n"
		receipt     = "Content-Type: message/disposition-notification\r\n\r\n" + disposition
	)
	multipart := func(contentType, boundary string, parts ...string) string {
		delimiter := "--" + boundary + "\r\n"
		return "Content-Type: " + contentType + "; boundary=" + boundary + "\r\n\r\n" +
			delimiter + strings.Join(parts, delimiter) + "--" + boundary + "--\r\n"
	}
	report := multipart("multipart/report; report-type=disposition-notification", "report", text, receipt)
	for _, tt := range []struct {
		name, content string
		want          bool
	}{
		{"manually sent read receipt", report, true},
		{"different letter case and quoting", multipart(`Multipart/Report; Report-Type="Disposition-Notification"`, "report", text,
			"Content-Type: Message/Disposition-Notification\r\n\r\n"+disposition), true},
		{"receipt attached to a reply", multipart("multipart/mixed", "mixed", text, receipt), false},
		{"whole report nested in a reply", multipart("multipart/mixed", "mixed", text, report), false},
		{"receipt forwarded as a message", multipart("multipart/mixed", "mixed", text, "Content-Type: message/rfc822\r\n\r\n"+report), false},
		{"report of another type", multipart("multipart/report; report-type=delivery-status", "report", text, receipt), false},
		{"report without a disposition part", multipart("multipart/report; report-type=disposition-notification", "report", text), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg, err := Parse([]byte("From: alex@example.test\r\nMIME-Version: 1.0\r\n" + tt.content))
			require.NoError(t, err)
			assert.Equal(t, AutomationSignals{ReadReceipt: tt.want}, msg.AutomationSignals())
		})
	}
}

func TestIsNoReplyAddress(t *testing.T) {
	for _, tt := range []struct {
		address string
		want    bool
	}{
		{"alex@example.test", false},
		{"alex+questions@example.test", false},
		{"no-reply@example.test", true},
		{"do-not-reply+case@example.test", true},
		{"service.noreply@example.test", true},
		{"service.donotreply@example.test", true},
		{"info@example.test", false},
		{"support@example.test", false},
		{"hello@example.test", false},
		{"team@example.test", false},
		{"alex@no-reply.example.test", false},
		{"noreply", false},
		{"", false},
	} {
		t.Run(tt.address, func(t *testing.T) {
			assert.Equal(t, tt.want, IsNoReplyAddress(tt.address))
		})
	}
}

// MIME content must not masquerade as top-level automation evidence.
// This catches accidentally inspecting body text or nested message headers.
func FuzzParseAutomationBodyIsolation(f *testing.F) {
	f.Add("Auto-Submitted: auto-replied\nList-Unsubscribe: yes\n")
	f.Add("Content-Type: text/calendar\nReply-To: noreply@example.test\n")
	f.Add("Is this available?\r\n")
	f.Fuzz(func(t *testing.T, body string) {
		if len(body) > 4096 {
			t.Skip()
		}
		msg, err := Parse([]byte("From: alex@example.test\nContent-Type: text/plain; charset=utf-8\n\n" + body))
		require.NoError(t, err)
		assert.Equal(t, AutomationSignals{}, msg.AutomationSignals())
	})
}
