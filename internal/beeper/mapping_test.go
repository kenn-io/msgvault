package beeper

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

func TestMapMessageSizeEstimate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		msg  wire.Message
		add  int64
	}{
		{"text uses UTF-8 body bytes", wire.Message{ID: "1", Type: "TEXT", Text: "привет"}, 0},
		{"video includes declared size", wire.Message{ID: "2", Type: "VIDEO", Text: "watch this", Attachments: []wire.Attachment{{FileName: "clip.mp4", FileSize: 6_600_000}}}, 6_600_000},
		{"missing and negative sizes ignored", wire.Message{ID: "3", Type: "FILE", Attachments: []wire.Attachment{{FileName: "a.bin"}, {FileName: "b.bin", FileSize: -5}}}, 0},
		{"NaN and oversized sizes ignored", wire.Message{ID: "4", Type: "FILE", Attachments: []wire.Attachment{{FileName: "a.bin", FileSize: math.NaN()}, {FileName: "b.bin", FileSize: math.MaxFloat64}}}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.msg.Timestamp = time.Date(2026, 8, 11, 15, 46, 5, 0, time.UTC)
			msg, body := mapMessage(&tt.msg, 1, 1)
			require.NotEmpty(t, body)
			assert.Equal(t, int64(len(body))+tt.add, msg.SizeEstimate)
		})
	}
}

func TestBodyText(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		msg  wire.Message
		want string
	}{
		{"preserve match text", wire.Message{Type: "TEXT", Text: "one\u200b\u200ftwo\r\n\x1b[31mthree"}, "one\u200b\u200ftwo\nthree"},
		{"plain text", wire.Message{Type: "TEXT", Text: "hello"}, "hello"},
		{"image placeholder", wire.Message{Type: typeImage}, "[image]"},
		{"video placeholder", wire.Message{Type: "VIDEO"}, "[video]"},
		{"voice placeholder", wire.Message{Type: "VOICE"}, "[voice message]"},
		{"sticker placeholder", wire.Message{Type: "STICKER"}, "[sticker]"},
		{"location placeholder", wire.Message{Type: "LOCATION"}, "[location]"},
		{"location with text keeps text", wire.Message{Type: "LOCATION", Text: "123 Main St"}, "123 Main St"},
		{"file with name", wire.Message{Type: "FILE", Attachments: []wire.Attachment{{FileName: "report.pdf"}}}, "[file: report.pdf]"},
		{"file without name", wire.Message{Type: "FILE"}, "[file]"},
		{"media with caption keeps caption", wire.Message{Type: typeImage, Text: "look at this"}, "look at this"},
		{
			"voice transcription appended",
			wire.Message{Type: "VOICE", Attachments: []wire.Attachment{{IsVoiceNote: true, Transcription: &wire.Transcription{Transcription: "call me back"}}}},
			"[voice message]\n🎤 transcript: call me back",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, bodyText(&tt.msg))
		})
	}
}

func TestMessageHTML(t *testing.T) {
	t.Parallel()
	attachments := []wire.Attachment{{Transcription: &wire.Transcription{Transcription: "<b>quoted</b> & plain\nsecond line"}}}
	for _, tc := range []struct {
		name, text, want string
	}{
		{"reply and transcript", `<mx-reply><a href="https://loom.com/share/parent">Parent</a></mx-reply><a href="https://loom.com/share/abc">Watch recording</a>`, `<a href="https://loom.com/share/abc">Watch recording</a><br>🎤 transcript: &lt;b&gt;quoted&lt;/b&gt; &amp; plain<br>second line`},
		{"plain text", "source words", ""},
		{"typed tag", "put it inside a <div>", ""},
		{"paragraph without an end tag", `<p>Check <a href="https://example.org">this link</a>`, `<p>Check <a href="https://example.org">this link</a><br>🎤 transcript: &lt;b&gt;quoted&lt;/b&gt; &amp; plain<br>second line`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MessageHTML(&wire.Message{Text: tc.text, Attachments: attachments}))
		})
	}
}

// TestBodyTextHTML covers the Beeper API serving HTML in the `text` field for
// some messages and plain text for others, with no field distinguishing them.
// The inputs are shapes observed from a live account across bridges.
func TestBodyTextHTML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
		want string
	}{
		{
			"typed lines", "<b>one</b>\ntwo", "one\ntwo",
		},
		{
			"matrix formatted message with mention link",
			`<p><a href="https://matrix.to/#/@bob:beeper.com" rel="noopener noreferrer" target="_blank">@bob</a>, good to know.</p>`,
			"@bob (https://matrix.to/#/@bob:beeper.com), good to know.",
		},
		{
			"matrix reply fallback is excluded",
			`<mx-reply><blockquote><a href="https://matrix.to/#/!room:example.com/$parent">In reply to</a> <a href="https://matrix.to/#/@alice:example.com">Alice</a><br>quoted parent text</blockquote></mx-reply><p>fresh reply</p>`,
			"fresh reply",
		},
		{
			"whatsapp line breaks",
			"Thanks :) <br><br>Either way we will be around.",
			"Thanks :)\n\nEither way we will be around.",
		},
		{
			"entity-only text is unescaped without tag stripping",
			"meet at 2:15&amp;k?",
			"meet at 2:15&k?",
		},
		{
			"numeric control entities cannot inject terminal escapes",
			"first line\nsecond line&#27;]52;c;evil&#7;safe&#155;tail",
			"first line\nsecond linesafe›tail",
		},
		{
			"telegram custom emoji image is dropped",
			`written in go too <img data-mx-emoticon="" src="mxc://local.beeper.com/abc">`,
			"written in go too",
		},
		{
			"instagram share collapses to the bare url",
			`<a href="https://www.instagram.com/p/ABC123/" rel="noopener noreferrer" target="_blank">https://www.instagram.com/p/ABC123/</a>`,
			"https://www.instagram.com/p/ABC123/",
		},
		// Plain messages must survive untouched: angle brackets and bare
		// ampersands are ordinary prose, not markup.
		{"bare ampersand is left alone", "Settings, Help & About", "Settings, Help & About"},
		{"comparison is not a tag", "confirmed a < b for all inputs", "confirmed a < b for all inputs"},
		{"emoticon is not a tag", "nice work <3", "nice work <3"},
		{
			"formatting, escaped tags, and entities",
			`<p>use <strong>bold</strong> &amp; <code>&lt;div&gt;</code></p>`,
			"use bold & <div>",
		},
		{
			"repeated and nested elements",
			`<div><div>one</div><div>two</div></div>`,
			"one\ntwo",
		},
		{
			"elements closed in the wrong order",
			"<b><i>one</b></i> two",
			"one two",
		},
		{
			"table sections",
			"<table><thead><tr><th>day</th></tr></thead><tbody><tr><td>Monday</td></tr></tbody></table>",
			"day\nMonday",
		},
		{
			"rules and self-closed line breaks",
			"<P>one<br/>two</P><hr><p>three</p>",
			"one\ntwo\n\nthree",
		},
		{"word break", "<p>super<wbr>market</p>", "supermarket"},
		{
			"angle bracket inside an attribute",
			`<a href="https://example.com/" title="a > b <i>">link</a>`,
			"link (https://example.com/)",
		},
		// HTML lets a writer leave out the end tags below.
		{
			"paragraph without an end tag around a link",
			`<p>Check <a href="https://example.org">this link</a>`,
			"Check this link (https://example.org)",
		},
		{"paragraphs without end tags", "<p>one<p>two", "one\n\ntwo"},
		{"paragraph without an end tag after text", "one<p>two <b>three</b>", "one\n\ntwo three"},
		{"paragraph without an end tag on its own line", "<b>one</b>\n<p>\ntwo", "one\n\ntwo"},
		{"spaced paragraph without an end tag", "<p>one <p> two", "one\n\ntwo"},
		{"spaced paragraph after an attribute", `<p dir="auto"> one <p> two`, "one\n\ntwo"},
		{"several spaced paragraphs without end tags", "<p>one <p> two <p>\nthree", "one\n\ntwo\n\nthree"},
		{"paragraph ended by its parent", "<div><p>one</div>two", "one\n\ntwo"},
		{"paragraph with an attribute and no end tag", `<p dir="auto">one`, "one"},
		{"list items without end tags", "<ul><li>one<li>two</ul>", "one\ntwo"},
		{"spaced list items without end tags", "<ol> <li> one <li> two </ol>", "one\ntwo"},
		{"nested list items without end tags", "<ul><li>one<ul><li>two</ul><li>three</li></ul>", "one\ntwo\nthree"},
		{
			"definitions without end tags",
			`<dl><dt>one<dd><a href="https://example.org">two</a></dl>`,
			"one\ntwo (https://example.org)",
		},
		{
			"table cells without end tags",
			"<table><thead><tr><th>day<th>time<tbody><tr><td>Monday<td>noon</table>",
			"day\ttime\nMonday\tnoon",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, bodyText(&wire.Message{Type: "TEXT", Text: tt.text}))
		})
	}
}

// TestBodyTextKeepsTypedTags covers people writing about tags or comparing
// values. Each text must come back exactly as it was typed.
func TestBodyTextKeepsTypedTags(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		text string
	}{
		{"opening tags", "put it inside a <div> and a <span>, not a <p> tag"},
		{"comparison", "if a <b and c> d then"},
		{"closing tag", "you forgot the </div> here"},
		{"closing tag before opening tag", "swap </b> and <b> around"},
		{"more opening than closing tags", "<div><div>one</div>"},
		{"self-closing tag", "render <div/> instead"},
		{"tag with attributes", `add <a href="https://example.com"> before it`},
		{"image without a source", "put the <img> first"},
		{"unfinished tag", `the quote in <a href="x> breaks the <br> after it`},
		{"typed tag next to a pair", "<b>bold</b> works, <div> does not"},
		{"typed tag next to a line break tag", "put a <br> after the <div>"},
		{"address next to a pair", "<b>Bob</b> <bob@example.com> wrote"},
		{"entity next to a typed tag", "use &nbsp; in the <div>"},
		{"several lines", "one <div>\ntwo  <span>"},
		{"paragraph tag alone", "<p> starts a paragraph"},
		{"paragraph tag next to a pair", "<b>bold</b> works, <p> does not"},
		{"paragraph tag at the end of a sentence", "put <b>this</b> in a <p>"},
		{"paragraph tag at the end of a line", "put <b>this</b> in a <p>\nthanks"},
		{"quoted paragraph tag", "put <b>this</b> in a `<p>`, please"},
		{"two paragraph tags", "is <p> the same as <p>?"},
		{"two paragraph tags at the start", "<p> is the same as <p> here"},
		{"paragraph tag after a closed paragraph", "<p>one <p> two</p> but not a <p> tag"},
		{"paragraph tag before a comma", "<p>one needs an end tag, not another <p>, right"},
		{"paragraph tag in parentheses", "<p>one needs an end tag (<p> does not count)"},
		{"comparison that reads as a paragraph tag", "if a<p and c>d then <b>stop</b>"},
		{"list item tag outside a list", "wrap <b>this</b> in <li>one"},
		{"list tags in a sentence", "write <ul>, then <li> for each item, then </ul>"},
		{"table cell tag outside a table", "<b>this</b> goes in a<td>cell"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.text, bodyText(&wire.Message{Type: "TEXT", Text: tt.text}))
		})
	}
}

func TestMapMessageDropsMatrixReplyFallbackFromSnippet(t *testing.T) {
	t.Parallel()
	formatted := `<mx-reply><blockquote>quoted parent text</blockquote></mx-reply><p>fresh reply</p>`
	msg, body := mapMessage(&wire.Message{ID: "reply", Type: "TEXT", Text: formatted}, 1, 1)
	assert.Equal(t, "fresh reply", body)
	assert.Equal(t, "fresh reply", msg.Snippet.String)
}

// TestSharedLink covers telling a forwarded link preview apart from media the
// sender composed: the share's whole body is the URL it previews.
func TestSharedLink(t *testing.T) {
	t.Parallel()
	att := []wire.Attachment{{FileName: "image.jpg"}}
	tests := []struct {
		name string
		msg  wire.Message
		want string
	}{
		{
			"instagram reel share",
			wire.Message{Type: typeImage, Text: `<a href="https://www.instagram.com/p/ABC/">https://www.instagram.com/p/ABC/</a>`, Attachments: att},
			"https://www.instagram.com/p/ABC/",
		},
		{
			"plain url share",
			wire.Message{Type: typeImage, Text: "https://github.com/example/repo", Attachments: att},
			"https://github.com/example/repo",
		},
		{
			"share in a paragraph without an end tag",
			wire.Message{Type: typeImage, Text: `<p><a href="https://www.instagram.com/p/ABC/">https://www.instagram.com/p/ABC/</a>`, Attachments: att},
			"https://www.instagram.com/p/ABC/",
		},
		{
			"bare url in a paragraph without an end tag",
			wire.Message{Type: typeImage, Text: "<p>https://example.org/post", Attachments: att},
			"https://example.org/post",
		},
		{
			"bare url before a paragraph without an end tag",
			wire.Message{Type: typeImage, Text: "https://example.org/post<p>", Attachments: att},
			"https://example.org/post",
		},
		{
			"commentary in a paragraph without an end tag",
			wire.Message{Type: typeImage, Text: "<p>look at this https://example.org/post", Attachments: att},
			"",
		},
		{
			"url in a sentence about a tag",
			wire.Message{Type: typeImage, Text: "put https://example.org/post inside a <p> tag", Attachments: att},
			"",
		},
		{"photo with no text is not a share", wire.Message{Type: typeImage, Attachments: att}, ""},
		{
			"url with commentary is the sender's own message",
			wire.Message{Type: typeImage, Text: "look at this https://www.instagram.com/p/ABC/", Attachments: att},
			"",
		},
		{"link without media is not a share", wire.Message{Type: "TEXT", Text: "https://example.com"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sharedLink(&tt.msg))
		})
	}
}

func TestShareMetadata(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	att := []wire.Attachment{{FileName: "image.jpg"}}
	assert.Empty(attachmentMetadataJSON(&wire.Message{Type: typeImage, Attachments: att}, &att[0]))
	assert.JSONEq(
		`{"shared_url":"https://www.instagram.com/p/ABC/"}`,
		attachmentMetadataJSON(&wire.Message{Type: typeImage, Text: "https://www.instagram.com/p/ABC/", Attachments: att}, &att[0]),
	)
	// A URL carrying a quote must not be able to break out of the JSON value.
	meta := attachmentMetadataJSON(&wire.Message{Type: typeImage, Text: `https://x.example/"+evil`, Attachments: att}, &att[0])
	assert.NotEmpty(meta)
	assert.JSONEq(`{"shared_url":"https://x.example/\"+evil"}`, meta)
}

func TestMapMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ts := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	m := wire.Message{
		ID:        "12345",
		Timestamp: ts,
		Type:      "TEXT",
		Text:      "hello world",
		IsSender:  true,
		Attachments: []wire.Attachment{
			{FileName: "a.png"}, {FileName: "b.png"},
		},
	}
	msg, text := mapMessage(&m, 7, 3)
	assert.Equal(int64(7), msg.ConversationID)
	assert.Equal(int64(3), msg.SourceID)
	assert.Equal("12345", msg.SourceMessageID)
	assert.Equal("beeper", msg.MessageType)
	assert.True(msg.IsFromMe)
	require.True(msg.SentAt.Valid)
	assert.True(msg.SentAt.Time.Equal(ts))
	require.True(msg.ReceivedAt.Valid)
	assert.True(msg.HasAttachments)
	assert.Equal(2, msg.AttachmentCount)
	assert.Equal("hello world", text)
	assert.Equal("hello world", msg.Snippet.String)
	assert.False(msg.Subject.Valid, "chat messages have no subject")
}

func TestMapMessageSnippetTruncation(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 150)
	msg, _ := mapMessage(&wire.Message{ID: "1", Timestamp: time.Now(), Text: long}, 1, 1)
	assert.Len(t, []rune(msg.Snippet.String), 100)
}

func TestConversationType(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	assert.Equal("direct_chat", conversationType("single"))
	assert.Equal("group_chat", conversationType("group"))
	assert.Equal("channel", conversationType("room"))
	assert.Equal("channel", conversationType("space"))
	assert.Equal("channel", conversationType("channel"))
	assert.Equal("group_chat", conversationType("anything-else"))
}

func TestQuotedLinkPreview(t *testing.T) {
	m := &wire.Message{Text: "<b>shared</b>", Links: []wire.LinkPreview{{Title: "Riverside\n cabin?", Summary: "<script>\nhello"}}}
	_, body := mapMessage(m, 1, 1)
	assert.Equal(t, "shared\n> Link preview: Riverside cabin?\n> <script> hello", body)
	assert.Equal(t, "shared", strings.TrimSpace(preprocess.StripReplyQuotes(body)))
	assert.Contains(t, MessageHTML(m), "<blockquote>Link preview: Riverside cabin?<br>&lt;script&gt; hello</blockquote>")
}
