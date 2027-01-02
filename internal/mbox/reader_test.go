package mbox

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReader_Next_SplitsAndUnescapes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: One",
		"",
		">From should-unescape",
		">>From keep-one",
		"Normal",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next()")
	assert.True(strings.HasPrefix(msg1.FromLine, "From sender@example.com"), "FromLine mismatch: %q", msg1.FromLine)
	raw1 := string(msg1.Raw)
	assert.Contains(raw1, "From should-unescape\n", "expected unescaped From line")
	assert.Contains(raw1, ">From keep-one\n", "expected unescaped >>From -> >From")
	assert.NotContains(raw1, ">>From keep-one\n", "expected mboxrd unescape to remove one '>'")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	raw2 := string(msg2.Raw)
	assert.Contains(raw2, "Subject: Two\n", "msg2 raw")
	assert.Contains(raw2, "\n\nBody2\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_DropsBlankLineThatEndsEntry(t *testing.T) {
	const sep = "From a@example.com Mon Jan 1 00:00:00 2024"
	type entry struct{ raw, terminator string }
	for _, tc := range []struct {
		name, data string
		want       []entry
	}{
		{
			name: "LF", data: sep + "\nSubject: 1\n\nOne\n\n" + sep + "\nSubject: 2\n\nTwo\n\n",
			want: []entry{{"Subject: 1\n\nOne\n", "\n"}, {"Subject: 2\n\nTwo\n", "\n"}},
		},
		{
			name: "CRLF", data: sep + "\r\nSubject: 1\r\n\r\nOne\r\n\r\n" + sep + "\r\nSubject: 2\r\n\r\nTwo\r\n\r\n",
			want: []entry{{"Subject: 1\r\n\r\nOne\r\n", "\r\n"}, {"Subject: 2\r\n\r\nTwo\r\n", "\r\n"}},
		},
		{
			name: "LF blank line after CRLF message", data: sep + "\nSubject: 1\r\n\r\nOne\r\n\n" + sep + "\nSubject: 2\r\n\r\nTwo\r\n",
			want: []entry{{"Subject: 1\r\n\r\nOne\r\n", "\n"}, {"Subject: 2\r\n\r\nTwo\r\n", ""}},
		},
		{
			name: "message ends in its own blank lines", data: sep + "\nSubject: 1\n\nOne\n\n\n\n" + sep + "\nSubject: 2\n\nTwo\n\n\n",
			want: []entry{{"Subject: 1\n\nOne\n\n\n", "\n"}, {"Subject: 2\n\nTwo\n\n", "\n"}},
		},
		{
			name: "no blank line between entries", data: sep + "\nSubject: 1\n\nOne\n" + sep + "\nSubject: 2\n\nTwo",
			want: []entry{{"Subject: 1\n\nOne\n", ""}, {"Subject: 2\n\nTwo", ""}},
		},
		{
			name: "only blank line ends the headers", data: sep + "\nSubject: 1\n\n" + sep + "\nSubject: 2\n\n\n",
			want: []entry{{"Subject: 1\n\n", ""}, {"Subject: 2\n\n", "\n"}},
		},
		{
			name: "escaped From line before the blank line", data: sep + "\nSubject: 1\n\n\n>From here\n\n" + sep + "\nSubject: 2\n\n \n",
			want: []entry{{"Subject: 1\n\n\nFrom here\n", "\n"}, {"Subject: 2\n\n \n", ""}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewReader(strings.NewReader(tc.data))
			var got []entry
			for {
				msg, err := r.Next()
				if errors.Is(err, io.EOF) {
					break
				}
				require.NoError(t, err)
				got = append(got, entry{string(msg.Raw), msg.Terminator})
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReader_Next_CanDisableUnescape(t *testing.T) {
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: One",
		"",
		">From should-stay-escaped",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))
	r.SetUnescapeFrom(false)

	msg, err := r.Next()
	require.NoError(t, err, "Next()")
	raw := string(msg.Raw)
	assert.Contains(t, raw, ">From should-stay-escaped\n", "expected no unescaping")
	assert.NotContains(t, raw, "\n\nFrom should-stay-escaped\n", "expected >From line to remain escaped")
}

func TestReader_Next_AllowsLongLines(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	longValue := strings.Repeat("a", 10_000)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: One",
		"X-Long: " + longValue,
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next() (msg1)")
	assert.Contains(string(msg1.Raw), "X-Long: "+longValue+"\n", "expected full long header line")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	assert.Contains(string(msg2.Raw), "Subject: Two\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_EnforcesMaxMessageBytesAndContinues(t *testing.T) {
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: " + strings.Repeat("a", 200),
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReaderWithMaxMessageBytes(strings.NewReader(mboxData), 64)

	_, err := r.Next()
	require.ErrorIs(t, err, ErrMessageTooLarge, "expected ErrMessageTooLarge")

	msg2, err := r.Next()
	require.NoError(t, err, "Next() (msg2)")
	assert.Contains(t, string(msg2.Raw), "Subject: Two\n", "msg2 raw")
}

func TestReader_Next_DoesNotSplitOnUnescapedFromInBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024",
		"Subject: One",
		"",
		"Body1",
		"From this is not a separator",
		"Body3",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next() (msg1)")
	assert.Contains(string(msg1.Raw), "From this is not a separator\n", "expected body to contain unescaped From line")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	assert.Contains(string(msg2.Raw), "Subject: Two\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_AcceptsNamedTimezoneSeparators(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 MST 2024",
		"Subject: One",
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 MST 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next() (msg1)")
	assert.Contains(string(msg1.Raw), "Subject: One\n", "msg1 raw")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	assert.Contains(string(msg2.Raw), "Subject: Two\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_AcceptsRemoteFromSuffixSeparators(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00:00 2024 remote from mail.example.com",
		"Subject: One",
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:00:01 2024 remote from mail.example.com",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next() (msg1)")
	assert.Contains(string(msg1.Raw), "Subject: One\n", "msg1 raw")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	assert.Contains(string(msg2.Raw), "Subject: Two\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_AcceptsNoSecondsSeparators(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From sender@example.com Mon Jan 1 00:00 2024",
		"Subject: One",
		"",
		"Body1",
		"",
		"From sender@example.com Mon Jan 1 00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	msg1, err := r.Next()
	require.NoError(err, "Next() (msg1)")
	assert.Contains(string(msg1.Raw), "Subject: One\n", "msg1 raw")

	msg2, err := r.Next()
	require.NoError(err, "Next() (msg2)")
	assert.Contains(string(msg2.Raw), "Subject: Two\n", "msg2 raw")

	_, err = r.Next()
	require.ErrorIs(err, io.EOF, "expected EOF")
}

func TestReader_Next_SplitsOnQuotedLocalPartSender(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mboxData := strings.Join([]string{
		"From lunch@example.org Mon Dec 21 08:00:00 2026",
		"Subject: Lunch",
		"",
		"Noon at the cafe.",
		"",
		`From "rail desk"@example.org Mon Dec 21 09:00:00 2026`,
		"Subject: Booking",
		"",
		"Westbridge departure at 10:15.",
		`From "quoted text" Mon Dec 21 09:30:00 2026`,
		"",
		"From agenda@example.org Mon Dec 21 10:00:00 2026",
		"Subject: Agenda",
		"",
		"Standup first.",
		"",
	}, "\n")

	r := NewReader(strings.NewReader(mboxData))

	var subjects []string
	var raws []string
	for {
		msg, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(err, "Next()")
		raws = append(raws, string(msg.Raw))
		for line := range strings.SplitSeq(string(msg.Raw), "\n") {
			if subject, ok := strings.CutPrefix(line, "Subject: "); ok {
				subjects = append(subjects, subject)
				break
			}
		}
	}

	require.Len(raws, 3)
	assert.Equal([]string{"Lunch", "Booking", "Agenda"}, subjects)
	assert.NotContains(raws[0], "Westbridge")
	assert.Contains(raws[1], "Westbridge departure")
	assert.Contains(raws[1], `From "quoted text" Mon Dec 21 09:30:00 2026`+"\n",
		"quoted prose without @domain stays in the body")
}

func TestReader_Offset_RespectsSeekPosition(t *testing.T) {
	require := require.New(t)
	mboxData := strings.Join([]string{
		"From a@example.com Mon Jan 1 00:00:00 2024",
		"Subject: One",
		"",
		"Body1",
		"",
		"From b@example.com Mon Jan 1 00:00:01 2024",
		"Subject: Two",
		"",
		"Body2",
		"",
	}, "\n")

	start := strings.Index(mboxData, "From b@example.com")
	require.GreaterOrEqual(start, 0, "missing second From line")

	sr := strings.NewReader(mboxData)
	_, err := sr.Seek(int64(start), io.SeekStart)
	require.NoError(err, "Seek()")

	r := NewReader(sr)
	require.Equal(int64(start), r.Offset())

	msg, err := r.Next()
	require.NoError(err, "Next()")
	require.True(strings.HasPrefix(msg.FromLine, "From b@example.com"), "unexpected FromLine: %q", msg.FromLine)
}

func TestValidate_FindsSeparator(t *testing.T) {
	data := "not mbox\nFrom a@b Sat Jan 1 00:00:00 2024\nSubject: x\n\nBody\n"
	require.NoError(t, Validate(strings.NewReader(data), 1024), "Validate()")
}

func TestValidate_FindsSeparator_WithRemoteFromSuffix(t *testing.T) {
	data := "not mbox\nFrom a@b Sat Jan 1 00:00:00 2024 remote from mail.example.com\nSubject: x\n\nBody\n"
	require.NoError(t, Validate(strings.NewReader(data), 1024), "Validate()")
}

func TestReaderAndValidate_LeadingUTF8BOM(t *testing.T) {
	bom := "\xef\xbb\xbf"
	single := bom + "From alice@example.com Mon Jan 1 00:00:00 2024\nFrom: alice@example.com\nSubject: First\n\nBody1\n"
	require.NoError(t, Validate(strings.NewReader(single), 1024))

	two := single + "\nFrom bob@example.com Mon Jan 1 00:00:01 2024\nFrom: bob@example.com\nSubject: Second\n\nBody2\n"
	require.NoError(t, Validate(strings.NewReader(two), 1024))

	r := NewReader(strings.NewReader(two))
	msg1, err := r.Next()
	require.NoError(t, err)
	assert.Equal(t, "From alice@example.com Mon Jan 1 00:00:00 2024", msg1.FromLine)
	assert.Contains(t, string(msg1.Raw), "Subject: First\n")
	assert.Equal(t, int64(strings.Index(two, "From bob@example.com")), r.NextFromOffset())

	msg2, err := r.Next()
	require.NoError(t, err)
	assert.Equal(t, "From bob@example.com Mon Jan 1 00:00:01 2024", msg2.FromLine)
	assert.Contains(t, string(msg2.Raw), "Subject: Second\n")

	_, err = r.Next()
	require.ErrorIs(t, err, io.EOF)
}
