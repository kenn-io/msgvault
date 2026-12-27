package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/messagebody"
)

func TestReadableMessageBody(t *testing.T) {
	for _, tc := range messagebody.ReadableCases {
		t.Run(tc.Name, func(t *testing.T) { assert.Equal(t, tc.Want, readableMessageBody("email", tc.Body)) })
	}
}

func TestMessageBodyOnlyOutput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	savedBodyOnly, savedStrip := showMessageBodyOnly, showMessageStripQuoted
	t.Cleanup(func() { showMessageBodyOnly = savedBodyOnly; showMessageStripQuoted = savedStrip })
	showMessageBodyOnly, showMessageStripQuoted = true, true
	done := captureStdout(t)
	err := outputMessageText(os.Stdout, &query.MessageDetail{Subject: "hidden header", BodyText: "Current reply\n> old text"})
	got := done()
	require.NoError(err)
	assert.Equal("Current reply\n", got)
}

func TestShowMessageStripQuotedKeepsChatText(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	savedBodyOnly, savedStrip := showMessageBodyOnly, showMessageStripQuoted
	t.Cleanup(func() { showMessageBodyOnly, showMessageStripQuoted = savedBodyOnly, savedStrip })
	showMessageBodyOnly, showMessageStripQuoted = true, true
	const body = "> 50 guests means we need the big hall"
	msg := &query.MessageDetail{MessageType: "whatsapp", BodyText: body}

	var text, encoded bytes.Buffer
	require.NoError(outputMessageText(&text, msg))
	assert.Equal(body+"\n", text.String())
	require.NoError(outputMessageJSON(&encoded, msg))
	var fields map[string]any
	require.NoError(json.Unmarshal(encoded.Bytes(), &fields))
	assert.Equal(body, fields["body_text"])
}

func TestMessageInlineAttachmentMarkers(t *testing.T) {
	const marked = "one\uFFFC two\uFFFC"
	const visible = "one[attachment] two[attachment]"
	files := []query.AttachmentInfo{{ID: 1}, {ID: 2}}
	for _, tc := range []struct {
		name, kind, body, snippet string
		attachments               []query.AttachmentInfo
		want                      string
	}{
		{"inline files", "imessage", marked, "", files, visible},
		{"RCS files", "rcs", marked, "", files, visible},
		{"snippet fallback", "imessage", "", marked, files, visible},
		{"no attachment evidence", "imessage", marked, "", nil, marked},
		{"other provider", "signal", marked, "", files, marked},
		{"plain text", "imessage", "caption", "", files, "caption"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			savedBodyOnly, savedStrip := showMessageBodyOnly, showMessageStripQuoted
			t.Cleanup(func() { showMessageBodyOnly, showMessageStripQuoted = savedBodyOnly, savedStrip })
			showMessageBodyOnly, showMessageStripQuoted = true, false
			msg := &query.MessageDetail{
				MessageType: tc.kind, BodyText: tc.body, Snippet: tc.snippet, Attachments: tc.attachments,
			}
			var buf bytes.Buffer
			require.NoError(t, outputMessageText(&buf, msg))
			assert.Equal(t, tc.want+"\n", buf.String())

			buf.Reset()
			require.NoError(t, outputMessageJSON(&buf, msg))
			var fields map[string]any
			require.NoError(t, json.Unmarshal(buf.Bytes(), &fields))
			assert.Equal(t, tc.body, fields["body_text"])
			assert.Equal(t, tc.snippet, fields["snippet"])
		})
	}
}

func TestMessageJSONStripQuotedPreview(t *testing.T) {
	for _, tc := range []struct{ name, body, snippet, want string }{
		{"quoted body", "> old text", "stale preview", "stale preview"},
		{"bodyless preview", "", "Current preview\n> old text", "Current preview\n> old text"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			saved := showMessageStripQuoted
			t.Cleanup(func() { showMessageStripQuoted = saved })
			showMessageStripQuoted = true
			message := &query.MessageDetail{BodyText: tc.body, Snippet: tc.snippet}
			done := captureStdout(t)
			err := outputMessageJSON(os.Stdout, message)
			output := done()
			require.NoError(err)
			var fields map[string]any
			require.NoError(json.Unmarshal([]byte(output), &fields))
			assert.Equal(tc.want, fields["snippet"])
			assert.Empty(fields["body_text"])
			assert.Equal(tc.snippet, message.Snippet, "display cleanup does not mutate the archive")
		})
	}
}

func TestMessageTextStripQuotedDoesNotRestorePreview(t *testing.T) {
	for _, bodyOnly := range []bool{false, true} {
		t.Run(strconv.FormatBool(bodyOnly), func(t *testing.T) {
			savedBodyOnly, savedStrip := showMessageBodyOnly, showMessageStripQuoted
			t.Cleanup(func() { showMessageBodyOnly = savedBodyOnly; showMessageStripQuoted = savedStrip })
			showMessageBodyOnly, showMessageStripQuoted = bodyOnly, true
			done := captureStdout(t)
			err := outputMessageText(os.Stdout, &query.MessageDetail{BodyText: "> old text", Snippet: "stale preview"})
			output := done()
			require.NoError(t, err)
			assert.NotContains(t, output, "old text")
			assert.NotContains(t, output, "stale preview")
		})
	}
}

func TestMessagePhotoOnlyBody(t *testing.T) {
	for _, msg := range []query.MessageDetail{
		{MessageType: "imessage", HasAttachments: true},
		{MessageType: "sms", HasAttachments: true},
		{MessageType: "rcs", HasAttachments: true},
		{MessageType: "imessage", Attachments: []query.AttachmentInfo{{ID: 1}}},
	} {
		body, present := messageTextBody(&msg, true)
		assert.Equal(t, "[attachment]", body)
		assert.True(t, present)
	}
}
