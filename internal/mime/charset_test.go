package mime

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime/quotedprintable"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
)

const charsetHTML = "<html><body><p>Sehr geehrte Damen und Herren, ich wende mich wegen der Heizkörper an Sie.</p><div>Dies ist ein Hinweis zur Ablesung. Bitte senden Sie die Angaben im Laufe der kommenden Woche an die Verwaltung.</div><p>Mit freundlichen Grüßen</p></body></html>"
const charsetText = "Sehr geehrte Damen und Herren, ich wende mich wegen der Heizkörper an Sie.\n\nDies ist ein Hinweis zur Ablesung. Bitte senden Sie die Angaben im Laufe der kommenden Woche an die Verwaltung.\n\nMit freundlichen Grüßen"

func charsetPart(t *testing.T, charset, transfer, body string) string {
	t.Helper()
	switch transfer {
	case "quoted-printable":
		var buf bytes.Buffer
		w := quotedprintable.NewWriter(&buf)
		_, err := w.Write([]byte(body))
		require.NoError(t, err)
		require.NoError(t, w.Close())
		body = buf.String()
	case "base64":
		body = base64.StdEncoding.EncodeToString([]byte(body))
	}
	return fmt.Sprintf("Content-Type: text/html; charset=%s\r\nContent-Transfer-Encoding: %s\r\n\r\n%s", charset, transfer, body)
}

func TestParse_DeclaredLegacyBodies(t *testing.T) {
	for _, tc := range []struct {
		label string
		enc   encoding.Encoding
		text  string
		want  string
	}{
		{"iso8859_5", charmap.ISO8859_5, "Привет", ""},
		{"cp-28595", charmap.ISO8859_5, "Привет", ""},
		{"windows-1251", charmap.Windows1251, strings.Repeat("Thank you for your message. Please send us the documents before the meeting next week. ", 6) + "Иван Петров", ""},
		{"iso-8859-1", japanese.ShiftJIS, strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10), ""},
		{"windows-1251", nil, "Привет", ""},
		{"us-ascii", japanese.ShiftJIS, strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10), ""},
		{"utf-8", nil, "café\x92s", "café’s"},
		{"us-ascii", nil, "café\x92s", "café’s"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			body := tc.text
			if tc.enc != nil {
				var err error
				body, err = tc.enc.NewEncoder().String(body)
				require.NoError(t, err)
			}
			msg := mustParse(t, []byte("Content-Type: text/plain; charset="+tc.label+"\r\n\r\n"+body))
			if tc.want == "" {
				tc.want = tc.text
			}
			assert.Equal(t, tc.want, msg.BodyText)
		})
	}
}

func TestParse_DeclaredHTMLMeta(t *testing.T) {
	want := strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10)
	body, err := japanese.ShiftJIS.NewEncoder().String(want)
	require.NoError(t, err)
	for _, tc := range []struct {
		label, body, want string
		multipart         bool
	}{
		{"shift_jis", "\x82\xb1\x82\xf1\x82\xc9\x82\xbf\x82\xcd", "こんにちは", false},
		{"iso-2022-jp", "\x1b$BF|K\\\x1b(B", "日本", true},
		{"hz-gb-2312", "~{VPND~}", "中文", true},
		{"windows-1252", body, want, false},
		{"utf-8", body, want, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			prefix := "<meta charset=" + tc.label + ">"
			raw := "Content-Type: text/html\r\n\r\n" + prefix + tc.body
			if tc.multipart {
				raw = "Content-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\n" + raw + "\r\n--b--\r\n"
			}
			assert.Equal(t, prefix+tc.want, mustParse(t, []byte(raw)).BodyHTML)
		})
	}
}

func TestParse_DeclaredHTMLAttachmentOnly(t *testing.T) {
	raw := "Content-Type: text/html; charset=utf-8\r\nContent-Disposition: attachment; filename=file.html\r\n\r\n<p>Attached</p>"
	msg := mustParse(t, []byte(raw))
	assert.Empty(t, msg.BodyHTML)
	assert.Empty(t, msg.BodyText)
	require.Len(t, msg.Attachments, 1)
}

func TestParse_DeclaredLegacyAttachment(t *testing.T) {
	const data = "\xbf\xe0\xd8\xd2\xd5\xe2"
	raw := "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain; charset=iso8859_5\r\n\r\n" + data + "\r\n--b\r\nContent-Type: text/plain; charset=iso8859_5; name=file.txt\r\n\r\n" + data + "\r\n--b--\r\n"
	msg := mustParse(t, []byte(raw))
	require.Len(t, msg.Attachments, 1)
	assert.Equal(t, []byte(data), msg.Attachments[0].Content)
}

// The German prose makes the charset detector prefer Windows-1252 over valid UTF-8.
// Short fragments do not reproduce the reported corruption.
func TestParse_DeclaredUTF8Bodies(t *testing.T) {
	for _, tc := range []struct{ kind, charset, transfer string }{
		{"html", "utf-8", "quoted-printable"},
		{"html", "UTF8", "base64"},
		{"html", "unicode-1-1-utf-8", "quoted-printable"},
		{"plain", "utf-8", ""},
		{"named", "utf-8", "quoted-printable"},
		{"inline", "utf-8", "quoted-printable"},
	} {
		t.Run(tc.kind+"/"+tc.charset+"/"+tc.transfer, func(t *testing.T) {
			assert := assert.New(t)

			part := charsetPart(t, tc.charset, tc.transfer, charsetHTML)
			wantHTML := charsetHTML
			switch tc.kind {
			case "plain":
				part = "Content-Type: text/plain; charset=utf-8\r\n\r\n" + charsetText
				wantHTML = ""
			case "named":
				part = strings.Replace(part, "charset=utf-8", "charset=utf-8; name=body.html", 1)
			case "inline":
				part = "Content-Disposition: inline; filename=body.html\r\n" + part
			}
			msg := mustParse(t, []byte(part))
			assert.Equal(wantHTML, msg.BodyHTML)
			assert.Equal(charsetText, msg.BodyText)
		})
	}
}

func TestParse_DeclaredUTF8NestedBodyPreservesAttachments(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	body := charsetPart(t, "utf-8", "quoted-printable", charsetHTML)
	raw := []byte("Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: multipart/alternative; boundary=alt\r\n\r\n" +
		"--alt\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPreferred plain body.\r\n" +
		"--alt\r\n" + body + "\r\n--alt--\r\n" +
		"--outer\r\nContent-Disposition: attachment; filename=explicit.html\r\n" + body + "\r\n" +
		"--outer\r\nContent-Disposition: inline; filename=inline.html\r\nContent-ID: <file@example.org>\r\n" + body + "\r\n--outer--\r\n")
	msg := mustParse(t, raw)
	assert.Equal("Preferred plain body.", msg.BodyText)
	assert.Equal(charsetHTML, msg.BodyHTML)
	require.Len(msg.Attachments, 2)
	for i, filename := range []string{"explicit.html", "inline.html"} {
		got := msg.Attachments[i]
		assert.Equal(filename, got.Filename)
		assert.Equal([]byte(charsetHTML), got.Content)
	}
}

func TestParse_DeclaredUTF8WithMalformedAttachment(t *testing.T) {
	raw := []byte("Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\n" + charsetPart(t, "utf-8", "quoted-printable", charsetHTML) + "\r\n" +
		"--outer\r\nContent-Type: text/plain; charset=utf-7\r\nContent-Disposition: attachment; filename=broken.txt\r\n\r\n" + charsetText + " +invalid!\r\n--outer--\r\n")
	assert := assert.New(t)
	msg := mustParse(t, raw)
	assert.Equal(charsetHTML, msg.BodyHTML)
	assert.Equal(charsetText, msg.BodyText)
	require.Len(t, msg.Attachments, 1)
	assert.Equal("broken.txt", msg.Attachments[0].Filename)
}

func TestParse_InvalidDeclaredUTF8StillRecovered(t *testing.T) {
	body := strings.ReplaceAll(strings.ReplaceAll(charsetHTML, "ö", "\xf6"), "Grüßen", "Gr\xfc\xdfen")
	msg := mustParse(t, []byte(charsetPart(t, "utf-8", "quoted-printable", body)))
	assert.Equal(t, charsetHTML, msg.BodyHTML)
	assert.Equal(t, charsetText, msg.BodyText)
}

func TestParse_ISO88591TreatedAsWindows1252(t *testing.T) {
	const (
		win1252Bytes = "\x93Hello\x94 \x96 it\x92s \x805"
		wantText     = "\u201cHello\u201d \u2013 it\u2019s \u20ac5"
	)

	// Short and long bodies across ISO-8859-1 aliases, US-ASCII, and undeclared charsets.
	longBytes := strings.Repeat("Plain English prose before punctuation. ", 6) + win1252Bytes
	wantLong := strings.Repeat("Plain English prose before punctuation. ", 6) + wantText

	for _, tc := range []struct {
		name   string
		header string
		body   string
		want   string
	}{
		{"iso-8859-1 short", "Content-Type: text/plain; charset=iso-8859-1", win1252Bytes, wantText},
		{"iso-8859-1 long", "Content-Type: text/plain; charset=ISO-8859-1", longBytes, wantLong},
		{"iso8859-1 alias", "Content-Type: text/plain; charset=iso8859-1", win1252Bytes, wantText},
		{"iso8859_1 alias", "Content-Type: text/plain; charset=iso8859_1", win1252Bytes, wantText},
		{"iso88591 alias", "Content-Type: text/plain; charset=iso88591", win1252Bytes, wantText},
		{"iso_8859-1 alias", "Content-Type: text/plain; charset=iso_8859-1", win1252Bytes, wantText},
		{"iso_8859-1:1987 alias", "Content-Type: text/plain; charset=iso_8859-1:1987", win1252Bytes, wantText},
		{"us-ascii long", "Content-Type: text/plain; charset=us-ascii", longBytes, wantLong},
		{"undeclared long", "Content-Type: text/plain", longBytes, wantLong},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "From: alice@example.com\r\nSubject: Test\r\n" + tc.header + "\r\n\r\n" + tc.body
			msg := mustParse(t, []byte(raw))
			assert.Equal(t, tc.want, msg.BodyText)
		})
	}

	t.Run("html body", func(t *testing.T) {
		raw := "From: alice@example.com\r\nSubject: HTML\r\nContent-Type: text/html; charset=iso-8859-1\r\n\r\n<p>" + win1252Bytes + "</p>"
		msg := mustParse(t, []byte(raw))
		assert.Equal(t, "<p>"+wantText+"</p>", msg.BodyHTML)
		assert.Equal(t, wantText, msg.BodyText)
	})

	t.Run("RFC 2047 headers and RFC 2231 filename", func(t *testing.T) {
		raw := strings.Join([]string{
			"From: =?ISO-8859-1?Q?Ren=E9_=96_O=92Brien?= <rene@example.com>",
			"Subject: =?iso-8859-1?Q?=93Quote=94_=805?=",
			"Content-Type: multipart/mixed; boundary=b",
			"",
			"--b",
			"Content-Type: text/plain; charset=iso-8859-1",
			"",
			win1252Bytes,
			"--b",
			"Content-Type: application/octet-stream",
			"Content-Disposition: attachment; filename*=ISO-8859-1''%93invoice%94-%805.pdf",
			"",
			"PDF",
			"--b--",
			"",
		}, "\r\n")
		msg := mustParse(t, []byte(raw))
		assert.Equal(t, "\u201cQuote\u201d \u20ac5", msg.Subject)
		require.Len(t, msg.From, 1)
		assert.Equal(t, "René \u2013 O\u2019Brien", msg.From[0].Name)
		assert.Equal(t, wantText, msg.BodyText)
		require.Len(t, msg.Attachments, 1)
		assert.Equal(t, "\u201cinvoice\u201d-\u20ac5.pdf", msg.Attachments[0].Filename)
	})

	t.Run("calendar part", func(t *testing.T) {
		ics := "BEGIN:VCALENDAR\r\nSUMMARY:" + win1252Bytes + "\r\nEND:VCALENDAR\r\n"
		raw := "From: alice@example.com\r\nSubject: Invite\r\nContent-Type: text/calendar; charset=iso-8859-1\r\n\r\n" + ics
		msg := mustParse(t, []byte(raw))
		require.Len(t, msg.CalendarParts, 1)
		assert.Contains(t, string(msg.CalendarParts[0].Content), wantText)
	})

	t.Run("salvageHeaders RFC 2047 subjects and addresses", func(t *testing.T) {
		raw := []byte(strings.Join([]string{
			"From: =?ISO-8859-1?Q?O=92Connor?= <oconnor@example.com>, =?us-ascii?Q?Don=92s_Team?= <team@example.com>",
			"Subject: =?ISO-8859-1?Q?=93Salvaged=94_=805?= =?us-ascii?Q?_=96_Don=92t?=",
			"",
			"body",
		}, "\r\n"))
		msg := salvageHeaders(raw)
		assert.Equal(t, "\u201cSalvaged\u201d \u20ac5 \u2013 Don\u2019t", msg.Subject)
		require.Len(t, msg.From, 2)
		assert.Equal(t, "O\u2019Connor", msg.From[0].Name)
		assert.Equal(t, "oconnor@example.com", msg.From[0].Email)
		assert.Equal(t, "Don\u2019s Team", msg.From[1].Name)
		assert.Equal(t, "team@example.com", msg.From[1].Email)
	})

	t.Run("US-ASCII RFC 2047 Gmail labels", func(t *testing.T) {
		raw := []byte("X-Gmail-Labels: =?us-ascii?Q?Don=92t_Archive?=,=?ISO-8859-1?Q?=93Important=94?=\r\nFrom: alice@example.com\r\n\r\nbody")
		assert.Equal(t, []string{"Don\u2019t Archive", "\u201cImportant\u201d"}, ParseGmailLabels(raw))
	})
}

func TestParse_LeadingUTF8BOM(t *testing.T) {
	raw := append([]byte{0xef, 0xbb, 0xbf}, []byte("From: Alice <alice@example.com>\r\nTo: Bob <bob@example.com>\r\nSubject: BOM Test\r\nX-Gmail-Labels: Inbox\r\n\r\nHello.\r\n")...)
	msg := mustParse(t, raw)
	require.Len(t, msg.From, 1)
	assert.Equal(t, "alice@example.com", msg.From[0].Email)
	assert.Equal(t, "Alice", msg.From[0].Name)
	assert.Equal(t, "BOM Test", msg.Subject)
	assert.Equal(t, "Hello.\r\n", msg.BodyText)
	assert.Equal(t, []string{"Inbox"}, ParseGmailLabels(raw))
}
