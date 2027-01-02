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

func TestParseHTMLThread_ParticipantsAndUnknownSenders(t *testing.T) {
	t.Run("two-person chat joined by and", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "mira_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Mira Example</div>
			<div class="_a6-g"><div class="_a6-h">Ann Lee</div><div class="_a6-p"><div>Hi Mira</div></div><div class="_a6-o">Jun 10, 2025 10:15:03 pm</div></div>
			<div class="_a6-g"><div class="_a6-h">Mira Example</div><div class="_a6-p"><div>Hello Ann</div></div><div class="_a6-o">Jul 12, 2024 4:55:32pm</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Participants, 2)
		assert.Equal("direct_chat", th.ConvType)
		require.Len(th.Messages, 2)
		assert.Equal("Mira Example", th.Messages[0].SenderName)
		assert.Equal("Ann Lee", th.Messages[1].SenderName)
		assert.Zero(th.UnknownSenderMessages)
	})

	t.Run("multipage participant containing and first speaking on page 2", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bj_1")
		require.NoError(os.MkdirAll(chat, 0755))
		p1 := `<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Ben and Jerry</div>
			<div class="_a6-g"><div class="_a6-h">Ann Lee</div><div class="_a6-p"><div>Page 1</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		p2 := `<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Ben and Jerry</div>
			<div class="_a6-g"><div class="_a6-h">Ben and Jerry</div><div class="_a6-p"><div>Page 2</div></div><div class="_a6-o">Jun 10, 2025, 10:16 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(p1), 0600))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_2.html"), []byte(p2), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Participants, 2)
		assert.Equal("direct_chat", th.ConvType)
		require.Len(th.Messages, 2)
		assert.Equal("Ben and Jerry", th.Messages[1].SenderName)
	})

	t.Run("comma-separated participant containing and stays intact without sender evidence", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "bj_comma")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Ben and Jerry</div>
			<div class="_a6-g"><div class="_a6-h">Alice</div><div class="_a6-p"><div>Anyone there?</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Participants, 2)
		assert.Equal([]Participant{{Name: "Alice"}, {Name: "Ben and Jerry"}}, th.Participants)
		assert.Equal("direct_chat", th.ConvType)

		// When one half actually appears as a sender, the non-Oxford list splits.
		group := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "abc_group")
		require.NoError(os.MkdirAll(group, 0755))
		groupPage := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob and Carol</div>
			<div class="_a6-g"><div class="_a6-h">Bob</div><div class="_a6-p"><div>Hi all</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(group, "message_1.html"), []byte(groupPage), 0600))

		thGroup, err := ParseHTMLThread(root, group)
		require.NoError(err)
		assert.Equal([]Participant{{Name: "Alice"}, {Name: "Bob"}, {Name: "Carol"}}, thGroup.Participants)
		assert.Equal("group_chat", thGroup.ConvType)
	})

	t.Run("unknown sender messages are counted", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "unk_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee, Mira Example</div>
			<div class="_a6-g"><div class="_a6-h">Ghost User</div><div class="_a6-p"><div>Nobody knows me</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		assert.Empty(th.Messages)
		assert.Equal(1, th.UnknownSenderMessages)
	})
}

func TestParseHTMLThread_GreetingBoundaryReactionsAndFallback(t *testing.T) {
	t.Run("greeting line matching participant name stays body text", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "robin_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alex, Robin</div>
			<div class="_a6-g"><div class="_a6-h">Robin</div><div class="_a6-p"><div>Alex</div><div>I approve the order</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Robin", th.Messages[0].SenderName)
		assert.Equal("Alex\nI approve the order", th.Messages[0].Body)
	})

	t.Run("structured reactions including timestamped reactions are extracted cleanly", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "react_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Ann Lee and Mira Example</div>
			<div class="_a6-g">
				<div class="_a6-h">Ann Lee</div>
				<div class="_a6-p">
					<div>Lunch tomorrow?</div>
					<ul class="_a6-q">
						<li>❤Mira Example (Jun 10, 2025, 10:16 PM)</li>
						<li>👍<span>Ann Lee</span><span>Jun 10, 2025 10:17:00 pm</span></li>
					</ul>
				</div>
				<div class="_a6-o">Jun 10, 2025 10:15:03 pm</div>
			</div>
			<div class="_a6-g">
				<div class="_a6-h">Mira Example</div>
				<div class="_a6-p">
					<div><img src="photos/1.jpg"/></div>
					<ul class="_a6-q"><li>😂Ann Lee Jun 10, 2025 10:20:00 pm</li></ul>
				</div>
				<div class="_a6-o">Jun 10, 2025 10:19:00 pm</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("Lunch tomorrow?", th.Messages[0].Body)
		assert.Equal([]Reaction{
			{Actor: "Mira Example", Reaction: "❤", CreatedAt: time.Date(2025, 6, 10, 22, 16, 0, 0, time.UTC)},
			{Actor: "Ann Lee", Reaction: "👍", CreatedAt: time.Date(2025, 6, 10, 22, 17, 0, 0, time.UTC)},
		}, th.Messages[0].Reactions)
		assert.Equal("[photo]", th.Messages[1].Body)
		assert.Equal([]Reaction{
			{Actor: "Ann Lee", Reaction: "😂", CreatedAt: time.Date(2025, 6, 10, 22, 20, 0, 0, time.UTC)},
		}, th.Messages[1].Reactions)
	})

	t.Run("explicit message wrappers keep emoji-only senders and date-only bodies", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "edge_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: 🔥, Mira Example</div>
			<div class="_a6-g"><div class="_a6-h">🔥</div><div class="_a6-p"><div>Emoji sender works</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
			<div class="_a6-g"><div class="_a6-h">Mira Example</div><div class="_a6-p"><div>Jun 10, 2025, 9:00 AM</div></div><div class="_a6-o">Jun 10, 2025, 10:16 PM</div></div>
			<div class="_a6-g"><div class="_a6-h">Mira Example</div><div class="_a6-p"><div>Normal text</div></div><div class="_a6-o">Jun 10, 2025, 10:17 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 3)
		assert.Equal("🔥", th.Messages[0].SenderName)
		assert.Equal("Emoji sender works", th.Messages[0].Body)
		assert.Equal("Jun 10, 2025, 9:00 AM", th.Messages[1].Body)
		assert.Equal("Normal text", th.Messages[2].Body)
	})

	t.Run("unrecognized block falls back to line scanner without dropping messages", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "fallback_1")
		require.NoError(os.MkdirAll(chat, 0755))
		// Mix one recognized block with one unclassed emoji-sender block that
		// structured recognition rejects; the page must fall back to the line
		// scanner and preserve both messages.
		page := `<!DOCTYPE html><html><body>
			<div>Participants: 🔥, Mira Example</div>
			<div><div>🔥</div><div>From emoji sender</div><div>Jun 10, 2025, 10:15 PM</div></div>
			<div><div>Mira Example</div><div>Reply from Mira</div><div>Jun 10, 2025, 10:16 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("🔥", th.Messages[0].SenderName)
		assert.Equal("From emoji sender", th.Messages[0].Body)
		assert.Equal("Mira Example", th.Messages[1].SenderName)
		assert.Equal("Reply from Mira", th.Messages[1].Body)
	})

	t.Run("flat HTML keeps emoji-prefixed body lines intact", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "flat_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob</div>
			<div>Alice</div>
			<div>❤Bob</div>
			<div>Jun 10, 2025, 10:15 PM</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("❤Bob", th.Messages[0].Body)
		assert.Empty(th.Messages[0].Reactions)
	})

	t.Run("outer _a6-g wrapping two flat messages preserves both", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "outer_flat")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob</div>
			<div class="_a6-g">
				<div>Alice</div><div>First message</div><div>Jun 10, 2025, 10:15 PM</div>
				<div>Bob</div><div>Second message</div><div>Jun 10, 2025, 10:16 PM</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("Alice", th.Messages[0].SenderName)
		assert.Equal("First message", th.Messages[0].Body)
		assert.Equal("Bob", th.Messages[1].SenderName)
		assert.Equal("Second message", th.Messages[1].Body)
	})

	t.Run("later page participant header is merged", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "later_part")
		require.NoError(os.MkdirAll(chat, 0755))
		p1 := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob</div>
			<div class="_a6-g"><div class="_a6-h">Alice</div><div class="_a6-p"><div>Page 1</div></div><div class="_a6-o">Jun 10, 2025, 10:15 PM</div></div>
		</body></html>`
		p2 := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob, Carol</div>
			<div class="_a6-g"><div class="_a6-h">Carol</div><div class="_a6-p"><div>Page 2</div></div><div class="_a6-o">Jun 10, 2025, 10:16 PM</div></div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(p1), 0600))
		require.NoError(os.WriteFile(filepath.Join(chat, "message_2.html"), []byte(p2), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Participants, 3)
		require.Len(th.Messages, 2)
		assert.Equal("Carol", th.Messages[1].SenderName)
		assert.Zero(th.UnknownSenderMessages)
	})

	t.Run("wrapped reaction item and ordinary bullet list are handled accurately", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "list_react")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob</div>
			<div class="_a6-g">
				<div class="_a6-h">Alice</div>
				<div class="_a6-p">
					<div>Shopping list</div>
					<ul><li>- bread</li><li>- apples</li></ul>
					<ul><li>• milk</li><li>• eggs</li></ul>
					<ul class="_a6-q"><li><div>❤Bob Jun 10, 2025 10:16:00 pm</div></li></ul>
				</div>
				<div class="_a6-o">Jun 10, 2025 10:15:00 pm</div>
			</div>
			<div class="_a6-g">
				<div class="_a6-h">Ghost User</div>
				<div class="_a6-p"><div>Unknown with bad date</div></div>
				<div class="_a6-o">6. Januar 2025 um 10:00</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Shopping list\n- bread\n- apples\n• milk\n• eggs", th.Messages[0].Body)
		assert.Equal([]Reaction{{Actor: "Bob", Reaction: "❤", CreatedAt: time.Date(2025, 6, 10, 22, 16, 0, 0, time.UTC)}}, th.Messages[0].Reactions)
		assert.Equal(1, th.UnknownSenderMessages)
	})

	t.Run("unparseable reaction items inside reaction list are kept as body text", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "unparsed_react")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alex, Robin</div>
			<div class="_a6-g">
				<div class="_a6-h">Alex</div>
				<div class="_a6-p">
					<div>Ranked items</div>
					<ul class="_a6-q">
						<li>1️⃣Robin</li>
						<li>‼️Robin</li>
						<li>❤Robin</li>
					</ul>
				</div>
				<div class="_a6-o">Jun 10, 2025 10:15:00 pm</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Ranked items\n1️⃣Robin\n‼️Robin", th.Messages[0].Body)
		assert.Equal([]Reaction{{Actor: "Robin", Reaction: "❤"}}, th.Messages[0].Reactions)
		assert.Equal("Ranked items\n1️⃣Robin\n‼️Robin\n❤Robin", th.Messages[0].LegacyIdentityBody)
	})

	t.Run("unmarked symbol checklist stays body text while known-participant and marked lists parse as reactions", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "checklist_1")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alex, Robin</div>
			<div class="_a6-g">
				<div class="_a6-h">Alex</div>
				<div class="_a6-p">
					<div>Errands</div>
					<ul>
						<li>✅ Buy milk</li>
						<li>✅ Buy eggs</li>
					</ul>
					<ul>
						<li>❤Robin</li>
					</ul>
					<ul class="_a6-q">
						<li>👍Former Member</li>
					</ul>
				</div>
				<div class="_a6-o">Jun 10, 2025 10:15:00 pm</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Errands\n✅ Buy milk\n✅ Buy eggs", th.Messages[0].Body)
		assert.Equal([]Reaction{
			{Actor: "Robin", Reaction: "❤"},
			{Actor: "Former Member", Reaction: "👍"},
		}, th.Messages[0].Reactions)
	})

	t.Run("nested _a6-p layout with _a72d footer keeps timestamp-only bodies and emoji-only senders", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "nested_a72d")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div class="_a706">
				<div class="_a70e"><div class="_3b0d">Participants: 🔥, Alice Example</div></div>
				<div class="_a6-g">
					<div class="_a6-p">
						<div class="_2ph_ _a6-h _a6-i"><div>🔥</div></div>
						<div class="_2ph_ _a6-p"><div><div>Emoji sender in nested layout</div></div></div>
						<div class="_a72d">Jun 10, 2025, 10:15 PM</div>
					</div>
					<div class="_a6-p">
						<div class="_2ph_ _a6-h _a6-i"><div>Alice Example</div></div>
						<div class="_2ph_ _a6-p"><div><div>Jun 10, 2025, 9:00 AM</div></div></div>
						<div class="_a72d">Jun 10, 2025, 10:16 PM</div>
					</div>
				</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 2)
		assert.Equal("🔥", th.Messages[0].SenderName)
		assert.Equal("Emoji sender in nested layout", th.Messages[0].Body)
		assert.Equal("Alice Example", th.Messages[1].SenderName)
		assert.Equal("Jun 10, 2025, 9:00 AM", th.Messages[1].Body)
		assert.Equal(time.Date(2025, 6, 10, 22, 16, 0, 0, time.UTC), th.Messages[1].SentAt)
	})

	t.Run("explicit message keeps body containing participant name and date paragraphs", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "name_date_body")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alex, Robin</div>
			<div class="_a6-g">
				<div class="_a6-h">Robin</div>
				<div class="_a6-p">
					<div>Alex</div>
					<div>Jun 10, 2025, 9:00 AM</div>
				</div>
				<div class="_a6-o">Jun 10, 2025, 10:15 PM</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Robin", th.Messages[0].SenderName)
		assert.Equal("Alex\nJun 10, 2025, 9:00 AM", th.Messages[0].Body)
		assert.Equal(time.Date(2025, 6, 10, 22, 15, 0, 0, time.UTC), th.Messages[0].SentAt)
	})

	t.Run("nested body and timestamp beneath separate sender falls back to line scanner", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		root := t.TempDir()
		chat := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "nested_body_ts")
		require.NoError(os.MkdirAll(chat, 0755))
		page := `<!DOCTYPE html><html><body>
			<div>Participants: Alice, Bob</div>
			<div>
				<div>Alice</div>
				<div>
					<div>Hello</div>
					<div>Jun 10, 2025, 10:15 PM</div>
				</div>
			</div>
		</body></html>`
		require.NoError(os.WriteFile(filepath.Join(chat, "message_1.html"), []byte(page), 0600))

		th, err := ParseHTMLThread(root, chat)
		require.NoError(err)
		require.Len(th.Messages, 1)
		assert.Equal("Alice", th.Messages[0].SenderName)
		assert.Equal("Hello", th.Messages[0].Body)
		assert.Equal(time.Date(2025, 6, 10, 22, 15, 0, 0, time.UTC), th.Messages[0].SentAt)
		assert.Zero(th.UnknownSenderMessages)
	})
}
