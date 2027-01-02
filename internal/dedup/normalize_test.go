package dedup

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	msgmime "go.kenn.io/msgvault/internal/mime"
)

func TestNormalizeRawMIME(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		wantSame bool   // true if output should equal input
		contains string // substring the output must contain
		excludes string // substring the output must NOT contain
	}{
		{
			name:     "strips Received header (CRLF)",
			input:    []byte("Received: from mx1.google.com\r\nFrom: alice@example.com\r\nSubject: Hi\r\n\r\nBody"),
			contains: "From: alice@example.com",
			excludes: "Received",
		},
		{
			name:     "strips multiple transport headers",
			input:    []byte("Delivered-To: bob@example.com\r\nX-Gmail-Labels: INBOX\r\nAuthentication-Results: spf=pass\r\nFrom: alice@example.com\r\nSubject: Test\r\n\r\nBody"),
			contains: "From: alice@example.com",
			excludes: "Delivered-To",
		},
		{
			name:     "preserves non-transport headers",
			input:    []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: Meeting\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\nBody text"),
			contains: "Subject: Meeting",
		},
		{
			name:     "handles LF-only line endings",
			input:    []byte("Received: from mx1\nFrom: alice@example.com\nSubject: Test\n\nBody with LF"),
			contains: "From: alice@example.com",
			excludes: "Received",
		},
		{
			name:     "no header/body separator returns raw unchanged",
			input:    []byte("This is just a blob of text with no headers"),
			wantSame: true,
		},
		{
			name:     "empty body preserved",
			input:    []byte("From: alice@example.com\r\nSubject: Empty\r\n\r\n"),
			contains: "Subject: Empty",
		},
		{
			name:     "preserves body content exactly",
			input:    []byte("Received: from mx1\r\nFrom: a@b.com\r\n\r\nExact body content here."),
			contains: "Exact body content here.",
		},
		{
			name:     "LF headers with CRLF in body uses earliest boundary",
			input:    []byte("From: a@b.com\nSubject: Test\n\nBody has \r\n\r\n inside"),
			contains: "Body has \r\n\r\n inside",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			inputCopy := make([]byte, len(tt.input))
			copy(inputCopy, tt.input)

			result := msgmime.NormalizeRawMIME(tt.input)

			assert.True(bytes.Equal(tt.input, inputCopy), "normalizeRawMIME mutated its input buffer")

			if tt.wantSame {
				assert.True(bytes.Equal(result, tt.input), "expected unchanged output, got:\n%s", result)
				return
			}
			if tt.contains != "" {
				assert.True(bytes.Contains(result, []byte(tt.contains)), "output missing %q:\n%s", tt.contains, result)
			}
			if tt.excludes != "" {
				assert.False(bytes.Contains(result, []byte(tt.excludes)), "output should not contain %q:\n%s", tt.excludes, result)
			}
		})
	}
}

func TestNormalizeRawMIME_DeterministicOutput(t *testing.T) {
	raw1 := []byte("Received: from mx1.google.com\r\nFrom: sender@example.com\r\nSubject: Meeting\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\nLet's meet at 3pm.")
	raw2 := []byte("Received: from mx2.google.com\r\nDelivered-To: other@example.com\r\nFrom: sender@example.com\r\nSubject: Meeting\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\nLet's meet at 3pm.")

	hash1 := msgmime.ContentHash(raw1)
	hash2 := msgmime.ContentHash(raw2)
	assert.Equal(t, hash1, hash2, "same message with different transport headers produced different hashes")
}

func contentHashes(t *testing.T, raw string) (exact, group string) {
	t.Helper()
	exact, group, err := msgmime.NormalizedRawMIMEHashes([]byte(raw), "")
	require.NoError(t, err)
	assert.Equal(t, msgmime.ContentHash([]byte(raw)), exact)
	return exact, group
}

func TestContentHashGroup_IgnoresLineBreaksAtEnd(t *testing.T) {
	const message = "From: a@example.com\nSubject: Note\n\nFirst\n\nLast"
	exact, group := contentHashes(t, message+"\n")
	for _, end := range []string{"", "\n\n", "\n\n\n", "\r\n\r\n"} {
		otherExact, otherGroup := contentHashes(t, message+end)
		assert.NotEqual(t, exact, otherExact, "exact hash of message ending in %q", end)
		assert.Equal(t, group, otherGroup, "group of message ending in %q", end)
	}
	for _, other := range []string{
		"From: a@example.com\nSubject: Note\n\nFirst\nLast\n",
		"From: a@example.com\nSubject: Note\n\nFirst\n\nLast \n",
		"From: a@example.com\nSubject: Note\n\n\nFirst\n\nLast\n",
	} {
		_, otherGroup := contentHashes(t, other)
		assert.NotEqual(t, group, otherGroup, "message %q", other)
	}
}

// A blank line at the end may join two messages in one group only when the
// parser reads the same attachments from both.
func TestContentHashGroup_KeepsLineBreaksOfAttachments(t *testing.T) {
	const record = "Content-Type: text/plain\nContent-Disposition: attachment; filename=record.txt\n\nRecord\n"
	for _, tc := range []struct {
		name, message string
		sameGroup     bool
	}{
		{"text", "Content-Type: Text/Plain; charset=utf-8\nContent-Disposition: inline\n\nRecord\n", true},
		{"HTML", "Content-Type: text/html\n\n<p>Record</p>\n", true},
		{"attached text", record, false},
		{"other type", "Content-Type: text/csv\n\nRecord\n", false},
		{"attached message", "Content-Type: message/rfc822\n\nSubject: Record\n\nRecord\n", false},
		{"base64", "Content-Type: application/pdf\nContent-Transfer-Encoding: BASE64\n\nUmVjb3Jk\n", true},
		{"closed multipart", "Content-Type: multipart/mixed;\n boundary=\"b\"\n\n--b\n" + record + "--b--\n", true},
		{"closed multipart with white space", "Content-Type: multipart/mixed; boundary=b\n\n--b\n" + record + "--b-- \t\n", true},
		{"closed multipart after a similar line", "Content-Type: multipart/mixed; boundary=b\n\n--b\n" + record + "--b--suffix\n--b--\n", true},
		{"multipart cut short", "Content-Type: multipart/mixed; boundary=b\n\n--b\n" + record, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, eol := range []string{"\n", "\r\n"} {
				message := strings.ReplaceAll(tc.message, "\n", eol)
				first, _ := msgmime.ParseWithRecovery([]byte(message), "")
				second, _ := msgmime.ParseWithRecovery([]byte(message+eol), "")
				if tc.sameGroup {
					assert.Equal(t, first.Attachments, second.Attachments)
				} else if assert.Len(t, second.Attachments, len(first.Attachments)) && assert.NotEmpty(t, first.Attachments) {
					assert.NotEqual(t, first.Attachments[0].Content, second.Attachments[0].Content)
				}

				exact, group := contentHashes(t, message)
				otherExact, otherGroup := contentHashes(t, message+eol)
				assert.NotEqual(t, exact, otherExact)
				assert.Equal(t, tc.sameGroup, group == otherGroup, "same group")
			}
		})
	}

	// Our parser ends the attachment at these lines, but strict mail readers
	// keep them in it, together with the line breaks at the end.
	for _, line := range []string{"--b--suffix", "--b-- suffix"} {
		t.Run("multipart cut short after "+line, func(t *testing.T) {
			for _, eol := range []string{"\n", "\r\n"} {
				message := strings.ReplaceAll("Content-Type: multipart/mixed; boundary=b\n\n--b\n"+record+line+"\n", "\n", eol)
				_, group := contentHashes(t, message)
				_, otherGroup := contentHashes(t, message+eol)
				assert.NotEqual(t, group, otherGroup)
			}
		})
	}
}

func TestContentHashConflictsWithMessageIDGroup(t *testing.T) {
	tests := []struct {
		name      string
		group     DuplicateGroup
		survivors map[int64]bool
		want      bool
	}{
		{
			name: "two Message-ID survivors",
			group: DuplicateGroup{Messages: []DuplicateMessage{
				{ID: 1}, {ID: 2},
			}},
			survivors: map[int64]bool{1: true, 2: true},
			want:      true,
		},
		{
			name: "Message-ID survivor and sent orphan",
			group: DuplicateGroup{Messages: []DuplicateMessage{
				{ID: 1}, {ID: 2, IsFromMe: true},
			}},
			survivors: map[int64]bool{1: true},
			want:      true,
		},
		{
			name: "Message-ID survivor and received orphan",
			group: DuplicateGroup{Messages: []DuplicateMessage{
				{ID: 1}, {ID: 2},
			}},
			survivors: map[int64]bool{1: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want,
				contentHashConflictsWithMessageIDGroup(tt.group, tt.survivors))
		})
	}
}

func TestPreserveMessageIDSurvivor(t *testing.T) {
	group := DuplicateGroup{
		Messages: []DuplicateMessage{{ID: 1}, {ID: 2}},
		Survivor: 0,
	}

	preserveMessageIDSurvivor(&group, map[int64]bool{2: true})

	assert.Equal(t, 1, group.Survivor)
}
