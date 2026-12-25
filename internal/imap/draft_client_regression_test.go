package imap

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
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
	defaultAttachment := strings.Replace(mixed, "Content-Type: application/octet-stream; name=file.bin\r\n", "", 1)
	retained, err := BuildIMAPDraftReplacement([]byte(defaultAttachment), "Hello friend", now, "new@example.com")
	require.NoError(t, err)
	require.Contains(t, string(retained.Raw), "MTIzNA==")
	require.Len(t, retained.Parsed.Attachments, 1)
	require.Equal(t, "file.bin", retained.Parsed.Attachments[0].Filename)
	require.Equal(t, []byte("1234"), retained.Parsed.Attachments[0].Content)
	ambiguousDefault := strings.Replace(defaultAttachment, "Content-Disposition: attachment; filename=file.bin\r\n", "", 1)
	_, err = BuildIMAPDraftReplacement([]byte(ambiguousDefault), "Hello friend", now, "new@example.com")
	require.ErrorContains(t, err, "ambiguous draft body part")
	// Both alternatives have two children; the related root contains a second
	// explicit plain body alongside real HTML.
	duplicate := headers + "Content-Type: multipart/alternative; boundary=outer\r\n\r\n--outer\r\nContent-Type: text/plain\r\n\r\nHello world\r\n--outer\r\nContent-Type: multipart/related; boundary=rel\r\n\r\n--rel\r\nContent-Type: multipart/alternative; boundary=inner\r\n\r\n--inner\r\nContent-Type: text/plain\r\n\r\nHello world\r\n--inner\r\nContent-Type: text/html\r\n\r\n<p>Hello world</p>\r\n--inner--\r\n--rel\r\nContent-Type: image/png\r\nContent-ID: <pic>\r\n\r\nimage\r\n--rel--\r\n--outer--\r\n"
	_, err = BuildIMAPDraftReplacement([]byte(duplicate), "Hello friend", now, "new@example.com")
	require.ErrorContains(t, err, "multiple plain-text draft alternatives")
	for name, raw := range map[string]string{
		"mismatched alternatives":      strings.Replace(mixed, "Hello world\r\n--a", "Different world\r\n--a", 1),
		"body is a file":               strings.Replace(mixed, "Content-Type: text/plain; charset=utf-8", "Content-Type: text/plain; charset=utf-8; name=body.txt", 1),
		"unknown alternative":          strings.Replace(mixed, "Content-Type: multipart/related; boundary=r", "Content-Type: multipart/signed; boundary=r", 1),
		"ambiguous sibling":            strings.Replace(mixed, "--m--", "--m\r\nContent-Type: text/html\r\n\r\n<p>stale</p>\r\n--m--", 1),
		"ambiguous content-id sibling": strings.Replace(mixed, "--m--", "--m\r\nContent-Type: text/html\r\nContent-ID: <sig>\r\n\r\n<p>stale</p>\r\n--m--", 1),
		"ambiguous related body part":  strings.Replace(mixed, "--r--", "--r\r\nContent-Type: text/plain\r\nContent-ID: <extra>\r\n\r\nextra\r\n--r--", 1),
		"top-level file":               strings.Replace(mixed, "MIME-Version: 1.0", "Content-Disposition: attachment; filename=message.eml\r\nMIME-Version: 1.0", 1),
		"truncated outer multipart":    strings.TrimSuffix(mixed, "--m--\r\n"),
		"dangling outer boundary":      strings.Replace(mixed, "--m--\r\n", "--m\r\n", 1),
		"truncated inner multipart":    strings.Replace(headers+"Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello world</p>\r\n--a--\r\n", "--a--\r\n", "", 1),
		"corrupt base64 alternative":   headers + "Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\n!!!invalid-base64!!!\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Hello world</p>\r\n--a--\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := BuildIMAPDraftReplacement([]byte(raw), "Hello friend", now, "new@example.com")
			require.Error(t, err)
		})
	}
}

func TestClientRichDraftRelatedStartEditsExactHTMLPart(t *testing.T) {
	raw := "From: sender@example.com\r\nTo: recipient@example.com\r\nMIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=a\r\n\r\n" +
		"--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nHello world\r\n" +
		"--a\r\nContent-Type: multipart/related; boundary=r; start=\"<main>\"\r\n\r\n" +
		"--r\r\nContent-Type: text/html; name=snippet.html\r\nContent-Disposition: inline; filename=snippet.html\r\nContent-ID: <snippet>\r\n\r\n<p>Unrelated snippet</p>\r\n" +
		"--r\r\nContent-Type: text/html; charset=utf-8\r\nContent-ID: <main>\r\n\r\n<p>Hello <b>world</b></p>\r\n" +
		"--r--\r\n--a--\r\n"
	got, err := BuildIMAPDraftReplacement([]byte(raw), "Hello friend", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "new@example.com")
	require.NoError(t, err)
	rawStr := string(got.Raw)
	require.Contains(t, rawStr, "<p>Unrelated snippet</p>")
	require.Contains(t, rawStr, "<p>Hello <b>friend</b></p>")
}

func TestClientRichDraftDocumentSkeletons(t *testing.T) {
	for _, tc := range []struct {
		name, plain, markup, edit, want string
	}{
		{
			name:   "thunderbird doctype and indented body",
			plain:  "Hello world",
			markup: "<!DOCTYPE html>\n<html>\n  <head>\n    <meta http-equiv=\"content-type\" content=\"text/html; charset=UTF-8\">\n  </head>\n  <body>\n    <p>Hello <b>world</b></p>\n  </body>\n</html>",
			edit:   "Hello friend",
			want:   "<p>Hello <b>friend</b></p>",
		},
		{
			name:   "outlook head style and body",
			plain:  "Hello world",
			markup: "<html>\n<head>\n<meta http-equiv=\"Content-Type\" content=\"text/html; charset=utf-8\">\n<style type=\"text/css\"> P {margin:0;} </style>\n</head>\n<body dir=\"ltr\">\n<div>Hello world</div>\n</body>\n</html>",
			edit:   "Hello friend",
			want:   "<div>Hello friend</div>",
		},
		{
			name:   "uppercase html tags",
			plain:  "Hello world",
			markup: "<HTML>\n<BODY>\n<P>Hello world</P>\n</BODY>\n</HTML>",
			edit:   "Hello friend",
			want:   "<P>Hello friend</P>",
		},
		{
			name:   "indented list and inline child",
			plain:  "Hello world\nFirst item",
			markup: "<div>\n  <b>Hello world</b>\n</div>\n<ul>\n  <li>First item</li>\n</ul>",
			edit:   "Hello world\nSecond item",
			want:   "<li>Second item</li>",
		},
		{
			name:   "whitespace after body close is ignored",
			plain:  "Hello ",
			markup: "<html><body><p>Hello</p></body> </html>",
			edit:   "Hi ",
			want:   "<html><body><p>Hi</p></body> </html>",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := editDraftHTML(tc.markup, tc.plain, tc.edit)
			require.NoError(t, err)
			require.Contains(t, got, tc.want)
		})
	}
}

func TestClientRichDraftTextEdits(t *testing.T) {
	for _, tc := range []struct{ name, plain, html, edit, want string }{
		{"unicode and entities", "Héllo & team", "<div>Héllo &amp; <b>team</b></div>", "Héllo & friends", "<b>friends</b>"},
		{"line breaks", "First\nSecond", "<div>First<br>Second</div>", "First\nThird", "<div>First<br>Third</div>"},
		{"joined paragraphs", "First\nSecond", "<p>First</p><p>Second</p>", "First Second", "<p>First Second</p>"},
		{"indented paragraphs", "First\nSecond", "<p>First</p>\n  <p>Second</p>", "First Second", "<p>First Second</p>"},
		{"insert markup as text", "Hello", "<b>Hello</b>", "Hello <team>", "<b>Hello &lt;team&gt;</b>"},
		{"empty replacement", "Hello", "<b>Hello</b>", "", "<b></b>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" + tc.plain + "\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + tc.html + "\r\n--a--\r\n"
			got, err := BuildIMAPDraftReplacement([]byte(raw), tc.edit, time.Time{}, "new@example.com")
			require.NoError(t, err)
			parsed, err := msgmime.Parse(got.Raw)
			require.NoError(t, err)
			require.Equal(t, parsed.BodyText, got.Parsed.BodyText)
			if tc.edit != "" {
				require.Equal(t, tc.edit, strings.TrimSpace(strings.ReplaceAll(got.Parsed.BodyText, "\r\n", "\n")))
			}
			require.Contains(t, got.Parsed.BodyHTML, tc.want)
		})
	}
}

func TestClientRichDraftEmptyThenEdit(t *testing.T) {
	for _, markup := range []string{"<b>Hello</b>", "Hello"} {
		t.Run(markup, func(t *testing.T) {
			raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: base64\r\n\r\nSGVsbG8=\r\n--a\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + markup + "\r\n--a--\r\n")
			empty, err := BuildIMAPDraftReplacement(raw, "", time.Time{}, "first@example.com")
			require.NoError(t, err)
			parsed, err := msgmime.Parse(empty.Raw)
			require.NoError(t, err)
			require.Equal(t, parsed.BodyText, empty.Parsed.BodyText)
			edited, err := BuildIMAPDraftReplacement(empty.Raw, "Again", time.Time{}, "second@example.com")
			require.NoError(t, err)
			require.Equal(t, "Again", edited.Parsed.BodyText)
			if markup == "Hello" {
				require.Contains(t, edited.Parsed.BodyHTML, "<div>Again</div>")
			} else {
				require.Contains(t, edited.Parsed.BodyHTML, "<b>Again</b>")
			}
		})
	}
}

func TestClientRichDraftWhitespaceAndDecorations(t *testing.T) {
	for _, tc := range []struct{ name, plain, markup, edit, want string }{
		{"leading indentation", "Hello world", "\n  <p>Hello world</p>", "Hello friend", "<p>Hello friend</p>"},
		{"inline space", "Hello world", "<p><b>Hello</b> <i>world</i></p>", "Hello friend", "<i>friend</i>"},
		{"wrapped", "Hello\nworld", "<p>Hello world</p>", "Hello\nfriend", "<p>Hello friend</p>"},
		{"html whitespace", "Hello world", "<p>Hello  world</p>", "Hello friend", "<p>Hello  friend</p>"},
		{"insert spaces", "Hello world", "<p>Hello world</p>", "Hello  world", "Hello &#160;world"},
		{"leading spaces", "Hello", "<p>Hello</p>", "  Hello", "&#160;&#160;Hello"},
		{"link and quote", "Hello link <https://example.test>\n> quoted", "<p>Hello <a href=\"https://example.test\">link</a></p><blockquote>quoted</blockquote>", "Hi link <https://example.test>\n> quoted", "<p>Hi <a href=\"https://example.test\">link</a></p><blockquote>quoted</blockquote>"},
		{"trailing newline", "Hello\n", "<p>Hello</p>", "Hello\n\n", "Hello<br>"},
		{"removed terminal newline", "Hello\n", "<p>Hello</p>", "Hello", "<p>Hello</p>"},
		{"removed explicit terminal break", "Hello\n", "<p>Hello<br></p>", "Hello", "<p>Hello</p>"},
		{"retained explicit terminal break", "Hello\n", "<p>Hello<br></p>", "Hi\n", "<p>Hi<br></p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := editDraftHTML(tc.markup, tc.plain, tc.edit)
			require.NoError(t, err)
			require.Contains(t, got, tc.want)
		})
	}
	_, err := editDraftHTML("<p>Hello<br><br></p>", "Hello\n", "Hello")
	require.ErrorContains(t, err, "ambiguous terminal HTML breaks")
	_, err = editDraftHTML("<p>Hello <a>link</a></p>", "Hello link <https://example.test>", "Hello link <https://other.test>")
	require.Error(t, err)
}

func TestClientRichDraftFlowedBecomesFixed(t *testing.T) {
	raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain; format=flowed; delsp=yes\r\n\r\nHello world\r\n--a\r\nContent-Type: text/html\r\n\r\n<p>Hello world</p>\r\n--a--\r\n")
	draft, err := BuildIMAPDraftReplacement(raw, "Hello friend", time.Time{}, "new@example.com")
	require.NoError(t, err)
	require.NotContains(t, string(draft.Raw), "format=flowed")
	require.NotContains(t, string(draft.Raw), "delsp=yes")
	require.Contains(t, string(draft.Raw), "MIME-Version: 1.0")
}

func TestRichDraftReplacementValidationAndParsedBody(t *testing.T) {
	raw := "From: sender@example.com\r\nTo: recipient@example.com\r\nX-Custom: retained\r\nContent-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain\r\n\r\nHello\r\n--a\r\nContent-Type: text/html\r\n\r\n<p>Hello</p>\r\n--a--\r\n"
	for _, body := range []string{"", "Hello\n", "  Hello  "} {
		draft, err := BuildIMAPDraftReplacement([]byte(raw), body, time.Time{}, "new@example.com")
		require.NoError(t, err)
		parsed, err := msgmime.Parse(draft.Raw)
		require.NoError(t, err)
		require.Equal(t, parsed.BodyText, draft.Parsed.BodyText)
	}
	for _, header := range []string{"X-Custom: good\rbad", "X-Custom: bad\x00value", "X-Msgvault-Forward: 1"} {
		_, err := BuildIMAPDraftReplacement([]byte(strings.Replace(raw, "X-Custom: retained", header, 1)), "Hi", time.Time{}, "new@example.com")
		require.Error(t, err, header)
	}
}

func TestRichDraftReplacementDropsStaleAuthenticationAndTraceHeaders(t *testing.T) {
	raw := "From: sender@example.com\r\nTo: recipient@example.com\r\n" +
		"dKiM-Signature: stale\r\n\tfolded-dkim\r\n" +
		"ARC-Seal: stale\r\nARC-Message-Signature: stale\r\nARC-Authentication-Results: stale\r\n arc-folded\r\n" +
		"Received: from example.test\r\n by example.test\r\n" +
		"Authentication-Results: stale\r\n folded-auth\r\nX-Google-DKIM-Signature: stale\r\nDomainKey-Signature: stale\r\nReturn-Path: <sender@example.com>\r\nDelivered-To: recipient@example.com\r\n" +
		"X-Custom: keep\r\n folded-custom\r\nX-ARC-Seal: keep\r\nX-Authentication-Results: keep\r\n" +
		"Content-Type: multipart/alternative; boundary=a\r\n\r\n" +
		"--a\r\nContent-Type: text/plain\r\n\r\nHello\r\n" +
		"--a\r\nContent-Type: text/html\r\n\r\n<p>Hello</p>\r\n--a--\r\n"
	draft, err := BuildIMAPDraftReplacement([]byte(raw), "Hi", time.Time{}, "new@example.com")
	require.NoError(t, err)
	for _, removed := range []string{"dKiM-Signature:", "\tfolded-dkim", "ARC-Seal:", "ARC-Message-Signature:", "ARC-Authentication-Results:", " arc-folded", "Received:", " by example.test", "Authentication-Results:", " folded-auth", "X-Google-DKIM-Signature:", "DomainKey-Signature:", "Return-Path:", "Delivered-To:"} {
		require.NotContains(t, string(draft.Raw), "\r\n"+removed)
	}
	require.Contains(t, string(draft.Raw), "X-Custom: keep\r\n folded-custom\r\n")
	require.Contains(t, string(draft.Raw), "X-ARC-Seal: keep\r\n")
	require.Contains(t, string(draft.Raw), "X-Authentication-Results: keep\r\n")
	require.Equal(t, "Hi", draft.Parsed.BodyText)
}

func TestRichDraftRejectsAmbiguousParagraphJoin(t *testing.T) {
	for _, markup := range []string{
		`<p class="one">First</p><p class="two">Second</p>`,
		`<div class="one"><p>First</p></div><div class="two"><p>Second</p></div>`,
		`<p class="one">First</p><br><p class="two">Second</p>`,
	} {
		_, err := editDraftHTML(markup, "First\nSecond", "First Second")
		require.Error(t, err, markup)
	}
	_, err := editDraftHTML(
		`<div style="color:red"><div>Header</div>First</div><div>Second</div>`,
		"Header\nFirst\nSecond",
		"Header\nFirst Second",
	)
	require.Error(t, err)
	got, err := editDraftHTML(
		`<div style="color:red"><div>First</div><div>Second</div></div>`,
		"First\nSecond",
		"First Second",
	)
	require.NoError(t, err)
	require.Equal(t, `<div style="color:red"><div>First Second</div></div>`, got)
}

func TestMatchDraftTextRepeatedPrefixAndWhitespace(t *testing.T) {
	matchDraftText := func(plain, value string) (int, []int) {
		matcher := newDraftTextMatcher(plain)
		return matcher.match(0, value)
	}
	repeated := strings.Repeat("a", 16000)
	start, positions := matchDraftText(repeated+"b", repeated+"c")
	require.Equal(t, -1, start)
	require.Nil(t, positions)
	start, positions = matchDraftText(repeated+"b end", repeated+"c end")
	require.Equal(t, -1, start)
	require.Nil(t, positions)

	start, positions = matchDraftText(repeated+"b \tend", repeated+"b end")
	require.Equal(t, 0, start)
	require.Equal(t, -1, positions[len(repeated)+2])
	require.Equal(t, len(repeated)+2, positions[len(repeated)+3])

	start, positions = matchDraftText("prefix\t  Hello\nworld!", " Hello world")
	require.Equal(t, len("prefix"), start)
	require.Equal(t, []int{0, -1, -1, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}, positions)
	matcher := newDraftTextMatcher("a   Hello world")
	start, positions = matcher.match(2, " Hello world")
	require.Equal(t, 0, start)
	require.Len(t, positions, len("  Hello world")+1)
	_, err := editDraftHTML("<p>a b</p>", "a  b", "a b")
	require.ErrorContains(t, err, "ambiguous whitespace")
}

func TestRichDraftRejectsAmbiguousEdgeBreaks(t *testing.T) {
	for _, markup := range []string{
		"<p>First </p><p>Second</p>",
		"<p>First</p><p> Second</p>",
		"<p>First <br>Second</p>",
		"<p>First<br> Second</p>",
	} {
		t.Run(markup, func(t *testing.T) {
			_, err := editDraftHTML(markup, "First\nSecond", "First Second")
			require.Error(t, err)
			got, err := editDraftHTML(markup, "First\nSecond", "First\nThird")
			require.NoError(t, err)
			require.Contains(t, got, "Third")
		})
	}
	got, err := editDraftHTML("<p>Hello world</p>", "Hello\nworld", "Hello friend")
	require.NoError(t, err)
	require.Equal(t, "<p>Hello friend</p>", got)
}

func TestRichDraftLinkAddressEdits(t *testing.T) {
	for _, markup := range []string{
		`<a href="https://example.test/old">https://example.test/old</a>`,
		`<a href="https://example.test/old"><b>https://example.test/</b><span>old</span></a>`,
	} {
		t.Run(markup, func(t *testing.T) {
			_, err := editDraftHTML(markup, "https://example.test/old", "https://example.test/new")
			require.ErrorContains(t, err, "link address")
		})
	}
	for _, tc := range []struct{ markup, plain, edit string }{
		{`<a href="https://example.test">https://example.test</a>`, "https://example.test", "https://example.test/path"},
		{`<a href="https://example.test">https://example.test</a>`, "https://example.test", "prefixhttps://example.test"},
		{`<p>See <a href="https://example.test">https://example.test</a></p>`, "See https://example.test", "See prefixhttps://example.test"},
		{`<a href="https://example.test">https://example.test</a>`, "https://example.test", "https://example.test more"},
		{`<p>Email <a href="mailto:alice@example.com">alice@example.com</a></p>`, "Email alice@example.com", "Email bob@example.com"},
		{`<p>Visit <a href="https://example.test/">example.test</a></p>`, "Visit example.test", "Visit other.test"},
		{`<p><a href="https://example.test">https://example.test</a> hello</p>`, "https://example.test hello", "https://example.test/evil"},
		{`<p><a href="https://example.test">https://example.test</a> hello</p>`, "https://example.test hello", "https://example.testhello"},
		{`<p>hello <a href="https://example.test">https://example.test</a></p>`, "hello https://example.test", "hellohttps://example.test"},
		{`<p>See <a href="https://example.test">https://example.test</a></p>`, "See https://example.test", "https://evil.test/?u=https://example.test"},
	} {
		_, err := editDraftHTML(tc.markup, tc.plain, tc.edit)
		require.ErrorContains(t, err, "link address", tc.edit)
	}
	got, err := editDraftHTML(`<p>Email <a href="mailto:alice@example.com">Alice</a></p>`, "Email Alice", "Email Bob")
	require.NoError(t, err)
	require.Equal(t, `<p>Email <a href="mailto:alice@example.com">Bob</a></p>`, got)
	got, err = editDraftHTML(`<p>See <a href="https://example.test">https://example.test</a> hello</p>`, "See https://example.test hello", "Check https://example.test world")
	require.NoError(t, err)
	require.Equal(t, `<p>Check <a href="https://example.test">https://example.test</a> world</p>`, got)
	got, err = editDraftHTML(`<p><a href="https://example.test">https://example.test</a> hello</p>`, "https://example.test hello", "https://example.test")
	require.NoError(t, err)
	require.Equal(t, `<p><a href="https://example.test">https://example.test</a></p>`, got)
	got, err = editDraftHTML(`<p>hello <a href="https://example.test">https://example.test</a></p>`, "hello https://example.test", "https://example.test")
	require.NoError(t, err)
	require.Equal(t, `<p><a href="https://example.test">https://example.test</a></p>`, got)
	got, err = editDraftHTML(`<p><a href="https://example.test">https://example.test</a> hello world</p>`, "https://example.test hello world", "https://example.test world")
	require.NoError(t, err)
	require.Equal(t, `<p><a href="https://example.test">https://example.test</a> world</p>`, got)
	markup := `<p>Hello <a href="https://example.test/old"><b>read</b> this</a></p>`
	got, err = editDraftHTML(markup, "Hello read this <https://example.test/old>", "Hi read that <https://example.test/old>")
	require.NoError(t, err)
	require.Equal(t, `<p>Hi <a href="https://example.test/old"><b>read</b> that</a></p>`, got)
	markup = `<p>Hello <a href="https://example.test/old"><b>https://example.test/</b><span>old</span></a></p>`
	got, err = editDraftHTML(markup, "Hello https://example.test/old", "Hi https://example.test/old")
	require.NoError(t, err)
	require.Equal(t, strings.Replace(markup, "Hello", "Hi", 1), got)
}

func TestRichDraftManyWhitespaceSpans(t *testing.T) {
	plain := strings.Repeat("one  two ", 8) + "end"
	markup := strings.Repeat("<span>one two </span>", 8) + "<b>end</b>"
	got, err := editDraftHTML(markup, plain, strings.TrimSuffix(plain, "end")+"finish")
	require.NoError(t, err)
	require.Equal(t, strings.TrimSuffix(markup, "end</b>")+"finish</b>", got)
}

func TestRichDraftInsertAtParagraphBoundary(t *testing.T) {
	for _, tc := range []struct{ markup, want string }{
		{"<p>First</p><p>Second</p>", "<p>First</p><p>Extra Second</p>"},
		{"<p><span>First</span></p><p><span>Second</span></p>", "<p><span>First</span></p><p><span>Extra Second</span></p>"},
		{"<p>First<br>Second</p>", "<p>First<br>Extra Second</p>"},
	} {
		got, err := editDraftHTML(tc.markup, "First\nSecond", "First\nExtra Second")
		require.NoError(t, err, tc.markup)
		require.Equal(t, tc.want, got)
	}
	got, err := editDraftHTML("<p><b>First</b><i>Second</i></p>", "FirstSecond", "FirstExtra Second")
	require.NoError(t, err)
	require.Equal(t, "<p><b>FirstExtra&#160;</b><i>Second</i></p>", got)
}

func BenchmarkRichDraftManyWhitespaceSpans(b *testing.B) {
	for _, n := range []int{1000, 4000} {
		b.Run(fmt.Sprintf("spans=%d", n), func(b *testing.B) {
			plain := strings.Repeat("one  two ", n) + "end"
			markup := strings.Repeat("<span>one two </span>", n) + "<b>end</b>"
			edited := strings.TrimSuffix(plain, "end") + "finish"
			b.ResetTimer()
			for range b.N {
				if _, err := editDraftHTML(markup, plain, edited); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestRichDraftFormattingMarkers(t *testing.T) {
	for _, tc := range []struct{ html, plain string }{
		{"<b>One</b>", "*One*"}, {"<strong>One</strong>", "*One*"}, {"<ul><li>One</li></ul>", "   - One"}, {"<ol><li>One</li></ol>", "1. One"},
	} {
		got, err := editDraftHTML(tc.html+"<div>Next</div>", tc.plain+"\nNext", tc.plain+"\nLast")
		require.NoError(t, err)
		require.Equal(t, tc.html+"<div>Last</div>", got)
	}
	_, err := editDraftHTML("<p>50</p>", "- 50", "- 60")
	require.Error(t, err)
	_, err = editDraftHTML("<p>One</p>", "*One*", "*Two*")
	require.Error(t, err)
	for _, edit := range []string{"- pears\n- plums", "- pears\nThanks"} {
		_, err := editDraftHTML("<ul><li>pears</li></ul>", "- pears", edit)
		require.ErrorContains(t, err, "adding lines in or after a list item", edit)
	}
}

func TestRichDraftDeleteParagraph(t *testing.T) {
	const gap = "<div><br></div>"
	for _, tc := range []struct{ open, close, sep string }{{"<div>", "</div>", gap}, {"<p>", "</p>", ""}} {
		block := func(text string) string { return tc.open + text + tc.close }
		a, b, c := block("Hi"), block("Meet"), block("More")
		for _, edit := range []struct{ body, want string }{
			{"Meet\n\nMore", b + tc.sep + c}, {"Hi\n\nMore", a + tc.sep + c}, {"Hi\n\nMeet", a + tc.sep + b + tc.sep},
		} {
			got, err := editDraftHTML(a+tc.sep+b+tc.sep+c, "Hi\n\nMeet\n\nMore", edit.body)
			require.NoError(t, err)
			require.Equal(t, edit.want, got)
		}
	}
	for _, tc := range []struct{ markup, plain, edit, want string }{
		{"<h2>Meet</h2><p>More</p>", "Meet\nMore", "More", "<p>More</p>"},
		{"<p>Hi</p><blockquote>More</blockquote>", "Hi\n\n> More", "Hi", "<p>Hi</p>"},
		{"<div><b>Hi</b></div><p>More</p>", "*Hi*\nMore", "More", "<p>More</p>"},
		{`<p><a href="https://example.org">https://example.org</a></p><p>More</p>`, "https://example.org\nMore", "More", "<p>More</p>"},
		{"<ul><li>One</li><li>Two</li></ul>", "- One\n- Two", "- Two", "<ul><li>Two</li></ul>"},
		{"<table><tr><td><p>Hi</p></td></tr></table><p>More</p>", "Hi\nMore", "More", "<table><tr><td></td></tr></table><p>More</p>"},
		{"<div>A</div><div>B</div><div><br></div><div>C</div>", "A\nB\n\nC", "A\n\nC", "<div>A</div><div><br></div><div>C</div>"},
		{"Hi<br><b>drop me</b><br>Bye", "Hi\n*drop me*\nBye", "Hi\nBye", "Hi<br><b></b>Bye"},
		{"A<br><br>B", "A\n\nB", "A\nB", "A<br>B"},
		{"<p>A</p><p>B</p>", "A\n\nB", "", "<div></div>"},
	} {
		got, err := editDraftHTML(tc.markup, tc.plain, tc.edit)
		require.NoError(t, err, tc.markup)
		require.Equal(t, tc.want, got)
	}
	_, err := editDraftHTML("<div>Hi<img></div><p>More</p>", "Hi [image: logo]\nMore", "More")
	require.ErrorContains(t, err, "mail client")

	cleared, err := editDraftHTML("<table><tr><td><p>A</p><p>B</p></td></tr></table>", "A\n\nB", "")
	require.NoError(t, err)
	got, err := editDraftHTML(cleared, "", "Again")
	require.NoError(t, err)
	require.Equal(t, "<table><tr><td></td></tr></table>Again", got)
}

func TestRichDraftDeleteLineBreaks(t *testing.T) {
	for _, tc := range []struct{ markup, plain, edit, want string }{
		{"Hi<br><i>middle</i><br>Bye", "Hi\nmiddle\nBye", "Hi\nBye", "Hi<br><i></i>Bye"},
		{`<div dir="ltr">Hi Bob,<div><br></div><div>Bye</div></div>`, "Hi Bob,\n\nBye\n", "Bye\n", `<div dir="ltr"><div>Bye</div></div>`},
		{"<p>Hi</p><p><b>middle</b></p><p>Bye</p>", "Hi\n*middle*\nBye", "Hi\nBye\n", "<p>Hi</p><p>Bye</p>"},
	} {
		got, err := editDraftHTML(tc.markup, tc.plain, tc.edit)
		require.NoError(t, err, tc.markup)
		assert.Equal(t, tc.want, got)
	}
}

func TestRichDraftQuoteRefusal(t *testing.T) {
	_, err := editDraftHTML("<blockquote>Hi</blockquote>", "> Hi", "Hi")
	require.ErrorContains(t, err, "mail client")
	assert.NotContains(t, err.Error(), "bold")
}

func TestRichDraftDeleteNumberedItem(t *testing.T) {
	got, err := editDraftHTML("<ol><li>One</li><li>Two</li><li>Three</li></ol>", "1. One\n2. Two\n3. Three", "1. One\n3. Three")
	require.NoError(t, err)
	require.Equal(t, `<ol><li>One</li><li value="3">Three</li></ol>`, got)
}

func TestRichDraftDeleteParentItem(t *testing.T) {
	got, err := editDraftHTML("<ul><li>One<ul><li>Two</li></ul></li></ul>", "- One\n  - Two", "  - Two")
	require.NoError(t, err)
	require.Equal(t, "<ul><li>Two</li></ul>", got)
}

func TestDraftHTMLLineBoundaries(t *testing.T) {
	for _, tc := range []struct{ name, markup, plain, edited, want string }{
		{"nested block", "<div>A<div>B</div>C</div>", "A\nB\nC", "A\nC", "<div>A<br>C</div>"},
		{"last line", "A<br>B<br>C", "A\nB\nC", "A\nB", "A<br>B"},
		{"numeric items", "<p>Hello</p><ol><li>1</li><li>2</li></ol>", "Hello\n1. 1\n2. 2", "Hi\n1. 1\n2. 2", "<p>Hi</p><ol><li>1</li><li>2</li></ol>"},
		{"implicit item ends", "<ul><li>A<li>B<li>C</ul>", "- A\n- B\n- C", "- A\n- C", "<ul><li>A<li>C</ul>"},
		{"paragraph after implicit item end", "<ul><li>A</ul><p>B</p>", "- A\nB", "- A\nB\nC", "<ul><li>A</ul><p>B<br>C</p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDraftHTMLReversedListDeletion(t *testing.T) {
	got, err := editDraftHTML("<ol reversed><li>A</li><li>B</li><li>C</li></ol>", "3. A\n2. B\n1. C", "3. A\n1. C")
	if err != nil {
		require.ErrorContains(t, err, "touches formatting")
		return
	}
	assert.Equal(t, "<ol reversed start=\"3\"><li>A</li><li value=\"1\">C</li></ol>", got)
}

func TestDraftHTMLInsertBesideBold(t *testing.T) {
	const day = "<div>see you <b>Monday</b></div>"
	for _, tc := range []struct{ markup, plain, edited, want string }{
		{day, "see you *Monday*", "see you *Monday* at noon", "<div>see you <b>Monday</b> at noon</div>"},
		{day, "see you *Monday*\n", "see you *Monday*.\n", "<div>see you <b>Monday</b>.</div>"},
		{"<div><b>Monday</b> works</div>", "*Monday* works", "Next *Monday* works", "<div>Next <b>Monday</b> works</div>"},
		{"<p><b>Note</b></p><p>Bye</p>", "*Note*\n\nBye", "*Note* more\n\nBye", "<p><b>Note</b> more</p><p>Bye</p>"},
		{"<p>Hi</p><p><b><i>Note</i></b></p>", "Hi\n\n*Note*", "Hi\n\nThe *Note*", "<p>Hi</p><p>The <b><i>Note</i></b></p>"},
		{`<p><a href="https://example.org"><b>here</b></a></p>`, "*here*", "*here* now", `<p><a href="https://example.org"><b>here</b></a> now</p>`},
		{`<p><a href="https://example.org"><b>here</b></a></p>`, "*here*", "go *here*", `<p>go <a href="https://example.org"><b>here</b></a></p>`},
	} {
		got, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
		require.NoError(t, err, tc.edited)
		assert.Equal(t, tc.want, got)
	}
	_, err := editDraftHTML("<ul><li><b>A</b></li></ul>", "- *A*", "- *A*\nB")
	require.ErrorContains(t, err, "adding lines in or after a list item")
	// A link inside bold, behind a tag the editor doesn't step over, is refused.
	const nested = `<p><b><bdo><a href="https://example.org">Note</a></bdo></b></p>`
	for _, edited := range []string{"*Note* now", "See *Note*"} {
		_, err := editDraftHTML(nested, "*Note*", edited)
		require.ErrorContains(t, err, "touches formatting", edited)
	}
}

func TestDraftHTMLInsertBesideLinkedBold(t *testing.T) {
	const small = `<p><a href="https://example.org"><small><b>Plan</b></small></a></p>`
	const spaced = `<p><a href="https://example.org"><b>here</b> </a>world</p>`
	for _, tc := range []struct{ markup, plain, edited, want string }{
		{small, "*Plan*", "*Plan* now", `<p><a href="https://example.org"><small><b>Plan</b></small></a> now</p>`},
		{small, "*Plan*", "See *Plan*", `<p>See <a href="https://example.org"><small><b>Plan</b></small></a></p>`},
		{spaced, "*here* world", "*here*! world", `<p><a href="https://example.org"><b>here</b>! </a>world</p>`},
		{spaced, "*here* world", "*here*! -world", `<p><a href="https://example.org"><b>here</b>! -</a>world</p>`},
	} {
		got, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
		require.NoError(t, err, tc.edited)
		assert.Equal(t, tc.want, got)
	}
}

func TestDraftHTMLAddAboveOpeningList(t *testing.T) {
	for _, tc := range []struct{ open, list, close, plain string }{
		{"", "<ol><li>1. Plan</li></ol>", "", "1. 1. Plan"},
		{"", "<ol><li>1. Plan</li></ol>", "", "1. Plan"},
		{`<div dir="ltr">`, "<ul><li><b>Plan</b></li></ul>", "</div>", "- *Plan*"},
	} {
		got, err := editDraftHTML(tc.open+tc.list+tc.close, tc.plain, "Agenda:\n"+tc.plain)
		require.NoError(t, err, tc.plain)
		assert.Equal(t, tc.open+"Agenda:<br>"+tc.list+tc.close, got)
	}
	// An image above the list leaves no place to tell the new line belongs above it.
	_, err := editDraftHTML(`<img alt="logo"><ul><li>Plan</li></ul>`, "[image: logo]\n- Plan", "Agenda:\n[image: logo]\n- Plan")
	require.ErrorContains(t, err, "touches formatting")
}

func TestDraftHTMLTypedListMarkers(t *testing.T) {
	for _, tc := range []struct{ list, plain string }{
		{"<ol><li>1. Plan</li><li>2. Ship</li></ol>", "1. Plan\n2. Ship"},
		{"<ol><li>1. Plan</li></ol>", "1. 1. Plan"},
		{"<ul><li>- Plan</li></ul>", "- Plan"},
		{"<ol><li>1. Call</li><li>1. Call Bob</li></ol>", "1. Call\n1. Call Bob"},
	} {
		got, err := editDraftHTML("<div>Hello</div>"+tc.list, "Hello\n"+tc.plain, "Hi\n"+tc.plain)
		require.NoError(t, err, tc.plain)
		assert.Equal(t, "<div>Hi</div>"+tc.list, got)
	}
}

func TestDraftHTMLRefusesUnsafeInsertion(t *testing.T) {
	const struck = `<p><a href="https://example.org"><bdo><b>Plan</b></bdo></a></p>`
	const list = "<ul><li>Plan</li></ul>"
	for _, tc := range []struct{ markup, plain, edited, want string }{
		{struck, "*Plan*", "See *Plan*", "touches formatting"},
		{struck, "*Plan*", "*Plan* now", "touches formatting"},
		{`<img src="cid:logo">` + list, "- Plan", "Agenda:\n- Plan", "touches formatting"},
		{"<hr>" + list, "- Plan", "Agenda:\n- Plan", "touches formatting"},
		{"<ol><li>1.</li><li>Plan</li></ol>", "1. Plan", "2. Ship", "alternatives differ"},
	} {
		_, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
		assert.ErrorContains(t, err, tc.want, tc.markup+tc.edited)
	}
}

func TestDraftHTMLInsertOutsideLinkWithAngleBracket(t *testing.T) {
	const link = `<a title="a > b" href="https://example.org"><b>Plan</b></a>`
	got, err := editDraftHTML("<p>"+link+"</p>", "*Plan*", "See *Plan* now")
	require.NoError(t, err)
	assert.Equal(t, "<p>See "+link+" now</p>", got)
}

// An edit that saves must leave a draft that can be edited again.
func TestDraftHTMLInsertBesideBoldStaysEditable(t *testing.T) {
	const link = `<p>a <a href="https://x.test"><b>B</b></a> c</p>`
	const linked = "a *B* <https://x.test> c"
	for _, tc := range []struct{ markup, plain, edited, want string }{
		{link, linked, "a *B*! <https://x.test> c", `<p>a <a href="https://x.test"><b>B</b>!</a> c</p>`},
		{link, linked, "a *B* today <https://x.test> c", `<p>a <a href="https://x.test"><b>B</b> today</a> c</p>`},
		{"<p>a <i><b>B</b></i> c</p>", "a *B* c", "a *B*   c", "<p>a <i><b>B</b></i>&#160;&#160; c</p>"},
		{"<p>a <i><b>B</b></i> c</p>", "a *B* c", "a *B*d   c", "<p>a <i><b>B</b></i>d&#160;&#160; c</p>"},
		{"<p><b>B</b></p><p>c</p>", "*B*\nc", "*B* \nc", "<p><b>B</b> </p><p>c</p>"},
	} {
		got, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
		require.NoError(t, err, tc.edited)
		assert.Equal(t, tc.want, got)
		_, err = editDraftHTML(got, tc.edited, tc.edited+"?")
		require.NoError(t, err, tc.edited)
	}
	// A link inside bold can't keep new text inside it without bolding it.
	_, err := editDraftHTML(`<p><b><a href="https://x.test">B</a></b> c</p>`, linked[2:], "*B*! <https://x.test> c")
	require.ErrorContains(t, err, "touches formatting")
}

// A comment or empty element doesn't hide the edge of a link.
func TestDraftHTMLInsertBehindEmptyMarkupInLink(t *testing.T) {
	const open = `<p><a href="https://example.org">`
	for _, empty := range []string{"<!-- note -->", "<span></span>", `<span title="a > b"><br/></span>`} {
		for _, tc := range []struct{ markup, edited string }{
			{open + "<b>Plan</b>" + empty + "</a></p>", "*Plan* today"},
			{open + empty + "<b>Plan</b></a></p>", "See *Plan*"},
		} {
			_, err := editDraftHTML(tc.markup, "*Plan*", tc.edited)
			require.ErrorContains(t, err, "touches formatting", tc.markup)
		}
	}
	// A link that starts after the word doesn't hold the new text.
	got, err := editDraftHTML(`<p><b>Plan</b><!-- a --> <!-- b --><a href="https://example.org"><img></a></p>`, "*Plan* ", "*Plan*! ")
	require.NoError(t, err)
	assert.Equal(t, `<p><b>Plan</b>!<!-- a --> <!-- b --><a href="https://example.org"><img></a></p>`, got)
}

func TestDraftHTMLRefusesEditsItCannotReadBack(t *testing.T) {
	const link = `<p><a href="https://example.org">`
	const day = "<div>see you <b>Monday</b></div>"
	for _, tc := range []struct{ markup, plain, edited string }{
		{link + "<b>Plan</b> </a></p>", "*Plan*", "*Plan* today"},
		{link + " <b>Plan</b></a></p>", "*Plan*", "See *Plan*"},
		{day, "see you *Monday*", "see you *Monday**"},
	} {
		_, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
		assert.Error(t, err, tc.markup+tc.edited)
	}
}

func TestDraftHTMLInsertOutsideNestedBold(t *testing.T) {
	const nested = "<strong><abbr><b>Plan</b></abbr></strong>"
	for edited, want := range map[string]string{"*Plan* today": nested + " today", "See *Plan*": "See " + nested} {
		got, err := editDraftHTML("<p>"+nested+"</p>", "*Plan*", edited)
		require.NoError(t, err, edited)
		assert.Equal(t, "<p>"+want+"</p>", got)
	}
}

func TestDraftHTMLEditsDraftEndingInBlankLines(t *testing.T) {
	const markup = "<div>Hello there<br><br></div>"
	for _, end := range []string{"\n\n", "\r\n\r\n"} {
		got, err := editDraftHTML(markup, "Hello there"+end, "Hello friend"+end)
		require.NoError(t, err)
		assert.Equal(t, "<div>Hello friend<br><br></div>", got)
	}
}

// An address written in the text is not a link's annotation.
func TestDraftHTMLInsertBeforeVisibleAddress(t *testing.T) {
	const link = `<a href="https://x.test"><b>B</b></a>`
	for _, address := range []string{" &lt;http://v.test&gt;", " <span>&lt;http://v.test&gt;</span>"} {
		for edited, added := range map[string]string{"*B*! <http://v.test>": "!", "*B* today <http://v.test>": " today"} {
			got, err := editDraftHTML("<p>"+link+address+"</p>", "*B* <http://v.test>", edited)
			require.NoError(t, err, edited)
			assert.Equal(t, "<p>"+link+added+address+"</p>", got)
		}
	}
}

// Text that an outer bold tag would still cover is refused.
func TestDraftHTMLRefusesTextInsideOuterBold(t *testing.T) {
	const link = `<p><a href="https://x.test">`
	for _, empty := range []string{"<!-- n -->", "<span></span>"} {
		for _, tc := range []struct{ markup, plain, edited string }{
			{"<p><b><b>word</b>" + empty + "</b></p>", "*word*", "*word* more"},
			{"<p><strong>" + empty + "<b>word</b></strong></p>", "*word*", "See *word*"},
			{link + "<b><b>B</b>" + empty + "</b></a> c</p>", "*B* <https://x.test> c", "*B*! <https://x.test> c"},
		} {
			_, err := editDraftHTML(tc.markup, tc.plain, tc.edited)
			require.ErrorContains(t, err, "touches formatting", tc.markup)
		}
	}
	// An empty bold element in the next paragraph doesn't enclose the word.
	got, err := editDraftHTML("<p><b>B</b></p><p><b></b>c</p>", "*B*\nc", "*B*!\nc")
	require.NoError(t, err)
	assert.Equal(t, "<p><b>B</b>!</p><p><b></b>c</p>", got)
}

func TestDraftHTMLTypedListMarkersSplitAcrossSpans(t *testing.T) {
	for list, plain := range map[string]string{
		"<ol><li><span>1.</span> Plan</li><li><span>2.</span> Ship</li></ol>":        "1. Plan\n2. Ship",
		"<ol><li><span>1</span><span>.</span> Plan</li><li>2<b>.</b> Ship</li></ol>": "1. Plan\n2*.* Ship",
		"<ol><li><span>1.</span><span>&nbsp;Plan</span></li><li>2. Ship</li></ol>":   "1. Plan\n2. Ship",
	} {
		got, err := editDraftHTML(list, plain, "Agenda:\n"+plain)
		require.NoError(t, err, list)
		assert.Equal(t, "Agenda:<br>"+list, got)
	}
}

func TestDraftHTMLInsertOutsideTagsAroundBold(t *testing.T) {
	const struck = "<s><b>$50</b></s>"
	const linked = `<a href="https://x.test"><s><b>B</b></s></a>`
	for _, tc := range []struct{ markup, plain, edited, want string }{
		{struck + " today", "*$50* today", "*$50*, now today", struck + ", now today"},
		{struck, "*$50*", "Was *$50*", "Was " + struck},
		{linked, "*B* <https://x.test>", "*B*! <https://x.test>", `<a href="https://x.test"><s><b>B</b></s>!</a>`},
	} {
		got, err := editDraftHTML("<p>"+tc.markup+"</p>", tc.plain, tc.edited)
		require.NoError(t, err, tc.edited)
		assert.Equal(t, "<p>"+tc.want+"</p>", got)
	}
	// An empty inline element doesn't hide the outer bold tag.
	for _, tc := range []struct{ markup, edited string }{
		{"<strong><b>Plan</b><small></small></strong>", "*Plan* now"},
		{"<strong><small></small><b>Plan</b></strong>", "See *Plan*"},
	} {
		_, err := editDraftHTML("<p>"+tc.markup+"</p>", "*Plan*", tc.edited)
		require.ErrorContains(t, err, "touches formatting", tc.edited)
	}
}

func TestDraftHTMLUnreadableEditNamesFormatting(t *testing.T) {
	_, err := editDraftHTML("<ol><li>1. Plan</li><li>2. Ship</li></ol>", "1. 1. Plan\n2. 2. Ship", "1.  Plan\n2. 2. Ship")
	require.ErrorContains(t, err, "touches formatting")
}
