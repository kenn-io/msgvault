package mime

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listFooter is the text a mailing list appends without decoding the body.
const listFooter = "_______________\nlist mailing list\nlist@example.org\n"

func base64Mail(contentType, encoded string) string {
	return "From: sender@example.com\nSubject: Example\nContent-Type: " + contentType +
		"\nContent-Transfer-Encoding: base64\n\n" + encoded
}

func TestParseKeepsBodyBeforeBase64Footer(t *testing.T) {
	t.Parallel()
	const utf8Text = "text/plain; charset=utf-8"
	const latinText = "text/plain; charset=windows-1252"
	// Encoders wrap long data, so the last line can be short, full, or padded.
	wrapped := strings.Repeat("QUJD", 19) + "\n" + strings.Repeat("REVG", 19) + "\n"
	wrappedText := strings.Repeat("ABC", 19) + strings.Repeat("DEF", 19)
	// Charset detection starts at 100 characters.
	long := strings.Repeat("The notes for Zoë are ready. ", 6)

	for _, tc := range []struct {
		name, contentType, encoded, want string
	}{
		{"padded data", utf8Text, "SGVsbG8gbGlzdA==\n\n" + listFooter, "Hello list\n" + listFooter},
		{"unpadded data", utf8Text, "SGVsbG8gbGlzdCEh\n\n" + listFooter, "Hello list!!\n" + listFooter},
		{"no blank line", utf8Text, "SGVsbG8gbGlzdCEh\n" + listFooter, "Hello list!!\n" + listFooter},
		{"footer on the padded line", utf8Text, "SGVsbG8gbGlzdA==" + listFooter, "Hello list\n" + listFooter},
		{"wrapped data", utf8Text, wrapped + listFooter, wrappedText + "\n" + listFooter},
		{"body ends its own line", utf8Text, "SGVsbG8K\n\n" + listFooter, "Hello\n" + listFooter},
		{"UTF-8 body and footer", utf8Text, "R3LDvMOfZQ==\n\n-- \nListe für Grüße\n", "Grüße\n-- \nListe für Grüße\n"},
		{"windows-1252 body", latinText, "Q2Fm6SCA\n\n" + listFooter, "Café €\n" + listFooter},
		{"windows-1252 footer", latinText, "Q2Fm6SCA\n\n____\nCaf\xe9 \x80 list\n", "Café €\n____\nCafé € list\n"},
		{"UTF-8 footer on windows-1252 body", latinText, "Q2Fm6SCA\n\n____\nCafé € list\n", "Café €\n____\nCafé € list\n"},
		{"no charset", "text/plain", "SGVsbG8gbGlzdA==\n\n" + listFooter, "Hello list\n" + listFooter},
		{"words only", utf8Text, "SGVsbG8gbGlzdA==\n\nSent through the example list\n", "Hello list\nSent through the example list\n"},
		{"word before a link", utf8Text, "SGVsbG8gbGlzdCEh\n\nUnsubscribe\nhttps://lists.example.org/a\n", "Hello list!!\nUnsubscribe\nhttps://lists.example.org/a\n"},
		{"sentence without a blank line", utf8Text, "SGVsbG8gbGlzdCEh\nTo leave, write to list@example.org\n", "Hello list!!\nTo leave, write to list@example.org\n"},
		{"equals-sign rule", utf8Text, "SGVsbG8gbGlzdCEh\n\nlist mailing list\n=====\nlist@example.org\n", "Hello list!!\nlist mailing list\n=====\nlist@example.org\n"},
		{"quoted data", utf8Text, "> SGVsbG8g\n> bGlzdCEh\n\n" + listFooter, "Hello list!!\n" + listFooter},
		{"quoted data and footer", utf8Text, "> SGVsbG8g\n> bGlzdCEh\n>\n> ____\n> list@example.org\n", "Hello list!!\n> ____\n> list@example.org\n"},
		{"damaged padded data", utf8Text, "SGVsbG8g\n!bGlzdA==\n\n" + listFooter, "Hello list\n" + listFooter},
		{"damaged unpadded data", utf8Text, "SGVsbG8g\n!bGlzdCEh\n\n" + listFooter, "Hello list!!\n" + listFooter},
		{"damaged unpadded data, no blank line", utf8Text, "SGVsbG8g\n!bGlzdCEh\n" + listFooter, "Hello list!!\n" + listFooter},
		{"two damaged lines", utf8Text, "SGVsbG8g\n!bGlz\n!dCEh\n" + listFooter, "Hello list!!\n" + listFooter},
		{"damaged data before a word and a link", utf8Text, "SGVsbG8g\n!bGlzdCEh\n\nUnsubscribe\nhttps://lists.example.org/a\n", "Hello list!!\nUnsubscribe\nhttps://lists.example.org/a\n"},
		{"blank line in the data", utf8Text, "SGVsbG8g\n\nbGlzdCEh\n\n" + listFooter, "Hello list!!\n" + listFooter},
		{"damaged windows-1252 data", latinText, "SGVsbG8g\n!Q2Fm6SCA\n" + listFooter, "Hello Café €\n" + listFooter},
		{"short footer on ASCII body", "text/plain; charset=us-ascii", "SGVsbG8gbGlzdCEh\n____\ndev list\n", "Hello list!!\n____\ndev list\n"},
		{"short footer on long body", utf8Text, base64.StdEncoding.EncodeToString([]byte(long)) + "\n____\ndev list\n", long + "\n____\ndev list\n"},
		{"short footer on windows-1252 body", latinText, "SGVsbG8gbGlzdCEh\n____\ndev mailing list\ndev@example.org\n", "Hello list!!\n____\ndev mailing list\ndev@example.org\n"},
		{"short footer on UTF-16 body", "text/plain; charset=utf-16le", "SABlAGwAbABvACAAbABpAHMAdAAhACEA\n____\ndev mailing list\ndev@example.org\n", "Hello list!!\n____\ndev mailing list\ndev@example.org\n"},
		{"short footer on body in the wrong charset", utf8Text, "SGVsbG8gQ2Fm6SEh\n____\ndev list\n", "Hello Café!!\n____\ndev list\n"},
		{"short footer with a mixed-case name", utf8Text, "SGVsbG8gbGlzdCEh\n____\nPostgreSQL mail list\n", "Hello list!!\n____\nPostgreSQL mail list\n"},
		{"damaged data in the wrong charset", utf8Text, "SGVsbG8g\n!Q2Fm6SEh\n" + listFooter, "Hello Café!!\n" + listFooter},
		{"signature on windows-1252 body", latinText, "SGVsbG8gbGlzdCEh\n-- \nPat Smith\n\nhttps://example.org/\n", "Hello list!!\n-- \nPat Smith\n\nhttps://example.org/\n"},
		{"two footers", utf8Text, "SGVsbG8gbGlzdA==\n\n" + listFooter + "\n--\nsecond list\n", "Hello list\n" + listFooter + "\n--\nsecond list\n"},
	} {
		for _, newline := range []string{"\n", "\r\n"} {
			t.Run(tc.name+map[string]string{"\n": " LF", "\r\n": " CRLF"}[newline], func(t *testing.T) {
				t.Parallel()
				raw := strings.ReplaceAll(base64Mail(tc.contentType, tc.encoded), "\n", newline)
				msg, err := Parse([]byte(raw))
				require.NoError(t, err)
				assert.Equal(t, tc.want, strings.ReplaceAll(msg.BodyText, "\r\n", "\n"))
				assert.False(t, msg.Incomplete, "nothing was lost")
			})
		}
	}
}

func TestParseKeepsHTMLBodyBeforeBase64Footer(t *testing.T) {
	t.Parallel()
	msg, err := Parse([]byte(base64Mail("text/html; charset=utf-8", "PHA+SGVsbG8gbGlzdDwvcD4=\n\n"+listFooter)))
	require.NoError(t, err)
	assert.Equal(t, "<p>Hello list</p>\n"+listFooter, msg.BodyHTML)
	assert.Contains(t, msg.BodyText, "Hello list")
	assert.Contains(t, msg.BodyText, "list@example.org")
}

func TestParseKeepsNestedBodyBeforeBase64Footer(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	file := []byte{0, 1, 0xfe, 0xff, '\n', '='}
	raw := "Content-Type: multipart/mixed; boundary=outer\n\n" +
		"--outer\nContent-Type: multipart/alternative; boundary=inner\n\n" +
		"--inner\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n" +
		"SGVsbG8gbGlzdCEh\n\n" + listFooter +
		"--inner--\n" +
		"--outer\nContent-Type: application/octet-stream; name=data.bin\nContent-Transfer-Encoding: base64\n\n" +
		base64.StdEncoding.EncodeToString(file) + "\n--outer--\n"

	msg, err := Parse([]byte(raw))
	require.NoError(err)
	assert.Equal("Hello list!!\n"+strings.TrimSuffix(listFooter, "\n"), msg.BodyText)
	assert.False(msg.Incomplete)
	require.Len(msg.Attachments, 1)
	assert.Equal(file, msg.Attachments[0].Content)
}

// Base64 may be wrapped oddly or slightly damaged without any text after it.
func TestParseDoesNotTakeBase64ForFooter(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("QUJD", 19)
	fullText := strings.Repeat("ABC", 19)
	for _, tc := range []struct{ name, encoded, want string }{
		{"no padding characters", "SGVsbG8", "Hello"},
		{"padding on its own line", "SGVsbG8gbGlzdA=\n=\n", "Hello list"},
		{"spaces and blank lines", "SGVs bG8g\n\nbGlz dCEh\n\n", "Hello list!!"},
		{"stray character in the last line", full + "\nSGVs!bG8=\n", fullText + "Hello"},
		{"stray line between full lines", full + "\n>\n!" + full + "\n" + full + "\n", fullText + fullText + fullText},
		{"closing punctuation", "SGVsbG8=\n)\n", "Hello"},
		{"quoted lines", "> SGVsbG8g\n> bGlzdCEh", "Hello list!!"},
		{"quoted lines without spaces", ">SGVsbG8g\n>bGlzdCEh\n", "Hello list!!"},
		{"lines quoted twice", "> > SGVsbG8g\n> > bGlzdCEh\n", "Hello list!!"},
		{"quoted blank line", "> SGVsbG8g\n>\n> bGlzdCEh\n", "Hello list!!"},
		{"quoted lines with spaces", "> SGVs bG8g\n> bGlz dCEh\n", "Hello list!!"},
		{"quoted padded lines", "> SGVsbG8g\n> bGlzdA==\n", "Hello list"},
		{"only the last line quoted", "SGVsbG8g\n> bGlzdCEh\n", "Hello list!!"},
		{"other quote mark", "| SGVsbG8g\n| bGlzdCEh\n", "Hello list!!"},
		{"stray character starts a line", "SGVsbG8g\n!bGlzdCEh\n", "Hello list!!"},
		{"stray character after a blank line", "SGVsbG8g\n\nbGlz!dCEh\n", "Hello list!!"},
		{"stray character and a space", "SGVsbG8g\nbGlz !dCEh\n", "Hello list!!"},
		{"soft line break", "SGVsbG8gbGl=\nzdCEh\n", "Hello list!!"},
		{"two soft line breaks", "SGVsbG8gbGl=\nzdCEhSGVsbG8=\ngbGlzdCEh\n", "Hello list!!Hello list!!"},
	} {
		for _, charset := range []string{"; charset=utf-8", "; charset=windows-1252", ""} {
			t.Run(tc.name+charset, func(t *testing.T) {
				t.Parallel()
				msg, err := Parse([]byte(base64Mail("text/plain"+charset, tc.encoded)))
				require.NoError(t, err)
				assert.Equal(t, tc.want, msg.BodyText)
			})
		}
	}
}

func TestParseDoesNotTakeDamagedNonASCIIForFooter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, charset, encoded, want string }{
		{"UTF-8", "utf-8", "SGVsbG8g\n!R3LDvMOfZSDwn5iA\n", "Hello Grüße 😀"},
		{"UTF-8 character across lines", "utf-8", "SGVsbG8gR3LD\n!vMOfZSEh\n", "Hello Grüße!!"},
		{"replacement character in the text", "utf-8", "SGVsbG8g\n!77+9IGxpc3Qh\n", "Hello \uFFFD list!"},
		{"windows-1252", "windows-1252", "SGVsbG8g\n!Q2Fm6SEh\n", "Hello Café!!"},
		{"windows-1252 symbol", "windows-1252", "SGVsbG8g\n!Q2Fm6SCA\n", "Hello Café €"},
		{"windows-1252 symbols beside quotes and a no-break space", "windows-1252", "SGVsbG8g\n!k4A1lCAxMKCA\n", "Hello “€5” 10\u00a0€"},
		{"wrong charset", "utf-8", "SGVsbG8gQ2Fm6SEh\n!bGlzdCEh\n", "Hello Café!!list!!"},
		{"wrong charset in quoted lines", "utf-8", "> SGVsbG8gQ2Fm6SEh\n> Q2Fm6SEh\n", "Hello Café!!Café!!"},
		{"wrong charset after the damage", "utf-8", "SGVsbG8g\n!Q2Fm6SEh\n", "Hello Café!!"},
		{"wrong charset before more damage", "utf-8", "SGVsbG8g\n!Q2Fm6SEh\n!bGlz\n!dCEh\n", "Hello Café!!list!!"},
		{"windows-1252 quotes declared as iso-8859-1", "iso-8859-1", "SGVsbG8g\n!k4A1lCAxMKCA\n", "Hello “€5” 10\u00a0€"},
		{"padded data in lowercase", "utf-8", "SGVsbG8g\n!cmlzaw==\n", "Hello risk"},
		{"unusual charset label", "iso8859_5", "v+DY0tXi\n!INLh1dwh\n", "Привет всем!"},
		{"zero byte", "utf-8", "SGVsbG8g\n!YmVmb3JldG9rZW4AYWZ0ZXJ0b2tlbg==\n", "Hello beforetoken\uFFFDaftertoken"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg, err := Parse([]byte(base64Mail("text/plain; charset="+tc.charset, tc.encoded)))
			require.NoError(t, err)
			assert.Equal(t, tc.want, msg.BodyText)
		})
	}
}

func TestParseDoesNotTakeQuotedBase64ForFooterInNestedBody(t *testing.T) {
	t.Parallel()
	msg, err := Parse([]byte("Content-Type: multipart/alternative; boundary=inner\n\n" +
		"--inner\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n" +
		"> SGVsbG8g\n> bGlzdCEh\n--inner--\n"))
	require.NoError(t, err)
	assert.Equal(t, "Hello list!!", msg.BodyText)
}

// A file's bytes identify it, so text after its data must stay a decoding
// error instead of becoming part of the file.
func TestParseDoesNotAddFooterToFile(t *testing.T) {
	t.Parallel()
	for _, contentType := range []string{"application/octet-stream", "text/plain"} {
		t.Run(contentType, func(t *testing.T) {
			t.Parallel()
			raw := "Content-Type: multipart/mixed; boundary=outer\n\n" +
				"--outer\nContent-Type: " + contentType + "\nContent-Disposition: attachment; filename=notes.txt\n" +
				"Content-Transfer-Encoding: base64\n\nSGVsbG8gbGlzdCEh\n\n" + listFooter + "--outer--\n"
			msg, err := Parse([]byte(raw))
			require.NoError(t, err)
			assert.True(t, msg.Incomplete)
			require.Len(t, msg.Attachments, 1)
			assert.Empty(t, msg.Attachments[0].Content)
		})
	}
}

func TestParseReadsMislabeledBodyBeforeFooter(t *testing.T) {
	t.Parallel()
	msg, err := Parse([]byte(base64Mail("text/plain; charset=windows-1251", "0J/RgNC40LLQtdGC\n"+listFooter)))
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(msg.BodyText, "Привет\n"), msg.BodyText)
}
