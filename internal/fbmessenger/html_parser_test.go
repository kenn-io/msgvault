package fbmessenger

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseHTMLThread_Simple(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	root := "testdata/html_simple"
	th, err := ParseHTMLThread(root, threadDir(t, root, "alice_ABC123"))
	require.NoError(err, "parse")
	assert.Len(th.Participants, 2)
	assert.Equal("direct_chat", th.ConvType)
	require.Len(th.Messages, 3)
	// HTML exports do not expose reaction metadata, so the HTML parser
	// must not fabricate a "[reacted: ...]" suffix. Reaction coverage
	// lives in the JSON parser tests + TestImportDYI_ReactionsDualPath.
	wantBodies := []string{
		"Hello",
		"café time?",
		"See you soon",
	}
	for i, w := range wantBodies {
		assert.Equal(w, th.Messages[i].Body, "messages[%d].Body", i)
	}
	assert.Equal("Alice Example", th.Title)
}

func TestParseHTMLThread_WithMedia(t *testing.T) {
	require := require.New(t)
	root := "testdata/html_with_media"
	th, err := ParseHTMLThread(root, threadDir(t, root, "bob_XYZ789"))
	require.NoError(err, "parse")
	require.Len(th.Messages, 1, "messages: %+v", th.Messages)
	m := th.Messages[0]
	require.Len(m.Attachments, 1)
	_, err = os.Stat(m.Attachments[0].AbsPath)
	assert.NoError(t, err, "attachment should exist on disk")
}

func TestParseHTMLThread_TimestampLayouts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	want := time.Date(2019, 10, 19, 14, 37, 0, 0, time.UTC)
	for _, name := range []string{"layout1.html", "layout2.html", "layout3.html"} {
		data, err := os.ReadFile(filepath.Join("testdata/html_timestamps", name))
		require.NoError(err)
		// Use parseHTMLLines indirectly through the main parse path by
		// writing into a temp thread dir and calling ParseHTMLThread.
		tmp := t.TempDir()
		threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "ts_TEST")
		require.NoError(os.MkdirAll(threadPath, 0755))
		require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.html"), data, 0644))
		th, err := ParseHTMLThread(tmp, threadPath)
		require.NoError(err, "%s: parse", name)
		require.Len(th.Messages, 1, "%s", name)
		assert.True(th.Messages[0].SentAt.Equal(want), "%s: SentAt=%v want %v", name, th.Messages[0].SentAt, want)
		assert.Equal(time.UTC, th.Messages[0].SentAt.Location(), "%s", name)
	}
}

func TestParseHTMLThread_MediaPaths(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	rel := "your_activity_across_facebook/messages/inbox/zoe_1"
	chat := filepath.Join(root, filepath.FromSlash(rel))
	require.NoError(os.MkdirAll(filepath.Join(chat, "photos"), 0755))
	photo := filepath.Join(chat, "photos", "1.jpg")
	require.NoError(os.WriteFile(photo, []byte("jpeg"), 0644))
	for _, src := range []string{
		"photos/1.jpg",
		rel + "/photos/1.jpg",
		"messages/inbox/zoe_1/photos/1.jpg",
	} {
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(
			`<div>Participants: Zoe, Test User</div><div>Zoe</div>`+
				`<div><img src="`+src+`"/></div><div>Sep 13, 2020, 12:26 PM</div>`), 0644))
		th, err := ParseHTMLThread(root, chat)
		require.NoError(err, src)
		require.Len(th.Messages, 1, src)
		require.Len(th.Messages[0].Attachments, 1, src)
		assert.Equal(t, photo, th.Messages[0].Attachments[0].AbsPath, src)
	}
}

func TestParseHTMLThread_MediaElements(t *testing.T) {
	for _, tc := range []struct {
		name, markup, body string
		want               []string // kind and URI
		mime               string   // of the first file
	}{
		{"video", `<video src="videos/v.mp4"></video>`, "[video]", []string{"video videos/v.mp4"}, "video/mp4"},
		{"video source", `<video><source src="videos/v.mp4"><source src="videos/v.webm"></video>`,
			"[video]", []string{"video videos/v.mp4"}, ""},
		{"audio", `<audio src="audio/a.mp4"></audio>`, "[audio]", []string{"audio audio/a.mp4"}, "audio/mp4"},
		{"file link", `<a href="files/Invoice_5.pdf">Invoice_5.pdf</a>`,
			"Invoice_5.pdf", []string{"file files/Invoice_5.pdf"}, ""},
		{"video link", `<a href="videos/v.mp4"></a>`, "[video]", []string{"video videos/v.mp4"}, ""},
		{"linked photo", `<a href="photos/1.jpg"><img src="photos/1.jpg"></a>`,
			"[photo]", []string{"photo photos/1.jpg"}, ""},
		{"typed links", `<a href="https://example.com/a.pdf">https://example.com/a.pdf</a>` +
			`<a href="mailto:zoe@example.com"></a><a href="//example.com/a.pdf"></a><a href="#top">top</a>`,
			"https://example.com/a.pdftop", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			root := t.TempDir()
			chat := filepath.Join(root, "messages", "inbox", "zoe_1")
			require.NoError(os.MkdirAll(chat, 0755))
			require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(
				`<div>Participants: Zoe, Test User</div><div>Zoe</div>`+
					`<div>`+tc.markup+`</div><div>Sep 13, 2020, 12:26 PM</div>`), 0644))
			th, err := ParseHTMLThread(root, chat)
			require.NoError(err)
			require.Len(th.Messages, 1)
			assert.Equal(t, tc.body, th.Messages[0].Body)
			var got []string
			for _, att := range th.Messages[0].Attachments {
				got = append(got, att.Kind+" "+att.URI)
			}
			assert.Equal(t, tc.want, got)
			if tc.mime != "" {
				assert.Equal(t, tc.mime, th.Messages[0].Attachments[0].MimeType)
			}
		})
	}
}

// TestParseHTMLThread_ImagePositioning verifies that images are attached to
// the message block where they appear in the DOM, not to the first empty or
// attachment-less message.
func TestParseHTMLThread_ImagePositioning(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	root := "testdata/html_multi_media"
	th, err := ParseHTMLThread(root, threadDir(t, root, "carol_IMG456"))
	require.NoError(err, "parse")
	require.Len(th.Messages, 3)
	// Message 0: "Hello Carol" — no image, no attachments.
	assert.Empty(th.Messages[0].Attachments, "messages[0].Attachments (image should NOT land here)")
	// Message 1: "Check out this photo" — the image belongs here.
	assert.Len(th.Messages[1].Attachments, 1, "messages[1].Attachments")
	// Message 2: "Nice picture" — no attachments.
	assert.Empty(th.Messages[2].Attachments, "messages[2].Attachments")
}

func TestParseHTMLThread_StructuralParsing(t *testing.T) {
	require := require.New(t)
	// Replace known class names with random strings; the parser must
	// still find participants, bodies, and timestamps.
	data, err := os.ReadFile("testdata/html_simple/your_activity_across_facebook/messages/inbox/alice_ABC123/message_1.html")
	require.NoError(err)
	body := string(data)
	for _, cls := range []string{"_a706", "_a70e", "_3b0d", "_a6-g", "_a6-p", "_2ph_", "_a6-h", "_a6-i", "_a72d"} {
		body = strings.ReplaceAll(body, cls, "zzq"+cls[1:])
	}
	tmp := t.TempDir()
	threadPath := filepath.Join(tmp, "your_activity_across_facebook", "messages", "inbox", "alice_ABC123")
	require.NoError(os.MkdirAll(threadPath, 0755))
	require.NoError(os.WriteFile(filepath.Join(threadPath, "message_1.html"), []byte(body), 0644))
	th, err := ParseHTMLThread(tmp, threadPath)
	require.NoError(err, "parse")
	require.Len(th.Messages, 3)
	assert.Len(t, th.Participants, 2)
}

func TestParseHTMLUnreadDates(t *testing.T) {
	const good = "Sep 13, 2020, 12:26:40 PM"
	const bad = "6. Januar 2025 um 10:00"
	long := []string{"Alice"}
	for range maxBodyLinesBeforeTimestamp {
		long = append(long, "filler")
	}
	for _, tc := range []struct {
		name  string
		lines []string
		count int
	}{
		{"all", []string{"Alice", "hello", bad, "Bob", "bye", bad}, 2},
		{"name in body", []string{"Alice", "please call", "Bob", "tomorrow", good}, 0},
		{"mixed", []string{"Alice", good, "Bob", bad, "Alice", "hi", good}, 1},
		{"long", append(long, bad), 0},
		{"order after time", []string{"Alice", "Call at 10:00 about order 12345678"}, 0},
		{"order before time", []string{"Alice", "Order 12345678 arrives at 10:00"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var thread Thread
			parseHTMLLines(append([]string{"Participants: Alice, Bob"}, tc.lines...), nil, "", "", &thread)
			assert.Equal(t, tc.count, thread.UnreadDates)
			if tc.count > 0 {
				assert.Equal(t, bad, thread.UnreadDateExample)
			} else {
				assert.Empty(t, thread.UnreadDateExample)
			}
		})
	}
	t.Run("date formats", checkUnreadDateFormats)
	t.Run("photo after unread date", checkPhotoAfterUnreadDate)
}

func checkUnreadDateFormats(t *testing.T) {
	for _, date := range []string{"6. Januar 2025 um 10:00", "6 janv. 2025 à 10:00", "Jan 6, 2025, 10:00 AM UTC", "2025年1月6日 10:00"} {
		var thread Thread
		parseHTMLLines([]string{"Participants: Alice, Bob", "Alice", date}, nil, "", "", &thread)
		assert.Equal(t, 1, thread.UnreadDates, date)
	}
}

func checkPhotoAfterUnreadDate(t *testing.T) {
	const bad, good = "6. Januar 2025 um 10:00", "Sep 13, 2020, 12:26:40 PM"

	var thread Thread
	messages := parseHTMLLines([]string{"Participants: Alice, Bob", "Alice", bad, "Bob", good}, []htmlMediaRef{{Tag: "img", LineIdx: 4, Src: "photo.jpg"}}, "", "", &thread)
	assert.Equal(t, 1, thread.UnreadDates)
	require.Len(t, messages, 1)
	assert.Equal(t, "[photo]", messages[0].Body)
}

func TestParseHTMLThread_ParticipantsWithAndAndUnknownSenders(t *testing.T) {
	t.Run("two people joined by and", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "mira_1")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Mira Example</div>
			<div class="_a6-p">
				<div class="_a6-h"><div>Ann Lee</div></div>
				<div class="_a6-p"><div><div>Hi Mira</div></div></div>
				<div class="_a72d">Jun 10, 2025 10:15:03 pm</div>
			</div>
			<div class="_a6-p">
				<div class="_a6-h"><div>Mira Example</div></div>
				<div class="_a6-p"><div><div>Hello Ann</div></div></div>
				<div class="_a72d">Jun 10, 2025 10:16:00 pm</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		assert.Equal([]Participant{{Name: "Ann Lee"}, {Name: "Mira Example"}}, th.Participants)
		require.Len(th.Messages, 2)
		assert.Equal("Ann Lee", th.Messages[0].SenderName)
		assert.Equal("Hi Mira", th.Messages[0].Body)
		assert.Equal("Mira Example", th.Messages[1].SenderName)
		assert.Equal("Hello Ann", th.Messages[1].Body)
		assert.Zero(th.UnknownSenderMessages)
	})

	t.Run("name containing and is preserved when observed as sender", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "shop_1")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee, Ben and Jerry</div>
			<div class="_a6-p">
				<div class="_a6-h"><div>Ben and Jerry</div></div>
				<div class="_a6-p"><div><div>Order ready</div></div></div>
				<div class="_a72d">Jul 12, 2024 4:55:32pm</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		assert.Equal([]Participant{{Name: "Ann Lee"}, {Name: "Ben and Jerry"}}, th.Participants)
		require.Len(th.Messages, 1)
		assert.Equal("Ben and Jerry", th.Messages[0].SenderName)
	})

	t.Run("reports messages whose sender does not match participants", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "unknown_1")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee, Mira Example</div>
			<div class="_a6-p">
				<div class="_a6-h"><div>Ghost Sender</div></div>
				<div class="_a6-p"><div><div>Unmatched</div></div></div>
				<div class="_a72d">Jun 01, 2025 3:31:29 pm</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		assert.Empty(th.Messages)
		assert.Equal(1, th.UnknownSenderMessages)
	})
}

func TestParseHTMLThread_GreetingLineMatchingParticipantName(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	root := t.TempDir()
	chat := filepath.Join(root, "messages", "inbox", "robin_1")
	require.NoError(os.MkdirAll(chat, 0755))
	require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
		<div>Participants: Alex, Robin</div>
		<div class="_a6-p">
			<div class="_2ph_ _a6-h _a6-i"><div>Robin</div></div>
			<div class="_2ph_ _a6-p"><div><div>Alex</div><div>I approve the order</div></div></div>
			<div class="_a72d">Sep 13, 2020, 12:26 PM</div>
		</div>
	</body></html>`), 0644))

	th, err := ParseHTMLThread(root, chat)
	require.NoError(err)
	require.Len(th.Messages, 1)
	assert.Equal("Robin", th.Messages[0].SenderName)
	assert.Equal("Alex\nI approve the order", th.Messages[0].Body)
}

func TestParseHTMLThread_CurrentDateLayouts(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Time
	}{
		{"Jun 10, 2025 10:15:03 pm", time.Date(2025, 6, 10, 22, 15, 3, 0, time.UTC)},
		{"Jul 12, 2024 4:55:32pm", time.Date(2024, 7, 12, 16, 55, 32, 0, time.UTC)},
		{"Jun 01, 2025 3:31:29 pm", time.Date(2025, 6, 1, 15, 31, 29, 0, time.UTC)},
		{"Jan 06, 2025 10:00:15 am", time.Date(2025, 1, 6, 10, 0, 15, 0, time.UTC)},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, ok := parseHTMLTimestamp(tc.raw)
			require.True(t, ok, tc.raw)
			assert.True(t, tc.want.Equal(got), "got %v want %v", got, tc.want)
		})
	}
}

func TestParseHTMLThread_ReactionsExtractedFromText(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	root := t.TempDir()
	chat := filepath.Join(root, "messages", "inbox", "mira_react")
	require.NoError(os.MkdirAll(chat, 0755))
	require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
		<div>Participants: Ann Lee and Mira Example</div>
		<div class="_a6-p">
			<div class="_2ph_ _a6-h _a6-i"><div>Ann Lee</div></div>
			<div class="_2ph_ _a6-p">
				<div><div>how are you?</div></div>
				<ul class="_a6-q"><li>❤Mira Example</li><li>👍Ann Lee</li></ul>
			</div>
			<div class="_a72d">Jun 10, 2025 10:15:03 pm</div>
		</div>
	</body></html>`), 0644))

	th, err := ParseHTMLThread(root, chat)
	require.NoError(err)
	require.Len(th.Messages, 1)
	assert.Equal("how are you?", th.Messages[0].Body)
	assert.Equal([]Reaction{
		{Actor: "Mira Example", Reaction: "❤"},
		{Actor: "Ann Lee", Reaction: "👍"},
	}, th.Messages[0].Reactions)
	assert.Contains(th.Messages[0].LegacyIdentities, LegacyIdentity{
		Body:       "how are you?\n❤Mira Example\n👍Ann Lee",
		SenderName: "Ann Lee",
	})
}

func TestParseHTMLThread_TimestampedReactionAndMultiMessageWrapper(t *testing.T) {
	t.Run("timestamped reactions keep message and strip actor timestamps", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "mira_ts_react")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Mira Example</div>
			<div>
				<div>Ann Lee</div>
				<div>
					<div>still on for dinner?</div>
					<ul>
						<li><span>❤Mira Example</span><div>Jun 10, 2025, 1:05 PM</div></li>
						<li>👍Ann Lee (Jun 10, 2025 10:20:00 pm)</li>
					</ul>
				</div>
				<div>Jun 10, 2025 10:15:03 pm</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Ann Lee", th.Messages[0].SenderName)
		assert.Equal("still on for dinner?", th.Messages[0].Body)
		assert.Equal([]Reaction{
			{Actor: "Mira Example", Reaction: "❤"},
			{Actor: "Ann Lee", Reaction: "👍"},
		}, th.Messages[0].Reactions)
	})

	t.Run("two ungrouped messages inside one wrapper stay separate", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "flat_wrapper")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee, Mira Example</div>
			<div>
				<div>Ann Lee</div>
				<div>First message</div>
				<div>Jun 10, 2025, 1:00 PM</div>
				<div>Mira Example</div>
				<div>Second message</div>
				<div>Jun 10, 2025, 1:01 PM</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("Ann Lee", th.Messages[0].SenderName)
		assert.Equal("First message", th.Messages[0].Body)
		assert.Equal("Mira Example", th.Messages[1].SenderName)
		assert.Equal("Second message", th.Messages[1].Body)
	})
}

func TestParseHTMLThread_ParticipantsWithAndAcrossPages(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	root := t.TempDir()
	chat := filepath.Join(root, "messages", "inbox", "ben_and_jerry")
	require.NoError(os.MkdirAll(chat, 0755))
	require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
		<div>Participants: Ann Lee, Ben and Jerry</div>
		<div><div>Ann Lee</div><div>Hi from page 1</div><div>Jun 10, 2025, 1:00 PM</div></div>
	</body></html>`), 0644))
	require.NoError(os.WriteFile(filepath.Join(chat, "message_2.html"), []byte(`<!DOCTYPE html><html><body>
		<div>Participants: Ann Lee, Ben and Jerry</div>
		<div><div>Ben and Jerry</div><div>Reply on page 2</div><div>Jun 10, 2025, 1:05 PM</div></div>
	</body></html>`), 0644))

	th, err := ParseHTMLThread(root, chat)
	require.NoError(err)
	assert.Equal("direct_chat", th.ConvType)
	assert.Equal([]Participant{{Name: "Ann Lee"}, {Name: "Ben and Jerry"}}, th.Participants)
	require.Len(th.Messages, 2)
	assert.Equal("Ben and Jerry", th.Messages[1].SenderName)
}

func TestParseHTMLThread_PhotoReactionDateBodyEmojiSenderAndFlatReactions(t *testing.T) {
	t.Run("photo with timestamped reaction, date in body, and emoji-prefixed sender all parse", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "mixed_cases")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: 🌟 Alice and Mira Example</div>
			<div>
				<div>🌟 Alice</div>
				<div><img src="photos/sunset.jpg"/><ul><li><span>❤Mira Example</span><div>Jun 10, 2025, 1:05 PM</div></li></ul></div>
				<div>Jun 10, 2025, 1:00 PM</div>
			</div>
			<div>
				<div>Mira Example</div>
				<div><div>Meet me at</div><div>Jun 11, 2025, 2:00 PM</div></div>
				<div>Jun 10, 2025, 1:10 PM</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("🌟 Alice", th.Messages[0].SenderName)
		assert.Equal("[photo]", th.Messages[0].Body)
		assert.Equal([]Reaction{{Actor: "Mira Example", Reaction: "❤"}}, th.Messages[0].Reactions)
		assert.Equal("Mira Example", th.Messages[1].SenderName)
		assert.Equal("Meet me at\nJun 11, 2025, 2:00 PM", th.Messages[1].Body)
	})

	t.Run("flat HTML extracts trailing participant reactions from body text", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "messages", "inbox", "flat_react")
		require.NoError(os.MkdirAll(chat, 0755))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(`<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee, Mira Example</div>
			<div>
				<div>Ann Lee</div>
				<div>how are you?</div>
				<div>❤Mira Example</div>
				<div>Jun 10, 2025, 1:00 PM</div>
				<div>Mira Example</div>
				<div>Great!</div>
				<div>Jun 10, 2025, 1:01 PM</div>
			</div>
		</body></html>`), 0644))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("how are you?", th.Messages[0].Body)
		assert.Equal([]Reaction{{Actor: "Mira Example", Reaction: "❤"}}, th.Messages[0].Reactions)
	})
}
