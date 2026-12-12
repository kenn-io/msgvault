package mime

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseHTMLBoundaryParameter(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, encoding, content string
		nested, attached                     bool
	}{
		{name: "HTML body", contentType: "text/html", encoding: "quoted-printable", content: "<p>retained =3D body</p>"},
		{name: "nested base64", contentType: "text/html", encoding: "base64", content: base64.StdEncoding.EncodeToString([]byte("<p>retained body</p>")), nested: true},
		{name: "case and folded parameter", contentType: "Text/HTML", encoding: "quoted-printable", content: "<p>retained body</p>"},
		{name: "literal boundary lines", contentType: "text/html", encoding: "8bit", content: "<pre>\r\n--unused\r\nContent-Type: text/plain\r\n\r\nliteral text\r\n--unused--\r\n</pre>"},
		{name: "attached HTML", contentType: "text/html; name=sample.html", encoding: "base64", content: base64.StdEncoding.EncodeToString([]byte("<p>attached HTML</p>")), attached: true},
		{name: "recoverable base64 noise", contentType: "text/html", encoding: "base64", content: "%%%%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := htmlBoundaryMIME(tc.contentType, tc.encoding, tc.content, tc.nested, tc.attached)
			before := append([]byte(nil), raw...)
			ordinary := []byte(strings.Replace(string(raw), ";\r\n boundary=\"unused\"", "", 1))
			want, err := Parse(ordinary)
			require.NoError(t, err)
			require.False(t, want.Incomplete)
			for _, parser := range []struct {
				name  string
				parse func([]byte) (*Message, error)
			}{
				{name: "Parse", parse: Parse},
				{name: "ParseWithRecovery", parse: func(raw []byte) (*Message, error) { return ParseWithRecovery(raw, "") }},
			} {
				t.Run(parser.name, func(t *testing.T) {
					assert, require := assert.New(t), require.New(t)
					got, err := parser.parse(raw)
					require.NoError(err)
					assert.False(got.Incomplete, "a boundary parameter does not make an HTML leaf multipart")
					assert.Equal(want.BodyHTML, got.BodyHTML)
					assert.Equal(want.GetBodyText(), got.GetBodyText())
					assert.Equal(want.Attachments, got.Attachments, "contents and physical part keys must be preserved")
					assert.Equal(want.Errors, got.Errors, "independent decoder diagnostics must remain visible")
					if tc.attached {
						require.Len(got.Attachments, 2)
						html := got.Attachments[0]
						assert.Equal("sample.html", html.Filename)
						assert.Equal("attachment", html.Disposition)
						assert.Equal([]byte("<p>attached HTML</p>"), html.Content)
						assert.Equal("mime:1", html.PartKey)
						assert.Empty(got.BodyHTML, "attached HTML must not become the message body")
						assert.Empty(got.GetBodyText(), "attached HTML must not become the message body")
					}
					require.NotEmpty(got.Attachments)
					bin := got.Attachments[len(got.Attachments)-1]
					assert.Equal("sample.bin", bin.Filename)
					assert.Equal([]byte("Hello World!"), bin.Content)
					assert.Equal("mime:2", bin.PartKey)
				})
			}
			assert.Equal(t, before, raw, "parsing must not rewrite the original")
		})
	}
}

func TestParseHTMLBoundaryPreservesDestructiveErrors(t *testing.T) {
	for _, tc := range []struct {
		name, contentType, encoding, content string
		nested                               bool
	}{
		{name: "invalid HTML base64", contentType: "text/html", encoding: "base64", content: "S"},
		{name: "invalid nested HTML base64", contentType: "text/html", encoding: "base64", content: "S", nested: true},
		{name: "other media type", contentType: "text/plain", encoding: "quoted-printable", content: "retained body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			parsed, err := Parse(htmlBoundaryMIME(tc.contentType, tc.encoding, tc.content, tc.nested, false))
			require.NoError(err)
			require.True(parsed.Incomplete)
		})
	}
}

func htmlBoundaryMIME(contentType, encoding, content string, nested, attached bool) []byte {
	var raw strings.Builder
	raw.WriteString("From: sender@example.org\r\nTo: recipient@example.org\r\nSubject: boundary\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\n")
	if nested {
		raw.WriteString("Content-Type: multipart/alternative; boundary=inner\r\n\r\n--inner\r\n")
	}
	raw.WriteString("Content-Type: " + contentType + "; charset=utf-8;\r\n boundary=\"unused\"\r\n")
	if attached {
		raw.WriteString("Content-Disposition: attachment\r\n")
	}
	raw.WriteString("Content-Transfer-Encoding: " + encoding + "\r\n\r\n" + content + "\r\n")
	if nested {
		raw.WriteString("--inner--\r\n")
	}
	raw.WriteString("--outer\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=sample.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8gV29ybGQh\r\n--outer--\r\n")
	return []byte(raw.String())
}
