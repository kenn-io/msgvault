package imap

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClientMultipartDraftReplacement(t *testing.T) {
	raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nSubject: Example\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n--alt\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <b>world</b></p>\r\n--alt--\r\n")
	draft, err := BuildIMAPDraftReplacement(raw, "Hello friend", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "<new@example.com>")
	require.NoError(t, err)
	require.Contains(t, draft.Parsed.BodyText, "Hello friend")
	require.Contains(t, draft.Parsed.BodyHTML, "<b>friend</b>")
}

func TestClientRichDraftPartsAndSafety(t *testing.T) {
	alternative := "Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n--a\r\nContent-Type: multipart/related; boundary=r\r\n\r\n--r\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello <b>world</b><img src=\"cid:pic\"></p>\r\n--r\r\nContent-Type: image/png\r\nContent-ID: <pic>\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJj\r\n--r--\r\n--a--\r\n"
	headers := "From: sender@example.com\r\nTo: recipient@example.com\r\nReply-To: reply@example.com\r\nIn-Reply-To: <parent@example.com>\r\nX-Custom: retained\r\nMIME-Version: 1.0\r\n"
	mixed := headers + "Content-Type: multipart/mixed; boundary=m\r\n\r\n--m\r\n" + alternative + "--m\r\nContent-Type: application/octet-stream; name=file.bin\r\nContent-Disposition: attachment; filename=file.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nMTIzNA==\r\n--m--\r\n"
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got, err := BuildIMAPDraftReplacement([]byte(mixed), "Hello friend", now, "new@example.com")
	require.NoError(t, err)
	require.Contains(t, got.Parsed.BodyHTML, `<b>friend</b><img src="cid:pic">`)
	require.Contains(t, string(got.Raw), "\r\nYWJj\r\n")
	require.Contains(t, string(got.Raw), "\r\nMTIzNA==\r\n")
	require.Contains(t, string(got.Raw), "X-Custom: retained\r\n")
	require.Contains(t, string(got.Raw), "In-Reply-To: <parent@example.com>\r\n")
	for name, raw := range map[string]string{
		"mismatched alternatives": strings.Replace(mixed, "Hello world\r\n--a", "Different world\r\n--a", 1),
		"body is a file":          strings.Replace(mixed, "Content-Type: text/plain; charset=utf-8", "Content-Type: text/plain; charset=utf-8; name=body.txt", 1),
		"duplicate plain":         strings.Replace(mixed, "Content-Type: multipart/related; boundary=r", "Content-Type: text/plain", 1),
		"unknown alternative":     strings.Replace(mixed, "Content-Type: multipart/related; boundary=r", "Content-Type: multipart/signed; boundary=r", 1),
		"ambiguous sibling":       strings.Replace(mixed, "--m--", "--m\r\nContent-Type: text/html\r\n\r\n<p>stale</p>\r\n--m--", 1),
		"top-level file":          strings.Replace(mixed, "MIME-Version: 1.0", "Content-Disposition: attachment; filename=message.eml\r\nMIME-Version: 1.0", 1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := BuildIMAPDraftReplacement([]byte(raw), "Hello friend", now, "new@example.com")
			require.Error(t, err)
		})
	}
}

func TestClientRichDraftTextEdits(t *testing.T) {
	for _, tc := range []struct{ name, plain, html, edit, want string }{
		{"unicode and entities", "Héllo & team", "<div>Héllo &amp; <b>team</b></div>", "Héllo & friends", "<b>friends</b>"},
		{"line breaks", "First\nSecond", "<div>First<br>Second</div>", "First\nThird", "<div>First<br>Third</div>"},
		{"joined paragraphs", "First\nSecond", "<p>First</p><p>Second</p>", "First Second", "<p>First Second</p>"},
		{"insert markup as text", "Hello", "<b>Hello</b>", "Hello <team>", "<b>Hello &lt;team&gt;</b>"},
		{"empty replacement", "Hello", "<b>Hello</b>", "", "<b></b>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + tc.plain + "\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + tc.html + "\r\n--a--\r\n"
			got, err := BuildIMAPDraftReplacement([]byte(raw), tc.edit, time.Time{}, "new@example.com")
			require.NoError(t, err)
			require.Equal(t, tc.edit, strings.TrimSpace(got.Parsed.BodyText))
			require.Contains(t, got.Parsed.BodyHTML, tc.want)
		})
	}
}

func TestClientRichDraftEmptyThenEdit(t *testing.T) {
	raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<b>Hello</b>\r\n--a--\r\n")
	empty, err := BuildIMAPDraftReplacement(raw, "", time.Time{}, "first@example.com")
	require.NoError(t, err)
	require.Empty(t, empty.Parsed.BodyText)
	edited, err := BuildIMAPDraftReplacement(empty.Raw, "Again", time.Time{}, "second@example.com")
	require.NoError(t, err)
	require.Equal(t, "Again", edited.Parsed.BodyText)
	require.Contains(t, edited.Parsed.BodyHTML, "<b>Again</b>")
}
