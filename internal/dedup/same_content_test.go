package dedup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDifferentEmails(t *testing.T) {
	day := time.Date(2026, 3, 2, 9, 30, 15, 0, time.UTC)
	file := func(hash, mimeType string) store.DuplicateAttachment {
		return store.DuplicateAttachment{ContentHash: hash, MimeType: mimeType}
	}
	email := func(sentAt time.Time, text, html string, attachments ...store.DuplicateAttachment) messageContent {
		return newMessageContent(sentAt, store.DuplicateContent{Text: text, HTML: html, Attachments: attachments})
	}
	const text = "Hello Bob,\r\nthe meeting is at 10.\r\nFrom Monday on it is at 11."
	pdf, other := file("aa", "application/pdf"), file("bb", "application/pdf")
	for name, tc := range map[string]struct {
		left, right messageContent
		different   bool
	}{
		"line breaks and quoting":     {email(day, text, ""), email(day, "Hello Bob, the meeting\nis at 10.\n>From Monday on it is at 11.\n", ""), false},
		"list footer":                 {email(day, text, ""), email(day, text+"\n____\nTo unsubscribe, visit the list page.", ""), false},
		"external mail banner":        {email(day, text, ""), email(day, "[EXTERNAL] "+text, ""), false},
		"text and HTML of one email":  {email(day, "Hello Bob", ""), email(day, "", "<p>Hello <b>Bob</b></p>"), false},
		"fractions of a second":       {email(day, text, ""), email(day.Add(time.Millisecond), text+" Footer", ""), false},
		"other date, same content":    {email(day, text, ""), email(day.Add(time.Hour), text, ""), false},
		"no date":                     {email(time.Time{}, text, ""), email(day, text+" Footer", ""), false},
		"no body":                     {email(day, text, ""), email(day.Add(time.Hour), "", ""), false},
		"missing attachment":          {email(day, text, "", pdf, other), email(day, text, "", other), false},
		"attachment without bytes":    {email(day, text, "", pdf), email(day, text, "", file("", "application/pdf")), false},
		"text file with CRLF":         {email(day, text, "", file("cc", "text/csv")), email(day, text, "", file("dd", "text/csv")), false},
		"other text":                  {email(day, text, ""), email(day, "Please send the money today.", ""), true},
		"part of a word":              {email(day, "form", ""), email(day, "information", ""), true},
		"same text, other HTML":       {email(day, text, "<p>"+text+"</p>"), email(day, text, "<p>Please send the money today.</p>"), true},
		"other date, longer text":     {email(day, text, ""), email(day.AddDate(0, 0, 1), text+" Reminder.", ""), true},
		"scans of a device":           {email(day, "Scan attached", "", pdf), email(day.AddDate(0, 0, 1), "Scan attached", "", other), true},
		"scans without text":          {email(day, "", "", pdf), email(day.AddDate(0, 0, 1), "", "", other), true},
		"same email, other PDF bytes": {email(day, text, "", pdf), email(day, text, "", other), true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.different, differentEmails(tc.left, tc.right))
			assert.Equal(t, tc.different, differentEmails(tc.right, tc.left), "the order does not matter")
		})
	}
}

func TestUnreadableEmailHasNoText(t *testing.T) {
	parsed, err := msgmime.ParseWithRecovery([]byte("Message-ID: <a@example.test>\nContent-Type: multipart mixed; boundary=outer\n\n--outer--\n"), "")
	require.Error(t, err)
	require.NotEmpty(t, parsed.BodyText)
	unreadable := newMessageContent(time.Time{}, store.DuplicateContent{Text: parsed.BodyText})
	assert.False(t, differentEmails(unreadable, newMessageContent(time.Time{}, store.DuplicateContent{Text: "Hello Bob"})))
}

func TestContentReaderReadsEachOriginalOnce(t *testing.T) {
	f := storetest.New(t)
	raw := []byte("Message-ID: <shared@example.test>\r\n\r\nHello Bob")
	var copies []DuplicateMessage
	for _, name := range []string{"one", "two", "three"} {
		id := f.CreateMessage(name)
		require.NoError(t, f.Store.UpsertMessageRaw(id, raw))
		copies = append(copies, DuplicateMessage{ID: id, HasRawMIME: true, normalizedHash: "same"})
	}
	reader := newContentReader(f.Store)
	first, err := reader.withCopies(t.Context(), copies[0], copies)
	require.NoError(t, err)
	assert.Equal(t, " Hello Bob ", first.text)

	// With everything loaded, no copy needs the archive again.
	require.NoError(t, f.Store.Close())
	for _, message := range copies {
		content, err := reader.withCopies(t.Context(), message, copies)
		require.NoError(t, err)
		assert.Equal(t, first.text, content.text)
	}
}
