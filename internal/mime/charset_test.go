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
	}{
		{"iso8859_5", charmap.ISO8859_5, "Привет"},
		{"iso8859_7", charmap.ISO8859_7, "Καλημέρα"},
		{"cp-28595", charmap.ISO8859_5, "Привет"},
		{"koi8-r", charmap.KOI8R, strings.Repeat("Добрый день! Мы получили ваше письмо и ответим на него завтра. ", 6) + "Спасибо."},
		{"windows-1251", charmap.Windows1251, strings.Repeat("Thank you for your message. Please send us the documents before the meeting next week. ", 6) + "Иван Петров"},
		{"iso-8859-1", japanese.ShiftJIS, strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10)},
		{"windows-1251", nil, "Привет"},
		{"us-ascii", japanese.ShiftJIS, strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10)},
		{"iso8859_5", nil, "Привет"},
		{"cp-28595", nil, "Привет"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			body := tc.text
			if tc.enc != nil {
				var err error
				body, err = tc.enc.NewEncoder().String(body)
				require.NoError(t, err)
			}
			msg := mustParse(t, []byte("Content-Type: text/plain; charset="+tc.label+"\r\n\r\n"+body))
			assert.Equal(t, tc.text, msg.BodyText)
		})
	}
}

func TestParse_DeclaredHTMLMeta(t *testing.T) {
	for _, tc := range []struct {
		label     string
		enc       encoding.Encoding
		text      string
		multipart bool
	}{
		{"koi8-r", charmap.KOI8R, "Привет", true},
		{"shift_jis", japanese.ShiftJIS, "こんにちは", false},
		{"iso-2022-jp", japanese.ISO2022JP, "日本", true},
	} {
		t.Run(tc.label, func(t *testing.T) {
			html := "<html><head><meta charset=" + tc.label + "></head><body>" + tc.text + "</body></html>"
			body, err := tc.enc.NewEncoder().String(html)
			require.NoError(t, err)
			raw := "Content-Type: text/html\r\n\r\n" + body
			if tc.multipart {
				raw = "Content-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\n" + raw + "\r\n--b--\r\n"
			}
			assert.Equal(t, html, mustParse(t, []byte(raw)).BodyHTML)
		})
	}
}

func TestParse_DeclaredHTMLMixedUTF8(t *testing.T) {
	raw := "Content-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\nContent-Type: text/html\r\n\r\n<meta charset=utf-8>café\x92s\r\n--b--\r\n"
	assert.Equal(t, "<meta charset=utf-8>café’s", mustParse(t, []byte(raw)).BodyHTML)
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

func TestParse_DeclaredMixedUTF8(t *testing.T) {
	for _, label := range []string{"utf-8", "us-ascii"} {
		msg := mustParse(t, []byte("Content-Type: text/plain; charset="+label+"\r\n\r\ncafé\x92s"))
		assert.Equal(t, "café’s", msg.BodyText, label)
	}
}

func TestParse_DeclaredHTMLMetaOverridesGuess(t *testing.T) {
	for _, label := range []string{"windows-1252", "utf-8"} {
		prefix := "<meta charset=" + label + ">"
		// Windows punctuation repeated in pairs resembles Shift_JIS.
		body := strings.Repeat("\x82\xa0\x82\xa2\x82\xa4", 80)
		msg := mustParse(t, []byte("Content-Type: text/html\r\n\r\n"+prefix+body))
		assert.Equal(t, prefix+strings.Repeat("‚\u00a0‚¢‚¤", 80), msg.BodyHTML, label)
	}
}
