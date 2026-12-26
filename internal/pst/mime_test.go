package pst

import (
	"bytes"
	"encoding/hex"
	"errors"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"net/mail"
	"strings"
	"testing"
	"testing/quick"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func goPSTCountErr(cause error) error {
	err := eris.Wrap(cause, "failed to get attachment table context")
	err = eris.Wrap(err, "failed to get attachment table context")
	return eris.Wrap(err, "failed to get attachment count")
}

func TestNoAttachments(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "empty attachment table",
			err:  goPSTCountErr(pstlib.ErrTableContextNoRows),
			want: true,
		},
		{
			name: "same text without sentinel",
			err:  goPSTCountErr(errors.New("go-pst: there are no rows in this table context")),
			want: false,
		},
		{
			name: "table without columns",
			err:  goPSTCountErr(pstlib.ErrTableContextNoColumns),
			want: false,
		},
		{
			name: "missing local descriptor",
			err:  goPSTCountErr(eris.Wrap(pstlib.ErrLocalDescriptorNotFound, "failed to find attachment local descriptor")),
			want: false,
		},
		{
			name: "invalid attachment index",
			err:  goPSTCountErr(pstlib.ErrAttachmentIndexInvalid),
			want: false,
		},
		{
			name: "size cap",
			err:  errAttachmentTooLarge,
			want: false,
		},
		{
			name: "nil",
			err:  nil,
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, noAttachments(tt.err))
		})
	}
}

func TestUnixNanoToTime(t *testing.T) {
	tests := []struct {
		name string
		ns   int64
		want time.Time
	}{
		{
			name: "zero",
			ns:   0,
			want: time.Time{},
		},
		{
			name: "2024-01-15 10:30:00 UTC",
			ns:   1705314600000000000,
			want: time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
		},
		{
			name: "negative",
			ns:   -1,
			want: time.Time{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := unixNanoToTime(tt.ns)
			assert.True(t, got.Equal(tt.want), "unixNanoToTime(%d) = %v, want %v", tt.ns, got, tt.want)
		})
	}
}

func TestExtractCN(t *testing.T) {
	tests := []struct {
		dn   string
		want string
	}{
		{"/O=CORP/OU=EXCHANGE/CN=RECIPIENTS/CN=JSMITH", "JSMITH"},
		{"/o=Contoso/ou=Exchange/cn=Recipients/cn=jdoe", "jdoe"},
		{"user@example.com", "user@example.com"}, // not a DN
		{"", ""},
	}
	for _, tt := range tests {
		got := extractCN(tt.dn)
		assert.Equal(t, tt.want, got, "extractCN(%q)", tt.dn)
	}
}

func TestIsExchangeDN(t *testing.T) {
	assert.True(t, isExchangeDN("/O=CORP/OU=EXCH/CN=user"), "expected true for /O= DN")
	assert.True(t, isExchangeDN("/o=corp/cn=user"), "expected true for /o= DN")
	assert.False(t, isExchangeDN("user@example.com"), "expected false for SMTP address")
}

func TestBuildRFC5322_SynthesizedHeaders(t *testing.T) {
	assert := assert.New(t)
	msg := &MessageEntry{
		EntryID:     "12345",
		FolderPath:  "Inbox",
		Subject:     "Hello World",
		BodyText:    "This is a test message.",
		SenderName:  "Alice",
		SenderEmail: "alice@example.com",
		DisplayTo:   "Bob",
		MessageID:   "<abc123@example.com>",
		SentAt:      time.Date(2024, 1, 15, 10, 30, 0, 0, time.UTC),
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assert.Contains(s, "From:", "missing From header")
	assert.Contains(s, "alice@example.com", "missing sender email")
	assert.Contains(s, "Subject:", "missing Subject header")
	assert.Contains(s, "Message-Id:", "missing Message-Id header")
	assert.Contains(s, "X-Msgvault-Synthesized: true", "missing X-Msgvault-Synthesized header")
	assert.Contains(s, "text/plain", "missing text/plain content type")
	assert.Contains(s, "This is a test message", "body text not found in output")
}

func TestBuildRFC5322_SynthesizedSenderRoundTrip(t *testing.T) {
	tests := []struct{ desc, name, email, wantName, wantEmail string }{
		{"quoted address", `"sender@example.test"`, "", "", "sender@example.test"},
		{"quoted sender email", "", "'bob@example.test'", "", "bob@example.test"},
		{"padded name", " Casey ", "", "Casey", "casey@pst.invalid"},
		{"semicolon", "Casey; Park", "", "Casey; Park", "casey; park@pst.invalid"},
		{"Exchange alias", "", "CPARK", "CPARK", "cpark@pst.invalid"},
		{"plain", "Casey Park", "casey@example.com", "Casey Park", "casey@example.com"},
		{"comma", "Park, Casey", "casey@example.com", "Park, Casey", "casey@example.com"},
		{"non-ASCII with comma", "García, Casey", "casey@example.com", "García, Casey", "casey@example.com"},
		{"non-ASCII with backslash", `EXAMPLE\García`, "casey@example.com", `EXAMPLE\García`, "casey@example.com"},
		{"colon", "Finance: Payments", "casey@example.com", "Finance: Payments", "casey@example.com"},
		{"double quotes", `Casey "CJ" Park`, "casey@example.com", `Casey "CJ" Park`, "casey@example.com"},
		{"angle-bracket address in name", "Casey <other@example.org>", "casey@example.com", "Casey <other@example.org>", "casey@example.com"},
		{"line break in name", "Park, Casey\r\nBcc: other@example.org", "casey@example.com", "Park, CaseyBcc: other@example.org", "casey@example.com"},
		{"no name", "", "casey@example.com", "", "casey@example.com"},
		{"quoted local part", "Park, Casey", `"casey park"@example.com`, "Park, Casey", "casey park@example.com"},
	}
	for _, tt := range tests {
		t.Run(tt.desc, func(t *testing.T) {
			raw, err := BuildRFC5322(&MessageEntry{SenderName: tt.name, SenderEmail: tt.email, BodyText: "Body"}, nil)
			require.NoError(t, err)
			parsed, err := msgmime.Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, []msgmime.Address{{Name: tt.wantName, Email: tt.wantEmail, Domain: tt.wantEmail[strings.LastIndexByte(tt.wantEmail, '@')+1:]}}, parsed.From)
			assert.Empty(t, parsed.Bcc)
		})
	}
}

func TestBuildRFC5322_TransportHeaders(t *testing.T) {
	assert := assert.New(t)
	transportHeaders := "Microsoft Mail Internet Headers Version 2.0\r\nFrom: alice@example.com\r\nTo: bob@example.com\r\nSubject: Test\r\nMessage-ID: <orig@example.com>\r\nDate: Mon, 15 Jan 2024 10:30:00 +0000\r\n"

	msg := &MessageEntry{
		EntryID:          "99",
		TransportHeaders: transportHeaders,
		BodyText:         "Body text here.",
		BodyHTML:         "<p>Body HTML here.</p>",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.From, 1)
	assert.Equal("alice@example.com", parsed.From[0].Email)
	// Original headers should be present.
	assert.Contains(s, "From: alice@example.com", "missing original From header")
	assert.Contains(s, "Message-ID: <orig@example.com>", "missing original Message-ID header")
	// Should NOT have synthesized header.
	assert.NotContains(s, "X-Msgvault-Synthesized", "should not have X-Msgvault-Synthesized when transport headers present")
	// Both text and HTML → multipart/alternative.
	assert.Contains(s, "multipart/alternative", "expected multipart/alternative for text+html body")
}

func TestBuildRFC5322_WithAttachments(t *testing.T) {
	assert := assert.New(t)
	msg := &MessageEntry{
		EntryID:     "42",
		Subject:     "With attachment",
		BodyText:    "See attached.",
		SenderEmail: "sender@example.com",
	}
	attachments := []AttachmentEntry{
		{
			Filename: "report.pdf",
			MIMEType: "application/pdf",
			Content:  []byte("%PDF-1.4 test"),
		},
	}

	raw, err := BuildRFC5322(msg, attachments)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assert.Contains(s, "multipart/mixed", "expected multipart/mixed for message with attachments")
	assert.Contains(s, "report.pdf", "attachment filename not found")
	assert.Contains(s, "application/pdf", "attachment content type not found")
}

func TestBuildRFC5322_AttachmentFilenameRoundTrip(t *testing.T) {
	filenames := []struct{ desc, name string }{
		{"narrow no-break space", "Screenshot 2026-10-05 at 10.00.00\u202fAM.csv"},
		{"no-break space", "Facture n°\u00a012.pdf"},
		{"emoji with zero-width joiner", "Family \U0001F468\u200D\U0001F469\u200D\U0001F467.png"},
		{"quotes and semicolon", `Notes "final"; v2.txt`},
		{"plain ASCII", "report.pdf"},
	}
	dispositions := []struct{ name, contentID string }{
		{"attachment", ""},
		{"inline", "part@example.com"},
	}
	for _, disposition := range dispositions {
		for _, tt := range filenames {
			t.Run(disposition.name+"/"+tt.desc, func(t *testing.T) {
				raw, err := BuildRFC5322(&MessageEntry{BodyText: "Body"}, []AttachmentEntry{{
					Filename:  tt.name,
					MIMEType:  "application/octet-stream",
					ContentID: disposition.contentID,
					Content:   []byte("content"),
				}})
				require.NoError(t, err)
				parsed, err := msgmime.Parse(raw)
				require.NoError(t, err)
				require.Len(t, parsed.Attachments, 1)
				got := parsed.Attachments[0]
				assert.Equal(t, tt.name, got.Filename)
				assert.Equal(t, disposition.name, got.Disposition)
				assert.Equal(t, disposition.contentID, got.ContentID)
			})
		}
	}
}

func TestBuildRFC5322_CalendarAttachmentParameters(t *testing.T) {
	const calendar = "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:review@example.com\r\nSUMMARY:Design review\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	for _, tt := range []struct{ name, mimeType, filename, wantMethod string }{
		{"no parameters", "text/calendar", "invite.ics", ""},
		{"method and charset", "text/calendar; method=REQUEST; charset=utf-8", "invite.ics", "REQUEST"},
		{"mixed case and quoted", `Text/Calendar; METHOD="CANCEL"`, "invite.ics", "CANCEL"},
		{"no filename", "text/calendar; method=REQUEST", "", "REQUEST"},
		{"non-ASCII filename", "text/calendar; method=REQUEST", "Réunion.ics", "REQUEST"},
		{"stale name parameter", "text/calendar; name=old.ics; method=REQUEST", "invite.ics", "REQUEST"},
		{"malformed parameter", "text/calendar; charset=", "invite", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			raw, err := BuildRFC5322(&MessageEntry{BodyText: "Body"}, []AttachmentEntry{{
				Filename: tt.filename, MIMEType: tt.mimeType, Content: []byte(calendar),
			}})
			require.NoError(err)
			parsed, err := msgmime.Parse(raw)
			require.NoError(err)
			require.Len(parsed.CalendarParts, 1)
			assert.Equal(calendar, string(parsed.CalendarParts[0].Content))
			assert.Equal(tt.wantMethod, parsed.CalendarParts[0].Method)
			require.Len(parsed.Attachments, 1)
			assert.Equal("text/calendar", parsed.Attachments[0].ContentType)
			assert.Equal(tt.filename, parsed.Attachments[0].Filename)
		})
	}
}

func TestBuildRFC5322_AttachmentMediaType(t *testing.T) {
	for _, tt := range []struct{ name, mimeType, content, wantType, wantContent string }{
		{"parameters", "application/pdf; x-unix-mode=0644", "%PDF-1.4 test", "application/pdf", "%PDF-1.4 test"},
		{"charset", "text/csv; charset=iso-8859-1", "caf\xe9,1", "text/csv", "café,1"},
		// The stored bytes are one base64 leaf, so the parser must not split them.
		{"boundary", "application/pdf; boundary=inner", "%PDF-1.4 test", "application/pdf", "%PDF-1.4 test"},
		{"malformed parameter", "application/pdf; name", "%PDF-1.4 test", "application/pdf", "%PDF-1.4 test"},
		{"duplicate parameter", "application/pdf; a=1; a=2", "%PDF-1.4 test", "application/octet-stream", "%PDF-1.4 test"},
		{"malformed type", "not a type", "data", "application/octet-stream", "data"},
		{"empty type", "", "data", "application/octet-stream", "data"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := BuildRFC5322(&MessageEntry{BodyText: "Body"}, []AttachmentEntry{{
				Filename: "file.dat", MIMEType: tt.mimeType, Content: []byte(tt.content),
			}})
			require.NoError(t, err)
			parsed, err := msgmime.Parse(raw)
			require.NoError(t, err)
			require.Len(t, parsed.Attachments, 1)
			got := parsed.Attachments[0]
			assert.Equal(t, "file.dat", got.Filename)
			assert.Equal(t, tt.wantType, got.ContentType)
			assert.Equal(t, tt.wantContent, string(got.Content))
		})
	}
}

func TestBuildRFC5322_MultipartAttachment(t *testing.T) {
	const content = "--inner\r\nContent-Type: text/plain\r\n\r\nSigned\r\n--inner--\r\n"
	for _, tt := range []struct{ name, mimeType string }{
		{"signed", `multipart/signed; protocol="application/pkcs7-signature"; micalg=sha-256; boundary=inner`},
		{"alternative", "multipart/alternative; boundary=inner"},
		{"mixed case", `Multipart/Signed; Boundary="inner"`},
		{"no boundary", "multipart/mixed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			raw, err := BuildRFC5322(&MessageEntry{
				MessageID: "<reply@example.com>", InReplyTo: "<parent@example.com>", BodyText: "Body",
			}, []AttachmentEntry{
				{Filename: "smime.p7m", MIMEType: tt.mimeType, Content: []byte(content)},
				{Filename: "after.pdf", MIMEType: "application/pdf", Content: []byte("%PDF-1.4 test")},
			})
			require.NoError(err)

			linkage := msgmime.ExtractEmailLinkage(raw)
			assert.Equal("complete", linkage.Outcome)
			assert.Equal([]string{"parent@example.com"}, linkage.Replies)

			parsed, err := msgmime.Parse(raw)
			require.NoError(err)
			assert.Empty(parsed.Errors)
			assert.Equal("Body", strings.TrimSpace(parsed.BodyText))
			require.Len(parsed.Attachments, 2)
			assert.Equal("smime.p7m", parsed.Attachments[0].Filename)
			assert.Equal("application/octet-stream", parsed.Attachments[0].ContentType)
			assert.Equal(content, string(parsed.Attachments[0].Content))
			assert.Equal("after.pdf", parsed.Attachments[1].Filename)

			// Only the filename may remain: the stored parameters describe the
			// multipart type.
			assert.Contains(string(raw), "\r\nContent-Type: application/octet-stream; name=smime.p7m\r\n")
		})
	}
}

func TestBuildRFC5322_SubjectFallback(t *testing.T) {
	const partial = "From: alice@example.com\r\nTo: bob@example.com\r\nDate: Mon, 15 Jan 2024 10:30:00 +0000\r\n"
	for _, tt := range []struct{ name, headers, property, want string }{
		{"absent", partial, "Northgate closure", "Northgate closure"},
		{"absent, non-ASCII property", partial, "Fermeture à Northgate", "Fermeture à Northgate"},
		{"absent, line breaks in property", partial, "Northgate\r\nBcc: injected@example.com", "Northgate Bcc: injected@example.com"},
		{"supplied", partial + "sUbJeCt: Original\r\n", "Northgate closure", "Original"},
		{"supplied, folded", partial + "Subject:\r\n Original\r\n", "Northgate closure", "Original"},
		{"supplied, space before colon", partial + "Subject : Original\r\n", "Northgate closure", "Original"},
		{"supplied, empty", partial + "Subject:\r\n", "Northgate closure", ""},
		{"no transport headers", "", "Northgate closure", "Northgate closure"},
		{"no transport headers, line breaks in property", "", "Northgate\nclosure", "Northgate closure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: tt.headers, Subject: tt.property, BodyText: "Use the other entrance"}, nil)
			require.NoError(t, err)
			parsed, err := msgmime.Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, parsed.Subject)
			assert.Empty(t, parsed.Bcc)
			assert.Equal(t, "Use the other entrance", strings.TrimSpace(parsed.BodyText))
			assert.Equal(t, 1, strings.Count(strings.ToLower(string(raw)), "\r\nsubject"), "one Subject field")
		})
	}
}

func TestBuildRFC5322_LongSubject(t *testing.T) {
	const partial = "From: alice@example.com\r\nDate: Mon, 15 Jan 2024 10:30:00 +0000\r\n"
	longest := strings.Repeat("a", 998-len("Subject: "))
	for _, tt := range []struct{ name, headers, property, want string }{
		{"words", "", strings.Repeat("Northgate closure ", 60) + "end", strings.Repeat("Northgate closure ", 60) + "end"},
		{"repeated spaces and tabs", "", strings.Repeat("Northgate  closure\t", 60) + "end", strings.Repeat("Northgate  closure\t", 60) + "end"},
		{"no spaces", "", strings.Repeat("x", 1200), strings.Repeat("x", 1200)},
		{"non-ASCII", "", strings.Repeat("Fermeture à Northgate ", 60) + "fin", strings.Repeat("Fermeture à Northgate ", 60) + "fin"},
		{"line breaks", "", strings.Repeat("Northgate closure\r\nBcc: injected@example.com\n", 30) + "end", strings.Repeat("Northgate closure Bcc: injected@example.com ", 30) + "end"},
		{"transport headers without a subject", partial, strings.Repeat("Northgate closure ", 60) + "end", strings.Repeat("Northgate closure ", 60) + "end"},
		{"longest single line", "", longest, longest},
		{"one byte too long", "", longest + "a", longest + "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, err := BuildRFC5322(&MessageEntry{
				TransportHeaders: tt.headers, Subject: tt.property, MessageID: "<long@example.com>", BodyText: "Body",
			}, nil)
			require.NoError(t, err)
			for line := range strings.SplitSeq(string(raw), "\r\n") {
				assert.LessOrEqual(t, len(line), 998, "RFC 5322 line limit")
			}
			parsed, err := msgmime.Parse(raw)
			require.NoError(t, err)
			assert.Equal(t, tt.want, parsed.Subject)
			assert.Empty(t, parsed.Bcc)
			assert.Equal(t, "<long@example.com>", parsed.MessageID)
			assert.Equal(t, "Body", strings.TrimSpace(parsed.BodyText))
		})
	}
}

func TestBuildRFC5322_EmptyBody(t *testing.T) {
	msg := &MessageEntry{
		EntryID:     "1",
		SenderEmail: "a@b.com",
		Subject:     "No body",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	assert.Contains(t, s, "text/plain", "expected text/plain even for empty body")
}

func TestSanitizeHeaderValue(t *testing.T) {
	tests := []struct{ in, want string }{
		{"normal@example.com", "normal@example.com"},
		{"evil@example.com\r\nBcc: victim@evil.com", "evil@example.comBcc: victim@evil.com"},
		{"has\nnewline", "hasnewline"},
		{"has\rreturn", "hasreturn"},
	}
	for _, tt := range tests {
		got := sanitizeHeaderValue(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeHeaderValue(%q)", tt.in)
	}
}

func TestBuildRFC5322_HeaderInjection(t *testing.T) {
	msg := &MessageEntry{
		EntryID:     "1",
		SenderEmail: "evil@example.com\r\nBcc: victim@evil.com",
		Subject:     "Test",
		BodyText:    "body",
	}
	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")
	// Check that "Bcc:" does not appear as a separate header line (the actual
	// injection vector). A sanitized value may still contain "Bcc:" as a
	// substring within the From address, but not as a new header line.
	assert.NotContains(t, string(raw), "\r\nBcc:", "header injection: Bcc header was injected via SenderEmail")
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{"../../etc/passwd", "passwd"},
		{`C:\Users\evil\payload.exe`, "payload.exe"},
		{"file\x00name.txt", "filename.txt"},
		{"normal.doc", "normal.doc"},
		{"", ""},
	}
	for _, tt := range tests {
		got := sanitizeFilename(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeFilename(%q)", tt.in)
	}
}

func TestSanitizeContentID(t *testing.T) {
	tests := []struct{ in, want string }{
		{"abc123@example.com", "abc123@example.com"},
		{"<injected>header\r\n", "injectedheader"},
	}
	for _, tt := range tests {
		got := sanitizeContentID(tt.in)
		assert.Equal(t, tt.want, got, "sanitizeContentID(%q)", tt.in)
	}
}

func TestWriteQP_TrailingSpace(t *testing.T) {
	var buf bytes.Buffer
	writeQP(&buf, "hello \nworld")
	got := buf.String()
	assert.Contains(t, got, "hello=20\r\n", "trailing space not encoded: got %q", got)
}

func TestBuildRFC5322_TransportHeadersStripMIME(t *testing.T) {
	assert := assert.New(t)
	// Transport headers that include MIME headers — these should be stripped.
	transportHeaders := "From: alice@example.com\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=us-ascii\r\nContent-Transfer-Encoding: 7bit\r\nSubject: Old MIME\r\n"

	msg := &MessageEntry{
		TransportHeaders: transportHeaders,
		BodyText:         "Hello.",
	}

	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err, "BuildRFC5322")

	s := string(raw)
	// From and Subject should be present.
	assert.Contains(s, "From: alice@example.com", "From header missing")
	assert.Contains(s, "Subject: Old MIME", "Subject header missing")
	// The old Content-Type from transport headers should not appear verbatim.
	// (Our rebuilt MIME-Version and Content-Type replaces it.)
	// We expect exactly one Content-Type occurrence (ours, for text/plain).
	count := strings.Count(s, "Content-Type:")
	assert.Equal(1, count, "expected 1 Content-Type header")
}

func TestBuildRFC5322_MAPIThreadingFallback(t *testing.T) {
	for _, tc := range []struct{ name, headers, wantID, wantParent, wantRefs string }{
		{"partial", "From: sender@example.test\r\nSubject: Thread\r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"conflicts", "mEsSaGe-iD: <original@example.test>\r\nIN-REPLY-TO: <original-parent@example.test>\r\nReferences: <original-root@example.test>\r\n", "<original@example.test>", "<original-parent@example.test>", "<original-root@example.test>"},
		{"empty", "Message-ID: \t\r\nIn-Reply-To:\r\nReferences: \r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"folded", "Message-ID:\r\n\t<folded@example.test>\r\nReferences: <original-root@example.test>\r\n <original-parent@example.test>\r\n", "<folded@example.test>", "<parent@example.test>", "<original-root@example.test> <original-parent@example.test>"},
		{"separator", "From: sender@example.test\r\n\r\nMessage-ID: <body@example.test>\r\n", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
		{"no transport", "", "<mapi@example.test>", "<parent@example.test>", "<root@example.test> <parent@example.test>"},
	} {
		for _, layout := range []string{"plain", "html", "alternative", "attachment"} {
			t.Run(tc.name+"/"+layout, func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				entry := &MessageEntry{TransportHeaders: tc.headers, SenderEmail: "sender@example.test", MessageID: " mapi@example.test ", InReplyTo: " parent@example.test ", References: "<root@example.test> <parent@example.test>", BodyText: "Body"}
				var attachments []AttachmentEntry
				if layout == "html" {
					entry.BodyText = ""
					entry.BodyHTML = "<p>Body</p>"
				}
				if layout == "alternative" {
					entry.BodyHTML = "<p>Body</p>"
				}
				if layout == "attachment" {
					attachments = []AttachmentEntry{{Filename: "example.txt", Content: []byte("Attachment")}}
				}
				raw, err := BuildRFC5322(entry, attachments)
				require.NoError(err)
				parsed, err := mail.ReadMessage(bytes.NewReader(raw))
				require.NoError(err)
				assert.Equal(tc.wantID, strings.TrimSpace(parsed.Header.Get("Message-ID")))
				assert.Equal(tc.wantParent, strings.TrimSpace(parsed.Header.Get("In-Reply-To")))
				assert.Equal(tc.wantRefs, strings.TrimSpace(parsed.Header.Get("References")))
				for _, field := range []string{"Message-Id", "In-Reply-To", "References"} {
					assert.Len(parsed.Header[field], 1, field)
				}
				full, err := msgmime.Parse(raw)
				require.NoError(err)
				assert.Equal("Body", strings.TrimSpace(full.GetBodyText()))
			})
		}
	}
}

func TestBuildRFC5322_ThreadingHeaderPrecedenceProperty(t *testing.T) {
	err := quick.Check(func(mapiBytes, originalBytes []byte, useOriginal bool) bool {
		mapiID := "mapi-" + hex.EncodeToString(mapiBytes) + "@example.test"
		originalID := "original-" + hex.EncodeToString(originalBytes) + "@example.test"
		headers := "From: sender@example.test\r\n"
		want := "<" + mapiID + ">"
		if useOriginal {
			headers += "mEsSaGe-ID:\r\n\t<" + originalID + ">\r\n"
			want = "<" + originalID + ">"
		}
		raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: headers, MessageID: mapiID, BodyText: "Body"}, nil)
		if err != nil {
			return false
		}
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		return err == nil && strings.TrimSpace(parsed.Header.Get("Message-ID")) == want && len(parsed.Header["Message-Id"]) == 1
	}, nil)
	require.NoError(t, err)
}

func TestBuildRFC5322_ThreadingFallbackRejectsHeaderInjection(t *testing.T) {
	for _, headers := range []string{"", "From: sender@example.test\r\n"} {
		raw, err := BuildRFC5322(&MessageEntry{TransportHeaders: headers, MessageID: "id@example.test\r\nBcc: injected@example.test", InReplyTo: "parent@example.test\nBcc: injected@example.test", References: "<root@example.test>\r\nBcc: injected@example.test", BodyText: "Body"}, nil)
		require.NoError(t, err)
		parsed, err := mail.ReadMessage(bytes.NewReader(raw))
		require.NoError(t, err)
		assert.Empty(t, parsed.Header.Get("Bcc"))
	}
}

func TestPstDisplayAddresses(t *testing.T) {
	msg := &MessageEntry{DisplayTo: `'bob@example.invalid'; "ann@example.invalid"; "casey park"@example.com; Park, Casey; Team @ Home; EXAMPLE\Casey; EXAMPLECasey`}
	raw, err := BuildRFC5322(msg, nil)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"casey park"@example.com`)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.To, 7)
	assert.Equal(t, "bob@example.invalid", parsed.To[0].Email)
	assert.Equal(t, "ann@example.invalid", parsed.To[1].Email)
	assert.Equal(t, "Park, Casey", parsed.To[3].Name)
	assert.Equal(t, "Team @ Home", parsed.To[4].Name)
	assert.Equal(t, `EXAMPLE\Casey`, parsed.To[5].Name)
	assert.Equal(t, "EXAMPLECasey", parsed.To[6].Name)
	assert.NotEqual(t, parsed.To[5].Email, parsed.To[6].Email)

	for _, display := range []string{"Park, Casey <casey@example.test>; bob@example.test", "casey@example.test, bob@example.test", "casey@example.test, Bob <bob@example.test>"} {
		raw, err := BuildRFC5322(&MessageEntry{DisplayTo: display}, nil)
		require.NoError(t, err)
		parsed, err := msgmime.Parse(raw)
		require.NoError(t, err)
		require.Len(t, parsed.To, 2)
		assert.Equal(t, "casey@example.test", parsed.To[0].Email)
		assert.Equal(t, "bob@example.test", parsed.To[1].Email)
	}

	for _, tt := range []struct{ display, want string }{
		{"Park, Casey <casey@example.test>, Bob <bob@example.test>", "Park, Casey <casey@example.test>, Bob <bob@example.test>"},
		{"Alice [alice@example.com]", "Alice [alice@example.com]"},
		{"a@x.example (\r\n\r\n), b@y.example", "a@x.example (), b@y.example"},
	} {
		raw, err := BuildRFC5322(&MessageEntry{DisplayTo: tt.display}, nil)
		require.NoError(t, err)
		headers, body, _ := strings.Cut(string(raw), "\r\n\r\n")
		assert.Contains(t, headers, "To: "+tt.want+"\r\n")
		assert.Contains(t, headers, "X-Msgvault-Synthesized: true")
		assert.Empty(t, body)
	}
}

func TestPstMixedRecipients(t *testing.T) {
	raw, err := BuildRFC5322(&MessageEntry{DisplayTo: "Bob Lee; Park, Casey <casey@example.test>"}, nil)
	require.NoError(t, err)
	parsed, err := msgmime.Parse(raw)
	require.NoError(t, err)
	require.Len(t, parsed.To, 2)
	assert.Equal(t, "Bob Lee", parsed.To[0].Name)
	assert.Equal(t, "casey@example.test", parsed.To[1].Email)
}

func TestBuildRFC5322_RecipientTable(t *testing.T) {
	alice := mail.Address{Name: "Alice", Address: "alice@example.test"}
	bob := mail.Address{Name: "Bob", Address: "Bob@pst.invalid"}
	for _, tc := range []struct {
		name string
		msg  MessageEntry
		want map[string][]mail.Address
	}{
		{
			"semicolon in name",
			MessageEntry{to: []mail.Address{{Name: "Lee; Alice", Address: alice.Address}}},
			map[string][]mail.Address{"To": {{Name: "Lee; Alice", Address: alice.Address}}},
		},
		{
			"quoted address as name",
			MessageEntry{to: []mail.Address{{Name: "'alice@example.test'", Address: alice.Address}}},
			map[string][]mail.Address{"To": {{Address: alice.Address}}},
		},
		{
			"Exchange name only",
			MessageEntry{to: []mail.Address{alice, {Name: "Bob", Address: recipientAddress("", "/O=Org/CN=Bob")}}},
			map[string][]mail.Address{"To": {alice, bob}},
		},
		{
			"all rows blank",
			MessageEntry{to: []mail.Address{{}, {}}, DisplayTo: "Alice; Bob"},
			map[string][]mail.Address{"To": {{Name: "Alice", Address: "Alice@pst.invalid"}, bob}},
		},
		{
			"usable row beside blank row",
			MessageEntry{to: []mail.Address{alice, {}}, DisplayTo: "Alice Smith; Bob"},
			map[string][]mail.Address{"To": {alice}},
		},
		{
			"independent lists",
			MessageEntry{DisplayTo: "Bob", cc: []mail.Address{alice}, bcc: []mail.Address{{Address: "hidden@example.test"}}},
			map[string][]mail.Address{"To": {bob}, "Cc": {alice}, "Bcc": {{Address: "hidden@example.test"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := BuildRFC5322(&tc.msg, nil)
			require.NoError(t, err)
			msg, err := mail.ReadMessage(bytes.NewReader(raw))
			require.NoError(t, err)
			for header, want := range tc.want {
				got, err := msg.Header.AddressList(header)
				require.NoError(t, err)
				require.Len(t, got, len(want))
				for i := range want {
					assert.Equal(t, want[i], *got[i])
				}
			}
		})
	}
}

func TestRecipientAddress(t *testing.T) {
	const other = "other@example.test"
	const dn = "/O=Org/CN=alice@example.test"
	for _, tc := range []struct{ smtp, other, want string }{
		{" 'alice@example.test' ", other, "alice@example.test"},
		{"", dn, ""},
		{"", other, other},
		{"invalid", other, other},
		{dn, other, other},
	} {
		assert.Equal(t, tc.want, recipientAddress(tc.smtp, tc.other), tc.smtp)
	}
}
