package teams

import (
	"encoding/json"
	"html"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMapMessageSizeEstimateIsBodyBytes(t *testing.T) {
	gm := &ChatMessage{
		ID:                   "m9",
		CreatedDateTime:      time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		LastModifiedDateTime: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		Body:                 MessageBody{ContentType: "text", Content: "standup moved to 10"},
	}
	msg, body, _ := mapMessage(gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.Equal(t, int64(len(body)), msg.SizeEstimate)
	assert.Positive(t, msg.SizeEstimate)
}

func TestHTMLToText(t *testing.T) {
	got := htmlToText(`<p>Hello <at id="0">Bob</at> see <a href="x">link</a></p>`)
	assert.Contains(t, got, "Hello")
	assert.Contains(t, got, "Bob")
	assert.NotContains(t, got, "<p>")
}

func TestMapMessageBasics(t *testing.T) {
	assert := assert.New(t)
	gm := &ChatMessage{
		ID:                   "m1",
		CreatedDateTime:      time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		LastModifiedDateTime: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		Body:                 MessageBody{ContentType: "html", Content: "<p>hi there</p>"},
		Attachments:          []Attachment{{ContentType: "reference", ContentURL: "http://sp/f", Name: "f.docx"}},
	}
	msg, text, _ := mapMessage(gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.Equal("teams", msg.MessageType)
	assert.Equal("chat:chatA:m1", msg.SourceMessageID)
	assert.True(msg.SentAt.Valid)
	assert.True(msg.HasAttachments)
	assert.Equal(1, msg.AttachmentCount)
	assert.Equal("hi there", text)
	assert.Contains(msg.Snippet.String, "hi there")
}

func TestMapMessageIgnoresContentlessGraphAttachments(t *testing.T) {
	gm := &ChatMessage{
		ID:                   "card1",
		CreatedDateTime:      time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		LastModifiedDateTime: time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC),
		Body:                 MessageBody{ContentType: "text", Content: "card only"},
		Attachments:          []Attachment{{ContentType: "application/vnd.microsoft.card.adaptive", Name: "card"}},
	}

	msg, text, _ := mapMessage(gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.False(t, msg.HasAttachments)
	assert.Equal(t, 0, msg.AttachmentCount)
	assert.Equal(t, "card only", text)
}

func TestCallRecordingParsing(t *testing.T) {
	assert := assert.New(t)

	gm := &ChatMessage{
		EventDetail: json.RawMessage([]byte(`{"@odata.type":"#microsoft.graph.callRecordingEventMessageDetail","callRecordingUrl":"https://sp/rec.mp4","callRecordingDisplayName":"Dev guild"}`)),
	}
	url, name, ok := gm.callRecording()
	assert.True(ok)
	assert.Equal("https://sp/rec.mp4", url)
	assert.Equal("Dev guild", name)

	// Negative: a membersAdded-style event has no callRecordingUrl.
	gmNoRec := &ChatMessage{
		EventDetail: json.RawMessage([]byte(`{"@odata.type":"#microsoft.graph.membersAddedEventMessageDetail","members":["aad-bob"]}`)),
	}
	_, _, ok = gmNoRec.callRecording()
	assert.False(ok)

	// Negative: empty EventDetail.
	gmEmpty := &ChatMessage{}
	_, _, ok = gmEmpty.callRecording()
	assert.False(ok)
}

func TestMapMessageRecording(t *testing.T) {
	assert := assert.New(t)

	gm := &ChatMessage{
		ID:                   "sys1",
		CreatedDateTime:      time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		LastModifiedDateTime: time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC),
		Body:                 MessageBody{ContentType: "html", Content: "<systemEventMessage/>"},
		EventDetail:          json.RawMessage([]byte(`{"@odata.type":"#microsoft.graph.callRecordingEventMessageDetail","callRecordingUrl":"https://sp/rec.mp4","callRecordingDisplayName":"Dev guild"}`)),
	}
	msg, text, _ := mapMessage(gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.Contains(text, "📹 recording")
	assert.Contains(text, "https://sp/rec.mp4")
	assert.True(msg.HasAttachments)
	assert.Equal(1, msg.AttachmentCount)
	assert.Contains(msg.Snippet.String, "📹 recording")
	assert.Contains(msg.Snippet.String, "https://sp/rec.mp4")
}

func TestMapMessageHostedContentCountsInlineImages(t *testing.T) {
	assert := assert.New(t)

	gm := &ChatMessage{
		ID: "inline1",
		Body: MessageBody{
			ContentType: "html",
			Content: `<p><img src="https://graph.microsoft.com/v1.0/chats/c/messages/inline1/hostedContents/1/$value">` +
				`<img src="https://graph.microsoft.com/v1.0/chats/c/messages/inline1/hostedContents/2/$value"></p>`,
		},
	}

	msg, _, _ := mapMessage(gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.True(msg.HasAttachments)
	assert.Equal(2, msg.AttachmentCount)
}

func TestTeamsSourceMessageIDNamespacesConversations(t *testing.T) {
	assert.Equal(t, "chat:chatA:m1", chatSourceMessageID("chatA", "m1"))
	assert.Equal(t, "chat:chatB:m1", chatSourceMessageID("chatB", "m1"))
	assert.Equal(t, "channel:team1:chanA:m1", channelSourceMessageID("team1", "chanA", "m1"))
}

// TestChatMessageRawPreservesUnknownFields verifies that decoding a ChatMessage
// retains the full original JSON (including fields we do not model, e.g. webUrl),
// so the archived raw blob is truly lossless.
func TestChatMessageRawPreservesUnknownFields(t *testing.T) {
	assert := assert.New(t)
	src := `{"id":"m1","webUrl":"https://teams/msg/m1","summary":"s","body":{"contentType":"text","content":"hi"}}`
	var gm ChatMessage
	require.NoError(t, json.Unmarshal([]byte(src), &gm))
	assert.Equal("m1", gm.ID)
	assert.Equal("hi", gm.Body.Content)
	assert.Contains(string(gm.Raw), "webUrl")
	assert.Contains(string(gm.Raw), "https://teams/msg/m1")
}

func TestConversationType(t *testing.T) {
	assert.Equal(t, "direct_chat", conversationType("oneOnOne"))
	assert.Equal(t, "group_chat", conversationType("group"))
	assert.Equal(t, "group_chat", conversationType("meeting"))
}

// northgateCard is a synthetic Adaptive Card whose visible text sits in a
// top-level TextBlock, a Container, and a ColumnSet, next to a hidden block.
const northgateCard = `{"type":"AdaptiveCard","version":"1.4","body":[` +
	`{"type":"TextBlock","text":"Northgate pickup cancelled"},` +
	`{"type":"TextBlock","text":"draft wording","isVisible":false},` +
	`{"type":"Container","items":[{"type":"TextBlock","text":"Driver notified"}]},` +
	`{"type":"ColumnSet","columns":[{"type":"Column","items":[{"type":"TextBlock","text":"Gate 4"}]}]}]}`

func TestMapMessageIncludesAdaptiveCardText(t *testing.T) {
	var gm ChatMessage
	require.NoError(t, json.Unmarshal([]byte(`{"id":"card1",
		"createdDateTime":"2025-01-02T03:04:05Z","lastModifiedDateTime":"2025-01-02T03:04:05Z",
		"body":{"contentType":"html","content":"<attachment id=\"a1\"></attachment>"},
		"attachments":[{"id":"a1","contentType":"application/vnd.microsoft.card.adaptive","content":`+
		jsonString(t, northgateCard)+`}]}`), &gm))

	msg, text, _ := mapMessage(&gm, 10, 20, chatSourceMessageID("chatA", gm.ID))
	assert.Equal(t, "Northgate pickup cancelled\nDriver notified\nGate 4", text)
	assert.Equal(t, text, msg.Snippet.String)
	assert.False(t, msg.HasAttachments, "an embedded card is message text, not a file")
}

func TestTeamsEmoji(t *testing.T) {
	for _, tc := range []struct{ input, plain, markup string }{
		{`<p>Release <emoji alt="🎉"></emoji></p>`, "Release 🎉", "<p>Release 🎉</p>"},
		{`<emoji alt="👍"/>`, "👍", "👍"},
		{`<EMOJI ALT="👍"></EMOJI>`, "👍", "👍"},
		{`<emoji alt="&lt;b&gt;"></emoji>`, "<b>", "&lt;b&gt;"},
	} {
		gm := &ChatMessage{Body: MessageBody{ContentType: "html", Content: tc.input}}
		_, text, markup := mapMessage(gm, 1, 2, "id")
		assert.Equal(t, tc.plain, text)
		assert.Equal(t, tc.markup, markup.String)
	}
}

func TestTeamsCardText(t *testing.T) {
	for _, tc := range []struct{ kind, payload, want string }{
		{"card.adaptive", `{"body":[{"type":"FactSet","facts":[{"title":"Status","value":"Blocked"}]},{"type":"RichTextBlock","inlines":["Ask ",{"type":"TextRun","text":"Priya & Jo"}]},{"type":"Table","rows":[{"cells":[{"items":[{"type":"TextBlock","text":"Friday"}]}]}]}]}`, "Status: Blocked\nAsk Priya & Jo\nFriday"},
		{"card.adaptive", `{"body":[{"type":"TextBlock","text":"<b>literal</b>"},{"type":"Other","title":{}},{"type":"FactSet","facts":[{"value":3},{"title":"Owner","value":"Jo"}]}]}`, "<b>literal</b>\nOwner: Jo"},
		{"card.adaptive", `{"body":[{"type":"RichTextBlock","inlines":[{"type":"TextRun","title":{},"isVisible":"yes","text":"Keep"}]}]}`, "Keep"},
		{"card.thumbnail", `{"title":"<b>Build</b>","text":"<b>A &amp; B</b>"}`, "<b>Build</b>\nA & B"},
		{"card.hero", `{"text":"<b>one</b>\ntwo"}`, "one\ntwo"},
		{"card.hero", `{"text":"<i>Done</i>"}`, "Done"},
		{"card.hero", `{"text":"CPU < 5% and memory > 90%"}`, "CPU < 5% and memory > 90%"},
		{"teams.card.o365connector", `{"text":"<b>Update</b>","sections":[{"activityText":"<i>Ready</i>","text":"A &amp; B"}]}`, "Update\nReady\nA & B"},
		{"teams.card.o365connector", `{"text":"See <https://example.org/IncidentGuide?a=1&copy=2>","sections":[{"activityText":"<b>Page</b> <mailto:oncall@example.org>","text":"Contact <oncall@example.org> or <a href=\"https://example.org\">the <i>guide</i></a>"}]}`, "See https://example.org/IncidentGuide?a=1&copy=2\nPage mailto:oncall@example.org\nContact oncall@example.org or the guide (https://example.org)"},
		{"card.thumbnail", `{"title":"Build failed","text":"Nightly broke"}`, "Build failed\nNightly broke"},
		{"card.hero", `{"title":"Deploy","subtitle":"Release","text":"Done"}`, "Deploy\nRelease\nDone"},
		{"teams.card.o365connector", `{"title":"Issue","text":"Updated","sections":[{"activityTitle":"Review","text":"Ready","facts":[{"name":"Owner","value":"Sam"}]}]}`, "Issue\nUpdated\nReview\nReady\nOwner: Sam"},
	} {
		gm := &ChatMessage{Body: MessageBody{ContentType: "html", Content: "<p>Update</p>"}, Attachments: []Attachment{{ContentType: "application/vnd.microsoft." + tc.kind, Content: []byte(tc.payload)}}}
		_, text, markup := mapMessage(gm, 1, 2, "id")
		assert.Equal(t, "Update\n"+tc.want, text)
		assert.Equal(t, "<p>Update</p><p>"+strings.ReplaceAll(html.EscapeString(tc.want), "\n", "<br>")+"</p>", markup.String)
	}
}

func TestInvalidCardJSON(t *testing.T) {
	assert.Empty(t, attachmentText(Attachment{ContentType: "application/vnd.microsoft.card.hero", Content: []byte(`{"title":"Partial",`)}))
}

func TestMapMessageMediaForwardWithCard(t *testing.T) {
	var gm ChatMessage
	require.NoError(t, json.Unmarshal([]byte(`{
		"body":{"contentType":"html","content":"<p>See below</p>"},
		"attachments":[
			{"contentType":"forwardedMessageReference","content":`+jsonString(t, `{"originalMessageContent":"<img src='photo.png'>"}`)+`},
			{"contentType":"application/vnd.microsoft.card.adaptive","content":{"body":[{"type":"TextBlock","text":"Photo details"}]}}
		]}`), &gm))
	_, text, markup := mapMessage(&gm, 10, 20, "photo")
	assert.Equal(t, "See below\nPhoto details\n---------- Forwarded message ----------", text)
	assert.Equal(t, "<p>See below</p><p>Photo details</p><p>---------- Forwarded message ----------</p>", markup.String)

	var commented ChatMessage
	require.NoError(t, json.Unmarshal([]byte(`{
		"body":{"contentType":"html","content":"<p>See below</p><attachment id=\"f2\"></attachment>"},
		"attachments":[{"id":"f2","contentType":"forwardedMessageReference","content":`+jsonString(t, `{"originalMessageContent":"<p>Itinerary &amp; &lt;map&gt; <emoji alt='👍'></emoji></p>"}`)+`}]
	}`), &commented))
	msg, text, markup := mapMessage(&commented, 10, 20, "commented")
	assert.Equal(t, text, msg.Snippet.String)
	assert.Equal(t, "See below\n---------- Forwarded message ----------\nItinerary & <map> 👍", text)
	assert.Equal(t, `<p>See below</p><attachment id="f2"></attachment><p>---------- Forwarded message ----------<br>Itinerary &amp; &lt;map&gt; 👍</p>`, markup.String)
}
