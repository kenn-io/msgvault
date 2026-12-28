package mime

import (
	"strings"
	"testing"
	"time"

	"github.com/jhillyerd/enmime/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

// emailOptions is an alias for testemail.Options for local convenience.
type emailOptions = testemail.Options

// makeRawEmail delegates to testemail.MakeRaw.
func makeRawEmail(opts emailOptions) []byte {
	return testemail.MakeRaw(opts)
}

// mustParse calls Parse and fails the test on error.
func mustParse(t *testing.T, raw []byte) *Message {
	t.Helper()
	msg, err := Parse(raw)
	require.NoError(t, err, "Parse() failed")
	return msg
}

// parseEmail combines makeRawEmail and mustParse into a single test helper.
func parseEmail(t *testing.T, opts emailOptions) *Message {
	t.Helper()
	return mustParse(t, makeRawEmail(opts))
}

// TestNormalizeListID catches removal or regression of the List-Id normalizer.
func TestNormalizeListID(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "display name plus bracketed identifier",
			input: "Example List <list.example.org>",
			want:  "<list.example.org>",
		},
		{
			name:  "angle bracket in decoded display name",
			input: `"Weekly <News>" <news.vendor.example>`,
			want:  "<news.vendor.example>",
		},
		{
			name:  "bare bracketed identifier",
			input: "<list.example.org>",
			want:  "<list.example.org>",
		},
		{
			name:  "folded whitespace around bracketed identifier",
			input: "\r\n\t <list.example.org> \r\n",
			want:  "<list.example.org>",
		},
		{
			name:  "internal token whitespace preserved",
			input: "Example List < list.example.org >",
			want:  "< list.example.org >",
		},
		{
			name:  "raw identifier fallback",
			input: "  list.example.org  ",
			want:  "list.example.org",
		},
		{
			name:  "empty identifier",
			input: "",
			want:  "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeListID(tc.input))
		})
	}
}

// TestParseListID catches removal of ListID from the parsed message or its
// assignment from the List-Id header.
func TestParseListID(t *testing.T) {
	msg := mustParse(t, []byte("From: sender@example.com\r\n"+
		"To: recipient@example.com\r\n"+
		"Subject: mailing list\r\n"+
		"List-Id: Example List <list.example.org>\r\n"+
		"\r\nbody\r\n"))

	assert.Equal(t, "<list.example.org>", msg.ListID)
}

func TestParsePreservesAuthoritativeAttachmentEvidence(t *testing.T) {
	assert := assert.New(t)
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: attachment evidence\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--outer\r\nContent-Type: application/pdf\r\n" +
		"Content-Disposition: attachment; filename=report.pdf\r\n\r\npdf\r\n" +
		"--outer\r\nContent-Type: image/png; name=inline.png\r\n" +
		"Content-Disposition: inline; filename=inline.png\r\n" +
		"Content-ID: <inline-1>\r\n\r\npng\r\n" +
		"--outer--\r\n")

	msg := mustParse(t, raw)
	require.Len(t, msg.Attachments, 2)
	assert.Equal("attachment", msg.Attachments[0].Disposition)
	assert.False(msg.Attachments[0].IsInline)
	assert.NotEmpty(msg.Attachments[0].PartKey)
	assert.Equal("inline", msg.Attachments[1].Disposition)
	assert.True(msg.Attachments[1].IsInline)
	assert.Equal("inline-1", msg.Attachments[1].ContentID)
	assert.NotEmpty(msg.Attachments[1].PartKey)
	assert.NotEqual(msg.Attachments[0].PartKey, msg.Attachments[1].PartKey)

	ambiguous := makeAttachment(&enmime.Part{
		PartID: "4", ContentType: "image/jpeg", FileName: "ambiguous.jpg", Content: []byte("jpeg"),
	}, false)
	assert.Empty(ambiguous.Disposition)
	assert.False(ambiguous.IsInline)
	assert.Equal("mime:4", ambiguous.PartKey)
}

func TestParse_InvalidPartContentType(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: Statement ready\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/plain\r\n\r\nAttached is a synthetic statement.\r\n" +
		"--outer\r\nContent-Type: cannot open (No such file or directory)\r\n" +
		"Content-Disposition: attachment; filename=statement.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nAAH+/w==\r\n" +
		"--outer--\r\n")

	msg, err := Parse(raw)
	require.NoError(err)
	assert.Equal("Statement ready", msg.Subject)
	assert.Equal("Attached is a synthetic statement.", msg.BodyText)
	require.Len(msg.Attachments, 1)
	assert.Equal("statement.pdf", msg.Attachments[0].Filename)
	assert.Equal("application/octet-stream", msg.Attachments[0].ContentType)
	assert.Equal([]byte{0, 1, 254, 255}, msg.Attachments[0].Content)
}

func TestParse_InvalidTextPartContentTypeDefaultsToBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: malformed body type\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text plain\r\n\r\nsearchable body\r\n" +
		"--outer--\r\n")

	msg := mustParse(t, raw)
	assert.Equal("searchable body", msg.BodyText)
	assert.Empty(msg.Attachments)
	require.Len(msg.Errors, 1)
	assert.Contains(msg.Errors[0], "invalid Content-Type treated as text/plain")
}

func TestParse_TextPlainContentTypeWithTrailingSemicolon(t *testing.T) {
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: trailing semicolon\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain;\r\n\r\n" +
		"searchable body\r\n")

	msg := mustParse(t, raw)
	assert.Equal(t, "searchable body", strings.TrimSpace(msg.BodyText))
	assert.Empty(t, msg.Attachments)
}

func TestParse_InvalidPartContentTypePreservesNameParameter(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: name parameter\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--outer\r\nContent-Type: invalid value; name=named.pdf\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nc3ludGhldGljIHBkZiBieXRlcw==\r\n" +
		"--outer--\r\n")

	msg := mustParse(t, raw)
	require.Len(msg.Attachments, 1)
	assert.Equal("named.pdf", msg.Attachments[0].Filename)
	assert.Equal("application/octet-stream", msg.Attachments[0].ContentType)
	assert.Empty(msg.Attachments[0].Disposition)
	assert.False(msg.Attachments[0].IsInline)
	assert.Equal([]byte("synthetic pdf bytes"), msg.Attachments[0].Content)
}

func TestParse_PreservesContentIDAsWritten(t *testing.T) {
	for _, tc := range []struct{ name, header, want string }{
		{"plain", "<image-1@x.example>", "image-1@x.example"},
		{"plus", "<part1.abc+def@x.example>", "part1.abc+def@x.example"},
		{"percent escape", "<part1%20abc@x.example>", "part1%20abc@x.example"},
		{"surrounding whitespace", " \t<image-1@x.example> \t", "image-1@x.example"},
		{"without brackets", "part1.abc+def@x.example", "part1.abc+def@x.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte("MIME-Version: 1.0\r\n" +
				"Content-Type: multipart/related; boundary=outer\r\n\r\n" +
				"--outer\r\nContent-Type: text/html\r\n\r\n<p>body</p>\r\n" +
				"--outer\r\nContent-Type: image/png\r\n" +
				"Content-Disposition: inline\r\n" +
				"Content-ID: " + tc.header + "\r\n\r\npng\r\n" +
				"--outer--\r\n")

			msg := mustParse(t, raw)
			require.Len(t, msg.Attachments, 1)
			assert.Equal(t, tc.want, msg.Attachments[0].ContentID)
		})
	}
}

func TestParse_InvalidPartContentTypePreservesContentIDAsInline(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: inline resource\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/related; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/html\r\n\r\n<img src=\"cid:image-1\">\r\n" +
		"--outer\r\nContent-Type: invalid value\r\n" +
		"Content-ID: <image-1>\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\nAAH+/w==\r\n" +
		"--outer--\r\n")

	msg := mustParse(t, raw)
	require.Len(msg.Attachments, 1)
	assert.Equal("application/octet-stream", msg.Attachments[0].ContentType)
	assert.Equal("image-1", msg.Attachments[0].ContentID)
	assert.Empty(msg.Attachments[0].Disposition)
	assert.True(msg.Attachments[0].IsInline)
	assert.Equal([]byte{0, 1, 254, 255}, msg.Attachments[0].Content)
}

func TestParse_InvalidMultipartContentTypeWithBoundaryRemainsFatal(t *testing.T) {
	raw := []byte("From: sender@example.com\r\n" +
		"To: recipient@example.com\r\n" +
		"Subject: malformed multipart\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--outer--\r\n")

	msg, err := Parse(raw)
	assert.Nil(t, msg)
	require.ErrorContains(t, err, "expected slash after first token")
}

func TestParseWithRecovery_FatalMultipartSalvagesHeaders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("From: Sender Example <sender@example.test>\r\n" +
		"To: Recipient Example <recipient@example.test>\r\n" +
		"Cc: Copy Example <copy@example.test>\r\n" +
		"Subject: =?UTF-8?Q?Recovered_=E2=9C=93?=\r\n" +
		"Date: Tue, 02 Jan 2024 15:04:05 +0000\r\n" +
		"Received: from relay.example.test by mx.example.test; Wed, 03 Jan 2024 15:04:05 +0000\r\n" +
		"Received: from sender.example.test by relay.example.test; Tue, 02 Jan 2024 15:04:05 +0000\r\n" +
		"Message-ID: <message@example.test>\r\n" +
		"In-Reply-To: <parent@example.test>\r\n" +
		"List-Id: Project Updates <updates.example.test>\r\n" +
		"References: <root@example.test>\r\n" +
		"\t<parent@example.test>\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart mixed; boundary=outer\r\n\r\n" +
		"--outer\r\nContent-Type: text/plain\r\n\r\nbody\r\n" +
		"--outer--\r\n")

	msg, err := ParseWithRecovery(raw, "snippet fallback")
	require.ErrorContains(err, "expected slash after first token")
	require.NotNil(msg)
	assert.Equal("Recovered ✓", msg.Subject)
	assert.Equal(time.Date(2024, 1, 2, 15, 4, 5, 0, time.UTC), msg.Date)
	assert.Equal("Tue, 02 Jan 2024 15:04:05 +0000", msg.RawDateHeader)
	assert.Equal([]time.Time{
		time.Date(2024, 1, 3, 15, 4, 5, 0, time.UTC),
		time.Date(2024, 1, 2, 15, 4, 5, 0, time.UTC),
	}, msg.ReceivedDates)
	assert.Equal([]Address{{
		Name: "Sender Example", Email: "sender@example.test", Domain: "example.test",
	}}, msg.From)
	assert.Equal([]Address{{
		Name: "Recipient Example", Email: "recipient@example.test", Domain: "example.test",
	}}, msg.To)
	assert.Equal([]Address{{
		Name: "Copy Example", Email: "copy@example.test", Domain: "example.test",
	}}, msg.Cc)
	assert.Equal("<message@example.test>", msg.MessageID)
	assert.Equal("<parent@example.test>", msg.InReplyTo)
	assert.Equal("<updates.example.test>", msg.ListID)
	assert.Equal([]string{"root@example.test", "parent@example.test"}, msg.References)
	assert.Contains(msg.BodyText, "MIME parsing failed")
	assert.Contains(msg.BodyText, "Raw MIME data is preserved")
	assert.True(IsRecoveryPlaceholder(msg.BodyText))
	assert.False(IsRecoveryPlaceholder(msg.BodyText + "\nWhat does this mean?"))
	assert.False(IsRecoveryPlaceholder("The error was:\n" + msg.BodyText))
	assert.Empty(msg.BodyHTML)
	assert.Empty(msg.Attachments)
}

func TestParseWithRecovery_FatalMultipartSanitizesThreadingHeaders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("Message-ID: <message-\xff@example.test>\r\n" +
		"In-Reply-To: <parent-\xfe@example.test>\r\n" +
		"References: <root-\xfd@example.test>\r\n" +
		"Content-Type: multipart mixed; boundary=outer\r\n\r\n" +
		"--outer--\r\n")

	msg, err := ParseWithRecovery(raw, "snippet fallback")

	require.ErrorContains(err, "expected slash after first token")
	assert.Equal("<message-\uFFFD@example.test>", msg.MessageID)
	assert.Equal("<parent-\uFFFD@example.test>", msg.InReplyTo)
	assert.Equal([]string{"root-\uFFFD@example.test"}, msg.References)
}

func TestParseWithRecovery_UsesFallbackWithoutRecoverableHeaders(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	msg, err := ParseWithRecovery(
		[]byte("not valid mime at all - just garbage"),
		"snippet fallback",
	)

	require.Error(err)
	require.NotNil(msg)
	assert.Equal("snippet fallback", msg.Subject)
	assert.Empty(msg.From)
	assert.True(msg.Date.IsZero())
	assert.Contains(msg.BodyText, "MIME parsing failed")
}

func TestParseWithRecovery_DoesNotSalvageHeadersFromBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("Content-Type: multipart mixed; boundary=outer\r\n\r\n" +
		"Subject: body spoof\r\n" +
		"From: body@example.test\r\n")

	msg, err := ParseWithRecovery(raw, "snippet fallback")

	require.Error(err)
	require.NotNil(msg)
	assert.Equal("snippet fallback", msg.Subject)
	assert.Empty(msg.From)
}

func TestParseWithRecovery_SkipsMalformedTopLevelHeaderLine(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	raw := []byte("this is not a header\r\n" +
		"From: sender@example.test\r\n" +
		"Subject: recovered after malformed line\r\n\r\n" +
		"body\r\n")

	msg, err := ParseWithRecovery(raw, "snippet fallback")

	require.Error(err)
	require.NotNil(msg)
	assert.Equal("recovered after malformed line", msg.Subject)
	assert.Equal([]Address{{
		Email: "sender@example.test", Domain: "example.test",
	}}, msg.From)
}

func TestTokenizeHeaders_FoldedHeader(t *testing.T) {
	raw := []byte("References: <root@example.test>\r\n" +
		"\t<second@example.test>\r\n" +
		" <third@example.test>\r\n\r\n")

	headers := tokenizeHeaders(raw)
	require.Len(t, headers["references"], 1)
	assert.Equal(t, "<root@example.test> <second@example.test> <third@example.test>", headers["references"][0])
}

func BenchmarkTokenizeHeadersFolded(b *testing.B) {
	var raw strings.Builder
	raw.WriteString("References: <root@example.test>\r\n")
	for range 4096 {
		raw.WriteString("\t<next@example.test>\r\n")
	}
	raw.WriteString("\r\n")
	rawBytes := []byte(raw.String())

	var headers map[string][]string
	b.ReportAllocs()
	for b.Loop() {
		headers = tokenizeHeaders(rawBytes)
	}
	require.Len(b, headers["references"], 1)
}

// assertAddress checks that got has exactly wantLen elements and got[idx] has the expected email and (optionally) domain.
func assertAddress(t *testing.T, got []Address, wantLen, idx int, wantEmail, wantDomain string) {
	t.Helper()
	require.Len(t, got, wantLen, "Address slice length")
	require.GreaterOrEqual(t, idx, 0, "idx %d out of bounds for slice of length %d", idx, len(got))
	require.Less(t, idx, len(got), "idx %d out of bounds for slice of length %d", idx, len(got))
	assert.Equal(t, wantEmail, got[idx].Email, "Address[%d].Email", idx)
	if wantDomain != "" {
		assert.Equal(t, wantDomain, got[idx].Domain, "Address[%d].Domain", idx)
	}
}

func TestExtractDomain(t *testing.T) {
	tests := []struct {
		email  string
		domain string
	}{
		{"user@example.com", "example.com"},
		{"USER@EXAMPLE.COM", "example.com"},
		{"user@sub.domain.org", "sub.domain.org"},
		{"nodomain", ""},
		{"", ""},
		{"@domain.com", "domain.com"},
	}

	for _, tc := range tests {
		t.Run(tc.email, func(t *testing.T) {
			got := ExtractDomain(tc.email)
			assert.Equal(t, tc.domain, got, "ExtractDomain(%q)", tc.email)
		})
	}
}

func TestParseReferences(t *testing.T) {
	tests := []struct {
		input string
		want  []string
	}{
		{"<abc@example.com>", []string{"abc@example.com"}},
		{"<a@x.com> <b@y.com>", []string{"a@x.com", "b@y.com"}},
		{"<a@x.com>\n\t<b@y.com>", []string{"a@x.com", "b@y.com"}},
		{"<a@example.org><b@example.org>", []string{"a@example.org", "b@example.org"}},
		{"<a@example.org><b@example.org><c@example.org>", []string{"a@example.org", "b@example.org", "c@example.org"}},
		{"bare-id <b@example.org>", []string{"bare-id", "b@example.org"}},
		{"<nested<bad@example.test>>", []string{"nested<bad@example.test"}},
		{"", nil},
		{"   ", nil},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := parseReferences(tc.input)
			assert.Equal(t, tc.want, got, "parseReferences(%q)", tc.input)
		})
	}
}

func TestHasNumericOffset(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		// Numeric offsets should return true
		{"+0700", true},
		{"-0700", true},
		{"+07:00", true},
		{"-07:00", true},
		{"Mon, 02 Jan 2006 15:04:05 -0700", true},
		{"Mon, 02 Jan 2006 15:04:05 +0000", true},
		{"2006-01-02T15:04:05-07:00", true},
		{"2006-01-02T15:04:05+00:00", true},

		// Z suffix (UTC) should return true
		{"2006-01-02T15:04:05Z", true},
		{"Z", true},

		// Named timezones should return false
		{"MST", false},
		{"Mon, 02 Jan 2006 15:04:05 MST", false},
		{"Mon, 02 Jan 2006 15:04:05 PST", false},
		{"Mon Jan 2 15:04:05 MST 2006", false},

		// Mixed: numeric offset with parenthesized named TZ should return true
		{"Mon, 02 Jan 2006 15:04:05 -0700 (PST)", true},
		{"Mon, 02 Jan 2006 15:04:05 +0700 (UTC)", true},

		// Empty and no timezone
		{"", false},
		{"Mon, 02 Jan 2006 15:04:05", false},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := hasNumericOffset(tc.input)
			assert.Equal(t, tc.want, got, "hasNumericOffset(%q)", tc.input)
		})
	}
}

func TestToUTC(t *testing.T) {
	// Test with numeric offset: should perform proper timezone conversion
	t.Run("numeric offset converts to UTC", func(t *testing.T) {
		// Create a time at 15:04:05 in -0700 timezone
		loc := time.FixedZone("test", -7*60*60)
		input := time.Date(2006, 1, 2, 15, 4, 5, 0, loc)

		got := toUTC(input, true)

		// Should be 22:04:05 UTC (15:04:05 + 7 hours)
		want := time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)
		assert.True(t, got.Equal(want), "toUTC() with numeric offset = %v, want %v", got, want)
	})

	// Test with named timezone: should keep same time values but mark as UTC
	t.Run("unknown named timezone keeps same values as UTC", func(t *testing.T) {
		// Create a time at 15:04:05 with a non-RFC-5322 zone name
		loc := time.FixedZone("test", -7*60*60)
		input := time.Date(2006, 1, 2, 15, 4, 5, 0, loc)

		got := toUTC(input, false)

		// Should be 15:04:05 UTC (same wall-clock time, different instant)
		want := time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)
		assert.True(t, got.Equal(want), "toUTC() with unknown named timezone = %v, want %v", got, want)
		assert.Equal(t, time.UTC, got.Location(), "toUTC() location")
	})
}

func TestParseDate(t *testing.T) {
	// parseDate returns zero time (not error) for unparseable dates.
	// This is intentional - malformed dates are common in email and
	// shouldn't fail the entire parse.

	tests := []struct {
		name  string
		input string
		want  time.Time // Zero value means we expect parse failure
	}{
		// Valid RFC date formats with numeric offsets
		{"multiple trailing comments", "Fri, 02 Jan 2026 23:59 +0000 (UTC) (sender)",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"short year with weekday", "Fri, 2 Jan 26 23:59 +0000",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"short year with seconds", "2 Jan 26 23:59:00 +0000",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"universal time", "Fri, 02 Jan 2026 23:59 UT",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"lowercase universal time", "Fri, 02 Jan 2026 23:59 ut",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"minute precision", "Fri, 02 Jan 2026 23:59 +0000",
			time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)},
		{"minute precision without weekday", "2 Jan 2026 23:59 -0700 (MST)",
			time.Date(2026, 1, 3, 6, 59, 0, 0, time.UTC)},
		{"RFC1123Z", "Mon, 02 Jan 2006 15:04:05 -0700",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"no weekday", "02 Jan 2006 15:04:05 -0700",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"parenthesized zone", "Mon, 02 Jan 2006 15:04:05 -0700 (PST)",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"double space after comma", "Mon,  2 Dec 2024 11:42:03 +0000 (UTC)",
			time.Date(2024, 12, 2, 11, 42, 3, 0, time.UTC)},
		{"ISO 8601 offset", "2006-01-02T15:04:05-07:00",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"SQL-like with tz", "2006-01-02 15:04:05 -0700",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},

		// Z suffix (UTC) - should work like numeric offset
		{"ISO 8601 UTC", "2006-01-02T15:04:05Z",
			time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)},

		// RFC 5322 section 4.3 named zones apply fixed offsets regardless of host timezone
		{"minute precision EST in summer", "2 Jul 2026 23:30 EST",
			time.Date(2026, 7, 3, 4, 30, 0, 0, time.UTC)},
		{"minute precision EDT in winter", "Fri, 02 Jan 2026 23:30 EDT",
			time.Date(2026, 1, 3, 3, 30, 0, 0, time.UTC)},
		{"RFC1123 named zone EDT", "Mon, 10 Mar 2025 10:00:00 EDT",
			time.Date(2025, 3, 10, 14, 0, 0, 0, time.UTC)},
		{"RFC1123 named zone EST", "Mon, 10 Mar 2025 10:00:00 EST",
			time.Date(2025, 3, 10, 15, 0, 0, 0, time.UTC)},
		{"lowercase named zone est", "Mon, 10 Mar 2025 10:00:00 est",
			time.Date(2025, 3, 10, 15, 0, 0, 0, time.UTC)},
		{"RFC1123 named zone CDT", "Mon, 10 Mar 2025 10:00:00 CDT",
			time.Date(2025, 3, 10, 15, 0, 0, 0, time.UTC)},
		{"RFC1123 named zone CST", "Mon, 02 Jan 2006 15:04:05 CST",
			time.Date(2006, 1, 2, 21, 4, 5, 0, time.UTC)},
		{"RFC1123 named zone MDT", "Mon, 10 Mar 2025 10:00:00 MDT",
			time.Date(2025, 3, 10, 16, 0, 0, 0, time.UTC)},
		{"RFC1123 named zone MST", "Mon, 2 Jan 2006 15:04:05 MST",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"RFC1123 named zone PDT", "Mon, 10 Mar 2025 10:00:00 PDT",
			time.Date(2025, 3, 10, 17, 0, 0, 0, time.UTC)},
		{"single-digit day named zone PST", "Mon, 2 Jan 2006 15:04:05 PST",
			time.Date(2006, 1, 2, 23, 4, 5, 0, time.UTC)},
		{"no weekday named zone EST", "02 Jan 2006 15:04:05 EST",
			time.Date(2006, 1, 2, 20, 4, 5, 0, time.UTC)},
		{"UnixDate format MST", "Mon Jan  2 15:04:05 MST 2006",
			time.Date(2006, 1, 2, 22, 4, 5, 0, time.UTC)},
		{"RFC1123 GMT", "Mon, 10 Mar 2025 10:00:00 GMT",
			time.Date(2025, 3, 10, 10, 0, 0, 0, time.UTC)},
		// Non-RFC-5322 named zones remain wall-clock UTC
		{"non-RFC5322 named zone IST", "Mon, 10 Mar 2025 10:00:00 IST",
			time.Date(2025, 3, 10, 10, 0, 0, 0, time.UTC)},

		// No timezone at all - treated like named TZ (no offset to convert)
		{"SQL-like no tz", "2006-01-02 15:04:05",
			time.Date(2006, 1, 2, 15, 4, 5, 0, time.UTC)},

		// Edge case: parenthesized TZ differs from main TZ
		// The numeric offset (+0700) should be used for conversion
		{"numeric offset with different paren TZ", "Mon, 02 Jan 2006 15:04:05 +0700 (UTC)",
			time.Date(2006, 1, 2, 8, 4, 5, 0, time.UTC)},

		// mbox-derived Date headers with a stray unindented continuation
		// line ("."), which enmime folds onto the header value
		{"trailing malformed continuation dot", "Thu, 27 May 2004 17:06:42 -0500 .",
			time.Date(2004, 5, 27, 22, 6, 42, 0, time.UTC)},

		// US-style weekday + month-day order, no comma after day
		{"weekday US month-day order", "Tue, Oct 17 2000 02:15:24 -0700",
			time.Date(2000, 10, 17, 9, 15, 24, 0, time.UTC)},

		// Invalid/unparseable dates should return zero time
		{"empty", "", time.Time{}},
		{"garbage", "not a date", time.Time{}},
		{"date only", "2006-01-02", time.Time{}},
		{"spelled month", "January 2, 2006", time.Time{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			got := parseDate(tc.input)
			if tc.want.IsZero() {
				assert.True(got.IsZero(), "parseDate(%q) = %v, want zero time", tc.input, got)
				return
			}
			assert.True(got.Equal(tc.want), "parseDate(%q) = %v, want %v", tc.input, got, tc.want)
			assert.Equal(time.UTC, got.Location(), "parseDate(%q) location", tc.input)
		})
	}
}

func TestParseHTMLBodyText(t *testing.T) {
	for _, tc := range []struct{ html, want string }{
		{`<p><b>Sale</b> to<i>day</i>: CPU < 5%</p><table><tr><td>Plan</td><td>Free</td></tr></table><div><a href="https://shop.example">Shop</a> <img alt="now"><script>skip()</script></div>`, "Sale today: CPU < 5%\n\nPlan\tFree\nShop (https://shop.example) now"},
		{`<img src="cid:logo@example.com">`, ""},
		{"<template>draft</template>", "draft"},
		{strings.Repeat("<div>", 520) + "deep", "deep"},
	} {
		msg := mustParse(t, []byte("Content-Type: text/html; charset=utf-8\r\n\r\n"+tc.html))
		assert.Equal(t, tc.want, msg.BodyText)
		assert.Equal(t, tc.want, (&Message{BodyHTML: tc.html}).GetBodyText())
		assert.Equal(t, tc.want, HTMLBodyText(tc.html))
	}
}

func TestPreserveTextLines(t *testing.T) {
	assert.Equal(t, "<pre>one<br>two</pre>", PreserveTextLines("<pre>one\r\ntwo</pre>"))
	assert.Equal(t, "<b>one</b><br><i>two</i>", PreserveTextLines("<b>one</b>\n<i>two</i>"))
	const link = `<a
 href="https://example.org">one</a>`
	assert.Equal(t, link+"<br>two", PreserveTextLines(link+"\ntwo"))
	const indented = "<b>one</b>\n  <i>two</i>"
	assert.Equal(t, indented, PreserveTextLines(indented))
}

func TestStripHTML(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		// Basic tag stripping
		{"paragraph", "<p>Hello</p>", "Hello"},
		{"nested_span", "<div><span>Nested</span></div>", "Nested"},
		{"no_tags", "No tags", "No tags"},
		{"comparisons", "<p>x<5 and y>3</p><div>a <= b > c</div>", "x<5 and y>3\n\na <= b > c"},
		{"inline_tags", "<b>Bold</b> and <i>italic</i>", "Bold and italic"},
		{"empty", "", ""},

		// Script/style removal (including content)
		{"script_removed", "<script>alert('xss')</script>Text", "Text"},
		{"style_removed", "<style>.class{color:red}</style>Content", "Content"},
		{"head_removed", "<head><title>Title</title></head>Body", "Body"},

		// Newline normalization
		{"crlf_to_lf", "Line1\r\nLine2\r\nLine3", "Line1\nLine2\nLine3"},
		{"collapse_newlines", "Multiple\n\n\n\nNewlines", "Multiple\n\nNewlines"},

		// HTML entities
		{"nbsp_entity", "Hello&nbsp;World", "Hello World"},
		{"amp_entity", "Tom &amp; Jerry", "Tom & Jerry"},
		{"lt_gt_entities", "5 &lt; 10 &gt; 3", "5 < 10 > 3"},
		{"quote_entity", "&quot;quoted&quot;", "\"quoted\""},
		{"numeric_entity", "&#169; 2024", "© 2024"},
		{"hex_entity", "&#x2022; bullet", "• bullet"},

		// Block elements create line breaks
		{"br_tag", "Line1<br>Line2", "Line1\nLine2"},
		{"br_self_close", "Line1<br/>Line2", "Line1\nLine2"},
		{"paragraph_breaks", "<p>Para1</p><p>Para2</p>", "Para1\n\nPara2"},
		{"div_breaks", "<div>Block1</div><div>Block2</div>", "Block1\n\nBlock2"},
		{"heading_breaks", "<h1>Title</h1><p>Content</p>", "Title\n\nContent"},

		// Complex HTML email
		{
			"complex_html",
			`<html><head><style>.x{}</style></head><body>
			<p>Hello,</p>
			<p>This is a <b>test</b> email with &amp; special chars.</p>
			<br>
			<p>Thanks!</p>
			</body></html>`,
			"Hello,\n\nThis is a test email with & special chars.\n\nThanks!",
		},

		// Whitespace collapse
		{"multiple_spaces", "Hello    World", "Hello World"},
		{"nbsp_spaces", "Hello&nbsp;&nbsp;&nbsp;World", "Hello World"},

		// Preformatted content - whitespace is NOT preserved (documented behavior)
		// This is acceptable for email preview where code formatting is secondary
		{"pre_whitespace_collapsed", "<pre>  code  here  </pre>", "code here"},

		// Quoted attribute values may contain '>'
		{"double_quoted_attr_gt", `<span title="Sales > Target">Forecast</span>`, "Forecast"},
		{"single_quoted_attr_gt", `<span title='Sales > Target'>Forecast</span>`, "Forecast"},
		{"spaced_quoted_attr_gt", `<span title = "a > b" data-x='c > d'>Forecast</span>`, "Forecast"},
		{"entity_attr_gt", `<span title="Sales &gt; Target">Forecast</span>`, "Forecast"},
		{"block_quoted_attr_gt", `<p title="a > b">One</p><p>Two</p>`, "One\n\nTwo"},
		{"unquoted_attr_apostrophe", `<img alt=it's>Bob's day`, "Bob's day"},
		{"unclosed_attr_quote", `<a href="x>Link</a> text`, "Link text"},
		{"plain_text_lt_apostrophe", "it's 1 < 2, isn't it", "it's 1 < 2, isn't it"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StripHTML(tc.input)
			assert.Equal(t, tc.want, got, "StripHTML()")
		})
	}
}

func TestMessage_GetBodyText(t *testing.T) {
	// Prefers plain text
	msg := &Message{BodyText: "plain", BodyHTML: "<p>html</p>"}
	assert.Equal(t, "plain", msg.GetBodyText())

	// Keeps the whitespace of plain text with content
	msg = &Message{BodyText: "  plain\n", BodyHTML: "<p>html</p>"}
	assert.Equal(t, "  plain\n", msg.GetBodyText())

	// Keeps blank plain text when there is no HTML
	msg = &Message{BodyText: " \n"}
	assert.Equal(t, " \n", msg.GetBodyText())

	// Falls back to HTML
	msg = &Message{BodyHTML: "<p>html only</p>"}
	assert.Equal(t, "html only", msg.GetBodyText())

	// Empty
	msg = &Message{}
	assert.Empty(t, msg.GetBodyText())
}

func TestParse_BlankPlainPartUsesHTMLBody(t *testing.T) {
	raw := []byte("From: sender@example.com\r\n" +
		"Content-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n \r\n\r\n" +
		"--b\r\nContent-Type: text/html; charset=utf-8\r\n\r\n<p>Visible <b>text</b></p>\r\n" +
		"--b--\r\n")

	msg := mustParse(t, raw)

	require.NotEmpty(t, msg.BodyText, "fixture must keep a blank plain part")
	assert.Equal(t, "Visible text", msg.GetBodyText())
}

// TestParse_MinimalMessage tests our Parse wrapper with a minimal valid message.
// This verifies our wrapper works, not enmime's parsing logic.
func TestParse_MinimalMessage(t *testing.T) {
	msg := parseEmail(t, emailOptions{
		Body: "Body text",
		Headers: map[string]string{
			"Date": "Mon, 02 Jan 2006 15:04:05 -0700",
		},
	})

	assertAddress(t, msg.From, 1, 0, "sender@example.com", "example.com")
	assertAddress(t, msg.To, 1, 0, "recipient@example.com", "")
	assert.Equal(t, "Test", msg.Subject)

	assert.Equal(t, "Body text", msg.BodyText)
}

func TestParse_AddressListKeepsValidAndMalformedTokens(t *testing.T) {
	raw := []byte("From: sender@example.com\r\n" +
		"To: valid-a@example.com, v..porter@enron.com,\r\n" +
		"\tvalid-b@example.com, valid-c@example.com\r\n" +
		"Subject: Recipients\r\n\r\nBody")

	msg := mustParse(t, raw)
	got := make([]string, len(msg.To))
	for i, address := range msg.To {
		got[i] = address.Email
	}

	assert.ElementsMatch(t, []string{
		"valid-a@example.com",
		"v..porter@enron.com",
		"valid-b@example.com",
		"valid-c@example.com",
	}, got)
}

func TestParse_AddressListFallbackIgnoresQuotedNamesAndComments(t *testing.T) {
	raw := []byte("From: sender@example.com\r\n" +
		"To: \"display email-like@example.com\" <valid-a@example.com>,\r\n" +
		"\tv..porter@enron.com (comment@example.com), valid-b@example.com\r\n" +
		"Subject: Recipients\r\n\r\nBody")

	msg := mustParse(t, raw)
	got := make([]string, len(msg.To))
	for i, address := range msg.To {
		got[i] = address.Email
	}

	assert.ElementsMatch(t, []string{
		"valid-a@example.com",
		"v..porter@enron.com",
		"valid-b@example.com",
	}, got)
}

// TestParse_MalformedContinuationLineAfterDate reproduces an mbox-derived
// message where a stray, unindented "." line follows the Date header.
// enmime folds it onto the Date value as a continuation instead of erroring,
// so Parse must still recover the sent date.
func TestParse_MalformedContinuationLineAfterDate(t *testing.T) {
	raw := []byte("X-Mozilla-Status: 7001\n" +
		"X-Mozilla-Status2: 00000000\n" +
		"Date: Thu, 27 May 2004 17:06:42 -0500\n" +
		".\n" +
		"Content-Type: text/plain; charset=ISO-8859-1\n" +
		"\n" +
		"Body text.")

	msg := mustParse(t, raw)

	assert.True(t, msg.Date.Equal(time.Date(2004, 5, 27, 22, 6, 42, 0, time.UTC)),
		"msg.Date = %v", msg.Date)
	assert.Equal(t, "Thu, 27 May 2004 17:06:42 -0500 .", msg.RawDateHeader)
}

// TestParse_Latin1Charset verifies Latin-1 (ISO-8859-1) charset is handled.
func TestParse_Latin1Charset(t *testing.T) {
	// Latin-1 encoded content with special characters.
	// This test uses raw bytes because the subject/body contain non-UTF-8 Latin-1 bytes.
	raw := []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nSubject: Caf\xe9\r\nContent-Type: text/plain; charset=iso-8859-1\r\n\r\nCaf\xe9 au lait")

	msg := mustParse(t, raw)

	// enmime should convert Latin-1 to UTF-8
	// é in Latin-1 is 0xe9, in UTF-8 it's 0xc3 0xa9
	assert.Equal(t, "Café au lait", msg.BodyText)
}

// TestParse_RFC2822GroupAddress verifies RFC 2822 group address syntax is handled.
// Group syntax: "group-name: addr1, addr2, ...;".
func TestParse_RFC2822GroupAddress(t *testing.T) {
	// Message with undisclosed-recipients group (common in BCC scenarios)
	msg := parseEmail(t, emailOptions{
		To:   "undisclosed-recipients:;",
		Body: "Body",
	})

	assert.Equal(t, "Test", msg.Subject)

	// Group with no members should result in empty To list
	assert.Empty(t, msg.To, "To should be empty for undisclosed-recipients group")
}

// TestParse_RFC2822GroupAddressWithMembers verifies group with actual addresses.
func TestParse_RFC2822GroupAddressWithMembers(t *testing.T) {
	msg := parseEmail(t, emailOptions{
		To:   "team: alice@example.com, bob@example.com;",
		Body: "Body",
	})

	assert.Equal(t, "Test", msg.Subject)

	// Verify enmime flattens the group into individual recipients
	wantEmails := []string{"alice@example.com", "bob@example.com"}
	gotEmails := make([]string, len(msg.To))
	for i, addr := range msg.To {
		gotEmails[i] = addr.Email
	}
	assert.Equal(t, wantEmails, gotEmails, "Group Members")
}

// TestIsBodyPart_ContentTypeWithParams tests that Content-Type with charset
// parameters is correctly identified as body content.
func TestIsBodyPart_ContentTypeWithParams(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		filename    string
		disposition string
		wantIsBody  bool
	}{
		// Content-Type with charset parameter should still be body
		{"text/plain with charset", "text/plain; charset=utf-8", "", "", true},
		{"text/html with charset", "text/html; charset=utf-8", "", "", true},
		{"text/plain with format", "text/plain; format=flowed", "", "", true},
		{"TEXT/PLAIN uppercase with charset", "TEXT/PLAIN; CHARSET=UTF-8", "", "", true},

		// Non-text types are not body parts
		{"application/pdf", "application/pdf", "", "", false},
		{"image/png", "image/png", "", "", false},

		// With filename → attachment, not body
		{"text/plain with filename", "text/plain; charset=utf-8", "file.txt", "", false},
		{"text/html with filename", "text/html; charset=utf-8", "page.html", "", false},

		// Explicit disposition: attachment (with or without params)
		{"attachment disposition", "text/plain", "", "attachment", false},
		{"attachment with params", "text/plain", "", "attachment; filename=\"x.txt\"", false},
		{"ATTACHMENT uppercase", "text/plain", "", "ATTACHMENT; filename=\"x.txt\"", false},

		// Inline disposition is still body
		{"inline disposition", "text/plain; charset=utf-8", "", "inline", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a mock enmime.Part (we only need the fields isBodyPart checks)
			part := &enmime.Part{
				ContentType: tt.contentType,
				FileName:    tt.filename,
				Disposition: tt.disposition,
			}
			got := isBodyPart(part)
			assert.Equal(t, tt.wantIsBody, got)
		})
	}
}

// Both readers split References the same way whether or not the bracketed IDs
// are separated by whitespace, so the first reference is the thread root.
func TestReferencesAdjacentBracketedIDs(t *testing.T) {
	want := []string{"root@example.org", "parent@example.org"}
	for _, header := range []string{
		"<root@example.org><parent@example.org>",
		"<root@example.org> <parent@example.org>",
		"root@example.org parent@example.org",
	} {
		t.Run(header, func(t *testing.T) {
			raw := []byte("From: a@example.org\r\nReferences: " + header + "\r\n\r\nBody\r\n")
			msg, err := Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, want, msg.References)
			assert.Equal(t, want, ExtractEmailLinkage(raw).References)
		})
	}
}

func TestParseNamedPartWithoutDisposition(t *testing.T) {
	msg := mustParse(t, []byte("MIME-Version: 1.0\r\n"+
		"Content-Type: multipart/mixed; boundary=outer\r\n\r\n"+
		"--outer\r\nContent-Type: text/plain\r\n\r\nbody\r\n"+
		"--outer\r\nContent-Type: application/pdf; name=\"r.pdf\"\r\n\r\npdf\r\n"+
		"--outer\r\nContent-Type: text/plain; name=notes.txt\r\n\r\nnotes\r\n"+
		"--outer\r\nContent-Type: text/html; name=a.html\r\n\r\n<p>page</p>\r\n"+
		"--outer--\r\n"))

	require.Len(t, msg.Attachments, 3)
	file := msg.Attachments[0]
	assert.Equal(t, "r.pdf", file.Filename)
	assert.Equal(t, "application/pdf", file.ContentType)
	assert.Equal(t, []byte("pdf"), file.Content)
	assert.Empty(t, file.Disposition)
	assert.False(t, file.IsInline)
	assert.Equal(t, "notes.txt", msg.Attachments[1].Filename)
	assert.Equal(t, []byte("notes"), msg.Attachments[1].Content)
	assert.Equal(t, "a.html", msg.Attachments[2].Filename)
	assert.Equal(t, []byte("<p>page</p>"), msg.Attachments[2].Content)
}

func TestParseNamedUnknownDisposition(t *testing.T) {
	msg := mustParse(t, []byte("Content-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n"+
		"--b\r\nContent-Type: application/pdf; name=r.pdf\r\nContent-Disposition: x-file\r\n\r\npdf\r\n--b--\r\n"))
	require.Len(t, msg.Attachments, 1)
	assert.Equal(t, "r.pdf", msg.Attachments[0].Filename)
	assert.Equal(t, []byte("pdf"), msg.Attachments[0].Content)
}

func TestParseNamedAlternativeBodies(t *testing.T) {
	msg := mustParse(t, []byte("Content-Type: multipart/alternative; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain; name=message.txt\r\n\r\nbody\r\n"+
		"--b\r\nContent-Type: text/html; name=message.html\r\n\r\n<p>body</p>\r\n--b--\r\n"))
	assert.Contains(t, msg.BodyText, "body")
	assert.Contains(t, msg.BodyHTML, "<p>body</p>")
	assert.Empty(t, msg.Attachments)
}

func TestParseNamedRelatedBodyInAlternative(t *testing.T) {
	msg := mustParse(t, []byte("Content-Type: multipart/alternative; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nbody\r\n"+
		"--b\r\nContent-Type: multipart/related; boundary=r\r\n\r\n"+
		"--r\r\nContent-Type: text/html; name=message.html\r\n\r\n<p>body</p>\r\n"+
		"--r\r\nContent-Type: image/png; name=image.png\r\nContent-ID: <image>\r\n\r\npng\r\n--r--\r\n--b--\r\n"))
	assert.Contains(t, msg.BodyHTML, "<p>body</p>")
	require.Len(t, msg.Attachments, 1)
	assert.Equal(t, "image.png", msg.Attachments[0].Filename)
}

func TestParseNamedSinglePartBody(t *testing.T) {
	for _, mediaType := range []string{"text/plain", "text/html"} {
		t.Run(mediaType, func(t *testing.T) {
			msg := mustParse(t, []byte("Content-Type: "+mediaType+"; name=body.txt\r\n\r\nbody"))
			assert.Contains(t, msg.BodyText, "body")
			assert.Empty(t, msg.Attachments)
		})
	}
}

func TestParse_ExtendedAttachmentName(t *testing.T) {
	for _, tc := range []struct{ contentType, disposition, want string }{
		{"application/pdf", "attachment; filename*=UTF-8''caf%C3%A9.pdf; filename*=ISO-8859-1''Fa%E7ade.pdf", "café.pdf"},
		{"application/pdf", "attachment; filename*=ISO-8859-1''Fa%E7ade.pdf", "Façade.pdf"},
		{"application/pdf; name*=windows-1252'en'%80.pdf", "attachment", "€.pdf"},
		{"application/pdf", "attachment; filename=fallback.pdf; filename*0*=gb2312''%D6; filename*1*=%D0.pdf", "中.pdf"},
		{"application/pdf; name*0*=koi8-r''%D1; name*1=.pdf", "attachment", "я.pdf"},
		{"application/pdf", "attachment; filename*0*=iso-2022-jp''%1B%24B; filename*1*=%24%22%1B%28B.pdf", "あ.pdf"},
		{"application/pdf", "attachment; filename*=cp850''Fa%87ade.pdf", "Façade.pdf"},
		{"application/pdf", "attachment; filename*=cp-850''a%3DFa%87ade.pdf", "a=Façade.pdf"},
		{"application/pdf", "attachment; filename*=ibm850''Fa%87ade.pdf", "Façade.pdf"},
		{"application/pdf", "attachment; filename=fallback.pdf; filename*=iso-2022-kr''abc.pdf", "fallback.pdf"},
		{"application/pdf", "attachment; filename=fallback.pdf; filename*=iso-2022-cn''abc.pdf", "fallback.pdf"},
		{"application/pdf", "attachment; filename*=hz-gb-2312''~%7BVP~%7D.pdf", "中.pdf"},
		{"application/pdf", "attachment; filename=report.pdf; filename*=UTF-16BE''bad%ZZ.pdf", "report.pdf"},
		{"application/pdf", `attachment; filename="=?UTF-8?B?Y2Fmw6kucGRm?="; filename*=ISO-8859-1''bad%ZZ.pdf`, "café.pdf"},
		{"application/pdf", "attachment; filename=fallback.pdf; filename*=gb2312''%D6.pdf", "fallback.pdf"},
		{"application/pdf", "attachment; filename*=gb2312''%D6.pdf", "\uFFFD.pdf"},
		{"application/pdf", "attachment; filename=fallback.pdf; filename*=unknown''%E7.pdf", "fallback.pdf"},
		{"application/pdf", "attachment; filename*0*=ISO-8859-1''; filename*1*=Fa%E7ade.pdf", "Façade.pdf"},
		{"application/pdf; name*0*=ISO-8859-1''; name*1*=Fa%E7ade.pdf", "attachment", "Façade.pdf"},
		{"application/pdf", `attachment; filename="~{VP~}.pdf"; filename*=hz-gb-2312''~%7BVP~%7D.pdf`, "中.pdf"},
		{"application/pdf", "attachment; filename*0*=gb2312''%D6%D0; filename*1*=%D6.pdf", "中\uFFFD.pdf"},
		{"application/pdf", "attachment; filename*0*=gb2312''%D6%D0; filename*1*=%D6.pdf; filename=report.pdf", "report.pdf"},
		{"application/pdf", "attachment; filename=report.pdf; filename*0*=unknown-8bit''%E7; filename*1*=.pdf", "report.pdf"},
		{"application/pdf", `attachment; filename="a; filename*1=b.pdf"; filename*0*=unknown-8bit''%E7; filename*1=".pdf"`, "a; filename*1=b.pdf"},
		{"application/pdf", "attachment; filename*0*=unknown-8bit''%E7; filename*1*=.pdf", ".pdf"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			raw := "From: sender@example.com\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
				"--b\r\nContent-Type: " + tc.contentType + "\r\nContent-Disposition: " + tc.disposition + "\r\n\r\nPDF\r\n--b--\r\n"
			msg, err := Parse([]byte(raw))
			require.NoError(t, err)
			require.Len(t, msg.Attachments, 1)
			assert.Equal(t, tc.want, msg.Attachments[0].Filename)
		})
	}
}

func TestParseReturnedMessageWithoutDisposition(t *testing.T) {
	const returned = "From: me@example.com\r\nSubject: Signed lease\r\n\r\nHere is the lease."
	msg := mustParse(t, []byte("MIME-Version: 1.0\r\n"+
		"Content-Type: multipart/report; report-type=delivery-status; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain\r\n\r\nDelivery failed.\r\n"+
		"--b\r\nContent-Type: message/delivery-status\r\n\r\nAction: failed\r\n"+
		"--b\r\nContent-Type: message/rfc822\r\n\r\n"+returned+"\r\n--b--\r\n"))

	assert.Equal(t, "Delivery failed.", msg.BodyText)
	require.Len(t, msg.Attachments, 1)
	file := msg.Attachments[0]
	assert.Equal(t, "attached-message.eml", file.Filename)
	assert.Equal(t, "message/rfc822", file.ContentType)
	assert.Equal(t, []byte(returned), file.Content)
	assert.Empty(t, file.Disposition)
	assert.False(t, file.IsInline)
}

func TestVisibleText(t *testing.T) {
	assert.Equal(t, "<https://example.org>", VisibleText("<https://example.org>"))
	for _, tag := range []string{"mark", "sub", "sup", "small", "big", "strike", "ins"} {
		assert.True(t, HasHTMLTag("<"+tag+">station</"+tag+">"), tag)
	}
}
